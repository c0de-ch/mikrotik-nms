package devsched

import (
	"context"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// The slow lane (design 4.3, 4.6): sessions of their own for the commands that
// mostly wait — a speed test's download, a traceroute, an admin's firmware
// action — which would hold the shared session past every other read's
// deadline. They are few and long, so they get limits of their own instead of
// the three buckets: at most one per device, whatever its kind, and
// slowFleetMax at once fleet-wide; a speed test at most once per
// speedTestEvery per device and one at a time fleet-wide; a traceroute at most
// tracerouteMaxPerHour per device. Each session's login, command and logout
// is charged to the device's command bucket, its command's modelled cost to
// the cost bucket. Protect mode refuses them at L1 and L2.
//
// A firmware action is an admin's, asked for with a login typed for it, and
// waits for no probe elsewhere: it is refused only while its own device's
// slot is taken (or the device is protected) — never for the fleet-wide
// limit, which it counts towards, so the probes wait for it instead.

// SlowKind is what a slow-lane session is for.
type SlowKind string

const (
	// SlowSpeedTest is a speed test's timed download (/tool/fetch).
	SlowSpeedTest SlowKind = "speed_test"
	// SlowTraceroute is a traceroute (/tool/traceroute).
	SlowTraceroute SlowKind = "traceroute"
	// SlowFirmware is an admin's firmware action on a device: an upgrade
	// job's sessions (the check, the download or install, the wait for the
	// reboot, the verification) or a channel or RouterBOARD change — held
	// from its first session to its last (Hold.Session charges each further
	// one).
	SlowFirmware SlowKind = "firmware"
)

const (
	slowFleetMax         = 2
	speedTestFleetMax    = 1
	speedTestEvery       = 30 * time.Minute
	tracerouteMaxPerHour = 6
	// slowCommands is what one slow session costs the command bucket: its
	// login, its command and its logout.
	slowCommands = 3
	// slowBusyRetry is when to try again a session the concurrency limits
	// refused: they free up as a session ends. firmwareBusyRetry is that for
	// a device a firmware action holds, which takes minutes, not seconds.
	slowBusyRetry     = 10 * time.Second
	firmwareBusyRetry = time.Minute
)

// slowCommand is the command a session of kind runs, for its modelled cost.
var slowCommand = map[SlowKind]string{
	SlowSpeedTest:  "/tool/fetch",
	SlowTraceroute: "/tool/traceroute",
	SlowFirmware:   "/system/package/update/install",
}

// fleetLimited reports a kind the fleet-wide limit holds back: every kind
// but an admin's firmware action.
func (k SlowKind) fleetLimited() bool { return k != SlowFirmware }

// What is in the way of a refused slow session (BusyError.Why).
var slowRunning = map[SlowKind]string{
	SlowSpeedTest:  "a speed test is running on this device",
	SlowTraceroute: "a traceroute is running on this device",
	SlowFirmware:   "a firmware action is running on this device",
}

const (
	whyFleetFull       = "two long-running sessions are open on other devices already"
	whySpeedTestFleet  = "another speed test is running, and they run one at a time"
	whySpeedTestRecent = "a speed test ran on this device less than 30 minutes ago"
	whyTraceroutes     = "this device has run six traceroutes in the last hour"
)

// slowState is the slow lane's memory. Guarded by Scheduler.mu.
type slowState struct {
	open       map[string]SlowKind  // device → the kind of the session open on it
	byKind     map[SlowKind]int     // sessions open fleet-wide, by kind
	lastSpeed  map[string]time.Time // device → when its last speed test started
	traceroute map[string][]time.Time
}

func (s *slowState) init() {
	if s.open == nil {
		s.open = map[string]SlowKind{}
		s.byKind = map[SlowKind]int{}
		s.lastSpeed = map[string]time.Time{}
		s.traceroute = map[string][]time.Time{}
	}
}

// Hold is a reserved slow-lane slot: its device takes no other slow session
// until Release.
type Hold struct {
	s        *Scheduler
	deviceID string
	kind     SlowKind
	released bool // guarded by s.mu
}

// Session charges the device one more session opened under the hold — its
// login, command and logout. The reservation itself stands for the first.
// Nothing is charged after Release.
func (h *Hold) Session() {
	class := h.s.classOf(h.deviceID) // before s.mu: see Scheduler
	now := h.s.clock.Now()
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	if h.released {
		return
	}
	h.s.chargeSlowLocked(h.s.deviceLocked(h.deviceID, now, class), h.kind, now)
}

// Release ends the hold. Calling it again does nothing.
func (h *Hold) Release() {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	if h.released {
		return
	}
	h.released = true
	delete(h.s.slow.open, h.deviceID)
	h.s.slow.byKind[h.kind]--
}

// chargeSlowLocked charges d one slow session of kind. s.mu held.
func (s *Scheduler) chargeSlowLocked(d *device, kind SlowKind, now time.Time) {
	d.buckets.Charge(slowCommands, Cost(d.buckets.Class(), slowCommand[kind], 0), now)
	d.stats.Slow++
}

// Slow reserves a slow-lane session of kind on deviceID at the scheduler's
// now, and returns its release (call it once, when the session has ended).
// Refused — nothing reserved — with a *BusyError (RetryAfter: when it may
// be asked again) beyond the limits, or a *ProtectedError at protect level
// L1 or L2.
func (s *Scheduler) Slow(deviceID string, kind SlowKind) (release func(), err error) {
	h, err := s.Hold(deviceID, kind)
	if err != nil {
		return nil, err
	}
	return h.Release, nil
}

// Hold is Slow for work that opens several sessions on the device under one
// reservation (a firmware upgrade: before and after the reboot): the
// reservation is charged as its first session, Hold.Session charges each
// further one.
func (s *Scheduler) Hold(deviceID string, kind SlowKind) (*Hold, error) {
	class := s.classOf(deviceID) // before s.mu: see Scheduler
	now := s.clock.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.deviceLocked(deviceID, now, class)
	if level := d.protect.level; level > devclass.ProtectNone {
		d.stats.Protected++
		return nil, &ProtectedError{DeviceID: deviceID, Level: level}
	}
	sl := &s.slow
	sl.init()
	busy := func(after time.Duration, why string) (*Hold, error) {
		d.stats.Busy++
		return nil, &BusyError{DeviceID: deviceID, RetryAfter: after, Why: why}
	}
	if held, taken := sl.open[deviceID]; taken {
		if held == SlowFirmware {
			return busy(firmwareBusyRetry, slowRunning[held])
		}
		return busy(slowBusyRetry, slowRunning[held])
	}
	if kind.fleetLimited() && len(sl.open) >= slowFleetMax {
		return busy(slowBusyRetry, whyFleetFull)
	}
	switch kind {
	case SlowSpeedTest:
		if sl.byKind[kind] >= speedTestFleetMax {
			return busy(slowBusyRetry, whySpeedTestFleet)
		}
		if last, ok := sl.lastSpeed[deviceID]; ok && now.Sub(last) < speedTestEvery && !now.Before(last) {
			return busy(speedTestEvery-now.Sub(last), whySpeedTestRecent)
		}
		sl.lastSpeed[deviceID] = now
	case SlowTraceroute:
		keep := sl.traceroute[deviceID][:0]
		for _, t := range sl.traceroute[deviceID] {
			if now.Sub(t) < time.Hour && !now.Before(t) {
				keep = append(keep, t)
			}
		}
		sl.traceroute[deviceID] = keep
		if len(keep) >= tracerouteMaxPerHour {
			return busy(time.Hour-now.Sub(keep[0]), whyTraceroutes)
		}
		sl.traceroute[deviceID] = append(keep, now)
	}
	sl.open[deviceID] = kind
	sl.byKind[kind]++
	s.chargeSlowLocked(d, kind, now)
	return &Hold{s: s, deviceID: deviceID, kind: kind}, nil
}

// Dedicated is inner with every session it opens reserved in the slow lane as
// kind first: a session the limits or protect mode refuse is not dialled, and
// the error says why (*BusyError, *ProtectedError).
func (s *Scheduler) Dedicated(inner routeros.DedicatedExec, kind SlowKind) routeros.DedicatedExec {
	return slowExec{s: s, inner: inner, kind: kind}
}

type slowExec struct {
	s     *Scheduler
	inner routeros.DedicatedExec
	kind  SlowKind
}

func (e slowExec) Dedicated(ctx context.Context, deviceID string, timeout time.Duration) (routeros.Runner, func(), error) {
	release, err := e.s.Slow(deviceID, e.kind)
	if err != nil {
		return nil, nil, err
	}
	link, end, err := e.inner.Dedicated(ctx, deviceID, timeout)
	if err != nil {
		release()
		return nil, nil, err
	}
	return link, func() {
		end()
		release()
	}, nil
}
