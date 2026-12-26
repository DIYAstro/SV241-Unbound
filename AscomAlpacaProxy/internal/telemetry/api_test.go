package telemetry

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"sv241pro-alpaca-proxy/internal/database"
	"testing"
)

// The history JSON reports "lens2" as null (a gap in the charts) for a row without a second lens
// temperature - legacy mode or an old row - and as the value otherwise, never as 0.
func TestHandleGetHistory_Lens2Null(t *testing.T) {
	if err := database.Init(filepath.Join(t.TempDir(), "telemetry.db")); err != nil {
		t.Fatalf("database.Init: %v", err)
	}
	t.Cleanup(database.Close)

	if err := database.InsertTelemetry(database.TelemetryRecord{Timestamp: 100, TempLens: 5.5}); err != nil {
		t.Fatalf("insert row without t_lens2: %v", err)
	}
	lens2 := 7.25
	if err := database.InsertTelemetry(database.TelemetryRecord{Timestamp: 200, TempLens: 6.5, TempLens2: &lens2}); err != nil {
		t.Fatalf("insert row with t_lens2: %v", err)
	}

	rec := httptest.NewRecorder()
	HandleGetHistory(rec, httptest.NewRequest("GET", "/api/v1/telemetry/history?start=0&end=1000", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}

	var points []map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &points); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(points) != 2 {
		t.Fatalf("got %d points, want 2", len(points))
	}
	if got := string(points[0]["lens2"]); got != "null" {
		t.Errorf("row without t_lens2: lens2 = %s, want null", got)
	}
	if got := string(points[1]["lens2"]); got != "7.25" {
		t.Errorf("row with t_lens2: lens2 = %s, want 7.25", got)
	}
}
