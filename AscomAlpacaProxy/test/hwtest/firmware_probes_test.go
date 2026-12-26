//go:build hwtest

package hwtest

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type probeInfo struct {
	ID string   `json:"id"`
	T  *float64 `json:"t"`
	H  int      `json:"h"`
}

// probesReply is the parsed {"get":"probes"} / {"command":"rescan_probes"} reply. Raw keeps the
// whole object, for checks on the type of "legacy" and "parasite".
type probesReply struct {
	Probes []probeInfo
	Raw    map[string]interface{}
}

func parseProbesReply(t *testing.T, resp string) probesReply {
	t.Helper()
	var out struct {
		Probes []probeInfo `json:"probes"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp), &out), "probes response was not valid JSON: %s", resp)
	var raw map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(resp), &raw), "probes response was not a JSON object: %s", resp)
	return probesReply{Probes: out.Probes, Raw: raw}
}

// getProbes fetches {"get":"probes"}.
func getProbes(t *testing.T, conn *SerialConn) probesReply {
	t.Helper()
	return parseProbesReply(t, mustSendCommand(t, conn, `{"get":"probes"}`, 3*time.Second))
}

// probesLegacy returns the "legacy" flag of {"get":"probes"}, failing if it is missing or no bool.
func probesLegacy(t *testing.T, conn *SerialConn) bool {
	t.Helper()
	reply := getProbes(t, conn)
	legacy, ok := reply.Raw["legacy"].(bool)
	require.True(t, ok, "get:probes must report \"legacy\" as a bool: %v", reply.Raw)
	return legacy
}

// requireProbe skips the test unless at least one probe is on the bus, and returns its ID.
func requireProbe(t *testing.T, conn *SerialConn) string {
	t.Helper()
	probes := getProbes(t, conn).Probes
	if len(probes) == 0 {
		t.Skip("no DS18B20 lens probe found on the bus")
	}
	return probes[0].ID
}

// dallasCRC8 is the Dallas/Maxim 1-Wire CRC8 (poly 0x31 reflected), used to build a ROM id that is
// valid but not present on the bus.
func dallasCRC8(data []byte) byte {
	var crc byte
	for _, b := range data {
		crc ^= b
		for i := 0; i < 8; i++ {
			if crc&1 != 0 {
				crc = (crc >> 1) ^ 0x8C
			} else {
				crc >>= 1
			}
		}
	}
	return crc
}

// fakeValidID returns a CRC-valid ROM id (28-family) that is unlikely to exist on the bus.
func fakeValidID() string {
	rom := []byte{0x28, 0xDE, 0xAD, 0xBE, 0xEF, 0x01, 0x02}
	return fmt.Sprintf("%X%02X", rom, dallasCRC8(rom))
}

func lpOf(cfg map[string]interface{}) []interface{} {
	lp, _ := cfg["lp"].([]interface{})
	return lp
}

// sensorsAfterSettle waits for a few measurement cycles (1 s each) after a config change and
// returns {"get":"sensors"}.
func sensorsAfterSettle(t *testing.T, conn *SerialConn) map[string]interface{} {
	t.Helper()
	time.Sleep(3 * time.Second)
	sensors, err := getSensors(conn)
	require.NoError(t, err)
	return sensors
}

func TestProbes_GetProbesReturnsValidID(t *testing.T) {
	conn := openConnForTest(t)
	id := requireProbe(t, conn)
	assert.Len(t, id, 16)
	assert.Equal(t, strings.ToUpper(id), id)
}

func TestProbes_GetProbesReportsLegacyAndParasite(t *testing.T) {
	conn := openConnForTest(t)
	reply := getProbes(t, conn)
	_, ok := reply.Raw["legacy"].(bool)
	assert.True(t, ok, "\"legacy\" must be a bool: %v", reply.Raw)
	_, ok = reply.Raw["parasite"].(bool)
	assert.True(t, ok, "\"parasite\" must be a bool: %v", reply.Raw)
}

func TestProbes_RescanFindsSameProbe(t *testing.T) {
	conn := openConnForTest(t)
	id := requireProbe(t, conn)

	resp := mustSendCommand(t, conn, `{"command":"rescan_probes"}`, 5*time.Second)
	reply := parseProbesReply(t, resp)
	found := false
	for _, p := range reply.Probes {
		if p.ID == id {
			found = true
		}
	}
	assert.True(t, found, "rescan must find probe %s again: %s", id, resp)

	// Exactly one reply line: nothing else may follow it (the proxy reads one line per command).
	extra, err := conn.readLine(500 * time.Millisecond)
	if err == nil {
		assert.Empty(t, strings.TrimSpace(extra), "rescan_probes must answer with a single line")
	}
}

func TestProbes_DuplicateIDRejected(t *testing.T) {
	conn := openConnForTest(t)
	id := requireProbe(t, conn)
	snapshot, err := getConfigSnapshot(conn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = restoreConfigSnapshot(conn, snapshot) })

	before := getConfig(t, conn)
	resp := mustSendCommand(t, conn, fmt.Sprintf(`{"sc":{"lp":[{"id":%q,"o":0,"h":0},{"id":%q,"o":0,"h":1}]}}`, id, id), 5*time.Second)
	assert.Contains(t, resp, `"error"`)
	assert.Equal(t, before["lp"], getConfig(t, conn)["lp"], "config must stay unchanged after a rejected table")
}

func TestProbes_SameHeaterTwiceRejected(t *testing.T) {
	conn := openConnForTest(t)
	id := requireProbe(t, conn)
	snapshot, err := getConfigSnapshot(conn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = restoreConfigSnapshot(conn, snapshot) })

	before := getConfig(t, conn)
	resp := mustSendCommand(t, conn, fmt.Sprintf(`{"sc":{"lp":[{"id":%q,"o":0,"h":0},{"id":%q,"o":0,"h":0}]}}`, id, fakeValidID()), 5*time.Second)
	assert.Contains(t, resp, `"error"`)
	assert.Equal(t, before["lp"], getConfig(t, conn)["lp"])
}

func TestProbes_InvalidCRCRejected(t *testing.T) {
	conn := openConnForTest(t)
	snapshot, err := getConfigSnapshot(conn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = restoreConfigSnapshot(conn, snapshot) })

	good := fakeValidID()
	bad := good[:14] + "00"
	if bad == good {
		bad = good[:14] + "01"
	}
	before := getConfig(t, conn)
	resp := mustSendCommand(t, conn, fmt.Sprintf(`{"sc":{"lp":[{"id":%q,"o":0,"h":0}]}}`, bad), 5*time.Second)
	assert.Contains(t, resp, `"error"`)
	assert.Equal(t, before["lp"], getConfig(t, conn)["lp"])
}

// Legacy mode (no probe assigned to a heater) behaves like firmware without probe assignment:
// t_lens is the first probe found and t_lens2 stays null. Once a probe is assigned, each heater
// only gets its own probe.
func TestProbes_LegacyAndStrictModes(t *testing.T) {
	conn := openConnForTest(t)
	id := requireProbe(t, conn)
	snapshot, err := getConfigSnapshot(conn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = restoreConfigSnapshot(conn, snapshot) })

	// Empty table: legacy.
	setConfig(t, conn, `{"lp":[]}`)
	sensors := sensorsAfterSettle(t, conn)
	assert.NotNil(t, sensors["t_lens"], "legacy: t_lens must be the first probe found")
	assert.Contains(t, sensors, "t_lens2")
	assert.Nil(t, sensors["t_lens2"], "legacy: t_lens2 must be null")
	assert.True(t, probesLegacy(t, conn), "empty table must be legacy")

	// Probe known but assigned to no heater: still legacy.
	cfg := setConfig(t, conn, fmt.Sprintf(`{"lp":[{"id":%q,"o":0,"h":-1}]}`, id))
	require.Len(t, lpOf(cfg), 1, "entry should be stored: %v", cfg)
	sensors = sensorsAfterSettle(t, conn)
	assert.True(t, probesLegacy(t, conn), "a probe without a heater must keep legacy mode")
	assert.NotNil(t, sensors["t_lens"], "legacy with an unassigned probe: t_lens must have a value")
	assert.Nil(t, sensors["t_lens2"])

	// Assigned to heater 1: strict, heater 2 has no probe.
	cfg = setConfig(t, conn, fmt.Sprintf(`{"lp":[{"id":%q,"o":0,"h":0}]}`, id))
	require.Len(t, lpOf(cfg), 1, "assignment should be stored: %v", cfg)
	sensors = sensorsAfterSettle(t, conn)
	assert.False(t, probesLegacy(t, conn), "an assigned probe must end legacy mode")
	assert.NotNil(t, sensors["t_lens"], "probe on heater 1: t_lens must have a value")
	assert.Nil(t, sensors["t_lens2"], "probe on heater 1: t_lens2 must be null")

	// Assigned to heater 2 only: heater 1 has no probe.
	setConfig(t, conn, fmt.Sprintf(`{"lp":[{"id":%q,"o":0,"h":1}]}`, id))
	sensors = sensorsAfterSettle(t, conn)
	assert.False(t, probesLegacy(t, conn))
	assert.Nil(t, sensors["t_lens"], "probe on heater 2 only: t_lens must be null")
	assert.NotNil(t, sensors["t_lens2"], "probe on heater 2 only: t_lens2 must have a value")
}

func TestProbes_FactoryResetClearsAssignment(t *testing.T) {
	conn := openConnForTest(t)
	id := requireProbe(t, conn)
	snapshot, err := getConfigSnapshot(conn)
	require.NoError(t, err)

	setConfig(t, conn, fmt.Sprintf(`{"lp":[{"id":%q,"o":0,"h":0}]}`, id))
	_, err = conn.sendCommand(`{"command":"factory_reset"}`, 3*time.Second)
	require.NoError(t, err)
	conn.Close()
	time.Sleep(4 * time.Second) // device restarts

	conn2 := openConnForTest(t)
	assert.Empty(t, lpOf(getConfig(t, conn2)), "factory_reset must clear the lens probe table")
	t.Cleanup(func() { _ = restoreConfigSnapshot(conn2, snapshot) })
}
