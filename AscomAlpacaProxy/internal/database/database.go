package database

import (
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite" // Pure Go SQLite driver
)

var (
	db *sql.DB
)

// Init opens the database and ensures the schema exists.
func Init(dbPath string) error {
	var err error
	db, err = sql.Open("sqlite", dbPath)
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}

	// Performance tuning
	if _, err := db.Exec("PRAGMA journal_mode=WAL;"); err != nil {
		return fmt.Errorf("failed to set WAL mode: %w", err)
	}

	// Create table
	schema := `
	CREATE TABLE IF NOT EXISTS telemetry_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		timestamp INTEGER NOT NULL,
		voltage REAL,
		current REAL,
		power REAL,
		temp_amb REAL,
		hum_amb REAL,
		dew_point REAL,
		temp_lens REAL,
		pwm1 INTEGER,
		pwm2 INTEGER,
		dc1 INTEGER,
		dc2 INTEGER,
		dc3 INTEGER,
		dc4 INTEGER,
		dc5 INTEGER,
		usbc12 INTEGER,
		usb345 INTEGER,
		adj_conv REAL
	);
	CREATE INDEX IF NOT EXISTS idx_timestamp ON telemetry_log(timestamp);
	`
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("failed to create schema: %w", err)
	}

	if err := migrateAddDeviceSerialColumn(); err != nil {
		return fmt.Errorf("failed to migrate telemetry_log schema: %w", err)
	}

	if err := migrateAddCurrentLimitActiveColumn(); err != nil {
		return fmt.Errorf("failed to migrate telemetry_log schema: %w", err)
	}

	if err := migrateAddWeatherColumns(); err != nil {
		return fmt.Errorf("failed to migrate telemetry_log schema: %w", err)
	}

	if err := migrateAddSensorDryingColumn(); err != nil {
		return fmt.Errorf("failed to migrate telemetry_log schema: %w", err)
	}

	if err := migrateAddTempLens2Column(); err != nil {
		return fmt.Errorf("failed to migrate telemetry_log schema: %w", err)
	}

	return nil
}

// migrateAddTempLens2Column adds telemetry_log.temp_lens2 (the lens probe assigned to dew heater 2)
// for installs whose database predates it - same PRAGMA table_info check as the other migrateAdd*
// functions. Existing rows get NULL and stay NULL on read (shown as a gap, not as 0 °C).
func migrateAddTempLens2Column() error {
	rows, err := db.Query("PRAGMA table_info(telemetry_log)")
	if err != nil {
		return err
	}
	defer rows.Close()

	hasColumn := false
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dfltValue sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return err
		}
		if name == "temp_lens2" {
			hasColumn = true
			break
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if hasColumn {
		return nil
	}

	_, err = db.Exec("ALTER TABLE telemetry_log ADD COLUMN temp_lens2 REAL")
	return err
}

// migrateAddDeviceSerialColumn adds telemetry_log.device_serial for installs whose database
// predates the per-box naming feature - SQLite has no "ADD COLUMN IF NOT EXISTS", so this checks
// PRAGMA table_info first. Existing rows get NULL (meaning "recorded before this existed / unknown
// device"), which read/display code treats explicitly rather than backfilling - there's no way to
// know after the fact which device actually recorded them.
func migrateAddDeviceSerialColumn() error {
	rows, err := db.Query("PRAGMA table_info(telemetry_log)")
	if err != nil {
		return err
	}
	defer rows.Close()

	hasColumn := false
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dfltValue sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return err
		}
		if name == "device_serial" {
			hasColumn = true
			break
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if hasColumn {
		return nil
	}

	_, err = db.Exec("ALTER TABLE telemetry_log ADD COLUMN device_serial TEXT")
	return err
}

// migrateAddCurrentLimitActiveColumn adds telemetry_log.current_limit_active for installs whose
// database predates the heater current-limit feature - same PRAGMA table_info check as
// migrateAddDeviceSerialColumn above (SQLite has no "ADD COLUMN IF NOT EXISTS"). Existing rows
// get NULL (0 via COALESCE on read, see GetHistory) - correctly reads as "not throttled", since
// the feature doesn't exist yet on rows recorded before this column did.
func migrateAddCurrentLimitActiveColumn() error {
	rows, err := db.Query("PRAGMA table_info(telemetry_log)")
	if err != nil {
		return err
	}
	defer rows.Close()

	hasColumn := false
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dfltValue sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return err
		}
		if name == "current_limit_active" {
			hasColumn = true
			break
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if hasColumn {
		return nil
	}

	_, err = db.Exec("ALTER TABLE telemetry_log ADD COLUMN current_limit_active INTEGER")
	return err
}

// migrateAddSensorDryingColumn adds telemetry_log.sensor_drying_active for installs whose database
// predates the "sd" field (SHT40 Auto-Dry status, see GitHub issue #9's drift investigation) - same
// PRAGMA table_info check as the other migrateAdd* functions. Existing rows get NULL (0 via
// COALESCE on read, see GetHistory) - correctly reads as "not drying", since the field doesn't
// exist yet on rows recorded before this column did.
func migrateAddSensorDryingColumn() error {
	rows, err := db.Query("PRAGMA table_info(telemetry_log)")
	if err != nil {
		return err
	}
	defer rows.Close()

	hasColumn := false
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dfltValue sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return err
		}
		if name == "sensor_drying_active" {
			hasColumn = true
			break
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if hasColumn {
		return nil
	}

	_, err = db.Exec("ALTER TABLE telemetry_log ADD COLUMN sensor_drying_active INTEGER")
	return err
}

// weatherColumns lists the telemetry_log columns backing the optional Open-Meteo recording feature
// (see config.LogWeatherToTelemetry) - one nullable REAL column per internal/weather.WeatherData
// field actually used here. NULL (not 0) means "no weather data recorded for this row" - either the
// feature was off, or the weather service hadn't fetched anything yet - since 0 is itself a
// plausible real reading for several of these (temperature, wind speed, precipitation).
var weatherColumns = []string{
	"weather_temp", "weather_humidity", "weather_dew_point", "weather_pressure",
	"weather_wind_speed", "weather_wind_direction", "weather_wind_gust",
	"weather_cloud_cover", "weather_precipitation",
}

// migrateAddWeatherColumns adds telemetry_log's weather_* columns for installs whose database
// predates the optional Open-Meteo recording feature - same PRAGMA table_info check as the other
// migrateAdd* functions (SQLite has no "ADD COLUMN IF NOT EXISTS", and no way to add several
// columns in one ALTER TABLE statement either, hence the loop).
func migrateAddWeatherColumns() error {
	rows, err := db.Query("PRAGMA table_info(telemetry_log)")
	if err != nil {
		return err
	}
	defer rows.Close()

	hasColumn := false
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dfltValue sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return err
		}
		if name == "weather_temp" {
			hasColumn = true
			break
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if hasColumn {
		return nil
	}

	for _, col := range weatherColumns {
		if _, err := db.Exec("ALTER TABLE telemetry_log ADD COLUMN " + col + " REAL"); err != nil {
			return err
		}
	}
	return nil
}

// Close closes the database connection.
func Close() {
	if db != nil {
		db.Close()
	}
}

// Checkpoint forces a WAL checkpoint and truncates the WAL file.
func Checkpoint() error {
	if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
		return fmt.Errorf("failed to checkpoint WAL: %w", err)
	}
	return nil
}

// TelemetryData mirrors the structure used in other parts of the app
// We define it here or import it? Ideally we import from telemetry, but telemetry imports database, causing cycle.
// So we define a struct here or verify if we can pass discrete values.
// Providing a struct here is safer.
type TelemetryRecord struct {
	Timestamp int64
	Voltage   float64
	Current   float64
	Power     float64
	TempAmb   float64
	HumAmb    float64
	DewPoint  float64
	TempLens  float64
	PWM1      int
	PWM2      int
	DC1       int
	DC2       int
	DC3       int
	DC4       int
	DC5       int
	USBC12    int
	USB345    int
	AdjConv   float64
	// CurrentLimitActive: 1 if the box-wide heater current-limit ramp (see config.
	// current_limit_enabled/_amps) was reducing output at the moment this row was recorded, 0
	// otherwise - including on rows recorded before this feature/column existed (see
	// migrateAddCurrentLimitActiveColumn).
	CurrentLimitActive int
	// DeviceSerial identifies which physical SV241 box recorded this row (the MAC address
	// reported in {"get":"version"}, see config.GetActiveDeviceSerial) - "" for rows recorded
	// before this field existed, or if no device had connected yet at logging time.
	DeviceSerial string
	// Weather* fields mirror internal/weather.WeatherData, recorded only when
	// config.LogWeatherToTelemetry is on and the service has fetched at least once - real pointers
	// (not float64) so "no data" round-trips as SQL NULL rather than a misleading 0, see
	// weatherColumns' doc comment.
	WeatherTemp          *float64
	WeatherHumidity      *float64
	WeatherDewPoint      *float64
	WeatherPressure      *float64
	WeatherWindSpeed     *float64
	WeatherWindDirection *float64
	WeatherWindGust      *float64
	WeatherCloudCover    *float64
	WeatherPrecipitation *float64
	// SensorDryingActive: 1 if an SHT40 Auto-Dry cycle (heater pulse or its post-heat cooldown) was
	// in progress at the moment this row was recorded, 0 otherwise - including on rows recorded
	// before this feature/column existed (see migrateAddSensorDryingColumn). Added for GitHub issue
	// #9's drift investigation, to let a correlation between drift and drying events be checked.
	SensorDryingActive int
	// TempLens2 is the lens probe assigned to dew heater 2 (TempLens is the one of heater 1). nil
	// (SQL NULL) in legacy mode (no probe assigned, the firmware reports t_lens2 as null), when the
	// probe has no reading, and for rows recorded before this column existed.
	TempLens2 *float64
}

// InsertTelemetry writes a record to the DB.
func InsertTelemetry(r TelemetryRecord) error {
	query := `
	INSERT INTO telemetry_log (
		timestamp, voltage, current, power, temp_amb, hum_amb, dew_point, temp_lens, pwm1, pwm2,
		dc1, dc2, dc3, dc4, dc5, usbc12, usb345, adj_conv, current_limit_active, device_serial,
		weather_temp, weather_humidity, weather_dew_point, weather_pressure,
		weather_wind_speed, weather_wind_direction, weather_wind_gust,
		weather_cloud_cover, weather_precipitation, sensor_drying_active, temp_lens2
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	_, err := db.Exec(query,
		r.Timestamp, r.Voltage, r.Current, r.Power, r.TempAmb, r.HumAmb, r.DewPoint, r.TempLens, r.PWM1, r.PWM2,
		r.DC1, r.DC2, r.DC3, r.DC4, r.DC5, r.USBC12, r.USB345, r.AdjConv, r.CurrentLimitActive, nullIfEmpty(r.DeviceSerial),
		r.WeatherTemp, r.WeatherHumidity, r.WeatherDewPoint, r.WeatherPressure,
		r.WeatherWindSpeed, r.WeatherWindDirection, r.WeatherWindGust,
		r.WeatherCloudCover, r.WeatherPrecipitation, r.SensorDryingActive, r.TempLens2,
	)
	return err
}

// nullIfEmpty turns "" into a real SQL NULL rather than storing an empty string - keeps
// "unknown device" rows (old data, or logged before any device had connected) consistent whether
// they predate the column entirely or were written by this exact build.
func nullIfEmpty(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// GetHistory returns records between start and end timestamps, optionally filtered to a single
// device's rows. Pass "" for deviceSerial to return every device's data (today's behavior).
// limit: for downsampling (e.g. GET every Nth record could be done in SQL with row_number or MOD,
// but simple filtering is easier first).
// Actually, basic query is fine, downsampling can be done by API or SQL modulo if needed.
func GetHistory(start, end int64, deviceSerial string) ([]TelemetryRecord, error) {
	query := `SELECT timestamp, voltage, current, power, temp_amb, hum_amb, dew_point, temp_lens, pwm1, pwm2,
	                 dc1, dc2, dc3, dc4, dc5, usbc12, usb345, adj_conv,
	                 COALESCE(current_limit_active, 0), COALESCE(device_serial, ''),
	                 weather_temp, weather_humidity, weather_dew_point, weather_pressure,
	                 weather_wind_speed, weather_wind_direction, weather_wind_gust,
	                 weather_cloud_cover, weather_precipitation, COALESCE(sensor_drying_active, 0), temp_lens2
	          FROM telemetry_log
	          WHERE timestamp BETWEEN ? AND ?`
	args := []interface{}{start, end}
	if deviceSerial != "" {
		query += ` AND device_serial = ?`
		args = append(args, deviceSerial)
	}
	query += ` ORDER BY timestamp ASC`

	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []TelemetryRecord
	for rows.Next() {
		var r TelemetryRecord
		if err := rows.Scan(
			&r.Timestamp, &r.Voltage, &r.Current, &r.Power, &r.TempAmb, &r.HumAmb, &r.DewPoint, &r.TempLens, &r.PWM1, &r.PWM2,
			&r.DC1, &r.DC2, &r.DC3, &r.DC4, &r.DC5, &r.USBC12, &r.USB345, &r.AdjConv, &r.CurrentLimitActive, &r.DeviceSerial,
			&r.WeatherTemp, &r.WeatherHumidity, &r.WeatherDewPoint, &r.WeatherPressure,
			&r.WeatherWindSpeed, &r.WeatherWindDirection, &r.WeatherWindGust,
			&r.WeatherCloudCover, &r.WeatherPrecipitation, &r.SensorDryingActive, &r.TempLens2,
		); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, nil
}

// GetDistinctDates returns a list of YYYY-MM-DD strings present in the DB.
func GetDistinctDates() ([]string, error) {
	// sqlite 'unixepoch' modifier requires a relatively recent version, modernc should support it.
	query := `SELECT DISTINCT date(timestamp, 'unixepoch', 'localtime') as day FROM telemetry_log ORDER BY day DESC`

	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var dates []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			continue
		}
		dates = append(dates, d)
	}
	return dates, nil
}

// PruneOldTelemetry keeps at least the specified number of recorded astronomical nights.
// This deletes data older than the oldest of the last N distinct recorded nights.
// Uses noon-to-noon boundaries (subtracts 12 hours before calculating date).
func PruneOldTelemetry(minNights int) error {
	if minNights <= 0 {
		return nil // Keep everything
	}

	// Step 1: Get the last N distinct recorded nights (noon-to-noon)
	// Subtract 43200 seconds (12 hours) to shift boundary from midnight to noon
	queryDates := `
		SELECT DISTINCT date(timestamp - 43200, 'unixepoch', 'localtime') as night 
		FROM telemetry_log 
		ORDER BY night DESC 
		LIMIT ?`

	rows, err := db.Query(queryDates, minNights)
	if err != nil {
		return fmt.Errorf("failed to query distinct nights: %w", err)
	}
	defer rows.Close()

	var nights []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			continue
		}
		nights = append(nights, d)
	}

	// If we have fewer recorded nights than minNights, keep everything
	if len(nights) < minNights {
		return nil
	}

	// Step 2: Get the oldest night we want to keep
	oldestNightToKeep := nights[len(nights)-1] // Last in the DESC list = oldest of the N

	// Step 3: Delete everything before that night (using same noon-to-noon logic)
	queryDelete := `
		DELETE FROM telemetry_log 
		WHERE date(timestamp - 43200, 'unixepoch', 'localtime') < ?`

	if _, err := db.Exec(queryDelete, oldestNightToKeep); err != nil {
		return fmt.Errorf("failed to prune old records: %w", err)
	}

	return nil
}
