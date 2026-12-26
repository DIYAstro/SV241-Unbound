package serial

import (
	"encoding/json"
	"fmt"
	"sv241pro-alpaca-proxy/internal/config"
	"sv241pro-alpaca-proxy/internal/logger"
	"time"
)

// fwLensProbe is one entry of the firmware's "lp" lens probe table.
type fwLensProbe struct {
	ID string `json:"id"`
	H  *int   `json:"h"` // assigned heater: -1 none, 0 heater 1, 1 heater 2
}

// usesLensTemp reports whether a dew heater mode regulates on the lens temperature.
func usesLensTemp(mode int) bool {
	return mode == 1 || mode == 4 // PID, Minimum Temperature
}

// lensTempSwitches decides which lens temperature sensors are exposed as ASCOM switches (lens1 =
// "Lens Temperature", lens2 = "Lens Temperature 2", in this order). As long as no probe is assigned
// to heater 2 - always so with firmware that has no "lp" table - this is the rule of the single
// lens sensor (shown if either heater needs it), so the switch IDs stay as they were. "Lens
// Temperature 2" only appears once heater 2 has its own probe; the first sensor is then the one
// of heater 1 alone.
func lensTempSwitches(h1Mode, h2Mode int, lp []fwLensProbe, alwaysShow bool) (lens1, lens2 bool) {
	h2HasProbe := false
	for _, p := range lp {
		if p.H != nil && *p.H == 1 {
			h2HasProbe = true
			break
		}
	}
	lens1 = usesLensTemp(h1Mode) || (usesLensTemp(h2Mode) && !h2HasProbe) || alwaysShow
	lens2 = h2HasProbe && (usesLensTemp(h2Mode) || alwaysShow)
	return lens1, lens2
}

// SyncFirmwareConfig fetches the firmware configuration and updates the proxy's internal switch list
// to hide any heaters that are set to "Disabled" mode (Mode 5).
func SyncFirmwareConfig() {
	// Wait a moment for the connection to stabilize and the mutex to be released
	time.Sleep(1 * time.Second)

	logger.Info("Syncing switch configuration with firmware...")

	response, err := SendCommand(`{"get":"config"}`, false, 5*time.Second)
	if err != nil {
		logger.Error("Failed to sync firmware config: %v", err)
		return
	}

	var fwConfig struct {
		DH []struct {
			M int `json:"m"` // Mode
		} `json:"dh"`
		PS config.PowerStartupStates `json:"ps"` // Power Startup States
		LP []fwLensProbe             `json:"lp"` // Lens probe assignments (absent on older firmware)
	}

	if err := json.Unmarshal([]byte(response), &fwConfig); err != nil {
		logger.Error("Failed to parse firmware config for sync: %v", err)
		return
	}

	// Rebuild maps contiguously
	newIDMap := make(map[int]string)
	newShortKeyByID := make(map[int]string)
	// ShortSwitchIDMap (string->string) doesn't need re-indexing, but we should remove disabled keys from it?
	// Actually ShortSwitchIDMap maps "dc1" -> "d1". If we don't expose "pwm1", we probably shouldn't effectively remove it from here?
	// It's used for reverse lookup. If the ID doesn't exist, it won't be used.
	// But let's keep it safe.

	// 0. Fixed Sensors (Always at IDs 0, 1, 2)
	newIDMap[0] = config.SensorVoltageKey
	newIDMap[1] = config.SensorCurrentKey
	newIDMap[2] = config.SensorPowerKey
	newShortKeyByID[0] = config.SensorVoltageKey
	newShortKeyByID[1] = config.SensorCurrentKey
	newShortKeyByID[2] = config.SensorPowerKey

	currentID := 3 // Start counter after fixed sensors

	// 0a. Dynamic Sensors (Lens Temp, PWM1, PWM2)
	// Check modes for Heater 1 and Heater 2
	// Modes: 0=Manual, 1=PID(Lens), 2=AmbTracking, 3=PID-Sync, 4=MinTemp, 5=Disabled
	h1Mode := 0
	h2Mode := 0
	if len(fwConfig.DH) >= 1 {
		h1Mode = fwConfig.DH[0].M
	}
	if len(fwConfig.DH) >= 2 {
		h2Mode = fwConfig.DH[1].M
	}

	// Lens Temperature sensors (IDs dynamic) - see lensTempSwitches.
	showLens1, showLens2 := lensTempSwitches(h1Mode, h2Mode, fwConfig.LP, config.Get().AlwaysShowLensTemp)
	if showLens1 {
		newIDMap[currentID] = config.SensorLensTempKey
		newShortKeyByID[currentID] = config.SensorLensTempKey
		currentID++
	}
	if showLens2 {
		newIDMap[currentID] = config.SensorLensTemp2Key
		newShortKeyByID[currentID] = config.SensorLensTemp2Key
		currentID++
	}

	// PWM1 Level (ID dynamic)
	// Show unless disabled
	if h1Mode != 5 {
		newIDMap[currentID] = config.SensorPWM1Key
		newShortKeyByID[currentID] = config.SensorPWM1Key
		currentID++
	}

	// PWM2 Level (ID dynamic)
	// Show unless disabled
	if h2Mode != 5 {
		newIDMap[currentID] = config.SensorPWM2Key
		newShortKeyByID[currentID] = config.SensorPWM2Key
		currentID++
	}

	// 1. Standard Switches (Starting after sensors)
	// These are always present (unless we want to hide unused DC ports later, but for now they are static)
	standardSwitches := []string{"dc1", "dc2", "dc3", "dc4", "dc5", "usbc12", "usb345", "adj_conv"}
	standardShortKeys := []string{"d1", "d2", "d3", "d4", "d5", "u12", "u34", "adj"}

	// currentID continues incrementing...

	for i, name := range standardSwitches {
		shortKey := standardShortKeys[i]
		var state int
		switch shortKey {
		case "d1":
			state = fwConfig.PS.DC1
		case "d2":
			state = fwConfig.PS.DC2
		case "d3":
			state = fwConfig.PS.DC3
		case "d4":
			state = fwConfig.PS.DC4
		case "d5":
			state = fwConfig.PS.DC5
		case "u12":
			state = fwConfig.PS.USBC12
		case "u34":
			state = fwConfig.PS.USB345
		case "adj":
			state = fwConfig.PS.AdjConv
		}

		// If switch is Disabled (State 2), skip it
		if state == 2 {
			continue
		}

		newIDMap[currentID] = name
		newShortKeyByID[currentID] = shortKey
		currentID++
	}

	// 2. Dew Heaters
	for i := range fwConfig.DH {
		// If heater is Disabled (Mode 5), skip it to hide from ASCOM
		if fwConfig.DH[i].M == 5 {
			continue
		}

		internalName := fmt.Sprintf("pwm%d", i+1)
		shortKey := fmt.Sprintf("pwm%d", i+1)

		newIDMap[currentID] = internalName
		newShortKeyByID[currentID] = shortKey
		currentID++
	}

	// 3. Master Power (Always Last)
	if config.Get().EnableMasterPower {
		newIDMap[currentID] = "master_power"
		newShortKeyByID[currentID] = "all"
	}

	// Update Global Config with mutex protection
	// This ensures thread-safe access during concurrent web requests
	config.SwitchMapMutex.Lock()
	config.SwitchIDMap = newIDMap
	config.ShortSwitchKeyByID = newShortKeyByID
	config.SwitchMapMutex.Unlock()

	// Prune any SwitchNames entry that no longer corresponds to something active in the map just
	// rebuilt above - otherwise a switch/sensor that becomes disabled leaves its display name
	// behind forever (see this function's doc comment history / config.PruneInactiveSwitchNames).
	// Built from newIDMap directly rather than the just-published config.SwitchIDMap, so this
	// doesn't need to hold SwitchMapMutex again.
	activeInternalNames := make(map[string]bool, len(newIDMap))
	for _, name := range newIDMap {
		activeInternalNames[name] = true
	}
	config.PruneInactiveSwitchNames(activeInternalNames)

	logger.Info("Switch configuration sync complete. Total Switches: %d", len(newIDMap))
}
