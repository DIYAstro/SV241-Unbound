import { computed } from 'vue'

// Warning text shown when a heater in an automatic lens-probe mode (1 = PID, 4 = Min Temp) cannot
// regulate. The firmware keeps such a heater off (safety check in dew_control.cpp), so this must be
// obvious. Returns one entry per heater: '' (all fine) or a complete sentence without the final dot.
//
// Legacy mode (no probe assigned to a heater, always so with firmware without "lp"): both heaters
// use the first probe found, reported as t_lens - no warning as long as it delivers a value.
// Otherwise each heater needs its own assigned probe (t_lens for heater 1, t_lens2 for heater 2).
//
// config: firmware config ({ dh: [{m}], lp: [{id, h}] }), liveStatus: /api/v1/status data
// ({ t_lens, t_lens2 }, null = no valid reading), isConnected: ref/boolean.
export function useLensProbeWarnings(config, liveStatus, isConnected) {
    return computed(() => {
        const cfg = config.value || {}
        const dh = cfg.dh || []
        const lp = cfg.lp || []
        const live = liveStatus.value || {}
        const legacy = !lp.some(p => p.h >= 0)
        const keys = ['t_lens', 't_lens2']
        return [0, 1].map(h => {
            const mode = dh[h] ? dh[h].m : null
            if (mode !== 1 && mode !== 4) return ''
            if (legacy) {
                if (isConnected.value && live.t_lens == null) {
                    return 'No lens probe found - heater stays off until a probe is connected'
                }
                return ''
            }
            if (!lp.some(p => p.h === h)) {
                return 'No lens probe assigned to this heater - it stays off until one is assigned under Sensors → Lens Probes'
            }
            // Assigned, but the probe delivers no value (unplugged / not found / unreadable).
            if (isConnected.value && live[keys[h]] == null) {
                return 'Assigned lens probe not found - heater stays off until it answers again'
            }
            return ''
        })
    })
}
