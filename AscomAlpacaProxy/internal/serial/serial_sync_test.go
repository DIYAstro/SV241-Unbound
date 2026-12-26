package serial

import (
	"encoding/json"
	"testing"
)

// The lens temperature switches must keep their old IDs unless heater 2 has its own probe: with
// firmware without "lp", or with no probe assigned to heater 2, a single "Lens Temperature" is
// shown whenever either heater needs it. "Lens Temperature 2" appears only with a probe on heater 2.
func TestLensTempSwitches(t *testing.T) {
	const (
		manual  = 0
		pid     = 1
		ambient = 2
		minTemp = 4
		off     = 5
	)
	tests := []struct {
		name       string
		fwConfig   string // firmware {"get":"config"} reply, only the "lp" part matters here
		h1, h2     int
		alwaysShow bool
		wantLens1  bool
		wantLens2  bool
	}{
		// Legacy: firmware without "lp", or no probe assigned to a heater.
		{"old firmware, heater 1 PID", `{}`, pid, ambient, false, true, false},
		{"old firmware, both PID", `{}`, pid, pid, false, true, false},
		{"old firmware, only heater 2 PID", `{}`, manual, pid, false, true, false},
		{"empty lp, only heater 2 Min-Temp", `{"lp":[]}`, ambient, minTemp, false, true, false},
		{"probe found but unassigned, both PID", `{"lp":[{"id":"28FF000000000001","o":0,"h":-1}]}`, pid, pid, false, true, false},
		{"legacy, no heater needs it", `{"lp":[]}`, manual, ambient, false, false, false},
		{"legacy, always show", `{"lp":[]}`, manual, ambient, true, true, false},

		// Strict, one probe.
		{"one probe on heater 1, both PID", `{"lp":[{"id":"28FF000000000001","o":0,"h":0}]}`, pid, pid, false, true, false},
		{"one probe on heater 2, both PID", `{"lp":[{"id":"28FF000000000001","o":0,"h":1}]}`, pid, pid, false, true, true},
		{"one probe on heater 2, only heater 2 PID", `{"lp":[{"id":"28FF000000000001","o":0,"h":1}]}`, manual, pid, false, false, true},
		{"one probe on heater 2, heater 2 manual", `{"lp":[{"id":"28FF000000000001","o":0,"h":1}]}`, manual, manual, false, false, false},
		{"one probe on heater 2, always show", `{"lp":[{"id":"28FF000000000001","o":0,"h":1}]}`, manual, manual, true, true, true},

		// Strict, two probes.
		{"two probes, both PID", `{"lp":[{"id":"28FF000000000001","o":0,"h":0},{"id":"28FF000000000002","o":0.5,"h":1}]}`, pid, pid, false, true, true},
		{"two probes, heater 1 Min-Temp, heater 2 manual", `{"lp":[{"id":"28FF000000000001","o":0,"h":0},{"id":"28FF000000000002","o":0,"h":1}]}`, minTemp, manual, false, true, false},
		{"two probes, heater 2 disabled", `{"lp":[{"id":"28FF000000000001","o":0,"h":0},{"id":"28FF000000000002","o":0,"h":1}]}`, pid, off, false, true, false},
		{"two probes, none PID, always show", `{"lp":[{"id":"28FF000000000001","o":0,"h":0},{"id":"28FF000000000002","o":0,"h":1}]}`, manual, ambient, true, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var fw struct {
				LP []fwLensProbe `json:"lp"`
			}
			if err := json.Unmarshal([]byte(tc.fwConfig), &fw); err != nil {
				t.Fatalf("bad test firmware config: %v", err)
			}
			lens1, lens2 := lensTempSwitches(tc.h1, tc.h2, fw.LP, tc.alwaysShow)
			if lens1 != tc.wantLens1 || lens2 != tc.wantLens2 {
				t.Errorf("lensTempSwitches = (lens1 %v, lens2 %v), want (%v, %v)", lens1, lens2, tc.wantLens1, tc.wantLens2)
			}
		})
	}
}
