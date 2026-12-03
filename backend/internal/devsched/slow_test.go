package devsched

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

func busyAfter(t *testing.T, err error) time.Duration {
	t.Helper()
	var b *BusyError
	if !errors.As(err, &b) {
		t.Fatalf("err = %v, want a BusyError", err)
	}
	return b.RetryAfter
}

// One slow session per device and two fleet-wide; a session that ends frees
// its place.
func TestSlowLaneConcurrency(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(func(string) devclass.Class { return devclass.C3 }, clock)
	r1, err := s.Slow("a", SlowTraceroute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Slow("a", SlowTraceroute); busyAfter(t, err) != slowBusyRetry {
		t.Fatal("a second session on the device was not refused")
	}
	r2, err := s.Slow("b", SlowTraceroute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Slow("c", SlowTraceroute); busyAfter(t, err) != slowBusyRetry {
		t.Fatal("a third session fleet-wide was not refused")
	}
	r1()
	r1() // a second release changes nothing
	if _, err := s.Slow("c", SlowTraceroute); err != nil {
		t.Fatalf("after a session ended: %v", err)
	}
	if _, err := s.Slow("d", SlowTraceroute); err == nil {
		t.Fatal("the double release freed two places")
	}
	r2()
}

// A speed test: one at a time fleet-wide, and at most once per 30 min per
// device — refused with when the next one may start.
func TestSlowLaneSpeedTests(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(func(string) devclass.Class { return devclass.C3 }, clock)
	r, err := s.Slow("a", SlowSpeedTest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Slow("b", SlowSpeedTest); busyAfter(t, err) != slowBusyRetry {
		t.Fatal("a second speed test fleet-wide was not refused")
	}
	if rel, err := s.Slow("b", SlowTraceroute); err != nil {
		t.Fatalf("a traceroute beside a speed test: %v", err)
	} else {
		rel()
	}
	r()
	clock.advance(10 * time.Minute)
	if _, err := s.Slow("a", SlowSpeedTest); busyAfter(t, err) != 20*time.Minute {
		t.Fatal("a speed test 10 min after the last on the device was not refused for 20 min more")
	}
	clock.advance(20 * time.Minute)
	if rel, err := s.Slow("a", SlowSpeedTest); err != nil {
		t.Fatalf("30 min after the last: %v", err)
	} else {
		rel()
	}
}

// At most six traceroutes an hour per device.
func TestSlowLaneTraceroutesPerHour(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(func(string) devclass.Class { return devclass.C3 }, clock)
	for i := 0; i < tracerouteMaxPerHour; i++ {
		rel, err := s.Slow("a", SlowTraceroute)
		if err != nil {
			t.Fatalf("traceroute %d: %v", i+1, err)
		}
		rel()
		clock.advance(5 * time.Minute)
	}
	if _, err := s.Slow("a", SlowTraceroute); busyAfter(t, err) != 30*time.Minute {
		t.Fatal("a seventh traceroute within the hour was not refused until the first left it")
	}
	clock.advance(30 * time.Minute)
	if _, err := s.Slow("a", SlowTraceroute); err != nil {
		t.Fatalf("after the first left the hour: %v", err)
	}
}

// Protect mode refuses the slow lane; a session's login, command and logout
// are charged to the device's command bucket, its command's cost to the cost
// bucket.
func TestSlowLaneProtectAndCharge(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(func(string) devclass.Class { return devclass.C1 }, clock)
	rel, err := s.Slow("a", SlowSpeedTest)
	if err != nil {
		t.Fatal(err)
	}
	rel()
	snap, _ := s.Snapshot("a")
	if snap.Balances.Commands != 3 || math.Abs(snap.Balances.CostSec-(1-0.05)) > 1e-9 || snap.Stats.Slow != 1 {
		t.Fatalf("after a C1 speed test: %+v, want 3 commands and 0.95 cost-s left of 6 and 1", snap)
	}
	s.mu.Lock()
	s.devs["a"].protect.level = devclass.ProtectShed
	s.mu.Unlock()
	if _, err := s.Slow("a", SlowTraceroute); !IsProtected(err) {
		t.Fatalf("a slow session at L1: %v, want ProtectedError", err)
	}
}

type fakeDedicated struct {
	dials, ends int
	err         error
}

func (f *fakeDedicated) Dedicated(context.Context, string, time.Duration) (routeros.Runner, func(), error) {
	f.dials++
	if f.err != nil {
		return nil, nil, f.err
	}
	return &recordingRunner{}, func() { f.ends++ }, nil
}

// The Dedicated wrapper reserves before it dials: a refused session is never
// dialled, a failed dial and an ended session give the place back.
func TestSlowLaneDedicatedWrapper(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(func(string) devclass.Class { return devclass.C3 }, clock)
	inner := &fakeDedicated{}
	exec := s.Dedicated(inner, SlowTraceroute)
	_, end, err := exec.Dedicated(context.Background(), "a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := exec.Dedicated(context.Background(), "a", time.Minute); !IsBusy(err) || inner.dials != 1 {
		t.Fatalf("second session: %v after %d dials, want refused before dialling", err, inner.dials)
	}
	end()
	if inner.ends != 1 {
		t.Fatalf("end did not end the session (%d)", inner.ends)
	}
	inner.err = errors.New("login refused")
	if _, _, err := exec.Dedicated(context.Background(), "a", time.Minute); err == nil || IsBusy(err) {
		t.Fatalf("failed dial: %v", err)
	}
	inner.err = nil
	if _, end, err := exec.Dedicated(context.Background(), "a", time.Minute); err != nil {
		t.Fatalf("after a failed dial the place is still taken: %v", err)
	} else {
		end()
	}
}

// An admin's firmware action takes its device's slot like any slow session —
// no speed test or traceroute beside it, and none of it beside one — but is
// never refused for the fleet-wide limit, which it counts towards: the probes
// wait for it, not it for them. What it holds off is told to come back in a
// minute, not in seconds: it lasts.
func TestSlowLaneFirmware(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(func(string) devclass.Class { return devclass.C3 }, clock)
	fw, err := s.Hold("a", SlowFirmware)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []SlowKind{SlowSpeedTest, SlowTraceroute, SlowFirmware} {
		if _, err := s.Slow("a", kind); busyAfter(t, err) != firmwareBusyRetry {
			t.Fatalf("a %s beside a firmware action on its device was not put off for a minute", kind)
		}
	}
	trace, err := s.Slow("b", SlowTraceroute)
	if err != nil {
		t.Fatalf("a traceroute elsewhere beside one firmware action: %v", err)
	}
	// Two are open fleet-wide: a probe is held back, a firmware action is not.
	if _, err := s.Slow("c", SlowTraceroute); busyAfter(t, err) != slowBusyRetry {
		t.Fatal("a third session fleet-wide was not refused")
	}
	fw2, err := s.Hold("c", SlowFirmware)
	if err != nil {
		t.Fatalf("a firmware action with the fleet's two places taken: %v", err)
	}
	// It counts: with the traceroute ended two firmware actions still fill
	// the fleet.
	trace()
	if _, err := s.Slow("d", SlowTraceroute); busyAfter(t, err) != slowBusyRetry {
		t.Fatal("a traceroute beside two firmware actions was not refused")
	}
	fw.Release()
	fw.Release() // a second release changes nothing
	if rel, err := s.Slow("d", SlowTraceroute); err != nil {
		t.Fatalf("after a firmware action ended: %v", err)
	} else {
		rel()
	}
	// The device's slot: a speed test running holds a firmware action off.
	speed, err := s.Slow("a", SlowSpeedTest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Hold("a", SlowFirmware); busyAfter(t, err) != slowBusyRetry {
		t.Fatal("a firmware action beside a running speed test was not refused")
	}
	speed()
	fw2.Release()
	// Everything was given back: two probes fit again.
	for _, id := range []string{"a", "c"} {
		if _, err := s.Slow(id, SlowTraceroute); err != nil {
			t.Fatalf("a traceroute on %s after every release: %v", id, err)
		}
	}
}

// A release counts once: counted twice, the second would let two speed tests
// run at the same time.
func TestSlowReleaseCountsOnce(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(func(string) devclass.Class { return devclass.C3 }, clock)
	first, err := s.Slow("a", SlowSpeedTest)
	if err != nil {
		t.Fatal(err)
	}
	first()
	first()
	if _, err := s.Slow("b", SlowSpeedTest); err != nil {
		t.Fatalf("a speed test after the first ended: %v", err)
	}
	if _, err := s.Slow("c", SlowSpeedTest); busyAfter(t, err) != slowBusyRetry {
		t.Fatal("a second speed test at the same time was not refused")
	}
}

// A hold is charged as its first session; every further session opened under
// it is charged the same — login, command, logout — and none once released.
// Protect mode refuses it.
func TestSlowHoldChargesEachSession(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(func(string) devclass.Class { return devclass.C2 }, clock)
	h, err := s.Hold("a", SlowFirmware)
	if err != nil {
		t.Fatal(err)
	}
	// C2: 10 commands and 4.0 × 10/30 cost-s held; a firmware command is an
	// ordinary one (0.03 s).
	want := func(when string, commands, cost float64, sessions int) {
		t.Helper()
		snap, _ := s.Snapshot("a")
		if snap.Balances.Commands != commands || math.Abs(snap.Balances.CostSec-cost) > 1e-9 || snap.Stats.Slow != sessions {
			t.Fatalf("%s: %+v, want %v commands, %v cost-s, %d sessions", when, snap, commands, cost, sessions)
		}
	}
	full := 4.0 * 10 / 30
	want("after the reservation", 7, full-0.03, 1)
	h.Session()
	want("after a second session", 4, full-0.06, 2)
	h.Release()
	h.Session()
	want("a session after the release", 4, full-0.06, 2)

	s.mu.Lock()
	s.devs["a"].protect.level = devclass.ProtectShed
	s.mu.Unlock()
	if _, err := s.Hold("a", SlowFirmware); !IsProtected(err) {
		t.Fatalf("a firmware action at L1: %v, want ProtectedError", err)
	}
}

// Turn runs a session its caller opened as the device's own work: on the
// given session, through the worker, against the device's budget.
func TestTurnRunsACallersSessionThroughTheWorker(t *testing.T) {
	clock := &fakeClock{now: t0}
	s := New(classes(map[string]devclass.Class{"sw": devclass.C1}), clock)
	pooled, own := &recordingRunner{}, &recordingRunner{}
	if _, err := s.Exec(fixedExec{run: pooled}, Interactive).Device(context.Background(), "sw").Run("/ip/address/print"); err != nil {
		t.Fatal(err)
	}
	turn := s.Turn(context.Background(), "sw", Interactive, own)
	for i := 0; i < 5; i++ {
		if _, err := turn.Run("/system/resource/print"); err != nil {
			t.Fatalf("command %d: %v", i+1, err)
		}
	}
	// Six commands of the device's burst are gone, whichever session ran them.
	if err := runWithin(t, turn, "/interface/print"); !IsBusy(err) {
		t.Fatalf("a seventh command: %v, want a BusyError", err)
	}
	if got, want := len(own.commands()), 5; got != want {
		t.Fatalf("%d commands on the caller's session, want %d", got, want)
	}
	if got := len(pooled.commands()); got != 1 {
		t.Fatalf("%d commands on the pooled session, want 1", got)
	}
	if snap, _ := s.Snapshot("sw"); snap.Stats.Commands != 6 || snap.Stats.Busy != 1 {
		t.Fatalf("snapshot = %+v, want 6 commands run and 1 refused", snap)
	}
}

// A refusal of the slow lane says which of its limits is in the way — not
// the command budget, which has nothing to do with it; a refusal for the
// budget says that.
func TestSlowLaneRefusalsSayWhy(t *testing.T) {
	why := func(err error) string {
		t.Helper()
		var b *BusyError
		if !errors.As(err, &b) {
			t.Fatalf("err = %v, want a BusyError", err)
		}
		if b.Why == "" || !strings.Contains(err.Error(), b.Why) || strings.Contains(err.Error(), "budget") {
			t.Fatalf("refusal %q (why %q): want the limit named, and no word of a budget", err, b.Why)
		}
		return b.Why
	}
	clock := &fakeClock{now: t0}
	s := New(func(string) devclass.Class { return devclass.C3 }, clock)

	speed, err := s.Slow("a", SlowSpeedTest)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Slow("a", SlowTraceroute)
	if got := why(err); got != "a speed test is running on this device" {
		t.Errorf("beside a running speed test: %q", got)
	}
	_, err = s.Slow("b", SlowSpeedTest)
	if got := why(err); got != whySpeedTestFleet {
		t.Errorf("a second speed test fleet-wide: %q", got)
	}
	speed()
	_, err = s.Slow("a", SlowSpeedTest)
	if got := why(err); got != whySpeedTestRecent {
		t.Errorf("a speed test within 30 min of the last: %q", got)
	}

	fw, err := s.Hold("a", SlowFirmware)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Slow("a", SlowTraceroute)
	if got := why(err); got != "a firmware action is running on this device" {
		t.Errorf("beside a firmware action: %q", got)
	}
	trace, err := s.Slow("b", SlowTraceroute)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Slow("b", SlowSpeedTest)
	if got := why(err); got != "a traceroute is running on this device" {
		t.Errorf("beside a running traceroute: %q", got)
	}
	_, err = s.Slow("c", SlowTraceroute)
	if got := why(err); got != whyFleetFull {
		t.Errorf("a third session fleet-wide: %q", got)
	}
	fw.Release()
	trace()
	for i := 0; i < tracerouteMaxPerHour-1; i++ { // b ran one already
		rel, err := s.Slow("b", SlowTraceroute)
		if err != nil {
			t.Fatal(err)
		}
		rel()
	}
	_, err = s.Slow("b", SlowTraceroute)
	if got := why(err); got != whyTraceroutes {
		t.Errorf("a seventh traceroute in the hour: %q", got)
	}

	// The budget: no limit of the lane, and the message says so.
	link := s.Exec(fixedExec{run: &recordingRunner{}}, Interactive).Device(context.Background(), "d")
	var refused error
	for i := 0; i < 40 && refused == nil; i++ {
		_, refused = link.Run("/ip/address/print")
	}
	var b *BusyError
	if !errors.As(refused, &b) || b.Why != "" || !strings.Contains(refused.Error(), "its command budget is used up for now") {
		t.Errorf("beyond the command budget: %v, want a BusyError naming the budget", refused)
	}
}
