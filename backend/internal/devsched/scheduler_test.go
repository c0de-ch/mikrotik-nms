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
