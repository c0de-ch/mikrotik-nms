package poller

import (
	"context"
	"log"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// defaultOfflineThreshold is how long a device may stay unreachable before it's
// reported offline, when the admin hasn't configured offline_threshold_seconds.
const defaultOfflineThreshold = 120 * time.Second

// Liveness check timing: each check is two TCP connects of livenessTimeout,
// livenessRetryGap apart, so a single dropped packet does not register as the
// device being down.
const (
	livenessTimeout  = 3 * time.Second
	livenessRetryGap = 400 * time.Millisecond
)

// LivenessRecorder is what the liveness check tells the device-load recorder
// (LoadRecorder.NoteLiveness): which minutes the device was reachable in.
type LivenessRecorder interface {
	NoteLiveness(deviceID string, t time.Time, ok bool)
}

// Enricher is the info pass as the liveness check uses it: a device it has
// never had details of is read at once (InfoPoller.Enrich).
type Enricher interface {
	Enrich(ctx context.Context, dev edgeproto.DeviceSpec)
}

// backoffResetter ends a device's reconnect backoff (Pool.ResetBackoff in the
// monolith): it hands no session out.
type backoffResetter func(deviceID string)

// LivenessPoller is the liveness check: every health interval, for every
// device — paused or not —, a plain TCP connect to the API port that bypasses
// the RouterOS session (Reach), so it never contends with the heavier
// pollers and does not flap on transient API slowness. Each result is
// reported to Sink as one KindLivenessChecked, whose apply half owns the
// device's status (online, not responding within the grace period, offline
// after it).
//
// It is a collect half built on the seams: the devices and the grace period
// come from Config, the connect goes through Reach, what it found through
// Sink. When a device answers again after it was reported down, the pool's
// reconnect backoff ends (resetBackoff), so the other loops need not wait out
// up to ten minutes of it; and a device it reaches whose details the info
// pass never stored is enriched at once — unless its polling is paused.
type LivenessPoller struct {
	config edgeproto.ConfigSource
	reach  routeros.DeviceReach
	sink   edgeproto.Sink

	load         LivenessRecorder // nil: nothing is recorded
	info         Enricher         // nil: no device is enriched
	resetBackoff backoffResetter  // nil: nothing to reset
	// closeSession ends a device's session after a panic in its check.
	closeSession sessionCloser

	interval time.Duration
	reg      *ScheduleRegistry
	// now is the loop's clock (a test seam); retryGap the pause between the
	// two connects (a test seam).
	now      func() time.Time
	retryGap time.Duration
}

// NewLivenessPoller builds the liveness check on s, run every interval. load,
// info, resetBackoff and closeSession may be nil; now is the loop's clock
// (nil: time.Now).
func NewLivenessPoller(s Seams, interval time.Duration, load LivenessRecorder, info Enricher,
	resetBackoff func(deviceID string), closeSession func(deviceID string), now func() time.Time) *LivenessPoller {
	if now == nil {
		now = time.Now
	}
	return &LivenessPoller{
		config: s.Config, reach: s.Reach, sink: s.Sink,
		load: load, info: info, resetBackoff: resetBackoff, closeSession: closeSession,
		interval: interval, reg: Schedule(), now: now, retryGap: livenessRetryGap,
	}
}

// Run checks every device at once, then every interval, until ctx is done.
func (p *LivenessPoller) Run(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	p.pass(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.pass(ctx)
		}
	}
}

// pass checks every device once, one after the other. Deleted devices leave
// the schedule the device page shows.
func (p *LivenessPoller) pass(ctx context.Context) {
	devices, err := p.config.Devices()
	if err != nil {
		log.Printf("poller: list devices: %v", err)
		return
	}
	p.reg.Retain(specIDs(devices))
	for _, dev := range devices {
		if ctx.Err() != nil {
			return
		}
		p.safeCheck(ctx, dev)
	}
}

func (p *LivenessPoller) safeCheck(ctx context.Context, dev edgeproto.DeviceSpec) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("poller: panic polling %s (%s): %v\n%s", dev.Name, dev.ID, r, debug.Stack())
			if p.closeSession != nil {
				p.closeSession(dev.ID)
			}
		}
	}()
	p.check(ctx, dev)
}

// check is one device's liveness check.
func (p *LivenessPoller) check(ctx context.Context, dev edgeproto.DeviceSpec) {
	err := p.connect(ctx, dev.ID)
	if p.load != nil {
		p.load.NoteLiveness(dev.ID, p.now(), err == nil)
	}
	body := edgeproto.LivenessChecked{Reachable: err == nil}
	if err != nil {
		body.Error, body.OfflineAfter = err.Error(), p.offlineThreshold()
	} else if !dev.Online && p.resetBackoff != nil {
		// The API port answers again after the device was reported down:
		// the pool must not make the pollers wait out a reconnect backoff
		// that grew (up to ten minutes) while it was away.
		p.resetBackoff(dev.ID)
	}
	// What was found is stored even while the loop is stopping.
	if emitErr := p.sink.Emit(context.WithoutCancel(ctx), nil, edgeproto.Observation{
		Kind: edgeproto.KindLivenessChecked, Subject: dev.ID, ObservedAt: p.now().UTC(), Body: body,
	}); emitErr != nil {
		log.Printf("poller: store liveness of %s: %v", dev.Name, emitErr)
	}
	if !body.Reachable {
		return
	}
	// A device the info pass never read (freshly added) is read now instead
	// of up to a full info interval later — unless its polling is paused:
	// then only this check runs. (A device that has details but no class yet
	// is picked up by the info loop's next tick.)
	if !dev.HasDetails && !dev.Paused && p.info != nil {
		p.info.Enrich(ctx, dev)
	}
}

// connect does the check's two connects at most.
func (p *LivenessPoller) connect(ctx context.Context, deviceID string) error {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if err = p.reach.Reach(ctx, deviceID, livenessTimeout); err == nil {
			return nil
		}
		time.Sleep(p.retryGap)
	}
	return err
}

// offlineThreshold is the runtime-tunable grace period
// (offline_threshold_seconds), read at each failed check so a Settings change
// applies without a restart; the default when it is unset or not a positive
// number of seconds.
func (p *LivenessPoller) offlineThreshold() time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(p.config.Setting("offline_threshold_seconds")))
	if err != nil || n <= 0 {
		return defaultOfflineThreshold
	}
	return time.Duration(n) * time.Second
}
