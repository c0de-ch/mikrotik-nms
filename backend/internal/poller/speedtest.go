package poller

import (
	"context"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/devsched"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// defaultSpeedTestInterval is the cycle period when the admin hasn't
// configured speedtest_interval. Speed tests are heavyweight (real downloads
// that saturate a WAN for many seconds), so the default is deliberately long.
const defaultSpeedTestInterval = 6 * time.Hour

// speedTestStartupDelay holds the first scheduled cycle back after backend
// start so every deploy/restart doesn't trigger a download burst; run-now
// covers immediate needs.
const speedTestStartupDelay = 10 * time.Minute

// speedTestFetchTimeout bounds one /tool/fetch download on its dedicated
// connection.
const speedTestFetchTimeout = 120 * time.Second

// SpeedTestPoller runs the configured speed tests on a schedule: a /tool/fetch
// download executed ON the RouterOS device, measured from the device's own
// downloaded/duration progress fields. It is a collect half built on the
// seams: the tests and devices come from Config, each run has a session of its
// own through Dedicated, and its outcome is reported to Sink as one
// KindSpeedTestRun, whose apply half stores the sample (speed_samples) and
// then broadcasts it on connectivity.speed.
//
// Tests run SEQUENTIALLY (one device at a time) so parallel downloads don't
// skew each other's results, and each uses a one-shot dedicated session: a
// download can take 60-120s, and on the pooled session every other poller's
// command would wait behind it, past its own deadline.
//
// A test the per-device scheduler's slow lane has no room for yet — a device
// runs one speed test per 30 minutes, so the second test of a device (another
// source address) is always refused right after the first — is put off, not
// skipped: the loop runs it when the lane says it may be asked again, between
// the cycles. Skipped until the next cycle it would be refused there the same
// way, and never run.
type SpeedTestPoller struct {
	config    edgeproto.ConfigSource
	dedicated routeros.DedicatedExec
	sink      edgeproto.Sink
	interval  time.Duration
	now       func() time.Time
	// settle is the pause between two tests of a pass.
	settle time.Duration
}

// speedTestSettle lets the line settle between two tests.
const speedTestSettle = 2 * time.Second

// speedTestRetryFloor is the least a put-off test waits before it is asked
// for again, whatever the slow lane said.
const speedTestRetryFloor = 5 * time.Second

// NewSpeedTestPoller builds the loop on s; Run starts it. interval is the
// cycle period while speedtest_interval is unset, now the loop's clock (nil:
// time.Now).
func NewSpeedTestPoller(s Seams, interval time.Duration, now func() time.Time) *SpeedTestPoller {
	if now == nil {
		now = time.Now
	}
	return &SpeedTestPoller{config: s.Config, dedicated: s.Dedicated, sink: s.Sink, interval: interval, now: now,
		settle: speedTestSettle}
}

// currentInterval reads the runtime-tunable speedtest_interval (seconds),
// falling back to the constructed interval. Re-read each cycle so a Settings
// change applies without a backend restart. Parsed values are clamped to
// 300..604800 (5 minutes to a week): anything more frequent would keep the
// WAN saturated, anything longer (or a huge pasted number) would overflow
// into a useless or negative timer.
func (sp *SpeedTestPoller) currentInterval() time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(sp.config.Setting("speedtest_interval"))); err == nil {
		return time.Duration(min(max(n, 300), 604800)) * time.Second
	}
	return sp.interval
}

func (sp *SpeedTestPoller) Run(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(speedTestStartupDelay):
	}
	for {
		pending := sp.safePoll(ctx)
		// Until the next cycle: the tests the slow lane put off, each when it
		// may be asked again.
		cycle := time.NewTimer(sp.currentInterval())
		for waiting := true; waiting; {
			var retry *time.Timer
			var due <-chan time.Time
			if at, ok := earliestPutOff(pending); ok {
				retry = time.NewTimer(max(at.Sub(sp.now()), 0))
				due = retry.C
			}
			select {
			case <-ctx.Done():
				cycle.Stop()
				if retry != nil {
					retry.Stop()
				}
				return
			case <-cycle.C:
				waiting = false
			case <-due:
				pending = sp.safeRunDue(ctx, pending)
			}
			if retry != nil {
				retry.Stop()
			}
		}
		for _, p := range pending {
			// The cycle that begins now asks for it again.
			log.Printf("speedtest: %s not run in this cycle: the device had no room for it before the next", p.test.ID)
		}
	}
}

// putOff is a test the slow lane had no room for yet, and when it may be
// asked again.
type putOff struct {
	test edgeproto.SpeedTestSpec
	at   time.Time
}

// earliestPutOff is when the first of pending may be asked again.
func earliestPutOff(pending []putOff) (at time.Time, ok bool) {
	for _, p := range pending {
		if !ok || p.at.Before(at) {
			at, ok = p.at, true
		}
	}
	return at, ok
}

func (sp *SpeedTestPoller) safePoll(ctx context.Context) (pending []putOff) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("speedtest: panic: %v", r)
		}
	}()
	return sp.poll(ctx)
}

// safeRunDue is runDue with a panic guard: a panic drops what was pending
// (the next cycle asks for every test again).
func (sp *SpeedTestPoller) safeRunDue(ctx context.Context, pending []putOff) (still []putOff) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("speedtest: panic: %v", r)
			still = nil
		}
	}()
	return sp.runDue(ctx, pending)
}

// poll runs every configured test once, one after the other, and returns the
// ones the slow lane put off.
func (sp *SpeedTestPoller) poll(ctx context.Context) (pending []putOff) {
	tests, err := sp.config.SpeedTests()
	if err != nil {
		log.Printf("speedtest: list tests: %v", err)
		return nil
	}
	if len(tests) == 0 {
		return nil // nothing configured — keep the idle cycle free of any device traffic
	}
	return sp.runTests(ctx, tests)
}

// runDue runs the tests of pending that may be asked again by now and
// returns the ones still waiting — those not yet due, and those put off
// again. A test deleted or disabled since is dropped.
func (sp *SpeedTestPoller) runDue(ctx context.Context, pending []putOff) (still []putOff) {
	now := sp.now()
	var due []edgeproto.SpeedTestSpec
	for _, p := range pending {
		if p.at.After(now) {
			still = append(still, p)
		} else {
			due = append(due, p.test)
		}
	}
	if len(due) == 0 {
		return still
	}
	tests, err := sp.config.SpeedTests()
	if err != nil {
		log.Printf("speedtest: list tests: %v", err)
		return still // the next cycle asks for them again
	}
	current := make(map[string]edgeproto.SpeedTestSpec, len(tests))
	for _, test := range tests {
		current[test.ID] = test
	}
	var run []edgeproto.SpeedTestSpec
	for _, test := range due {
		if cur, ok := current[test.ID]; ok {
			run = append(run, cur) // as it is configured now
		}
	}
	return append(still, sp.runTests(ctx, run)...)
}

// runTests runs tests one after the other and returns the ones the slow lane
// put off, with when each may be asked again.
func (sp *SpeedTestPoller) runTests(ctx context.Context, tests []edgeproto.SpeedTestSpec) (pending []putOff) {
	ran := 0
	for _, test := range tests {
		select {
		case <-ctx.Done():
			return pending
		default:
		}
		// A scheduled download from a paused device is skipped without a
		// sample (paused time is a gap, not an error); the API refuses a
		// run-now with 409 meanwhile. So is one from a device in protect
		// mode: it runs no slow-lane session (design 4.5).
		if dev, err := sp.device(test.DeviceID); err == nil && dev != nil && dev.Paused {
			pauseLog.skipUntil("speed tests", dev.ID, dev.Name, dev.PausedUntil)
			continue
		} else if err == nil && dev != nil && dev.Protect.Protected() {
			pauseLog.skipProtected("speed tests", dev.ID, dev.Name, dev.Protect)
			continue
		}
		if ran > 0 {
			time.Sleep(sp.settle) // let the line settle between tests
		}
		if later := sp.safeRunTest(ctx, test); later > 0 {
			pending = append(pending, putOff{test: test, at: sp.now().Add(later)})
		}
		ran++
	}
	return pending
}

// device is deviceID as Config describes it now; nil when there is no such
// device. An error means the list could not be read.
func (sp *SpeedTestPoller) device(deviceID string) (*edgeproto.DeviceSpec, error) {
	devices, err := sp.config.Devices()
	if err != nil {
		return nil, err
	}
	for i := range devices {
		if devices[i].ID == deviceID {
			return &devices[i], nil
		}
	}
	return nil, nil
}

// safeRunTest runs one test with a panic guard so a single bad test can't
// abort the rest of the cycle, and reports what came of it. The shared run
// guard keeps a scheduled run from overlapping an API run-now download for
// the same test. later > 0: the slow lane had no room for the test yet, and
// says when it may be asked again.
func (sp *SpeedTestPoller) safeRunTest(ctx context.Context, test edgeproto.SpeedTestSpec) (later time.Duration) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("speedtest: panic running test %s: %v", test.ID, r)
			later = 0
		}
	}()
	if !TryBeginRun("speedtest:" + test.ID) {
		log.Printf("speedtest: %s already running, skipping this cycle", test.ID)
		return 0
	}
	defer EndRun("speedtest:" + test.ID)

	// Asked again, after the pause between tests: the device as it is now.
	dev, err := sp.device(test.DeviceID)
	if err != nil {
		// Nothing is known of the device, so there is nothing to report.
		log.Printf("speedtest: list devices for test %s: %v", test.ID, err)
		return 0
	}
	run, refused := measureSpeed(ctx, sp.dedicated, test, dev)
	if refused != nil {
		// The slow lane said no: no download was tried, so there is no
		// sample. Its limits free up — the test is put off until then;
		// protect mode says nothing of when — the next cycle asks again.
		var busy *devsched.BusyError
		if errors.As(refused, &busy) {
			later = max(busy.RetryAfter, speedTestRetryFloor)
			log.Printf("speedtest: %s put off for %s: %v", test.ID, later.Round(time.Second), refused)
			return later
		}
		log.Printf("speedtest: %s not run: %v", test.ID, refused)
		return 0
	}
	// What was measured is stored even while the loop is stopping.
	if err := sp.sink.Emit(context.WithoutCancel(ctx), nil, edgeproto.Observation{
		Kind: edgeproto.KindSpeedTestRun, Subject: test.ID, ObservedAt: sp.now().UTC(), Body: run,
	}); err != nil {
		log.Printf("speedtest: store sample for test %s: %v", test.ID, err)
	}
	return 0
}

// measureSpeed runs test once, on a session of its own to dev, and says what
// came of it; dev nil means there is no such device. Failures — a missing or
// offline device, no session, a fetch trap, timeout or unfinished download —
// come back as a run without a figure (Mbps nil, Error set), so the time
// series shows why it has a hole. The scheduled loop and the API's run-now
// (RunSpeedTest) measure through it alike. refused is non-nil when the
// per-device scheduler's slow lane did not let the session open (its limits,
// protect mode): no measurement was attempted, and no run should be kept.
func measureSpeed(ctx context.Context, exec routeros.DedicatedExec, test edgeproto.SpeedTestSpec,
	dev *edgeproto.DeviceSpec) (run edgeproto.SpeedTestRun, refused error) {
	run = edgeproto.SpeedTestRun{DeviceID: test.DeviceID}
	if dev == nil {
		run.Error = "device no longer exists"
		return run, nil
	}
	if !dev.Online {
		run.Error = "device is " + dev.Status
		return run, nil
	}

	link, end, err := exec.Dedicated(ctx, test.DeviceID, speedTestFetchTimeout)
	if slowRefusal(err) {
		return run, err
	}
	if err != nil {
		run.Error = err.Error()
		return run, nil
	}
	defer end()

	res, err := routeros.FetchSpeedTest(link, test.URL, test.SrcAddress)
	if err != nil {
		run.Error = err.Error()
		return run, nil
	}
	run.Mbps = res.Mbps
	run.Bytes = res.Bytes
	run.DurationMs = res.DurationMs
	return run, nil
}

// slowRefusal reports the per-device scheduler refusing a slow-lane session
// (its limits, protect mode): nothing was sent, and nothing is to be
// recorded.
func slowRefusal(err error) bool {
	return devsched.IsBusy(err) || devsched.IsProtected(err)
}
