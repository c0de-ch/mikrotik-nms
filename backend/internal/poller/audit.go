package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/hygiene"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// The hygiene audit and the diagnose pass (design §2.7, §9.6; Appendix B
// Tier 7 and 7d).
//
// The audit reads a device's configuration every 6 hours and reports the
// settings known to cost CPU or to be unsafe. The diagnose pass makes the
// shorter list of reads that cover the usual device-side causes at the
// moment a device's CPU is high — exactly when the audit stays away — so the
// alert can name a likely cause. Both only read: every command is a print
// with a .proplist (or =count-only=) on the device's pooled session, and
// nothing is ever changed on a device.
//
// What a device is sent, and how fast, is the point:
//
//   - one command at a time, spaced by the device's class: an audit read
//     every 20 s on a weak (C1) device, a diagnose read every 30 s;
//   - a scheduled audit is not started — and one that runs steps aside —
//     while the device's last quiet-window CPU sample is at or above 80 %,
//     while it is paused, and without a pooled session; it is tried again,
//     never dropped;
//   - one audit and one diagnose pass per device per hour at most, whoever
//     asks, counted from the stored passes so a restart does not reset it.
const (
	// auditCPULimit is the quiet-window CPU (percent) at and above which a
	// scheduled audit stays away from a device.
	auditCPULimit = 80
	// auditCPUFresh is how old the CPU sample may be to be believed; without
	// a fresh one the audit waits (the sampler delivers one a minute).
	auditCPUFresh = 5 * time.Minute
	// Retries of a scheduled audit that could not start, or stopped early.
	auditBusyRetry     = 10 * time.Minute // the CPU was high
	auditNoSampleRetry = time.Minute      // no fresh CPU sample yet
	auditHoldRetry     = time.Minute      // the CPU went up mid-pass: look again
	auditPartialRetry  = time.Hour        // a read failed: the audit is run again

	// PassBudget is the least time between two passes of one kind on one
	// device, whoever asks for them.
	PassBudget = time.Hour

	// A pass that cannot go on is ended: without a session for
	// passNoSessionLimit, or passMaxDuration after it began.
	passNoSessionLimit = 5 * time.Minute
	passMaxDuration    = 45 * time.Minute

	// After a start the first audits wait for the pool and the CPU sampler,
	// then spread over auditStartupSpread by the device's phase.
	auditLoopDelay     = 15 * time.Second
	auditStartupDelay  = 2 * time.Minute
	auditStartupSpread = 20 * time.Minute

	// alertScanEvery is how often the open alerts are read for the ones that
	// start a diagnose pass.
	alertScanEvery = 30 * time.Second
)

// Reasons a pass runs for (device_audit_runs.reason); a diagnose pass an
// alert started carries the alert's rule name, and one protect mode started
// PassProtectMode — the name of the alert rule that reports an episode
// (alerts.RuleNMSProtectMode), whose likely cause the pass becomes.
const (
	PassScheduled   = "scheduled"
	PassAdmin       = "admin"
	PassProtectMode = "nms_protect_mode"
)

// Errors of an admin request.
var (
	// ErrPassRunning: a pass is already running on the device.
	ErrPassRunning = errors.New("a pass is already running on this device")
	// ErrPassNoSession: the device is not online, or the pool holds no
	// session for it.
	ErrPassNoSession = errors.New("the device is not reachable over the API right now")
	// errPassNoDevice: the device is not among the configured ones.
	errPassNoDevice = errors.New("no such device")
)

// PassPausedError refuses a pass on a device whose polling is paused.
type PassPausedError struct{ Until time.Time }

func (e *PassPausedError) Error() string {
	return "polling paused until " + e.Until.UTC().Format(time.RFC3339)
}

// PassBudgetError refuses a pass that would be the second of its kind on the
// device within PassBudget; Next is when the next one may start.
type PassBudgetError struct {
	Kind string
	Next time.Time
}

func (e *PassBudgetError) Error() string {
	what := "audit"
	if e.Kind == edgeproto.AuditKindDiagnose {
		what = "diagnose pass"
	}
	return fmt.Sprintf("the last %s of this device started less than an hour ago; the next one may start at %s",
		what, e.Next.UTC().Format("15:04 UTC"))
}

// passGap is the pause after each read of a pass, by the class the device is
// budgeted as.
func passGap(class devclass.Class, kind string) time.Duration {
	diagnose := kind == edgeproto.AuditKindDiagnose
	switch class.Budgeted() {
	case devclass.C1:
		if diagnose {
			return 30 * time.Second
		}
		return 20 * time.Second
	case devclass.C2:
		if diagnose {
			return 10 * time.Second
		}
		return 5 * time.Second
	}
	return 2 * time.Second
}

// passRequest is why a pass runs.
type passRequest struct {
	kind    string // edgeproto.AuditKindAudit | AuditKindDiagnose
	reason  string // PassScheduled | PassAdmin | the alert's rule
	alertID int64
	by      string
}

// pass is one audit or diagnose pass in progress. Guarded by Auditor.mu.
// It is identified by its device, its kind and its start (to the second),
// as its stored row is (edgeproto.KindAuditPassStarted).
type pass struct {
	req      passRequest
	deviceID string
	facts    hygiene.Facts
	plan     []hygiene.Read
	idx      int // the next read of plan
	sections hygiene.Sections
	reads    int
	failed   int
	gap      time.Duration

	startedAt time.Time
	nextAt    time.Time // no read before this
	noSession time.Time // since when the device has had no session (zero = it has one)
	busy      bool      // a read is in flight, or the pass is being set up
	waiting   bool      // a scheduled audit that stepped aside for a high CPU
}

func (p *pass) mode() hygiene.Mode {
	if p.req.kind == edgeproto.AuditKindDiagnose {
		return hygiene.ModeDiagnose
	}
	return hygiene.ModeAudit
}

// What the auditor reads from memory the other loops keep, each a func so a
// test can answer it: none reads the database or sends a device anything.
type (
	// cpuReadings is a device's latest quiet-window CPU sample
	// (LoadRecorder.CPUOf).
	cpuReadings func(deviceID string) (CPUReading, bool)
	// ifaceSnapshots is a device's interface snapshot with its ethernet read
	// (PortStatsCollector.DeviceIfaces).
	ifaceSnapshots func(deviceID string) (DeviceIfaces, bool)
	// portRates is a device's port rates in bit/s (PortStatsCollector.DeviceRates).
	portRates func(deviceID string) map[string]int64
	// capsLookup is a device's capability probe (CapabilityCache.Get).
	capsLookup func(deviceID string) (Caps, bool)
	// selfAddresses are the addresses the NMS's sessions to a device come
	// from (LoginWatch.SelfAddresses).
	selfAddresses func(dev edgeproto.DeviceSpec, now time.Time) []netip.Addr
)

// Auditor runs the scheduled audits, the diagnose passes the alerts ask for
// and the passes an admin requests. It is a collect half built on the seams
// (Seams): the devices and settings come from Config, each read goes through
// Exec, what only central knows — the stored facts a pass judges with, the
// passes on record, the alerts that ask for a diagnose pass — from Audit, and
// each pass is reported to Sink when it starts (edgeproto.KindAuditPassStarted)
// and when it ends, with what it judged (KindAuditPassFinished, one Emit).
type Auditor struct {
	config edgeproto.ConfigSource
	exec   routeros.DeviceExec
	sink   edgeproto.Sink
	source edgeproto.AuditSource

	clock *tierClock
	// collectorPort is the flow collector's listen port (0 = none).
	collectorPort int

	// Seams: the clock, the device's latest quiet-window CPU sample, its
	// interface snapshot and port rates, its capabilities, the addresses the
	// NMS's sessions to it come from, how a read is run (a goroutine; tests
	// run it inline), the startup spread and the polling fence.
	now            func() time.Time
	cpu            cpuReadings
	ifaces         ifaceSnapshots
	rates          portRates
	capsOf         capsLookup
	self           selfAddresses
	spawn          func(func())
	spread         func(deviceID string) time.Duration
	pollingAllowed func() error

	kick chan struct{} // an admin asked: look now

	mu        sync.Mutex
	started   time.Time                          // zero until the first tick
	passes    map[string]*pass                   // device → the pass in progress
	seeded    map[string]bool                    // devices whose audit schedule was set up
	lastAudit map[string]edgeproto.LastAudit     // each device's newest audit that judged something (from Audit, at start)
	triggers  map[string]edgeproto.DiagnoseAlert // device → the open alert owed a diagnose pass
	scannedAt time.Time
	lastLog   map[string]time.Time
}

// NewAuditor builds the auditor on s; Run starts it. cpu supplies the CPU
// samples, ifaces and rates the interface snapshot and the port rates, caps
// the capability probes, watch the addresses the NMS's sessions come from;
// any of them may be nil (the facts they would give stay unknown). now is the
// loop's clock (nil: time.Now).
func NewAuditor(s Seams, cpu cpuReadings, ifaces ifaceSnapshots, rates portRates, caps *CapabilityCache,
	watch *LoginWatch, now func() time.Time) *Auditor {
	if now == nil {
		now = time.Now
	}
	a := &Auditor{
		config: s.Config, exec: s.Exec, sink: s.Sink, source: s.Audit,
		clock:          newTierClock(Schedule()),
		now:            now,
		cpu:            cpu,
		ifaces:         ifaces,
		rates:          rates,
		spawn:          func(f func()) { go f() },
		pollingAllowed: routeros.PollingAllowed,
		kick:           make(chan struct{}, 1),
		passes:         make(map[string]*pass),
		seeded:         make(map[string]bool),
		lastAudit:      make(map[string]edgeproto.LastAudit),
		lastLog:        make(map[string]time.Time),
	}
	if a.cpu == nil {
		a.cpu = func(string) (CPUReading, bool) { return CPUReading{}, false }
	}
	if a.ifaces == nil {
		a.ifaces = func(string) (DeviceIfaces, bool) { return DeviceIfaces{}, false }
	}
	if a.rates == nil {
		a.rates = func(string) map[string]int64 { return nil }
	}
	a.capsOf = func(id string) (Caps, bool) {
		if caps == nil {
			return Caps{}, false
		}
		return caps.Get(id)
	}
	if watch != nil {
		a.self = func(dev edgeproto.DeviceSpec, now time.Time) []netip.Addr {
			return watch.SelfAddresses(dev.Address, dev.APIPort, now)
		}
	}
	a.spread = func(id string) time.Duration {
		return time.Duration(devclass.Phase(id)%uint64(auditStartupSpread/time.Second)) * time.Second
	}
	return a
}

// UseCollectorPort tells the auditor the flow collector's listen port, for
// the rollback text of its findings and alerts. Call before Run.
func (a *Auditor) UseCollectorPort(port int) { a.collectorPort = port }

// Run drives the loop until ctx is done.
func (a *Auditor) Run(ctx context.Context) {
	if !sleepCtx(ctx, auditLoopDelay) {
		return
	}
	for {
		now := a.now()
		wake := a.safeTick(now)
		wait := min(max(wake.Sub(now), 200*time.Millisecond), pollerTick)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-a.kick:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (a *Auditor) safeTick(now time.Time) (wake time.Time) {
	wake = now.Add(pollerTick)
	defer func() {
		if r := recover(); r != nil {
			log.Printf("poller audit: panic in tick: %v\n%s", r, debug.Stack())
		}
	}()
	return a.tick(now)
}

// emit reports obs to the sink. A pass's reports are stored whatever becomes
// of the loop that made them.
func (a *Auditor) emit(obs ...edgeproto.Observation) error {
	if a.sink == nil {
		return errors.New("no sink")
	}
	return a.sink.Emit(context.Background(), nil, obs...)
}

// begun runs once, on the first tick: nothing is running after a restart,
// and the schedule continues from the audits on record.
func (a *Auditor) begun(now time.Time) {
	a.mu.Lock()
	first := a.started.IsZero()
	if first {
		a.started = now
	}
	a.mu.Unlock()
	if !first || a.sink == nil || a.source == nil {
		return
	}
	if err := a.emit(edgeproto.Observation{Kind: edgeproto.KindAuditPassesCutOff, ObservedAt: now,
		Body: edgeproto.AuditPassesCutOff{Detail: "the NMS restarted during the pass"}}); err != nil {
		log.Printf("poller audit: close the passes of the last run: %v", err)
	}
	last, err := a.source.LastAudits()
	if err != nil {
		log.Printf("poller audit: read the last audits: %v", err)
		return
	}
	a.mu.Lock()
	a.lastAudit = last
	a.mu.Unlock()
}

// tick advances every pass by at most one read, starts the passes that are
// due, and returns when the loop should look again.
func (a *Auditor) tick(now time.Time) time.Time {
	a.begun(now)

	wake := now.Add(pollerTick)
	devices, err := a.config.Devices()
	if err != nil {
		log.Printf("poller audit: list devices: %v", err)
		return wake
	}
	a.retain(devices)
	triggers := a.diagnoseTriggers(devices, now)
	for _, dev := range devices {
		trigger, asked := triggers[dev.ID]
		var alert *edgeproto.DiagnoseAlert
		if asked {
			alert = &trigger
		}
		if t := a.tickDevice(dev, alert, now); !t.IsZero() && t.Before(wake) {
			wake = t
		}
	}
	return wake
}

// retain forgets the devices that no longer exist.
func (a *Auditor) retain(devices []edgeproto.DeviceSpec) {
	keep := specIDs(devices)
	a.clock.retain(keep)
	a.mu.Lock()
	for id := range a.seeded {
		if !keep[id] {
			delete(a.seeded, id)
			delete(a.lastAudit, id)
		}
	}
	for id := range a.passes {
		if !keep[id] {
			delete(a.passes, id) // its run row went with the device
		}
	}
	a.mu.Unlock()
}

// runner is the device's link for one read; nil when it has no session.
func (a *Auditor) runner(deviceID string) routeros.Runner {
	if a.exec == nil {
		return nil
	}
	return a.exec.Device(context.Background(), deviceID)
}

// tickDevice is one device's share of a tick. It returns when the device
// needs to be looked at again (zero = at the next regular tick).
func (a *Auditor) tickDevice(dev edgeproto.DeviceSpec, trigger *edgeproto.DiagnoseAlert, now time.Time) time.Time {
	online := dev.Online
	paused := dev.Paused

	// A diagnose pass for an open alert: also — above all — while the CPU
	// is high. A scheduled audit that stepped aside because of it must not
	// keep that pass waiting: it ends with what it has, and makes way.
	if running, waiting := a.inProgress(dev.ID); trigger != nil && (running == "" || waiting) &&
		online && !paused && a.runner(dev.ID) != nil {
		// The alert was owed a pass when the alerts were last read, up to
		// alertScanEvery ago. Whether it still is — an admin's "Diagnose
		// now" may have run since — is asked again here, right before the
		// pass begins: the hourly budget is the device's, whoever asks.
		if !a.owed(*trigger, now) {
			a.dropTrigger(dev.ID)
		} else if a.endWaitingAudit(dev, now) {
			if p, err := a.begin(dev, passRequest{kind: edgeproto.AuditKindDiagnose, reason: trigger.Rule, alertID: trigger.ID}, now); err == nil {
				a.dropTrigger(dev.ID)
				return a.advance(p, dev, now)
			}
		}
	}
	a.mu.Lock()
	p := a.passes[dev.ID]
	a.mu.Unlock()
	if p != nil {
		return a.advance(p, dev, now)
	}

	// The scheduled audit.
	var interval time.Duration
	if online {
		interval = dev.RunInterval(devclass.TierAudit) // 0 while paused
	}
	if interval > 0 {
		a.seed(dev, interval)
	}
	if !a.clock.due(dev.ID, devclass.TierAudit, interval, now) {
		return time.Time{}
	}
	retry := func(d time.Duration) time.Time {
		a.clock.retryAt(dev.ID, devclass.TierAudit, now.Add(d))
		return time.Time{}
	}
	if next, free := a.budget(dev.ID, edgeproto.AuditKindAudit, now); !free {
		a.clock.retryAt(dev.ID, devclass.TierAudit, next)
		return time.Time{}
	}
	if a.runner(dev.ID) == nil {
		return retry(noClientRetry)
	}
	sample, ok := a.cpu(dev.ID)
	switch {
	case !ok || now.Sub(sample.At) > auditCPUFresh:
		return retry(auditNoSampleRetry)
	case sample.CPU >= auditCPULimit:
		a.logThrottled("busy:"+dev.ID, now, "poller audit: %s is at %d %% CPU — its audit waits (the diagnose pass covers a busy device)",
			dev.Name, sample.CPU)
		return retry(auditBusyRetry)
	}
	p, err := a.begin(dev, passRequest{kind: edgeproto.AuditKindAudit, reason: PassScheduled}, now)
	if err != nil {
		log.Printf("poller audit: start the audit of %s: %v", dev.Name, err)
		return retry(auditNoSampleRetry)
	}
	return a.advance(p, dev, now)
}

// seed sets a device's first audit of this process: six hours after its last
// one when the record has it — one hour when that one was partial, the retry
// it would have had without the restart — and never before the start-up
// delay plus the device's share of the spread: a restart must not audit the
// whole fleet at once, nor each device again. The first audit anchors the
// device's audit grid: every later one is due a period of six hours
// (stretched by the device's jitter) after it, whenever the passes in
// between ended.
func (a *Auditor) seed(dev edgeproto.DeviceSpec, interval time.Duration) {
	a.mu.Lock()
	if a.seeded[dev.ID] {
		a.mu.Unlock()
		return
	}
	a.seeded[dev.ID] = true
	last, known := a.lastAudit[dev.ID]
	started := a.started
	a.mu.Unlock()

	at := started.Add(auditStartupDelay + a.spread(dev.ID))
	if known {
		next := devclass.NextRun(last.FinishedAt, interval, a.clock.phase(dev.ID))
		if last.Partial {
			next = last.FinishedAt.Add(auditPartialRetry)
		}
		if next.After(at) {
			at = next
		}
	}
	a.clock.anchorAt(dev.ID, devclass.TierAudit, at)
}

// budget reports whether a pass of kind may start on the device at now, and
// otherwise when: PassBudget after the last one started, whoever asked for
// it and however it ended. Without a record of one — or when the record
// cannot be read — it may start.
func (a *Auditor) budget(deviceID, kind string, now time.Time) (next time.Time, free bool) {
	if a.source == nil {
		return now, true
	}
	last, ok, err := a.source.LastPassStart(deviceID, kind)
	if err != nil || !ok {
		return now, true
	}
	if next = last.Add(PassBudget); now.Before(next) {
		return next, false
	}
	return now, true
}

// NextAllowed is when the next pass of kind may start on the device (now or
// earlier = at once).
func (a *Auditor) NextAllowed(deviceID, kind string, now time.Time) time.Time {
	next, _ := a.budget(deviceID, kind, now)
	return next
}

// Running reports the kind of pass in progress on the device ("" = none).
func (a *Auditor) Running(deviceID string) string {
	kind, _ := a.inProgress(deviceID)
	return kind
}

// inProgress reports the kind of pass in progress on the device ("" = none)
// and whether it is a scheduled audit that stepped aside for a high CPU and
// is doing nothing but wait.
func (a *Auditor) inProgress(deviceID string) (kind string, waiting bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.passes[deviceID]
	if p == nil {
		return "", false
	}
	return p.req.kind, p.waiting && !p.busy
}

// endWaitingAudit ends a scheduled audit that is waiting for the device's
// CPU to drop, so that the diagnose pass — the one that reads a busy device
// — can run: the audit ends with what it has read. It reports whether the
// device is free now: true when there was no pass or the waiting audit was
// ended, false when a pass is in the way that is not just waiting.
func (a *Auditor) endWaitingAudit(dev edgeproto.DeviceSpec, now time.Time) bool {
	a.mu.Lock()
	p := a.passes[dev.ID]
	if p == nil {
		a.mu.Unlock()
		return true
	}
	if !p.waiting || p.busy {
		a.mu.Unlock()
		return false
	}
	p.busy = true // claimed: the loop leaves it alone until it is finished
	a.mu.Unlock()
	a.finish(p, dev, "ended for the diagnose pass: the CPU stayed high", false, now)
	return true
}

// device is the configured device deviceID.
func (a *Auditor) device(deviceID string) (edgeproto.DeviceSpec, error) {
	devices, err := a.config.Devices()
	if err != nil {
		return edgeproto.DeviceSpec{}, err
	}
	for _, d := range devices {
		if d.ID == deviceID {
			return d, nil
		}
	}
	return edgeproto.DeviceSpec{}, errPassNoDevice
}

// Request starts the pass an admin asked for — "Audit now" or "Diagnose
// now" — and returns its start, which is on record when Request returns.
// Unlike a scheduled audit it runs whatever the device's CPU says; it is
// refused while polling is off (routeros.ErrPollersOff), while the device is
// paused (*PassPausedError), without a session (ErrPassNoSession), while
// another pass runs (ErrPassRunning) and within an hour of the device's last
// pass of that kind (*PassBudgetError). A scheduled audit that is only
// waiting for the device's CPU to drop is not "another pass running" for a
// diagnose request: it is ended with what it has read, and the diagnose pass
// begins.
func (a *Auditor) Request(deviceID, kind, user string) (edgeproto.AuditPassStarted, error) {
	if kind != edgeproto.AuditKindAudit && kind != edgeproto.AuditKindDiagnose {
		return edgeproto.AuditPassStarted{}, fmt.Errorf("unknown kind of pass %q", kind)
	}
	if err := a.pollingAllowed(); err != nil {
		return edgeproto.AuditPassStarted{}, err
	}
	dev, err := a.device(deviceID)
	if err != nil {
		return edgeproto.AuditPassStarted{}, err
	}
	now := a.now()
	if dev.Paused && !dev.PausedUntil.IsZero() {
		return edgeproto.AuditPassStarted{}, &PassPausedError{Until: dev.PausedUntil}
	}
	// A scheduled audit that stepped aside for a high CPU holds the device
	// until the CPU drops. The diagnose pass is the one that reads a busy
	// device: a request for it does not wait for that audit, it ends it —
	// once nothing else stands in the request's way.
	running, waiting := a.inProgress(deviceID)
	yields := waiting && kind == edgeproto.AuditKindDiagnose
	if running != "" && !yields {
		return edgeproto.AuditPassStarted{}, ErrPassRunning
	}
	if next, free := a.budget(deviceID, kind, now); !free {
		return edgeproto.AuditPassStarted{}, &PassBudgetError{Kind: kind, Next: next}
	}
	if !dev.Online || a.runner(deviceID) == nil {
		return edgeproto.AuditPassStarted{}, ErrPassNoSession
	}
	if yields && !a.endWaitingAudit(dev, now) {
		return edgeproto.AuditPassStarted{}, ErrPassRunning // the audit went on meanwhile
	}
	a.begun(now)
	p, err := a.begin(dev, passRequest{kind: kind, reason: PassAdmin, by: user}, now)
	if err != nil {
		return edgeproto.AuditPassStarted{}, err
	}
	select {
	case a.kick <- struct{}{}:
	default:
	}
	return edgeproto.AuditPassStarted{Kind: kind, Reason: PassAdmin, RequestedBy: user,
		StartedAt: p.startedAt.UTC().Truncate(time.Second)}, nil
}

// begin sets a pass up: the facts the NMS has about the device, the plan,
// the pace, and its start on record. The first read is the next advance's.
func (a *Auditor) begin(dev edgeproto.DeviceSpec, req passRequest, now time.Time) (*pass, error) {
	p := &pass{req: req, deviceID: dev.ID, busy: true, startedAt: now, nextAt: now, sections: hygiene.Sections{}}
	a.mu.Lock()
	if a.passes[dev.ID] != nil {
		a.mu.Unlock()
		return nil, ErrPassRunning
	}
	a.passes[dev.ID] = p
	a.mu.Unlock()

	facts := a.facts(dev, now)
	err := a.emit(edgeproto.Observation{Kind: edgeproto.KindAuditPassStarted, Subject: dev.ID, ObservedAt: now,
		Body: edgeproto.AuditPassStarted{Kind: req.kind, Reason: req.reason, AlertID: req.alertID,
			RequestedBy: req.by, StartedAt: now}})

	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		delete(a.passes, dev.ID)
		return nil, err
	}
	p.facts = facts
	p.plan = hygiene.Plan(p.mode())
	p.gap = passGap(dev.BudgetClass, req.kind)
	p.busy = false
	return p, nil
}

// advance gives a pass its next step when its time has come: at most one
// read. It returns when the pass wants to be looked at again.
func (a *Auditor) advance(p *pass, dev edgeproto.DeviceSpec, now time.Time) time.Time {
	a.mu.Lock()
	if p.busy {
		a.mu.Unlock()
		return now.Add(time.Second)
	}
	switch {
	case dev.Paused:
		a.mu.Unlock()
		a.finish(p, dev, "polling of the device was paused during the pass", true, now)
		return time.Time{}
	case now.Sub(p.startedAt) > passMaxDuration:
		a.mu.Unlock()
		a.finish(p, dev, "the pass was ended after "+passMaxDuration.String()+" without finishing", false, now)
		return time.Time{}
	case now.Before(p.nextAt):
		at := p.nextAt
		a.mu.Unlock()
		return at
	}
	// A scheduled audit steps aside while the CPU is high, and while protect
	// mode backs off from the device: the reads it has made stand, the rest
	// waits. (An admin's audit and every diagnose pass go on — that is what
	// they are for.)
	if p.req.reason == PassScheduled {
		if s, ok := a.cpu(dev.ID); dev.Protect.Protected() || (ok && now.Sub(s.At) <= auditCPUFresh && s.CPU >= auditCPULimit) {
			p.waiting, p.nextAt = true, now.Add(auditHoldRetry)
			at := p.nextAt
			a.mu.Unlock()
			return at
		}
	}
	p.waiting = false
	read := a.nextReadLocked(p)
	if read == nil {
		a.mu.Unlock()
		a.finish(p, dev, "", false, now)
		return time.Time{}
	}
	p.busy = true
	a.mu.Unlock()

	a.spawn(func() { a.step(p, dev, *read) })

	a.mu.Lock()
	defer a.mu.Unlock()
	if p.busy {
		return now.Add(time.Second)
	}
	return p.nextAt
}

// nextReadLocked returns the next read of the pass that applies to its
// device, or nil when the plan is through. The reads that do not apply
// (Read.When) are recorded as skipped: they cost the device nothing. a.mu
// held.
func (a *Auditor) nextReadLocked(p *pass) *hygiene.Read {
	for p.idx < len(p.plan) {
		r := p.plan[p.idx]
		if r.When == nil || r.When(p.facts, p.sections) {
			return &r
		}
		p.sections[r.Key] = hygiene.Section{State: hygiene.StateSkipped}
		p.idx++
	}
	return nil
}

// step sends one read and records the answer; after the last read of the
// plan the pass is finished at once.
func (a *Auditor) step(p *pass, dev edgeproto.DeviceSpec, read hygiene.Read) {
	recorded := false // the read's answer is in the pass, and the pass is past it
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		log.Printf("poller audit: panic reading %s from %s: %v\n%s", read.Command, dev.Name, r, debug.Stack())
		// The pass must get past this read: left where it is, it would send
		// the same command — and log the same panic — at every look until
		// its time limit. The read counts as failed, the next look goes on
		// with the plan, and the pass ends as partial.
		a.mu.Lock()
		if !recorded && a.passes[dev.ID] == p {
			p.sections[read.Key] = hygiene.Section{State: routeros.ConfigFailed, Error: fmt.Sprintf("internal error: %v", r)}
			p.reads++
			p.failed++
			p.idx++
		}
		p.busy, p.nextAt = false, a.now().Add(p.gap)
		a.mu.Unlock()
	}()
	run := a.runner(dev.ID)
	if run == nil {
		// No session: the pool redials on its own schedule; the pass waits
		// for it, but not for ever.
		now := a.now()
		a.mu.Lock()
		if p.noSession.IsZero() {
			p.noSession = now
		}
		gone := now.Sub(p.noSession) >= passNoSessionLimit
		p.busy, p.nextAt = false, now.Add(noClientRetry)
		a.mu.Unlock()
		if gone {
			a.finish(p, dev, "the device had no API session for "+passNoSessionLimit.String(), false, now)
		}
		return
	}
	reply := routeros.ReadConfig(run, read.ConfigRead)
	end := a.now()
	through := func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		p.noSession = time.Time{}
		p.sections[read.Key] = hygiene.SectionOf(read, reply)
		p.reads++
		if reply.State == routeros.ConfigFailed {
			p.failed++
		}
		p.idx++
		recorded = true
		p.busy, p.nextAt = false, end.Add(p.gap)
		return a.nextReadLocked(p) == nil
	}()
	if through {
		a.finish(p, dev, "", false, end)
	}
}

// storedFinding is what a pass keeps of a finding with its run.
type storedFinding struct {
	Kind     string `json:"kind"`
	Severity string `json:"severity"`
	Title    string `json:"title"`
	Detail   string `json:"detail"`
}

// finish ends a pass: what it read is judged and reported — the pass's end,
// its findings and, for a complete audit, the configuration it read, in one
// observation — and, for an audit, the next one is scheduled. abort ends it
// without judging anything (the device was paused).
func (a *Auditor) finish(p *pass, dev edgeproto.DeviceSpec, detail string, abort bool, now time.Time) {
	a.mu.Lock()
	if a.passes[dev.ID] != p {
		a.mu.Unlock()
		return // ended already
	}
	delete(a.passes, dev.ID)
	sections, facts := p.sections, p.facts
	reads, failed, done := p.reads, p.failed, p.idx >= len(p.plan)
	a.mu.Unlock()

	name := dev.Name
	run := edgeproto.AuditPassFinished{Kind: p.req.kind, StartedAt: p.startedAt, FinishedAt: now,
		Reads: reads, FailedReads: failed, Detail: detail, Findings: "[]"}
	switch {
	case abort || reads == 0:
		// Nothing was judged: every finding stays as it was.
		run.Status = edgeproto.AuditAborted
		if run.Detail == "" {
			run.Detail = "no read was made"
		}
	default:
		facts.Now = now
		res := hygiene.Evaluate(p.mode(), sections, facts)
		run.Judged, run.Evaluated, run.Shared = true, res.Evaluated, res.Shared
		kept := make([]storedFinding, 0, len(res.Findings))
		for _, f := range res.Findings {
			found := edgeproto.AuditFinding{Kind: f.Kind, Severity: f.Severity, Title: f.Title, Detail: f.Detail,
				Explanation: f.Explanation, Foreign: f.Foreign}
			for _, step := range f.Fix {
				found.Fix = append(found.Fix, edgeproto.AuditFixStep{Text: step.Text, Commands: step.Commands,
					ReadOnly: step.ReadOnly, Window: step.Window})
			}
			run.Found = append(run.Found, found)
			kept = append(kept, storedFinding{Kind: f.Kind, Severity: f.Severity, Title: f.Title, Detail: f.Detail})
		}
		if b, err := json.Marshal(kept); err == nil {
			run.Findings = string(b)
		}
		run.Checks = hygiene.ChecksJSON(res.Checks)
		if rt := hygiene.RuntimeOf(sections, now); rt.CPUForwarded != nil {
			run.Runtime = rt.JSON()
		}
		run.Status = edgeproto.AuditPartial
		if done && failed == 0 {
			run.Status = edgeproto.AuditComplete
		}
		if run.Detail == "" && failed > 0 {
			run.Detail = fmt.Sprintf("%d of %d reads failed (%s)", failed, reads, strings.Join(sections.Failed(), ", "))
		}
		if facts.RoleMissing {
			// The pass says what it left alone.
			note := "the checks that depend on the device's role were not made: " + facts.RoleReason
			if run.Detail != "" {
				note = run.Detail + "; " + note
			}
			run.Detail = note
		}
		// The snapshot is the device's configuration as a whole audit read
		// it. Without the role, the reads only a switch or an access point
		// gets were not sent: what was read is judged, and is not stored as
		// the whole (the hash would move, and move back with the next audit).
		// It is stored only when it differs from the device's newest one.
		if p.req.kind == edgeproto.AuditKindAudit && run.Status == edgeproto.AuditComplete && !facts.RoleMissing {
			if snap, complete := hygiene.SnapshotOf(sections); complete {
				run.Hash = snap.Hash()
				run.Snapshot = &edgeproto.AuditSnapshot{JSON: snap.JSON(), ROSVersion: dev.Version}
			}
		}
		worst := res.Worst()
		if worst == "" {
			worst = "none"
		}
		what := "audit"
		if p.req.kind == edgeproto.AuditKindDiagnose {
			what = "diagnose pass"
		}
		log.Printf("poller audit: %s of %s (%s): %s, %d reads, %d findings (worst: %s)",
			what, name, p.req.reason, run.Status, reads, len(res.Findings), worst)
	}
	if err := a.emit(edgeproto.Observation{Kind: edgeproto.KindAuditPassFinished, Subject: dev.ID, ObservedAt: run.FinishedAt,
		Body: run}); err != nil {
		log.Printf("poller audit: store the pass of %s: %v", name, err)
	}
	if run.Status == edgeproto.AuditAborted {
		log.Printf("poller audit: pass of %s (%s) aborted: %s", name, p.req.reason, run.Detail)
	}

	if p.req.kind != edgeproto.AuditKindAudit {
		return
	}
	// When this device is audited next.
	switch run.Status {
	case edgeproto.AuditComplete:
		a.mu.Lock()
		a.lastAudit[dev.ID] = edgeproto.LastAudit{FinishedAt: now}
		a.mu.Unlock()
		a.clock.ran(dev.ID, devclass.TierAudit, dev.Cadence[devclass.TierAudit], now)
	case edgeproto.AuditPartial:
		a.clock.retryAt(dev.ID, devclass.TierAudit, now.Add(auditPartialRetry))
	default:
		if p.req.reason == PassScheduled {
			a.clock.retryAt(dev.ID, devclass.TierAudit, now.Add(auditBusyRetry))
		}
	}
}

// diagnoseTriggers returns, per device, the open alert that is owed a
// diagnose pass now: an alert that asks for one (AuditSource.DiagnoseAlerts),
// or a protect-mode episode (DeviceSpec.Protect, from its start), that no
// pass has answered yet — none that judged something started since the
// alert opened — on a device whose hourly budget is free. One pass per
// episode; an alert that opens within the hour of the last pass gets its own
// once the hour is over, if it is still open then. Asked every
// alertScanEvery; between scans the last answer stands.
func (a *Auditor) diagnoseTriggers(devices []edgeproto.DeviceSpec, now time.Time) map[string]edgeproto.DiagnoseAlert {
	a.mu.Lock()
	if !a.scannedAt.IsZero() && now.Sub(a.scannedAt) < alertScanEvery && !now.Before(a.scannedAt) {
		out := a.triggers
		a.mu.Unlock()
		return out
	}
	a.scannedAt = now
	a.mu.Unlock()

	out := map[string]edgeproto.DiagnoseAlert{}
	var open []edgeproto.DiagnoseAlert
	if a.source != nil {
		var err error
		if open, err = a.source.DiagnoseAlerts(); err != nil {
			log.Printf("poller audit: list the open alerts: %v", err)
		}
	}
	known := specIDs(devices)
	for _, al := range open { // oldest first
		if !known[al.DeviceID] {
			continue
		}
		if _, taken := out[al.DeviceID]; taken {
			continue
		}
		if a.owed(al, now) {
			out[al.DeviceID] = al
		}
	}
	// A device protect mode backs off from is owed a pass too, once per
	// episode (design 4.5: "the diagnose pass runs once on entry"): the
	// episode is answered by a pass started since it began, as an alert is.
	for _, d := range devices {
		if !d.Protect.Protected() || d.Protect.Since.IsZero() {
			continue
		}
		if _, taken := out[d.ID]; taken {
			continue
		}
		episode := edgeproto.DiagnoseAlert{Rule: PassProtectMode, DeviceID: d.ID, FirstAt: d.Protect.Since}
		if a.owed(episode, now) {
			out[d.ID] = episode
		}
	}
	a.mu.Lock()
	a.triggers = out
	a.mu.Unlock()
	return out
}

// owed reports whether an open alert is owed a diagnose pass at now: no pass
// that judged something has started since the alert opened (or that cannot
// be told), and the device's hourly budget is free. It is asked when the
// alerts are read and again right before the pass begins.
func (a *Auditor) owed(al edgeproto.DiagnoseAlert, now time.Time) bool {
	if a.source == nil {
		return false
	}
	last, ok, err := a.source.LastJudgedPassStart(al.DeviceID, edgeproto.AuditKindDiagnose)
	if err != nil || (ok && !last.Before(al.FirstAt)) {
		return false // answered already (or cannot tell)
	}
	_, free := a.budget(al.DeviceID, edgeproto.AuditKindDiagnose, now)
	return free
}

// dropTrigger forgets the alert that asked for a pass on the device until
// the alerts are read again: its pass has begun, or it is not owed one.
func (a *Auditor) dropTrigger(deviceID string) {
	a.mu.Lock()
	delete(a.triggers, deviceID)
	a.mu.Unlock()
}

// auditLogEvery bounds how often the same waiting audit is logged: a device
// that stays busy for a day is retried every ten minutes, and said so once
// an hour.
const auditLogEvery = time.Hour

// logThrottled logs at most once per auditLogEvery per key.
func (a *Auditor) logThrottled(key string, now time.Time, format string, args ...any) {
	a.mu.Lock()
	last, seen := a.lastLog[key]
	if seen && now.Sub(last) < auditLogEvery && !now.Before(last) {
		a.mu.Unlock()
		return
	}
	a.lastLog[key] = now
	a.mu.Unlock()
	log.Printf(format, args...)
}
