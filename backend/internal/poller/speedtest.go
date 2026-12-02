package poller

import (
	"context"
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
type SpeedTestPoller struct {
	config    edgeproto.ConfigSource
	dedicated routeros.DedicatedExec
	sink      edgeproto.Sink
	interval  time.Duration
	now       func() time.Time
}

// NewSpeedTestPoller builds the loop on s; Run starts it. interval is the
// cycle period while speedtest_interval is unset, now the loop's clock (nil:
// time.Now).
func NewSpeedTestPoller(s Seams, interval time.Duration, now func() time.Time) *SpeedTestPoller {
	if now == nil {
		now = time.Now
	}
	return &SpeedTestPoller{config: s.Config, dedicated: s.Dedicated, sink: s.Sink, interval: interval, now: now}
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
	sp.safePoll(ctx)

	for {
		timer := time.NewTimer(sp.currentInterval())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			sp.safePoll(ctx)
		}
	}
}

func (sp *SpeedTestPoller) safePoll(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("speedtest: panic: %v", r)
		}
	}()
	sp.poll(ctx)
}

func (sp *SpeedTestPoller) poll(ctx context.Context) {
	tests, err := sp.config.SpeedTests()
	if err != nil {
		log.Printf("speedtest: list tests: %v", err)
		return
	}
	if len(tests) == 0 {
		return // nothing configured — keep the idle cycle free of any device traffic
	}

	ran := 0
	for _, test := range tests {
		select {
		case <-ctx.Done():
			return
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
			time.Sleep(2 * time.Second) // let the line settle between tests
		}
		sp.safeRunTest(ctx, test)
		ran++
	}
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
// the same test.
func (sp *SpeedTestPoller) safeRunTest(ctx context.Context, test edgeproto.SpeedTestSpec) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("speedtest: panic running test %s: %v", test.ID, r)
		}
	}()
	if !TryBeginRun("speedtest:" + test.ID) {
		log.Printf("speedtest: %s already running, skipping this cycle", test.ID)
		return
	}
	defer EndRun("speedtest:" + test.ID)

	// Asked again, after the pause between tests: the device as it is now.
	dev, err := sp.device(test.DeviceID)
	if err != nil {
		// Nothing is known of the device, so there is nothing to report.
		log.Printf("speedtest: list devices for test %s: %v", test.ID, err)
		return
	}
	run, refused := measureSpeed(ctx, sp.dedicated, test, dev)
	if refused != nil {
		// The slow lane said no (its limits, protect mode): no download was
		// tried, so there is no sample — the next cycle asks again.
		log.Printf("speedtest: %s not run: %v", test.ID, refused)
		return
	}
	// What was measured is stored even while the loop is stopping.
	if err := sp.sink.Emit(context.WithoutCancel(ctx), nil, edgeproto.Observation{
		Kind: edgeproto.KindSpeedTestRun, Subject: test.ID, ObservedAt: sp.now().UTC(), Body: run,
	}); err != nil {
		log.Printf("speedtest: store sample for test %s: %v", test.ID, err)
	}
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
