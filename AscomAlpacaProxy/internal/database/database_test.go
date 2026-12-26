package database

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// A database from before the second lens probe gets the temp_lens2 column on Init, and its old rows
// read back as nil (NULL) rather than 0 - same for new rows without a reading (legacy mode). Only a
// row that really has a value returns it.
func TestTempLens2NullStaysNull(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telemetry.db")

	// An "old" database: the original schema without temp_lens2, with one row in it.
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open old database: %v", err)
	}
	if _, err := old.Exec(`CREATE TABLE telemetry_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT, timestamp INTEGER NOT NULL,
		voltage REAL, current REAL, power REAL, temp_amb REAL, hum_amb REAL, dew_point REAL,
		temp_lens REAL, pwm1 INTEGER, pwm2 INTEGER, dc1 INTEGER, dc2 INTEGER, dc3 INTEGER,
		dc4 INTEGER, dc5 INTEGER, usbc12 INTEGER, usb345 INTEGER, adj_conv REAL)`); err != nil {
		t.Fatalf("create old schema: %v", err)
	}
	if _, err := old.Exec(`INSERT INTO telemetry_log (timestamp, voltage, current, power, temp_amb, hum_amb,
		dew_point, temp_lens, pwm1, pwm2, dc1, dc2, dc3, dc4, dc5, usbc12, usb345, adj_conv)
		VALUES (100, 12.1, 900, 10.9, 8.0, 80.0, 4.7, 4.5, 30, 0, 1, 0, 0, 0, 0, 1, 1, 0)`); err != nil {
		t.Fatalf("insert old row: %v", err)
	}
	old.Close()

	if err := Init(path); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(Close)

	if err := InsertTelemetry(TelemetryRecord{Timestamp: 200, TempLens: 5.5}); err != nil {
		t.Fatalf("insert row without t_lens2: %v", err)
	}
	lens2 := 7.25
	if err := InsertTelemetry(TelemetryRecord{Timestamp: 300, TempLens: 6.5, TempLens2: &lens2}); err != nil {
		t.Fatalf("insert row with t_lens2: %v", err)
	}

	records, err := GetHistory(0, 1000, "")
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("got %d records, want 3", len(records))
	}
	for _, r := range records[:2] {
		if r.TempLens2 != nil {
			t.Errorf("row %d: TempLens2 = %v, want nil (NULL)", r.Timestamp, *r.TempLens2)
		}
	}
	if r := records[2]; r.TempLens2 == nil || *r.TempLens2 != lens2 {
		t.Errorf("row %d: TempLens2 = %v, want %v", r.Timestamp, r.TempLens2, lens2)
	}
	if records[0].TempLens != 4.5 {
		t.Errorf("old row: TempLens = %v, want 4.5", records[0].TempLens)
	}
}
