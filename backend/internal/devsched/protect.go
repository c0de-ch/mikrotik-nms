package devsched

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// Protect mode (design 4.5): the scheduler backs off from a device that is
// struggling — its CPU high in the quiet-window samples, its commands slow
// against what they usually take, its commands running past their deadlines,
// or its memory nearly gone. At L1 the device's cadence stretches and the
// reads that can wait stop (devclass.Protect); at L2 only the liveness check
// and the CPU sample are left. A level is left only with hysteresis and after
// a minimum dwell, and the tiers then get their cadence back one group at a
// time.
//
// This file is the state machine. It is pure: every input carries its time,
// and the scheduler feeds it what its worker saw and what the CPU sampler
// reported.

// Thresholds per class (design 4.5). The C3 CPU threshold is on the total
// cpu-load: single-core forwarding saturation on a 4-core router is not API
// work.
var (
	protectEnterCPU = map[devclass.Class]int{devclass.C1: 70, devclass.C2: 80, devclass.C3: 85}
	protectExitCPU  = map[devclass.Class]int{devclass.C1: 50, devclass.C2: 60, devclass.C3: 65}
	// Latency floors: no baseline a key learns counts below them, so a read
	// that is usually very fast is not "3× slow" at a few milliseconds more.
	cheapFloor = map[devclass.Class]time.Duration{devclass.C1: 400 * time.Millisecond, devclass.C2: 250 * time.Millisecond, devclass.C3: 150 * time.Millisecond}
	heavyFloor = map[devclass.Class]time.Duration{devclass.C1: 1500 * time.Millisecond, devclass.C2: 600 * time.Millisecond, devclass.C3: 300 * time.Millisecond}
)

const (
	protectEnterSamples = 3  // consecutive samples at or above the enter threshold
	protectExitSamples  = 5  // consecutive samples below the exit threshold, all since the level was entered
	protectL2CPU        = 90 // L1 held protectDwell with the last protectEnterSamples samples at or above it: L2
	// The latency signal: the median, over the last latencyWindow commands,
	// of each one's wall time over its key's baseline.
	latencyWindow    = 10
	latencyEnter     = 3.0
	latencyExit      = 1.5
	baselineAlpha    = 0.05
	baselineLearnCPU = 50 // a baseline learns only at L0 with the last sample below this
	// Deadline expiries: protectExpiries within protectExpiryWindow enter
	// L1; none for protectExpiryQuiet is needed to leave.
	protectExpiries     = 2
	protectExpiryWindow = 5 * time.Minute
	protectExpiryQuiet  = 10 * time.Minute
	// Memory: free below 5 % of total, or below 8 MiB on C1.
	protectMemShare = 0.05
	protectMemC1    = 8 << 20
	// protectDwell is the least time at a level before it is left (and
	// before L1 becomes L2).
	protectDwell = 10 * time.Minute
	// interactiveAtL1 is how many interactive commands a minute L1 lets
	// through.
	interactiveAtL1 = 2
)

// cpuSample is one quiet-window CPU sample.
type cpuSample struct {
	at  time.Time
	cpu int
}

// protectState is one device's protect state machine.
type protectState struct {
	level  devclass.ProtectLevel
	since  time.Time
	reason string
	// exitAt is when the device last left L1 for L0: its tiers get their
	// cadence back group by group from then (zero: not restoring).
	exitAt time.Time

	samples []cpuSample // the last protectExitSamples, oldest first
	// free and total memory of the last sample that had them.
	freeMem, totalMem int64
	hasMem            bool

	baselines map[string]time.Duration // per command, the learned EWMA
	ratios    []float64                // the last latencyWindow latency ratios
	expiries  []time.Time              // deadline expiries within protectExpiryQuiet
	// interactive are the starts of interactive commands in the last minute
	// (L1's limit).
	interactive []time.Time
}

func newProtectState() *protectState {
	return &protectState{baselines: make(map[string]time.Duration)}
}

// view is the state as the schedule applies it at now.
func (p *protectState) view(now time.Time) devclass.Protect {
	v := devclass.Protect{Level: p.level, Since: p.since, Reason: p.reason}
	if p.level == devclass.ProtectNone && !p.exitAt.IsZero() {
		restored := 1 + int(now.Sub(p.exitAt)/devclass.ProtectRestoreStep)
		if now.Before(p.exitAt) {
			restored = 1
		}
		if restored < devclass.RestoreGroups() {
			v.Restoring, v.Restored = true, restored
		}
	}
	return v
}

// baseline is command's baseline on class: the learned EWMA, never below the
// class floor.
func (p *protectState) baseline(class devclass.Class, command string) time.Duration {
	floor := cheapFloor[class.Budgeted()]
	if routeros.IsHeavyRead(command) {
		floor = heavyFloor[class.Budgeted()]
	}
	return max(p.baselines[command], floor)
}

// noteCommand records a scheduled command that ran for wall and ended at
// end; expired: it ran past its deadline. It reports a level change.
func (p *protectState) noteCommand(class devclass.Class, command string, wall time.Duration, expired bool, end time.Time) bool {
	if expired {
		p.expiries = append(p.expiries, end)
		return p.evaluate(class, end)
	}
	if waitingCommand(command) || wall < 0 {
		return false
	}
	ratio := float64(wall) / float64(p.baseline(class, command))
	p.ratios = append(p.ratios, ratio)
	if len(p.ratios) > latencyWindow {
		p.ratios = p.ratios[len(p.ratios)-latencyWindow:]
	}
	// A baseline learns what is normal: only while the device is neither
	// protected nor busy.
	if p.level == devclass.ProtectNone && len(p.samples) > 0 && p.samples[len(p.samples)-1].cpu < baselineLearnCPU {
		if b, ok := p.baselines[command]; ok {
			p.baselines[command] = time.Duration((1-baselineAlpha)*float64(b) + baselineAlpha*float64(wall))
		} else {
			p.baselines[command] = wall
		}
	}
	return p.evaluate(class, end)
}

// noteSample records a quiet-window CPU sample taken at at; hasMem: free and
// total memory are known (total 0: only free is). It reports a level change.
func (p *protectState) noteSample(class devclass.Class, at time.Time, cpu int, free, total int64, hasMem bool) bool {
	p.samples = append(p.samples, cpuSample{at: at, cpu: cpu})
	if len(p.samples) > protectExitSamples {
		p.samples = p.samples[len(p.samples)-protectExitSamples:]
	}
	if hasMem {
		p.freeMem, p.totalMem, p.hasMem = free, total, true
	}
	return p.evaluate(class, at)
}

// medianRatio is the median of the last latency ratios; ok is false without
// any.
func (p *protectState) medianRatio() (float64, bool) {
	if len(p.ratios) == 0 {
		return 0, false
	}
	r := append([]float64(nil), p.ratios...)
	sort.Float64s(r)
	n := len(r)
	if n%2 == 1 {
		return r[n/2], true
	}
	return (r[n/2-1] + r[n/2]) / 2, true
}

// expiriesAfter counts the deadline expiries after t, and forgets those older
// than protectExpiryQuiet before now.
func (p *protectState) expiriesAfter(t, now time.Time) int {
	keep := p.expiries[:0]
	n := 0
	for _, e := range p.expiries {
		if now.Sub(e) <= protectExpiryQuiet {
			keep = append(keep, e)
		}
		if e.After(t) {
			n++
		}
	}
	p.expiries = keep
	return n
}

// lastSamplesAtLeast reports the last n samples, all at or above cpu (and
// their values).
func (p *protectState) lastSamplesAtLeast(n, cpu int) ([]int, bool) {
	if len(p.samples) < n {
		return nil, false
	}
	var vals []int
	for _, s := range p.samples[len(p.samples)-n:] {
		if s.cpu < cpu {
			return nil, false
		}
		vals = append(vals, s.cpu)
	}
	return vals, true
}

// memoryLow reports the last sample's memory below the class's limit, and
// says how much there was.
func (p *protectState) memoryLow(class devclass.Class) (string, bool) {
	if !p.hasMem {
		return "", false
	}
	low := class.Budgeted() == devclass.C1 && p.freeMem < protectMemC1
	if p.totalMem > 0 && float64(p.freeMem) < protectMemShare*float64(p.totalMem) {
		low = true
	}
	if !low {
		return "", false
	}
	if p.totalMem > 0 {
		return fmt.Sprintf("free memory %.1f MiB of %.0f MiB", mib(p.freeMem), mib(p.totalMem)), true
	}
	return fmt.Sprintf("free memory %.1f MiB", mib(p.freeMem)), true
}

func mib(b int64) float64 { return float64(b) / (1 << 20) }

// enterReason is why the device should enter L1 at now, "" when nothing
// says so.
func (p *protectState) enterReason(class devclass.Class, now time.Time) string {
	c := class.Budgeted()
	if vals, ok := p.lastSamplesAtLeast(protectEnterSamples, protectEnterCPU[c]); ok {
		return fmt.Sprintf("CPU at or above %d %% in %d samples in a row (%s)", protectEnterCPU[c], protectEnterSamples, percents(vals))
	}
	if len(p.ratios) >= latencyWindow {
		if m, _ := p.medianRatio(); m > latencyEnter {
			return fmt.Sprintf("commands took %.1f× their usual time (median of the last %d)", m, latencyWindow)
		}
	}
	if n := p.expiriesAfter(now.Add(-protectExpiryWindow), now); n >= protectExpiries {
		return fmt.Sprintf("%d commands ran past their deadline within %s", n, protectExpiryWindow)
	}
	if what, low := p.memoryLow(c); low {
		return what
	}
	return ""
}

// calm reports whether the device may leave its level at now: the dwell is
// over, the last protectExitSamples samples — all taken since it entered — are
// below the exit threshold, its commands are back near their usual time, no
// deadline expired for protectExpiryQuiet, and its memory is not low.
func (p *protectState) calm(class devclass.Class, now time.Time) bool {
	c := class.Budgeted()
	if now.Sub(p.since) < protectDwell || len(p.samples) < protectExitSamples {
		return false
	}
	for _, s := range p.samples[len(p.samples)-protectExitSamples:] {
		if s.at.Before(p.since) || s.cpu >= protectExitCPU[c] {
			return false
		}
	}
	if m, ok := p.medianRatio(); ok && m >= latencyExit {
		return false
	}
	if p.expiriesAfter(now.Add(-protectExpiryQuiet), now) > 0 {
		return false
	}
	if _, low := p.memoryLow(c); low {
		return false
	}
	return true
}

// evaluate moves the level as the inputs say at now, and reports a change.
func (p *protectState) evaluate(class devclass.Class, now time.Time) bool {
	switch p.level {
	case devclass.ProtectNone:
		if why := p.enterReason(class, now); why != "" {
			p.level, p.since, p.reason, p.exitAt = devclass.ProtectShed, now, why, time.Time{}
			return true
		}
	case devclass.ProtectShed:
		if now.Sub(p.since) >= protectDwell {
			if vals, ok := p.lastSamplesAtLeast(protectEnterSamples, protectL2CPU); ok {
				p.level, p.since = devclass.ProtectMinimal, now
				p.reason = fmt.Sprintf("still at or above %d %% CPU after %s at L1 (%s)", protectL2CPU, protectDwell, percents(vals))
				return true
			}
			if n := p.expiriesAfter(now.Add(-protectExpiryWindow), now); n >= protectExpiries {
				p.level, p.since = devclass.ProtectMinimal, now
				p.reason = fmt.Sprintf("commands still ran past their deadline after %s at L1 (%d within %s)", protectDwell, n, protectExpiryWindow)
				return true
			}
		}
		if p.calm(class, now) {
			p.level, p.since, p.reason, p.exitAt = devclass.ProtectNone, time.Time{}, "", now
			return true
		}
	case devclass.ProtectMinimal:
		if p.calm(class, now) {
			p.level, p.since, p.reason = devclass.ProtectShed, now, "back from L2: the device has been calm for "+protectDwell.String()
			return true
		}
	}
	return false
}

// allowInteractive reports whether L1 lets one more interactive command start
// at now, and otherwise when one may.
func (p *protectState) allowInteractive(now time.Time) (bool, time.Duration) {
	keep := p.interactive[:0]
	for _, t := range p.interactive {
		if now.Sub(t) < time.Minute {
			keep = append(keep, t)
		}
	}
	p.interactive = keep
	if len(keep) < interactiveAtL1 {
		return true, 0
	}
	return false, time.Minute - now.Sub(keep[0])
}

func percents(vals []int) string {
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = fmt.Sprintf("%d %%", v)
	}
	return strings.Join(parts, ", ")
}
