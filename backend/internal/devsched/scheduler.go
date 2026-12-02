package devsched

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// ErrStale: the request could not have started before its deadline, less
// the time its command is expected to take, and was dropped — never run
// late. Nothing was sent.
var ErrStale = errors.New("devsched: dropped: it could not start before its deadline")

// BusyError refuses interactive work the device's budget has no room for
// (design 4.3: an immediate device_busy, never a queue). Nothing was sent.
type BusyError struct {
	DeviceID   string
	RetryAfter time.Duration
}

func (e *BusyError) Error() string {
	return fmt.Sprintf("device %s is busy: its command budget is used up for now (retry after %s)",
		e.DeviceID, e.RetryAfter.Round(time.Second))
}

// IsBusy reports a BusyError.
func IsBusy(err error) bool {
	var b *BusyError
	return errors.As(err, &b)
}

// Default deadlines of a request whose turn carries none, by priority: how
// long it may wait in the device's queue and run.
var defaultDeadline = map[Priority]time.Duration{
	Interactive: 10 * time.Second,
	Heartbeat:   30 * time.Second,
	Live:        30 * time.Second,
	Counters:    2 * time.Minute,
	L2State:     5 * time.Minute,
	Inventory:   10 * time.Minute,
}

const (
	// expectedInitial is what a command is expected to take before the
	// scheduler has seen it run; expectedAlpha weighs each new run.
	expectedInitial = time.Second
	expectedAlpha   = 0.2
	// idleExit is how long a device's worker waits for work before it ends.
	idleExit = time.Minute
)

// Clock is the scheduler's time: the wall clock in production, a fake in
// tests.
type Clock interface {
	Now() time.Time
	// After is time.After on this clock.
	After(d time.Duration) <-chan time.Time
}

type wallClock struct{}

func (wallClock) Now() time.Time                         { return time.Now() }
func (wallClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// ClassOf is the class a device is budgeted as (light profile → C1, a
// gentler override, C1 while unprobed); devclass.C0Unknown and unknown
// devices are budgeted as C1.
type ClassOf func(deviceID string) devclass.Class

// Scheduler runs every device's commands through that device's worker. It
// holds no session and no database: the sessions are those of the
// DeviceExec / DeviceConnect it wraps, the classes ClassOf's.
type Scheduler struct {
	classOf ClassOf
	clock   Clock

	mu   sync.Mutex
	devs map[string]*device
}

// New builds a scheduler; clock nil = the wall clock.
func New(classOf ClassOf, clock Clock) *Scheduler {
	if clock == nil {
		clock = wallClock{}
	}
	if classOf == nil {
		classOf = func(string) devclass.Class { return devclass.C1 }
	}
	return &Scheduler{classOf: classOf, clock: clock, devs: make(map[string]*device)}
}

// request is one command waiting for, or on, its device's worker.
type request struct {
	prio     Priority
	seq      uint64
	run      routeros.Runner
	command  string
	args     []string
	enqueued time.Time
	deadline time.Time
	// held: the worker waited for the budget on its behalf.
	held bool
	ctx  context.Context
	done chan result
}

type result struct {
	reply *routeros.Reply
	err   error
}

// device is one device's queue, budget and worker. Guarded by
// Scheduler.mu.
type device struct {
	id       string
	buckets  *Buckets
	queue    []*request
	seq      uint64
	running  bool          // a worker goroutine is alive
	wake     chan struct{} // a request arrived
	expected map[string]time.Duration
	stats    Stats
}

// Stats are what a device's worker did since the start.
type Stats struct {
	Commands int
	// Delayed counts the commands that waited for the budget, and Waited
	// their total wait.
	Delayed int
	Waited  time.Duration
	// Stale and Busy count the requests dropped and refused.
	Stale int
	Busy  int
}

// Snapshot is a device's state.
type Snapshot struct {
	Class    devclass.Class
	Balances Balances
	Queued   int
	Stats    Stats
}

// Snapshot returns deviceID's state at now; ok is false for a device the
// scheduler has not seen.
func (s *Scheduler) Snapshot(deviceID string) (Snapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.devs[deviceID]
	if d == nil {
		return Snapshot{}, false
	}
	return Snapshot{Class: d.buckets.Class(), Balances: d.buckets.Balances(s.clock.Now()), Queued: len(d.queue), Stats: d.stats}, true
}

// deviceLocked returns deviceID's state, creating it with full buckets, and
// keeps its class current. s.mu held.
func (s *Scheduler) deviceLocked(deviceID string, now time.Time) *device {
	class := s.classOf(deviceID).Budgeted()
	d := s.devs[deviceID]
	if d == nil {
		d = &device{id: deviceID, buckets: NewBuckets(class, now), wake: make(chan struct{}, 1),
			expected: make(map[string]time.Duration)}
		s.devs[deviceID] = d
	} else if d.buckets.Class() != class {
		d.buckets.SetClass(class, now)
	}
	return d
}

// Exec is inner with every command of deviceID run through deviceID's
// worker at priority p.
func (s *Scheduler) Exec(inner routeros.DeviceExec, p Priority) routeros.DeviceExec {
	return execAt{s: s, inner: inner, prio: p}
}

// Connect is inner with every command run through the device's worker at
// priority p; opening the session is inner's.
func (s *Scheduler) Connect(inner routeros.DeviceConnect, p Priority) routeros.DeviceConnect {
	return connectAt{s: s, inner: inner, prio: p}
}

type execAt struct {
	s     *Scheduler
	inner routeros.DeviceExec
	prio  Priority
}

// Device returns the scheduled link on inner's session, nil when inner has
// none.
func (e execAt) Device(ctx context.Context, deviceID string) routeros.Runner {
	run := e.inner.Device(ctx, deviceID)
	if run == nil {
		return nil
	}
	return e.s.handle(ctx, deviceID, e.prio, run)
}

type connectAt struct {
	s     *Scheduler
	inner routeros.DeviceConnect
	prio  Priority
}

func (c connectAt) Connect(ctx context.Context, deviceID string) (routeros.Runner, error) {
	run, err := c.inner.Connect(ctx, deviceID)
	if err != nil || run == nil {
		return run, err
	}
	return c.s.handle(ctx, deviceID, c.prio, run), nil
}

// Handle is the link of one turn of reads: each command it runs waits for
// the device's worker.
func (s *Scheduler) handle(ctx context.Context, deviceID string, p Priority, run routeros.Runner) routeros.Runner {
	if ctx == nil {
		ctx = context.Background()
	}
	return handle{s: s, ctx: ctx, deviceID: deviceID, prio: p, run: run}
}

type handle struct {
	s        *Scheduler
	ctx      context.Context
	deviceID string
	prio     Priority
	run      routeros.Runner
}

// Run queues the command and waits for its answer.
func (h handle) Run(command string, args ...string) (*routeros.Reply, error) {
	return h.s.submit(h.ctx, h.deviceID, h.prio, h.run, command, args)
}

// submit queues one command for deviceID's worker and waits for its result,
// the turn's end or the request's deadline.
func (s *Scheduler) submit(ctx context.Context, deviceID string, p Priority, run routeros.Runner, command string, args []string) (*routeros.Reply, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := s.clock.Now()
	deadline := now.Add(defaultDeadline[p])
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	r := &request{prio: p, run: run, command: command, args: args, enqueued: now, deadline: deadline, ctx: ctx,
		done: make(chan result, 1)}

	s.mu.Lock()
	d := s.deviceLocked(deviceID, now)
	if p == Interactive {
		// Interactive work runs now or not at all: beyond budget it is
		// refused at once. (It goes first among what is queued.)
		if wait := d.buckets.Wait(p, now); wait > 0 {
			d.stats.Busy++
			s.mu.Unlock()
			return nil, &BusyError{DeviceID: deviceID, RetryAfter: wait}
		}
	}
	d.seq++
	r.seq = d.seq
	d.queue = append(d.queue, r)
	if !d.running {
		d.running = true
		go s.work(d)
	} else {
		select {
		case d.wake <- struct{}{}:
		default:
		}
	}
	s.mu.Unlock()

	select {
	case res := <-r.done:
		return res.reply, res.err
	case <-ctx.Done():
		// The turn ended: the request leaves the queue if it is still
		// there; a command already running finishes on its own.
		if s.withdraw(deviceID, r) {
			return nil, ctx.Err()
		}
		res := <-r.done
		return res.reply, res.err
	}
}

// withdraw takes r out of its device's queue; false when the worker has
// taken it already.
func (s *Scheduler) withdraw(deviceID string, r *request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.devs[deviceID]
	if d == nil {
		return false
	}
	for i, q := range d.queue {
		if q == r {
			d.queue = append(d.queue[:i], d.queue[i+1:]...)
			return true
		}
	}
	return false
}

// nextLocked returns the request that runs next: the highest priority,
// first come first served within it. s.mu held.
func (d *device) nextLocked() (int, *request) {
	best := -1
	for i, r := range d.queue {
		if best < 0 || r.prio < d.queue[best].prio || (r.prio == d.queue[best].prio && r.seq < d.queue[best].seq) {
			best = i
		}
	}
	if best < 0 {
		return -1, nil
	}
	return best, d.queue[best]
}

// expectedLocked is how long command is expected to take on the device.
func (d *device) expectedLocked(command string) time.Duration {
	if e, ok := d.expected[command]; ok {
		return e
	}
	return expectedInitial
}

// work is a device's worker: one command at a time, highest priority first,
// each once the budget lets it start. It ends when the queue has been empty
// for idleExit.
func (s *Scheduler) work(d *device) {
	for {
		s.mu.Lock()
		now := s.clock.Now()
		i, r := d.nextLocked()
		if r == nil {
			s.mu.Unlock()
			select {
			case <-d.wake:
				continue
			case <-s.clock.After(idleExit):
			}
			s.mu.Lock()
			if len(d.queue) == 0 {
				d.running = false
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			continue
		}
		wait := d.buckets.Wait(r.prio, now)
		// A request that cannot start before its deadline, less what its
		// command takes, is dropped now rather than run late.
		if now.Add(wait).Add(d.expectedLocked(r.command)).After(r.deadline) {
			d.queue = append(d.queue[:i], d.queue[i+1:]...)
			d.stats.Stale++
			s.mu.Unlock()
			r.done <- result{err: ErrStale}
			continue
		}
		if wait > 0 {
			r.held = true
			s.mu.Unlock()
			// Wait for the budget — or for a request that may go first.
			select {
			case <-s.clock.After(wait):
			case <-d.wake:
			}
			continue
		}
		d.queue = append(d.queue[:i], d.queue[i+1:]...)
		d.buckets.Start(now)
		if r.held {
			// It waited for the budget: from its arrival, as the caller
			// saw it.
			d.stats.Delayed++
			d.stats.Waited += now.Sub(r.enqueued)
		}
		d.stats.Commands++
		s.mu.Unlock()

		start := s.clock.Now()
		reply, err := runSafely(r.run, r.command, r.args)
		end := s.clock.Now()

		rows := 0
		if reply != nil {
			rows = len(reply.Re)
		}
		s.mu.Lock()
		d.buckets.Done(r.command, rows, start, end)
		wall := end.Sub(start)
		if e, ok := d.expected[r.command]; ok {
			d.expected[r.command] = time.Duration((1-expectedAlpha)*float64(e) + expectedAlpha*float64(wall))
		} else {
			d.expected[r.command] = max(wall, 0)
		}
		s.mu.Unlock()
		r.done <- result{reply: reply, err: err}
	}
}

// runSafely runs one command; a panic in it is that command's error, and the
// worker goes on.
func runSafely(run routeros.Runner, command string, args []string) (reply *routeros.Reply, err error) {
	defer func() {
		if p := recover(); p != nil {
			reply, err = nil, fmt.Errorf("devsched: panic running %s: %v", command, p)
		}
	}()
	return run.Run(command, args...)
}
