<script setup>
import { useDeviceStore } from '../../stores/device'
import { useModalStore } from '../../stores/modal'
import { useThemeStore } from '../../stores/theme'
import { storeToRefs } from 'pinia'
import { ref, watch, computed, onMounted } from 'vue'
import HelpTip from '../HelpTip.vue'

const store = useDeviceStore()
const modal = useModalStore()
const { proxyConfig, availableIps } = storeToRefs(store)

// Theme is a client-side/browser preference (localStorage-backed, applied instantly) -
// deliberately kept separate from localConfig/hasChanges/save() below, which is for the
// server-persisted ProxyConfig fields. It shouldn't need a "Save" click to take effect, same as
// it never did in its previous home (the header).
const themeStore = useThemeStore()
const { currentTheme } = storeToRefs(themeStore)
const { THEMES } = themeStore
function handleThemeChange(event) {
    themeStore.setTheme(event.target.value)
}

const localConfig = ref({})
const hasChanges = ref(false)

// Master Power Name is stored in switchNames['master_power']
const masterPowerName = computed({
    get: () => localConfig.value?.switchNames?.['master_power'] || '',
    set: (val) => {
        if (!localConfig.value.switchNames) localConfig.value.switchNames = {};
        localConfig.value.switchNames['master_power'] = val;
    }
});

watch(() => proxyConfig.value, (newVal) => {
    if (newVal && !hasChanges.value) {
        localConfig.value = JSON.parse(JSON.stringify(newVal));
    }
}, { immediate: true, deep: true })

function onChange() {
    hasChanges.value = true;
}

async function save() {
    // Ensure numeric types
    localConfig.value.networkPort = parseInt(localConfig.value.networkPort);
    localConfig.value.discoveryPort = parseInt(localConfig.value.discoveryPort) || 32227;
    localConfig.value.historyRetentionNights = parseInt(localConfig.value.historyRetentionNights);

    try {
        await store.saveProxyConfig(localConfig.value);
        modal.success('Proxy settings saved. Some changes may require an application restart.', 'Settings Saved');
        hasChanges.value = false;
    } catch (e) {
        modal.error('Error saving: ' + e.message);
    }
}
// --- ASCOM Device IDs ---
// The UniqueIDs this proxy advertises in the Alpaca Management API's configureddevices response
// (ASCOM Alpaca API Reference section 5.7). Upgraded installs keep the IDs every SV241 used to
// share (legacy=true) so existing client setups keep working; a site with more than one SV241
// proxy on the same network regenerates them so clients can tell the instances apart. Not part of
// localConfig/save() above: the backend never takes these from a settings POST, and regenerating
// saves immediately. Fetched once on mount - they only change when the button below is pressed.
const alpacaIds = ref(null)
const alpacaIdsLegacy = ref(false)
const regeneratingAlpacaIds = ref(false)
const alpacaIdRows = [
    { key: 'switch', label: 'Switch' },
    { key: 'observingConditions', label: 'ObservingConditions' },
    { key: 'safetyMonitor', label: 'SafetyMonitor' },
]

async function fetchAlpacaIds() {
    try {
        const response = await fetch('/api/v1/alpaca/ids')
        if (!response.ok) throw new Error(await response.text())
        const data = await response.json()
        alpacaIds.value = data.ids
        alpacaIdsLegacy.value = data.legacy
    } catch (e) {
        console.error('Failed to load ASCOM device IDs:', e)
    }
}

function confirmRegenerateAlpacaIds() {
    modal.confirm(
        'This gives the Switch, ObservingConditions and SafetyMonitor devices new, randomly generated ASCOM UniqueIDs. ' +
        'ASCOM clients such as N.I.N.A. will see them as new devices, so you will need to re-select ' +
        'them in your equipment profiles. Only needed when more than one SV241 proxy is on the same network. Continue?',
        {
            title: 'Generate New ASCOM IDs',
            confirmText: 'Generate',
            cancelText: 'Cancel',
            onConfirm: regenerateAlpacaIds
        }
    )
}

async function regenerateAlpacaIds() {
    regeneratingAlpacaIds.value = true
    try {
        const response = await fetch('/api/v1/alpaca/regenerate-ids', { method: 'POST' })
        if (!response.ok) throw new Error(await response.text())
        const data = await response.json()
        alpacaIds.value = data.ids
        alpacaIdsLegacy.value = data.legacy
        modal.success('New ASCOM device IDs generated and saved. Re-select the SV241 devices in your ASCOM clients.', 'IDs Generated')
    } catch (e) {
        modal.error('Error generating new ASCOM IDs: ' + e.message)
    } finally {
        regeneratingAlpacaIds.value = false
    }
}

onMounted(fetchAlpacaIds)
</script>

<template>
  <div class="config-group proxy-settings">
      <h3>Proxy Settings</h3>

      <!-- Appearance Card - client-side only, applies instantly, no Save button needed -->
      <div class="settings-card glass-panel">
          <h4>Appearance</h4>
          <div class="card-grid">
              <div class="form-group">
                  <label>Theme<HelpTip text="Visual style of this Web UI. A browser-only preference, stored on this device - applies instantly, no Save needed." /></label>
                  <select :value="currentTheme" @change="handleThemeChange">
                      <option :value="THEMES.DARK">Material Dark</option>
                      <option :value="THEMES.DEFAULT">Deep Space</option>
                      <option :value="THEMES.RED">Night Vision</option>
                  </select>
              </div>
          </div>
      </div>

      <!-- Connection Settings Card -->
      <div class="settings-card glass-panel">
          <h4>Connection Settings</h4>
          <div class="card-grid">
              <div class="form-group">
                  <label>Serial Port<HelpTip text="Which COM port the SV241 is connected on. Ignored while Auto-Detect Port is enabled." /></label>
                  <input type="text" v-model="localConfig.serialPortName" @input="onChange"
                         :disabled="localConfig.autoDetectPort"
                         :placeholder="localConfig.autoDetectPort ? 'Auto-detecting...' : 'e.g. COM3'">
              </div>
              <div class="form-group checkbox-row">
                  <label class="checkbox-label">
                      <input type="checkbox" v-model="localConfig.autoDetectPort" @change="onChange">
                      Auto-Detect Port
                      <HelpTip text="Automatically find and connect to the SV241 instead of using a fixed COM port - recommended unless you have a specific reason to pin it." />
                  </label>
              </div>
              <div class="form-group">
                  <label>Listen Address<HelpTip text="Which network interface this proxy's web server/Alpaca API binds to. Use 0.0.0.0 to accept connections on every network interface, or pick a specific IP to restrict it to one network." /></label>
                  <select v-model="localConfig.listenAddress" @change="onChange">
                      <option v-for="ip in availableIps" :key="ip" :value="ip">{{ ip }}</option>
                  </select>
              </div>
              <div class="card-grid">
                  <div class="form-group">
                      <label>Network Port<HelpTip text="TCP port the web server and ASCOM Alpaca API listen on. Change this if 32241 conflicts with something else on your network." /></label>
                      <input type="number" v-model.number="localConfig.networkPort" @input="onChange" placeholder="32241">
                  </div>
                  <div class="card-content">
                      <div class="form-group">
                          <label>Discovery Service<HelpTip text="Respond to ASCOM Alpaca UDP discovery broadcasts, so clients like N.I.N.A. can find this proxy automatically instead of needing its address entered manually." /></label>
                          <select v-model="localConfig.enableAlpacaDiscovery" @change="onChange">
                              <option :value="true">Enabled</option>
                              <option :value="false">Disabled</option>
                          </select>
                      </div>
                      <div class="form-group">
                          <label>Discovery Port<HelpTip text="UDP port ASCOM Alpaca clients broadcast discovery requests to. Leave at 32227 unless another application needs it or you run separate discovery networks - clients must use the same port. Takes effect after a restart." /></label>
                          <input type="number" v-model.number="localConfig.discoveryPort" @input="onChange" placeholder="32227" min="1" max="65535"
                                 :disabled="!localConfig.enableAlpacaDiscovery">
                      </div>
                  </div>
              </div>
          </div>
      </div>

      <!-- Logging & Telemetry Card -->
      <div class="settings-card glass-panel">
          <h4>Logging & Telemetry</h4>
          <div class="card-grid">
              <div class="form-group">
                  <label>Log Level<HelpTip text="How much detail the proxy writes to its log file. DEBUG is the most verbose (useful when troubleshooting), ERROR the quietest (only actual failures)." /></label>
                  <select v-model="localConfig.logLevel" @change="onChange">
                      <option value="DEBUG">DEBUG</option>
                      <option value="INFO">INFO</option>
                      <option value="WARN">WARN</option>
                      <option value="ERROR">ERROR</option>
                  </select>
              </div>
              <div class="form-group">
                   <label>Telemetry Interval<HelpTip text="How often a telemetry row is written to the local database, powering the Data Explorer and CSV export. Disabled turns off history logging entirely." /></label>
                   <select v-model.number="localConfig.telemetryInterval" @change="onChange">
                       <option :value="0">Disabled</option>
                       <option :value="1">1 second</option>
                       <option :value="2">2 seconds</option>
                       <option :value="3">3 seconds</option>
                       <option :value="5">5 seconds</option>
                       <option :value="10">10 seconds</option>
                   </select>
              </div>
              <div class="form-group full-width">
                   <label>Min. Telemetry Retention (Nights)</label>
                   <input type="number" v-model.number="localConfig.historyRetentionNights" @input="onChange" min="0">
                   <small class="hint">Keeps at least this many recorded nights. Set to 0 for unlimited.</small>
              </div>
          </div>
      </div>

      <!-- ASCOM/Alpaca Features Card -->
      <div class="settings-card glass-panel">
          <h4>ASCOM/Alpaca Features</h4>
          <div class="card-content">
              <div class="checkbox-with-hint">
                   <label class="checkbox-label">
                       <input type="checkbox" v-model="localConfig.enableAlpacaVoltageControl" @change="onChange">
                       Enable Variable Voltage Control (Alpaca & WebUI)
                   </label>
                   <small class="hint">Allow setting adjustable voltage via ASCOM Switch interface.</small>
              </div>

              <div class="checkbox-with-hint">
                   <label class="checkbox-label">
                       <input type="checkbox" v-model="localConfig.reportPendingOffAsOff" @change="onChange">
                       Report a pending delayed switch-off as "Off" (ASCOM)
                   </label>
                   <small class="hint">While a configured Delay Off counts down, ASCOM clients are told the switch is already Off, so they don't time out waiting for it. The output itself stays powered until the delay has elapsed - don't unplug anything yet. The Web UI keeps showing the actual state with a countdown marker. Switch-ons are never reported early.</small>
              </div>
              
              <hr class="divider">
              
               <div class="master-power-section">
                  <div class="card-grid">
                      <div class="checkbox-with-hint">
                           <label class="checkbox-label">
                               <input type="checkbox" v-model="localConfig.alwaysShowLensTemp" @change="onChange">
                               Always expose 'Lens Temperature'
                           </label>
                           <small class="hint">Always show sensor reading, even if PID/MinTemp is disabled.</small>
                      </div>
                      <div class="form-group">
                          <label>Custom Lens Temperature Sensor Name<HelpTip text="Friendly name for the DS18B20 lens sensor, shown wherever its reading appears in the Web UI and ASCOM clients." /></label>
                          <input type="text"
                                 v-model="localConfig.lensTempName"
                                 @input="onChange"
                                 placeholder="Lens Temperature">
                      </div>
                      <div class="form-group">
                          <label>Custom Lens Temperature 2 Sensor Name<HelpTip text="Friendly name for the second DS18B20 lens sensor (the probe assigned to dew heater 2), shown wherever its reading appears in the Web UI and ASCOM clients. Only appears once a probe is assigned to dew heater 2." /></label>
                          <input type="text"
                                 v-model="localConfig.lensTemp2Name"
                                 @input="onChange"
                                 placeholder="Lens Temperature 2">
                      </div>
                  </div>
              </div>

               <hr class="divider">
               
               <div class="master-power-section">
                  <div class="card-grid">
                      <div class="form-group">
                          <label>Master Power Switch</label>
                          <select v-model="localConfig.enableMasterPower" @change="onChange">
                              <option :value="true">Enabled</option>
                              <option :value="false">Disabled</option>
                          </select>
                      </div>
                      <div class="form-group">
                          <label>Custom Name</label>
                          <input type="text" 
                                 v-model="masterPowerName" 
                                 @input="onChange"
                                 :disabled="!localConfig.enableMasterPower"
                                 placeholder="Master Power">
                      </div>
                  </div>
                  <small class="hint">Virtual switch to control all outputs simultaneously.</small>
              </div>
          </div>
      </div>
      
      <button @click="save" class="btn-primary full-width-btn" :disabled="!hasChanges">Save Proxy Settings</button>

      <!-- ASCOM Device IDs Card - acts immediately via its own endpoint, independent of the
           Save Proxy Settings button above. -->
      <div class="settings-card glass-panel">
          <h4>ASCOM Device IDs</h4>
          <div class="card-content">
              <p class="card-description">
                  The UniqueIDs ASCOM clients (e.g. N.I.N.A.) use to recognise this proxy's devices.
                  Every SV241 proxy on the same network must have its own IDs.
              </p>
              <div v-if="alpacaIds" class="alpaca-id-list">
                  <div v-for="row in alpacaIdRows" :key="row.key" class="alpaca-id-row">
                      <span>{{ row.label }}</span>
                      <code>{{ alpacaIds[row.key] }}</code>
                  </div>
              </div>
              <p v-else class="card-description">Loading…</p>
              <small v-if="alpacaIdsLegacy" class="hint alpaca-id-legacy">
                  Using the default IDs shared by all SV241 proxies installed before IDs were configurable.
                  Generate new IDs if another SV241 proxy is on this network.
              </small>
              <div class="alpaca-id-actions">
                  <button @click="confirmRegenerateAlpacaIds" class="btn-secondary" :disabled="regeneratingAlpacaIds || !alpacaIds">
                      {{ regeneratingAlpacaIds ? 'Generating…' : 'Generate New ASCOM IDs' }}
                  </button>
                  <HelpTip text="Replaces all three IDs with new random GUIDs and saves them immediately. Clients will see these as new devices afterwards - re-select them in your equipment profiles." />
              </div>
          </div>
      </div>
  </div>
</template>

<style scoped>
.proxy-settings {
    display: flex;
    flex-direction: column;
    gap: 1rem;
}

.card-content {
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
}

.form-group {
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
}

.form-group label {
    font-size: 0.85rem;
    color: var(--text-secondary);
}

.form-group input:disabled {
    opacity: 0.4;
    cursor: not-allowed;
}

/* .checkbox-label (global) already handles the flex/gap/color/cursor look for the checkbox
   itself - this only aligns the row alongside its sibling label+input fields in the same
   .card-grid (which sit below their own label, so a bare checkbox needs align-items:flex-end to
   match their baseline). */
.checkbox-row {
    flex-direction: row;
    align-items: flex-end;
    justify-content: flex-start;
    gap: 1.5rem;
    padding-bottom: 0.5rem;
}

.master-power-section {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
}

.divider {
    border: none;
    border-top: 1px solid rgba(255, 255, 255, 0.1);
    margin: 0.5rem 0;
}
.alpaca-id-list {
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
}

.alpaca-id-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    flex-wrap: wrap;
    gap: 0.25rem 0.75rem;
    padding: 0.3rem 0.6rem;
    border-radius: 6px;
    background: rgba(255, 255, 255, 0.04);
    font-size: 0.85rem;
}

.alpaca-id-row code {
    font-size: 0.8rem;
    overflow-wrap: anywhere;
}

.alpaca-id-legacy {
    margin-top: 0;
    color: var(--warning-color);
}

.alpaca-id-actions {
    display: flex;
    align-items: center;
    gap: 0.5rem;
}
</style>

