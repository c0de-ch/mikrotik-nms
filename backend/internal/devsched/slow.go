package devsched

import (
	"context"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// The slow lane (design 4.3, 4.6): sessions of their own for the commands that
// mostly wait — a speed test's download, a traceroute — which would hold the
// shared session past every other read's deadline. They are few and long, so
// they get limits of their own instead of the three buckets: at most one per
// device and slowFleetMax at once fleet-wide; a speed test at most once per
// speedTestEvery per device and one at a time fleet-wide; a traceroute at most
// tracerouteMaxPerHour per device. Each one's login, command and logout is
// charged to the device's command bucket, its command's modelled cost to the
// cost bucket. Protect mode refuses them at L1 and L2.

// SlowKind is what a slow-lane session is for.
type SlowKind string

const (
	// SlowSpeedTest is a speed test's timed download (/tool/fetch).
	SlowSpeedTest SlowKind = "speed_test"
	// SlowTraceroute is a traceroute (/tool/traceroute).
	SlowTraceroute SlowKind = "traceroute"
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
	// refused: they free up as a session ends.
	slowBusyRetry = 10 * time.Second
)

// slowCommand is the command a session of kind runs, for its modelled cost.
var slowCommand = map[SlowKind]string{SlowSpeedTest: "/tool/fetch", SlowTraceroute: "/tool/traceroute"}

// slowState is the slow lane's memory. Guarded by Scheduler.mu.
type slowState struct {
	active     map[string]int       // device → sessions open
	fleet      int                  // sessions open fleet-wide
	byKind     map[SlowKind]int     // sessions open fleet-wide, by kind
	lastSpeed  map[string]time.Time // device → when its last speed test started
	traceroute map[string][]time.Time
}

func (s *slowState) init() {
	if s.active == nil {
		s.active = map[string]int{}
		s.byKind = map[SlowKind]int{}
		s.lastSpeed = map[string]time.Time{}
		s.traceroute = map[string][]time.Time{}
	}
}

// Slow reserves a slow-lane session of kind on deviceID at the scheduler's
// now, and returns its release (call it once, when the session has ended).
// Refused — nothing reserved — with a *BusyError (RetryAfter: when it may
// be asked again) beyond the limits, or a *ProtectedError at protect level
// L1 or L2.
func (s *Scheduler) Slow(deviceID string, kind SlowKind) (release func(), err error) {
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
	busy := func(after time.Duration) (func(), error) {
		d.stats.Busy++
		return nil, &BusyError{DeviceID: deviceID, RetryAfter: after}
	}
	if sl.active[deviceID] >= 1 || sl.fleet >= slowFleetMax {
		return busy(slowBusyRetry)
	}
	switch kind {
	case SlowSpeedTest:
		if sl.byKind[kind] >= speedTestFleetMax {
			return busy(slowBusyRetry)
		}
		if last, ok := sl.lastSpeed[deviceID]; ok && now.Sub(last) < speedTestEvery && !now.Before(last) {
			return busy(speedTestEvery - now.Sub(last))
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
			return busy(time.Hour - now.Sub(keep[0]))
		}
		sl.traceroute[deviceID] = append(keep, now)
	}
	sl.active[deviceID]++
	sl.fleet++
	sl.byKind[kind]++
	d.buckets.Charge(slowCommands, Cost(d.buckets.Class(), slowCommand[kind], 0), now)
	d.stats.Slow++
	done := false
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if done {
			return
		}
		done = true
		sl.active[deviceID]--
		sl.fleet--
		sl.byKind[kind]--
	}, nil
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
