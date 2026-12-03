package centraljobs

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"sync"
	"time"
)

// The jobs the poller manager registers.
const (
	JobPortRollup = "port-rollup"
	JobRetention  = "retention"
	JobTopology   = "topology"
	// JobNetworkHealthPrune drops the network-health rows devices stopped
	// reporting; the network-health loop drives it (polling instances only).
	JobNetworkHealthPrune = "network-health-prune"
	// JobFlowRollup rolls flow_1m into flow_1h; the flow collector's writer
	// drives it where it runs, the clock elsewhere.
	JobFlowRollup = "flow-rollup"
	// JobFlowPoints keeps the native observation points' names and facing
	// current.
	JobFlowPoints = "flow-points"
	// JobFlowPlan builds the flow address plan (flow_prefixes) from the
	// device addresses the address reads stored: on the timer everywhere.
	JobFlowPlan = "flow-plan"
	// JobFlowExportWatch starts the CPU watch of a device whose flow
	// exporter was accepted and ends the watches that are over (polling
	// instances only: the accepts come from their flow collector).
	JobFlowExportWatch = "flow-export-watch"
)

// ErrNotLeading is returned by Trigger while this process does not lead.
var ErrNotLeading = errors.New("centraljobs: this process does not lead")

const (
	// everyRetry is the period of a timed job whose Every panicked before it
	// ever answered: the job stays on the timer, and Every is asked again
	// after each run.
	everyRetry = time.Minute
	// leadRetry is how long Run waits to contend again after a Lead that
	// failed while Run's context was alive.
	leadRetry = 5 * time.Second
)

// Job is one task that needs no device and no UDP socket.
type Job struct {
	// Name identifies the job to Trigger, Status and the log.
	Name string
	// Begin, when set, runs once per leadership, before any Run of the job
	// in it — whoever asks first: the scheduler at the start of the
	// leadership, or a Trigger that comes before that. The startup catch-up.
	Begin func(ctx context.Context, now time.Time) error
	// Run is one run at now: the scheduler's clock, or the time the loop
	// that triggers it passed.
	Run func(ctx context.Context, now time.Time) error
	// Every is the job's period, read again after each run. The timed runs
	// keep to a grid anchored at the first (First after the start of
	// leadership): a run that ends late skips the slots it overran, nothing
	// catches up. nil or <= 0: the scheduler never runs the job on its own.
	// A panic in Every is the job's error: the job keeps the period it has
	// (everyRetry before it ever had one).
	Every func(now time.Time) time.Duration
	// First is how long after the start of leadership the first timed run is.
	First time.Duration
	// Driven: a loop of this process triggers the job right after the reads
	// it follows (Trigger); the scheduler runs only its Begin. A driven job
	// has no timer anywhere, so only a scheduler behind Always takes one
	// (Add panics otherwise): a process that leads by election without the
	// loop that drives the job would never run it. A leader-elected process
	// registers its jobs timed.
	Driven bool
}

// Leader gates the singleton jobs: only the process that leads runs them.
type Leader interface {
	// Lead blocks until this process leads and returns a context that ends
	// when it no longer does (or ctx ends); an error once ctx is done. It
	// must block: a leadership that ends at once would spin Run. An error
	// while ctx is alive (the lock's connection broke, say) is logged, and
	// Run contends again leadRetry later.
	Lead(ctx context.Context) (context.Context, error)
}

type always struct{}

func (always) Lead(ctx context.Context) (context.Context, error) { return ctx, ctx.Err() }

// Always is the gate of a process alone on its database: it leads from the
// start and for as long as it runs.
var Always Leader = always{}

// JobStatus is what the scheduler knows of one job.
type JobStatus struct {
	Name      string
	Driven    bool
	Runs      int64 // Begin not counted
	LastStart time.Time
	LastEnd   time.Time
	LastError string
	Next      time.Time // the next timed run; zero = none planned
}

// Scheduler runs the jobs. Every, Begin, Run and Leader.Lead are never
// called while its mutex is held: a slow callback holds up nothing but its
// own job.
type Scheduler struct {
	leader Leader
	now    func() time.Time
	// leadRetry is the pause after a failed Lead (the constant; a test seam).
	leadRetry time.Duration

	mu      sync.Mutex
	entries []*entry
	byName  map[string]*entry
	// lead is the current leadership (ctx nil: none); a job's Begin is owed
	// once per leadership. Always leads from New on, so a loop that
	// triggers a job before Run or Step began is not refused, and adopt
	// makes the first Run or Step continue that leadership rather than
	// start another.
	lead    leadership
	adopt   bool
	started bool // Run or Step laid the grid of this leadership
	sealed  bool // Run or Step began once: no more Add
}

// leadership is one term of leading: its context, and its number.
type leadership struct {
	ctx context.Context
	gen uint64
}

func (l leadership) live() bool { return l.ctx != nil && l.ctx.Err() == nil }

type entry struct {
	Job
	// run: one run of the job at a time, Begin included. begun is the
	// leadership whose Begin ran (run held).
	run   sync.Mutex
	begun uint64

	// Scheduler.mu.
	anchor, next time.Time
	period       time.Duration
	runs         int64
	start, end   time.Time
	err          error
}

// New returns a scheduler behind leader on the clock now (nil: time.Now).
func New(leader Leader, now func() time.Time) *Scheduler {
	if leader == nil {
		panic("centraljobs: no Leader (Always, for a process alone on its database)")
	}
	if now == nil {
		now = time.Now
	}
	s := &Scheduler{leader: leader, now: now, leadRetry: leadRetry, byName: map[string]*entry{}}
	if leader == Always {
		s.lead, s.adopt = leadership{ctx: context.Background(), gen: 1}, true
	}
	return s
}

// Add registers j. Call before Run or Step.
func (s *Scheduler) Add(j Job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.byName[j.Name]; dup || j.Name == "" || j.Run == nil {
		panic(fmt.Sprintf("centraljobs: bad or duplicate job %q", j.Name))
	}
	if s.sealed {
		panic(fmt.Sprintf("centraljobs: job %q added after the scheduler began", j.Name))
	}
	if j.Driven && s.leader != Always {
		panic(fmt.Sprintf("centraljobs: job %q is driven, and this scheduler's leader is not Always: a driven job has no "+
			"timer, so a process that leads without the loop that drives it would never run it. Register it timed.", j.Name))
	}
	e := &entry{Job: j}
	s.entries = append(s.entries, e)
	s.byName[j.Name] = e
}

// Run leads and runs the jobs until ctx ends: at the start of each
// leadership the Begin steps, in the order the jobs were added, then every
// timed job on its own goroutine and grid. A Lead that fails while ctx is
// alive does not stop it: it contends again leadRetry later.
func (s *Scheduler) Run(ctx context.Context) {
	for {
		lctx, err := s.leader.Lead(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("centraljobs: lead: %v — contending again in %v", err, s.leadRetry)
			if !sleepFor(ctx, s.leadRetry) {
				return
			}
			continue
		}
		l := s.begin(lctx, s.now())
		var wg sync.WaitGroup
		for _, e := range s.timed() {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.loop(l, e)
			}()
		}
		<-lctx.Done()
		wg.Wait()
		s.endLead()
		if ctx.Err() != nil {
			return
		}
	}
}

// loop runs e on its grid until the leadership l ends.
func (s *Scheduler) loop(l leadership, e *entry) {
	for {
		next := s.nextOf(e)
		if next.IsZero() || !sleepUntil(l.ctx, next, s.now) {
			return
		}
		s.runTimed(l, e, s.now, s.now())
	}
}

// Step does at now, on the caller's goroutine, what Run does by then: on the
// first call it leads and runs the Begin steps, then it runs every timed job
// due at now, in the order they were added, each as if it took no time. It
// returns when the next timed job is due (zero: none). The seam of the tests
// that simulate time: the call-plan harness and the polling-off day.
func (s *Scheduler) Step(ctx context.Context, now time.Time) time.Time {
	s.mu.Lock()
	l, started := s.lead, s.started
	s.mu.Unlock()
	if !started {
		lctx, err := s.leader.Lead(ctx)
		if err != nil {
			return time.Time{}
		}
		l = s.begin(lctx, now)
	}
	if !l.live() {
		return time.Time{}
	}
	clock := func() time.Time { return now }
	for _, e := range s.timed() {
		if next := s.nextOf(e); !next.IsZero() && !next.After(now) {
			s.runTimed(l, e, clock, now)
		}
	}
	return s.nextDue()
}

// Trigger runs job name at now on the caller's goroutine: the loop that
// drives it, right after the reads it follows. It waits for a run of the job
// that is going, and runs the job's Begin first if that is still owed in
// this leadership. It runs nothing while this process does not lead
// (ErrNotLeading) and returns the run's error. A nil scheduler runs nothing.
func (s *Scheduler) Trigger(name string, now time.Time) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	e := s.byName[name]
	s.mu.Unlock()
	if e == nil {
		return fmt.Errorf("centraljobs: no job %q", name)
	}
	return s.run(e, leadership{}, now, func() time.Time { return now })
}

// Begun returns once job name's Begin has run in this leadership: it runs it
// at now on the caller's goroutine when it is still owed, and otherwise
// waits for the run of the job that is going, if any — the Begin the
// scheduler runs at the start of a leadership, say. It runs nothing else. A
// loop whose first writes must come after a job's startup catch-up calls it
// before them: the port-stats collector, before its first cycle. It returns
// ErrNotLeading while this process does not lead, and the error of a Begin it
// ran. A nil scheduler runs nothing.
func (s *Scheduler) Begun(name string, now time.Time) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	e := s.byName[name]
	s.mu.Unlock()
	if e == nil {
		return fmt.Errorf("centraljobs: no job %q", name)
	}
	e.run.Lock()
	defer e.run.Unlock()
	cur := s.leadership()
	if !cur.live() {
		return ErrNotLeading
	}
	return s.beginOwed(cur, e, now, func() time.Time { return now })
}

// Status lists the jobs in the order they were added.
func (s *Scheduler) Status() []JobStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]JobStatus, 0, len(s.entries))
	for _, e := range s.entries {
		st := JobStatus{Name: e.Name, Driven: e.Driven, Runs: e.runs, LastStart: e.start, LastEnd: e.end, Next: e.next}
		if e.err != nil {
			st.LastError = e.err.Error()
		}
		out = append(out, st)
	}
	return out
}

// begin starts a leadership at now — or, the first time behind Always,
// continues the one New began — then runs every Begin still owed in it, in
// the order the jobs were added, and lays the first slot of every timed job.
func (s *Scheduler) begin(lctx context.Context, now time.Time) leadership {
	s.mu.Lock()
	gen := s.lead.gen
	if !s.adopt {
		gen++
	}
	s.lead, s.adopt, s.started, s.sealed = leadership{ctx: lctx, gen: gen}, false, true, true
	l := s.lead
	entries := append([]*entry(nil), s.entries...)
	s.mu.Unlock()

	clock := func() time.Time { return now }
	for _, e := range entries {
		e.run.Lock()
		_ = s.beginOwed(l, e, now, clock)
		e.run.Unlock()
	}
	for _, e := range entries {
		var p time.Duration
		if !e.Driven && e.Every != nil {
			p = s.periodOf(e, now)
		}
		s.mu.Lock()
		e.next, e.period, e.anchor = time.Time{}, 0, time.Time{}
		if p > 0 {
			e.period, e.anchor = p, now.Add(e.First)
			e.next = e.anchor
		}
		s.mu.Unlock()
	}
	return l
}

// beginOwed runs e's Begin if it has not run in the leadership l, and
// returns its error. e.run held.
func (s *Scheduler) beginOwed(l leadership, e *entry, now time.Time, clock func() time.Time) error {
	if e.Begin == nil || e.begun == l.gen {
		return nil
	}
	e.begun = l.gen
	return s.exec(l.ctx, e, e.Begin, now, clock, false)
}

// run is one run of e at start under its run lock, in the leadership l (the
// current one when l is zero): the Begin first while it is owed, then Run.
// ErrNotLeading when l is not, or no longer, the current leadership.
func (s *Scheduler) run(e *entry, l leadership, start time.Time, clock func() time.Time) error {
	e.run.Lock()
	defer e.run.Unlock()
	cur := s.leadership()
	if !cur.live() || (l.ctx != nil && l.gen != cur.gen) {
		return ErrNotLeading
	}
	_ = s.beginOwed(cur, e, start, clock)
	return s.exec(cur.ctx, e, e.Run, start, clock, true)
}

func (s *Scheduler) runTimed(l leadership, e *entry, clock func() time.Time, start time.Time) {
	s.mu.Lock()
	slot := e.next
	s.mu.Unlock()
	_ = s.run(e, l, start, clock)
	end := clock()
	p := s.periodOf(e, end)
	s.mu.Lock()
	e.next = e.after(slot, end, p)
	s.mu.Unlock()
}

// periodOf is e's period at now: what Every says, or — when Every panics —
// the period e has (everyRetry when it never had one), the panic logged with
// its stack and kept as the job's error. A panic in Every leaves neither the
// timer nor the process.
func (s *Scheduler) periodOf(e *entry, now time.Time) (p time.Duration) {
	defer func() {
		if r := recover(); r != nil {
			err := fmt.Errorf("panic in Every: %v", r)
			log.Printf("centraljobs: %s: %v\n%s", e.Name, err, debug.Stack())
			s.mu.Lock()
			e.err, p = err, e.period
			s.mu.Unlock()
			if p <= 0 {
				p = everyRetry
			}
		}
	}()
	return e.Every(now)
}

// after is the next slot of e once the run planned for slot ended at end and
// the period read then is p: the first slot of its grid after end. A changed
// period starts a new grid at slot. Zero: e no longer runs on the timer.
// Scheduler.mu held.
func (e *entry) after(slot, end time.Time, p time.Duration) time.Time {
	if p <= 0 {
		return time.Time{}
	}
	if p != e.period {
		e.period, e.anchor = p, slot
	}
	if end.Before(e.anchor) {
		return e.anchor
	}
	return e.anchor.Add((end.Sub(e.anchor)/p + 1) * p)
}

// exec runs f as e and records the outcome; a panic is recovered into the
// error. e.run held.
func (s *Scheduler) exec(ctx context.Context, e *entry, f func(context.Context, time.Time) error,
	start time.Time, clock func() time.Time, counted bool) (err error) {
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked, err = true, fmt.Errorf("panic: %v", r)
				log.Printf("centraljobs: %s: panic: %v\n%s", e.Name, r, debug.Stack())
			}
		}()
		err = f(ctx, start)
	}()
	if err != nil && !panicked {
		log.Printf("centraljobs: %s: %v", e.Name, err)
	}
	end := clock()
	s.mu.Lock()
	if counted {
		e.runs++
	}
	e.start, e.end, e.err = start, end, err
	s.mu.Unlock()
	return err
}

func (s *Scheduler) nextOf(e *entry) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return e.next
}

// nextDue is the earliest planned timed run; zero: none.
func (s *Scheduler) nextDue() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	var next time.Time
	for _, e := range s.entries {
		if !e.next.IsZero() && (next.IsZero() || e.next.Before(next)) {
			next = e.next
		}
	}
	return next
}

func (s *Scheduler) timed() []*entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*entry
	for _, e := range s.entries {
		if !e.Driven && e.Every != nil {
			out = append(out, e)
		}
	}
	return out
}

func (s *Scheduler) leadership() leadership {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lead
}

// endLead ends the current leadership: nothing runs, nothing is planned.
func (s *Scheduler) endLead() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lead.ctx, s.started = nil, false
	for _, e := range s.entries {
		e.next = time.Time{}
	}
}

// sleepUntil waits until t on the clock now; false when ctx ended first.
func sleepUntil(ctx context.Context, t time.Time, now func() time.Time) bool {
	return sleepFor(ctx, t.Sub(now()))
}

// sleepFor waits d; false when ctx ended first.
func sleepFor(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
