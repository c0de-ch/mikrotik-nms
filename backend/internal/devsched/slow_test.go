package devsched

import (
	"context"
	"errors"
	"math"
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
