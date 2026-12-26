package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sv241pro-alpaca-proxy/internal/logger"
	"sync"

	"github.com/google/uuid"
)

// DefaultDiscoveryPort is the Alpaca discovery port every client broadcasts to unless told
// otherwise (ASCOM Alpaca API Reference 5.8.1).
const DefaultDiscoveryPort = 32227

// defaultListenAddress returns the platform-specific default listen address.
// On Linux (typically headless servers/Astro-Pi), we default to 0.0.0.0 for network access.
// On Windows, we default to 127.0.0.1 (localhost only) for security.
func defaultListenAddress() string {
	if runtime.GOOS == "linux" {
		return "0.0.0.0"
	}
	return "127.0.0.1"
}

// DeviceProfile holds settings that belong to a specific physical SV241 box (identified by its
// factory MAC address, see SetActiveDeviceSerial) rather than to this proxy installation. Keeping
// these keyed by device rather than flat means swapping which box is plugged into this computer -
// or moving a box to a different computer's proxy install via Backup/Restore - carries the right
// names with it instead of leaving them behind.
type DeviceProfile struct {
	RigName                string            `json:"rigName"` // User-facing label shown instead of the raw MAC
	SwitchNames            map[string]string `json:"switchNames"`
	LensTempName           string            `json:"lensTempName"`
	LensTemp2Name          string            `json:"lensTemp2Name"`
	HeaterAutoEnableLeader map[string]bool   `json:"heaterAutoEnableLeader"`
	WeatherSourcePriority  map[string]string `json:"weatherSourcePriority"`
}

// SafetyCondition is one row in ProxyConfig.SafetyMonitorConditions - "if <Metric> <Operator>
// <Threshold>, this condition is tripped". Operator is one of ">", ">=", "<", "<=" (see
// internal/serial's evaluateOperator). Metric is one of the keys in that package's
// safetyMetricExtractors (e.g. "voltage", "current", "ambientTemp"). Notify and
// IncludeInSafetyMonitor are independent: a condition can fire a desktop notification without
// affecting ASCOM IsSafe (e.g. "humidity too high" as an informational heads-up), affect IsSafe
// without notifying, or both.
type SafetyCondition struct {
	Metric                 string  `json:"metric"`
	Operator               string  `json:"operator"`
	Threshold              float64 `json:"threshold"`
	Notify                 bool    `json:"notify"`
	IncludeInSafetyMonitor bool    `json:"includeInSafetyMonitor"`
}

// ProxyConfig stores configuration specific to the Go proxy itself.
type ProxyConfig struct {
	SerialPortName string `json:"serialPortName"`
	AutoDetectPort bool   `json:"autoDetectPort"`
	NetworkPort    int    `json:"networkPort"`
	ListenAddress  string `json:"listenAddress"`
	LogLevel       string `json:"logLevel"`

	// DeviceProfiles holds the per-box settings below, keyed by device MAC address (see
	// SetActiveDeviceSerial). SwitchNames/LensTempName/HeaterAutoEnableLeader/WeatherSourcePriority
	// are kept as top-level fields too, but only as a live mirror of whichever device is currently
	// active (see applyActiveProfileLocked/syncActiveProfileFromFlatLocked) - every read/write
	// call site elsewhere in the codebase keeps using them exactly as before, unaware that a
	// specific box is involved at all. Access DeviceProfiles itself only through the Get*/Set*
	// accessors below, never directly - same concurrency hazard as the map fields it contains.
	DeviceProfiles         map[string]DeviceProfile `json:"deviceProfiles"`
	SwitchNames            map[string]string        `json:"switchNames"`
	HeaterAutoEnableLeader map[string]bool          `json:"heaterAutoEnableLeader"`

	HistoryRetentionNights     int    `json:"historyRetentionNights"`
	TelemetryInterval          int    `json:"telemetryInterval"`          // Seconds
	EnableAlpacaVoltageControl bool   `json:"enableAlpacaVoltageControl"` // Allow voltage control via Alpaca
	EnableAlpacaDiscovery      bool   `json:"enableAlpacaDiscovery"`      // Respond to Alpaca UDP discovery packets
	DiscoveryPort              int    `json:"discoveryPort"`              // UDP port for Alpaca discovery (default 32227, user-configurable per Alpaca API Reference 5.8.1)
	EnableMasterPower          bool   `json:"enableMasterPower"`          // Show Master Power switch
	ReportPendingOffAsOff      bool   `json:"reportPendingOffAsOff"`      // Answer ASCOM clients "off" while a delayed switch-off is still counting down (default: report the actual state)
	AlwaysShowLensTemp         bool   `json:"alwaysShowLensTemp"`         // Always expose Lens Temp switch regardless of PID mode
	LensTempName               string `json:"lensTempName"`               // Custom name for Lens Temp sensor check
	LensTemp2Name              string `json:"lensTemp2Name"`              // Custom name for the second Lens Temp sensor (dew heater 2)
	FirstRunComplete           bool   `json:"firstRunComplete"`           // Onboarding wizard completed

	// Automatic Backups (see internal/backup) - a full config+firmware snapshot written to
	// <config dir>/backups/ every time the SV241 connects, and at least once every 24h while it
	// stays connected.
	EnableAutoBackup         bool `json:"enableAutoBackup"`         // Master on/off switch
	AutoBackupRetentionCount int  `json:"autoBackupRetentionCount"` // Keep this many automatic backups; <=0 means keep all

	// Weather Service (Open-Meteo)
	EnableWeatherService  bool              `json:"enableWeatherService"`
	WeatherLatitude       float64           `json:"weatherLatitude"`
	WeatherLongitude      float64           `json:"weatherLongitude"`
	WeatherModel          string            `json:"weatherModel"`          // best_match, icon_seamless, etc.
	WeatherInterval       int               `json:"weatherInterval"`       // Minutes
	WeatherSourcePriority map[string]string `json:"weatherSourcePriority"` // metric -> hardware|internet|hybrid
	// LogWeatherToTelemetry: opt-in, off by default. Stamps every telemetry_log row with the
	// currently cached Open-Meteo reading (see internal/weather) alongside the SV241's own sensors,
	// so the two can be compared over days in the Data Explorer/CSV export - e.g. to sanity-check a
	// suspected SHT40 drift against an independent (if imperfect) reference.
	LogWeatherToTelemetry bool `json:"logWeatherToTelemetry"`

	// Safety Monitor (see internal/serial's computeSafetyStatus): a list of conditions, both
	// numeric-threshold ones (voltage, temperature, etc.) and discrete events (connection
	// lost/restored, heater current-limit engaged/cleared - metrics "connectionLost",
	// "connectionRestored", "heaterLimitEngaged", "heaterLimitCleared"). Each condition
	// independently decides whether it fires a notification (SafetyCondition.Notify) and/or
	// counts toward the ASCOM SafetyMonitor device's IsSafe (SafetyCondition.IncludeInSafetyMonitor)
	// - e.g. "humidity too high" can be notification-only while "voltage critically low" also
	// aborts a N.I.N.A. sequence. Proxy-side, not firmware - every consumer is already proxy/UI-side,
	// no reflash needed. An empty list, or one where nothing has IncludeInSafetyMonitor set,
	// disables ASCOM exposure entirely.
	SafetyMonitorConditions []SafetyCondition `json:"safetyMonitorConditions"`

	// AlpacaUniqueIDs is the ASCOM UniqueID advertised for each hosted Alpaca device through
	// /management/v1/configureddevices. It identifies this install, not a setting: HandlePostSettings
	// and applyBackupRestore deliberately never copy it, so restoring a backup onto another machine
	// doesn't clone this box's identity. Use GetAlpacaUniqueIDs/RegenerateAlpacaUniqueIDs rather than
	// touching it directly.
	AlpacaUniqueIDs AlpacaDeviceIDs `json:"alpacaUniqueIds"`
}

// AlpacaDeviceIDs holds the ASCOM UniqueID of each Alpaca device type the proxy hosts.
type AlpacaDeviceIDs struct {
	Switch              string `json:"switch"`
	ObservingConditions string `json:"observingConditions"`
	SafetyMonitor       string `json:"safetyMonitor"`
}

// legacyAlpacaUniqueIDs are the IDs that were hard-coded in internal/alpaca before they became
// configurable. Any config written before the alpacaUniqueIds key existed is seeded with these, so
// ASCOM clients (N.I.N.A. etc.) that already know this proxy keep seeing the same devices. The
// ObservingConditions value isn't a valid GUID (it contains 'g'), but is kept verbatim for that
// same reason - ASCOM's UniqueID is an opaque string. Every SV241 install shares these, which is
// why the Proxy tab offers RegenerateAlpacaUniqueIDs for networks with more than one box.
var legacyAlpacaUniqueIDs = AlpacaDeviceIDs{
	Switch:              "a7f5a59c-f5d3-47f5-a59c-f5d347f5a59c",
	ObservingConditions: "b8g6b69d-g6e4-58g6-b69d-g6e458g6b69d",
	SafetyMonitor:       "c9a1d3e5-1234-4a5b-9c8d-7e6f5a4b3c2d",
}

// IsLegacy reports whether ids are exactly the IDs shared by every pre-upgrade SV241 install.
func (ids AlpacaDeviceIDs) IsLegacy() bool {
	return ids == legacyAlpacaUniqueIDs
}

// ensureAlpacaUniqueIDs fills any blank ID with a fresh UUID v4, leaving existing values alone.
// Reports whether anything changed (so the caller knows to save).
func ensureAlpacaUniqueIDs(ids *AlpacaDeviceIDs) bool {
	changed := false
	for _, id := range []*string{&ids.Switch, &ids.ObservingConditions, &ids.SafetyMonitor} {
		if strings.TrimSpace(*id) == "" {
			*id = uuid.NewString()
			changed = true
		}
	}
	return changed
}

// CombinedConfig defines the structure for a full backup file.
type CombinedConfig struct {
	ProxyConfig    *ProxyConfig    `json:"proxyConfig"`
	FirmwareConfig json.RawMessage `json:"firmwareConfig"`
	// FirmwareConfigSerial is the MAC of whichever device FirmwareConfig was actually captured
	// from, so a restore can warn before applying one box's on-device settings (calibration
	// offsets, heater config, power startup states, etc.) to a *different* physical box. "" for
	// backups made before this field existed - treated as "unknown, can't verify" at restore
	// time, same as a genuine mismatch.
	FirmwareConfigSerial string `json:"firmwareConfigSerial,omitempty"`
}

// PowerStartupStates defines the startup state of standard switches.
// 0: Off, 1: On, 2: Disabled
type PowerStartupStates struct {
	DC1     int `json:"d1"`
	DC2     int `json:"d2"`
	DC3     int `json:"d3"`
	DC4     int `json:"d4"`
	DC5     int `json:"d5"`
	USBC12  int `json:"u12"`
	USB345  int `json:"u34"`
	AdjConv int `json:"adj"`
}

// SwitchMapMutex protects concurrent access to SwitchIDMap and ShortSwitchKeyByID.
var SwitchMapMutex sync.RWMutex

// ProxyConfigMutex protects concurrent access to the map-valued fields of the ProxyConfig
// singleton (SwitchNames, HeaterAutoEnableLeader, WeatherSourcePriority) - config.Get() returns a
// bare pointer with no synchronization of its own, and HandlePostSettings (re)assigns these maps
// wholesale from an HTTP handler goroutine while other goroutines read them concurrently. Use the
// Get*/Set* accessors below rather than accessing these map fields directly - a concurrent map
// read racing a write is not just a data race but can trigger Go's fatal "concurrent map read and
// write" runtime error, crashing the process.
var ProxyConfigMutex sync.RWMutex

// GetSwitchName returns the custom display name for a switch's internal key, thread-safely.
func GetSwitchName(internalName string) string {
	ProxyConfigMutex.RLock()
	defer ProxyConfigMutex.RUnlock()
	return Get().SwitchNames[internalName]
}

// SetSwitchName sets the custom display name for a switch's internal key, thread-safely.
func SetSwitchName(internalName, displayName string) {
	ProxyConfigMutex.Lock()
	defer ProxyConfigMutex.Unlock()
	conf := Get()
	conf.SwitchNames[internalName] = displayName
	syncActiveProfileFromFlatLocked(conf)
}

// GetInternalNameForDisplayName reverse-looks-up which switch's internal key currently carries
// displayName as its custom SwitchNames entry (for the currently active device). Since
// SwitchNames only ever contains entries for currently-active switches (see
// PruneInactiveSwitchNames), a disabled switch's old name is never found here either - the
// lookup fails exactly the way it should. Used by the "DelayedOn"/"DelayedOff" custom ASCOM
// Actions to resolve the display name a user actually sees in their client into the internal key
// the rest of this file already understands.
func GetInternalNameForDisplayName(displayName string) (string, bool) {
	ProxyConfigMutex.RLock()
	defer ProxyConfigMutex.RUnlock()
	for internalName, name := range Get().SwitchNames {
		if name == displayName {
			return internalName, true
		}
	}
	return "", false
}

// reservedIdentifiersExcluding returns every switch's long AND short key except internalName's
// own - the set of strings internalName must NOT be renamed to, since any of them would make
// that other switch's identifier ambiguous between "its own key" and "someone else's custom
// name". See ValidateSwitchNames.
func reservedIdentifiersExcluding(internalName string) map[string]bool {
	reserved := make(map[string]bool, len(ShortSwitchIDMap)*2)
	for long, short := range ShortSwitchIDMap {
		if long == internalName {
			continue // a switch may always be named its own key - that's just the unmodified default
		}
		reserved[long] = true
		reserved[short] = true
	}
	return reserved
}

// ValidateSwitchNames rejects a proposed SwitchNames map if any entry's display name collides
// with a DIFFERENT switch's own long or short key. Call this before SetProxyMaps persists a new
// SwitchNames map (see HandlePostSettings) - keeps name->switch lookups (e.g.
// GetInternalNameForDisplayName) unambiguous by construction, rather than needing to guess at
// lookup time.
func ValidateSwitchNames(switchNames map[string]string) error {
	for internalName, displayName := range switchNames {
		if reservedIdentifiersExcluding(internalName)[displayName] {
			return fmt.Errorf("name %q for %q conflicts with another switch's identifier", displayName, internalName)
		}
	}
	return nil
}

// SetLensTempName sets the custom display name for the Lens Temp sensor check, thread-safely. Use
// this instead of assigning conf.LensTempName directly - a direct assignment would skip syncing
// the change into the active device's profile (see syncActiveProfileFromFlatLocked).
func SetLensTempName(name string) {
	ProxyConfigMutex.Lock()
	defer ProxyConfigMutex.Unlock()
	conf := Get()
	conf.LensTempName = name
	syncActiveProfileFromFlatLocked(conf)
}

// SetLensTemp2Name is SetLensTempName for the second lens temperature sensor.
func SetLensTemp2Name(name string) {
	ProxyConfigMutex.Lock()
	defer ProxyConfigMutex.Unlock()
	conf := Get()
	conf.LensTemp2Name = name
	syncActiveProfileFromFlatLocked(conf)
}

// GetHeaterAutoEnableLeader returns whether auto-enabling the leader is on for a follower heater
// key, thread-safely.
func GetHeaterAutoEnableLeader(followerKey string) bool {
	ProxyConfigMutex.RLock()
	defer ProxyConfigMutex.RUnlock()
	return Get().HeaterAutoEnableLeader[followerKey]
}

// GetWeatherSourcePriority returns the configured source priority for a weather metric,
// thread-safely.
func GetWeatherSourcePriority(metric string) string {
	ProxyConfigMutex.RLock()
	defer ProxyConfigMutex.RUnlock()
	return Get().WeatherSourcePriority[metric]
}

// SetProxyMaps atomically replaces SwitchNames, HeaterAutoEnableLeader, and WeatherSourcePriority
// on the ProxyConfig singleton. Use this from HandlePostSettings/backup-restore instead of
// assigning conf.SwitchNames = ... etc. directly, which would race concurrent readers.
func SetProxyMaps(switchNames map[string]string, heaterAutoEnableLeader map[string]bool, weatherSourcePriority map[string]string) {
	ProxyConfigMutex.Lock()
	defer ProxyConfigMutex.Unlock()
	conf := Get()
	if switchNames != nil {
		conf.SwitchNames = switchNames
	}
	if heaterAutoEnableLeader != nil {
		conf.HeaterAutoEnableLeader = heaterAutoEnableLeader
	}
	if weatherSourcePriority != nil {
		conf.WeatherSourcePriority = weatherSourcePriority
	}
	syncActiveProfileFromFlatLocked(conf)
}

// PruneInactiveSwitchNames removes any SwitchNames entry whose key is not in activeKeys, for both
// the flat mirror field and the currently active device's own DeviceProfiles entry - called by
// serial.SyncFirmwareConfig() after it rebuilds SwitchIDMap, so a switch/sensor that becomes
// disabled doesn't leave a stale display name behind forever (previously it did - the map was
// only ever added to, never pruned). No-op for every other known device - this proxy process has
// no current activity information for a box that isn't connected right now.
func PruneInactiveSwitchNames(activeKeys map[string]bool) {
	ProxyConfigMutex.Lock()
	defer ProxyConfigMutex.Unlock()
	conf := Get()
	changed := false
	for k := range conf.SwitchNames {
		if !activeKeys[k] {
			delete(conf.SwitchNames, k)
			changed = true
		}
	}
	if changed {
		syncActiveProfileFromFlatLocked(conf)
	}
}

// SetDeviceProfiles atomically replaces every known device's profile, e.g. when restoring a full
// backup - this is what makes a backup taken on one computer carry every box's names correctly to
// another. Re-applies whichever device is currently active from the newly-restored data
// afterwards, since the restored map may not even contain an entry for it yet.
func SetDeviceProfiles(profiles map[string]DeviceProfile) {
	ProxyConfigMutex.Lock()
	defer ProxyConfigMutex.Unlock()
	if profiles == nil {
		return
	}
	conf := Get()
	conf.DeviceProfiles = profiles
	if activeDeviceSerial != "" {
		if profile, exists := conf.DeviceProfiles[activeDeviceSerial]; exists {
			applyActiveProfileLocked(conf, profile)
		}
	}
}

// GetActiveDeviceSerial returns the MAC address of whichever SV241 box is currently connected, or
// "" if none has connected yet this run. Thread-safe.
func GetActiveDeviceSerial() string {
	ProxyConfigMutex.RLock()
	defer ProxyConfigMutex.RUnlock()
	return activeDeviceSerial
}

// GetActiveRigName returns the user-facing label for the currently active device's profile, or ""
// if no device is active yet. Thread-safe.
func GetActiveRigName() string {
	ProxyConfigMutex.RLock()
	defer ProxyConfigMutex.RUnlock()
	if activeDeviceSerial == "" {
		return ""
	}
	return Get().DeviceProfiles[activeDeviceSerial].RigName
}

// GetRigNameForSerial returns the rig name for an arbitrary (not necessarily currently active)
// device serial, or "" if that serial has no known profile or no rig name set. Used to label
// historical telemetry by whichever device actually recorded it, rather than whichever device
// happens to be connected right now - see GetActiveRigName for that. Thread-safe.
func GetRigNameForSerial(serial string) string {
	ProxyConfigMutex.RLock()
	defer ProxyConfigMutex.RUnlock()
	if serial == "" {
		return ""
	}
	return Get().DeviceProfiles[serial].RigName
}

// GetDeviceProfile returns a copy of the stored DeviceProfile for serial, or a zero-value
// DeviceProfile if none exists yet. Thread-safe. Use this instead of reading conf.DeviceProfiles
// directly (see that field's doc comment) - e.g. internal/profiles uses it to capture only the
// one device's settings a Profile should contain, deliberately never the whole map.
func GetDeviceProfile(serial string) DeviceProfile {
	ProxyConfigMutex.RLock()
	defer ProxyConfigMutex.RUnlock()
	if serial == "" {
		return DeviceProfile{}
	}
	return Get().DeviceProfiles[serial]
}

// SetActiveRigName sets the user-facing label for the currently active device's profile. No-op if
// no device is active yet. Thread-safe.
func SetActiveRigName(name string) {
	ProxyConfigMutex.Lock()
	defer ProxyConfigMutex.Unlock()
	if activeDeviceSerial == "" {
		return
	}
	conf := Get()
	profile := conf.DeviceProfiles[activeDeviceSerial]
	profile.RigName = name
	conf.DeviceProfiles[activeDeviceSerial] = profile
}

// SetActiveDeviceSerial records which physical box is currently connected (keyed by the MAC
// address the firmware reports in {"get":"version"}) and switches the flat mirror fields
// (SwitchNames, LensTempName, HeaterAutoEnableLeader, WeatherSourcePriority) over to that device's
// own profile - every other accessor in this file keeps reading/writing those same flat fields
// unaware a specific box is involved at all. Called once per successful connection by the serial
// package, right after the device's MAC is read back.
//
// The very first device this install ever sees inherits whatever the flat fields already held
// (DeviceProfiles is empty at that point) - this is the upgrade path for existing single-box
// users, who should see their existing names completely unchanged. Any device after that starts
// from the same clean defaults Load() gives a brand new install, rather than inheriting an
// unrelated box's custom names.
func SetActiveDeviceSerial(serial string) {
	ProxyConfigMutex.Lock()
	defer ProxyConfigMutex.Unlock()
	if serial == "" || serial == activeDeviceSerial {
		return
	}
	activeDeviceSerial = serial
	conf := Get()
	if conf.DeviceProfiles == nil {
		conf.DeviceProfiles = make(map[string]DeviceProfile)
	}
	profile, exists := conf.DeviceProfiles[serial]
	if !exists {
		if len(conf.DeviceProfiles) == 0 {
			profile = DeviceProfile{
				SwitchNames:            conf.SwitchNames,
				LensTempName:           conf.LensTempName,
				LensTemp2Name:          conf.LensTemp2Name,
				HeaterAutoEnableLeader: conf.HeaterAutoEnableLeader,
				WeatherSourcePriority:  conf.WeatherSourcePriority,
			}
		} else {
			profile = newDefaultDeviceProfile()
		}
		conf.DeviceProfiles[serial] = profile
	}
	applyActiveProfileLocked(conf, profile)
	logger.Info("Active device profile: serial=%s, rigName=%q", serial, profile.RigName)
	go func() {
		if err := Save(); err != nil {
			logger.Error("Failed to save proxy config after switching active device profile: %v", err)
		}
	}()
}

// applyActiveProfileLocked copies a device profile's fields onto the flat mirror fields. Caller
// must hold ProxyConfigMutex.
func applyActiveProfileLocked(conf *ProxyConfig, profile DeviceProfile) {
	conf.SwitchNames = profile.SwitchNames
	conf.LensTempName = profile.LensTempName
	conf.LensTemp2Name = profile.LensTemp2Name
	conf.HeaterAutoEnableLeader = profile.HeaterAutoEnableLeader
	conf.WeatherSourcePriority = profile.WeatherSourcePriority
}

// syncActiveProfileFromFlatLocked writes the flat mirror fields back into the active device's
// entry in DeviceProfiles, so a change made through any of the Get*/Set* accessors above actually
// persists per-box instead of only updating the transient mirror. No-op if no device has connected
// yet (activeDeviceSerial == "") - the flat fields still work as a plain fallback in that case,
// exactly as they did before this feature existed, and get adopted as the first profile the moment
// a device does connect (see SetActiveDeviceSerial). Caller must hold ProxyConfigMutex.
func syncActiveProfileFromFlatLocked(conf *ProxyConfig) {
	if activeDeviceSerial == "" {
		return
	}
	if conf.DeviceProfiles == nil {
		conf.DeviceProfiles = make(map[string]DeviceProfile)
	}
	conf.DeviceProfiles[activeDeviceSerial] = DeviceProfile{
		RigName:                conf.DeviceProfiles[activeDeviceSerial].RigName,
		SwitchNames:            conf.SwitchNames,
		LensTempName:           conf.LensTempName,
		LensTemp2Name:          conf.LensTemp2Name,
		HeaterAutoEnableLeader: conf.HeaterAutoEnableLeader,
		WeatherSourcePriority:  conf.WeatherSourcePriority,
	}
}

// newDefaultDeviceProfile builds a fresh profile using the same defaults Load() gives a brand new
// install - used for every device profile after the very first one (see SetActiveDeviceSerial).
func newDefaultDeviceProfile() DeviceProfile {
	SwitchMapMutex.RLock()
	switchNames := make(map[string]string, len(SwitchIDMap))
	for _, internalName := range SwitchIDMap {
		switchNames[internalName] = internalName
	}
	SwitchMapMutex.RUnlock()
	return DeviceProfile{
		SwitchNames: switchNames,
		HeaterAutoEnableLeader: map[string]bool{
			"pwm1": true,
			"pwm2": true,
		},
		WeatherSourcePriority: make(map[string]string),
	}
}

// Sensor switch keys - these are read-only sensors at fixed IDs 0, 1, 2
// Sensor switch keys - these are read-only sensors at fixed IDs 0, 1, 2
const (
	SensorVoltageKey   = "sensor_voltage"
	SensorCurrentKey   = "sensor_current"
	SensorPowerKey     = "sensor_power"
	SensorLensTempKey  = "sensor_lens_temp"
	SensorLensTemp2Key = "sensor_lens_temp2"
	SensorPWM1Key      = "sensor_pwm1"
	SensorPWM2Key      = "sensor_pwm2"
)

// IsSensorSwitch returns true if the switch key is a read-only sensor
func IsSensorSwitch(key string) bool {
	return key == SensorVoltageKey || key == SensorCurrentKey || key == SensorPowerKey ||
		key == SensorLensTempKey || key == SensorLensTemp2Key || key == SensorPWM1Key || key == SensorPWM2Key
}

var (
	// Maps are public so other packages (like alpaca) can use them.
	// IMPORTANT: Access these via GetSwitchIDMap() and GetShortSwitchKeyByID() for thread safety.
	// Sensors are always at IDs 0, 1, 2. Power switches start at ID 3.
	SwitchIDMap = map[int]string{
		0: SensorVoltageKey, 1: SensorCurrentKey, 2: SensorPowerKey,
		3: "dc1", 4: "dc2", 5: "dc3", 6: "dc4", 7: "dc5",
		8: "usbc12", 9: "usb345", 10: "adj_conv", 11: "pwm1", 12: "pwm2",
		13: "master_power",
	}
	ShortSwitchIDMap = map[string]string{
		"dc1": "d1", "dc2": "d2", "dc3": "d3", "dc4": "d4", "dc5": "d5",
		"usbc12": "u12", "usb345": "u34", "adj_conv": "adj", "pwm1": "pwm1", "pwm2": "pwm2",
		"master_power": "all",
		// Sensors don't need short keys as they read from serial.Conditions
	}
	ShortSwitchKeyByID = map[int]string{
		// Sensors at 0, 1, 2 - these use different data source
		0: SensorVoltageKey, 1: SensorCurrentKey, 2: SensorPowerKey,
		3: "d1", 4: "d2", 5: "d3", 6: "d4", 7: "d5",
		8: "u12", 9: "u34", 10: "adj", 11: "pwm1", 12: "pwm2",
		13: "all",
	}

	proxyConfig     *ProxyConfig // Singleton instance
	proxyConfigFile string       // Full path to the config file

	// activeDeviceSerial is the MAC address of whichever SV241 box is currently connected, or ""
	// if none has connected yet this run. Guarded by ProxyConfigMutex - see SetActiveDeviceSerial.
	activeDeviceSerial string
)

// GetSwitchMapLength returns the number of switches in a thread-safe manner.
func GetSwitchMapLength() int {
	SwitchMapMutex.RLock()
	defer SwitchMapMutex.RUnlock()
	return len(SwitchIDMap)
}

// GetSwitchIDMapEntry returns the switch name for a given ID in a thread-safe manner.
func GetSwitchIDMapEntry(id int) (string, bool) {
	SwitchMapMutex.RLock()
	defer SwitchMapMutex.RUnlock()
	val, ok := SwitchIDMap[id]
	return val, ok
}

// GetShortSwitchKeyByIDEntry returns the short key for a given ID in a thread-safe manner.
func GetShortSwitchKeyByIDEntry(id int) (string, bool) {
	SwitchMapMutex.RLock()
	defer SwitchMapMutex.RUnlock()
	val, ok := ShortSwitchKeyByID[id]
	return val, ok
}

// GetShortSwitchKeyByIDSnapshot returns a copy of ShortSwitchKeyByID, safe to range over without
// racing SyncFirmwareConfig's wholesale reassignment of the live map. The single-entry getters
// above don't cover iteration - callers that need to loop over every switch (e.g. to compute an
// "all on" aggregate) should copy once via this function rather than ranging over the package
// variable directly.
func GetShortSwitchKeyByIDSnapshot() map[int]string {
	SwitchMapMutex.RLock()
	defer SwitchMapMutex.RUnlock()
	snapshot := make(map[int]string, len(ShortSwitchKeyByID))
	for k, v := range ShortSwitchKeyByID {
		snapshot[k] = v
	}
	return snapshot
}

// init sets up the path to the configuration file.
func init() {
	configDir, err := os.UserConfigDir()
	if err != nil {
		// This is a critical failure at startup. We can't proceed without a config path.
		// Using log.Fatalf here is acceptable as it's a pre-flight check.
		logger.Fatal("FATAL: Could not get user config directory: %v", err)
	}
	appConfigDir := filepath.Join(configDir, "SV241AlpacaProxy")
	// The logger setup will create this dir, but it's safe to do it here too.
	if err := os.MkdirAll(appConfigDir, 0755); err != nil {
		logger.Fatal("FATAL: Could not create application config directory '%s': %v", appConfigDir, err)
	}
	proxyConfigFile = filepath.Join(appConfigDir, "proxy_config.json")
}

// GetConfigDir returns the application's configuration directory (the folder containing
// proxy_config.json) - e.g. %APPDATA%\SV241AlpacaProxy on Windows or ~/.config/SV241AlpacaProxy
// on Linux. Exported so other packages (like internal/backup) can locate their own files under
// the same directory without re-deriving the os.UserConfigDir()-based path themselves.
func GetConfigDir() string {
	return filepath.Dir(proxyConfigFile)
}

var (
	loadOnce sync.Once
	loadErr  error
)

// Load reads the configuration from the JSON file into the singleton instance, exactly once no
// matter how many goroutines call it concurrently - see doLoad() for what it actually does.
//
// This guard exists because of a real crash found via AscomAlpacaProxy/test/hwtest's proxy_e2e
// tests (a real, unsynchronized double-Load race, not a test artifact): on Windows,
// systray.OnReady() launches two goroutines back to back - one that calls ShowNotification()
// (which calls config.Get(), whose nil-proxyConfig safeguard below calls Load()) and one that
// calls startApp() (which calls Load() directly, step 3 in main_common.go). Both could reach
// doLoad() at once, each independently reassigning the global proxyConfig pointer and populating
// its SwitchNames map with no locking at all - occasionally corrupting Go's map internals badly
// enough to trigger "fatal error: concurrent map writes" (a hard, unrecoverable runtime panic
// that crashes the whole process, not just a race-detector warning). sync.Once makes every caller
// (regardless of how many call concurrently) block on the same single execution and get the same
// result, rather than each running their own independent copy of doLoad()'s body.
func Load() error {
	loadOnce.Do(func() {
		loadErr = doLoad()
	})
	return loadErr
}

// doLoad reads the configuration from the JSON file into the singleton instance.
// If the file doesn't exist, it initializes a default configuration and saves it.
func doLoad() error {
	file, err := os.ReadFile(proxyConfigFile)
	if err != nil {
		if os.IsNotExist(err) {
			logger.Info("Proxy config file '%s' not found. Using default settings.", proxyConfigFile)
			// Initialize with default values
			proxyConfig = &ProxyConfig{
				AutoDetectPort: true, // Standardmäßig ist der Autoscan an
				NetworkPort:    32241,
				ListenAddress:  defaultListenAddress(),
				LogLevel:       "INFO",
				SwitchNames:    make(map[string]string),
				HeaterAutoEnableLeader: map[string]bool{
					"pwm1": true,
					"pwm2": true,
				},
				HistoryRetentionNights:   10,   // Default to 10 nights
				TelemetryInterval:        10,   // Default to 10 seconds
				EnableAlpacaDiscovery:    true, // Default to discovery enabled
				DiscoveryPort:            DefaultDiscoveryPort,
				WeatherInterval:          5, // Default to 5 minutes
				WeatherModel:             "best_match",
				WeatherSourcePriority:    make(map[string]string),
				EnableAutoBackup:         true, // Default to automatic backups enabled
				AutoBackupRetentionCount: 50,   // Default to keeping the last 50 automatic backups
				// Connection notifications on by default (matches the old EnableNotifications
				// default) - heater current-limit notifications are NOT pre-added since the
				// underlying current_limit_amps firmware feature itself is off by default, so a
				// pre-seeded notification for it would just be dead weight in a fresh install.
				SafetyMonitorConditions: []SafetyCondition{
					{Metric: "connectionLost", Notify: true},
					{Metric: "connectionRestored", Notify: true},
				},
			}
			for _, internalName := range SwitchIDMap {
				proxyConfig.SwitchNames[internalName] = internalName
			}
			// A brand new install gets its own random Alpaca IDs - only upgraded configs keep the
			// legacy shared ones (see below).
			ensureAlpacaUniqueIDs(&proxyConfig.AlpacaUniqueIDs)
			logger.Info("Generated new ASCOM Alpaca UniqueIDs for this install.")
			// Attempt to save the initial default config
			return Save() // File not found is not an error, just means defaults apply
		}
		return fmt.Errorf("failed to read proxy config file: %w", err)
	}

	// First, unmarshal into a temporary instance.
	var tempConfig ProxyConfig
	if err := json.Unmarshal(file, &tempConfig); err != nil {
		// Don't overwrite the global config if unmarshalling fails.
		return fmt.Errorf("failed to unmarshal proxy config: %w", err)
	}

	// needsSave is set when loading migrates or fills in something that must be persisted straight
	// away (rather than only on the next settings save) - currently just the Alpaca UniqueIDs,
	// which have to stay stable across restarts from the very first run.
	needsSave := false

	// Unmarshal into a map to check for missing boolean keys (which default to false)
	var rawMap map[string]interface{}
	if err := json.Unmarshal(file, &rawMap); err == nil {
		// A config without the key predates configurable Alpaca IDs: keep advertising the IDs that
		// install has always advertised. An existing key with a blank entry is filled with a fresh
		// GUID by ensureAlpacaUniqueIDs below instead.
		if _, exists := rawMap["alpacaUniqueIds"]; !exists {
			logger.Info("Configuration key 'alpacaUniqueIds' not found, keeping the legacy ASCOM Alpaca UniqueIDs.")
			tempConfig.AlpacaUniqueIDs = legacyAlpacaUniqueIDs
			needsSave = true
		}
		if _, exists := rawMap["enableAlpacaDiscovery"]; !exists {
			logger.Info("Configuration key 'enableAlpacaDiscovery' not found, defaulting to true.")
			tempConfig.EnableAlpacaDiscovery = true
		}
		// Same rawMap-existence check as above, not a zero-value check: 0 is a legitimate,
		// explicitly-chosen "keep everything, never prune" value for AutoBackupRetentionCount, so
		// a plain "== 0 -> default" like HistoryRetentionNights below would silently overwrite
		// that choice on every subsequent load.
		if _, exists := rawMap["enableAutoBackup"]; !exists {
			logger.Info("Configuration key 'enableAutoBackup' not found, defaulting to true.")
			tempConfig.EnableAutoBackup = true
		}
		if _, exists := rawMap["autoBackupRetentionCount"]; !exists {
			logger.Info("Configuration key 'autoBackupRetentionCount' not found, defaulting to 50.")
			tempConfig.AutoBackupRetentionCount = 50
		}
	}

	proxyConfig = &tempConfig

	if ensureAlpacaUniqueIDs(&proxyConfig.AlpacaUniqueIDs) {
		logger.Info("Generated new ASCOM Alpaca UniqueID(s) for blank 'alpacaUniqueIds' entries.")
		needsSave = true
	}

	// --- Validate and set defaults for missing fields ---
	if proxyConfig.NetworkPort == 0 {
		proxyConfig.NetworkPort = 32241
	}
	if proxyConfig.DiscoveryPort <= 0 || proxyConfig.DiscoveryPort > 65535 {
		proxyConfig.DiscoveryPort = DefaultDiscoveryPort
	}
	if proxyConfig.ListenAddress == "" {
		defAddr := defaultListenAddress()
		logger.Warn("Configuration key 'ListenAddress' not found, using default '%s'.", defAddr)
		proxyConfig.ListenAddress = defAddr
	}
	if proxyConfig.LogLevel == "" {
		logger.Warn("Configuration key 'LogLevel' not found, using default 'INFO'.")
		proxyConfig.LogLevel = "INFO"
	}
	if proxyConfig.DeviceProfiles == nil {
		proxyConfig.DeviceProfiles = make(map[string]DeviceProfile)
	}
	if proxyConfig.SwitchNames == nil {
		proxyConfig.SwitchNames = make(map[string]string)
	}
	for _, internalName := range SwitchIDMap {
		if _, exists := proxyConfig.SwitchNames[internalName]; !exists {
			logger.Warn("Missing custom name for '%s', adding with default value.", internalName)
			proxyConfig.SwitchNames[internalName] = internalName
		}
	}
	if proxyConfig.HeaterAutoEnableLeader == nil {
		proxyConfig.HeaterAutoEnableLeader = make(map[string]bool)
	}
	if _, exists := proxyConfig.HeaterAutoEnableLeader["pwm1"]; !exists {
		logger.Warn("Missing auto-enable setting for 'pwm1', adding with default 'true'.")
		proxyConfig.HeaterAutoEnableLeader["pwm1"] = true
	}
	if _, exists := proxyConfig.HeaterAutoEnableLeader["pwm2"]; !exists {
		logger.Warn("Missing auto-enable setting for 'pwm2', adding with default 'true'.")
		proxyConfig.HeaterAutoEnableLeader["pwm2"] = true
	}

	// Weather Defaults
	if proxyConfig.WeatherInterval < 1 {
		proxyConfig.WeatherInterval = 5
	}
	if proxyConfig.WeatherModel == "" {
		proxyConfig.WeatherModel = "best_match"
	}
	if proxyConfig.WeatherSourcePriority == nil {
		proxyConfig.WeatherSourcePriority = make(map[string]string)
	}

	// Defaults for new fields
	if proxyConfig.HistoryRetentionNights == 0 {
		proxyConfig.HistoryRetentionNights = 10
	}
	// Note: TelemetryInterval=0 is valid (means disabled), so no auto-default here

	// Wenn das Feld in einer alten Konfigurationsdatei fehlt, setzen wir es auf true,
	// um das bisherige Verhalten beizubehalten.
	if !proxyConfig.AutoDetectPort && proxyConfig.SerialPortName == "" {
		proxyConfig.AutoDetectPort = true
	}

	// Apply the loaded log level immediately.
	logger.SetLevelFromString(proxyConfig.LogLevel)
	logger.Info("Loaded proxy config from '%s'", proxyConfigFile)

	if needsSave {
		// Not fatal: the in-memory IDs are still correct for this run, and the next Load() will
		// migrate the same way and retry the save.
		if err := Save(); err != nil {
			logger.Warn("Failed to persist migrated proxy config: %v", err)
		}
	}
	return nil
}

// Save writes the current configuration to the JSON file.
func Save() error {
	if proxyConfig == nil {
		return fmt.Errorf("cannot save nil config")
	}
	logger.Debug("Attempting to save proxy config to file: %s", proxyConfigFile)
	data, err := json.MarshalIndent(proxyConfig, "", "  ")
	if err != nil {
		logger.Error("saveProxyConfig: failed to marshal proxy config: %v", err)
		return fmt.Errorf("failed to marshal proxy config: %w", err)
	}

	if err := os.WriteFile(proxyConfigFile, data, 0644); err != nil {
		logger.Error("saveProxyConfig: failed to write proxy config file '%s': %v", proxyConfigFile, err)
		return fmt.Errorf("failed to write proxy config file: %w", err)
	}
	logger.Info("Successfully saved proxy config to file '%s'", proxyConfigFile)
	return nil
}

// HasAlpacaSafetyCondition reports whether any configured Safety Monitor condition counts toward
// the ASCOM SafetyMonitor device's IsSafe. Used to decide both whether that device appears in
// Alpaca discovery at all, and whether IsSafe reflects the real computed state or is forced true.
func (c *ProxyConfig) HasAlpacaSafetyCondition() bool {
	for _, cond := range c.SafetyMonitorConditions {
		if cond.IncludeInSafetyMonitor {
			return true
		}
	}
	return false
}

// GetAlpacaUniqueIDs returns the ASCOM UniqueIDs this install advertises, thread-safely.
func GetAlpacaUniqueIDs() AlpacaDeviceIDs {
	ProxyConfigMutex.RLock()
	defer ProxyConfigMutex.RUnlock()
	return Get().AlpacaUniqueIDs
}

// RegenerateAlpacaUniqueIDs replaces all of this install's ASCOM UniqueIDs with fresh GUIDs and
// saves the config. ASCOM clients will see the devices as new ones afterwards. Intended for sites
// running more than one SV241 box, which otherwise all advertise legacyAlpacaUniqueIDs.
func RegenerateAlpacaUniqueIDs() (AlpacaDeviceIDs, error) {
	ProxyConfigMutex.Lock()
	conf := Get()
	previous := conf.AlpacaUniqueIDs
	conf.AlpacaUniqueIDs = AlpacaDeviceIDs{}
	ensureAlpacaUniqueIDs(&conf.AlpacaUniqueIDs)
	ids := conf.AlpacaUniqueIDs
	err := Save()
	if err != nil {
		// Keep memory and disk in agreement - otherwise this run would advertise IDs that revert
		// on the next restart.
		conf.AlpacaUniqueIDs = previous
	}
	ProxyConfigMutex.Unlock()
	if err != nil {
		return previous, err
	}
	logger.Info("Regenerated ASCOM Alpaca UniqueIDs: switch=%s observingConditions=%s safetyMonitor=%s",
		ids.Switch, ids.ObservingConditions, ids.SafetyMonitor)
	return ids, nil
}

// Get returns a pointer to the singleton ProxyConfig instance.
func Get() *ProxyConfig {
	if proxyConfig == nil {
		// This should not happen in the normal flow, as Load() is called on startup.
		// But as a safeguard, we initialize a default config.
		if err := Load(); err != nil {
			logger.Fatal("Failed to load configuration on demand: %v", err)
		}
	}
	return proxyConfig
}

// GetSetupURL builds the full URL for the web setup page based on the current config.
func GetSetupURL() string {
	conf := Get()
	host := conf.ListenAddress
	if host == "0.0.0.0" || host == "" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s:%d/setup", host, conf.NetworkPort)
}

// GetSetupURLFromFile reads the configuration file directly to build the setup URL.
// This is a special case for the single-instance check, which runs before the main
// configuration and logging are initialized. It ensures that a second instance
// opens the correct URL based on the saved listenAddress.
func GetSetupURLFromFile() string {
	const defaultHost = "127.0.0.1"
	const defaultPort = 32241

	file, err := os.ReadFile(proxyConfigFile)
	if err != nil {
		// File not found or other error, use failsafe defaults.
		return fmt.Sprintf("http://%s:%d/setup", defaultHost, defaultPort)
	}

	var config struct {
		NetworkPort   int    `json:"networkPort"`
		ListenAddress string `json:"listenAddress"`
	}
	if err := json.Unmarshal(file, &config); err != nil {
		// JSON is corrupt, use failsafe defaults.
		return fmt.Sprintf("http://%s:%d/setup", defaultHost, defaultPort)
	}

	host := config.ListenAddress
	port := config.NetworkPort

	if host == "0.0.0.0" || host == "" {
		host = defaultHost
	}
	if port == 0 {
		port = defaultPort
	}

	return fmt.Sprintf("http://%s:%d/setup", host, port)
}
