#include <Arduino.h>
#include <esp_task_wdt.h>
#include <esp_mac.h>
#include "config_manager.h"
#include "sensors.h"
#include "power_control.h"
#include "voltage_control.h"
#include "dew_control.h"
#include "diagnostics.h"

#define WDT_TIMEOUT 90 // 90 seconds

// Global variable for the config mutex
SemaphoreHandle_t config_mutex;
// Global variable for the serial port mutex
SemaphoreHandle_t serial_mutex;


// Task function to handle sensor updates
void sensor_update_task(void *pvParameters) {
  esp_task_wdt_add(NULL); // Register this task with the watchdog
  xSemaphoreTake(serial_mutex, portMAX_DELAY);
  Serial.println("Sensor update task started.");
  xSemaphoreGive(serial_mutex);
  for (;;)
 {
    update_sensor_cache();
    // Yield to other tasks
    vTaskDelay(100 / portTICK_PERIOD_MS);
    esp_task_wdt_reset(); // Feed the watchdog
  }
}

// Task function to service the staggered "all" master-power-on queue (see power_control.cpp).
// Kept as its own small task rather than piggybacked onto sensor_update_task to keep sensing
// and power sequencing cleanly separate - the cost is negligible (RAM usage is well under 15%).
void power_stagger_task(void *pvParameters) {
  esp_task_wdt_add(NULL); // Register this task with the watchdog
  xSemaphoreTake(serial_mutex, portMAX_DELAY);
  Serial.println("Power stagger task started.");
  xSemaphoreGive(serial_mutex);
  for (;;) {
    service_power_stagger_queue();
    service_delayed_action_queue();
    service_dc_soft_start_ramps();
    service_adj_soft_start_ramp();
    // 1ms (was 20ms, originally 100ms) - sets the soft-start ramps' resolution. Measured on real
    // hardware: with no ramp running the loop ticks every ~1.01ms (~40us of work per pass), but
    // while a ramp is active it comes out at ~2ms per step, because each ledcWrite() blocks for up
    // to ~1.7ms (the new duty only takes effect with the next 1kHz PWM period) before the task
    // sleeps until the next tick. The stagger queue and delayed-action queue above are unaffected
    // by ticking more often, they just check "is it due yet" each time.
    vTaskDelay(RAMP_TICK_TICKS);
    esp_task_wdt_reset(); // Feed the watchdog
  }
}

// Task function to monitor memory usage
void memory_monitor_task(void *pvParameters) {
  esp_task_wdt_add(NULL); // Register this task with the watchdog
  xSemaphoreTake(serial_mutex, portMAX_DELAY);
  Serial.println("Memory monitor task started.");
  xSemaphoreGive(serial_mutex);
  for (;;) {
    if(xSemaphoreTake(sensor_cache_mutex, (TickType_t)10) == pdTRUE) {
      sensor_cache.heap_free = ESP.getFreeHeap();
      sensor_cache.heap_min_free = ESP.getMinFreeHeap();
      sensor_cache.heap_max_alloc = ESP.getMaxAllocHeap();
      sensor_cache.heap_size = ESP.getHeapSize();
      xSemaphoreGive(sensor_cache_mutex);
    }
    vTaskDelay(pdMS_TO_TICKS(60000)); // Run every 60 seconds
    esp_task_wdt_reset(); // Feed the watchdog
  }
}

// Task function to handle serial commands
void serial_command_task(void *pvParameters) {
  esp_task_wdt_add(NULL); // Register this task with the watchdog
  xSemaphoreTake(serial_mutex, portMAX_DELAY);
  Serial.println("Serial command task started.");
  xSemaphoreGive(serial_mutex);

  // Use static buffers to avoid heap fragmentation
  const size_t MAX_INPUT_SIZE = 8192;
  static char input_buffer[MAX_INPUT_SIZE];
  static size_t input_pos = 0;
  static JsonDocument doc;  // Static to reduce heap fragmentation
  // The following were previously freshly constructed on every single command (including the
  // status/sensors polling that runs continuously every few seconds for the device's entire
  // uptime) - repeatedly allocating/freeing differently-sized JsonDocuments is exactly the
  // pattern that can fragment the ESP32 heap over time. Made static + .clear()-before-use to
  // match the one JsonDocument (above) that already used this pattern.
  static JsonDocument status_doc;
  static JsonDocument config_doc;
  static JsonDocument sensors_doc;
  static JsonDocument version_doc;
  static JsonDocument probes_doc;

  for (;;) {
    while (Serial.available() > 0) {
      char incoming_char = Serial.read();

      if (incoming_char == '\n') {
        // Null-terminate the string
        input_buffer[input_pos] = '\0';

        // reset position for next command
        input_pos = 0;

        // Try to parse the input string as JSON
        doc.clear();  // Clear before each use
        DeserializationError error = deserializeJson(doc, input_buffer);

        if (!error) {
          if (doc["command"].is<const char*>() && strcmp(doc["command"], "reboot") == 0) {
            xSemaphoreTake(serial_mutex, portMAX_DELAY);
            Serial.println("{\"info\":\"rebooting\"}");
            xSemaphoreGive(serial_mutex);
            delay(100);
            ESP.restart();
          } else if (doc["command"].is<const char*>() && strcmp(doc["command"], "factory_reset") == 0) {
            xSemaphoreTake(serial_mutex, portMAX_DELAY);
            Serial.println("{\"info\":\"performing factory reset\"}");
            xSemaphoreGive(serial_mutex);
            xSemaphoreTake(config_mutex, portMAX_DELAY);
            createDefaultConfig(); // This function is in config_manager.cpp
            xSemaphoreGive(config_mutex);
            delay(100);
            ESP.restart();
          } else if (doc["command"].is<const char*>() && strcmp(doc["command"], "dry_sensor") == 0) {
            // This is a blocking call, so the serial task will be busy until it's done.
            // This is acceptable for a maintenance command.
            dry_sht40_sensor();
          } else if (doc["get"].is<const char*>() && strcmp(doc["get"], "status") == 0) {
            String output_buffer;
            status_doc.clear();
            get_power_status_json(status_doc);
            
            // Piggyback Dew Heater Modes onto status for lightweight detection
            JsonArray dew_modes = status_doc["dm"].to<JsonArray>();
            for(int i=0; i<MAX_DEW_HEATERS; i++) {
                dew_modes.add(get_dew_heater_mode(i));
            }

            serializeJson(status_doc, output_buffer);
            
            xSemaphoreTake(serial_mutex, portMAX_DELAY);
            Serial.println(output_buffer);
            xSemaphoreGive(serial_mutex);

          } else if (doc["set"].is<JsonObject>()) {
            // Apply power settings. If any output was rejected (e.g. disabled in config),
            // handle_set_power_command() has already sent its own {"error":...} line - sending
            // the status JSON below too would put a second, unrequested line on the wire that the
            // Go proxy (which only ever reads one line per command) never reads, silently
            // desyncing the next command's response instead.
            if (handle_set_power_command(doc["set"])) {
              // Respond with the updated power status directly to the serial port for
              // performance. This is safe because the only mutex get_power_status_json() takes is
              // the delayed-action mutex, a leaf lock that no task holds while waiting for another
              // one (see get_delayed_action_pending()) - so taking it under serial_mutex can't
              // deadlock.
              xSemaphoreTake(serial_mutex, portMAX_DELAY);
              status_doc.clear();
              get_power_status_json(status_doc);
              serializeJson(status_doc, Serial);
              Serial.println();
              xSemaphoreGive(serial_mutex);
            }

          } else if (doc["delay_set"].is<JsonObject>()) {
            // Explicit, one-shot delayed on/off - see power_control.h's schedule_delayed_action()
            // doc comment. Used by the proxy's "DelayedOn"/"DelayedOff" custom ASCOM Actions;
            // distinct from the configured per-switch default delay (SwitchTimingConfig), which
            // this bypasses/overrides for a single explicit call.
            JsonObject params = doc["delay_set"].as<JsonObject>();
            const char* port_name = params["port"];
            bool state = params["state"] | false;
            // Read signed and range-checked below: as an unsigned value a negative "minutes" wrapped
            // to ~4.29 billion, and times 60000 that overflows 32 bit into an arbitrary delay -
            // possibly one that is already in the past, i.e. an immediate switch. Capped at the same
            // 24 h as the configured delays (see MAX_SWITCH_DELAY_S in config_manager.h).
            long minutes = params["minutes"] | 0L;
            const long max_minutes = (long)(MAX_SWITCH_DELAY_S / 60);

            PowerOutput target = POWER_OUTPUT_COUNT; // invalid sentinel
            for (int i = 0; i < POWER_OUTPUT_COUNT; i++) {
              if (port_name && strcmp(get_power_output_name((PowerOutput)i), port_name) == 0) {
                target = (PowerOutput)i;
                break;
              }
            }

            xSemaphoreTake(serial_mutex, portMAX_DELAY);
            if (target == POWER_OUTPUT_COUNT || minutes < 1 || minutes > max_minutes) {
              Serial.println("{\"error\":\"Invalid port or minutes (1-1440) for delay_set\"}");
            } else {
              schedule_delayed_action(target, state, (unsigned long)minutes * 60000UL);
              Serial.printf("{\"ok\":true,\"port\":\"%s\",\"state\":%s,\"minutes\":%ld}\n",
                            port_name, state ? "true" : "false", minutes);
            }
            xSemaphoreGive(serial_mutex);

          } else if (doc["get"].is<const char*>() && strcmp(doc["get"], "config") == 0) {
            String output_buffer;
            config_doc.clear();
            xSemaphoreTake(config_mutex, portMAX_DELAY);
            serializeConfig(config_doc);
            xSemaphoreGive(config_mutex);
            
            serializeJson(config_doc, output_buffer);

            xSemaphoreTake(serial_mutex, portMAX_DELAY);
            Serial.println(output_buffer);
            xSemaphoreGive(serial_mutex);

          } else if (doc["get"].is<const char*>() && strcmp(doc["get"], "sensors") == 0) {
            String output_buffer;
            sensors_doc.clear();
            get_sensor_values_json(sensors_doc); // This function is now safe
            serializeJson(sensors_doc, output_buffer);

            xSemaphoreTake(serial_mutex, portMAX_DELAY);
            Serial.println(output_buffer);
            xSemaphoreGive(serial_mutex);

          } else if (doc["get"].is<const char*>() && strcmp(doc["get"], "i2c") == 0) {
            String output_buffer;
            sensors_doc.clear();
            get_i2c_diag_json(sensors_doc);
            serializeJson(sensors_doc, output_buffer);

            xSemaphoreTake(serial_mutex, portMAX_DELAY);
            Serial.println(output_buffer);
            xSemaphoreGive(serial_mutex);

          } else if ((doc["get"].is<const char*>() && strcmp(doc["get"], "probes") == 0) ||
                     (doc["command"].is<const char*>() && strcmp(doc["command"], "rescan_probes") == 0)) {
            // "get":"probes" answers from the cached list (no bus access). "rescan_probes" first
            // re-enumerates the 1-Wire bus and runs one measurement cycle, then answers the same.
            if (doc["command"].is<const char*>()) {
              rescan_lens_probes();
            }
            String output_buffer;
            probes_doc.clear();
            get_lens_probes_json(probes_doc);
            serializeJson(probes_doc, output_buffer);

            xSemaphoreTake(serial_mutex, portMAX_DELAY);
            Serial.println(output_buffer);
            xSemaphoreGive(serial_mutex);

          } else if (doc["get"].is<const char*>() && strcmp(doc["get"], "version") == 0) {
            String output_buffer;
            version_doc.clear();
            version_doc["version"] = FIRMWARE_VERSION;

            // Device's factory-burned, permanent MAC address - used by the proxy as a per-box
            // serial number so switch names/preferences stay tied to this specific physical box
            // rather than to whichever computer's proxy install happens to be talking to it. Read
            // directly via esp_read_mac() rather than WiFi.macAddress() - this firmware never uses
            // WiFi, no need to pull in that whole stack just to read an always-available value.
            uint8_t mac[6];
            esp_read_mac(mac, ESP_MAC_WIFI_STA);
            char mac_str[18];
            snprintf(mac_str, sizeof(mac_str), "%02X:%02X:%02X:%02X:%02X:%02X",
                     mac[0], mac[1], mac[2], mac[3], mac[4], mac[5]);
            version_doc["mac"] = String(mac_str);

            serializeJson(version_doc, output_buffer);

            xSemaphoreTake(serial_mutex, portMAX_DELAY);
            Serial.println(output_buffer);
            xSemaphoreGive(serial_mutex);

          } else if (doc["sc"].is<JsonObject>()) { // "sc" for "set_config"
            JsonObject set_obj = doc["sc"].as<JsonObject>();
            bool adj_voltage_changed = !set_obj["av"].isNull(); // "av" for "adj_conv_preset_v"
            String output_buffer;
            
            xSemaphoreTake(config_mutex, portMAX_DELAY);
            // Only write to flash if something actually changed. Every "sc" previously triggered
            // an unconditional LittleFS write regardless of whether any field was actually
            // modified (e.g. an empty {"sc":{}} or an unrecognized key that updateConfig()
            // correctly ignores) - flash has a finite erase/program cycle budget, so skipping a
            // no-op write is a free win. Config has no pointers, so a byte-for-byte compare is
            // safe and exact: any padding bytes are identical on both sides since updateConfig()
            // only ever touches named fields, never padding.
            Config config_before_update = config;
            String update_error;
            bool update_ok = updateConfig(set_obj, &update_error);
            if (!update_ok) {
              // Invalid lens probe assignment: reject the whole update, nothing is saved. Reply
              // with exactly one error line (the proxy reads one line per command).
              config = config_before_update;
              output_buffer = "{\"error\":\"lens probe assignment invalid: " + update_error + "\"}";
              adj_voltage_changed = false;
            } else {
              if (memcmp(&config_before_update, &config, sizeof(Config)) != 0) {
                saveConfig();
              }
              config_doc.clear();
              serializeConfig(config_doc);
              serializeJson(config_doc, output_buffer);
            }
            xSemaphoreGive(config_mutex);

            xSemaphoreTake(serial_mutex, portMAX_DELAY);
            Serial.println(output_buffer);
            xSemaphoreGive(serial_mutex);

            // Now, outside the previous mutex lock, apply live settings that require it.
            if (adj_voltage_changed) {
              if (get_power_output_state(POWER_ADJ_CONV)) {
                set_adjustable_converter_state(true); 
              }
            }
          } else {
            // JSON is valid, but the command is not recognized
            xSemaphoreTake(serial_mutex, portMAX_DELAY);
            Serial.println("{\"error\":\"unknown command in valid JSON\"}");
            xSemaphoreGive(serial_mutex);
          }
        } else {
          // If not valid JSON, check for simple commands
          // Note: trim() is not available on char arrays easily, but since we just parsed JSON and failed,
          // and we don't have other simple text commands besides JSON ones in the original code (except implicit logic),
          // we just report error.
          // The orig logic called `input_string.trim()`. 
          // Since we are moving to pure JSON, we can likely skip the complex trimming or just ignore whitespace.
          
          xSemaphoreTake(serial_mutex, portMAX_DELAY);
          Serial.println("{\"error\":\"invalid command\"}");
          xSemaphoreGive(serial_mutex);
        }
      } else {
        if (input_pos < MAX_INPUT_SIZE - 1) {
          input_buffer[input_pos++] = incoming_char;
        } else {
          // Buffer overflow - discard characters until newline or just reset?
          // For safety, let's reset and ignore the rest of this line until newline.
          // But implementing "ignore until newline" is complex inside this simple loop without state.
          // Simplest approach: Just stop adding, effectively truncating.
          // When newline comes, it will try to parse a truncated string, likely fail JSON, and error out.
          // This is a safe failure mode.
        }
      }
    }
    // Yield to other tasks
    esp_task_wdt_reset(); // Feed the watchdog
    vTaskDelay(10 / portTICK_PERIOD_MS);
  }
}

void setup() {
  claim_dc_output_pins();

  Serial.begin(115200);
  while (!Serial) {
    delay(10); // wait for serial port to connect.
  }

  // Initialize the Task Watchdog Timer (core 3.x config-struct API)
  esp_task_wdt_config_t twdt_config = {
    .timeout_ms = WDT_TIMEOUT * 1000UL, // WDT_TIMEOUT is in seconds
    .idle_core_mask = 0,                // Don't auto-monitor idle tasks - only tasks that
                                         // explicitly call esp_task_wdt_add(), matching the
                                         // original (legacy 2-arg) behavior.
    .trigger_panic = true,              // Panic and reboot on timeout
  };
  esp_err_t wdt_init_result = esp_task_wdt_init(&twdt_config);
  if (wdt_init_result == ESP_ERR_INVALID_STATE) {
    // Some cores pre-initialize the TWDT before setup() runs. Reconfigure it to our
    // desired timeout instead of silently keeping whatever default was already active.
    esp_task_wdt_reconfigure(&twdt_config);
  }
  esp_task_wdt_add(NULL); // Add the main loop task to the watchdog
  
  // Serial is now available, but we can't protect it until the mutex is created.
  Serial.println("\n--- SV241-Unbound ---");


  // Create the mutex for thread-safe cache access
  sensor_cache_mutex = xSemaphoreCreateMutex();
  if (sensor_cache_mutex == NULL) {
    Serial.println("Error: Could not create sensor cache mutex!");
    while(1); // Halt
  }

  // Create the mutex for thread-safe config access
  config_mutex = xSemaphoreCreateMutex();
  if (config_mutex == NULL) {
    Serial.println("Error: Could not create config mutex!");
    while(1); // Halt
  }

  // Create the mutex for thread-safe serial port access
  serial_mutex = xSemaphoreCreateMutex();
  if (serial_mutex == NULL) {
    Serial.println("Error: Could not create serial mutex!");
    while(1); // Halt
  }

  // Initialize configuration and log the outcome
  if (initConfig()) {
    xSemaphoreTake(serial_mutex, portMAX_DELAY);
    Serial.println("Default configuration created.");
    xSemaphoreGive(serial_mutex);
  } else {
    xSemaphoreTake(serial_mutex, portMAX_DELAY);
    Serial.println("Existing configuration loaded.");
    xSemaphoreGive(serial_mutex);
  }

  // Initialize sensors

  // Initialize sensors
  setup_sensors();

  // Initialize voltage-controlled outputs first
  setup_voltage_control();

  // Initialize power outputs
  setup_power_outputs();

  // Initialize dew heaters
  setup_dew_heaters();

  xSemaphoreTake(serial_mutex, portMAX_DELAY);
  Serial.println("Creating FreeRTOS tasks...");
  xSemaphoreGive(serial_mutex);

  // Create and pin tasks to specific cores
  xTaskCreatePinnedToCore(
      sensor_update_task,   // Task function
      "SensorUpdateTask",   // Name of the task
      4096,                 // Stack size of the task
      NULL,                 // Parameter of the task
      1,                    // Priority of the task
      NULL,                 // Task handle to keep track of the task
      1);                   // Pin to core 1

  xTaskCreatePinnedToCore(
      serial_command_task,  // Task function
      "SerialCommandTask",  // Name of the task
      4096,                 // Stack size of the task
      NULL,                 // Parameter of the task
      1,                    // Priority of the task
      NULL,                 // Task handle to keep track of the task
      0);                   // Pin to core 0

  xTaskCreatePinnedToCore(
      memory_monitor_task,  // Task function
      "MemoryMonitorTask",  // Name of the task
      2048,                 // Stack size of the task
      NULL,                 // Parameter of the task
      1,                    // Priority of the task
      NULL,                 // Task handle to keep track of the task
      1);                   // Pin to core 1

  xTaskCreatePinnedToCore(
      power_stagger_task,   // Task function
      "PowerStaggerTask",   // Name of the task
      2048,                 // Stack size of the task
      NULL,                 // Parameter of the task
      1,                    // Priority of the task
      NULL,                 // Task handle to keep track of the task
      1);                   // Pin to core 1

  diagnostics_start();

  xSemaphoreTake(serial_mutex, portMAX_DELAY);
  Serial.println("Setup complete. Ready for JSON commands.");
  xSemaphoreGive(serial_mutex);
}

void loop() {
  // The loop is used to feed the watchdog for the main task.
  esp_task_wdt_reset();
  vTaskDelay(pdMS_TO_TICKS(1000)); // Feed watchdog every second
}