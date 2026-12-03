package poller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/devsched"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/routeros/routerostest"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// The device paths that are no loop's — an admin's firmware action, the
// address-move verification — and the per-device scheduler.

// recordingLane is a slow lane that records what is asked of it. refuse (nil:
// nothing) says what the n-th reservation asked for deviceID is refused with.
type recordingLane struct {
	mu       sync.Mutex
	asked    []string // "<device> <kind>"
	held     map[string]bool
	sessions int
	releases int
	refuse   func(n int, deviceID string) error
}

func (l *recordingLane) lane(deviceID string, kind devsched.SlowKind) (SlowHold, error) {
	l.mu.Lock()
	n := len(l.asked)
	l.asked = append(l.asked, deviceID+" "+string(kind))
	refuse := l.refuse
	l.mu.Unlock()
	if refuse != nil {
		if err := refuse(n, deviceID); err != nil {
			return nil, err
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held == nil {
		l.held = map[string]bool{}
	}
	l.held[deviceID] = true
	return recordedHold{l: l, deviceID: deviceID}, nil
}

func (l *recordingLane) state(deviceID string) (held bool, sessions, releases int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held[deviceID], l.sessions, l.releases
}

type recordedHold struct {
	l        *recordingLane
	deviceID string
}

func (h recordedHold) Session() {
	h.l.mu.Lock()
	h.l.sessions++
	h.l.mu.Unlock()
}

func (h recordedHold) Release() {
	h.l.mu.Lock()
	h.l.held[h.deviceID] = false
	h.l.releases++
	h.l.mu.Unlock()
}

func upgradableDevice(t *testing.T) *routerostest.Device {
	t.Helper()
	fake := routerostest.NewDevice(t)
	fake.SetReply("/system/package/update/print", map[string]string{
		"channel": "stable", "installed-version": "7.16.2", "latest-version": "7.17", "status": "New version is available",
	})
	fake.SetReply("/system/resource/print", map[string]string{"version": "7.17 (stable)", "board-name": "RB5009"})
	return fake
}

func upgradeJob(t *testing.T, db *sql.DB, reboot bool, deviceIDs ...string) {
	t.Helper()
	if err := queries.CreateUpgradeJob(db, &queries.UpgradeJob{ID: "job", Status: "pending", Reboot: reboot}); err != nil {
		t.Fatal(err)
	}
	for _, id := range deviceIDs {
		if err := queries.CreateUpgradeJobDevice(db, &queries.UpgradeJobDevice{ID: "jd-" + id, JobID: "job", DeviceID: id, Status: "pending"}); err != nil {
			t.Fatal(err)
		}
	}
}

func shortLaneWindow(t *testing.T, window time.Duration) {
	t.Helper()
	old := upgradeLaneWindow
	upgradeLaneWindow = window
	t.Cleanup(func() { upgradeLaneWindow = old })
}

// An upgrade holds its device's slow lane from before its first session to
// after its last: one reservation, the session after the reboot charged as
// one more, released once. That session is also the one the upgrade is
// verified on — the device sees two logins, not three.
func TestUpgradeJobHoldsItsDevicesSlowLane(t *testing.T) {
	shortUpgradeTimings(t)
	db := pollerTestDB(t)
	fake := upgradableDevice(t)
	mustCreateDevice(t, db, &queries.Device{ID: "r1", Identity: "r1", Address: fake.Host, APIPort: fake.Port, Status: "online"})
	upgradeJob(t, db, true, "r1")

	lane := &recordingLane{}
	type seen struct {
		held     bool
		sessions int
	}
	var mu sync.Mutex
	at := map[string]seen{}
	for _, command := range []string{"/system/package/update/check-for-updates", "/system/package/update/install", "/system/resource/print"} {
		fake.OnCommand(command, func() {
			held, sessions, _ := lane.state("r1")
			mu.Lock()
			at[command] = seen{held: held, sessions: sessions}
			mu.Unlock()
		})
	}
	ue := NewUpgradeExecutor(db, routeros.NewPool(), ws.NewHub(), routeros.NewCredentials("u", "p"))
	ue.UseSlowLane(lane.lane)
	ue.Execute("job")

	devs, _ := queries.ListUpgradeJobDevices(db, "job")
	if len(devs) != 1 || devs[0].Status != "completed" {
		t.Fatalf("job device = %+v", devs)
	}
	if want := []string{"r1 firmware"}; !slices.Equal(lane.asked, want) {
		t.Errorf("the lane was asked for %q, want %q", lane.asked, want)
	}
	mu.Lock()
	defer mu.Unlock()
	for command, want := range map[string]seen{
		"/system/package/update/check-for-updates": {held: true, sessions: 0},
		"/system/package/update/install":           {held: true, sessions: 0},
		"/system/resource/print":                   {held: true, sessions: 1},
	} {
		if got, ok := at[command]; !ok || got != want {
			t.Errorf("at %s: lane %+v (sent: %v), want %+v", command, got, ok, want)
		}
	}
	if held, sessions, releases := lane.state("r1"); held || sessions != 1 || releases != 1 {
		t.Errorf("after the job: held %v, %d further sessions, %d releases; want released once after one further session",
			held, sessions, releases)
	}
	if got := fake.Logins(); got != 2 {
		t.Errorf("the device saw %d logins, want 2: the upgrade's session and the one after the reboot", got)
	}
}

// A device whose slow lane a speed test or traceroute holds is waited for —
// the job says so — and upgraded once the lane is free; one still held when
// the window is over is left alone, and so is one in protect mode, at once:
// neither is dialled, and the job goes on with the next device.
func TestUpgradeJobWaitsForItsDevicesSlowLane(t *testing.T) {
	shortUpgradeTimings(t)
	shortLaneWindow(t, time.Minute)
	db := pollerTestDB(t)
	fake := upgradableDevice(t)
	mustCreateDevice(t, db, &queries.Device{ID: "r1", Identity: "r1", Address: fake.Host, APIPort: fake.Port, Status: "online"})
	upgradeJob(t, db, false, "r1")

	var whileWaiting string
	lane := &recordingLane{}
	lane.refuse = func(n int, deviceID string) error {
		if n == 2 { // the second wait is over: what did the job say meanwhile?
			devs, _ := queries.ListUpgradeJobDevices(db, "job")
			whileWaiting = devs[0].Status + ": " + devs[0].Message
			return nil
		}
		return &devsched.BusyError{DeviceID: deviceID, RetryAfter: 10 * time.Second}
	}
	ue := NewUpgradeExecutor(db, routeros.NewPool(), ws.NewHub(), routeros.NewCredentials("u", "p"))
	ue.UseSlowLane(lane.lane)
	ue.Execute("job")

	devs, _ := queries.ListUpgradeJobDevices(db, "job")
	if len(devs) != 1 || devs[0].Status != "completed" {
		t.Fatalf("job device = %+v", devs)
	}
	if len(lane.asked) != 3 {
		t.Errorf("the lane was asked %d times, want 3 (two refusals, then granted)", len(lane.asked))
	}
	if !strings.HasPrefix(whileWaiting, "downloading: Waiting for a speed test, traceroute or other firmware action on r1") {
		t.Errorf("while waiting the job said %q", whileWaiting)
	}
	if _, _, releases := lane.state("r1"); releases != 1 {
		t.Errorf("%d releases, want 1", releases)
	}
}

func TestUpgradeJobLeavesADeviceItsLaneRefuses(t *testing.T) {
	shortUpgradeTimings(t)
	shortLaneWindow(t, 200*time.Millisecond) // against a retry every millisecond
	db := pollerTestDB(t)
	busy, free := upgradableDevice(t), upgradableDevice(t)
	// A device row's address is unique: the third fake gets a loopback
	// address of its own, the second is reached by name.
	protected, err := routerostest.NewDeviceOn(t, "127.0.0.2")
	if err != nil {
		t.Skipf("no second loopback address here: %v", err)
	}
	mustCreateDevice(t, db, &queries.Device{ID: "a", Identity: "sw-a", Address: busy.Host, APIPort: busy.Port, Status: "online"})
	mustCreateDevice(t, db, &queries.Device{ID: "b", Identity: "sw-b", Address: protected.Host, APIPort: protected.Port, Status: "online"})
	mustCreateDevice(t, db, &queries.Device{ID: "c", Identity: "sw-c", Address: "localhost", APIPort: free.Port, Status: "online"})
	upgradeJob(t, db, false, "a", "b", "c")

	lane := &recordingLane{refuse: func(_ int, deviceID string) error {
		switch deviceID {
		case "a":
			return &devsched.BusyError{DeviceID: deviceID, RetryAfter: 10 * time.Second}
		case "b":
			return &devsched.ProtectedError{DeviceID: deviceID, Level: devclass.ProtectShed}
		}
		return nil
	}}
	ue := NewUpgradeExecutor(db, routeros.NewPool(), ws.NewHub(), routeros.NewCredentials("u", "p"))
	ue.UseSlowLane(lane.lane)
	ue.Execute("job")

	devs, _ := queries.ListUpgradeJobDevices(db, "job")
	if len(devs) != 3 {
		t.Fatalf("devices = %+v", devs)
	}
	byID := map[string]queries.UpgradeJobDevice{}
	for _, d := range devs {
		byID[d.DeviceID] = d
	}
	if d := byID["a"]; d.Status != "failed" || !strings.Contains(d.Message, "not started: a speed test, a traceroute or another firmware action is running on sw-a") {
		t.Errorf("the device whose lane stayed busy = %+v", d)
	}
	if d := byID["b"]; d.Status != "failed" || !strings.Contains(d.Message, "not started: the NMS is backing off from sw-b (protect mode)") {
		t.Errorf("the protected device = %+v", d)
	}
	if d := byID["c"]; d.Status != "completed" {
		t.Errorf("the device after them = %+v", d)
	}
	if busy.Conns() != 0 || protected.Conns() != 0 {
		t.Errorf("refused devices were dialled: %d and %d connections", busy.Conns(), protected.Conns())
	}
	asked := map[string]int{}
	for _, a := range lane.asked {
		asked[a]++
	}
	if asked["a firmware"] < 2 || asked["b firmware"] != 1 || asked["c firmware"] != 1 || len(asked) != 3 {
		t.Errorf("the lane was asked %v; want the busy device's again until the window was over, the protected one's once", asked)
	}
}

// With the scheduler on, the job's reservation is the lane the loops' speed
// tests and the API's run-nows share: none is dialled on a device while it is
// upgraded, and each of the job's sessions is charged to the device.
func TestUpgradeJobSharesTheSchedulersSlowLane(t *testing.T) {
	shortUpgradeTimings(t)
	db := pollerTestDB(t)
	fake := upgradableDevice(t)
	mustCreateDevice(t, db, &queries.Device{ID: "r1", Identity: "r1", Address: fake.Host, APIPort: fake.Port, Status: "online"})
	upgradeJob(t, db, true, "r1")
	cfg := pollingOffConfig()
	cfg.Devsched, cfg.FlowListen = config.DevschedOn, nil
	m := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg)

	during := make(chan error, 1)
	fake.OnCommand("/system/package/update/install", func() {
		_, _, err := m.seamsFor(devsched.L2State, devsched.SlowSpeedTest).Dedicated.Dedicated(context.Background(), "r1", time.Second)
		during <- err
	})
	ue := NewUpgradeExecutor(db, routeros.NewPool(), ws.NewHub(), routeros.NewCredentials("u", "p"))
	ue.UseSlowLane(m.Slow())
	ue.Execute("job")

	devs, _ := queries.ListUpgradeJobDevices(db, "job")
	if len(devs) != 1 || devs[0].Status != "completed" {
		t.Fatalf("job device = %+v", devs)
	}
	select {
	case err := <-during:
		if !devsched.IsBusy(err) {
			t.Errorf("a speed test's session during the install: %v, want refused as busy", err)
		}
	default:
		t.Fatal("the install was never sent")
	}
	if got := fake.Logins(); got != 2 {
		t.Errorf("%d logins, want the job's two: the speed test's session was dialled", got)
	}
	snap, ok := m.sched.Snapshot("r1")
	if !ok || snap.Stats.Slow != 2 {
		t.Errorf("the scheduler charged %d slow sessions (%v), want 2: the upgrade's and the one after the reboot", snap.Stats.Slow, ok)
	}
	hold, err := m.Slow()("r1", devsched.SlowTraceroute)
	if err != nil {
		t.Fatalf("after the job the device's lane is still taken: %v", err)
	}
	hold.Release()
}

// turnOf records the turn VerifyAndCommitAddressMove asks for and what it
// runs on it; refuse names commands the scheduler turns down.
type turnOf struct {
	deviceIDs []string
	ran       []string
	refuse    map[string]error
}

func (o *turnOf) turn(_ context.Context, deviceID string, run routeros.Runner) routeros.Runner {
	o.deviceIDs = append(o.deviceIDs, deviceID)
	return turnRunner{o: o, inner: run}
}

type turnRunner struct {
	o     *turnOf
	inner routeros.Runner
}

func (r turnRunner) Run(command string, args ...string) (*routeros.Reply, error) {
	if err := r.o.refuse[command]; err != nil {
		return nil, err
	}
	r.o.ran = append(r.o.ran, command)
	return r.inner.Run(command, args...)
}

func movableDevice(t *testing.T) (*sql.DB, *routerostest.Device, AddressMove) {
	t.Helper()
	db, fake, _ := followFixture(t, "192.0.2.56", "127.0.0.1")
	fake.Reply("/system/resource/print", map[string]string{"board-name": "cAP ax", "version": "7.16"})
	fake.Reply("/interface/print", map[string]string{"name": "ether1", "type": "ether", "mac-address": "04:f4:1c:00:00:56"})
	return db, fake, AddressMove{DeviceID: "d1", OldAddr: "192.0.2.56", NewAddr: "127.0.0.1", MAC: "04:F4:1C:00:00:56"}
}

// The verification's reads are a turn of the device whose move is verified:
// both go through it, and what they find commits the move.
func TestAddressMoveVerificationIsATurnOfItsDevice(t *testing.T) {
	db, fake, mv := movableDevice(t)
	rec := &turnOf{}
	if _, err := VerifyAndCommitAddressMove(context.Background(), db, routeros.NewPool(), ws.NewHub(), mv, rec.turn); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !slices.Equal(rec.deviceIDs, []string{"d1"}) {
		t.Errorf("turns of %q, want one of d1", rec.deviceIDs)
	}
	if want := []string{"/system/resource/print", "/interface/print"}; !slices.Equal(rec.ran, want) || !slices.Equal(fake.Commands(), want) {
		t.Errorf("ran %q on the turn, the device got %q; want %q on both", rec.ran, fake.Commands(), want)
	}
	assertAddr(t, db, "d1", "127.0.0.1")
}

// A read the scheduler turns down says nothing about the move: no verdict, no
// rejection recorded, the address as it was — and never a move committed on
// the board and version alone because the MAC read was not let through.
func TestAddressMoveTheSchedulerRefusesIsNoVerdict(t *testing.T) {
	for _, c := range []struct {
		command string
		err     error
		sent    []string
	}{
		{"/system/resource/print", &devsched.BusyError{DeviceID: "d1", RetryAfter: 5 * time.Second}, nil},
		{"/interface/print", &devsched.BusyError{DeviceID: "d1", RetryAfter: 5 * time.Second}, []string{"/system/resource/print"}},
		{"/interface/print", &devsched.ProtectedError{DeviceID: "d1", Level: devclass.ProtectShed}, []string{"/system/resource/print"}},
		{"/interface/print", fmt.Errorf("queued too long: %w", devsched.ErrStale), []string{"/system/resource/print"}},
	} {
		db, fake, mv := movableDevice(t)
		rec := &turnOf{refuse: map[string]error{c.command: c.err}}
		_, err := VerifyAndCommitAddressMove(context.Background(), db, routeros.NewPool(), ws.NewHub(), mv, rec.turn)
		var me *MoveError
		if !devsched.IsRefusal(err) || errors.As(err, &me) {
			t.Errorf("%s refused with %v: got %v, want the refusal itself", c.command, c.err, err)
		}
		assertAddr(t, db, "d1", "192.0.2.56")
		if n := countLoopEvents(t, db); n != 0 {
			t.Errorf("%s refused: %d events recorded, want none", c.command, n)
		}
		if got := fake.Commands(); !slices.Equal(got, c.sent) {
			t.Errorf("%s refused: the device got %q, want %q", c.command, got, c.sent)
		}
	}
}

// A turn that ended before a read was put to the device decides as little: an
// approval whose request is gone is not a failed verification.
func TestAddressMoveWhoseTurnEndedIsNoVerdict(t *testing.T) {
	for _, command := range []string{"/system/resource/print", "/interface/print"} {
		db, _, mv := movableDevice(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rec := &turnOf{refuse: map[string]error{command: ctx.Err()}}
		_, err := VerifyAndCommitAddressMove(ctx, db, routeros.NewPool(), ws.NewHub(), mv, rec.turn)
		var me *MoveError
		if !errors.Is(err, context.Canceled) || errors.As(err, &me) {
			t.Errorf("%s not asked: got %v, want the turn's own error", command, err)
		}
		assertAddr(t, db, "d1", "192.0.2.56")
		if n := countLoopEvents(t, db); n != 0 {
			t.Errorf("%s not asked: %d events recorded, want none", command, n)
		}
	}
}

// The manager's turn: with the scheduler on a session's commands count
// against the device's budget; with it off the session is the caller's own.
func TestManagerTurnGoesThroughTheScheduler(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "r", Identity: "r", Address: "192.0.2.12", Status: "online"})
	for _, mode := range []string{config.DevschedOff, config.DevschedOn} {
		cfg := pollingOffConfig()
		cfg.Devsched, cfg.FlowListen = mode, nil
		m := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg)
		sched := m.Scheduling()
		if sched.Link == nil || sched.Slow == nil || sched.Turn == nil {
			t.Fatalf("%s: Scheduling() = %+v, want every link", mode, sched)
		}
		own := &scriptRunner{}
		run := sched.Turn(context.Background(), "r", own)
		var refused error
		for i := 0; i < 7 && refused == nil; i++ {
			_, refused = run.Run("/system/resource/print")
		}
		if mode == config.DevschedOff {
			if refused != nil || own.calls != 7 {
				t.Errorf("scheduler off: %d of 7 commands ran (%v), want all", own.calls, refused)
			}
			continue
		}
		// An unprobed device is budgeted C1: six commands at once.
		if !devsched.IsBusy(refused) || own.calls != 6 {
			t.Errorf("scheduler on: %d commands ran, then %v; want 6 and a BusyError", own.calls, refused)
		}
	}
}

// scriptRunner answers every command with an empty reply and counts them.
type scriptRunner struct{ calls int }

func (r *scriptRunner) Run(string, ...string) (*routeros.Reply, error) {
	r.calls++
	return &routeros.Reply{}, nil
}
