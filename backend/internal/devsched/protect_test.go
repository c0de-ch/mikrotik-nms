package devsched

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// minute returns t0 plus n minutes.
func minute(n int) time.Time { return t0.Add(time.Duration(n) * time.Minute) }

// samples feeds one sample a minute from minute from, one per value.
func samples(p *protectState, class devclass.Class, from int, cpus ...int) (changed bool) {
	for i, c := range cpus {
		if p.noteSample(class, minute(from+i), c, 0, 0, false) {
			changed = true
		}
	}
	return changed
}

// ---- entering L1 ------------------------------------------------------------

func TestProtectEntersL1OnCPU(t *testing.T) {
	p := newProtectState()
	if samples(p, devclass.C1, 0, 75, 72) {
		t.Fatal("two high samples entered L1")
	}
	if !samples(p, devclass.C1, 2, 90) || p.level != devclass.ProtectShed || !p.since.Equal(minute(2)) {
		t.Fatalf("three samples at or above 70 %% on C1: level %s since %v", p.level, p.since)
	}
	if !strings.Contains(p.reason, "75 %, 72 %, 90 %") {
		t.Fatalf("reason %q does not show the samples", p.reason)
	}
	// C3 judges the total cpu-load at 85 %.
	c3 := newProtectState()
	if samples(c3, devclass.C3, 0, 80, 84, 84) {
		t.Fatal("C3 entered L1 below 85 %")
	}
	if !samples(c3, devclass.C3, 3, 85, 90, 99) {
		t.Fatal("C3 did not enter L1 at 85 % and above")
	}
	// A dip breaks the run.
	dip := newProtectState()
	if samples(dip, devclass.C2, 0, 85, 85, 40, 85, 85) {
		t.Fatal("a dip did not break the run of high samples")
	}
}

func TestProtectEntersL1OnLatency(t *testing.T) {
	p := newProtectState()
	samples(p, devclass.C1, 0, 20)
	// What is normal: ten 100 ms reads at low CPU (the baseline learns them;
	// the C1 cheap floor of 400 ms is what counts).
	for i := 0; i < latencyWindow; i++ {
		p.noteCommand(devclass.C1, "/interface/bridge/port/print", 100*time.Millisecond, false, minute(1))
	}
	// Then 1.3 s each — 3.25× the floor. The median of the last ten goes
	// above 3 once slow reads are the majority: at the sixth.
	for i := 1; i <= 5; i++ {
		if p.noteCommand(devclass.C1, "/interface/bridge/port/print", 1300*time.Millisecond, false, minute(2)) {
			t.Fatalf("entered L1 after %d slow reads in ten", i)
		}
	}
	if !p.noteCommand(devclass.C1, "/interface/bridge/port/print", 1300*time.Millisecond, false, minute(2)) {
		t.Fatal("six slow reads in the last ten did not enter L1")
	}
	if !strings.Contains(p.reason, "their usual time (median of the last 10)") {
		t.Fatalf("reason = %q", p.reason)
	}
	// The counter print is judged against the heavy floor: 1.3 s is normal.
	q := newProtectState()
	for i := 0; i < 2*latencyWindow; i++ {
		if q.noteCommand(devclass.C1, "/interface/print", 1300*time.Millisecond, false, minute(i)) {
			t.Fatal("a 1.3 s counter print on C1 entered L1")
		}
	}
	// A ping only waits: its wall time is no signal.
	w := newProtectState()
	for i := 0; i < 2*latencyWindow; i++ {
		if w.noteCommand(devclass.C3, "/ping", 3*time.Second, false, minute(i)) {
			t.Fatal("pings entered L1")
		}
	}
	if len(w.ratios) != 0 {
		t.Fatalf("pings fed the latency signal: %v", w.ratios)
	}
}

func TestProtectEntersL1OnDeadlinesAndMemory(t *testing.T) {
	p := newProtectState()
	p.noteCommand(devclass.C2, "/interface/print", 0, true, minute(0))
	if p.noteCommand(devclass.C2, "/interface/print", 0, true, minute(6)) {
		t.Fatal("two expiries 6 min apart entered L1")
	}
	if !p.noteCommand(devclass.C2, "/interface/print", 0, true, minute(8)) || !strings.Contains(p.reason, "past their deadline") {
		t.Fatalf("two expiries within 5 min: level %s, reason %q", p.level, p.reason)
	}

	c1 := newProtectState()
	if !c1.noteSample(devclass.C1, minute(0), 10, 6<<20, 0, true) || !strings.Contains(c1.reason, "free memory 6.0 MiB") {
		t.Fatalf("6 MiB free on C1: level %s, reason %q", c1.level, c1.reason)
	}
	c3 := newProtectState()
	if c3.noteSample(devclass.C3, minute(0), 10, 60<<20, 1024<<20, true) {
		t.Fatal("60 MiB of 1 GiB free entered L1")
	}
	if !c3.noteSample(devclass.C3, minute(1), 10, 40<<20, 1024<<20, true) {
		t.Fatal("under 5 % free memory on C3 did not enter L1")
	}
}

// ---- leaving it -------------------------------------------------------------

// L1 is left only after the dwell, five calm samples all taken since it was
// entered, commands back near their usual time and no expiry for 10 min.
func TestProtectLeavesL1WithHysteresis(t *testing.T) {
	p := newProtectState()
	samples(p, devclass.C1, 0, 80, 80, 80) // L1 at minute 2
	if p.level != devclass.ProtectShed {
		t.Fatal("not at L1")
	}
	// Calm from minute 3 on — but the dwell runs to minute 12.
	if samples(p, devclass.C1, 3, 30, 30, 30, 30, 30, 30, 30, 30, 30) {
		t.Fatalf("left L1 before its dwell (level %s)", p.level)
	}
	if !samples(p, devclass.C1, 12, 30) || p.level != devclass.ProtectNone {
		t.Fatalf("calm and past the dwell at minute 12: level %s", p.level)
	}
	if v := p.view(minute(12)); !v.Restoring || v.Restored != 1 {
		t.Fatalf("view right after leaving L1 = %+v, want restoring with the first group back", v)
	}
	if v := p.view(minute(12).Add(devclass.ProtectRestoreStep)); v.Restored != 2 {
		t.Fatalf("one step later: %+v, want two groups back", v)
	}
	if v := p.view(minute(12).Add(time.Duration(devclass.RestoreGroups()) * devclass.ProtectRestoreStep)); v.Restoring {
		t.Fatalf("after every group's step: %+v, want the whole plan back", v)
	}

	// Calm samples from before the episode do not count; nor does a run
	// with one sample at the exit threshold.
	q := newProtectState()
	samples(q, devclass.C1, 0, 30, 30)
	samples(q, devclass.C1, 2, 75, 75, 75) // L1 at minute 4
	if samples(q, devclass.C1, 14, 30, 30, 30, 50) {
		t.Fatal("left L1 with a sample at 50 % among the last five")
	}
	// Slow commands keep it at L1, and so does a recent expiry.
	r := newProtectState()
	samples(r, devclass.C1, 0, 80, 80, 80)
	for i := 0; i < latencyWindow; i++ {
		r.noteCommand(devclass.C1, "/ip/neighbor/print", 800*time.Millisecond, false, minute(3)) // 2× the floor
	}
	if samples(r, devclass.C1, 10, 30, 30, 30, 30, 30) || r.level != devclass.ProtectShed {
		t.Fatal("left L1 while its commands still took twice their usual time")
	}
	s := newProtectState()
	samples(s, devclass.C1, 0, 80, 80, 80)
	s.noteCommand(devclass.C1, "/ip/neighbor/print", 0, true, minute(8))
	if samples(s, devclass.C1, 12, 30, 30, 30, 30, 30) {
		t.Fatal("left L1 within 10 min of an expiry")
	}
	if !samples(s, devclass.C1, 18, 30) {
		t.Fatal("did not leave L1 once 10 min had passed since the expiry")
	}
}

// An episode the CPU did not start (deadline expiries here) is not ended by
// calm samples taken before it: the five calm samples must be its own.
func TestProtectCalmSamplesMustFollowTheEntry(t *testing.T) {
	p := newProtectState()
	samples(p, devclass.C1, 0, 20, 20, 20, 20, 20) // calm, minutes 0–4
	p.noteCommand(devclass.C1, "/ip/neighbor/print", 0, true, minute(5))
	if !p.noteCommand(devclass.C1, "/ip/neighbor/print", 0, true, minute(5).Add(time.Second)) {
		t.Fatal("two expiries did not enter L1")
	}
	// Dwell and the expiry quiet are over at minute 16; one calm sample since
	// the entry is not five.
	if samples(p, devclass.C1, 16, 20) {
		t.Fatal("left L1 on calm samples taken before the episode")
	}
	if !samples(p, devclass.C1, 17, 20, 20, 20, 20) || p.level != devclass.ProtectNone {
		t.Fatalf("five calm samples since the entry: level %s, want L0", p.level)
	}
}

// L1 held 10 min with the CPU at 90 % or more becomes L2; L2 steps down to
// L1 under the same hysteresis, with a fresh dwell there.
func TestProtectL2(t *testing.T) {
	p := newProtectState()
	samples(p, devclass.C1, 0, 95, 95, 95) // L1 at minute 2
	if samples(p, devclass.C1, 3, 95, 95, 95, 95, 95, 95, 95, 95) {
		t.Fatalf("L2 before 10 min at L1 (level %s)", p.level)
	}
	if !samples(p, devclass.C1, 12, 95) || p.level != devclass.ProtectMinimal || !strings.Contains(p.reason, "after 10m0s at L1") {
		t.Fatalf("10 min at L1 at 95 %%: level %s, reason %q", p.level, p.reason)
	}
	// Calm samples every 2 min (the L2 cadence): the fifth comes with the
	// end of the 10 min of dwell at L2.
	for i, m := range []int{14, 16, 18, 20} {
		if p.noteSample(devclass.C1, minute(m), 20, 0, 0, false) {
			t.Fatalf("left L2 at sample %d, before five calm samples and its dwell", i+1)
		}
	}
	if !p.noteSample(devclass.C1, minute(22), 20, 0, 0, false) || p.level != devclass.ProtectShed || !p.since.Equal(minute(22)) {
		t.Fatalf("calm for 10 min at L2: level %s since %v, want L1 since minute 22", p.level, p.since)
	}
}

// A baseline learns what is normal: at L0 with the last sample under 50 %,
// never at L1 or on a busy device.
func TestProtectBaselineLearning(t *testing.T) {
	p := newProtectState()
	p.noteCommand(devclass.C3, "/ip/neighbor/print", 100*time.Millisecond, false, minute(0))
	if _, ok := p.baselines["/ip/neighbor/print"]; ok {
		t.Fatal("learned without any CPU sample")
	}
	samples(p, devclass.C3, 1, 20)
	p.noteCommand(devclass.C3, "/ip/neighbor/print", 100*time.Millisecond, false, minute(2))
	p.noteCommand(devclass.C3, "/ip/neighbor/print", 300*time.Millisecond, false, minute(2))
	if got, want := p.baselines["/ip/neighbor/print"], time.Duration(0.95*100e6+0.05*300e6); got != want {
		t.Fatalf("baseline = %v, want %v", got, want)
	}
	if b := p.baseline(devclass.C3, "/ip/neighbor/print"); b != 150*time.Millisecond {
		t.Fatalf("baseline below the floor counts as %v, want the 150 ms floor", b)
	}
	samples(p, devclass.C3, 3, 60)
	p.noteCommand(devclass.C3, "/ip/neighbor/print", time.Second, false, minute(4))
	if got := p.baselines["/ip/neighbor/print"]; got != time.Duration(0.95*100e6+0.05*300e6) {
		t.Fatalf("learned at 60 %% CPU: %v", got)
	}
}

// ---- the scheduler ----------------------------------------------------------

type timeoutRunner struct{}

func (timeoutRunner) Run(command string, _ ...string) (*routeros.Reply, error) {
	return nil, &routeros.TimeoutError{Command: command, After: 15 * time.Second}
}

// At L2 only the CPU sample, the inventory passes and interactive work reach
// the device; at L1 the live streams do not. A read queued before the level
// changed is dropped too. Every change goes to the hook.
func TestSchedulerEnforcesProtectLevels(t *testing.T) {
	clock := &fakeClock{now: t0}
	// C3: its budget lets every read below through at once (the fake clock
	// stands still), so what refuses one is protect mode alone.
	s := New(classes(map[string]devclass.Class{"sw": devclass.C3}), clock)
	var mu sync.Mutex
	var seen []string
	s.OnTransition(func(id string, from, to devclass.Protect, at time.Time) {
		mu.Lock()
		seen = append(seen, id+" "+from.Level.String()+"→"+to.Level.String())
		mu.Unlock()
	})
	run := &recordingRunner{}
	ctx := context.Background()
	link := func(p Priority) routeros.Runner { return s.Exec(fixedExec{run: run}, p).Device(ctx, "sw") }

	for i, c := range []int{90, 90, 90} {
		s.NoteSample("sw", t0.Add(time.Duration(i)*time.Minute), c, 0, 0, false)
	}
	if got := s.Protect("sw"); got.Level != devclass.ProtectShed {
		t.Fatalf("level after three samples at 90 %% = %s", got.Level)
	}
	if _, err := link(Live).Run("/interface/monitor-traffic"); !IsProtected(err) {
		t.Fatalf("a live sample at L1: %v, want ProtectedError", err)
	}
	if _, err := link(Counters).Run("/interface/print"); err != nil {
		t.Fatalf("Tier 0 at L1: %v", err)
	}
	// Interactive: two a minute at L1.
	for i := 0; i < 2; i++ {
		if _, err := link(Interactive).Run("/ip/address/print"); err != nil {
			t.Fatalf("interactive %d at L1: %v", i+1, err)
		}
	}
	if _, err := link(Interactive).Run("/ip/address/print"); !IsBusy(err) {
		t.Fatalf("a third interactive command within the minute at L1: %v, want BusyError", err)
	}

	s.mu.Lock()
	s.devs["sw"].protect.level = devclass.ProtectMinimal
	s.mu.Unlock()
	for _, p := range []Priority{Counters, L2State, Live} {
		if _, err := link(p).Run("/x"); !IsProtected(err) {
			t.Fatalf("%s at L2: %v, want ProtectedError", p, err)
		}
	}
	for _, p := range []Priority{Heartbeat, Inventory} {
		if _, err := link(p).Run("/x"); err != nil {
			t.Fatalf("%s at L2: %v", p, err)
		}
	}
	if snap, _ := s.Snapshot("sw"); snap.Stats.Protected != 4 || snap.Protect.Level != devclass.ProtectMinimal {
		t.Fatalf("snapshot = %+v", snap)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] != "sw L0→L1" {
		t.Fatalf("transitions = %v", seen)
	}
}

// A read queued while the device was still allowed it is dropped once a
// level that refuses it is reached, never sent.
func TestQueuedReadDroppedWhenLevelChanges(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(classes(map[string]devclass.Class{"sw": devclass.C1}), clock)
	run := &recordingRunner{rows: 300} // debt: the next read waits for the budget
	ctx := context.Background()
	if _, err := s.Exec(fixedExec{run: run}, Counters).Device(ctx, "sw").Run("/interface/print"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.Exec(fixedExec{run: run}, L2State).Device(ctx, "sw").Run("/ip/neighbor/print")
		done <- err
	}()
	eventually(t, "the read to queue", func() bool { snap, _ := s.Snapshot("sw"); return snap.Queued == 1 })
	s.mu.Lock()
	s.devs["sw"].protect.level = devclass.ProtectMinimal
	s.mu.Unlock()
	clock.advance(time.Hour)
	select {
	case err := <-done:
		if !IsProtected(err) {
			t.Fatalf("queued read after L2: %v, want ProtectedError", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the queued read was neither run nor dropped")
	}
	if got := run.commands(); len(got) != 1 {
		t.Fatalf("sent %v, want only the first read", got)
	}
}

// Commands that run past their deadline count towards L1; one that only
// waited for its session does not.
func TestSchedulerFeedsExpiries(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(classes(map[string]devclass.Class{"sw": devclass.C3}), clock)
	ctx := context.Background()
	queued := runnerFunc(func(command string) (*routeros.Reply, error) {
		return nil, &routeros.TimeoutError{Command: command, After: 10 * time.Second, Queued: true}
	})
	for i := 0; i < 3; i++ {
		_, _ = s.Exec(fixedExec{run: queued}, L2State).Device(ctx, "sw").Run("/ip/neighbor/print")
	}
	if s.Protect("sw").Level != devclass.ProtectNone {
		t.Fatal("commands that only waited for the session entered L1")
	}
	for i := 0; i < 2; i++ {
		_, err := s.Exec(fixedExec{run: timeoutRunner{}}, L2State).Device(ctx, "sw").Run("/ip/neighbor/print")
		var te *routeros.TimeoutError
		if !errors.As(err, &te) {
			t.Fatalf("the timeout did not reach the caller: %v", err)
		}
	}
	if got := s.Protect("sw"); got.Level != devclass.ProtectShed || !strings.Contains(got.Reason, "past their deadline") {
		t.Fatalf("two expiries: %+v, want L1", got)
	}
}

type runnerFunc func(command string) (*routeros.Reply, error)

func (f runnerFunc) Run(command string, _ ...string) (*routeros.Reply, error) { return f(command) }

// What answers ClassOf asks the scheduler back (the device list builds each
// device's spec with its protect state), and so may the transition hook: the
// scheduler asks neither under its own lock.
func TestClassOfAndHookMayAskTheSchedulerBack(t *testing.T) {
	clock := &fakeClock{now: t0}
	var s *Scheduler
	s = New(func(id string) devclass.Class {
		_ = s.Protect(id) // as dbConfig.Devices → deviceSpec does
		return devclass.C3
	}, clock)
	var levels []devclass.ProtectLevel
	s.OnTransition(func(id string, _, to devclass.Protect, _ time.Time) {
		levels = append(levels, s.Protect(id).Level, to.Level)
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := s.Exec(fixedExec{run: &recordingRunner{}}, Counters).Device(context.Background(), "r").Run("/x"); err != nil {
			t.Error(err)
		}
		for i := 0; i < 3; i++ {
			s.NoteSample("r", minute(i), 95, 0, 0, false)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: the scheduler asked ClassOf or the hook under its lock")
	}
	if len(levels) != 2 || levels[0] != devclass.ProtectShed || levels[1] != devclass.ProtectShed {
		t.Fatalf("hook saw %v, want the scheduler at L1 and the change to L1", levels)
	}
}
