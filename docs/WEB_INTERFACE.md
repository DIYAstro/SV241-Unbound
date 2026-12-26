# Web Interface Guide

[← Back to proxy overview](./ASCOM_PROXY.md)

This guide provides a walkthrough of the web interface, explaining each panel and configuration tab.

## Table of Contents

- [Live Telemetry Panel](#live-telemetry-panel)
- [Power Control Panel](#power-control-panel)
- [Configuration Tabs](#configuration-tabs)
  - [Switches Tab](#switches-tab)
  - [Dew Heaters Tab](#dew-heaters-tab)
    - [How PID Mode Works](#how-pid-mode-works)
    - [Simplified PID Tuning Guide](#simplified-pid-tuning-guide)
  - [Sensors Tab](#sensors-tab)
  - [Weather Service Tab](#weather-service-tab)
  - [Profiles Tab](#profiles-tab)
  - [Proxy Tab](#proxy-tab)
  - [System Tab](#system-tab)
- [Live Log Panel](#live-log-panel)

## Live Telemetry Panel

The top panel displays real-time sensor readings from the SV241 device:

| Sensor | Description |
|--------|-------------|
| **Voltage** | Input voltage (V) |
| **Current** | Total current draw (A) |
| **Power** | Total power consumption (W) |
| **Amb Temp** | Ambient temperature from SHT40 sensor (°C) |
| **Humidity** | Relative humidity (%) |
| **Dew Point** | Calculated dew point temperature (°C) |
| **Lens Temp** | Objective/lens temperature from DS18B20 sensor (°C) - the first probe found, or the probe assigned to dew heater 1 (see [Lens Probes](#lens-probes-ds18b20)) |
| **Lens Temp 2** | Probe assigned to dew heater 2 (°C) - only shown while it delivers a value |
| **PWM 1/2** | Current dew heater power levels (%) |

> [!TIP]
> Use the chart button in the telemetry panel header to open the **Telemetry Explorer** for interactive historical charts and data export.

## Power Control Panel

This panel provides quick access to power output control:

*   **Master Power Toggle:** Controls all power outputs simultaneously (if enabled in Proxy settings).
*   **Individual Switches:** Toggle each power output independently. Switches marked as "Disabled" in the firmware configuration are automatically hidden. A clock symbol next to a switch means a delayed switch-on/off (Delay On/Off, Switches tab) is still counting down - hover it for the remaining time. The toggle itself keeps showing the actual state until the delay has elapsed (a switch with a pending switch-off stays on). Clicking the toggle in the meantime sends a new command, which replaces the pending one and restarts the countdown. A pending switch-off also shows a small crossed-out clock next to the clock - click it to cancel the switch-off, the output then simply stays on.

## Configuration Tabs

The collapsible "Configuration & Settings" section contains seven tabs:

### Switches Tab
Configure power switch behavior:
*   **State (Startup):** Set each switch to On, Off, or Disabled at device boot.
*   **Custom Name:** Assign user-friendly names that appear in ASCOM clients.
*   **Voltage:** Set the adjustable converter output voltage (0-15V).
*   **Soft-Start (ms):** Gradually ramps a DC1-5 or Adjustable Port output from 0% to full power via PWM over the configured time (0-2000ms) instead of switching instantly, to ease inrush current for loads with large input capacitors (e.g. some mounts). 0 = instant (the default, unchanged behavior). Applies to manual switching, Master Power On, and boot startup alike. Not available for the USB outputs. The ASCOM switch reads On as soon as the ramp starts, so in a client sequence wait at least the ramp time before connecting the device (see [Troubleshooting](TROUBLESHOOTING.md#switch-reports-on-before-the-output-is-actually-on)).
*   **Delay On / Delay Off (s):** Waits this many seconds (0-86400, 0 = immediate) after an on/off command before actually switching - e.g. to let a PC finish shutting down before its power is cut. The countdown runs in the firmware, so it completes even if the proxy or PC is gone by then. Does not apply to Master Power. While it counts down, the switch keeps its old state and shows a clock symbol in the Power Control panel (see below); see [Troubleshooting](TROUBLESHOOTING.md#switch-reports-on-before-the-output-is-actually-on) for what that means for ASCOM clients.

> [!NOTE]
> **Names Follow the Box, Not the Computer:** Custom switch names (along with the Lens Temp label, dew heater auto-enable-leader preference, and weather source priorities) are stored per physical SV241 box, identified by its factory-set serial number - not per proxy installation. Plug a different box into the same computer and it gets its own clean set of names instead of inheriting the previous box's; plug a box you've configured before back in (even on a different computer, via a restored backup) and its names come right back. Give a box a friendly label under **System Tab > Connected Box** ("Rig Name") - it then appears in the header badge and lets you tell boxes apart at a glance instead of by raw serial number.

### Dew Heaters Tab
Configure the two PWM dew heater outputs:
*   **Enable on Startup:** Automatically enable the heater when the device boots.
*   **Mode:** Select the control strategy:
    - *Manual:* Fixed power percentage.
    - *PID (Lens Sensor):* Automatic control using the DS18B20 lens temperature sensor (see [Lens Probes](#lens-probes-ds18b20) for which probe a heater uses).
    - *Ambient Tracking:* Power scales based on proximity to dew point.
    - *PID-Sync (Follower):* Follows another heater's output (useful for dual-heater setups).
    - *Minimum Temperature:* Maintains a minimum lens temperature.
    - *Disabled:* Heater is hidden from UI and ASCOM.

**Power Protection** (box-wide, above the per-heater cards): optionally reduces both heaters'
output as the total measured input current approaches a configurable limit, instead of relying
solely on the SV241's own self-resetting hardware overcurrent protection. Disabled by default.
Ramps down starting 1 A below the configured limit, reaching 0% at the limit - avoids the heater
cycling on/off repeatedly right at the threshold. Set this at or below whatever your power
supply is actually rated for, not necessarily the SV241's own 10 A input rating. Does not affect
DC/USB outputs. While active, a red indicator appears next to the affected PWM value(s) in the
Live Telemetry panel; a Windows notification fires once when it engages and once when it clears
(if notifications are enabled). Also logged to the telemetry database as a filterable/plottable
value ("Current Limit Active") for reviewing after the fact whether a heater was being throttled
at a given time.

#### Lens Probes (DS18B20)

Probes are listed under **Sensors Tab > Lens Probes (DS18B20)**, each with its ROM id and live temperature.

*   **Without an assignment nothing changes:** as long as no probe is assigned to a heater (always so right after an update), both heaters in PID or Minimum Temperature mode use the first probe found plus the *Lens Temp Offset*, exactly as before. The Sensors tab says so above the table, and the offset field is shown there.
*   **With an assignment each heater uses its own probe:** as soon as one probe is assigned to a heater, every heater in PID or Minimum Temperature mode regulates on **its own** probe plus that probe's offset, and a heater without its own probe **stays off**. Example: only heater 1 assigned - heater 2 in PID mode stays off; the UI warns about it. The Lens Temp Offset no longer applies then and is hidden; it is suggested as the starting value for a probe's offset when that probe is assigned for the first time. Probe offsets can be entered beforehand, but only take effect once the probe is assigned.
*   **Which probe is which (hand test):** warm one probe between your fingers - its live temperature in the table rises. Pick the heater of that lens in the *Heater* dropdown and click *Save Lens Probes*. A heater that is already used by another probe is disabled in the dropdown, so every heater has at most one probe and every probe at most one heater.
*   **Missing probes:** an assigned probe that is not found is listed as *not found* (with a Remove button), its heater stays off in PID/Min-Temp mode and the UI warns, while the other heater keeps regulating. A missing probe is searched for again every 30 s, so a probe plugged back in (or plugged in after boot) is found without a reboot; *Rescan* searches right away.
*   **Bus power:** below the table the bus power mode is shown (*external* or *parasite*). Once a parasite-powered probe was seen it stays on *parasite* until the next reboot.
*   **Two probes on one port (not tested yet):** all probes share the 1-Wire bus on the **TEMP** (Lens) port (GPIO 23), so a second probe would be connected there with a Y-adapter/splitter. This has **not been tested** on the SV241 yet - the pin assignment of the port, a suitable splitter, the supply of the probes and whether the box's pull-up resistor is enough for two probes plus cable are still open. Read errors make a probe count as missing.
*   **Counterfeit sensors:** DS18B20 clones that share the same ROM id show up on the bus as a single probe - this cannot be fixed in software.
*   **Backups:** a backup without a lens probe table (e.g. from 0.9.93) leaves an existing assignment as it is when restored.

> [!NOTE]
> **ASCOM switch IDs:** *Lens Temperature 2* only appears in ASCOM once a probe is assigned to heater 2 (and heater 2 is in PID / Minimum Temperature mode, or "Persistent Lens Temp" is on). If *Lens Temperature* is shown as well, the switch IDs after it shift by one, so N.I.N.A. and other clients may need to reload the switch list. If *Lens Temperature* disappears at the same time (heater 1 not in PID / Minimum Temperature mode, "Persistent Lens Temp" off), *Lens Temperature 2* takes over its ID: only the name changes, the IDs don't shift.

#### How PID Mode Works

In **PID Mode**, the controller automatically adjusts heater power to maintain the lens temperature at a safe level above the dew point:

*   **Lens Temp:** The current temperature of the lens, measured by an external sensor (see [Lens Probes](#lens-probes-ds18b20)).
*   **Target Temp / Minimum Temp:** The desired temperature offset above the ambient dew point (Recommended: 2.0°C - 5.0°C).

The controller calculates the dew point from ambient temperature and humidity, adds the target offset, and adjusts heater power to maintain that temperature.

> [!IMPORTANT]
> The lens temperature sensor (labeled **TEMP** on the SV241) must be positioned **under or adjacent to the dew heater strap**. This ensures the sensor measures the heated area and provides accurate feedback for the PID controller.

#### Simplified PID Tuning Guide
PID mode automatically regulates the heater to keep your optics dry. If you notice unstable temperatures, use this guide to tune the parameters:

*   **Target Offset:** Desired temperature difference above the Dew Point (Recommended: 2.0°C - 5.0°C).
*   **Kp (Aggressiveness):** Controls how hard the heater pushes.
    *   *Problem:* Temperature swings up and down (Oscillation) -> **Reduce Kp**.
    *   *Problem:* Heating is too slow -> **Increase Kp**.
*   **Ki (Correction):** Corrects small, constant errors.
    *   *Problem:* Temperature stabilizes *below* the target -> **Increase Ki**.
*   **Kd (Damping):** Prevents shooting past the target.
    *   *Problem:* Temperature spikes significantly above target on startup (Overshoot) -> **Increase Kd**.

### Sensors Tab
Fine-tune sensor readings:
*   **Offsets:** Calibrate temperature, humidity, voltage, and current readings.
*   **Lens Probes (DS18B20):** Assign lens probes to dew heaters, see [Lens Probes](#lens-probes-ds18b20).
*   **SHT40 Auto-Drying:** Enable automatic sensor heater activation at high humidity levels.

Sample averaging and polling interval used to be configurable here too, but are now fixed in
firmware - there was no legitimate reason to run them off their defaults, and getting either
wrong silently delays every sensor reading (dew heater PID control and the Power Protection
current limit included).

### Weather Service Tab
Configure supplemental environmental data:
*   **Enable Weather Service:** Fetch professional meteorological data from Open-Meteo.
*   **Location Detection:** Automatically detect coordinates (Latitude/Longitude) via the browser's Geolocation API.
*   **Sourcing Priority:** For metrics supported by SV241 hardware (Temperature, Humidity, Dew Point), choose the sourcing strategy:
    - *Hardware:* Exclusively use SV241 internal sensors.
    - *Internet:* Exclusively use Open-Meteo data.
    - *Hybrid:* Use hardware if available, fallback to Open-Meteo if hardware is initializing or missing.
    - > **Note:** Metrics without hardware counterparts (Wind, Pressure, Clouds, Rain) are automatically sourced from Open-Meteo.
*   **Prediction Models:** Select from global (ECMWF, GFS) or regional (ICON) weather models.

> [!NOTE]
> **Data Exposure:** Data from the Weather Service is exclusively exposed through the ASCOM Alpaca `ObservingConditions` interface and is not displayed as primary telemetry in the Web UI.

### Profiles Tab

Save and switch between any number of named, complete configurations (proxy settings +
firmware settings) for a box.

*   **Save Current Configuration as Profile:** Give the current configuration a name and save
    it. Captures the firmware config (heater modes, PID tunings, power startup states, current
    limit, etc.) together with that box's own proxy-side settings (rig name, switch names,
    weather source priority).
*   **Saved Profiles:** Lists saved profiles for the currently connected box, with buttons to:
    *   **Apply:** Pushes the profile's saved settings live - no reboot or reconnect, the same
        as any normal settings change.
    *   **Update:** Overwrites the profile with the current configuration (keeps its name).
    *   **Delete:** Removes the profile permanently.
*   **Profiles from other devices:** Profiles are tied to the box they were saved from and
    hidden by default if a different box is connected - expand "Show profiles from other
    devices" to see them. Applying one onto a different box warns first (same "Different Box
    Detected" confirmation as [Backup & Restore](#system-tab)), for the case of deliberately
    replacing one box with another.

### Proxy Tab
Configure the proxy application itself:
*   **Connection:** Serial port settings, auto-detection toggle.
*   **Network:** Listen address, port, and log level. Changes to the listen address and port take effect after a restart.
*   **Discovery Service:** Enable or disable the Alpaca discovery responder. Recommended to keep enabled: the proxy shares the discovery port with other Alpaca servers on the same machine, so it only needs to be disabled if another program holds the port exclusively.
*   **Discovery Port:** The UDP port for Alpaca discovery (default 32227). Change it only if another program needs the port or you run separate discovery networks - clients must use the same port. Greyed out while the Discovery Service is disabled; takes effect after a restart.
*   **ASCOM Features:**
    - *Voltage Slider:* Enable/disable analog control for the adjustable output (0-15V).
    - *Master Power:* Expose a virtual switch to control all outputs at once.
    - *Report a pending delayed switch-off as "Off":* While a Delay Off counts down, tell ASCOM clients the switch is already Off so they don't time out waiting for it. The output stays powered until the delay has elapsed, and the Web UI keeps showing the real state. Off by default; see [Troubleshooting](TROUBLESHOOTING.md#switch-reports-on-before-the-output-is-actually-on).
    - *Persistent Lens Temp:* Keep the Lens Temperature sensor exposed to ASCOM even in manual mode (handy for monitoring without PID).
*   **Telemetry:** Configure history retention period.
*   **ASCOM Device IDs:** Shows the UniqueIDs ASCOM clients (e.g. N.I.N.A.) use to recognise this proxy's devices. Every SV241 proxy on the same network needs its own IDs. New installs get random IDs; installs upgraded from an older version keep the IDs every SV241 used to share, so existing client setups keep working. **Generate** replaces them with new random IDs right away (no Save needed) - ASCOM clients then see the devices as new ones and have to be set up again. The IDs are not part of a backup restore, so restoring a backup on another PC does not copy this one's identity.

### System Tab
Maintenance and backup functions:
*   **Manual Actions:** Trigger a sensor drying cycle manually.
*   **Backup & Restore:** Export or import the complete configuration (both proxy and firmware settings). A backup remembers which physical box its firmware settings (calibration offsets, heater configuration, etc.) came from; restoring it while a *different* box is connected is blocked with a warning by default, since applying one box's on-device settings to another is rarely what you want - confirm explicitly if that's intentional (e.g. replacing one box with another).
*   **Danger Zone:** Contains critical device operations:
    *   **Update Firmware:** Opens the integrated web flasher, which flashes the SV241 directly from the proxy - no additional tools, and no particular browser required, since flashing happens on the proxy's side of the USB connection rather than in the browser.
        > [!NOTE]
        > Because the proxy does the flashing, this works from any device on your network, not just the one the SV241 is physically plugged into. If the proxy itself won't start (or isn't installed), use the [standalone Web Flasher](https://diyastro.github.io/SV241-Unbound/) instead - that one *does* need Chrome/Edge on the machine the box is connected to, since it flashes via the browser's Web Serial API directly.
    *   **Reboot Device:** Performs a soft restart of the SV241 device.
    *   **Factory Reset:** Erases all saved settings on the device and restores factory defaults.

> [!IMPORTANT]
> **ASCOM Client Reconnection Required:** Changes to the ASCOM Features settings (Master Power switch, Voltage Slider mode) also require your astronomy software to **disconnect and reconnect** to see the updated switch configuration.

> [!NOTE]
> When disabling Auto-Detect Port, make sure to also specify a serial port name. See [Configuration Reference](./CONFIGURATION_REFERENCE.md#manual-configuration-proxy_configjson) for details.

## Live Log Panel

The collapsible log viewer shows real-time proxy activity:
*   Color-coded entries (errors in red, warnings in yellow).
*   Auto-scrolls to newest entries (pauses when you scroll up).
*   Download button to save the current log file.
