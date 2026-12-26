#include "config_manager.h"
#include "sensors.h"
#include <LittleFS.h>
#include <OneWire.h> // OneWire::crc8 for validating lens probe ROM ids

// Forward declarations
void populateDefaultConfig();
void createDefaultDewHeaterConfig(int index);

// Global configuration instance
Config config;

// JSON text instead of a raw struct dump: fields are identified by name, not by byte offset, so
// adding a new field can never be silently misinterpreted as leftover struct padding from an
// older firmware (a real failure mode found via hardware testing: a newly added int field landed
// in previously-unused struct padding, keeping sizeof(Config) unchanged across a firmware
// upgrade, so the old binary file was wrongly accepted as valid and its stale padding bytes were
// silently read as the new field's value). Reusing serializeConfig()/updateConfig() - the same
// functions already used for the live JSON wire protocol - means loading naturally applies
// defaults to any field missing from an older saved file, the same way a partial "sc" update
// already leaves untouched fields alone.
// New filename (not /config.bin) is deliberate: any pre-existing binary-format file from older
// firmware simply won't be found under this name, giving a clean, predictable one-time reset to
// defaults on upgrade instead of any ambiguity about how to interpret old binary content.
const char* configFile = "/config.json";

// Populates the config struct with default values, but does not save.
void populateDefaultConfig() {
    config.sensor_offsets = {0.0f, 0.0f, 0.0f, 0.0f, 0.0f};
    config.power_startup_states = {false, false, false, false, false, false, false, false};
    config.adj_conv_preset_v = 1.0f;
    config.poweron_stagger_delay_ms = 500;
    config.current_limit_enabled = false;
    config.current_limit_amps = 8.0f;
    for (int i = 0; i < POWER_OUTPUT_COUNT; i++) {
        config.switch_timing[i] = {0, 0, 0};
    }

    // Default settings for SHT40 auto-dry feature
    config.sht40_auto_dry = {true, 99.0f, 300000}; // enabled, 99.0% threshold, 5 minutes duration

    for (int i = 0; i < MAX_DEW_HEATERS; i++) {
        createDefaultDewHeaterConfig(i);
    }

    // No lens probe is assigned by default - there is deliberately no auto-assignment. With an
    // empty table the firmware runs in legacy mode (see lensProbesLegacy()), so an update from
    // firmware without lens probe assignment keeps regulating exactly as before. The whole array
    // is zeroed (padding included) so main.cpp's byte-for-byte "nothing changed" check holds.
    memset(config.lens_probes, 0, sizeof(config.lens_probes));
    for (int i = 0; i < MAX_LENS_PROBES; i++) {
        config.lens_probes[i].heater = -1;
    }
}

bool lensProbeIsEmpty(const LensProbeConfig& p) {
    for (int i = 0; i < 8; i++) {
        if (p.rom[i] != 0) return false;
    }
    return true;
}

bool lensProbesLegacy(const LensProbeConfig* table) {
    for (int i = 0; i < MAX_LENS_PROBES; i++) {
        if (!lensProbeIsEmpty(table[i]) && table[i].heater >= 0) return false;
    }
    return true;
}

void romToHex(const uint8_t* rom, char* out) {
    static const char* hex = "0123456789ABCDEF";
    for (int i = 0; i < 8; i++) {
        out[i * 2] = hex[rom[i] >> 4];
        out[i * 2 + 1] = hex[rom[i] & 0x0F];
    }
    out[16] = '\0';
}

// Parses a 16-char hex ROM id and checks its CRC. Returns false on any problem.
static bool parseRomHex(const char* s, uint8_t* rom) {
    if (s == nullptr || strlen(s) != 16) return false;
    for (int i = 0; i < 16; i++) {
        char c = s[i];
        uint8_t v;
        if (c >= '0' && c <= '9') v = c - '0';
        else if (c >= 'a' && c <= 'f') v = c - 'a' + 10;
        else if (c >= 'A' && c <= 'F') v = c - 'A' + 10;
        else return false;
        if (i % 2 == 0) rom[i / 2] = v << 4;
        else rom[i / 2] |= v;
    }
    return OneWire::crc8(rom, 7) == rom[7];
}

// Initializes the configuration from the filesystem.
bool initConfig() {
    // The `true` parameter formats the file system if it can't be mounted.
    // This is crucial for recovery from a corrupt file system.
    if (!LittleFS.begin(true)) {
        populateDefaultConfig();
        return true; // Indicate that defaults were populated for this session
    }

    if (!loadConfig()) {
        createDefaultConfig(); // Create and save a new default config
        return true; // Indicate a new config was created
    }
    return false; // Indicate existing config was loaded
}

// Loads the configuration from the JSON file into the config struct.
bool loadConfig() {
    // The `true` parameter formats the file system if it can't be mounted.
    // This ensures that even if the filesystem gets corrupted, we can recover.
    if (!LittleFS.begin(true)) {
        return false;
    }

    File file = LittleFS.open(configFile, "r");
    if (!file) {
        return false;
    }

    JsonDocument doc;
    DeserializationError error = deserializeJson(doc, file);
    file.close();

    if (error) {
        // Missing/corrupt/old-format file. Same safety net as before: fall back to defaults
        // (handled by the caller, initConfig(), via createDefaultConfig()).
        return false;
    }

    // Populate every field with its compiled-in default first, then overlay whatever the saved
    // JSON actually contains on top - exactly like a live "sc" update. Any field absent from the
    // loaded file (e.g. one added by a newer firmware than whatever last saved this file) simply
    // keeps its explicit, intentional default instead of being left as random struct memory.
    //
    // updateConfig() requires config_mutex to already be held (see its doc comment) - loadConfig()
    // runs during setup(), before any FreeRTOS task that could contend for it exists, so this
    // isn't fixing a reachable race here specifically, just upholding the same precondition
    // uniformly at every call site rather than leaving it implicitly "safe for a different reason"
    // at this one.
    xSemaphoreTake(config_mutex, portMAX_DELAY);
    populateDefaultConfig();
    String lp_error;
    bool lp_ok = updateConfig(doc.as<JsonObject>(), &lp_error);
    xSemaphoreGive(config_mutex);
    if (!lp_ok) {
        // A broken lens probe table is discarded (updateConfig leaves the empty default in place),
        // so the firmware falls back to legacy mode and the heaters keep running.
        log_line_locked("{\"warn\":\"saved lens probe assignment invalid, discarded\"}");
    }

    return true;
}

// Saves the current in-memory config to the JSON file.
bool saveConfig() {
    // The `true` parameter formats the file system if it can't be mounted.
    // This is the most robust way to ensure we can always write.
    if (!LittleFS.begin(true)) {
        return false;
    }

    File file = LittleFS.open(configFile, "w");
    if (!file) {
        return false;
    }

    JsonDocument doc;
    serializeConfig(doc);
    size_t bytes_written = serializeJson(doc, file);
    file.close();

    return bytes_written > 0;
}

// Creates default values for a single dew heater config.
void createDefaultDewHeaterConfig(int index) {
    if (index < 0 || index >= MAX_DEW_HEATERS) return;

    snprintf(config.dew_heaters[index].name, sizeof(config.dew_heaters[index].name), "PWM%d", index + 1);
    config.dew_heaters[index].enabled_on_startup = false;
    config.dew_heaters[index].manual_power = 0;

    if (index == 0) { // PWM1 defaults to PID
        config.dew_heaters[index].mode = 1;
        config.dew_heaters[index].target_offset = 3.0f;
        config.dew_heaters[index].pid_kp = 20.0;
        config.dew_heaters[index].pid_ki = 1.0;
        config.dew_heaters[index].pid_kd = 15.0;
        config.dew_heaters[index].start_delta = 5.0f;
        config.dew_heaters[index].end_delta = 1.0f;
        config.dew_heaters[index].max_power = 80;
        config.dew_heaters[index].pid_sync_factor = 1.0f;
        config.dew_heaters[index].min_temp = 0.0f;
        config.dew_heaters[index].max_duty_percent = 100;
    } else { // PWM2 defaults to Ambient Tracking
        config.dew_heaters[index].mode = 2;
        config.dew_heaters[index].target_offset = 3.0f;
        config.dew_heaters[index].pid_kp = 20.0;
        config.dew_heaters[index].pid_ki = 1.0;
        config.dew_heaters[index].pid_kd = 15.0;
        config.dew_heaters[index].start_delta = 5.0f;
        config.dew_heaters[index].end_delta = 1.0f;
        config.dew_heaters[index].max_power = 80;
        config.dew_heaters[index].pid_sync_factor = 1.0f;
        config.dew_heaters[index].min_temp = 0.0f;
        config.dew_heaters[index].max_duty_percent = 100;
    }
}

// Creates and saves a default configuration file.
void createDefaultConfig() {
    populateDefaultConfig();
    saveConfig();
}


// --- JSON Communication Functions (Largely Unchanged) ---
// These functions are for the external API and still use JSON.

void serializeConfig(JsonDocument& doc) {
    JsonObject sensor_offsets = doc["so"].to<JsonObject>();
    sensor_offsets["st"] = config.sensor_offsets.sht40_temp;
    sensor_offsets["sh"] = config.sensor_offsets.sht40_humidity;
    sensor_offsets["dt"] = config.sensor_offsets.ds18b20_temp;
    sensor_offsets["iv"] = config.sensor_offsets.ina219_voltage;
    sensor_offsets["ic"] = config.sensor_offsets.ina219_current;

    JsonObject power_startup_states = doc["ps"].to<JsonObject>();
    power_startup_states["d1"] = (int)config.power_startup_states.dc1;
    power_startup_states["d2"] = (int)config.power_startup_states.dc2;
    power_startup_states["d3"] = (int)config.power_startup_states.dc3;
    power_startup_states["d4"] = (int)config.power_startup_states.dc4;
    power_startup_states["d5"] = (int)config.power_startup_states.dc5;
    power_startup_states["u12"] = (int)config.power_startup_states.usbc12;
    power_startup_states["u34"] = (int)config.power_startup_states.usb345;
    power_startup_states["adj"] = (int)config.power_startup_states.adj_conv;

    doc["av"] = config.adj_conv_preset_v;
    doc["psd"] = config.poweron_stagger_delay_ms;
    doc["cle"] = (int)config.current_limit_enabled;
    doc["cla"] = config.current_limit_amps;

    // "dl" (Delay): per-switch fixed on/off delay, see SwitchTimingConfig's doc comment
    // (config_manager.h). Only the plain DC/USB/Adj switches are meaningful targets - PWM1/PWM2
    // are skipped (POWER_ADJ_CONV is the last relevant index; see power_control.h's enum order).
    JsonObject switch_timing = doc["dl"].to<JsonObject>();
    for (int i = 0; i <= POWER_ADJ_CONV; i++) {
        JsonObject entry = switch_timing[get_power_output_name((PowerOutput)i)].to<JsonObject>();
        entry["on"] = config.switch_timing[i].delay_on_s;
        entry["off"] = config.switch_timing[i].delay_off_s;
        entry["ss"] = config.switch_timing[i].soft_start_ms;
    }

    JsonObject auto_dry_obj = doc["ad"].to<JsonObject>();
    auto_dry_obj["en"] = (int)config.sht40_auto_dry.enabled;
    auto_dry_obj["ht"] = config.sht40_auto_dry.humidity_threshold;
    auto_dry_obj["td"] = config.sht40_auto_dry.trigger_duration_ms / 1000; // Convert from ms to seconds for user


    JsonArray dew_heaters_arr = doc["dh"].to<JsonArray>();
    for (int i = 0; i < MAX_DEW_HEATERS; i++) {
        JsonObject heater_obj = dew_heaters_arr.add<JsonObject>();
        heater_obj["n"] = config.dew_heaters[i].name;
        heater_obj["en"] = (int)config.dew_heaters[i].enabled_on_startup;
        heater_obj["m"] = config.dew_heaters[i].mode;
        heater_obj["mp"] = config.dew_heaters[i].manual_power;
        heater_obj["to"] = config.dew_heaters[i].target_offset;
        heater_obj["kp"] = config.dew_heaters[i].pid_kp;
        heater_obj["ki"] = config.dew_heaters[i].pid_ki;
        heater_obj["kd"] = config.dew_heaters[i].pid_kd;
        heater_obj["sd"] = config.dew_heaters[i].start_delta;
        heater_obj["ed"] = config.dew_heaters[i].end_delta;
        heater_obj["xp"] = config.dew_heaters[i].max_power;
        heater_obj["psf"] = config.dew_heaters[i].pid_sync_factor;
        heater_obj["mt"] = config.dew_heaters[i].min_temp;
        heater_obj["xd"] = config.dew_heaters[i].max_duty_percent;
    }

    // "lp": lens probe assignments, non-empty slots only.
    JsonArray lp_arr = doc["lp"].to<JsonArray>();
    for (int i = 0; i < MAX_LENS_PROBES; i++) {
        if (lensProbeIsEmpty(config.lens_probes[i])) continue;
        char id[17];
        romToHex(config.lens_probes[i].rom, id);
        JsonObject o = lp_arr.add<JsonObject>();
        o["id"] = String(id);
        o["o"] = config.lens_probes[i].offset;
        o["h"] = (int)config.lens_probes[i].heater;
    }
}

// Clamps a configured switch delay (seconds) to 0..MAX_SWITCH_DELAY_S. NaN and negatives give 0.
static unsigned long clamp_delay_s(JsonVariantConst v) {
    double d = v.as<double>();
    if (!(d > 0)) return 0;
    if (d > (double)MAX_SWITCH_DELAY_S) return MAX_SWITCH_DELAY_S;
    return (unsigned long)d;
}

// Parses and validates a complete lens probe table from the "lp" array. The checks run on the
// resulting table (not per update) so they also hold for a full-config backup restore.
static bool parseLensProbeTable(JsonArrayConst arr, LensProbeConfig* out, String* error) {
    // Zero everything first (padding included) so a table copied into `config` compares equal
    // byte for byte with an unchanged one - main.cpp's "nothing changed, skip the flash write" check.
    memset(out, 0, sizeof(LensProbeConfig) * MAX_LENS_PROBES);
    for (int i = 0; i < MAX_LENS_PROBES; i++) {
        out[i].heater = -1;
    }
    if (arr.size() > MAX_LENS_PROBES) {
        if (error) *error = "too many probes";
        return false;
    }
    int n = 0;
    for (JsonObjectConst e : arr) {
        const char* id = e["id"] | (const char*)nullptr;
        if (!parseRomHex(id, out[n].rom)) {
            if (error) *error = "invalid probe id";
            return false;
        }
        float off = e["o"] | 0.0f;
        if (isnan(off) || off < -50.0f || off > 50.0f) {
            if (error) *error = "offset out of range";
            return false;
        }
        out[n].offset = off;
        int h = e["h"] | -1;
        if (h < -1 || h >= MAX_DEW_HEATERS) {
            if (error) *error = "invalid heater";
            return false;
        }
        out[n].heater = (int8_t)h;
        n++;
    }
    for (int a = 0; a < n; a++) {
        for (int b = a + 1; b < n; b++) {
            if (memcmp(out[a].rom, out[b].rom, 8) == 0) {
                if (error) *error = "duplicate probe id";
                return false;
            }
            if (out[a].heater >= 0 && out[a].heater == out[b].heater) {
                if (error) *error = "heater assigned to more than one probe";
                return false;
            }
        }
    }
    return true;
}

bool updateConfig(const JsonObject& doc, String* error) {
    bool ok = true;

    // "lp" replaces the whole lens probe table. A document without "lp" (e.g. a backup from a
    // firmware without lens probe assignment) leaves the current table untouched.
    if (!doc["lp"].isNull()) {
        LensProbeConfig table[MAX_LENS_PROBES];
        JsonArrayConst lp_arr = doc["lp"].as<JsonArrayConst>();
        if (lp_arr.isNull()) {
            if (error) *error = "lp must be an array";
            ok = false;
        } else if (parseLensProbeTable(lp_arr, table, error)) {
            memcpy(config.lens_probes, table, sizeof(table));
        } else {
            ok = false;
        }
    }

    if (!doc["so"].isNull()) {
        JsonObjectConst sensor_offsets = doc["so"];
        config.sensor_offsets.sht40_temp = sensor_offsets["st"] | config.sensor_offsets.sht40_temp;
        config.sensor_offsets.sht40_humidity = sensor_offsets["sh"] | config.sensor_offsets.sht40_humidity;
        config.sensor_offsets.ds18b20_temp = sensor_offsets["dt"] | config.sensor_offsets.ds18b20_temp;
        config.sensor_offsets.ina219_voltage = sensor_offsets["iv"] | config.sensor_offsets.ina219_voltage;
        config.sensor_offsets.ina219_current = sensor_offsets["ic"] | config.sensor_offsets.ina219_current;
    }

    if (!doc["ps"].isNull()) {
        JsonObjectConst power_startup_states = doc["ps"];
        if (!power_startup_states["d1"].isNull()) config.power_startup_states.dc1 = power_startup_states["d1"];
        if (!power_startup_states["d2"].isNull()) config.power_startup_states.dc2 = power_startup_states["d2"];
        if (!power_startup_states["d3"].isNull()) config.power_startup_states.dc3 = power_startup_states["d3"];
        if (!power_startup_states["d4"].isNull()) config.power_startup_states.dc4 = power_startup_states["d4"];
        if (!power_startup_states["d5"].isNull()) config.power_startup_states.dc5 = power_startup_states["d5"];
        if (!power_startup_states["u12"].isNull()) config.power_startup_states.usbc12 = power_startup_states["u12"];
        if (!power_startup_states["u34"].isNull()) config.power_startup_states.usb345 = power_startup_states["u34"];
        if (!power_startup_states["adj"].isNull()) config.power_startup_states.adj_conv = power_startup_states["adj"];
    }

    if (!doc["av"].isNull()) {
        config.adj_conv_preset_v = doc["av"] | config.adj_conv_preset_v;
    }

    if (!doc["dl"].isNull()) {
        JsonObjectConst switch_timing = doc["dl"];
        for (int i = 0; i <= POWER_ADJ_CONV; i++) {
            const char* key = get_power_output_name((PowerOutput)i);
            if (!switch_timing[key].isNull()) {
                JsonObjectConst entry = switch_timing[key];
                // Defensive clamp (0-MAX_SWITCH_DELAY_S) in case a caller bypasses the web UI's own
                // min/max - see SwitchTimingConfig's doc comment for why there is a cap at all. Read
                // as double so an absurdly large value clamps to the cap instead of converting to 0
                // (= no delay), which is what an out-of-range integer conversion would give.
                if (!entry["on"].isNull()) config.switch_timing[i].delay_on_s = clamp_delay_s(entry["on"]);
                if (!entry["off"].isNull()) config.switch_timing[i].delay_off_s = clamp_delay_s(entry["off"]);
                if (!entry["ss"].isNull()) {
                    // Defensive clamp (0-2000ms) in case a caller bypasses the web UI's own
                    // min/max - see SwitchTimingConfig's doc comment for why 2s is the sane cap.
                    long ss = entry["ss"];
                    config.switch_timing[i].soft_start_ms = (unsigned long)constrain(ss, 0, 2000);
                }
            }
        }
    }

    if (!doc["psd"].isNull()) {
        unsigned long delay_ms = doc["psd"].as<unsigned long>();
        if (delay_ms > 5000) delay_ms = 5000; // sanity cap
        config.poweron_stagger_delay_ms = delay_ms;
    }

    // "cle"/"cla" are read the same rawMap-existence-check way as every other field here -
    // see this function's own pattern throughout. current_limit_enabled being a bool that's
    // legitimately false most of the time makes an existence check the only correct choice.
    if (!doc["cle"].isNull()) config.current_limit_enabled = doc["cle"];
    if (!doc["cla"].isNull()) {
        float amps = doc["cla"].as<float>();
        if (amps < 0) amps = 0;
        config.current_limit_amps = amps;
    }

    if (!doc["ad"].isNull()) {
        JsonObjectConst auto_dry_obj = doc["ad"];
        if (!auto_dry_obj["en"].isNull()) config.sht40_auto_dry.enabled = auto_dry_obj["en"];
        config.sht40_auto_dry.humidity_threshold = auto_dry_obj["ht"] | config.sht40_auto_dry.humidity_threshold;
        if (!auto_dry_obj["td"].isNull()) {
            unsigned long duration_sec = auto_dry_obj["td"].as<unsigned long>();
            if (duration_sec > 600) {
                duration_sec = 600; // Cap at 600 seconds (10 minutes)
            }
            config.sht40_auto_dry.trigger_duration_ms = duration_sec * 1000; // Convert from seconds to ms for internal use
        }
    }


    JsonArrayConst dew_heaters_arr = doc["dh"];
    if (!dew_heaters_arr.isNull()) {
        for (int i = 0; i < MAX_DEW_HEATERS; i++) {
            if (i < dew_heaters_arr.size() && !dew_heaters_arr[i].isNull()) {
                JsonObjectConst heater_obj = dew_heaters_arr[i];
                if (!heater_obj["n"].isNull()) {
                    const char* new_name = heater_obj["n"];
                    strncpy(config.dew_heaters[i].name, new_name, sizeof(config.dew_heaters[i].name));
                    config.dew_heaters[i].name[sizeof(config.dew_heaters[i].name) - 1] = '\0'; // Ensure null termination
                }
                if (!heater_obj["en"].isNull()) config.dew_heaters[i].enabled_on_startup = heater_obj["en"];
                
                if (!heater_obj["auto_mode"].isNull()) {
                    config.dew_heaters[i].mode = (heater_obj["auto_mode"].as<bool>()) ? 1 : 0;
                }
                if (!heater_obj["m"].isNull()) {
                    // Valid modes are exactly 0-5 (Manual/PID/Ambient/PID-Sync/MinTemp/Disabled) -
                    // clamp rather than accept anything a raw API call might send, since
                    // dew_control_task's mode switch has its own default-case safety net but
                    // there's no reason to let an invalid value into the config in the first
                    // place. Matches the "xd" field's existing constrain() pattern just below.
                    int mode = heater_obj["m"];
                    config.dew_heaters[i].mode = constrain(mode, 0, 5);
                }

                if (!heater_obj["mp"].isNull()) config.dew_heaters[i].manual_power = heater_obj["mp"];
                
                if (!heater_obj["to"].isNull()) {
                    float offset = heater_obj["to"];
                    if (offset >= 0) {
                        config.dew_heaters[i].target_offset = offset;
                    }
                }

                if (!heater_obj["kp"].isNull()) config.dew_heaters[i].pid_kp = heater_obj["kp"];
                if (!heater_obj["ki"].isNull()) config.dew_heaters[i].pid_ki = heater_obj["ki"];
                if (!heater_obj["kd"].isNull()) config.dew_heaters[i].pid_kd = heater_obj["kd"];

                if (!heater_obj["sd"].isNull()) config.dew_heaters[i].start_delta = heater_obj["sd"];
                if (!heater_obj["ed"].isNull()) config.dew_heaters[i].end_delta = heater_obj["ed"];
                if (!heater_obj["xp"].isNull()) config.dew_heaters[i].max_power = heater_obj["xp"];
                if (!heater_obj["psf"].isNull()) config.dew_heaters[i].pid_sync_factor = heater_obj["psf"];
                if (!heater_obj["mt"].isNull()) config.dew_heaters[i].min_temp = heater_obj["mt"];

                if (!heater_obj["xd"].isNull()) {
                    int max_duty = heater_obj["xd"];
                    config.dew_heaters[i].max_duty_percent = constrain(max_duty, 0, 100);
                }
            }
        }
    }
    return ok;
}