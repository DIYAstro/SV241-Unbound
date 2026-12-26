#ifndef CONFIG_MANAGER_H
#define CONFIG_MANAGER_H

#include <Arduino.h>
#include "ArduinoJson.h"
#include "power_control.h" // for POWER_OUTPUT_COUNT (SwitchTimingConfig array sizing below)

#define FIRMWARE_VERSION "0.9.94-probes.1"

// Maximum number of supported dew heaters
// Maximum number of supported dew heaters
#define MAX_DEW_HEATERS 2
#define DEW_MODE_DISABLED 5

// Structs for organizing configuration settings

struct SensorOffsets {
    float sht40_temp;
    float sht40_humidity;
    // Lens probe offset, applied in legacy mode (no probe assigned to a heater, see
    // lensProbesLegacy()). Once a probe is assigned, LensProbeConfig::offset applies instead.
    float ds18b20_temp;
    float ina219_voltage;
    float ina219_current;
};

// DS18B20 lens probes on the shared 1-Wire bus. Each probe (identified by its ROM id) is assigned
// to at most one dew heater, and each heater has at most one probe. No automatic assignment.
#define MAX_LENS_PROBES 2
struct LensProbeConfig {
    uint8_t rom[8];   // all zero bytes = empty slot
    float offset;     // calibration offset in deg C, belongs to the probe
    int8_t heater;    // -1 = none, 0 = heater 1, 1 = heater 2
};

struct PowerStartupStates {
    uint8_t dc1;
    uint8_t dc2;
    uint8_t dc3;
    uint8_t dc4;
    uint8_t dc5;
    uint8_t usbc12;
    uint8_t usb345;
    uint8_t adj_conv;
    // Note: Dew heater startup state is now in DewHeaterConfig
};

struct DewHeaterConfig {
    char name[32];
    bool enabled_on_startup;
    int mode;              // 0: Manual, 1: PID, 2: Ambient Tracking, 3: PID Sync, 4: Minimum Temperature, 5: Disabled
    int manual_power;      // Manual power in % (if mode is 0)
    
    // PID settings (for mode 1)
    float target_offset;   // Target temp = Dew Point + target_offset
    double pid_kp;
    double pid_ki;
    double pid_kd;

    // Ambient Tracking settings (for mode 2)
    float start_delta;     // Heating starts when T_ambient - T_dewpoint < start_delta
    float end_delta;       // Full power when T_ambient - T_dewpoint <= end_delta
    int max_power;         // Max power in % for this mode

    // PID Sync settings (for mode 3)
    float pid_sync_factor;

    // Minimum Temperature settings (for mode 4)
    float min_temp;        // Minimum temperature to maintain

    // Hard safety cap on the raw PWM duty cycle (0-100%), enforced in ALL modes.
    // Useful for heater bands rated below the 12V supply voltage. Default 100 = no limit.
    int max_duty_percent;
};

// Optional, per-switch fixed delay applied to ordinary on/off commands (not to Master Power -
// see power_control.cpp's handling of "all", which always stays immediate/instant regardless of
// this). 0 = no delay, i.e. today's existing immediate behavior, for both directions
// independently. Only DC1-5/USBC12/USB345/AdjConv are meaningful targets - PWM1/PWM2 (dew
// heaters) never reach the code path that reads this (see power_control.cpp's "standard
// handling" branch), since their on/off is already governed by PID/Ambient-Tracking/etc.
//
// Both delays are capped at MAX_SWITCH_DELAY_S. Technically: the due time is kept as a 32-bit
// millis() value, so anything approaching 49.7 days could not be represented (the ms conversion
// itself overflows there), and the wrap-safe comparison in service_delayed_action_queue() is only
// valid up to half that range. Practically: a pending delay lives in RAM only (it is gone after a
// reboot or power loss), so very long ones are unreliable anyway, and ~24 h is far beyond any
// real use (shutting a PC down, letting a camera warm up).
constexpr unsigned long MAX_SWITCH_DELAY_S = 86400;
struct SwitchTimingConfig {
    unsigned long delay_on_s;
    unsigned long delay_off_s;
    // Soft-start ramp duration in ms for the *on* direction, via PWM (0-2000, 0 = instant/today's
    // behavior - the default). Unlike delay_on_s/delay_off_s above, this DOES apply to Master
    // Power/"all" and to boot startup, not just ordinary on/off commands - see
    // set_power_output()/set_adjustable_converter_state()'s doc comments. Only meaningful for
    // DC1-5 and ADJ_CONV (set_power_output() ramps DC1-5 directly; ADJ_CONV ramps in
    // set_adjustable_converter_state() instead, up to its configured target voltage rather than
    // always to full scale). USBC12/USB345 ignore this field - USB hosts/devices expect a fast,
    // clean power-up. Never ramped on the *off* direction, in either case.
    unsigned long soft_start_ms;
};

// Configuration for the SHT40 automatic drying feature
struct Sht40AutoDryConfig {
    bool enabled;                           // Enables or disables the automatic drying feature
    float humidity_threshold;               // Humidity threshold (in %) to trigger the timer
    // Duration (in ms) the humidity threshold must be exceeded continuously before the *first*
    // drying cycle is triggered. Once that first cycle has fired, if humidity is still above the
    // threshold on the next reading (right after that cycle's 45s cooldown), the next cycle fires
    // immediately rather than waiting another full trigger_duration_ms - see sensors.cpp's
    // Auto-Dry logic doc comment.
    unsigned long trigger_duration_ms;
};


// Main configuration struct
struct Config {
    SensorOffsets sensor_offsets;
    PowerStartupStates power_startup_states;
    float adj_conv_preset_v;
    Sht40AutoDryConfig sht40_auto_dry;
    DewHeaterConfig dew_heaters[MAX_DEW_HEATERS];
    LensProbeConfig lens_probes[MAX_LENS_PROBES];
    unsigned long poweron_stagger_delay_ms; // Delay between staggered output enables during "all"
                                             // master power on and at boot. 0 = disabled (instant).

    // Box-wide (not per-heater) soft current limit: as the measured total input current
    // approaches current_limit_amps, dew heater output is ramped down (see dew_control.cpp's
    // current-limit ramp) rather than left alone until the box's own self-resetting hardware
    // overcurrent protection trips. Disabled by default - existing installs see no behavior
    // change unless a user opts in. Does not touch DC/USB outputs (see project notes on why a
    // cascading output shutdown was deliberately not implemented).
    bool current_limit_enabled;
    float current_limit_amps;

    // See SwitchTimingConfig's doc comment above. Indexed by PowerOutput; PWM1/PWM2 entries are
    // always left at their zero-value default (unused/ignored - see that comment for why).
    SwitchTimingConfig switch_timing[POWER_OUTPUT_COUNT];
};

// Global configuration instance
extern Config config;

// Mutex to protect access to the config struct
extern SemaphoreHandle_t config_mutex;

// Mutex to protect access to the Serial port
extern SemaphoreHandle_t serial_mutex;

// Function declarations
bool initConfig();
bool loadConfig();
bool saveConfig();
void createDefaultConfig();
void serializeConfig(JsonDocument& doc);
// Mutates the global `config` struct from parsed JSON. The caller MUST already hold config_mutex
// - this function reads and writes `config` directly with no locking of its own (matches how
// every other direct reader/writer of `config`, e.g. serializeConfig() call sites, is expected to
// take config_mutex first). Both current callers (the live "sc" wire command in main.cpp, and
// loadConfig() at startup) hold it for the entire call; loadConfig()'s case runs before any
// FreeRTOS task that could contend for it even exists, so the lock there is a consistency/defense
// -in-depth measure, not a fix for a reachable race.
//
// Returns false if the lens probe table ("lp") in `doc` was invalid (bad/duplicate id, bad heater,
// heater used twice). In that case the lens probe table is left untouched (all other fields in
// `doc` are still applied - callers that need all-or-nothing restore a copy of config), and `error`
// (if given) receives a short reason.
bool updateConfig(const JsonObject& doc, String* error = nullptr);
// Formats a ROM id as 16 upper-case hex chars. `out` must hold 17 bytes.
void romToHex(const uint8_t* rom, char* out);
// True if the slot is empty (all-zero ROM).
bool lensProbeIsEmpty(const LensProbeConfig& p);
// True if no probe in `table` (MAX_LENS_PROBES slots) is assigned to a heater. In this legacy mode
// both heaters use the first probe found on the bus plus SensorOffsets::ds18b20_temp, exactly like
// firmware without lens probe assignment did. Takes a copy of the table, so no lock is needed.
bool lensProbesLegacy(const LensProbeConfig* table);


#endif // CONFIG_MANAGER_H
