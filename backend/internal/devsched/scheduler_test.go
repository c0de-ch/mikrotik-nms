package devsched

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// t0 is far ahead of the wall clock, so that a context deadline on the fake
// clock's time line never expires on its own.
var t0 = time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)

// ---- the budget arithmetic ------------------------------------------------

// A C1 device's scheduled reads leave 30 % of its six-command burst free:
// four start at once, the fifth when the bucket has refilled above the floor;
// interactive work may use the rest.
func TestScheduledReadsKeepTheHeadroom(t *testing.T) {
	b := NewBuckets(devclass.C1, t0)
	for i := 0; i < 4; i++ {
		if w := b.Wait(L2State, t0); w != 0 {
			t.Fatalf("read %d: wait %v, want none", i+1, w)
		}
		b.Start(t0)
		b.Done("/interface/bridge/port/print", 0, t0, t0)
	}
	// 2 commands left, a scheduled read needs 1 + 1.8: 0.8 more at 0.2/s.
	if w := b.Wait(L2State, t0); w != 4*time.Second {
		t.Fatalf("fifth scheduled read: wait %v, want 4s", w)
	}
	if w := b.Wait(Interactive, t0); w != 0 {
		t.Fatalf("interactive with 2 commands left: wait %v, want none", w)
	}
	if w := b.Wait(Live, t0); w != 0 {
		t.Fatalf("live with 2 commands left: wait %v, want none", w)
	}
	if w := b.Wait(L2State, t0.Add(4*time.Second)); w != 0 {
		t.Fatalf("after 4 s: wait %v, want none", w)
	}
}

// A reply's modelled cost and rows go into debt; nothing scheduled starts
// until the debt is repaid at the class's rate.
func TestCostAndRowsDebt(t *testing.T) {
	b := NewBuckets(devclass.C1, t0)
	// C1: 1.0 cost-s held, refilled at 2/60 per s. A 300-row print costs
	// 0.05 + 2.7 = 2.75 s: 1.75 s of debt = 52.5 s to repay.
	b.Start(t0)
	b.Done("/interface/print", 300, t0, t0)
	got := b.Wait(Counters, t0)
	if want := secondsCeil(1.75 / (2.0 / 60)); got != want {
		t.Fatalf("wait after a 300-row print = %v, want %v", got, want)
	}
	if w := b.Wait(Counters, t0.Add(got)); w != 0 {
		t.Fatalf("after the debt is repaid: wait %v", w)
	}
	// Rows: C1 holds 750; 1,000 rows = 250 in debt at 25/s = 10 s.
	b2 := NewBuckets(devclass.C1, t0)
	b2.Done("/log/print", 1000, t0, t0)
	b2.cost = b2.capCost() // only the rows matter here
	if w := b2.Wait(L2State, t0); w != 10*time.Second {
		t.Fatalf("wait after 1,000 rows = %v, want 10s", w)
	}
}

// C1 pacing: after a command slower than half a second the next scheduled
// read waits twice its wall time after its end; interactive work does not,
// and the faster classes are not paced.
func TestC1Pacing(t *testing.T) {
	b := NewBuckets(devclass.C1, t0)
	end := t0.Add(1500 * time.Millisecond)
	b.Start(t0)
	b.Done("/interface/print", 10, t0, end)
	if w := b.Wait(Counters, end); w != 3*time.Second {
		t.Fatalf("scheduled after a 1.5 s command: wait %v, want 3s", w)
	}
	if w := b.Wait(Interactive, end); w != 0 {
		t.Fatalf("interactive after a 1.5 s command: wait %v, want none", w)
	}
	c3 := NewBuckets(devclass.C3, t0)
	c3.Start(t0)
	c3.Done("/interface/print", 10, t0, end)
	if w := c3.Wait(Counters, end); w != 0 {
		t.Fatalf("C3 after a 1.5 s command: wait %v, want none", w)
	}
}

func TestCostModel(t *testing.T) {
	for _, c := range []struct {
		class   devclass.Class
		command string
		rows    int
		want    float64
	}{
		{devclass.C1, "/interface/print", 74, 0.716}, // switch001's counter print: 0.5–0.9 CPU-s measured
		{devclass.C0Unknown, "/interface/print", 74, 0.716},
		{devclass.C2, "/interface/print", 26, 0.134},
		{devclass.C3, "/interface/print", 10, 0.02},
		{devclass.C1, "/ping", 5, 0.075}, // waiting commands: fixed, whatever the class
		{devclass.C3, "/tool/traceroute", 0, 0.05},
		{devclass.C1, "/interface/monitor-traffic", 1, 0.055},
		{devclass.C1, "/interface/monitor", 0, 0.05}, // not monitor-traffic: an ordinary read
	} {
		if got := Cost(c.class, c.command, c.rows); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("Cost(%s, %s, %d) = %.4f, want %.4f", c.class, c.command, c.rows, got, c.want)
		}
	}
}

// A class change keeps the balances within the new capacities.
func TestSetClassKeepsBalancesWithinCapacity(t *testing.T) {
	b := NewBuckets(devclass.C3, t0)
	b.SetClass(devclass.C1, t0)
	if bal := b.Balances(t0); bal.Commands != 6 || bal.CostSec != 1 || bal.Rows != 750 {
		t.Fatalf("C3 → C1 balances = %+v, want 6 / 1 / 750", bal)
	}
	if b.Class() != devclass.C1 {
		t.Fatalf("class = %s", b.Class())
	}
}

// ---- the worker -----------------------------------------------------------

// fakeClock is a clock tests advance by hand.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []fakeTimer
}

type fakeTimer struct {
	at time.Time
	ch chan time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.timers = append(c.timers, fakeTimer{at: c.now.Add(d), ch: ch})
	return ch
}

// advance moves the clock and fires the timers that are due.
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	keep := c.timers[:0]
	for _, tm := range c.timers {
		if !tm.at.After(c.now) {
			tm.ch <- c.now
		} else {
			keep = append(keep, tm)
		}
	}
	c.timers = keep
	c.mu.Unlock()
}

// waitingUntil reports a pending timer due at at.
func (c *fakeClock) waitingUntil(at time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, tm := range c.timers {
		if tm.at.Equal(at) {
			return true
		}
	}
	return false
}

// recordingRunner answers every command, records the order, and can be held
// to check that commands never overlap.
type recordingRunner struct {
	mu      sync.Mutex
	got     []string
	rows    int
	inside  int
	overlap bool
	gate    chan struct{} // nil: answer at once
}

func (r *recordingRunner) Run(command string, args ...string) (*routeros.Reply, error) {
	r.mu.Lock()
	r.inside++
	if r.inside > 1 {
		r.overlap = true
	}
	r.got = append(r.got, command)
	gate := r.gate
	r.mu.Unlock()
	if gate != nil {
		<-gate
	}
	r.mu.Lock()
	r.inside--
	r.mu.Unlock()
	reply := &routeros.Reply{}
	for i := 0; i < r.rows; i++ {
		reply.Re = append(reply.Re, nil)
	}
	return reply, nil
}

func (r *recordingRunner) commands() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.got...)
}

type fixedExec struct{ run routeros.Runner }

func (e fixedExec) Device(context.Context, string) routeros.Runner { return e.run }

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// runWithin runs one command and fails the test, instead of hanging it, when
// no answer comes within a few seconds of real time.
func runWithin(t *testing.T, link routeros.Runner, command string) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := link.Run(command); done <- err }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s got no answer: it was queued, not answered at once", command)
		return nil
	}
}

func classes(m map[string]devclass.Class) ClassOf {
	return func(id string) devclass.Class { return m[id] }
}

// A device's commands run one at a time, the highest priority first: a CPU
// sample queued behind an audit read overtakes it.
func TestWorkerRunsOneAtATimeHighestPriorityFirst(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(classes(map[string]devclass.Class{"sw": devclass.C3}), clock)
	run := &recordingRunner{gate: make(chan struct{})}
	exec := fixedExec{run: run}
	ctx := context.Background()

	var wg sync.WaitGroup
	start := func(p Priority, cmd string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Exec(exec, p).Device(ctx, "sw").Run(cmd); err != nil {
				t.Errorf("%s: %v", cmd, err)
			}
		}()
	}
	start(L2State, "/first")
	eventually(t, "the first command to run", func() bool { return len(run.commands()) == 1 })
	start(Inventory, "/audit")
	eventually(t, "the audit read to queue", func() bool { snap, _ := s.Snapshot("sw"); return snap.Queued == 1 })
	start(Heartbeat, "/system/resource/print")
	eventually(t, "the sample to queue", func() bool { snap, _ := s.Snapshot("sw"); return snap.Queued == 2 })
	close(run.gate)
	wg.Wait()
	if got := run.commands(); len(got) != 3 || got[1] != "/system/resource/print" || got[2] != "/audit" {
		t.Fatalf("order = %v, want the sample before the audit read", got)
	}
	if run.overlap {
		t.Fatal("two commands of one device ran at once")
	}
}

// A scheduled read waits for the budget, then runs; the wait is counted.
func TestScheduledReadWaitsForTheBudget(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(classes(map[string]devclass.Class{"sw": devclass.C1}), clock)
	run := &recordingRunner{}
	link := s.Exec(fixedExec{run: run}, Counters).Device(context.Background(), "sw")
	for i := 0; i < 4; i++ {
		if _, err := link.Run("/interface/print"); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { _, err := link.Run("/interface/print"); done <- err }()
	eventually(t, "the worker to wait 4 s for the budget", func() bool { return clock.waitingUntil(t0.Add(4 * time.Second)) })
	if n := len(run.commands()); n != 4 {
		t.Fatalf("%d commands sent before the budget allowed the fifth", n)
	}
	clock.advance(4 * time.Second)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	snap, _ := s.Snapshot("sw")
	if snap.Stats.Commands != 5 || snap.Stats.Delayed != 1 || snap.Stats.Waited != 4*time.Second {
		t.Fatalf("stats = %+v, want 5 commands, 1 delayed by 4s", snap.Stats)
	}
}

// Interactive work the budget has no room for is refused at once — nothing
// is sent, nothing queues — with when to retry.
func TestInteractiveBeyondBudgetIsRefused(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(classes(map[string]devclass.Class{"sw": devclass.C1}), clock)
	run := &recordingRunner{}
	link := s.Exec(fixedExec{run: run}, Interactive).Device(context.Background(), "sw")
	for i := 0; i < 6; i++ {
		if _, err := link.Run("/ip/address/print"); err != nil {
			t.Fatalf("command %d: %v", i+1, err)
		}
	}
	err := runWithin(t, link, "/ip/address/print")
	var busy *BusyError
	if !errors.As(err, &busy) || busy.RetryAfter != 5*time.Second || !IsBusy(err) {
		t.Fatalf("seventh interactive command: %v, want a BusyError retrying after 5s", err)
	}
	if n := len(run.commands()); n != 6 {
		t.Fatalf("%d commands sent, want 6", n)
	}
	if snap, _ := s.Snapshot("sw"); snap.Queued != 0 || snap.Stats.Busy != 1 {
		t.Fatalf("snapshot = %+v", snap)
	}
}

// A request that cannot start before its deadline is dropped, never run late.
func TestStaleRequestIsDropped(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(classes(map[string]devclass.Class{"sw": devclass.C1}), clock)
	run := &recordingRunner{rows: 300} // 1.75 cost-s of debt: 52.5 s to repay
	if _, err := s.Exec(fixedExec{run: run}, Counters).Device(context.Background(), "sw").Run("/interface/print"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithDeadline(context.Background(), t0.Add(20*time.Second)) // on the fake clock's time line
	defer cancel()
	err := runWithin(t, s.Exec(fixedExec{run: run}, Counters).Device(ctx, "sw"), "/interface/print")
	if !errors.Is(err, ErrStale) {
		t.Fatalf("a read that cannot start in time: %v, want ErrStale", err)
	}
	if n := len(run.commands()); n != 1 {
		t.Fatalf("%d commands sent, want only the first", n)
	}
}

// A turn that ends while its read is queued takes the read out of the queue.
func TestCancelledTurnLeavesTheQueue(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(classes(map[string]devclass.Class{"sw": devclass.C1}), clock)
	run := &recordingRunner{rows: 300}
	if _, err := s.Exec(fixedExec{run: run}, Counters).Device(context.Background(), "sw").Run("/interface/print"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.Exec(fixedExec{run: run}, Counters).Device(ctx, "sw").Run("/interface/print")
		done <- err
	}()
	eventually(t, "the read to queue", func() bool { snap, _ := s.Snapshot("sw"); return snap.Queued == 1 })
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled turn: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled turn's read stayed queued")
	}
	if snap, _ := s.Snapshot("sw"); snap.Queued != 0 {
		t.Fatalf("queued after cancel = %d", snap.Queued)
	}
	clock.advance(time.Minute)
	if n := len(run.commands()); n != 1 {
		t.Fatalf("%d commands sent, want the withdrawn one never sent", n)
	}
}

// No session: the scheduled link is nil too, and nothing queues.
func TestNoSessionNoLink(t *testing.T) {
	s := New(nil, &fakeClock{now: t0})
	if link := s.Exec(fixedExec{}, Counters).Device(context.Background(), "sw"); link != nil {
		t.Fatalf("link without a session = %v", link)
	}
	if _, ok := s.Snapshot("sw"); ok {
		t.Fatal("a device without a session got scheduler state")
	}
}

// The budget follows the device's class as ClassOf reports it.
func TestBudgetFollowsTheClass(t *testing.T) {
	clock := &fakeClock{now: t0}
	cls := map[string]devclass.Class{"r": devclass.C3}
	var mu sync.Mutex
	s := New(func(id string) devclass.Class { mu.Lock(); defer mu.Unlock(); return cls[id] }, clock)
	run := &recordingRunner{}
	link := s.Exec(fixedExec{run: run}, Interactive).Device(context.Background(), "r")
	if _, err := link.Run("/x"); err != nil {
		t.Fatal(err)
	}
	if snap, _ := s.Snapshot("r"); snap.Class != devclass.C3 || snap.Balances.Commands != 29 {
		t.Fatalf("C3 snapshot = %+v", snap)
	}
	mu.Lock()
	cls["r"] = devclass.C1 // put on the light profile
	mu.Unlock()
	if _, err := link.Run("/x"); err != nil {
		t.Fatal(err)
	}
	if snap, _ := s.Snapshot("r"); snap.Class != devclass.C1 || snap.Balances.Commands != 5 {
		t.Fatalf("after the change to C1: %+v", snap)
	}
}

// ---- what production showed (the first day with the scheduler on) ---------

// planned is one scheduled read of a device's plan as production sends it:
// when its loop sends it (since the start), what comes back and how long the
// device takes to answer.
type planned struct {
	at      time.Duration
	prio    Priority
	command string
	rows    int
	wall    time.Duration
}

// replayPlan sends reads through class's buckets one at a time, as the worker
// does, and returns the longest each priority waited for the budget.
func replayPlan(class devclass.Class, reads []planned) map[Priority]time.Duration {
	sorted := append([]planned(nil), reads...)
	for i := 1; i < len(sorted); i++ { // by time, then priority
		for j := i; j > 0 && (sorted[j].at < sorted[j-1].at || (sorted[j].at == sorted[j-1].at && sorted[j].prio < sorted[j-1].prio)); j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	b := NewBuckets(class, t0)
	free := t0
	longest := map[Priority]time.Duration{}
	for _, r := range sorted {
		sent := t0.Add(r.at)
		start := sent
		if free.After(start) {
			start = free
		}
		start = start.Add(b.Wait(r.prio, start))
		b.Start(start)
		end := start.Add(r.wall)
		b.Done(r.command, r.rows, start, end)
		free = end
		if w := start.Sub(sent); w > longest[r.prio] {
			longest[r.prio] = w
		}
	}
	return longest
}

// every repeats a read from first on, each period, for an hour.
func every(first, period time.Duration, r planned) []planned {
	var out []planned
	for at := first; at < time.Hour; at += period {
		r.at = at
		out = append(out, r)
	}
	return out
}

// A C1 core switch with the tables production has (2026-12-03, switch001: a
// 73-row counter print in 0.38 s, a 402-row bridge host table in 0.43 s, a
// five-minute group of bridge, neighbor and ethernet reads of some 480 rows
// in 1.2 s): its big table reads cost the device what they took, not rows ×
// the counter print's per-row cost, so its CPU sample and counter read are
// never held for long. Charged by the rows alone the host table put the
// device 2.7 cost-s into debt — 80 s without any scheduled read, every CPU
// sample in it dropped, the counter read late and its minute a gap.
func TestBigTablesDoNotStarveAWeakDevice(t *testing.T) {
	var plan []planned
	plan = append(plan, every(5*time.Second, time.Minute,
		planned{prio: Counters, command: "/interface/print", rows: 73, wall: 380 * time.Millisecond})...)
	plan = append(plan, every(35*time.Second, time.Minute,
		planned{prio: Heartbeat, command: "/system/resource/print", rows: 1, wall: 8 * time.Millisecond})...)
	// The five-minute group: bridge ports, the bridge monitor, neighbors,
	// routes, the ethernet print.
	for _, r := range []planned{
		{prio: L2State, command: "/interface/bridge/port/print", rows: 60, wall: 150 * time.Millisecond},
		{prio: L2State, command: "/interface/bridge/monitor", rows: 1, wall: 20 * time.Millisecond},
		{prio: L2State, command: "/ip/neighbor/print", rows: 350, wall: 700 * time.Millisecond},
		{prio: L2State, command: "/ip/route/print", rows: 1, wall: 10 * time.Millisecond},
		{prio: Counters, command: "/interface/ethernet/print", rows: 61, wall: 300 * time.Millisecond},
	} {
		plan = append(plan, every(100*time.Second, 5*time.Minute, r)...)
	}
	plan = append(plan, every(200*time.Second, 15*time.Minute,
		planned{prio: L2State, command: "/interface/bridge/host/print", rows: 402, wall: 430 * time.Millisecond})...)

	longest := replayPlan(devclass.C1, plan)
	t.Logf("longest wait for the budget: sample %v, counters %v, state %v", longest[Heartbeat], longest[Counters], longest[L2State])
	// The sample's turn is dropped as stale 30 s after it was asked for, and a
	// counter read later than about one interval leaves its minute a gap.
	if longest[Heartbeat] > 10*time.Second {
		t.Errorf("the CPU sample waited %v for the budget: it is dropped at %v", longest[Heartbeat], defaultDeadline[Heartbeat])
	}
	if longest[Counters] > 15*time.Second {
		t.Errorf("a counter read waited %v for the budget: its minute would be a gap", longest[Counters])
	}
	if longest[L2State] > 30*time.Second {
		t.Errorf("a state read waited %v for the budget", longest[L2State])
	}
}

// A C2 device whose log holds its 1,000 lines (production: three of twelve
// C2 devices; the print takes a third of a second) is read every two minutes
// without its samples and counter reads waiting on it.
func TestAFullLogDoesNotStarveADevice(t *testing.T) {
	var plan []planned
	plan = append(plan, every(5*time.Second, 30*time.Second,
		planned{prio: Counters, command: "/interface/print", rows: 14, wall: 40 * time.Millisecond})...)
	plan = append(plan, every(20*time.Second, time.Minute,
		planned{prio: Heartbeat, command: "/system/resource/print", rows: 1, wall: 8 * time.Millisecond})...)
	plan = append(plan, every(15*time.Second, 2*time.Minute,
		planned{prio: L2State, command: "/log/print", rows: 1000, wall: 330 * time.Millisecond})...)
	longest := replayPlan(devclass.C2, plan)
	t.Logf("longest wait for the budget: sample %v, counters %v, state %v", longest[Heartbeat], longest[Counters], longest[L2State])
	if longest[Heartbeat] > 5*time.Second || longest[Counters] > 5*time.Second {
		t.Errorf("after a 1,000-line log print the sample waited %v and the counter read %v", longest[Heartbeat], longest[Counters])
	}
}

// A command is charged its modelled cost, but never more than its wall time:
// it cannot have kept the device's CPU busy for longer than it took. A reply
// whose wall time is not known (a replay: start = end) is charged the model.
func TestCostIsNeverMoreThanTheWallTime(t *testing.T) {
	b := NewBuckets(devclass.C1, t0)
	end := t0.Add(430 * time.Millisecond)
	b.Start(t0)
	b.Done("/interface/bridge/host/print", 402, t0, end) // modelled 3.67 cost-s
	if got, want := b.Balances(end).CostSec, 1.0-0.43; math.Abs(got-want) > 1e-9 {
		t.Fatalf("cost balance after a 402-row read of 0.43 s = %.4f, want %.4f (charged its wall time)", got, want)
	}
	// A slow answer costs no more than the model says: the wall time only
	// ever lowers the charge.
	slow := NewBuckets(devclass.C1, t0)
	slowEnd := t0.Add(8 * time.Second)
	slow.Start(t0)
	slow.Done("/interface/print", 74, t0, slowEnd)
	if got, want := slow.Balances(slowEnd).CostSec, 1.0-0.716; math.Abs(got-want) > 1e-9 {
		t.Fatalf("cost balance after an 8 s counter print = %.4f, want %.4f (the model)", got, want)
	}
	// The waiting commands keep their fixed cost.
	ping := NewBuckets(devclass.C1, t0)
	ping.Start(t0)
	ping.Done("/ping", 5, t0, t0.Add(time.Second))
	if got, want := ping.Balances(t0.Add(time.Second)).CostSec, 1.0-0.075; math.Abs(got-want) > 1e-9 {
		t.Fatalf("cost balance after a ping = %.4f, want %.4f", got, want)
	}
}

// The CPU sample is not held for a debt: it is one row, and it is what tells
// protect mode — and whoever looks at the device — how the device is doing
// while everything else waits. It still takes a command token and keeps the
// headroom free.
func TestTheCPUSampleIsNotHeldForADebt(t *testing.T) {
	b := NewBuckets(devclass.C1, t0)
	b.Start(t0)
	b.Done("/interface/print", 300, t0, t0) // 1.75 cost-s of debt
	if w := b.Wait(Counters, t0); w < 50*time.Second {
		t.Fatalf("a counter read with 1.75 cost-s of debt waits %v, want the debt's 52.5 s", w)
	}
	if w := b.Wait(Heartbeat, t0); w != 0 {
		t.Fatalf("the CPU sample with a cost debt waits %v, want none", w)
	}
	rows := NewBuckets(devclass.C1, t0)
	rows.Done("/log/print", 1000, t0, t0)
	rows.cost = rows.capCost()
	if w := rows.Wait(Heartbeat, t0); w != 0 {
		t.Fatalf("the CPU sample with a rows debt waits %v, want none", w)
	}
	// The command bucket holds it as any scheduled read.
	few := NewBuckets(devclass.C1, t0)
	for i := 0; i < 4; i++ {
		few.Start(t0)
	}
	if w := few.Wait(Heartbeat, t0); w != 4*time.Second {
		t.Fatalf("the CPU sample with 2 commands left waits %v, want 4s for the headroom", w)
	}
}

// With the device in debt its CPU sample still runs, while its counter read
// waits the debt out.
func TestWorkerRunsTheSampleThroughADebt(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(classes(map[string]devclass.Class{"sw": devclass.C1}), clock)
	run := &recordingRunner{rows: 300} // 1.75 cost-s of debt after the first read
	ctx := context.Background()
	if _, err := s.Exec(fixedExec{run: run}, Counters).Device(ctx, "sw").Run("/interface/print"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.Exec(fixedExec{run: run}, Counters).Device(ctx, "sw").Run("/interface/print")
		done <- err
	}()
	eventually(t, "the counter read to wait for the debt", func() bool { snap, _ := s.Snapshot("sw"); return snap.Queued == 1 })
	sample := &recordingRunner{rows: 1}
	if err := runWithin(t, s.Exec(fixedExec{run: sample}, Heartbeat).Device(ctx, "sw"), "/system/resource/print"); err != nil {
		t.Fatalf("the CPU sample of a device in debt: %v, want it read", err)
	}
	if got := run.commands(); len(sample.commands()) != 1 || len(got) != 1 {
		t.Fatalf("sent %v and %v, want the sample while the counter read waits", got, sample.commands())
	}
	clock.advance(55 * time.Second) // the debt: 52.5 s, and the sample's own 1.8 s
	if err := <-done; err != nil {
		t.Fatalf("the counter read after the debt: %v", err)
	}
	if got := run.commands(); len(got) != 2 {
		t.Fatalf("counter reads sent = %v, want the second once the debt was repaid", got)
	}
}
