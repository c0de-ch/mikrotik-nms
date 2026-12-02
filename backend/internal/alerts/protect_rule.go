package alerts

import (
	"database/sql"
	"fmt"
	"math"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
)

// RuleNMSProtectMode fires while the NMS has backed off from a device (design
// 4.5): the per-device scheduler's protect mode, which only exists with
// MIKROTIK_NMS_DEVSCHED=on. It reads the level the device-minutes recorded
// (device_minutes.protect_level), never a device.
const RuleNMSProtectMode = "nms_protect_mode"

const (
	// protectWarnMinutes is how long a device must have been protected for
	// the warning: L1 is the scheduler doing its job, and a short episode is
	// no news.
	protectWarnMinutes = 10
)

// nmsProtectMode fires a warning once a device has been protected (L1 or
// L2) for 10 minutes, and goes critical with the first minute at L2 — the
// NMS reads nothing of the device then but its CPU. It resolves once a
// window of 10 measured minutes holds none at L1 or above. Its facts are the
// evidence: the level, the CPU over the window, what the NMS itself sent the
// device, and — as for cpu_high — what the diagnose pass found (protect mode
// starts one when the device enters L1).
type nmsProtectMode struct{ db *sql.DB }

func (nmsProtectMode) Name() string { return RuleNMSProtectMode }

// protectStates is whether each minute of the window had protect level at
// least level.
func protectStates(w *deviceWindow, minutes int, level int64) []minuteState {
	var states []minuteState
	for _, m := range w.minutes(minutes) {
		row, ok := w.byUnix[m.Unix()]
		switch {
		case !ok:
			states = append(states, minuteUnknown)
		case row.ProtectLevel >= level:
			states = append(states, minuteTrue)
		default:
			states = append(states, minuteFalse)
		}
	}
	return states
}

// protectEvidence is what the NMS recorded of the device over the window:
// its CPU (average and highest of the sampled minutes) and the NMS's own
// commands and wall time per minute.
func protectEvidence(w *deviceWindow, minutes int) map[string]any {
	var cpuSum float64
	var cpuN int
	var cpuMax, cmds, wall int64
	var n int64
	for _, m := range w.minutes(minutes) {
		row, ok := w.byUnix[m.Unix()]
		if !ok {
			continue
		}
		n++
		cmds += row.NMSCmds
		wall += row.NMSWallMs
		if v, sampled := row.CPUAvg(); sampled {
			cpuSum += v
			cpuN++
			cpuMax = max(cpuMax, row.CPUMax)
		}
	}
	facts := map[string]any{"minutes": minutes}
	if cpuN > 0 {
		facts["cpu_avg"] = math.Round(cpuSum / float64(cpuN))
		facts["cpu_max"] = cpuMax
	}
	if n > 0 {
		facts["nms_cmds_per_min"] = math.Round(float64(cmds)/float64(n)*10) / 10
		facts["nms_wall_ms_per_min"] = wall / n
	}
	return facts
}

func (r nmsProtectMode) Evaluate(now time.Time) ([]Observation, error) {
	devices, err := queries.ListDevices(r.db)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", RuleNMSProtectMode, err)
	}
	windows, err := loadWindows(r.db, now)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", RuleNMSProtectMode, err)
	}
	causes, err := likelyCauses(r.db, RuleNMSProtectMode, now)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", RuleNMSProtectMode, err)
	}
	var out []Observation
	for _, d := range devices {
		w := windows[d.ID]
		if !w.fresh(now) {
			out = append(out, hold(d.ID))
			continue
		}
		protected := protectStates(w, protectWarnMinutes, 1)
		minimal := protectStates(w, 1, 2)
		o := Observation{Key: d.ID, DeviceID: d.ID}
		switch {
		case judge(minimal) == verdictFiring:
			o.Severity = SeverityCritical
			o.Summary = fmt.Sprintf("%s: the NMS has backed off to the minimum (protect mode L2) — it reads only the device's CPU now",
				deviceLabel(d))
			o.Facts = protectEvidence(w, protectWarnMinutes)
			o.Facts["level"] = "L2"
		case judge(protected) == verdictFiring:
			o.Severity = SeverityWarning
			o.Summary = fmt.Sprintf("%s: the NMS has backed off from the device (protect mode) for %d minutes",
				deviceLabel(d), protectWarnMinutes)
			o.Facts = protectEvidence(w, protectWarnMinutes)
			o.Facts["level"] = "L1"
		case judge(protected) == verdictClear:
			continue // measured, and not protected throughout
		default:
			out = append(out, hold(d.ID))
			continue
		}
		o.Facts["device"] = deviceLabel(d)
		o.Facts["class"] = string(d.EffectiveClass())
		causes[d.ID].attach(o.Facts)
		out = append(out, o)
	}
	return out, nil
}
