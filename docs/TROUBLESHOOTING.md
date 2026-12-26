# Troubleshooting Guide

[← Back to main readme](../readme.md)

## Table of Contents

- [0. USB Drivers (Critical First Step)](#0-usb-drivers-critical-first-step)
- [Proxy Issues](#proxy-issues)
  - ["Serial port busy" Error](#serial-port-busy-error)
- [ASCOM Client Issues](#ascom-client-issues)
  - [Adjustable Voltage / Number Input Issues (Decimal Separators)](#adjustable-voltage--number-input-issues-decimal-separators)
  - [Adjustable Voltage Switch Timeout](#adjustable-voltage-switch-timeout)
  - [Master Power Switch Timeout](#master-power-switch-timeout)
  - [Dew Heater Weaker Than Configured](#dew-heater-weaker-than-configured)
- [Power Output Issues](#power-output-issues)
  - [A Connected Device Doesn't Get Power on DC1-5, But Works on "Always On"](#a-connected-device-doesnt-get-power-on-dc1-5-but-works-on-always-on)
  - [Switch Reports "On" Before the Output Is Actually On](#switch-reports-on-before-the-output-is-actually-on)
  - [DC3 Briefly Switches On When the Box Powers Up](#dc3-briefly-switches-on-when-the-box-powers-up)
- [Sensor Issues](#sensor-issues)
  - [Sensors showing 0 or "null" (No Values)](#sensors-showing-0-or-null-no-values)
  - [Lens probe missing](#lens-probe-missing)
- [Firmware Issues](#firmware-issues)
  - [Web Flasher not working](#web-flasher-not-working)
  - ["Pro Level" (Recommended): Flashing & Debugging with VS Code](#pro-level-recommended-flashing--debugging-with-vs-code)

## 0. USB Drivers (Critical First Step)

If you encounter connection issues or timeouts, the very first step should always be to ensure you have the latest official drivers installed. Windows sometimes uses generic drivers that can be unstable with high-speed serial communication.

**Solution:**
Download and install the official CH340 drivers from the manufacturer:
[WCH CH341SER (Official Driver)](https://www.wch-ic.com/downloads/ch341ser_zip.html)

> [!NOTE]
> Always restart your computer after installing the driver to ensure it is properly loaded by the system.

---

## Proxy Issues

### "Serial port busy" Error

**Symptoms:**
- Auto-detection fails with "Serial port busy"
- Log shows: `Could not open port COMX to probe: Serial port busy`

**Solutions:**

1. **Reboot your computer**  
   This ensures all port handles are properly released.

2. **Don't run as Admin**  
   The proxy doesn't require admin rights. Running as admin may cause permission issues with config files. If you did run as admin, try:
   - Delete the config folder at `%APPDATA%\SV241AlpacaProxy`
   - Start fresh as a normal user

3. **Check for multiple proxy instances**  
   Open Task Manager → search for "AscomAlpacaProxy" → end all instances → start fresh.

4. **Manually configure the port**  
   If auto-detect keeps failing:
   - Open Setup Page → **System** tab
   - Enter your port (e.g., `COM3` - check Device Manager for the correct one)
   - **Disable** "Auto-Detect Port"
   - Click **Save**

5. **Check for other software**  
   Make sure no other apps are using the port (serial monitors, other astronomy software, etc.)

6. **Edit config file directly**  
   If the Setup page is not accessible, you can [manually configure the port](./CONFIGURATION_REFERENCE.md#manual-configuration-proxy_configjson):
   1. Close the proxy completely
   2. Navigate to `%APPDATA%\SV241AlpacaProxy`
   3. Edit `proxy_config.json` and set:
      ```json
      "serialPortName": "COM3",
      "autoDetectPort": false
      ```
      (Replace `COM3` with your actual port from Device Manager)
   4. Save and restart the proxy

---

## ASCOM Client Issues

### Adjustable Voltage / Number Input Issues (Decimal Separators)
Some ASCOM clients (including test tools and custom scripts) may strip decimal separators or behave unexpectedly when sending floating-point values.

*   **Symptom:** You input `0,5` V or `12,8` V but the device sets `5` V or `128` V.
*   **Cause:** The client software filters out the decimal separator (comma or dot) before sending the command to the proxy.
*   **Verification:** Set the proxy Log Level to `DEBUG`. Check the log for a line like: `[DEBUG] SetSwitchValue (AdjConv) - Received: '5', Normalized: '5'`.
*   **Solution:** This is a client-side formatting issue. Check your client's region settings or input validation rules. The proxy natively supports both `.` (dot) and `,` (comma) separators, provided the client actually sends them.

### Adjustable Voltage Switch Timeout
When trying to switch ON the Adjustable Voltage port (e.g., from NINA), the operation times out or fails.

*   **Symptom:** You toggle the switch to ON, but it fails after a few seconds or reverts to OFF.
*   **Cause:** If `EnableAlpacaVoltageControl` is disabled (default), the proxy acts as a simple switch. If the port was previously set to **0V**, switching it "ON" keeps it at 0V. The ASCOM client expects to see the port turn "ON" (Voltage > 1V), but since it stays at 0V, the client reports a timeout.
*   **Solution:** Configure a startup voltage > 0V for the Adjustable Output (via the Web Interface), or enable `EnableAlpacaVoltageControl` to set the voltage directly via ASCOM.

### Master Power Switch Timeout
If using the "Master Power" switch to turn on all devices, NINA may report a timeout if a heater is configured to 0%.

*   **Symptom:** You turn on "Master Power", but it switches back off after a few seconds, or NINA shows an error.
*   **Cause:** The Master Switch relies on the "Manual Power" configuration of the heaters. If a heater is configured to **0%** (Off), the Master Switch will turn it "On" to 0% power. Since the power output remains at 0, NINA (expecting a value > 0 for "On") thinks the command failed.
*   **Solution:** Ensure that you have configured a valid power level (e.g., 10%) in the `Manual Power` settings *before* using the Master Switch. The Master Switch simply restores this configured value.

### Dew Heater Weaker Than Configured

*   **Symptom:** A heater's actual output (visible in Live Telemetry or via ASCOM) is lower than what you set, in any mode, and a small red dot appears next to the PWM value in the Live Telemetry panel.
*   **Cause:** The **Power Protection** current limit (Dew Heaters Tab) is enabled and the total measured input current is near the configured limit - the heater is being deliberately throttled to stay under it, not malfunctioning.
*   **Solution:** This is expected behavior, not a fault. If it happens more often than you'd like, either raise the current limit (if your power supply can actually handle it) or reduce the configured power/duty of one of the heaters. Check the Telemetry Explorer's "Current Limit Active" value to see how often and when this has been happening.

---

## Power Output Issues

### A Connected Device Doesn't Get Power on DC1-5, But Works on "Always On"

**Symptoms:**
- A device (e.g. a mount, a mini PC) doesn't power up when connected to one of the switchable DC1-5 outputs, but works fine on "Always On" or the Adjustable Port.
- No error shown anywhere - the output's switch state reads "on", the connected device just shows no sign of life.
- Other, lower-draw devices (e.g. a focuser motor, camera cooling) work fine on the same DC1-5 outputs.

**Cause:**
Each DC1-5 output has its own self-resetting hardware overcurrent protection. Devices with a noticeable inrush current at power-on - e.g. charging the bulk capacitors in a mount's motor controller, or a mini PC's internal power supply - can trip this protection almost instantly, before any sustained current could even be measured; the output then just stays off. Low-inrush devices aren't affected.

It's not clear that "Always On" is actually immune to this - it may well have the same protection. What seems to matter more is *when* the inrush happens relative to the SV241 itself powering up: connecting a device to an already-live "Always On" port can trip the exact same kind of problem, while connecting the device first and only then powering on the SV241's own supply tends to work fine - in that case, the SV241's own incoming power supply ramping up to its target voltage appears to act as an unintentional, "free" soft-start for the whole rail, rather than "Always On" being specially protected. If you're affected, try connecting the device *before* powering on the box, regardless of which output you use.

> [!WARNING]
> As a general rule, avoid plugging or unplugging any device's power connector while it's live - whether that's a DC1-5 output, "Always On", or the Adjustable Port. Connecting into an already-powered line is itself a hard, instantaneous voltage step from the connected device's point of view (the same inrush mechanism described above), independent of which output it is. Power down the relevant output (or the whole box) before connecting or disconnecting a device's power cable.

**Solution:**
1. A per-output **Soft-Start** setting (Switches Tab) ramps the output from 0% to full power via PWM over a configurable time (0-2000ms, 0 = off/instant) instead of switching instantly, to ease the inrush current that trips the protection. Only available for DC1-5 and the Adjustable Port.
   - **Picking a starting value:** a purely capacitive inrush current follows roughly `I ≈ C × dV/dt`. For a representative 1000-2200µF of bulk capacitance (typical for a small motor-controller board), even a 50ms ramp works out to under 1A of charging current - so there's usually no need to reach for the 2000ms maximum. Start with 50ms and only if the device still doesn't start, increase it step by step (e.g. 100, 200, 500ms). The ramp is updated about every 2ms and the PWM duty has 255 levels, so the full resolution is only reached from about 500ms: a 100ms ramp is about 50 steps (roughly 2% each), a 50ms ramp about 25 steps (roughly 4% each), a 10ms ramp only about 5 coarse steps. This is a rough estimate, not a guarantee - the actual capacitance on your device and the protection circuit's exact trip behavior aren't known, so treat it as a starting point for experimentation. As a data point: one UMi 17S mount switched reliably with a ramp of 30ms and above, but not at 20ms. The lower limit is device-specific, so don't take it as a general minimum.
   - **Order matters:** the ramp only happens at the moment the SV241 port switches on. If your device has its own power switch, make sure the device is already switched on *before* you enable the port - if you enable the port first and only switch the device on afterward, the inrush happens at that switch instead, and the ramp provides no benefit.
   - **Watch out for devices with their own power-on logic:** a slow ramp can also stop a device that never had an inrush problem from initializing correctly - for example, one cooled astro camera, connected alone on its port, was sometimes no longer detected with a ramp. The threshold isn't consistent, either: a value that worked in one test can fail in the next, so don't assume a value that worked once will always work. If a device that previously worked fine stops being recognized after you enable Soft-Start, try a different value (shorter or longer), or 0/off for that port.
   - **Timing:** the ASCOM switch reads "On" as soon as the ramp starts, not when it has finished. In your client's sequence, wait at least the ramp time before connecting the device - see [Switch Reports "On" Before the Output Is Actually On](#switch-reports-on-before-the-output-is-actually-on).

### Switch Reports "On" Before the Output Is Actually On

**Symptoms:**
- With a Soft-Start ramp configured, a client (e.g. NINA) sets the switch, sees it "On" right away and immediately connects the device behind it - which is then not recognized or doesn't start.
- With a Delay Off configured, the switch keeps reading "On" for the whole delay. A client that waits for the new state reports a timeout (NINA only waits a few seconds), even though the box does switch off later.

**Cause:**
The ASCOM call returns as soon as the box has *accepted* the command, not when the output has reached its final state.
- **Soft-Start:** the ramp runs in the background (up to 2s). The switch reads "On" from the first moment, while the output voltage is still rising.
- **Delay On/Off:** the delay is counted down by the box's own firmware, not by the proxy, so it completes even if the PC and the proxy are gone by then - e.g. a PC that is shutting down while its port is switched off after 900s. Until the delay has elapsed, the output and its switch keep their old state. A clock symbol on the switch in the Web UI's Power Control panel marks a pending delay and shows the remaining time as a tooltip.
  - The countdown starts when the command is accepted. Sending the same command again restarts it, any other command for that output (and Master Power) cancels it, and it is lost if the box reboots meanwhile.
  - Delays are capped at 86400s (24 hours).
  - To cancel a pending switch-off, click the crossed-out clock next to the switch in the Web UI's Power Control panel, or set the switch back to On from your ASCOM client. If the output also has a Delay On configured, that On starts its own countdown as well - harmless, since the output is already on and nothing changes when it ends.

**Solution:**
- **Soft-Start:** add a wait of at least the ramp duration between switching and connecting the device in your client's sequence.
- **Delay Off:** if your client times out, enable *Report a pending delayed switch-off as "Off" (ASCOM)* under Proxy Settings > ASCOM/Alpaca Features. ASCOM clients are then told "Off" right away. The output itself stays powered until the delay has elapsed (the Web UI keeps showing the real state), so don't unplug anything before then. This is off by default.
- **Delay On:** the switch deliberately keeps reading "Off" until the output is really on - reporting "On" early would let the client connect a device that has no power yet. A client with a short timeout may report an error for a long Delay On; use a shorter delay, or a wait in your sequence.
- Master Power and boot startup ramp their outputs one after the other, so the total time is the sum of the ramps plus the Power-On Stagger Delays.

### DC3 Briefly Switches On When the Box Powers Up

**Symptoms:**
- When the SV241 is powered on, DC3 switches on for a fraction of a second and then off again, before the normal startup sequence begins.
- This happens regardless of DC3's configured startup state, even when it's set to Off.

**Cause:**
The exact cause isn't known, but it looks like a hardware matter rather than a firmware one: the blip starts before any firmware code is running and also happens with the original SVBONY firmware (reproduced on three boxes). It may be the circuit behind the ESP32 pin that controls DC3 (GPIO14) rather than the chip itself; only a measurement with an oscilloscope on that pin could tell. SV241-Unbound takes control of the pin as early as possible during startup, but the boot phase before that is outside any firmware's control.

**Solution:**
The blip is a hard switch-on, so a configured Soft-Start ramp does not apply to it. Avoid DC3 for devices with a high inrush current (e.g. some mounts) or devices that can't tolerate being briefly switched on and off at power-up - connect those to a different DC output.

---

## Sensor Issues

### Sensors showing 0 or "null" (No Values)

**Symptoms:**
- Ambient Temperature, Humidity, Voltage, and Current all show `0.0` or are empty in the Web UI.
- **Wait!** The Lens Temperature (DS18B20) might still show a correct value.
- If you check the Debug Log, you see many `null` values: `{"v":null,"i":null,"p":null,"t_amb":null,...}`.

**Cause:**  
This is almost always an **I2C Bus Error**. Most internal sensors (SHT40 for ambient data, INA219 for power monitoring) share the same communication bus (I2C). If one sensor has a bad connection or is partially unplugged, it can "short" or block the entire bus, causing all other I2C sensors to fail as well.

**Solution:**
1.  The firmware detects repeated I2C read failures on its own and attempts an automatic bus recovery after a few seconds. A sensor that was not found at boot is also retried every 10 seconds (after a bus reset if SDA is held low), and the log then shows `INA219 sensor found on retry` / `SHT40 sensor found on retry`. Most transient cases resolve by themselves; give it a few seconds before assuming it's stuck.
2.  If it's still showing `0`/`null` after that, check the **physical plug** of the external Temperature/Humidity sensor (SHT40).
3.  Ensure the plug is **fully clicked/seated** into the socket of the SV241 box. Even a half-millimeter gap can cause the I2C bus to hang.
4.  As a last resort, a power cycle (disconnect and reconnect power) always clears it.

**Reading the proxy log:** shortly after the proxy connects, it logs one line like

`I2C diagnostics: SDA=high SCL=high, responding: 0x40, 0x44, INA219=ok, SHT40=ok, retries=0`

(shown as a warning if something is wrong; needs firmware with the `{"get":"i2c"}` command). How to read it:
- **SDA or SCL = low:** a short circuit or a device holding the bus. Power off and check the cables/sensors. (Without external pull-ups a floating line can also read low, so it is a hint, not proof.)
- **responding: none:** nothing answers on the bus - the bus or all I2C parts are defective or disconnected.
- **0x40 missing:** the INA219 (voltage/current/power) does not answer.
- **0x44 missing:** the SHT40 (ambient temperature/humidity) does not answer.
- **`(missing at boot)`:** the sensor was not there at boot but has been found by a retry since.

> [!NOTE]
> The Lens Temperature sensor (DS18B20) uses a different protocol (1-Wire), which is why it often continues to work even if the I2C bus is blocked.

> [!WARNING]
> **Don't unplug/replug any sensor connector while the box is powered on**, regardless of which one. Depending on the connector, a live disconnect or reconnect can momentarily bridge power against a data or ground line as the pins mate/separate - at best this looks like the I2C error above, at worst it briefly browns out the whole board and resets the ESP32 (you'll see the device drop off and reconnect in the proxy's log). Neither is likely to cause lasting damage, but there's no good reason to risk it - power down first if you need to re-seat a sensor cable.

### Lens probe missing

If **Lens Temp** shows `--` or a heater in PID / Minimum Temperature mode warns that its lens probe is missing:

- The firmware searches the 1-Wire bus again **every 30 seconds** while no probe is found or the probe a heater uses does not answer. A probe that was loose at boot, or is plugged back in, comes back on its own within 30 s - no reboot needed. **Sensors Tab > Lens Probes > Rescan** searches right away.
- Check the probe cable at the **TEMP** port. The Sensors tab lists every probe found with its live temperature.
- If probes are assigned to heaters, each heater needs its own probe: a heater without an assigned probe stays off. See [Lens Probes](WEB_INTERFACE.md#lens-probes-ds18b20).

---

## Firmware Issues

### Web Flasher not working

The proxy's own built-in flasher (Setup page → **System** tab → **Firmware Update**) flashes
natively from the proxy itself - it no longer uses the browser's Web Serial API, so it works in
any browser (including Firefox and Safari) and from any device on your network, not just
Chrome/Edge running on the same machine the box is plugged into. If it fails:

1. **Check the port picker.** If more than one CH340-based USB device is connected, the flasher
   will ask you to pick which one to flash instead of guessing - make sure you picked the right
   one (see the warning box in that dialog).
2. Disconnect and reconnect the USB cable, then close and reopen the Firmware Update dialog.
3. Try a different USB port (preferably directly on the computer, not a hub).
4. **Use a shorter USB cable:** flashing can fail with long or low-quality cables.
5. **Try the standalone online flasher instead:** [diyastro.github.io/SV241-Unbound](https://diyastro.github.io/SV241-Unbound/) - a separate, browser-based flasher for when the proxy itself won't start or isn't installed at all. This one *does* need Chrome or Edge (Web Serial API) and a browser running on the same machine the box is plugged into, since it has no proxy backend to talk to.

---

### "Pro Level" (Recommended): Flashing & Debugging with VS Code

If the web flasher fails or shows a "Connect/Disconnect" loop, we recommend using the professional developer method. While it requires a bit more setup, it is **far more robust** and allows you to see the "Internal Logs" of the device, which is essential for determining if a hardware sensor is failing.

#### 1. Setup the Environment
1.  **Download VS Code:** Visit [code.visualstudio.com](https://code.visualstudio.com/) and install Visual Studio Code.
2.  **Add PlatformIO Extension:**
    *   Open VS Code.
    *   Click on the **Extensions** icon on the left (it looks like 4 squares).
    *   Search for **"PlatformIO IDE"** and click **Install**. 
    *   Wait until a small **Ant-Head Icon** appears in your left sidebar.
3.  **Get the Source Code:**
    *   Go to the [GitHub Repository](https://github.com/DIYAstro/SV241-Unbound).
    *   Click the green **Code** button and select **Download ZIP**.
    *   Extract the ZIP file to a folder on your computer (e.g., your Desktop).

#### 2. Open the Project
1.  In VS Code, go to `File` -> `Open Folder...`.
2.  Select the folder you just extracted (ensure the file `platformio.ini` is visible inside that folder).
3.  Click **Select Folder**. PlatformIO will take a minute to download the required ESP32 tools in the background.

#### 3. Flash the Device
1.  **IMPORTANT:** Completely **Close the SV241 Alpaca Proxy** (Right-click the icon in your system tray -> Quit).
2.  Connect your SV241 to your PC via USB.
3.  Look at the **bottom blue status bar** in VS Code. You will see several icons:
    *   `✓` (Build): Compiles the code.
    *   `→` (Upload): Compiles and sends the firmware to the device. **Click this!**
4.  The terminal will open and show the progress. It should end with a green `[SUCCESS]` message.

#### 4. The "Magic" Discovery: Serial Monitor
If you want to know *why* something isn't working (e.g., a heater isn't turning on or a sensor isn't found):
1.  Click the **Plug Icon** (Serial Monitor) in the bottom blue status bar.
2.  A window will open showing the internal messages from the SV241.
3.  If you see things like `[ERROR] SHT40 not found`, you know it's a hardware issue.
4.  The correct baud rate (`115200`) is handled automatically by the project settings.

---

*For additional help, please [open an issue on GitHub](https://github.com/DIYAstro/SV241-Unbound/issues).*
