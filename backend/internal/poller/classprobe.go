package poller

import (
	"log"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// classHysteresis is how long a probed class change must hold before it is
// applied (design §4.2). The first probe that disagrees with the stored class
// starts a candidate; the change lands on a probe at least this long after
// it that still agrees, every probe in between agreeing as well. A one-off
// odd print (a VM resized for an hour, a read during an upgrade) never moves
// a device's cadences, and a device does not flap between two plans.
const classHysteresis = 24 * time.Hour

// classCandidate is a pending class change: the class the probes report
// and when they started to.
type classCandidate struct {
	class devclass.Class
	since time.Time
}

// classGate holds the pending class changes. In memory: a restart only
// restarts a candidate's 24 h, the stored class keeps applying meanwhile.
type classGate struct {
	mu      sync.Mutex
	pending map[string]classCandidate
}

func newClassGate() *classGate {
	return &classGate{pending: make(map[string]classCandidate)}
}

// classVerdict is what one probe does to the stored class.
type classVerdict int

const (
	classHold    classVerdict = iota // keep the stored class, write nothing
	classConfirm                     // the probe agrees: refresh the stored class's probe time and facts
	classApply                       // store the probed class
)

// judge decides what a probe that derived probed means for a device stored as
// current (devclass.C0Unknown when never classified) at now. started is set
// when the probe opened a new candidate, for one log line.
//
//   - A device never classified takes the probed class at once.
//   - A probe without usable facts (C0) says nothing: it keeps the stored
//     class and leaves a candidate alone.
//   - A probe that agrees confirms the stored class and drops a candidate.
//   - A disagreeing probe starts a candidate, or — when it agrees with a
//     candidate at least classHysteresis old — applies it.
func (g *classGate) judge(deviceID string, current, probed devclass.Class, now time.Time) (verdict classVerdict, started *classCandidate) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case current == devclass.C0Unknown:
		delete(g.pending, deviceID)
		return classApply, nil
	case probed == devclass.C0Unknown:
		return classHold, nil
	case probed == current:
		delete(g.pending, deviceID)
		return classConfirm, nil
	}
	cand, ok := g.pending[deviceID]
	if ok && cand.class == probed {
		if now.Sub(cand.since) >= classHysteresis {
			delete(g.pending, deviceID)
			return classApply, nil
		}
		return classHold, nil
	}
	cand = classCandidate{class: probed, since: now}
	g.pending[deviceID] = cand
	return classHold, &cand
}

// forget drops the candidates of devices not in keep.
func (g *classGate) forget(keep map[string]bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id := range g.pending {
		if !keep[id] {
			delete(g.pending, id)
		}
	}
}

// snapshot returns what restores deviceID's pending candidate to how it is
// now: a probe whose class did not get stored must not have moved it.
func (g *classGate) snapshot(deviceID string) (restore func()) {
	g.mu.Lock()
	cand, had := g.pending[deviceID]
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if had {
			g.pending[deviceID] = cand
		} else {
			delete(g.pending, deviceID)
		}
	}
}

// probe derives dev's CPU class from the proplisted resource print fields
// and judges it against the stored class through the hysteresis: the class
// the pass stores — the first classification at once, a change only after
// classHysteresis of agreeing probes, an agreeing probe refreshing the stored
// one — or nil when it stores none. cpu-frequency is the current, possibly
// scaled-down frequency, so the facts carry the highest one ever seen.
// restore undoes what the judgement did to the pending candidate, for a
// store that failed.
func (g *classGate) probe(dev edgeproto.DeviceSpec, fields map[string]string, now time.Time) (store *edgeproto.ClassProbe, restore func()) {
	facts := devclass.ParseResourceFacts(fields)
	if dev.CPUMHzMax > facts.CPUFrequencyMHz {
		facts.CPUFrequencyMHz = dev.CPUMHzMax
	}
	probed := devclass.Classify(facts)
	current, ok := devclass.ParseClass(string(dev.Class))
	if !ok {
		current = devclass.C0Unknown
	}
	restore = g.snapshot(dev.ID)
	verdict, started := g.judge(dev.ID, current, probed, now)
	switch verdict {
	case classApply:
		return &edgeproto.ClassProbe{Class: probed, Previous: current, Facts: facts, ProbedAt: now}, restore
	case classConfirm:
		return &edgeproto.ClassProbe{Class: current, Previous: current, Facts: facts, ProbedAt: now}, restore
	}
	if started != nil {
		log.Printf("poller: %s probed as %s (%s); it stays %s unless the probes still say %s in %s",
			dev.Name, probed, facts.Describe(), current, probed, classHysteresis)
	}
	return nil, restore
}
