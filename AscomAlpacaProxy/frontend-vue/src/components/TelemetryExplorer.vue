<script setup>
import { ref, computed, onMounted, onUnmounted, watch } from 'vue'
import { Line } from 'vue-chartjs'
import {
  Chart as ChartJS,
  CategoryScale,
  LinearScale,
  PointElement,
  LineElement,
  Title,
  Tooltip,
  Legend,
  Filler
} from 'chart.js'
import zoomPlugin from 'chartjs-plugin-zoom';
import { useDeviceStore } from '../stores/device'
import { storeToRefs } from 'pinia'

ChartJS.register(
  CategoryScale,
  LinearScale,
  PointElement,
  LineElement,
  Title,
  Tooltip,
  Legend,
  Filler,
  zoomPlugin
)

const store = useDeviceStore()
const { config, switchNames, proxyConfig } = storeToRefs(store)
const emit = defineEmits(['close'])

// Stats & Selection
const startDate = ref('')
const endDate = ref('')
const selectedSensors = ref([]) // No default selection
const selectedDevice = ref('') // '' = All Devices
const chartRef = ref(null) // Chart reference for reset zoom
const chartContainerRef = ref(null) // Container ref for ResizeObserver
let resizeObserver = null

// Bumped on every successful fetchData() and bound as the <Line>'s :key - chartjs-plugin-zoom
// stores a zoomed/panned axis min/max directly on the Chart.js instance, and vue-chartjs updates
// that same instance in place when `data` changes rather than recreating it, so a previous zoom
// silently carries over onto a newly loaded time range otherwise (confirmed: zoom in, pick a
// different range, only the old zoomed-in window's worth of time shows). Changing :key forces Vue
// to destroy and recreate the chart component - same effect as closing/reopening the explorer.
const chartKey = ref(0)

// "Live" mode (see toggleLive()) - re-runs setPreset(activePreset) on an interval, so the window
// keeps sliding to "now" instead of freezing at whatever it was when turned on.
const activePreset = ref('4h')
const isLive = ref(false)
let liveIntervalId = null

// One entry per box this install has ever seen (see config.DeviceProfiles), for the device filter
// dropdown - labeled by rig name where set, otherwise the raw serial.
const deviceOptions = computed(() => {
    const profiles = proxyConfig.value?.deviceProfiles || {}
    return Object.entries(profiles).map(([serial, profile]) => ({
        serial,
        label: profile.rigName || serial
    }))
})

// Mapping from internal keys to short keys (for config.ps lookup)
const switchMapping = {
    "dc1": "d1", "dc2": "d2", "dc3": "d3", "dc4": "d4", "dc5": "d5",
    "usbc12": "u12", "usb345": "u34", "adj_conv": "adj", "pwm1": "pwm1", "pwm2": "pwm2",
}

// Helper to get custom name with fallback. When a specific device is selected, resolves from
// *that* device's own profile - switchNames (the live mirror) reflects whichever device is
// currently connected, which isn't necessarily the one whose history is being viewed, and would
// mislabel another box's data with the wrong names. "All Devices" keeps today's behavior.
function getLabel(key, defaultLabel) {
    const names = selectedDevice.value
        ? (proxyConfig.value?.deviceProfiles?.[selectedDevice.value]?.switchNames || {})
        : (switchNames.value || {});
    const customName = names[key];
    if (customName && customName !== key) {
        return `${defaultLabel} (${customName})`;
    }
    return defaultLabel;
}

// Helper to check if a switch is disabled
function isSwitchDisabled(key) {
    const shortKey = switchMapping[key];
    if (!shortKey) return false;
    
    // Check power startup states
    if (config.value?.ps && config.value.ps[shortKey] === 2) return true;
    
    // Check heater modes
    if (key === 'pwm1' && config.value?.dh?.[0]?.m === 5) return true;
    if (key === 'pwm2' && config.value?.dh?.[1]?.m === 5) return true;
    
    return false;
}

// Dynamic sensor list - filters disabled features and uses custom names
// Axis grouping: y_left = temps/humidity/PWM, y_right = voltage/current/power
const availableSensors = computed(() => {
    const sensors = [
        // Core telemetry (always available) - distinct warm/cool colors
        // Right axis: Voltage, Current, Power (electrical measurements)
        { id: 'voltage', label: 'Voltage (V)', color: '#ffd700', axis: 'y_right' },       // Gold
        { id: 'current', label: 'Current (mA)', color: '#ff8c00', axis: 'y_right' },      // Dark Orange
        { id: 'current_a', label: 'Current (A)', color: '#ff6b00', axis: 'y_right' },     // Deep Orange
        { id: 'power', label: 'Power (W)', color: '#dc143c', axis: 'y_right' },           // Crimson
        // Left axis: Temperatures, Humidity (environmental measurements)
        { id: 't_amb', label: 'Amb Temp (°C)', color: '#00ced1', axis: 'y_left' },       // Dark Turquoise
        { id: 'h_amb', label: 'Humidity (%)', color: '#1e90ff', axis: 'y_left' },        // Dodger Blue
        { id: 'dew_point', label: 'Dew Point (°C)', color: '#9370db', axis: 'y_left' },  // Medium Purple
        { id: 't_lens', label: 'Lens Temp (°C)', color: '#20b2aa', axis: 'y_left' },     // Light Sea Green
        { id: 't_lens2', label: 'Lens Temp 2 (°C)', color: '#ff8c00', axis: 'y_left' },  // Dark Orange
        // Box-wide (not per-heater) - not tied to a switch/heater-disable state, so it doesn't
        // go through the isSwitchDisabled-filtered switchSensors list below.
        { id: 'current_limit', label: 'Current Limit Active', color: '#ff0000', isBool: true }, // Red
        { id: 'sensor_drying', label: 'Sensor Drying Active', color: '#f1c40f', isBool: true }, // Yellow
    ];
    
    // Switches/Heaters - only add if not disabled - distinct colors
    // PWM on left axis (percentage like humidity), adj_conv on right (voltage), DC/USB are boolean
    const switchSensors = [
        { id: 'pwm1', label: 'PWM 1 (%)', defaultLabel: 'PWM 1 (%)', color: '#ff1493', axis: 'y_left' },      // Deep Pink
        { id: 'pwm2', label: 'PWM 2 (%)', defaultLabel: 'PWM 2 (%)', color: '#00ff7f', axis: 'y_left' },      // Spring Green
        { id: 'dc1', label: 'DC1', defaultLabel: 'DC 1', color: '#e74c3c', isBool: true },    // Red
        { id: 'dc2', label: 'DC2', defaultLabel: 'DC 2', color: '#f39c12', isBool: true },    // Orange
        { id: 'dc3', label: 'DC3', defaultLabel: 'DC 3', color: '#f1c40f', isBool: true },    // Yellow
        { id: 'dc4', label: 'DC4', defaultLabel: 'DC 4', color: '#2ecc71', isBool: true },    // Emerald Green
        { id: 'dc5', label: 'DC5', defaultLabel: 'DC 5', color: '#3498db', isBool: true },    // Blue
        { id: 'usbc12', label: 'USB C1/2', defaultLabel: 'USB C 1/2', color: '#9b59b6', isBool: true }, // Purple
        { id: 'usb345', label: 'USB 3/4/5', defaultLabel: 'USB 3/4/5', color: '#1abc9c', isBool: true }, // Turquoise
        { id: 'adj_conv', label: 'Adj Conv (V)', defaultLabel: 'Adj Conv (V)', color: '#bdc3c7', axis: 'y_right' },       // Silver
    ];
    
    for (const s of switchSensors) {
        if (!isSwitchDisabled(s.id)) {
            sensors.push({
                ...s,
                label: getLabel(s.id, s.defaultLabel)
            });
        }
    }

    // Open-Meteo reference data (see Weather Service tab's "Record weather data in telemetry
    // history") - only offered once something was actually recorded, not just because the weather
    // service itself is on, so these never appear as a selectable-but-empty option. "weather" id
    // prefix + isWeather flag (see chartData below) keep them visually distinct (dashed line) from
    // the SV241's own sensors, regardless of how close two colors happen to land.
    if (proxyConfig.value?.logWeatherToTelemetry) {
        sensors.push(
            { id: 'weather_temp', label: 'Weather Temp (°C)', color: '#e74c3c', axis: 'y_left', isWeather: true },
            { id: 'weather_humidity', label: 'Weather Humidity (%)', color: '#2980b9', axis: 'y_left', isWeather: true },
            { id: 'weather_dew_point', label: 'Weather Dew Point (°C)', color: '#8e44ad', axis: 'y_left', isWeather: true },
            { id: 'weather_cloud_cover', label: 'Weather Cloud Cover (%)', color: '#7f8c8d', axis: 'y_left', isWeather: true },
            { id: 'weather_pressure', label: 'Weather Pressure (hPa)', color: '#16a085', axis: 'y_right', isWeather: true },
            { id: 'weather_wind_speed', label: 'Weather Wind Speed (km/h)', color: '#27ae60', axis: 'y_right', isWeather: true },
            { id: 'weather_wind_gust', label: 'Weather Wind Gust (km/h)', color: '#d35400', axis: 'y_right', isWeather: true },
            { id: 'weather_wind_direction', label: 'Weather Wind Direction (°)', color: '#f39c12', axis: 'y_right', isWeather: true },
            { id: 'weather_precipitation', label: 'Weather Precipitation (mm)', color: '#2c3e50', axis: 'y_right', isWeather: true },
        );
    }

    // Absolute humidity (g/m³) - computed at render time from already-stored temp+RH pairs, not
    // its own DB column (see absoluteHumidity() below). Unlike %RH, it's directly comparable
    // across sources regardless of their own temperature reading - see the SV241-vs-Open-Meteo
    // dew point/absolute-humidity comparison from the issue #9 investigation.
    sensors.push({ id: 'abs_humidity_sv241', label: 'Absolute Humidity SV241 (g/m³)', color: '#4a90d9', axis: 'y_left' });
    if (proxyConfig.value?.logWeatherToTelemetry) {
        sensors.push({ id: 'abs_humidity_weather', label: 'Absolute Humidity Weather (g/m³)', color: '#884ea0', axis: 'y_left', isWeather: true });
    }

    return sensors;
});

// Converts temperature (°C) + relative humidity (%) to absolute humidity (g/m³) via the Magnus
// saturation-vapor-pressure formula + the ideal gas law for water vapor. Returns null (not
// NaN/0) for missing inputs, same convention as the weather_* fields, so Chart.js renders a gap
// instead of a misleading value.
function absoluteHumidity(tempC, rh) {
    if (tempC == null || rh == null) return null
    const eSat = 6.112 * Math.exp((17.62 * tempC) / (243.12 + tempC)) // saturation vapor pressure, hPa
    const e = (rh / 100) * eSat // actual vapor pressure, hPa
    return (216.7 * e) / (tempC + 273.15) // g/m³
}

const graphData = ref([])

// Initialize dates to last 4h and setup ResizeObserver
onMounted(() => {
    setPreset('4h')
    
    // Setup ResizeObserver to handle browser zoom and window resize
    if (chartContainerRef.value) {
        resizeObserver = new ResizeObserver(() => {
            if (chartRef.value?.chart) {
                chartRef.value.chart.resize()
            }
        })
        resizeObserver.observe(chartContainerRef.value)
    }
})

// Cleanup ResizeObserver and any running Live interval on unmount - the explorer is v-if'd away
// entirely when closed, so without this the interval would keep firing invisibly in the background.
onUnmounted(() => {
    if (resizeObserver) {
        resizeObserver.disconnect()
    }
    if (liveIntervalId) {
        clearInterval(liveIntervalId)
    }
})

// Re-runs setPreset(activePreset) on an interval so the window keeps sliding to "now" instead of
// freezing - never faster than 10s regardless of telemetryInterval (avoids hammering the API for
// a long range/many points), but no faster than new rows can actually appear either.
function toggleLive() {
    isLive.value = !isLive.value
    if (isLive.value) {
        setPreset(activePreset.value)
        const refreshMs = Math.max(10, proxyConfig.value?.telemetryInterval || 10) * 1000
        liveIntervalId = setInterval(() => setPreset(activePreset.value, false), refreshMs)
    } else if (liveIntervalId) {
        clearInterval(liveIntervalId)
        liveIntervalId = null
    }
}

function setPreset(preset, resetZoom = true) {
    activePreset.value = preset;
    const end = new Date();
    let start = new Date();
    
    switch(preset) {
        case '1h': start.setHours(end.getHours() - 1); break;
        case '4h': start.setHours(end.getHours() - 4); break;
        case '12h': start.setHours(end.getHours() - 12); break;
        case '24h': start.setHours(end.getHours() - 24); break;
        case '3d': start.setDate(end.getDate() - 3); break;
        case '7d': start.setDate(end.getDate() - 7); break;
    }
    
    // Format for datetime-local: YYYY-MM-DDTHH:mm
    const toLocal = (d) => {
        d.setMinutes(d.getMinutes() - d.getTimezoneOffset());
        return d.toISOString().slice(0, 16);
    }
    
    startDate.value = toLocal(start);
    endDate.value = toLocal(end);
    fetchData(resetZoom);
}

// resetZoom=false is for Live mode's recurring ticks: skips the chartKey bump, so vue-chartjs
// patches the existing Chart.js instance in place instead of tearing it down and rebuilding it
// (no re-entry animation every tick) - and any zoom/pan the user set mid-Live-session survives
// across ticks instead of getting wiped out every few seconds. A genuine range change (preset
// click, manual Load Data) still defaults to true and gets the full, deliberate rebuild.
async function fetchData(resetZoom = true) {
    if (!startDate.value || !endDate.value) return;

    const startTs = new Date(startDate.value).getTime() / 1000;
    const endTs = new Date(endDate.value).getTime() / 1000;

    try {
        let url = `/api/v1/telemetry/history?start=${startTs}&end=${endTs}`;
        if (selectedDevice.value) url += `&device=${encodeURIComponent(selectedDevice.value)}`;
        const res = await fetch(url);
        if (res.ok) {
            let data = await res.json();
            if(!data) data = [];
            graphData.value = data;
            if (resetZoom) chartKey.value++;
        }
    } catch (e) {
        console.error(e);
    }
}

function downloadCSV() {
    const startTs = new Date(startDate.value).getTime() / 1000;
    const endTs = new Date(endDate.value).getTime() / 1000;
    
    // Map computed columns to their source columns for export
    const exportCols = selectedSensors.value.map(col => {
        if (col === 'current_a') return 'current'; // current_a is computed from current
        if (col === 'current_limit') return 'cl'; // frontend id differs from the backend column name
        if (col === 'sensor_drying') return 'sd'; // frontend id differs from the backend column name
        return col;
    });
    // Remove duplicates
    const uniqueCols = [...new Set(exportCols)];
    const cols = uniqueCols.join(',');

    let url = `/api/v1/telemetry/download?start=${startTs}&end=${endTs}&cols=${cols}`;
    if (selectedDevice.value) url += `&device=${encodeURIComponent(selectedDevice.value)}`;
    window.location.href = url;
}

function resetZoom() {
    if (chartRef.value?.chart) {
        chartRef.value.chart.resetZoom();
    }
}

const chartData = computed(() => {
    if (!graphData.value || graphData.value.length === 0) return { labels: [], datasets: [] };

    const labels = graphData.value.map(d => {
        const date = new Date(d.t * 1000); // API uses seconds 't'
        return date.toLocaleTimeString([], { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' });
    });

    const datasets = selectedSensors.value.map(sensorId => {
        const def = availableSensors.value.find(s => s.id === sensorId);
        
        let dataMap = [];
        // Map API keys to sensor ID
        // API: t, v, c, p, temp, hum, dew, lens, pwm1, pwm2
        // What about switches?
        // Wait, 'api.go' implementation of GetHistory maps switches to DataPoint?
        // Checking my internal/telemetry/api.go edit... 
        // I did NOT map switches in GetHistory loop! I commented "ignoring switches".
        // ERROR: If user wants to graph switches, I need to include them in API response.
        // I'll proceed with frontend but I must fix backend API to include switches in JSON.
        
        return {
            // Add axis indicator to label: ← for left, → for right (boolean switches have no suffix)
            label: def ? (def.isBool ? def.label : `${def.label} ${def.axis === 'y_right' ? '→' : '←'}`) : sensorId,
            data: graphData.value.map(d => {
                switch(sensorId) {
                    case 'voltage': return d.v;
                    case 'current': return d.c;
                    case 'current_a': return d.c ? d.c / 1000 : null; // mA to A
                    case 'power': return d.p;
                    case 't_amb': return d.temp;
                    case 'h_amb': return d.hum;
                    case 'dew_point': return d.dew;
                    case 't_lens': return d.lens;
                    // null for old rows and in legacy mode (no probe assigned) -> gap
                    case 't_lens2': return d.lens2 ?? null;
                    case 'pwm1': return d.pwm1;
                    case 'pwm2': return d.pwm2;
                    case 'dc1': return d.dc1;
                    case 'dc2': return d.dc2;
                    case 'dc3': return d.dc3;
                    case 'dc4': return d.dc4;
                    case 'dc5': return d.dc5;
                    case 'usbc12': return d.usbc12;
                    case 'usb345': return d.usb345;
                    case 'adj_conv': return d.adj_conv;
                    case 'current_limit': return d.cl;
                    case 'sensor_drying': return d.sd;
                    // Open-Meteo reference fields - omitted entirely from the API response (not
                    // just 0) on rows where recording was off, so coerce undefined to null here -
                    // Chart.js renders a null point as a gap in the line rather than plotting it.
                    case 'weather_temp': return d.weather_temp ?? null;
                    case 'weather_humidity': return d.weather_humidity ?? null;
                    case 'weather_dew_point': return d.weather_dew_point ?? null;
                    case 'weather_pressure': return d.weather_pressure ?? null;
                    case 'weather_wind_speed': return d.weather_wind_speed ?? null;
                    case 'weather_wind_direction': return d.weather_wind_direction ?? null;
                    case 'weather_wind_gust': return d.weather_wind_gust ?? null;
                    case 'weather_cloud_cover': return d.weather_cloud_cover ?? null;
                    case 'weather_precipitation': return d.weather_precipitation ?? null;
                    case 'abs_humidity_sv241': return absoluteHumidity(d.temp, d.hum);
                    case 'abs_humidity_weather': return absoluteHumidity(d.weather_temp, d.weather_humidity);
                    default: return 0;
                }
            }),
            borderColor: def ? def.color : '#fff',
            backgroundColor: def && def.isBool ? hexToRgba(def.color, 0.4) : (def ? def.color : '#fff'),
            tension: def && def.isBool ? 0 : 0.3,
            borderWidth: def && def.isBool ? 2 : 2,
            // Dashed, not just a different color - an external reference reading (Open-Meteo)
            // should read as visually distinct from the box's own measured sensors at a glance,
            // regardless of how close two line colors happen to land.
            borderDash: def?.isWeather ? [6, 4] : undefined,
            pointRadius: 0,
            pointHitRadius: 10,
            stepped: def && def.isBool ? true : false,
            fill: def && def.isBool ? 'origin' : false,
            yAxisID: def && def.isBool ? 'y_bool' : (def?.axis || 'y_left')
        }
    });

    return { labels, datasets };
})

// Helper for alpha
function hexToRgba(hex, alpha) {
    const r = parseInt(hex.slice(1, 3), 16);
    const g = parseInt(hex.slice(3, 5), 16);
    const b = parseInt(hex.slice(5, 7), 16);
    return `rgba(${r}, ${g}, ${b}, ${alpha})`;
}

const chartOptions = {
    responsive: true,
    maintainAspectRatio: false,
    interaction: {
        mode: 'index',
        intersect: false,
    },
    layout: {
        padding: {
            bottom: 25
        }
    },
    scales: {
        y_left: {
            type: 'linear',
            position: 'left',
            beginAtZero: false,
            grid: { color: getComputedStyle(document.documentElement).getPropertyValue('--surface-border') || 'rgba(255,255,255,0.1)' },
            ticks: { color: getComputedStyle(document.documentElement).getPropertyValue('--primary-color') || '#00ced1' },
            title: { display: false }
        },
        y_right: {
            type: 'linear',
            position: 'right',
            beginAtZero: false,
            grid: { drawOnChartArea: false },
            ticks: { color: getComputedStyle(document.documentElement).getPropertyValue('--accent-color') || '#ffd700' },
            title: { display: false }
        },
        y_bool: {
            type: 'linear',
            display: false,
            position: 'right',
            min: 0,
            max: 1
        },
        x: {
            grid: { color: getComputedStyle(document.documentElement).getPropertyValue('--surface-border') || 'rgba(255,255,255,0.1)' },
            ticks: { maxTicksLimit: 20, color: getComputedStyle(document.documentElement).getPropertyValue('--text-secondary') || '#b0b0b0' }
        }
    },
    plugins: {
        legend: { labels: { color: getComputedStyle(document.documentElement).getPropertyValue('--text-secondary') || '#ccc' } },
        zoom: {
            zoom: {
                wheel: { enabled: true },
                pinch: { enabled: true },
                mode: 'x',
            },
            pan: {
                enabled: true,
                mode: 'x',
            },
            limits: {
                x: { min: 'original', max: 'original' }, 
            }
        }
    }
}
</script>

<template>
  <div class="explorer-container">
    <div class="explorer-header">
        <h2>Data Explorer</h2>
        <button class="close-btn" @click="$emit('close')">×</button>
    </div>

    <div class="explorer-body">
        <aside class="explorer-sidebar">
            <div class="control-group">
                <label>Time Range</label>
                <div class="presets">
                    <button :class="{ active: activePreset === '1h' }" @click="setPreset('1h')">1h</button>
                    <button :class="{ active: activePreset === '4h' }" @click="setPreset('4h')">4h</button>
                    <button :class="{ active: activePreset === '12h' }" @click="setPreset('12h')">12h</button>
                    <button :class="{ active: activePreset === '24h' }" @click="setPreset('24h')">24h</button>
                    <button :class="{ active: activePreset === '7d' }" @click="setPreset('7d')">7d</button>
                </div>
                <button class="live-toggle-btn" :class="{ active: isLive }" @click="toggleLive" :title="isLive ? 'Stop auto-refresh' : 'Auto-refresh based on the selected preset'">
                    <span v-if="isLive" class="live-dot"></span>
                    {{ isLive ? 'Live' : 'Go Live' }}
                </button>
                <input type="datetime-local" v-model="startDate" :disabled="isLive">
                <input type="datetime-local" v-model="endDate" :disabled="isLive">
                <button class="apply-btn" @click="fetchData" :disabled="isLive">Load Data</button>
            </div>

            <div class="control-group" v-if="deviceOptions.length > 1">
                <label>Rig</label>
                <select v-model="selectedDevice" @change="fetchData">
                    <option value="">All Devices</option>
                    <option v-for="d in deviceOptions" :key="d.serial" :value="d.serial">{{ d.label }}</option>
                </select>
            </div>

            <div class="control-group">
                <label>Sensors</label>
                <div class="sensor-list">
                    <div v-for="s in availableSensors" :key="s.id" class="sensor-item">
                        <input type="checkbox" :id="s.id" :value="s.id" v-model="selectedSensors">
                        <label :for="s.id" :style="{color: s.color}">{{ s.label }}</label>
                    </div>
                </div>
            </div>

            <button class="download-btn" @click="downloadCSV">Download Selection CSV</button>
        </aside>

        <section class="explorer-chart" ref="chartContainerRef">
            <div class="chart-toolbar">
                <button class="reset-btn" @click="resetZoom" title="Reset to full view"><i class="ri-refresh-line"></i> Reset View</button>
            </div>
            <Line ref="chartRef" :key="chartKey" :data="chartData" :options="chartOptions" />
        </section>
    </div>
  </div>
</template>

<style scoped>
.explorer-container {
    position: fixed;
    top: 0; left: 0; right: 0; bottom: 0;
    background: rgba(18, 18, 18, 0.98);
    backdrop-filter: blur(10px);
    z-index: 2000;
    display: flex;
    flex-direction: column;
    color: #fff;
}
.explorer-header {
    display: flex;
    justify-content: space-between;
    align-items: center;
    padding: 0.5rem 1rem;
    background: rgba(255,255,255,0.05);
    border-bottom: 1px solid rgba(255,255,255,0.1);
}
.explorer-header h2 {
    margin: 0;
    font-size: 1.1rem;
}
.close-btn {
    background: none; border: none; color: var(--text-primary); font-size: 1.5rem; cursor: pointer;
}
.explorer-body {
    flex: 1;
    display: flex;
    overflow: hidden;
}
.explorer-sidebar {
    width: 300px;
    padding: 1.5rem;
    background: var(--surface-color);
    border-right: 1px solid var(--surface-border);
    display: flex; flex-direction: column;
    gap: 2rem;
    overflow-y: auto;
}
.explorer-chart {
    flex: 1;
    padding: 1rem;
    position: relative;
}
.control-group {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
}
.presets {
    display: flex;
    gap: 0.5rem;
    margin-bottom: 0.5rem;
}
.presets button {
    flex: 1;
    padding: 0.25rem;
    font-size: 0.8rem;
    background: var(--surface-color);
    border: 1px solid var(--surface-border);
    color: var(--text-primary);
    cursor: pointer;
    border-radius: var(--radius-sm);
}
.presets button:hover { background: var(--surface-hover); }
.presets button.active {
    background: var(--primary-color);
    border-color: var(--primary-color);
    color: var(--bg-color-start);
    font-weight: 600;
}
.live-toggle-btn {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 0.4rem;
    padding: 0.4rem;
    margin-bottom: 0.5rem;
    font-size: 0.85rem;
    background: var(--surface-color);
    border: 1px solid var(--surface-border);
    color: var(--text-primary);
    cursor: pointer;
    border-radius: var(--radius-sm);
}
.live-toggle-btn:hover { background: var(--surface-hover); }
.live-toggle-btn.active {
    background: rgba(224, 64, 64, 0.15);
    border-color: var(--danger-color, #e04040);
    color: var(--danger-color, #e04040);
    font-weight: 600;
}
.live-dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--danger-color, #e04040);
    /* Local, not the global @keyframes pulse (style.css) - that one hardcodes
       var(--warning-color)/orange into its box-shadow, which would clash with this red dot. */
    animation: live-pulse 1s infinite alternate;
}
@keyframes live-pulse {
    from { opacity: 0.5; box-shadow: 0 0 4px var(--danger-color, #e04040); }
    to { opacity: 1; box-shadow: 0 0 10px var(--danger-color, #e04040); }
}
input[type="datetime-local"]:disabled {
    opacity: 0.5;
    cursor: not-allowed;
}
.apply-btn:disabled {
    opacity: 0.5;
    cursor: not-allowed;
}
.apply-btn {
    margin-top: 0.5rem;
    padding: 0.5rem;
    background: var(--primary-color);
    border: none;
    color: var(--bg-color-start);
    cursor: pointer;
    font-weight: bold;
    border-radius: var(--radius-sm);
}
.sensor-list {
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
    max-height: 400px;
    overflow-y: auto;
}
.sensor-item {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    font-size: 0.9rem;
}
.download-btn {
    margin-top: auto;
    padding: 0.75rem;
    background: var(--success-color);
    border: none;
    color: var(--bg-color-start);
    cursor: pointer;
    border-radius: var(--radius-sm);
    font-weight: 500;
}
.chart-toolbar {
    display: flex;
    justify-content: flex-end;
    margin-bottom: 0.5rem;
}
.reset-btn {
    padding: 0.4rem 0.8rem;
    background: var(--surface-color);
    border: 1px solid var(--surface-border);
    color: var(--text-primary);
    cursor: pointer;
    border-radius: var(--radius-sm);
    font-size: 0.85rem;
}
.reset-btn:hover {
    background: var(--surface-hover);
}
input[type="datetime-local"] {
    background: var(--surface-color);
    border: 1px solid var(--surface-border);
    color: var(--text-primary);
    padding: 0.25rem;
    border-radius: var(--radius-sm);
}
</style>
