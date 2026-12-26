#include <Arduino.h>
#include <Wire.h>
#include <Adafruit_INA219.h>
#include <Adafruit_SHT4x.h>
#include <OneWire.h>
#include <DallasTemperature.h>
#include <ArduinoJson.h>
#include <math.h>

#include "config_manager.h"
#include "hardware_pins.h"
#include "sensors.h"
#include "dew_control.h"
#include "diagnostics.h"

// --- INA219 Constants ---
const float SHUNT_RESISTANCE_OHMS = 0.005; // The value of the shunt resistor (R005)
const uint16_t INA219_CALIB_VALUE = 20480;  // Pre-calculated calibration value for 32V, 10A, 0.005 Ohm shunt

// --- Constants ---
// Define a maximum size for all averaging buffers.
const int MAX_SENSOR_AVG_COUNT = 20;

// Sensor poll intervals and median-filter window, formerly user-configurable (the "ui"/"ac"
// blocks) - removed because there's no legitimate reason to run them off these defaults, and
// getting either wrong causes real harm: too short and the median filter fills with duplicate
// readings of the same not-yet-finished conversion instead of independent samples (INA219 needs
// ~136ms for a fresh bus+shunt pair after the averaging fix below, and DS18B20's own
// requestTemperatures() blocks up to 750ms - an interval below that would leave the sensor task
// essentially permanently blocked); too long (or too wide a median window) directly delays every
// consumer of these readings - most safety-relevant now that the current-limit heater throttling
// (dew_control.cpp) reads this same cache, but the dew heater PID loops (target = dew point +
// offset) are just as exposed to a sluggish sensor feed.
const unsigned long SHT40_INTERVAL_MS = 1000;
const unsigned long DS18B20_INTERVAL_MS = 1000;
const unsigned long INA219_INTERVAL_MS = 1000;
const int SENSOR_MEDIAN_WINDOW = 5;
static_assert(SENSOR_MEDIAN_WINDOW <= MAX_SENSOR_AVG_COUNT, "SENSOR_MEDIAN_WINDOW must fit MedianFilterBuf's fixed-size buffer");

static_assert(sizeof(SensorValues::lens_temperature) / sizeof(float) == MAX_DEW_HEATERS, "SensorValues::lens_temperature needs one slot per dew heater");

// --- The global sensor value cache ---
SensorValues sensor_cache;
// --- Mutex definition ---
SemaphoreHandle_t sensor_cache_mutex;

// --- Global sensor availability flags ---
bool is_ina219_available = false;
bool is_sht40_available = false;
bool is_ds18b20_available = false;

// --- Status flag for SHT40 drying process ---
static volatile bool is_sht40_drying = false;
static unsigned long sht40_drying_start_time = 0;
const unsigned long SHT40_DRYING_COOLDOWN_MS = 45000;

// The proxy reads exactly one line per command, so a log line must never be written into the
// middle of a command response (serial_command_task writes its replies under serial_mutex) -
// take the same mutex, with a short timeout. If it's busy the line is dropped: these are
// best-effort warnings, and corrupting a response is worse than losing one. All of them are
// {"warn":...} lines, which the proxy skips instead of mistaking for a command's reply (see
// isUnsolicitedLine() in the proxy's serial.go).
void log_line_locked(const char* line) {
  if (serial_mutex != NULL && xSemaphoreTake(serial_mutex, (TickType_t)50) == pdTRUE) {
    Serial.println(line);
    xSemaphoreGive(serial_mutex);
  }
}

// Sensor Objects
Adafruit_INA219 ina219(INA219_ADDR);
Adafruit_SHT4x sht40 = Adafruit_SHT4x();
OneWire oneWire(ONE_WIRE_BUS);
DallasTemperature dallas_sensors(&oneWire);

// Protects every access to oneWire/dallas_sensors, the per-heater lens filters and the probe
// scan/measure sequence (rescan runs in the serial task, measurement in the sensor task).
// Lock order: config_mutex is never held while taking onewire_mutex; found_probes_mutex and
// sensor_cache_mutex are leaf locks that may be taken inside it.
static SemaphoreHandle_t onewire_mutex = NULL;
// Protects the found-probe list (and bus_parasite) so "get:probes" can answer from the cache
// without waiting for a running (up to ~800 ms) conversion.
static SemaphoreHandle_t found_probes_mutex = NULL;

struct FoundProbe {
  uint8_t rom[8];
  float raw_temp; // last raw reading (no offset, no filter), NAN if none/disconnected
};
static FoundProbe found_probes[MAX_FOUND_PROBES];
static int found_probe_count = 0;
// Bus power mode from the last scan. DallasTemperature only ever sets its parasite flag in
// begin(), it never clears it - so once a parasite-powered probe was seen this stays true until
// the next reboot, which is the safe direction for the conversion wait.
static bool bus_parasite = false;

// A needed probe is missing: none found, or the probe a heater would use (legacy: the first one
// found; otherwise each assigned one) is not in the list or did not answer in the last cycle.
// Set by measure_lens_probes(), read by update_sensor_cache() to schedule a rescan.
static volatile bool lens_probe_missing = true;
// The bus is searched again at most this often while lens_probe_missing is set (same pattern as
// I2C_MISSING_RETRY_MS below). Without any probe a scan costs ~150 ms (begin() retries three times
// with delay(50), which yields the CPU).
const unsigned long LENS_PROBE_RESCAN_MS = 30000;
static unsigned long last_lens_probe_rescan_ms = 0;
// "DS18B20 sensor not found" is printed on the first failed scan only, not every 30 s. Only
// touched while holding onewire_mutex.
static bool lens_probe_not_found_logged = false;

// --- Last update timestamps ---
static unsigned long last_ina219_update = 0;
static unsigned long last_sht40_update = 0;
static unsigned long last_ds18b20_update = 0;

// --- Auto-dry state ---
static unsigned long high_humidity_start_time = 0; // 0 means timer is not running

// Helper function to calculate the median of an array
static float calculate_median(float arr[], int count) {
  if (count == 0) return 0;
  if (count > MAX_SENSOR_AVG_COUNT) count = MAX_SENSOR_AVG_COUNT; // Safety clamp
  
  // Use static array instead of VLA to avoid stack overflow risk
  static float sorted_arr[MAX_SENSOR_AVG_COUNT];
  memcpy(sorted_arr, arr, sizeof(float) * count);
  
  // This bubble sort is inefficient, but acceptable for small N (max 20).
  for (int i = 0; i < count - 1; i++) {
    for (int j = 0; j < count - i - 1; j++) {
      if (sorted_arr[j] > sorted_arr[j + 1]) {
        float temp = sorted_arr[j];
        sorted_arr[j] = sorted_arr[j + 1];
        sorted_arr[j + 1] = temp;
      }
    }
  }
  if (count % 2 == 0) {
    return (sorted_arr[count / 2 - 1] + sorted_arr[count / 2]) / 2.0;
  } else {
    return sorted_arr[count / 2];
  }
}

// A fixed-capacity ring buffer of raw readings feeding calculate_median() above - encapsulates the
// "write reading, advance index, grow count up to the configured averaging window, shrink count
// back down if that window is lowered live" bookkeeping that used to be copy-pasted once per
// sensor channel (voltage, current, SHT40 temp/humidity, DS18B20 temp). Kept as a plain struct
// with a fixed-size array member, not a pointer/dynamic allocation, so each instance below is a
// `static` global exactly like the old per-channel arrays were - same persistent-across-calls,
// no-heap-allocation, no-VLA semantics (see the "Replace VLA with static array" note on
// calculate_median above, which this must not reintroduce a variant of).
struct MedianFilterBuf {
  float readings[MAX_SENSOR_AVG_COUNT];
  int index = 0;
  int count = 0;

  void reset() { index = 0; count = 0; }

  // Feeds one new raw reading in and returns the resulting median. avg_count is the (now fixed)
  // averaging window, SENSOR_MEDIAN_WINDOW - never changes live, so unlike before there's no
  // longer a need to handle it shrinking mid-flight.
  float add_reading(float value, int avg_count) {
    readings[index] = value;
    index = (index + 1) % avg_count;
    if (count < avg_count) count++;
    return calculate_median(readings, count);
  }
};

// --- Filter buffers ---
// One MedianFilterBuf per averaged sensor channel - see the struct's doc comment above.
static MedianFilterBuf ina219_voltage_filter;
static MedianFilterBuf ina219_current_filter;
static MedianFilterBuf sht40_temp_filter;
static MedianFilterBuf sht40_humidity_filter;
// One filter per dew heater (the probe that heater uses), plus the ROM each filter was last fed
// from - a changed probe resets it. Only touched while holding onewire_mutex.
static MedianFilterBuf lens_filter[MAX_DEW_HEATERS];
static uint8_t lens_filter_rom[MAX_DEW_HEATERS][8];

// Initializes the INA219 (calibration for the 0.005 Ohm shunt + 128-sample averaging - see the
// detailed rationale below) and returns whether it responded. Extracted out of setup_sensors()
// so attempt_i2c_bus_recovery() can re-run the exact same sequence after a bus reset, without
// duplicating it.
// log_missing: print the "not found" warning (boot and bus recovery) - false for the periodic retry,
// so a missing sensor doesn't repeat its warning every few seconds.
static bool init_ina219(bool log_missing = true) {
  bool ok = ina219.begin();
  if (ok) {
    // The Adafruit library's begin() function calls setCalibration_32V_2A(), which assumes a 0.1 Ohm shunt.
    // We must overwrite this with our custom calibration for the 0.005 Ohm shunt.
    // Explicit cast on the first operand: these constants come from separate unscoped enums
    // in Adafruit_INA219.h, and combining values from different enum types via `|` is
    // deprecated as of C++20. Casting here doesn't change the resulting bit pattern.
    // 128-sample hardware averaging on BOTH channels (68.1 ms per conversion), not the
    // single-shot 532 us the shunt channel used to run: the dew heaters are PWM'd at 100 Hz
    // (10 ms period, see dew_control.cpp's PWM_FREQUENCY), so a 532 us conversion samples ~5% of
    // one PWM cycle at an effectively random phase - it reads either the full "heater on" current
    // or just the baseline "heater off" current, never the actual average. Measured on real
    // hardware at a constant 60% duty: readings alternated between ~4.7 A and ~1.0 A clusters,
    // with the true average (~2.8 A) essentially never reported. The median filter layered on top
    // (calculate_median below) makes that worse rather than better - a median picks one of the two
    // modes instead of averaging them. 68.1 ms spans 6.8 PWM periods, so the chip returns a real
    // average; only the fractional period still contributes ripple (roughly +-6% of the swing).
    // The bus voltage aliases the same way (supply sags during each "on" phase), which is why it
    // gets the same treatment - the web UI's "average volts at this duty" hint for heater-band
    // voltage limits reads that value.
    //
    // Costs nothing here: the chip free-runs in continuous mode, so a read just returns the last
    // completed conversion, and this code only reads once per second (INA219_INTERVAL_MS below).
    uint16_t config_value = (uint16_t)INA219_CONFIG_BVOLTAGERANGE_32V |
                      INA219_CONFIG_GAIN_8_320MV | INA219_CONFIG_BADCRES_12BIT_128S_69MS |
                      INA219_CONFIG_SADCRES_12BIT_128S_69MS |
                      INA219_CONFIG_MODE_SANDBVOLT_CONTINUOUS;

    // Write CONFIG register (separate I2C transaction per register)
    Wire.beginTransmission(INA219_ADDR);
    Wire.write(INA219_REG_CONFIG);
    Wire.write((config_value >> 8) & 0xFF);
    Wire.write(config_value & 0xFF);
    Wire.endTransmission();

    // Write CALIBRATION register (separate I2C transaction)
    Wire.beginTransmission(INA219_ADDR);
    Wire.write(INA219_REG_CALIBRATION);
    Wire.write((INA219_CALIB_VALUE >> 8) & 0xFF);
    Wire.write(INA219_CALIB_VALUE & 0xFF);
    Wire.endTransmission();
  } else if (log_missing) {
    log_line_locked("{\"warn\":\"INA219 sensor not found\"}");
  }
  return ok;
}

// Initializes the SHT40 and returns whether it responded. Extracted for the same reason as
// init_ina219() above.
static bool init_sht40(bool log_missing = true) {
  bool ok = sht40.begin();
  if (ok) {
    sht40.setPrecision(SHT4X_HIGH_PRECISION);
    sht40.setHeater(SHT4X_NO_HEATER);
  } else if (log_missing) {
    log_line_locked("{\"warn\":\"SHT40 sensor not found\"}");
  }
  return ok;
}

// --- I2C bus recovery (INA219 and SHT40 only - both share the same physical I2C bus; DS18B20 is
// a separate OneWire bus and is unaffected by any of this) ---
//
// A hung I2C bus is a known failure mode: a slave can be left holding SDA low mid-transaction
// (e.g. a brief brownout/reset exactly while a transaction was in flight), waiting for clock
// pulses a normal transaction will never send it again. i2c_consecutive_failures is shared
// between both I2C devices - a bus-level hang affects both at once, so a failure on either one
// counts toward the same threshold, and one recovery attempt re-initializes both.
static int i2c_consecutive_failures = 0;
const int I2C_FAILURE_THRESHOLD = 3;
const unsigned long I2C_RECOVERY_COOLDOWN_MS = 5000; // avoid hammering recovery if the bus (or a
                                                       // device) is genuinely, persistently dead
static unsigned long last_i2c_recovery_attempt_ms = 0;

// Cheap address-only I2C probe, separate from the Adafruit_INA219 library's own register reads
// (which don't expose success/failure to the caller at all). Wire.endTransmission() == 0 is a
// direct, unambiguous success signal - unlike guessing from a suspiciously-low voltage reading.
static bool probe_ina219() {
  Wire.beginTransmission(INA219_ADDR);
  return Wire.endTransmission() == 0;
}

// Standard I2C bus recovery sequence: manually clock SCL (up to 9 cycles - the worst case for a
// slave stuck mid-byte-plus-ack) until the slave releases SDA, generate a manual STOP, then
// reinitialize the bus and both I2C devices. Rate-limited by I2C_RECOVERY_COOLDOWN_MS so a truly
// dead device/bus doesn't cause this to run on every single failed read.
static void clear_i2c_bus() {
  Wire.end();
  pinMode(I2C_SDA, INPUT_PULLUP);
  pinMode(I2C_SCL, OUTPUT);
  for (int i = 0; i < 9; i++) {
    digitalWrite(I2C_SCL, LOW);
    delayMicroseconds(5);
    digitalWrite(I2C_SCL, HIGH);
    delayMicroseconds(5);
    if (digitalRead(I2C_SDA) == HIGH) break; // slave released the bus
  }
  pinMode(I2C_SDA, OUTPUT);
  digitalWrite(I2C_SDA, LOW);
  delayMicroseconds(5);
  digitalWrite(I2C_SDA, HIGH); // manual STOP: release SDA while SCL is high
  delay(10);
}

static void attempt_i2c_bus_recovery() {
  unsigned long now = millis();
  if (now - last_i2c_recovery_attempt_ms < I2C_RECOVERY_COOLDOWN_MS) return;
  last_i2c_recovery_attempt_ms = now;

  log_line_locked("{\"warn\":\"Attempting I2C bus recovery after repeated sensor read failures\"}");

  clear_i2c_bus();
  Wire.begin(I2C_SDA, I2C_SCL);

  // Re-run the same init sequence setup_sensors() uses - a device that was merely desynced (not
  // physically disconnected) should re-attach cleanly here.
  is_ina219_available = init_ina219();
  is_sht40_available = init_sht40();

  i2c_consecutive_failures = 0;
}

// --- I2C diagnostics snapshot (reported by {"get":"i2c"}, see get_i2c_diag_json()) ---
// Taken at boot, because the boot-time "not found" warnings are lost before the proxy has opened
// the port. sda_high/scl_high are read as plain INPUT before Wire.begin(): a line that reads low
// there is held low by something (short, stuck device); without external pull-ups the level of a
// floating line is undefined, so "low" is a hint, not proof.
struct I2cDiag {
  bool sda_high = true;
  bool scl_high = true;
  uint8_t found[16];
  uint8_t found_count = 0;
  bool boot_ina = false;
  bool boot_sht = false;
  uint16_t retries = 0;
};
static I2cDiag i2c_diag;

// Missing I2C sensors are retried at most this often (after a bus clear if SDA is held low).
const unsigned long I2C_MISSING_RETRY_MS = 10000;
static unsigned long last_i2c_missing_retry_ms = 0;

static void scan_i2c_bus() {
  i2c_diag.found_count = 0;
  for (uint8_t addr = 0x08; addr <= 0x77; addr++) {
    Wire.beginTransmission(addr);
    if (Wire.endTransmission() == 0 && i2c_diag.found_count < sizeof(i2c_diag.found)) {
      i2c_diag.found[i2c_diag.found_count++] = addr;
    }
  }
}

void get_i2c_diag_json(JsonDocument& doc) {
  JsonObject o = doc["i2c"].to<JsonObject>();
  o["sda"] = (int)i2c_diag.sda_high;
  o["scl"] = (int)i2c_diag.scl_high;
  JsonArray found = o["found"].to<JsonArray>();
  for (uint8_t i = 0; i < i2c_diag.found_count; i++) found.add(i2c_diag.found[i]);
  o["boot_ina"] = (int)i2c_diag.boot_ina;
  o["boot_sht"] = (int)i2c_diag.boot_sht;
  o["ina"] = (int)is_ina219_available;
  o["sht"] = (int)is_sht40_available;
  o["retries"] = i2c_diag.retries;
}

void setup_sensors() {
  // Initialize all sensor values to NAN to indicate they are not yet valid
  sensor_cache.ina_voltage = NAN;
  sensor_cache.ina_current = NAN;
  sensor_cache.ina_power = NAN;
  sensor_cache.sht_temperature = NAN;
  sensor_cache.sht_humidity = NAN;
  sensor_cache.sht_dew_point = NAN;
  for (int h = 0; h < MAX_DEW_HEATERS; h++) sensor_cache.lens_temperature[h] = NAN;
  sensor_cache.lens_legacy = true;

  pinMode(I2C_SDA, INPUT);
  pinMode(I2C_SCL, INPUT);
  i2c_diag.sda_high = digitalRead(I2C_SDA) == HIGH;
  i2c_diag.scl_high = digitalRead(I2C_SCL) == HIGH;
  if (!i2c_diag.sda_high) {
    clear_i2c_bus();
    log_line_locked("{\"warn\":\"I2C SDA held low at boot, bus clear attempted\"}");
  }

  Wire.begin(I2C_SDA, I2C_SCL);
  scan_i2c_bus();

  is_ina219_available = init_ina219();
  is_sht40_available = init_sht40();
  i2c_diag.boot_ina = is_ina219_available;
  i2c_diag.boot_sht = is_sht40_available;

  if (onewire_mutex == NULL) onewire_mutex = xSemaphoreCreateMutex();
  if (found_probes_mutex == NULL) found_probes_mutex = xSemaphoreCreateMutex();
  scan_lens_probes(true);
  last_lens_probe_rescan_ms = millis();
}

// Enumerates the 1-Wire bus: finds every DS18B20 and keeps those with a valid ROM CRC. The
// per-heater filters are reset only if the list of found ROMs changed.
void scan_lens_probes(bool at_boot) {
  FoundProbe scanned[MAX_FOUND_PROBES];
  memset(scanned, 0, sizeof(scanned));
  int count = 0;
  int invalid = 0;

  xSemaphoreTake(onewire_mutex, portMAX_DELAY);
  dallas_sensors.begin();
  int devices = dallas_sensors.getDeviceCount();
  for (int i = 0; i < devices && count < MAX_FOUND_PROBES; i++) {
    uint8_t addr[8];
    if (!dallas_sensors.getAddress(addr, i)) continue;
    if (OneWire::crc8(addr, 7) != addr[7]) {
      invalid++;
      continue;
    }
    memcpy(scanned[count].rom, addr, 8);
    scanned[count].raw_temp = NAN;
    count++;
  }
  // Determined again after every begin(): a probe found on a later scan may be powered
  // differently than the ones found at boot.
  // With external power the conversion is waited for in measure_lens_probes() by sleeping and
  // polling - the library's own wait is a yield() busy-loop that kept ~60 % of core 1 busy for
  // nothing (found via the workload measurement; core 1 is ~9 % busy without it). With parasite
  // power the poll isn't usable (the bus is held for the conversion), so the library keeps waiting
  // itself - its delay()-based path for parasite mode sleeps anyway.
  const bool parasite = dallas_sensors.isParasitePowerMode();
  dallas_sensors.setWaitForConversion(parasite);
  is_ds18b20_available = (count > 0);

  // found_probes[].rom is only written here, under onewire_mutex, so reading it needs no other lock.
  bool changed = (count != found_probe_count);
  for (int i = 0; !changed && i < count; i++) {
    changed = memcmp(scanned[i].rom, found_probes[i].rom, 8) != 0;
  }
  bool added = false;
  for (int i = 0; i < count; i++) {
    bool known = false;
    for (int j = 0; j < found_probe_count; j++) {
      if (memcmp(scanned[i].rom, found_probes[j].rom, 8) == 0) { known = true; break; }
    }
    if (!known) { added = true; break; }
  }

  if (changed) {
    for (int h = 0; h < MAX_DEW_HEATERS; h++) {
      lens_filter[h].reset();
      memset(lens_filter_rom[h], 0, 8);
    }
  }

  xSemaphoreTake(found_probes_mutex, portMAX_DELAY);
  if (changed) {
    memcpy(found_probes, scanned, sizeof(scanned));
    found_probe_count = count;
  }
  bus_parasite = parasite;
  xSemaphoreGive(found_probes_mutex);

  bool log_not_found = false;
  if (count == 0) {
    log_not_found = !lens_probe_not_found_logged;
    lens_probe_not_found_logged = true;
  } else {
    lens_probe_not_found_logged = false;
  }
  xSemaphoreGive(onewire_mutex);

  if (invalid > 0 && (at_boot || changed)) {
    log_line_locked("{\"warn\":\"DS18B20 with invalid ROM CRC ignored\"}");
  }
  if (log_not_found) {
    log_line_locked("{\"warn\":\"DS18B20 sensor not found\"}");
  }
  if (added && !at_boot) {
    log_line_locked("{\"warn\":\"DS18B20 probe found on rescan\"}");
  }
}

// One measurement cycle over all found probes: a single requestTemperatures() (all probes convert
// in parallel), then every probe is read into the found list (raw, for the hand test) and each
// heater's probe goes through that heater's median filter plus the offset.
// Legacy mode (no probe assigned to a heater): every heater uses the first probe found plus the
// old lens offset "so"."dt", like firmware without lens probe assignment did.
// Otherwise each heater uses its assigned probe plus that probe's offset; a heater without an
// assigned or readable probe gets NaN - dew_control then keeps it off.
static void measure_lens_probes() {
  LensProbeConfig assigned[MAX_LENS_PROBES];
  float legacy_offset;
  xSemaphoreTake(config_mutex, portMAX_DELAY);
  memcpy(assigned, config.lens_probes, sizeof(assigned));
  legacy_offset = config.sensor_offsets.ds18b20_temp;
  xSemaphoreGive(config_mutex);
  const bool legacy = lensProbesLegacy(assigned);

  xSemaphoreTake(onewire_mutex, portMAX_DELAY);
  const int count = found_probe_count;
  float raw[MAX_FOUND_PROBES];
  for (int i = 0; i < MAX_FOUND_PROBES; i++) raw[i] = DEVICE_DISCONNECTED_C;

  if (count > 0) {
    dallas_sensors.requestTemperatures();
    if (!dallas_sensors.getWaitForConversion()) {
      // Sleep between polls instead of spinning; the read happens as soon as the sensor reports the
      // conversion done, exactly like the library's own wait. The cap leaves room above the 750ms
      // a 12-bit conversion needs - on a timeout the scratchpad read below behaves as it always did.
      const unsigned long conversion_start = millis();
      while (!dallas_sensors.isConversionComplete() && (millis() - conversion_start) < 800) {
        vTaskDelay(pdMS_TO_TICKS(5));
      }
    }
    for (int i = 0; i < count; i++) {
      raw[i] = dallas_sensors.getTempC(found_probes[i].rom);
    }

    xSemaphoreTake(found_probes_mutex, portMAX_DELAY);
    for (int i = 0; i < count; i++) {
      found_probes[i].raw_temp = (raw[i] == DEVICE_DISCONNECTED_C) ? NAN : raw[i];
    }
    xSemaphoreGive(found_probes_mutex);
  }

  bool missing = (count == 0);
  float lens[MAX_DEW_HEATERS];
  for (int h = 0; h < MAX_DEW_HEATERS; h++) {
    lens[h] = NAN;
    uint8_t want_rom[8] = {0};
    float offset = 0.0f;
    int idx = -1; // index into found_probes of the probe this heater uses
    if (legacy) {
      if (count > 0) {
        idx = 0;
        memcpy(want_rom, found_probes[0].rom, 8);
        offset = legacy_offset;
      }
    } else {
      const LensProbeConfig* lp = NULL;
      for (int k = 0; k < MAX_LENS_PROBES; k++) {
        if (!lensProbeIsEmpty(assigned[k]) && assigned[k].heater == h) { lp = &assigned[k]; break; }
      }
      if (lp != NULL) {
        memcpy(want_rom, lp->rom, 8);
        offset = lp->offset;
        for (int i = 0; i < count; i++) {
          if (memcmp(found_probes[i].rom, lp->rom, 8) == 0) { idx = i; break; }
        }
        if (idx < 0) missing = true; // assigned, but not on the bus
      }
    }
    // Probe changed (assignment changed or removed, other first probe): the old probe's samples
    // must not feed the new one.
    if (memcmp(lens_filter_rom[h], want_rom, 8) != 0) {
      lens_filter[h].reset();
      memcpy(lens_filter_rom[h], want_rom, 8);
    }
    if (idx < 0) continue;
    if (raw[idx] == DEVICE_DISCONNECTED_C) {
      missing = true;
      lens_filter[h].reset();
      continue;
    }
    lens[h] = lens_filter[h].add_reading(raw[idx], SENSOR_MEDIAN_WINDOW) + offset;
  }
  lens_probe_missing = missing;

  if (xSemaphoreTake(sensor_cache_mutex, (TickType_t)10) == pdTRUE) {
    for (int h = 0; h < MAX_DEW_HEATERS; h++) sensor_cache.lens_temperature[h] = lens[h];
    sensor_cache.lens_legacy = legacy;
    xSemaphoreGive(sensor_cache_mutex);
  }
  xSemaphoreGive(onewire_mutex);
}

void rescan_lens_probes() {
  scan_lens_probes();
  measure_lens_probes();
}

void get_lens_probes_json(JsonDocument& doc) {
  LensProbeConfig assigned[MAX_LENS_PROBES];
  xSemaphoreTake(config_mutex, portMAX_DELAY);
  memcpy(assigned, config.lens_probes, sizeof(assigned));
  xSemaphoreGive(config_mutex);

  FoundProbe snapshot[MAX_FOUND_PROBES];
  int count = 0;
  bool parasite = false;
  xSemaphoreTake(found_probes_mutex, portMAX_DELAY);
  count = found_probe_count;
  memcpy(snapshot, found_probes, sizeof(snapshot));
  parasite = bus_parasite;
  xSemaphoreGive(found_probes_mutex);

  JsonArray arr = doc["probes"].to<JsonArray>();
  for (int i = 0; i < count; i++) {
    char id[17];
    romToHex(snapshot[i].rom, id);
    JsonObject o = arr.add<JsonObject>();
    o["id"] = String(id);
    o["t"] = round(snapshot[i].raw_temp * 10) / 10.0; // NaN -> null
    int h = -1;
    for (int k = 0; k < MAX_LENS_PROBES; k++) {
      if (!lensProbeIsEmpty(assigned[k]) && memcmp(assigned[k].rom, snapshot[i].rom, 8) == 0) {
        h = assigned[k].heater;
        break;
      }
    }
    o["h"] = h;
  }
  doc["legacy"] = lensProbesLegacy(assigned);
  doc["parasite"] = parasite;
}

void update_sensor_cache() {
  unsigned long current_millis = millis();

  // Create a thread-safe local copy of config values used in this function
  SensorOffsets offsets;
  Sht40AutoDryConfig auto_dry_config;
  xSemaphoreTake(config_mutex, portMAX_DELAY);
  offsets = config.sensor_offsets;
  auto_dry_config = config.sht40_auto_dry;
  xSemaphoreGive(config_mutex);

  // --- Retry of I2C sensors that are missing (not found at boot, or lost in a failed recovery) ---
  // Not while a drying cycle runs: dry_sht40_sensor() may touch Wire from the serial task.
  if ((!is_ina219_available || !is_sht40_available) && !is_sht40_drying &&
      (current_millis - last_i2c_missing_retry_ms >= I2C_MISSING_RETRY_MS)) {
    last_i2c_missing_retry_ms = current_millis;
    i2c_diag.retries++;

    // digitalRead() on the pin as the I2C peripheral configured it (no pinMode here, which could
    // detach the pin from the peripheral while the other sensor is still running).
    if (digitalRead(I2C_SDA) == LOW) {
      clear_i2c_bus();
      Wire.begin(I2C_SDA, I2C_SCL);
      log_line_locked("{\"warn\":\"I2C SDA held low, bus clear attempted\"}");
    }

    if (!is_ina219_available && init_ina219(false)) {
      is_ina219_available = true;
      log_line_locked("{\"warn\":\"INA219 sensor found on retry\"}");
    }
    if (!is_sht40_available && init_sht40(false)) {
      is_sht40_available = true;
      log_line_locked("{\"warn\":\"SHT40 sensor found on retry\"}");
    }
  }

  // --- INA219 Update ---
  if (is_ina219_available && (current_millis - last_ina219_update >= INA219_INTERVAL_MS)) {
    last_ina219_update = current_millis;

    if (!probe_ina219()) {
      i2c_consecutive_failures++;
      log_line_locked("{\"warn\":\"INA219 read failed\"}");
      if (i2c_consecutive_failures >= I2C_FAILURE_THRESHOLD) {
        attempt_i2c_bus_recovery();
      }
      if(xSemaphoreTake(sensor_cache_mutex, (TickType_t)10) == pdTRUE) {
        sensor_cache.ina_voltage = NAN;
        sensor_cache.ina_current = NAN;
        sensor_cache.ina_power = NAN;
        xSemaphoreGive(sensor_cache_mutex);
      }
    } else {
      i2c_consecutive_failures = 0; // any successful I2C read, on either device, resets this
      float raw_bus_voltage = ina219.getBusVoltage_V();

      // Since we overwrote the calibration, ina219.getCurrent_mA() is incorrect.
      // We calculate the current manually using Ohm's law: I = V_shunt / R_shunt.
      float shunt_voltage_mV = ina219.getShuntVoltage_mV();
      float raw_current_mA = shunt_voltage_mV / SHUNT_RESISTANCE_OHMS;

      float final_bus_voltage = ina219_voltage_filter.add_reading(raw_bus_voltage, SENSOR_MEDIAN_WINDOW);
      float final_current_mA = ina219_current_filter.add_reading(raw_current_mA, SENSOR_MEDIAN_WINDOW);

      if(xSemaphoreTake(sensor_cache_mutex, (TickType_t)10) == pdTRUE) {
        sensor_cache.ina_voltage = final_bus_voltage + offsets.ina219_voltage;
        sensor_cache.ina_current = final_current_mA + offsets.ina219_current;
        sensor_cache.ina_power = sensor_cache.ina_voltage * sensor_cache.ina_current / 1000.0;
        xSemaphoreGive(sensor_cache_mutex);
      }
    }
  }

  // --- SHT40 Update ---
  if (is_sht40_drying) {
      if (millis() - sht40_drying_start_time >= SHT40_DRYING_COOLDOWN_MS) {
          is_sht40_drying = false;
           if(xSemaphoreTake(serial_mutex, (TickType_t)10) == pdTRUE) {
                Serial.println("{\"info\":\"SHT40 drying cycle complete\"}");
                xSemaphoreGive(serial_mutex);
            }
      }
  }

  if (is_sht40_available && !is_sht40_drying && (current_millis - last_sht40_update >= SHT40_INTERVAL_MS)) {
    last_sht40_update = current_millis;
    sensors_event_t humidity, temp;
    if (sht40.getEvent(&humidity, &temp)) {
      i2c_consecutive_failures = 0; // any successful I2C read, on either device, resets this
      float final_sht40_temp = sht40_temp_filter.add_reading(temp.temperature, SENSOR_MEDIAN_WINDOW);
      float final_sht40_humidity = sht40_humidity_filter.add_reading(humidity.relative_humidity, SENSOR_MEDIAN_WINDOW);

      // --- Auto-Dry Logic ---
      if (auto_dry_config.enabled) {
          if (final_sht40_humidity >= auto_dry_config.humidity_threshold) {
              if (high_humidity_start_time == 0) {
                  high_humidity_start_time = current_millis;
              } else {
                  if (current_millis - high_humidity_start_time >= auto_dry_config.trigger_duration_ms) {
                      dry_sht40_sensor(true);
                      // high_humidity_start_time is deliberately NOT reset here: it stays at the
                      // original moment humidity first went high, so the very next reading after
                      // this cycle's 45s cooldown immediately re-triggers another cycle if
                      // humidity is still above the threshold - no fresh full
                      // trigger_duration_ms wait. Sensirion's SHT4x datasheet allows up to a
                      // 5-10% heater duty cycle; even back-to-back cycles at the ~46s period (1s
                      // heat + 45s cooldown) this produces land around 2.2%, well under that.
                      // Only a genuine drop back below the threshold (the else branch below)
                      // still resets the timer.
                  }
              }
          } else {
              high_humidity_start_time = 0;
          }
      }

      if(xSemaphoreTake(sensor_cache_mutex, (TickType_t)10) == pdTRUE) {
        sensor_cache.sht_temperature = final_sht40_temp + offsets.sht40_temp;
        sensor_cache.sht_humidity = final_sht40_humidity + offsets.sht40_humidity;

        // Magnus formula for dew point calculation
        float temp_calc = sensor_cache.sht_temperature;
        float hum_calc = sensor_cache.sht_humidity;
        if (hum_calc > 0) { // Avoid log(0) which is -inf
          float gamma = log(hum_calc / 100.0) + (17.62 * temp_calc) / (243.12 + temp_calc);
          sensor_cache.sht_dew_point = (243.12 * gamma) / (17.62 - gamma);
        } else {
          sensor_cache.sht_dew_point = NAN;
        }

        xSemaphoreGive(sensor_cache_mutex);
      }
    } else {
      // Read failed - retry on the next interval instead of giving up forever (that used to
      // permanently latch is_sht40_available false after a single transient failure, with no way
      // to recover short of a reboot). Same shared failure counter/recovery as INA219 above,
      // since both are on the same physical I2C bus.
      i2c_consecutive_failures++;
      log_line_locked("{\"warn\":\"SHT40 read failed\"}");
      if (i2c_consecutive_failures >= I2C_FAILURE_THRESHOLD) {
        attempt_i2c_bus_recovery();
      }
      if(xSemaphoreTake(sensor_cache_mutex, (TickType_t)10) == pdTRUE) {
        sensor_cache.sht_temperature = NAN;
        sensor_cache.sht_humidity = NAN;
        sensor_cache.sht_dew_point = NAN;
        xSemaphoreGive(sensor_cache_mutex);
      }
    }
  }

  // --- Rescan of missing DS18B20 lens probes ---
  // No probe found, or the probe a heater would use is missing or did not answer (see
  // lens_probe_missing) - regardless of the heater's mode, so a probe comes back for the live
  // values too. Finds a probe plugged in after boot or swapped, without a reboot.
  if (lens_probe_missing && (current_millis - last_lens_probe_rescan_ms >= LENS_PROBE_RESCAN_MS)) {
    last_lens_probe_rescan_ms = current_millis;
    scan_lens_probes();
  }

  // --- DS18B20 Update ---
  // Runs without a probe too: measure_lens_probes() then skips the bus and reports NaN.
  if (current_millis - last_ds18b20_update >= DS18B20_INTERVAL_MS) {
    last_ds18b20_update = current_millis;
    measure_lens_probes();
  }
}



void dry_sht40_sensor(bool automatic) {
    // 1. Set flag to pause normal SHT40 updates
    is_sht40_drying = true;
    sht40_drying_start_time = millis();

    // Log to serial that the process has started. For the dry_sensor command this line IS the
    // reply the proxy is waiting for. The automatic cycle fires at an arbitrary moment (and, with
    // the humidity staying high, about every 46s), so it must not use the same text: the proxy
    // would take it for the reply to whatever command happens to be in flight, and it can't skip
    // it by text without also skipping the real reply to dry_sensor.
    if(xSemaphoreTake(serial_mutex, (TickType_t)10) == pdTRUE) {
        Serial.println(automatic ? "{\"info\":\"SHT40 auto-drying cycle started\"}"
                                 : "{\"info\":\"starting SHT40 drying cycle\"}");
        xSemaphoreGive(serial_mutex);
    }

    // 2. Activate the heater for one cycle (Blocking ~1s)
    sht40.setHeater(SHT4X_HIGH_HEATER_1S);
    sensors_event_t humidity, temp;
    sht40.getEvent(&humidity, &temp); 
    sht40.setHeater(SHT4X_NO_HEATER);
    
    // Return immediately to allow main loop/serial processing to continue.
    // The 'is_sht40_drying' flag prevents 'update_sensor_cache' from reading the sensor
    // until the cooldown period is over.
}

void get_sensor_values(SensorValues& values_copy) {
  if(xSemaphoreTake(sensor_cache_mutex, (TickType_t)10) == pdTRUE) {
    values_copy = sensor_cache;
    xSemaphoreGive(sensor_cache_mutex);
  }
}

void get_sensor_values_json(JsonDocument& doc) {
  SensorValues values;
  get_sensor_values(values);

  // The ArduinoJson library automatically serializes NAN float/double values to 'null' in the JSON output.
  // By removing the isnan() checks, we achieve the desired behavior of reporting disconnected sensors as null.
  doc["v"] = round(values.ina_voltage * 10) / 10.0;
  doc["i"] = round(values.ina_current * 10) / 10.0;
  doc["p"] = round(values.ina_power * 10) / 10.0;
  doc["t_amb"] = round(values.sht_temperature * 10) / 10.0;
  doc["h_amb"] = round(values.sht_humidity * 10) / 10.0;
  doc["d"] = round(values.sht_dew_point * 10) / 10.0;
  doc["t_lens"] = round(values.lens_temperature[0] * 10) / 10.0;
  // In legacy mode both heaters use the same probe, so a second lens temperature would only
  // duplicate t_lens - it is reported as null instead.
  if (values.lens_legacy) {
    doc["t_lens2"] = nullptr;
  } else {
    doc["t_lens2"] = round(values.lens_temperature[1] * 10) / 10.0;
  }

  doc["pwm1"] = get_heater_power(0);
  doc["pwm2"] = get_heater_power(1);
  // Box-wide (not per-heater) current-limit ramp status - see dew_control.h. Reported here,
  // right alongside pwm1/pwm2, so it lands in the same JSON that already feeds the live UI
  // and (via serial.Conditions.Data in the proxy) the "cl" key logTelemetry() picks up. Plain
  // 0/1, matching the established convention for simple status flags (see power_control.cpp's
  // get_power_status_json() "Standard On/Off" branch) - used to be a JSON bool, changed for
  // consistency with every other binary status flag in this wire protocol.
  doc["cl"] = (int)is_current_limit_active();

  // Whether an Auto-Dry cycle (SHT40 internal heater) is currently running or in its post-heat
  // cooldown - see dry_sht40_sensor()/is_sht40_drying above. Reported here for the same reason
  // "cl" is: so it lands in telemetry history and can be correlated against ambient temp/humidity
  // readings (see GitHub issue #9). Plain 0/1, same convention as "cl" above.
  doc["sd"] = (int)is_sht40_drying;

  // Add memory statistics to the JSON response
  doc["hf"] = values.heap_free;
  doc["hmf"] = values.heap_min_free;
  doc["hma"] = values.heap_max_alloc;
  doc["hs"] = values.heap_size;
  diagnostics_add_to_json(doc);
}