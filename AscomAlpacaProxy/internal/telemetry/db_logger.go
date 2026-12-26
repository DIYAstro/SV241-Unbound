package telemetry

import (
	"os"
	"path/filepath"
	"time"

	"sv241pro-alpaca-proxy/internal/config"
	"sv241pro-alpaca-proxy/internal/database"
	"sv241pro-alpaca-proxy/internal/logger"
	"sv241pro-alpaca-proxy/internal/serial"
	"sv241pro-alpaca-proxy/internal/weather"
)

// Init initializes the database logging system.
func Init() {
	configDir, _ := os.UserConfigDir()
	appDir := filepath.Join(configDir, "SV241AlpacaProxy")
	if err := os.MkdirAll(appDir, 0755); err != nil {
		logger.Error("Failed to create app directory: %v", err)
		return
	}

	dbPath := filepath.Join(appDir, "alpaca_proxy.db")
	if err := database.Init(dbPath); err != nil {
		logger.Error("Failed to initialize database: %v", err)
		return
	}

	// Prune old data based on config
	conf := config.Get()
	if conf.HistoryRetentionNights > 0 {
		if err := database.PruneOldTelemetry(conf.HistoryRetentionNights); err != nil {
			logger.Error("Failed to prune old telemetry: %v", err)
		}
	}

	// Always checkpoint WAL at startup to consolidate data and keep file size small
	if err := database.Checkpoint(); err != nil {
		logger.Error("Failed to checkpoint WAL at startup: %v", err)
	}

	// Start the logging loop (unless disabled)
	go loggingLoop()
}

func loggingLoop() {
	conf := config.Get()
	interval := time.Duration(conf.TelemetryInterval) * time.Second

	// If interval is 0, telemetry logging is disabled
	if interval <= 0 {
		logger.Info("Database Telemetry Logging disabled (interval=0).")
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	logger.Info("Database Telemetry Logging started. Interval: %v", interval)

	// Calculate next cleanup time (next 12:00 PM)
	now := time.Now()
	nextPruneTime := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location())
	if now.After(nextPruneTime) {
		nextPruneTime = nextPruneTime.Add(24 * time.Hour)
	}
	logger.Info("Next database cleanup scheduled for: %v", nextPruneTime.Format(time.RFC1123))

	for range ticker.C {
		// Daily cleanup check
		if time.Now().After(nextPruneTime) {
			logger.Info("Running scheduled daily database cleanup...")
			retentionNights := config.Get().HistoryRetentionNights
			if retentionNights > 0 {
				if err := database.PruneOldTelemetry(retentionNights); err != nil {
					logger.Error("Failed to prune old telemetry: %v", err)
				} else {
					logger.Info("Daily database cleanup completed successfully.")
				}
			}

			// Always checkpoint to keep WAL size under control
			if err := database.Checkpoint(); err != nil {
				logger.Error("Failed to perform daily WAL checkpoint: %v", err)
			} else {
				logger.Info("Daily WAL checkpoint completed.")
			}

			// Schedule next run for tomorrow 12:00 PM
			nextPruneTime = nextPruneTime.Add(24 * time.Hour)
			logger.Info("Next database cleanup scheduled for: %v", nextPruneTime.Format(time.RFC1123))
		}

		logTelemetry()
	}
}

func logTelemetry() {
	// 1. Get current conditions (thread-safe copy)
	serial.Conditions.RLock()
	data := serial.Conditions.Data
	serial.Conditions.RUnlock()

	if data == nil {
		return // No data yet
	}

	// Helper to safely get float
	getFloat := func(key string) float64 {
		if v, ok := data[key]; ok {
			// It might be float64 or int or string depending on JSON unmarshal, usually float64
			switch val := v.(type) {
			case float64:
				return val
			case int:
				return float64(val)
			default:
				return 0
			}
		}
		return 0
	}

	getInt := func(key string) int {
		if v, ok := data[key]; ok {
			switch val := v.(type) {
			case float64:
				return int(val)
			case int:
				return val
			default:
				return 0
			}
		}
		return 0
	}

	// "cl" comes from the same get:sensors response as pwm1/pwm2 above (Conditions.Data, not
	// Status.Data - that's only switch on/off state, see the switch-mapping block below), so it
	// reads via the same `data` map, not `statusData`. Plain 0/1 (see sensors.cpp), decodes as
	// float64 into Go's generic map, not bool.
	currentLimitActive := 0
	if v, ok := data["cl"].(float64); ok && v >= 1 {
		currentLimitActive = 1
	}

	// "sd" (SHT40 Auto-Dry active, see GitHub issue #9's drift investigation) - same 0/1 convention
	// as "cl" above.
	sensorDryingActive := 0
	if v, ok := data["sd"].(float64); ok && v >= 1 {
		sensorDryingActive = 1
	}

	record := database.TelemetryRecord{
		Timestamp:          time.Now().Unix(),
		DeviceSerial:       config.GetActiveDeviceSerial(),
		Voltage:            getFloat("v"),
		Current:            getFloat("i"),
		Power:              getFloat("p"),
		TempAmb:            getFloat("t_amb"),
		HumAmb:             getFloat("h_amb"),
		DewPoint:           getFloat("d"),
		TempLens:           getFloat("t_lens"),
		PWM1:               getInt("pwm1"),
		PWM2:               getInt("pwm2"),
		CurrentLimitActive: currentLimitActive,
		SensorDryingActive: sensorDryingActive,
	}

	// "t_lens2" (probe of dew heater 2) is null in legacy mode (no probe assigned) and while that
	// probe has no reading, and missing with older firmware - stored as NULL then, not as 0.
	if v, ok := data["t_lens2"].(float64); ok {
		record.TempLens2 = &v
	}

	// Opt-in (see config.LogWeatherToTelemetry's doc comment) - stamps the currently cached
	// Open-Meteo reading onto this row alongside the SV241's own sensors, so they can be compared
	// over days in the Data Explorer/CSV export. Local copies rather than taking the address of
	// wd's own fields directly, so this doesn't depend on WeatherService never mutating a
	// previously-published *WeatherData in place.
	if config.Get().LogWeatherToTelemetry {
		if wd := weather.GetService().GetData(); wd != nil {
			temp, hum, dew, pres := wd.Temperature, wd.Humidity, wd.DewPoint, wd.Pressure
			wspd, wdir, wgust, cloud, precip := wd.WindSpeed, wd.WindDir, wd.WindGust, wd.CloudCover, wd.Precipitation
			record.WeatherTemp, record.WeatherHumidity = &temp, &hum
			record.WeatherDewPoint, record.WeatherPressure = &dew, &pres
			record.WeatherWindSpeed, record.WeatherWindDirection = &wspd, &wdir
			record.WeatherWindGust, record.WeatherCloudCover = &wgust, &cloud
			record.WeatherPrecipitation = &precip
		}
	}

	// Add switch states
	serial.Status.RLock()
	statusData := serial.Status.Data
	serial.Status.RUnlock()

	if statusData != nil {
		// Helper for switches
		getSwitch := func(shortKey string) int {
			if val, ok := statusData[shortKey]; ok {
				switch v := val.(type) {
				case bool:
					if v {
						return 1
					} else {
						return 0
					}
				case float64:
					if v >= 1.0 {
						return 1
					}
					return 0
				default:
					return 0
				}
			}
			return 0
		}

		// Map from config keys. We hardcode mapping here or use the map logic from before?
		// The previous logic used config.ShortSwitchIDMap.
		// Let's assume standard names based on previous implementation.
		// Layout: dc1..dc5, usbc12, usb345, adj_conv

		// We need to resolve long names to short keys again?
		// Actually, `serial.Status.Data` uses short keys (e.g. "S1", "S2").
		// To be robust, we need to look up which switch corresponds to "dc1".
		// For now, let's use the same look up logic as before strictly if we want to be correct.

		config.SwitchMapMutex.RLock()
		// Replicate logic: iterate switch order, find short key
		switchOrder := []string{"dc1", "dc2", "dc3", "dc4", "dc5", "usbc12", "usb345", "adj_conv"}
		for i, longKey := range switchOrder {
			shortKey := config.ShortSwitchIDMap[longKey]
			val := 0

			// Check existence
			isEnabled := false
			for _, k := range config.SwitchIDMap {
				if k == longKey {
					isEnabled = true
					break
				}
			}

			if isEnabled {
				if longKey == "adj_conv" {
					if v, ok := statusData[shortKey]; ok {
						if f, ok := v.(float64); ok {
							record.AdjConv = f
						}
					}
				} else {
					val = getSwitch(shortKey)
					// Assign to correct field
					switch i {
					case 0:
						record.DC1 = val
					case 1:
						record.DC2 = val
					case 2:
						record.DC3 = val
					case 3:
						record.DC4 = val
					case 4:
						record.DC5 = val
					case 5:
						record.USBC12 = val
					case 6:
						record.USB345 = val
					}
				}
			}
		}
		config.SwitchMapMutex.RUnlock()
	}

	if err := database.InsertTelemetry(record); err != nil {
		logger.Error("Failed to insert telemetry: %v", err)
	}
}
