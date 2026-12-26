package serial

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sv241pro-alpaca-proxy/internal/config"
	"sv241pro-alpaca-proxy/internal/events"
	"sv241pro-alpaca-proxy/internal/logger"
	"sv241pro-alpaca-proxy/internal/notify"
	"sync"
	"time"
)

// Command defines a command to be sent to the serial device.
type Command struct {
	Command  string
	Response chan<- string
	Error    chan<- error
	Timeout  time.Duration
}

// StatusCache stores the latest power status from the device.
type StatusCache struct {
	Data map[string]interface{}
	*sync.RWMutex
}

// ConditionsCache stores the latest sensor readings from the device.
type ConditionsCache struct {
	Data       map[string]interface{}
	LastUpdate time.Time
	*sync.RWMutex
}

var (
	highPriorityCommands = make(chan Command)
	lowPriorityCommands  = make(chan Command)
	sv241Port            Port
	portMutex            = &sync.Mutex{}
	firmwareVersion      = "unknown"
	firmwareVersionMu    sync.RWMutex

	// Caches are managed within the serial package
	Status     = &StatusCache{RWMutex: &sync.RWMutex{}}
	Conditions = &ConditionsCache{RWMutex: &sync.RWMutex{}}

	// Memory logging state
	lastLoggedHeapFree     float64
	lastLoggedHeapMinFree  float64
	lastLoggedHeapMaxAlloc float64
	lastLoggedHeapSize     float64
	lastMemoryLogTime      time.Time

	// lastSentStatus tracks the last connection status event sent to avoid duplicate notifications.
	lastSentStatus events.ComPortStatus = events.Disconnected

	// ActiveVoltageTarget tracks the last set voltage for the "adj" output (RAM target).
	// Initialized to -1.0 to indicate "unknown/unset" (use config default).
	ActiveVoltageTarget = -1.0
	VoltageMutex        sync.RWMutex

	// reconnectPaused prevents the connection manager from auto-reconnecting.
	// Used when the flasher releases the port for external access.
	reconnectPaused = false

	// consecutiveReadFailures counts commands that exhausted their retries without a response,
	// in a row. Reset on the first successful command. Only once it reaches
	// maxConsecutiveReadFailures do we actually tear the connection down - see that constant's
	// definition (per-platform) for why closing the port is expensive on Linux.
	// Guarded by portMutex.
	consecutiveReadFailures = 0
)

// OnDeviceConnected, if set, is called once after a fresh connection's firmware config sync
// completes (see the TRIGGER CONFIG SYNC block in reconnect() below) - both on the very first
// connect and on every later reconnect. Lets other packages (like automatic backups) hook the "a
// connection just came up" moment without this package importing them directly, which would
// create an import cycle (they need serial.SendCommand themselves). Wired up once at startup,
// before StartManager() is called.
var OnDeviceConnected func()

// StartManager initializes all background tasks for serial communication.
func StartManager() {
	initDone := make(chan struct{})

	go ProcessCommands()
	go ManageConnection(initDone)
	go periodicCacheUpdater(initDone)

	// Perform an initial, synchronous connection attempt.
	logger.Info("Performing initial device connection attempt...")
	conf := config.Get()
	if conf.SerialPortName != "" {
		logger.Info("Initial Connection: Trying configured port '%s'.", conf.SerialPortName)
		portMutex.Lock()
		reconnect(conf.SerialPortName, nil)
		portMutex.Unlock()
	} else {
		logger.Info("Initial Connection: Starting auto-detection...")
		foundPort, foundHandle, err := FindPort()
		if err != nil {
			logger.Warn("Initial Connection: Auto-detection failed: %v", err)
		} else {
			logger.Info("Auto-detection found device on port %s. Connecting...", foundPort)
			portMutex.Lock()
			reconnect(foundPort, foundHandle)
			portMutex.Unlock()
		}
	}

	portMutex.Lock()
	connected := sv241Port != nil
	portMutex.Unlock()
	if connected {
		logger.Info("Initial connection attempt finished successfully.")
		// Populate Status.Data (including "dm", the heater mode array) synchronously before
		// anything else can race ahead - periodicCacheUpdater below does the same fetch, but only
		// after close(initDone) unblocks it, and server.Start() (called by our own caller right
		// after StartManager returns) could already be accepting requests by the time that
		// goroutine actually runs. Without this, a GetSwitchValue for a manual-mode heater that
		// arrives in that window reads Status.Data["dm"] as missing and returns a clamped,
		// wrong value. Deliberately NOT done inside reconnect() itself - that always runs under
		// portMutex, which SendCommand's own processor (ProcessCommands) needs too, so calling it
		// there would deadlock. Only needed here, once: a reconnect later in the process's life
		// leaves the previous (stale but present) "dm" entry in Status.Data until this same
		// periodic update naturally refreshes it, so there's no equivalent gap to close there.
		performCacheUpdate()
	} else {
		logger.Warn("Initial connection attempt failed. The application will continue to try connecting in the background.")
	}

	// Signal background tasks to start their main loops.
	logger.Info("Signaling background tasks to start main loops.")
	close(initDone)

}

// IsConnected returns the current connection status of the serial port.
func IsConnected() bool {
	portMutex.Lock()
	defer portMutex.Unlock()
	return sv241Port != nil
}

// GetFirmwareVersion returns the cached firmware version.
func GetFirmwareVersion() string {
	firmwareVersionMu.RLock()
	defer firmwareVersionMu.RUnlock()
	return firmwareVersion
}

// SendCommand queues a command to be sent to the device.
func SendCommand(command string, isHighPriority bool, timeout time.Duration) (string, error) {
	if timeout == 0 {
		timeout = 3 * time.Second // Default timeout
	}

	responseChan := make(chan string, 1)
	errorChan := make(chan error, 1)

	cmd := Command{
		Command:  command,
		Response: responseChan,
		Error:    errorChan,
		Timeout:  timeout,
	}

	if isHighPriority {
		logger.Debug("Queueing high-priority command: %s", command)
		highPriorityCommands <- cmd
	} else {
		logger.Debug("Queueing low-priority command: %s", command)
		lowPriorityCommands <- cmd
	}

	select {
	case response := <-responseChan:
		return response, nil
	case err := <-errorChan:
		return "", err
	case <-time.After(timeout):
		return "", errors.New("command timed out waiting for response from processor")
	}
}

// ProcessCommands is the heart of the command prioritization system.
func ProcessCommands() {
	logger.Info("Serial command processor started.")
	for {
		var cmd Command
		select {
		case cmd = <-highPriorityCommands:
		default:
			select {
			case cmd = <-highPriorityCommands:
			case cmd = <-lowPriorityCommands:
			}
		}

		portMutex.Lock()
		if sv241Port == nil {
			portMutex.Unlock()
			cmd.Error <- errors.New("serial port is not open")
			continue
		}

		// Drain input buffer to remove unsolicited data (e.g. boot logs) before sending new command
		// This ensures the next line we read is likely the response to our command.
		// We read with a very short timeout until no more data is available.
		drainInputBuffer(sv241Port)

		logger.Debug("Processing command: %s", cmd.Command)
		_, err := sv241Port.Write([]byte(cmd.Command + "\n"))
		if err != nil {
			logger.Error("Serial write failed: %v. Marking port as disconnected.", err)
			handleDisconnect()
			portMutex.Unlock()
			cmd.Error <- fmt.Errorf("failed to write to serial port: %w", err)
			continue
		}

		// Read response with retry logic to tolerate transient timeouts.
		// Some Windows USB stacks (especially CH340) can occasionally miss a response.
		var response string
		var readErr error
		maxRetries := 2
		for attempt := 0; attempt <= maxRetries; attempt++ {
			if attempt > 0 {
				logger.Warn("Retry %d/%d for command: %s", attempt, maxRetries, cmd.Command)
				drainInputBuffer(sv241Port)
				_, err = sv241Port.Write([]byte(cmd.Command + "\n"))
				if err != nil {
					logger.Error("Serial write failed on retry: %v. Marking port as disconnected.", err)
					handleDisconnect()
					portMutex.Unlock()
					cmd.Error <- fmt.Errorf("failed to write to serial port: %w", err)
					break
				}
			}
			response, readErr = readResponseLine(sv241Port, cmd.Timeout)
			if readErr == nil {
				break
			}
			logger.Warn("Serial read attempt %d/%d failed: %v", attempt+1, maxRetries+1, readErr)
		}
		if readErr != nil {
			consecutiveReadFailures++
			if consecutiveReadFailures >= maxConsecutiveReadFailures {
				logger.Error("Serial read failed after %d attempts, %d commands in a row. Marking port as disconnected.",
					maxRetries+1, consecutiveReadFailures)
				handleDisconnect()
			} else {
				// Keep the port open and just fail this one command. Reconnecting costs a device
				// reset (and with it the user's live output states) on Linux, so a single missed
				// response is not worth tearing the link down for.
				logger.Warn("Serial read failed after %d attempts (%d/%d in a row). Keeping port open.",
					maxRetries+1, consecutiveReadFailures, maxConsecutiveReadFailures)
			}
			portMutex.Unlock()
			cmd.Error <- fmt.Errorf("failed to read from serial port: %w", readErr)
			continue
		}
		consecutiveReadFailures = 0
		portMutex.Unlock()

		trimmedResponse := strings.TrimSpace(response)
		logger.Debug("Received response from device: %s", trimmedResponse)

		// The firmware rejects some "set" commands (e.g. a disabled output) by sending a single
		// {"error":"..."} line instead of the usual status JSON - surface that as a real Go error
		// rather than a "successful" response callers would otherwise silently ignore. This is
		// the device's only use of a top-level "error" key, so no legitimate response is
		// misclassified by this check.
		if strings.Contains(trimmedResponse, `"error":`) {
			var errResp struct {
				Error string `json:"error"`
			}
			if json.Unmarshal([]byte(trimmedResponse), &errResp) == nil && errResp.Error != "" {
				cmd.Error <- fmt.Errorf("device rejected command: %s", errResp.Error)
				continue
			}
		}

		// Instant Cache Update (Turbo): Sniff the response for status or sensor data.
		// If found, update the global cache immediately so NINA sees the change without waiting for the poller.
		if strings.Contains(trimmedResponse, `"status":`) {
			updateStatusCacheFromJSON(trimmedResponse)
		} else if strings.Contains(trimmedResponse, `"sht_temperature":`) {
			updateConditionsCacheFromJSON(trimmedResponse)
		}

		cmd.Response <- trimmedResponse
	}
}

// drainInputBuffer reads from the port until no more data is available.
// This removes stale data (e.g., boot logs, unsolicited output) before sending a new command.
func drainInputBuffer(port Port) {
	port.SetReadTimeout(50 * time.Millisecond)
	buf := make([]byte, 1024)
	for {
		n, err := port.Read(buf)
		if err != nil || n == 0 {
			break
		}
		// Keep draining until the buffer is empty
	}
}

// readLine reads from the port until a newline is encountered or timeout.
// Uses chunk-based reading (256 bytes) instead of byte-by-byte to minimize syscall overhead.
//
// Known limitation, deliberately not fixed: whatever follows the first newline within the same
// chunk is dropped, because the read buffer is local to the call. If an unsolicited log line (see
// isUnsolicitedLine) and the command's reply arrive in a single read, the reply is lost - either
// entirely (read timeout, then the retry in ProcessCommands resends the command) or, if only its
// beginning was in that chunk, as a truncated line that is returned as the reply. Neither sticks:
// the input buffer is drained before every command and the polls refresh the status/sensor cache
// a few seconds later. The firmware itself is never affected, only what the proxy learns about
// the command. Keeping the remainder between calls would fix it, but it would have to be discarded
// in exactly the right places (drainInputBuffer, reconnect, the port probing in this file and the
// Linux CH340 path), or a stale reply would be read as the answer to the next command - a worse
// failure than the one it cures, on a path every command takes. It needs a log line landing right
// in front of a reply, and those only occur with I2C trouble or during auto-dry cycles.
func readLine(port Port, timeout time.Duration) (string, error) {
	port.SetReadTimeout(timeout)
	var result []byte
	buf := make([]byte, 256)
	start := time.Now()

	for {
		if time.Since(start) > timeout {
			return "", errors.New("read timeout")
		}

		n, err := port.Read(buf)
		if err != nil {
			return "", err
		}
		if n > 0 {
			for i := 0; i < n; i++ {
				if buf[i] == '\n' {
					return string(result), nil
				}
				result = append(result, buf[i])
			}
		}
	}
}

// isUnsolicitedLine reports whether a line is an asynchronous firmware log message rather than a
// reply to the command just sent. The firmware writes these on its own: sensor warnings, the I2C
// recovery notice and the end of an SHT40 drying cycle. One can arrive between a command and its
// reply; taken for the reply, the real reply would be drained before the next command (a switch
// command would then succeed without updating the status cache, a poll would deliver no values).
//
// Only lines that are never a command's reply are listed. {"info":...} is NOT skipped in general:
// reboot, factory_reset and dry_sensor reply with an {"info":...} line, and skipping those would
// turn the reply into a read timeout - and the retry would then resend the command (a second
// reboot, factory reset or drying cycle). That is also why the automatic drying cycle announces
// itself with a text of its own (see dry_sht40_sensor() in the firmware).
func isUnsolicitedLine(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, `{"warn"`) ||
		t == `{"info":"SHT40 drying cycle complete"}` ||
		t == `{"info":"SHT40 auto-drying cycle started"}`
}

// readResponseLine reads lines until it gets one that isn't an unsolicited log message, all within
// the one overall timeout.
func readResponseLine(port Port, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return "", errors.New("read timeout")
		}
		line, err := readLine(port, remaining)
		if err != nil {
			return "", err
		}
		if isUnsolicitedLine(line) {
			logger.Info("Firmware log: %s", strings.TrimSpace(line))
			continue
		}
		return line, nil
	}
}

// ManageConnection is a background task that ensures the device stays connected.
func ManageConnection(initDone chan struct{}) {
	logger.Info("Connection manager task started. Waiting for initial signal...")
	<-initDone
	logger.Info("Initial signal received. Starting connection management.")

	for {
		time.Sleep(5 * time.Second)
		logger.Debug("Connection Manager: Checking connection status...")

		portMutex.Lock()
		// Skip reconnection if paused (e.g., during flashing)
		if reconnectPaused {
			logger.Debug("Connection Manager: Reconnect is paused. Skipping.")
			portMutex.Unlock()
			continue
		}

		isConnected := (sv241Port != nil)
		if !isConnected {
			logger.Info("Connection Manager: Device is disconnected. Attempting to connect...")
			conf := config.Get()
			targetPort := conf.SerialPortName
			autoDetect := conf.AutoDetectPort

			// Wenn Auto-Detect AUS ist, versuchen wir NUR den konfigurierten Port.
			if !autoDetect && targetPort != "" {
				logger.Info("Connection Manager: Trying configured port '%s' for reconnection.", targetPort)
				reconnect(targetPort, nil)
			} else {
				// Wenn Auto-Detect AN ist (oder kein Port konfiguriert ist), verhalten wir uns wie bisher.
				if targetPort != "" {
					logger.Info("Connection Manager: Trying configured port '%s' for reconnection.", targetPort)
					reconnect(targetPort, nil)
					if sv241Port == nil {
						logger.Warn("Connection Manager: Configured port '%s' failed. Falling back to auto-detection.", targetPort)
						conf.SerialPortName = "" // Leeren, damit der nächste Versuch den Autoscan nutzt
						config.Save()
					}
				}

				// Wenn immer noch nicht verbunden, starte den Autoscan.
				if sv241Port == nil {
					logger.Info("Connection Manager: Starting auto-detection...")
					foundPort, foundHandle, err := FindPort()
					if err != nil {
						logger.Warn("Connection Manager: Auto-detection failed: %v", err)
					} else {
						logger.Info("Connection Manager: Auto-detection found device on port %s. Connecting...", foundPort)
						reconnect(foundPort, foundHandle)
					}
				}
			}
		} else {
			logger.Debug("Connection Manager: Device is connected.")
		}
		portMutex.Unlock()
	}
}

// FindPort iterates through available serial ports to find the SV241 device.
// probePortWithTimeout probes a port with a hard timeout that guarantees cleanup.
// Uses a goroutine for the actual probe, but closes the port if timeout occurs.
func probePortWithTimeout(portName string, timeout time.Duration) (Port, bool) {
	type probeResult struct {
		success bool
		port    Port
	}
	resultChan := make(chan probeResult, 1)

	// Shared variable for port handle - allows cleanup on timeout
	var probePort Port
	var probeMutex sync.Mutex

	go func() {
		// openPort does whatever platform-specific reset/settle handling is needed and returns
		// a port that's already ready for commands - see serial_platform_other.go (Windows) and
		// ch340_linux.go (Linux) for what that actually involves.
		p, err := openPort(portName)
		if err != nil {
			logger.Warn("Could not open port %s to probe: %v", portName, err)
			resultChan <- probeResult{false, nil}
			return
		}

		// Store port handle for potential cleanup
		probeMutex.Lock()
		probePort = p
		probeMutex.Unlock()

		p.SetReadTimeout(2 * time.Second)

		var success bool
		_, err = p.Write([]byte("{\"get\":\"sensors\"}\n"))
		if err != nil {
			logger.Debug("Port %s: Write failed: %v", portName, err)
		} else {
			for i := 0; i < 5; i++ {
				line, readErr := readLine(p, 2*time.Second)
				if readErr != nil {
					logger.Debug("Port %s: Read failed or timed out: %v", portName, readErr)
					break
				}

				trimmed := strings.TrimSpace(line)
				if trimmed == "" {
					continue
				}

				var js json.RawMessage
				if json.Unmarshal([]byte(trimmed), &js) == nil {
					logger.Info("Successfully probed port: %s", portName)
					success = true
					break
				}
				logger.Debug("Port %s: Line was not valid JSON: %s", portName, trimmed)
			}
		}

		// Clear the shared handle since we are done with probing phase
		probeMutex.Lock()
		probePort = nil
		probeMutex.Unlock()

		if success {
			resultChan <- probeResult{true, p}
		} else {
			p.Close()
			resultChan <- probeResult{false, nil}
		}
	}()

	// Wait for result with hard timeout
	select {
	case res := <-resultChan:
		return res.port, res.success
	case <-time.After(timeout):
		logger.Warn("Port %s: Probe timed out after %v. Forcing cleanup.", portName, timeout)

		// Force close the port if goroutine is still holding it
		probeMutex.Lock()
		if probePort != nil {
			probePort.Close()
			probePort = nil
		}
		probeMutex.Unlock()

		return nil, false
	}
}

// Reconnect is a public wrapper for reconnecting, intended to be called from other packages.
func Reconnect(portName string) {
	ReconnectWithHandle(portName, nil)
}

// ReconnectWithHandle is like Reconnect, but lets the caller pass an already-open, already
// boot-settled port handle (e.g. one returned by FindPort()) to be adopted instead of forcing a
// second open+boot-settle cycle - avoiding a redundant reset pulse to the device. Passing nil
// behaves exactly like Reconnect.
func ReconnectWithHandle(portName string, preOpenedPort Port) {
	portMutex.Lock()
	defer portMutex.Unlock()
	reconnect(portName, preOpenedPort)
}

// FindAndConnect probes for the SV241 device and, if found, connects to it - all while holding
// portMutex for the whole operation. This is the same find-then-adopt pattern ManageConnection's
// own auto-detect branch already uses internally; exposing it as its own function lets other
// callers (e.g. handleRestoreBackup's "reconnect right now" flow) use it too, instead of calling
// the unlocked FindPort() on their own. FindPort() itself takes no lock, so calling it outside of
// portMutex let it race with the watchdog's own auto-detect probe for the same USB port - not
// harmful (the loser just gets a clean "port busy" and backs off), but noisy and wasteful.
// Returns the connected port name, or an error if no device could be found.
func FindAndConnect() (string, error) {
	portMutex.Lock()
	defer portMutex.Unlock()

	// Someone else (typically the watchdog) may have already connected while we were waiting for
	// the lock - re-probing the port now would only collide with that already-open handle and
	// fail with a spurious "port busy". Nothing to do in that case, we're already connected.
	if sv241Port != nil {
		return config.Get().SerialPortName, nil
	}

	foundPort, foundHandle, err := FindPort()
	if err != nil {
		return "", err
	}
	reconnect(foundPort, foundHandle)
	return foundPort, nil
}

// reconnect attempts to close the current port and open a new one.
// It MUST be called within a portMutex lock.
func reconnect(newPortName string, preOpenedPort Port) {
	handleDisconnect() // Close existing port if any

	if newPortName != "" {
		var p Port
		var err error

		if preOpenedPort != nil {
			logger.Info("Using auto-detected, pre-opened serial port: %s", newPortName)
			p = preOpenedPort
		} else {
			logger.Info("Attempting to open serial port: %s", newPortName)
			// openPort does whatever platform-specific reset/settle handling is needed and
			// returns a port that's already ready for commands - see serial_platform_other.go
			// (Windows) and ch340_linux.go (Linux) for what that actually involves.
			p, err = openPort(newPortName)
			if err != nil {
				logger.Error("reconnect: Failed to open port %s: %v", newPortName, err)
			}
		}

		if p != nil {
			sv241Port = p

			// Persist what the port actually resolved to, not necessarily newPortName itself -
			// they differ whenever p implements resolvableName (currently just ch340Port on
			// Linux) and newPortName was a stale/non-pinning value (no prior pin, the pre-pinning
			// ch340PortLabel constant, or a pin that no longer matched anything). Without this,
			// a value that never round-trips through resolvableName (like ch340PortLabel) would
			// keep re-saving itself here forever, since this line runs on *every* successful
			// (re)connect, including ones that went through the preOpenedPort branch above where
			// openPort() (and its own internal resolution) is never even called.
			resolvedName := newPortName
			if rn, ok := p.(resolvableName); ok {
				if resolved := rn.ResolvedName(); resolved != "" {
					resolvedName = resolved
				}
			}

			conf := config.Get()
			conf.SerialPortName = resolvedName // Update config with the valid port
			if err := config.Save(); err != nil {
				logger.Warn("Failed to save newly connected serial port to config: %v", err)
			}
			logger.Info("Successfully opened serial port: %s", resolvedName)

			// Send a connected event if the status changed from disconnected.
			if lastSentStatus == events.Disconnected {
				lastSentStatus = events.Connected
				fireSafetyEvent("connectionRestored", "SV241 Reconnected", "Connection to the COM port has been restored.")

				// TRIGGER CONFIG SYNC
				// Run sequentially in a single goroutine to avoid command storms
				// on systems with slower USB stacks.
				go func() {
					// Refresh the sensor cache immediately, rather than waiting for
					// periodicCacheUpdater's next 5s tick - this is what actually clears any
					// "unsafe" state a prior disconnect forced onto Conditions.Data["unsafeAlpaca"]
					// (see applyConnectionLostSafetyState). computeSafetyStatus doesn't know
					// "connectionLost" as a metric at all, so simply running it again with a fresh
					// reading naturally supersedes the forced flag with whatever the OTHER
					// configured conditions currently say - correctly staying unsafe if, say,
					// voltage is still critically low, rather than blindly clearing it.
					if conditionsJSON, err := SendCommand(`{"get":"sensors"}`, false, 0); err == nil {
						updateConditionsCacheFromJSON(conditionsJSON)
					}

					time.Sleep(2 * time.Second)
					FetchFirmwareVersion()
					time.Sleep(1 * time.Second)
					SyncFirmwareConfig()
					if OnDeviceConnected != nil {
						OnDeviceConnected()
					}
				}()
			}
		}
	} else {
		logger.Info("reconnect called with empty port name. Connection remains closed.")
	}
}

// handleDisconnect closes the port and sets it to nil. MUST be called within a portMutex lock.
func handleDisconnect() {
	consecutiveReadFailures = 0
	if sv241Port != nil {
		// Send a disconnected event if the status changed from connected.
		if lastSentStatus == events.Connected {
			lastSentStatus = events.Disconnected
			fireSafetyEvent("connectionLost", "SV241 Connection Lost", "Connection to the COM port was interrupted. Please check the device and cable.")
			applyConnectionLostSafetyState()
		}
		sv241Port.Close()
		sv241Port = nil
	} else {
		lastSentStatus = events.Disconnected
	}

	// Invalidate the cached firmware version on every disconnect - without this, a stale value
	// lingers across a real firmware flash (ReleasePort -> flash -> Resume): the frontend's
	// one-shot on-mount update check (UpdateBanner.vue) can win the race against the ~10s
	// background reconnect+refetch (5s ManageConnection poll + 2s + 3s of sleeps in
	// FetchFirmwareVersion) and read back the PRE-flash version, wrongly reporting an update is
	// still available. "unknown" is a value the frontend already treats specially -
	// UpdateBanner.vue bails out without showing the banner rather than trusting a stale
	// comparison, and Header.vue's FW badge already defaults to it pre-connection.
	firmwareVersionMu.Lock()
	firmwareVersion = "unknown"
	firmwareVersionMu.Unlock()
}

// AmbiguousPortError is returned by AcquirePortForFlashing when the device isn't currently
// connected and more than one candidate CH340 device/port is present, with no way to
// disambiguate automatically - a device with corrupted, erased, or never-flashed firmware can't
// answer the ordinary JSON probe FindPort() uses to tell the SV241 apart from an unrelated
// CH340-based adapter. Candidates lists every match found (a platform-specific identifier: a
// ch340PathID on Linux, a COM/tty name on Windows/macOS) so the caller (internal/flasher, via the
// in-app flasher's UI) can present them as a picker instead of guessing.
type AmbiguousPortError struct {
	Candidates []string
}

func (e *AmbiguousPortError) Error() string {
	return fmt.Sprintf("multiple candidate devices found (%d) - please choose one", len(e.Candidates))
}

// AcquirePortForFlashing pauses auto-reconnect (like ReleasePort) and hands the currently open
// Port to the caller for exclusive use by a native flash session (internal/flasher) - WITHOUT
// closing it, unlike ReleasePort, since nothing outside this process needs the OS-level port
// released for a native flash the way the old browser/Web-Serial flasher did. Removes the port
// from sv241Port (so ProcessCommands and the watchdog see a clean "port not open" rather than
// racing the flash session's own reads/writes on the same transport) - the caller owns closing
// it or handing it back via ReleaseFlashSession.
//
// If no port is currently open (never connected, or the device is bricked so ordinary probing
// never succeeded), attempts a flashing-specific discovery instead of failing outright - see
// findPortForFlashing's per-platform implementations (ch340_linux.go / serial_platform_other.go)
// for what that involves. preferredPortName, if non-empty, pins that discovery to a specific
// device/port (typically the caller's own last-known port, or the user's explicit choice after a
// prior *AmbiguousPortError); "" means "the currently configured port, or auto-detect".
//
// Returns the port, the name it should be persisted/adopted under once flashing succeeds (see
// ReleaseFlashSession), or an error - which may be an *AmbiguousPortError the caller should
// surface as a picker rather than a plain failure.
func AcquirePortForFlashing(preferredPortName string) (Port, string, error) {
	portMutex.Lock()
	defer portMutex.Unlock()

	if reconnectPaused {
		return nil, "", errors.New("a flash session (or external release, e.g. the VS Code/esptool.py workflow) is already in progress")
	}

	if sv241Port != nil {
		p := sv241Port
		sv241Port = nil
		reconnectPaused = true

		name := config.Get().SerialPortName
		if rn, ok := p.(resolvableName); ok {
			if resolved := rn.ResolvedName(); resolved != "" {
				name = resolved
			}
		}
		logger.Info("AcquirePortForFlashing: adopting the currently open connection (%s) for a flash session.", name)
		return p, name, nil
	}

	if preferredPortName == "" {
		preferredPortName = config.Get().SerialPortName
	}
	logger.Info("AcquirePortForFlashing: not currently connected - searching for a device to flash...")
	p, name, err := findPortForFlashing(preferredPortName)
	if err != nil {
		return nil, "", err
	}
	reconnectPaused = true
	logger.Info("AcquirePortForFlashing: found device on %s for a flash session.", name)
	return p, name, nil
}

// ReleaseFlashSession ends a flash session started by AcquirePortForFlashing and resumes normal
// auto-reconnect. portName and resultPort should be exactly what AcquirePortForFlashing returned
// (portName) and the same transport, still open, after a successful flash (resultPort) - if the
// flash failed before completing, or the caller closed the transport itself, pass nil and the
// ordinary watchdog (ManageConnection) will rediscover the device on its own next cycle.
//
// Passing a non-nil resultPort adopts it directly via the same reconnect() path a normal
// (re)connect uses (persisting the resolved port name, sending the "reconnected" notification,
// and kicking off the firmware-version/config-sync sequence) - avoiding a redundant reset pulse
// to the device the way ReconnectWithHandle already avoids one for an auto-detected port.
func ReleaseFlashSession(portName string, resultPort Port) {
	portMutex.Lock()
	defer portMutex.Unlock()

	reconnectPaused = false
	logger.Info("ReleaseFlashSession: flash session ended, auto-reconnect resumed.")

	if resultPort != nil {
		reconnect(portName, resultPort)
	}
}

// ReleasePort closes the serial port to allow external tools (e.g., web flasher) to access it.
// It also pauses auto-reconnect until ResumeReconnect is called.
func ReleasePort() error {
	portMutex.Lock()
	defer portMutex.Unlock()

	reconnectPaused = true
	logger.Info("ReleasePort: Auto-reconnect paused.")

	if sv241Port == nil {
		logger.Info("ReleasePort: Port is already closed.")
		return nil
	}

	logger.Info("ReleasePort: Closing serial port for external access...")
	handleDisconnect()
	logger.Info("ReleasePort: Serial port closed successfully.")
	return nil
}

// ResumeReconnect allows the connection manager to auto-reconnect again.
func ResumeReconnect() {
	portMutex.Lock()
	defer portMutex.Unlock()
	reconnectPaused = false
	logger.Info("ResumeReconnect: Auto-reconnect resumed.")
}

// IsReconnectPaused returns true if auto-reconnect is paused (e.g., for firmware flashing).
func IsReconnectPaused() bool {
	portMutex.Lock()
	defer portMutex.Unlock()
	return reconnectPaused
}

// --- Cache Management ---

func periodicCacheUpdater(initDone chan struct{}) {
	logger.Info("Periodic cache update task started. Waiting for initial signal...")
	<-initDone
	logger.Info("Initial signal received. Starting cache updates.")

	for {
		performCacheUpdate()
		time.Sleep(5 * time.Second)
	}
}

func performCacheUpdate() {
	logger.Debug("Performing on-demand cache update.")
	statusJSON, err := SendCommand(`{"get":"status"}`, false, 0)
	if err == nil {
		updateStatusCacheFromJSON(statusJSON)
	} else {
		logger.Warn("Failed to get status for cache update: %v", err)
	}

	conditionsJSON, err := SendCommand(`{"get":"sensors"}`, false, 0)
	if err == nil {
		updateConditionsCacheFromJSON(conditionsJSON)
	} else {
		logger.Warn("Failed to get conditions for cache update: %v", err)
	}
}

func updateStatusCacheFromJSON(statusJSON string) {
	var rootData map[string]interface{}
	// Unmarshal into generic map because we have mixed types ("status" object, "dm" array)
	if json.Unmarshal([]byte(statusJSON), &rootData) == nil {
		// Extract "status" block
		statusRaw, present := rootData["status"]
		if statusMap, ok := statusRaw.(map[string]interface{}); ok {
			Status.Lock()
			defer Status.Unlock()

			// Inject "dm" (Dew Mode) array into the status map so handlers can find it easily
			if dmVal, found := rootData["dm"]; found {
				statusMap["dm"] = dmVal
			} else {
				// Important: 'set' command responses don't include 'dm', but we need it for the UI.
				// Preserve the existing 'dm' from the cache if available.
				if Status.Data != nil {
					if existingDM, ok := Status.Data["dm"]; ok {
						statusMap["dm"] = existingDM
					}
				}
			}

			Status.Data = statusMap
			logger.Debug("Successfully updated status cache.")

			// Sync ActiveVoltageTarget from firmware report if available
			if adjVal, ok := Status.Data["adj"]; ok {
				if adjFloat, ok := adjVal.(float64); ok && adjFloat > 0 {
					VoltageMutex.Lock()
					ActiveVoltageTarget = adjFloat
					VoltageMutex.Unlock()
				}
			}
		} else if _, isString := statusRaw.(string); isString {
			// Some device commands (dry_sensor/reboot/factory_reset) send a one-line plain-text
			// acknowledgment that happens to reuse the "status" key for a string, not an object,
			// e.g. {"status":"starting SHT40 drying cycle"}. The opportunistic sniff in
			// ProcessCommands matches on the raw substring `"status":` regardless of which command
			// produced the line, so this is an expected, non-error shape - nothing to cache here.
			logger.Debug("Received device ack (not a status object): %s", statusJSON)
		} else if present {
			logger.Warn("Status JSON 'status' field has unexpected type: %T", statusRaw)
		} else {
			logger.Warn("Status JSON missing 'status' object")
		}
	} else {
		logger.Warn("Failed to unmarshal status JSON from device. Raw data: %s", statusJSON)
	}
}

func updateConditionsCacheFromJSON(conditionsJSON string) {
	var conditionsData map[string]interface{}
	if err := json.Unmarshal([]byte(conditionsJSON), &conditionsData); err == nil {
		Conditions.Lock()
		// "cl" is a plain 0/1 (see sensors.cpp), not a JSON bool - decodes as float64 into Go's
		// generic map. Missing key/nil map both read as 0, same "not active" default as before.
		newActiveRaw, _ := conditionsData["cl"].(float64)
		wasActiveRaw, _ := Conditions.Data["cl"].(float64)
		newActive := newActiveRaw >= 1
		wasActive := wasActiveRaw >= 1

		// Safety Monitor: computed proxy-side (not by the firmware) from the same reading, and
		// injected into this same map - it flows straight through to /api/v1/status alongside
		// "cl" with no new endpoint needed. Always computed regardless of any per-condition flag -
		// cheap, and each consumer (the notification below, the Alpaca IsSafe handler, the
		// frontend's warning dot) decides independently whether to act on it. See
		// computeSafetyStatus's doc comment for why this lives here rather than in the firmware.
		status := computeSafetyStatus(conditionsData)
		wasUIUnsafe, _ := Conditions.Data["unsafeUI"].(bool)
		conditionsData["unsafeUI"] = status.UIUnsafe
		conditionsData["unsafeAlpaca"] = status.AlpacaUnsafe

		Conditions.Data = conditionsData
		Conditions.LastUpdate = time.Now()
		Conditions.Unlock()

		// Edge, not level: only notify on an actual transition, not on every 5s poll tick that
		// happens to still be "active".
		if newActive != wasActive {
			if newActive {
				fireSafetyEvent("heaterLimitEngaged", "SV241 Heater Output Reduced", "Dew heater power was reduced because the total input current is approaching the configured limit.")
			} else {
				fireSafetyEvent("heaterLimitCleared", "SV241 Heater Output Restored", "Total input current dropped back below the configured limit - dew heater power is no longer being reduced.")
			}
		}
		// No extra gate needed here - each condition's own Notify flag already decided whether it
		// could contribute to status.UIUnsafe at all (see computeSafetyStatus).
		if status.UIUnsafe != wasUIUnsafe {
			notifySafetyStatusChange(status.UIUnsafe, status.UIReason)
		}

		logMemoryStatus(conditionsData)
		logger.Debug("Successfully updated conditions cache.")
	} else {
		logger.Warn("Failed to unmarshal conditions JSON from device. Raw data: %s", conditionsJSON)
	}
}

// safetyMetricExtractors maps a config.SafetyCondition.Metric to a function that reads the
// corresponding live value out of conditionsData, converting units where the cached value isn't
// already in the unit a user would enter a threshold in (only "current": cached in mA by the
// firmware, compared/displayed in A everywhere else - see handlers.go's getswitchvalue and
// LiveTelemetry.vue).
var safetyMetricExtractors = map[string]func(map[string]interface{}) (float64, bool){
	"voltage":     func(d map[string]interface{}) (float64, bool) { v, ok := d["v"].(float64); return v, ok },
	"current":     func(d map[string]interface{}) (float64, bool) { v, ok := d["i"].(float64); return v / 1000.0, ok },
	"power":       func(d map[string]interface{}) (float64, bool) { v, ok := d["p"].(float64); return v, ok },
	"ambientTemp": func(d map[string]interface{}) (float64, bool) { v, ok := d["t_amb"].(float64); return v, ok },
	"humidity":    func(d map[string]interface{}) (float64, bool) { v, ok := d["h_amb"].(float64); return v, ok },
	"dewPoint":    func(d map[string]interface{}) (float64, bool) { v, ok := d["d"].(float64); return v, ok },
	"lensTemp":    func(d map[string]interface{}) (float64, bool) { v, ok := d["t_lens"].(float64); return v, ok },
	"lensTemp2":   func(d map[string]interface{}) (float64, bool) { v, ok := d["t_lens2"].(float64); return v, ok },
}

// safetyMetricLabels gives each metric a human-readable name and unit, used to build the
// notification message naming which condition tripped.
var safetyMetricLabels = map[string]struct{ Name, Unit string }{
	"voltage":     {"Voltage", "V"},
	"current":     {"Current", "A"},
	"power":       {"Power", "W"},
	"ambientTemp": {"Ambient Temperature", "°C"},
	"humidity":    {"Humidity", "%"},
	"dewPoint":    {"Dew Point", "°C"},
	"lensTemp":    {"Lens Temperature", "°C"},
	"lensTemp2":   {"Lens Temperature 2", "°C"},
}

// booleanSafetyMetrics are conditions with no user-configurable operator/threshold - tripped
// exactly when a live boolean flag is true. Unlike safetyMetricExtractors' numeric conditions,
// these only ever feed AlpacaUnsafe: their Notify flag (if set) is handled separately, at the
// exact moment of the underlying transition (see fireSafetyEvent, called from
// updateConditionsCacheFromJSON's heater block), so each fires its own specific, edge-triggered
// message instead of a generic aggregated one.
var booleanSafetyMetrics = map[string]func(map[string]interface{}) (bool, bool){
	// "cl" is a plain 0/1 (see sensors.cpp), not a JSON bool - decodes as float64.
	"heaterLimitEngaged": func(d map[string]interface{}) (bool, bool) { v, ok := d["cl"].(float64); return v >= 1, ok },
}

func evaluateOperator(op string, value, threshold float64) bool {
	switch op {
	case ">":
		return value > threshold
	case ">=":
		return value >= threshold
	case "<":
		return value < threshold
	case "<=":
		return value <= threshold
	}
	return false
}

// fireSafetyEvent dispatches a notification for a discrete event condition (e.g. "connectionLost")
// if - and only if - that exact metric appears in SafetyMonitorConditions with Notify set. Unlike
// computeSafetyStatus's threshold conditions (evaluated continuously against live sensor data),
// these fire once, at the exact moment the underlying event happens (connect/disconnect, heater
// limit engage/clear) - the caller already knows the transition occurred.
func fireSafetyEvent(metric, title, message string) {
	for _, cond := range config.Get().SafetyMonitorConditions {
		if cond.Metric == metric && cond.Notify {
			notify.Dispatch(notify.Notification{Title: title, Message: message})
			return
		}
	}
}

// applyConnectionLostSafetyState force-sets the cached ASCOM SafetyMonitor state to unsafe if the
// user opted "Connection: Lost" into Include in Safety Monitor. Necessary because polling (and
// therefore computeSafetyStatus) stops entirely while disconnected - without this, IsSafe would
// keep reporting whatever it last computed before the connection dropped. Self-corrects: the next
// successful poll after reconnecting overwrites unsafeAlpaca with a fresh computeSafetyStatus
// result, same as any other transition. Called from handleDisconnect(), which runs under
// portMutex - Conditions has its own separate RWMutex, and this is the only place that acquires
// both, always in this order, so there's no reverse-order deadlock risk with
// updateConditionsCacheFromJSON (which only ever takes the Conditions lock).
func applyConnectionLostSafetyState() {
	for _, cond := range config.Get().SafetyMonitorConditions {
		if cond.Metric == "connectionLost" && cond.IncludeInSafetyMonitor {
			Conditions.Lock()
			if Conditions.Data == nil {
				Conditions.Data = map[string]interface{}{}
			}
			Conditions.Data["unsafeAlpaca"] = true
			Conditions.Unlock()
			return
		}
	}
}

// SafetyStatus is the result of evaluating every configured SafetyMonitorConditions entry against
// the just-received sensor reading, split by which of a condition's two independent flags
// (Notify/IncludeInSafetyMonitor) it satisfies. UIUnsafe/UIReason feed the desktop notification
// and Live Telemetry's warning dot; AlpacaUnsafe/AlpacaReason feed the ASCOM SafetyMonitor
// device's IsSafe. A condition with neither flag set is skipped entirely (it reports to nothing).
type SafetyStatus struct {
	UIUnsafe     bool
	UIReason     string
	AlpacaUnsafe bool
	AlpacaReason string
}

// computeSafetyStatus evaluates every configured condition once, OR'ing matches into each of the
// two channels independently - the first match for a given channel wins and names that channel's
// reason. An unrecognized metric name or a reading that's currently missing/unparseable is
// skipped rather than treated as a match.
//
// Computed here rather than in firmware: every consumer (desktop notification, UI indicator, the
// Alpaca SafetyMonitor device) is proxy/UI-side already, and the proxy already receives every one
// of these readings on every poll - no firmware change or reflash needed for a pure alerting
// feature that doesn't need to survive the proxy itself being gone.
func computeSafetyStatus(conditionsData map[string]interface{}) SafetyStatus {
	var status SafetyStatus
	for _, cond := range config.Get().SafetyMonitorConditions {
		if boolExtractor, ok := booleanSafetyMetrics[cond.Metric]; ok {
			if cond.IncludeInSafetyMonitor && !status.AlpacaUnsafe {
				if tripped, ok := boolExtractor(conditionsData); ok && tripped {
					status.AlpacaUnsafe, status.AlpacaReason = true, "Heater current-limit is currently engaged"
				}
			}
			continue
		}
		if !cond.Notify && !cond.IncludeInSafetyMonitor {
			continue // reports to nothing - not worth evaluating
		}
		extractor, ok := safetyMetricExtractors[cond.Metric]
		if !ok {
			continue
		}
		value, ok := extractor(conditionsData)
		if !ok {
			continue
		}
		if !evaluateOperator(cond.Operator, value, cond.Threshold) {
			continue
		}
		label := safetyMetricLabels[cond.Metric]
		reason := fmt.Sprintf("%s is %.1f%s (condition: %s %s %.1f%s)", label.Name, value, label.Unit, label.Name, cond.Operator, cond.Threshold, label.Unit)
		if cond.Notify && !status.UIUnsafe {
			status.UIUnsafe, status.UIReason = true, reason
		}
		if cond.IncludeInSafetyMonitor && !status.AlpacaUnsafe {
			status.AlpacaUnsafe, status.AlpacaReason = true, reason
		}
	}
	return status
}

func notifySafetyStatusChange(unsafe bool, reason string) {
	if unsafe {
		notify.Dispatch(notify.Notification{
			Title:    "SV241 Unsafe",
			Message:  reason,
			Severity: "critical",
		})
	} else {
		notify.Dispatch(notify.Notification{
			Title:    "SV241 Safe",
			Message:  "All configured safety conditions are back within range.",
			Severity: "info",
		})
	}
}

func FetchFirmwareVersion() {
	// This function is now called as a goroutine after the main loops have started.
	// We wait a moment to ensure the connection is stable and other tasks are running.
	time.Sleep(3 * time.Second)

	logger.Info("Requesting firmware version from device...")
	resp, err := SendCommand(`{"get":"version"}`, false, 0)
	if err != nil {
		logger.Warn("Could not get firmware version: %v", err)
		return
	}

	var versionResponse struct {
		Version string `json:"version"`
		Mac     string `json:"mac"`
	}
	if err := json.Unmarshal([]byte(resp), &versionResponse); err != nil {
		logger.Warn("Could not parse firmware version response: %v", err)
		return
	}
	firmwareVersionMu.Lock()
	firmwareVersion = versionResponse.Version
	firmwareVersionMu.Unlock()
	logger.Info("Firmware version: %s", versionResponse.Version)

	// Older firmware builds don't report "mac" yet - SetActiveDeviceSerial no-ops on "" rather
	// than clobbering whatever profile (if any) was already active.
	config.SetActiveDeviceSerial(versionResponse.Mac)

	FetchI2CDiagnostics()
}

// FetchI2CDiagnostics asks the firmware for its I2C bus snapshot and writes it to the log, so
// "voltage/current/ambient show 0" can be traced to a stuck bus or a missing sensor.
// Older firmware doesn't know the command; that is only a debug line.
func FetchI2CDiagnostics() {
	resp, err := SendCommand(`{"get":"i2c"}`, false, 0)
	if err != nil {
		logger.Debug("Could not get I2C diagnostics: %v", err)
		return
	}
	msg, problem, err := formatI2CDiag(resp)
	if err != nil {
		logger.Debug("I2C diagnostics not available: %v", err)
		return
	}
	if problem {
		logger.Warn("%s", msg)
	} else {
		logger.Info("%s", msg)
	}
}

// formatI2CDiag turns the firmware's {"get":"i2c"} reply into a log line. problem is true when a
// line is low, a sensor is currently missing or no address answers.
func formatI2CDiag(resp string) (msg string, problem bool, err error) {
	var r struct {
		Error string `json:"error"`
		I2C   *struct {
			SDA     int   `json:"sda"`
			SCL     int   `json:"scl"`
			Found   []int `json:"found"`
			BootIna int   `json:"boot_ina"`
			BootSht int   `json:"boot_sht"`
			Ina     int   `json:"ina"`
			Sht     int   `json:"sht"`
			Retries int   `json:"retries"`
		} `json:"i2c"`
	}
	if err := json.Unmarshal([]byte(resp), &r); err != nil {
		return "", false, fmt.Errorf("invalid I2C diagnostics response: %w", err)
	}
	if r.I2C == nil {
		if r.Error != "" {
			return "", false, fmt.Errorf("device reported error: %s", r.Error)
		}
		return "", false, errors.New("response has no i2c object")
	}
	d := r.I2C
	level := func(v int) string {
		if v != 0 {
			return "high"
		}
		return "low"
	}
	addrs := "none"
	if len(d.Found) > 0 {
		parts := make([]string, len(d.Found))
		for i, a := range d.Found {
			parts[i] = fmt.Sprintf("0x%02X", a)
		}
		addrs = strings.Join(parts, ", ")
	}
	sensor := func(name string, now, boot int) string {
		switch {
		case now == 0:
			return name + "=missing"
		case boot == 0:
			return name + "=ok (missing at boot)"
		}
		return name + "=ok"
	}
	msg = fmt.Sprintf("I2C diagnostics: SDA=%s SCL=%s, responding: %s, %s, %s, retries=%d",
		level(d.SDA), level(d.SCL), addrs, sensor("INA219", d.Ina, d.BootIna),
		sensor("SHT40", d.Sht, d.BootSht), d.Retries)
	problem = d.SDA == 0 || d.SCL == 0 || d.Ina == 0 || d.Sht == 0 || len(d.Found) == 0
	return msg, problem, nil
}

func logMemoryStatus(data map[string]interface{}) {
	getFloat := func(key string) float64 {
		if val, ok := data[key]; ok {
			if fVal, ok := val.(float64); ok {
				return fVal
			}
		}
		return 0
	}

	currentHeapFree := getFloat("hf")
	currentHeapMinFree := getFloat("hmf")
	currentHeapMaxAlloc := getFloat("hma")
	currentHeapSize := getFloat("hs")

	valuesChanged := currentHeapFree != lastLoggedHeapFree ||
		currentHeapMinFree != lastLoggedHeapMinFree ||
		currentHeapMaxAlloc != lastLoggedHeapMaxAlloc ||
		currentHeapSize != lastLoggedHeapSize

	timeForcedLog := time.Since(lastMemoryLogTime) > 2*time.Minute

	if valuesChanged || timeForcedLog {
		logger.Debug("ESP32 Heap Status: Size=%.0f, Free=%.0f, MinFree=%.0f, MaxAlloc=%.0f",
			currentHeapSize, currentHeapFree, currentHeapMinFree, currentHeapMaxAlloc)

		lastLoggedHeapFree = currentHeapFree
		lastLoggedHeapMinFree = currentHeapMinFree
		lastLoggedHeapMaxAlloc = currentHeapMaxAlloc
		lastLoggedHeapSize = currentHeapSize
		lastMemoryLogTime = time.Now()
	}
}
