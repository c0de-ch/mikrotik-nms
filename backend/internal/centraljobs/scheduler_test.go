package centraljobs

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var t0 = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)

// journal notes what the jobs ran, and when.
type journal struct {
	mu    sync.Mutex
	lines []string
}

func (j *journal) note(what string) func(context.Context, time.Time) error {
	return func(_ context.Context, now time.Time) error {
		j.mu.Lock()
		defer j.mu.Unlock()
		j.lines = append(j.lines, what+"@"+now.Sub(t0).String())
		return nil
	}
}

func (j *journal) String() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return strings.Join(j.lines, " ")
}

func every(d time.Duration) func(time.Time) time.Duration {
	return func(time.Time) time.Duration { return d }
}

// Step: Begin first, timed jobs on their grid from First, driven ones never.
func TestStepRunsBeginThenTheGrid(t *testing.T) {
	var j journal
	s := New(Always, func() time.Time { return t0 })
	s.Add(Job{Name: "a", Begin: j.note("begin-a"), Run: j.note("a"), First: time.Minute, Every: every(10 * time.Minute)})
	s.Add(Job{Name: "b", Run: j.note("b"), Every: every(15 * time.Minute)})
	s.Add(Job{Name: "c", Run: j.note("c"), Every: every(time.Minute), Driven: true})
	now := t0
	for i := 0; i < 6; i++ {
		now = s.Step(context.Background(), now)
	}
	if got, want := j.String(), "begin-a@0s b@0s a@1m0s a@11m0s b@15m0s a@21m0s b@30m0s"; got != want {
		t.Fatalf("runs = %s\nwant   %s", got, want)
	}
	if st := s.Status(); !st[2].Driven || !st[2].Next.IsZero() || st[2].Runs != 0 || st[0].Runs != 3 {
		t.Fatalf("status = %+v: the driven job is planned or run, or the timed one miscounted", st)
	}
	if err := s.Trigger("c", now); err != nil || !strings.HasSuffix(j.String(), "c@"+now.Sub(t0).String()) {
		t.Fatalf("trigger: %v, runs %s", err, j.String())
	}
	if err := s.Trigger("nope", now); err == nil {
		t.Fatal("a trigger of a job nobody added ran")
	}
}

// A job's Begin runs once per leadership and before any of its runs, whoever
// asks first: a loop's Trigger that comes before the scheduler began runs it
// at the trigger's time, and the scheduler then does not run it again.
func TestBeginRunsBeforeTheFirstRunWhoeverAsksFirst(t *testing.T) {
	var j journal
	s := New(Always, func() time.Time { return t0 })
	s.Add(Job{Name: "r", Begin: j.note("begin"), Run: j.note("run"), Driven: true})
	s.Add(Job{Name: "t", Begin: j.note("begin-t"), Run: j.note("t"), Every: every(time.Hour)})
	if err := s.Trigger("r", t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	s.Step(context.Background(), t0.Add(2*time.Second))
	if err := s.Trigger("r", t0.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, want := j.String(), "begin@1s run@1s begin-t@2s t@2s run@3s"; got != want {
		t.Fatalf("runs = %s\nwant   %s", got, want)
	}

	// The same with Run, in real time.
	var k journal
	s = New(Always, nil)
	s.Add(Job{Name: "r", Begin: k.note("begin"), Run: k.note("run"), Driven: true})
	if err := s.Trigger("r", t0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	waitFor(t, func() bool { return s.leadership().ctx == ctx })
	if err := s.Trigger("r", t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	cancel()
	<-done
	if got, want := k.String(), "begin@0s run@0s run@1s"; got != want {
		t.Fatalf("with Run: runs = %s, want %s", got, want)
	}
	if err := s.Trigger("r", t0.Add(2*time.Second)); !errors.Is(err, ErrNotLeading) {
		t.Fatalf("a trigger once Run returned: %v, want ErrNotLeading", err)
	}
}

// A panic in a job is its error; the job keeps its grid and the scheduler
// its other jobs.
func TestAPanicIsTheJobsError(t *testing.T) {
	s := New(Always, nil)
	runs := 0
	s.Add(Job{Name: "p", Run: func(context.Context, time.Time) error { runs++; panic("boom") }, Every: every(time.Minute)})
	s.Add(Job{Name: "q", Run: func(context.Context, time.Time) error { return nil }, Every: every(time.Minute)})
	now := s.Step(context.Background(), t0)
	now = s.Step(context.Background(), now)
	if st := s.Status(); runs != 2 || st[0].LastError != "panic: boom" || st[1].Runs != 2 || st[1].LastError != "" {
		t.Fatalf("runs %d, status %+v", runs, st)
	}
	if err := s.Trigger("p", now); err == nil {
		t.Fatal("a triggered panic returns no error")
	}
}

// One run of a job at a time: a trigger waits for the run going.
func TestTriggerWaitsForTheRunGoing(t *testing.T) {
	s := New(Always, nil)
	var running, overlap atomic.Int32
	release := make(chan struct{})
	s.Add(Job{Name: "j", Run: func(context.Context, time.Time) error {
		if running.Add(1) > 1 {
			overlap.Add(1)
		}
		defer running.Add(-1)
		<-release
		return nil
	}, Driven: true})
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = s.Trigger("j", t0) }()
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	if overlap.Load() != 0 || s.Status()[0].Runs != 3 {
		t.Fatalf("overlap %d, runs %d", overlap.Load(), s.Status()[0].Runs)
	}
}

// The grid: a run that overran skips the slots it covered, nothing catches
// up; a changed period starts a new grid at the slot of the run that read
// it; a period of zero takes the job off the timer.
func TestTheGridSkipsOverrunSlotsAndFollowsThePeriod(t *testing.T) {
	e := &entry{period: 10 * time.Minute, anchor: t0}
	if got := e.after(t0, t0.Add(25*time.Minute), 10*time.Minute); !got.Equal(t0.Add(30 * time.Minute)) {
		t.Errorf("after an overrun to +25m: next %s, want +30m", got.Sub(t0))
	}
	if got := e.after(t0.Add(30*time.Minute), t0.Add(31*time.Minute), 15*time.Minute); !got.Equal(t0.Add(45*time.Minute)) ||
		!e.anchor.Equal(t0.Add(30*time.Minute)) {
		t.Errorf("a new period of 15m read at the +30m slot: next %s on a grid from %s, want +45m from +30m",
			got.Sub(t0), e.anchor.Sub(t0))
	}
	if got := e.after(t0.Add(45*time.Minute), t0.Add(45*time.Minute), 0); !got.IsZero() {
		t.Errorf("a period of 0: next %s, want none", got)
	}
	// Before the first slot (a First longer than the run took): the anchor.
	f := &entry{period: time.Hour, anchor: t0.Add(time.Hour)}
	if got := f.after(t0.Add(time.Hour), t0.Add(30*time.Minute), time.Hour); !got.Equal(t0.Add(time.Hour)) {
		t.Errorf("a run ending before the anchor: next %s, want the anchor", got.Sub(t0))
	}
}

// A driven job has no timer: a scheduler whose leader is not Always — a
// process that may lead without the loop that drives the job — refuses one.
func TestADrivenJobNeedsAlways(t *testing.T) {
	s := New(lostLeader{lost: make(chan struct{}), once: &sync.Once{}}, nil)
	s.Add(Job{Name: "timed", Run: func(context.Context, time.Time) error { return nil }, Every: every(time.Minute)})
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), "driven") {
			t.Fatalf("Add of a driven job behind an elected leader: %v, want a panic", r)
		}
	}()
	s.Add(Job{Name: "driven", Run: func(context.Context, time.Time) error { return nil }, Driven: true})
}

// lockProbe is a leader whose Lead, like every callback of the jobs below,
// asks the scheduler for its status: under the scheduler's mutex that would
// never return.
type lockProbe struct{ s **Scheduler }

func (p lockProbe) Lead(ctx context.Context) (context.Context, error) {
	(*p.s).Status()
	return ctx, ctx.Err()
}

// Every, Begin, Run and Lead are called outside the scheduler's mutex: a
// slow period lookup (a settings read) never holds up another job's
// trigger.
func TestCallbacksRunOutsideTheSchedulersLock(t *testing.T) {
	var s *Scheduler
	s = New(lockProbe{&s}, func() time.Time { return t0 })
	probe := func(context.Context, time.Time) error { s.Status(); return nil }
	s.Add(Job{Name: "timed", Begin: probe, Run: probe, First: time.Minute,
		Every: func(time.Time) time.Duration { s.Status(); return time.Minute }})
	s.Add(Job{Name: "other", Run: probe})
	done := make(chan struct{})
	go func() {
		defer close(done)
		now := s.Step(context.Background(), t0)
		s.Step(context.Background(), now)
		_ = s.Trigger("other", now)
		_ = s.Trigger("timed", now)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a callback ran under the scheduler's mutex: deadlock")
	}
	if st := s.Status(); st[0].Runs != 2 || st[1].Runs != 1 {
		t.Fatalf("status = %+v", st)
	}
}

// lostLeader leads once, until lost is closed, and never again.
type lostLeader struct {
	lost chan struct{}
	once *sync.Once
}

func (l lostLeader) Lead(ctx context.Context) (context.Context, error) {
	first := false
	l.once.Do(func() { first = true })
	if !first {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	lctx, cancel := context.WithCancel(ctx)
	go func() { <-l.lost; cancel() }()
	return lctx, nil
}

// Run with real time: the timed jobs run, and stop with the leadership.
func TestRunStopsWithTheLeadership(t *testing.T) {
	l := lostLeader{lost: make(chan struct{}), once: &sync.Once{}}
	s := New(l, nil)
	var runs atomic.Int32
	s.Add(Job{Name: "t", Run: func(context.Context, time.Time) error { runs.Add(1); return nil }, Every: every(5 * time.Millisecond)})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	waitFor(t, func() bool { return runs.Load() >= 3 })
	close(l.lost)
	waitFor(t, func() bool { return !s.leadership().live() })
	if err := s.Trigger("t", time.Now()); !errors.Is(err, ErrNotLeading) {
		t.Errorf("trigger after the leadership ended: %v, want ErrNotLeading", err)
	}
	// Once Run has let the leadership go (its timed loops returned),
	// nothing is planned.
	waitFor(t, func() bool { return s.leadership().ctx == nil })
	if next := s.Status()[0].Next; !next.IsZero() {
		t.Errorf("a run is planned without a leadership: %v", next)
	}
	after := runs.Load()
	time.Sleep(20 * time.Millisecond)
	if runs.Load() != after {
		t.Errorf("timed runs went on after the leadership ended")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after ctx ended")
	}
}

// termLeader leads one term per value sent on terms, until that channel is
// closed.
type termLeader struct{ terms chan chan struct{} }

func (l termLeader) Lead(ctx context.Context) (context.Context, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case end := <-l.terms:
		lctx, cancel := context.WithCancel(ctx)
		go func() { <-end; cancel() }()
		return lctx, nil
	}
}

// Each leadership owes every Begin again: a process that leads anew catches
// up first.
func TestANewLeadershipOwesEveryBeginAgain(t *testing.T) {
	l := termLeader{terms: make(chan chan struct{})}
	s := New(l, nil)
	var begins atomic.Int32
	s.Add(Job{Name: "t", Begin: func(context.Context, time.Time) error { begins.Add(1); return nil },
		Run: func(context.Context, time.Time) error { return nil }, Every: every(time.Hour)})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	if err := s.Trigger("t", time.Now()); !errors.Is(err, ErrNotLeading) {
		t.Fatalf("a trigger before the first term: %v, want ErrNotLeading", err)
	}
	for term := int32(1); term <= 2; term++ {
		end := make(chan struct{})
		l.terms <- end
		waitFor(t, func() bool { return begins.Load() == term && !s.Status()[0].Next.IsZero() })
		if err := s.Trigger("t", time.Now()); err != nil || begins.Load() != term {
			t.Fatalf("term %d: trigger %v, %d begins", term, err, begins.Load())
		}
		close(end)
		waitFor(t, func() bool { return s.leadership().ctx == nil })
	}
	cancel()
	<-done
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(time.Millisecond)
	}
}

// A panic in a job's Every is the job's error, as one in its Run is: it does
// not leave the scheduler (under Run it would end the process), the job
// keeps the period it has — or, when Every never answered, is looked at again
// a minute after each run — and the other jobs go on.
func TestAPanicInEveryIsTheJobsError(t *testing.T) {
	calls := 0
	s := New(Always, nil)
	nop := func(context.Context, time.Time) error { return nil }
	s.Add(Job{Name: "flaky", Run: nop, Every: func(time.Time) time.Duration {
		if calls++; calls == 2 {
			panic("settings read blew up")
		}
		return 10 * time.Minute
	}})
	s.Add(Job{Name: "never", Run: nop, First: time.Second, Every: func(time.Time) time.Duration { panic("no period") }})
	s.Add(Job{Name: "other", Run: nop, Every: every(10 * time.Minute)})
	step := func(now time.Time) (next time.Time) {
		t.Helper()
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("a panic in Every left the scheduler at +%v: %v", now.Sub(t0), r)
			}
		}()
		return s.Step(context.Background(), now)
	}
	step(t0)
	st := s.Status()
	if !strings.Contains(st[0].LastError, "settings read blew up") || !st[0].Next.Equal(t0.Add(10*time.Minute)) {
		t.Errorf("flaky: error %q, next +%v; want the panic as its error and its 10-minute period kept", st[0].LastError, st[0].Next.Sub(t0))
	}
	if !strings.Contains(st[1].LastError, "no period") || !st[1].Next.Equal(t0.Add(time.Second)) {
		t.Errorf("never: error %q, next +%v; want the panic as its error and its first run at +1s", st[1].LastError, st[1].Next.Sub(t0))
	}
	if st[2].Runs != 1 || !st[2].Next.Equal(t0.Add(10*time.Minute)) {
		t.Errorf("other: %d runs, next +%v; want it untouched", st[2].Runs, st[2].Next.Sub(t0))
	}
	step(t0.Add(time.Second))
	if st := s.Status()[1]; st.Runs != 1 || !st.Next.Equal(t0.Add(time.Second+everyRetry)) {
		t.Errorf("never after its run: %d runs, next +%v; want it looked at again %v later", st.Runs, st.Next.Sub(t0), everyRetry)
	}
}

// flakyLeader fails its first Lead while the context is alive — a lock
// connection that broke while it contended — and leads from the next on.
type flakyLeader struct{ calls atomic.Int32 }

func (l *flakyLeader) Lead(ctx context.Context) (context.Context, error) {
	if l.calls.Add(1) == 1 {
		return nil, errors.New("lock connection: broken pipe")
	}
	return ctx, ctx.Err()
}

// A Lead that fails while Run's context is alive is not the end of the
// central jobs: Run contends again after a pause, and only a context that
// ended stops it.
func TestRunContendsAgainAfterALeadError(t *testing.T) {
	l := &flakyLeader{}
	s := New(l, nil)
	s.leadRetry = time.Millisecond
	var runs atomic.Int32
	s.Add(Job{Name: "t", Run: func(context.Context, time.Time) error { runs.Add(1); return nil }, Every: every(5 * time.Millisecond)})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for runs.Load() < 3 {
		select {
		case <-done:
			t.Fatalf("Run returned with its context alive, after %d Lead calls and %d runs", l.calls.Load(), runs.Load())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no timed runs after a failed Lead: %d Lead calls, %d runs", l.calls.Load(), runs.Load())
		}
		time.Sleep(time.Millisecond)
	}
	if n := l.calls.Load(); n != 2 {
		t.Errorf("Lead called %d times, want 2: the failure, then the term that leads", n)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
}

// Begun returns once a job's Begin has run in this leadership: it runs it
// when it is owed, waits for the one the scheduler is running, and runs
// nothing else — so a loop whose first writes must follow the catch-up can
// wait for it, whoever gets there first.
func TestBegunRunsOrWaitsForTheBegin(t *testing.T) {
	var j journal
	s := New(Always, func() time.Time { return t0 })
	s.Add(Job{Name: "r", Begin: j.note("begin"), Run: j.note("run"), Driven: true})
	if err := s.Begun("r", t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	s.Step(context.Background(), t0.Add(2*time.Second))
	if err := s.Begun("r", t0.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, want := j.String(), "begin@1s"; got != want {
		t.Fatalf("runs = %s, want %s: Begun runs the owed Begin once and nothing else", got, want)
	}
	if err := s.Begun("nope", t0); err == nil {
		t.Fatal("Begun of a job nobody added returned no error")
	}

	// The scheduler is running the Begin: Begun waits for it to end.
	inBegin, release := make(chan struct{}), make(chan struct{})
	s = New(Always, nil)
	s.Add(Job{Name: "r", Begin: func(context.Context, time.Time) error { close(inBegin); <-release; return nil },
		Run: func(context.Context, time.Time) error { return nil }, Driven: true})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	<-inBegin
	begun := make(chan error, 1)
	go func() { begun <- s.Begun("r", time.Now()) }()
	select {
	case err := <-begun:
		t.Fatalf("Begun returned (%v) while the scheduler's Begin was still running", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-begun:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Begun did not return once the Begin ended")
	}
}
