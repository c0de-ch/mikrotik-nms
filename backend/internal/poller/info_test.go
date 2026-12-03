package poller

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/routeros/routerostest"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// connectFunc is a routeros.DeviceConnect a test scripts.
type connectFunc func(deviceID string) (routeros.Runner, error)

func (f connectFunc) Connect(_ context.Context, deviceID string) (routeros.Runner, error) {
	return f(deviceID)
}

// infoDevice is a device's fake for the info pass: its resource print (an
// unknown arm64 board unless changed) and its firmware.
func infoDevice(resource map[string]string) *fakeRunner {
	return &fakeRunner{byCmd: map[string]fakeReply{
		"/system/resource/print":       rep(resource),
		"/system/package/update/print": rep(map[string]string{"channel": "stable", "installed-version": "7.16.2"}),
		"/system/routerboard/print":    rep(map[string]string{"current-firmware": "7.16.2", "upgrade-firmware": "7.16.2"}),
	}}
}

// mysteryBoard is the resource print of an unknown arm64 board: 2 cores, so
// the frequency decides C2 / C3.
func mysteryBoard(mhz string) map[string]string {
	return map[string]string{"architecture-name": "arm64", "board-name": "Mystery", "cpu-count": "2",
		"cpu-frequency": mhz, "total-memory": "1073741824", "free-memory": "268435456", "cpu-load": "7",
		"uptime": "1d2h", "version": "7.16.2 (stable)", "platform": "MikroTik"}
}

// infoPollerOn is the info pass on the monolith's seams over db, its device
// link the fake runner *run points to at each pass.
func infoPollerOn(db *sql.DB, clock *testClock, run **fakeRunner) *InfoPoller {
	seams := monolithSeams(db, nil, ws.NewHub(), NewCadence(db, nil), clock.now)
	seams.Connect = connectFunc(func(string) (routeros.Runner, error) { return *run, nil })
	return NewInfoPoller(seams, nil, clock.now)
}

// The pass stores the class through the hysteresis — the first one at once
// with an audit row, a change only after 24 h of agreeing probes, the facts
// carrying the highest frequency ever seen, so a frequency-scaled print of
// an unknown board is not demoted —, the device's health and details, and
// its firmware compared with the stored feed.
func TestInfoPassStoresThroughTheSeams(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "r", Identity: "r", Address: "192.0.2.60", Status: "offline"})
	if err := queries.UpsertFirmwareRelease(db, queries.FirmwareRelease{Channel: "stable", Version: "7.17", FetchedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	t0 := at(12, 0, 0)
	clock := &testClock{t: t0}
	var run *fakeRunner
	p := infoPollerOn(db, clock, &run)
	dev := func() queries.Device {
		d, err := queries.GetDevice(db, "r")
		if err != nil {
			t.Fatal(err)
		}
		return *d
	}
	pass := func(at time.Time, resource map[string]string) {
		t.Helper()
		clock.set(at)
		run = infoDevice(resource)
		d := dev()
		p.refresh(context.Background(), deviceSpec(d, NewCadence(db, nil), at))
	}

	pass(t0, mysteryBoard("1200"))
	d := dev()
	if d.DeviceClass != "C3" || d.CPUMHzMax == nil || *d.CPUMHzMax != 1200 || d.CPUCount == nil || *d.CPUCount != 2 {
		t.Fatalf("first probe: class %q, max MHz %v, cores %v", d.DeviceClass, d.CPUMHzMax, d.CPUCount)
	}
	if d.Status != "online" || d.CPULoad == nil || *d.CPULoad != 7 || d.MemoryUsed == nil || *d.MemoryUsed != 805306368 ||
		d.Uptime == nil || *d.Uptime != "1d2h" || d.Board != "Mystery" || d.ROSVersion != "7.16.2 (stable)" ||
		d.Architecture != "arm64" || d.LastSeen == nil {
		t.Fatalf("health and details not stored: %+v", d)
	}
	fw, err := queries.GetFirmwareStatusByDevice(db, "r")
	if err != nil || fw.InstalledVersion != "7.16.2" || !fw.UpdateAvailable || fw.LatestVersion == nil || *fw.LatestVersion != "7.17" ||
		fw.RouterboardCurrent == nil || *fw.RouterboardCurrent != "7.16.2" {
		t.Fatalf("firmware = %+v, %v; want 7.16.2 with 7.17 available", fw, err)
	}

	// Scaled down to 600 MHz: the max seen keeps it C3, no candidate.
	pass(t0.Add(time.Hour), mysteryBoard("600"))
	if d := dev(); d.DeviceClass != "C3" || len(p.classes.pending) != 0 {
		t.Fatalf("scaled print: class %q, pending %v", d.DeviceClass, p.classes.pending)
	}
	if d := dev(); d.ClassProbedAt == nil || !d.ClassProbedAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("an agreeing probe must refresh the probe time: %v", d.ClassProbedAt)
	}

	// The device really became weaker (a VM resize, say): a print that
	// classifies C1 — the max seen no longer applies to a 1-core MIPS.
	weak := map[string]string{"architecture-name": "mipsbe", "board-name": "Mystery", "cpu-count": "1", "total-memory": "67108864"}
	pass(t0.Add(2*time.Hour), weak)
	if d := dev(); d.DeviceClass != "C3" {
		t.Fatalf("a change applied without the hysteresis: %q", d.DeviceClass)
	}
	pass(t0.Add(26*time.Hour), weak)
	if d := dev(); d.DeviceClass != "C1" || d.ClassProbedAt == nil || !d.ClassProbedAt.Equal(t0.Add(26*time.Hour)) {
		t.Fatalf("after 24 h of agreeing probes: class %q probed %v", d.DeviceClass, d.ClassProbedAt)
	}

	audit, err := queries.ListAuditLog(db, "r", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(audit) != 2 || audit[0].Action != "device_class_probed" || audit[0].Username != "" ||
		!strings.HasPrefix(audit[0].Detail, "C3 → C1 (Mystery, mipsbe, 1 core") || !strings.HasPrefix(audit[1].Detail, "C0 → C3 (Mystery, arm64, 2 cores, 1200 MHz") {
		t.Errorf("audit = %+v, want the two class changes by the system", audit)
	}
}

// What the pass reports: the resource read as one KindDeviceInfoSeen, then
// the firmware read as one KindFirmwareSeen, each in an Emit of its own and
// in that order (the device's commands are the resource print, then the two
// firmware prints). A failed resource read reports nothing and closes the
// session, unless it was only busy; a failed firmware read leaves the info
// stored; a device without RouterBOARD firmware reports none.
func TestInfoPassReportsWhatItRead(t *testing.T) {
	clock := &testClock{t: at(12, 0, 0)}
	spec := edgeproto.DeviceSpec{ID: "r", Name: "r", Online: true,
		Cadence: map[devclass.Tier]time.Duration{devclass.TierInventory: time.Hour}}
	build := func(run routeros.Runner, rec *emitRecorder, closed *[]string) *InfoPoller {
		return NewInfoPoller(Seams{
			Connect: connectFunc(func(string) (routeros.Runner, error) { return run, nil }),
			Sink:    rec,
		}, func(id string) { *closed = append(*closed, id) }, clock.now)
	}

	run := infoDevice(mysteryBoard("1200"))
	rec, closed := &emitRecorder{}, []string{}
	build(run, rec, &closed).refresh(context.Background(), spec)
	if len(rec.emits) != 2 || len(rec.emits[0]) != 1 || len(rec.emits[1]) != 1 ||
		rec.emits[0][0].Kind != edgeproto.KindDeviceInfoSeen || rec.emits[1][0].Kind != edgeproto.KindFirmwareSeen {
		t.Fatalf("emits = %+v, want the info then the firmware", rec.emits)
	}
	info := rec.emits[0][0].Body.(edgeproto.DeviceInfoSeen)
	if info.Class == nil || info.Class.Class != devclass.C3 || info.Class.Previous != devclass.C0Unknown ||
		info.CPULoad != 7 || info.MemoryTotal != 1073741824 || info.MemoryFree != 268435456 || info.Board != "Mystery" {
		t.Errorf("info = %+v", info)
	}
	if fw := rec.emits[1][0].Body.(edgeproto.FirmwareSeen); fw != (edgeproto.FirmwareSeen{Channel: "stable",
		InstalledVersion: "7.16.2", Routerboard: true, RouterboardCurrent: "7.16.2", RouterboardUpgrade: "7.16.2"}) {
		t.Errorf("firmware = %+v", fw)
	}
	if got := strings.Join(run.calls, " | "); !strings.HasPrefix(got, "/system/resource/print =.proplist=") ||
		run.countCalls("/system/package/update/print") != 1 || run.countCalls("/system/routerboard/print") != 1 || len(run.calls) != 3 {
		t.Errorf("commands = %s", got)
	}
	if len(closed) != 0 {
		t.Errorf("a good pass closed the session")
	}

	// No RouterBOARD (CHR): the firmware without it.
	run = infoDevice(mysteryBoard("1200"))
	delete(run.byCmd, "/system/routerboard/print")
	rec = &emitRecorder{}
	build(run, rec, &closed).refresh(context.Background(), spec)
	if len(rec.emits) != 2 || rec.emits[1][0].Body.(edgeproto.FirmwareSeen).Routerboard {
		t.Errorf("CHR: emits = %+v", rec.emits)
	}

	// The firmware read fails: the info is still reported.
	run = infoDevice(mysteryBoard("1200"))
	delete(run.byCmd, "/system/package/update/print")
	rec = &emitRecorder{}
	build(run, rec, &closed).refresh(context.Background(), spec)
	if len(rec.emits) != 1 || rec.emits[0][0].Kind != edgeproto.KindDeviceInfoSeen {
		t.Errorf("failed firmware read: emits = %+v", rec.emits)
	}

	// The resource read fails: nothing reported, the session closed — but
	// not when it was only busy with another loop's command.
	run = &fakeRunner{queue: []fakeReply{{err: errors.New("read: connection reset")}}}
	rec = &emitRecorder{}
	build(run, rec, &closed).refresh(context.Background(), spec)
	if len(rec.emits) != 0 || len(closed) != 1 || len(run.calls) != 1 {
		t.Errorf("failed read: emits %v, closed %v, calls %v", rec.emits, closed, run.calls)
	}
	busy := &routeros.TimeoutError{Command: "/system/resource/print", Queued: true}
	if !routeros.IsSessionBusy(busy) {
		t.Fatal("the busy error of this test is not one")
	}
	run = &fakeRunner{queue: []fakeReply{{err: busy}}}
	build(run, rec, &closed).refresh(context.Background(), spec)
	if len(rec.emits) != 0 || len(closed) != 1 {
		t.Errorf("busy session: emits %v, closed %v", rec.emits, closed)
	}

	// No session: nothing sent, nothing reported, nothing closed.
	rec = &emitRecorder{}
	NewInfoPoller(Seams{
		Connect: connectFunc(func(string) (routeros.Runner, error) { return nil, errors.New("dial: refused") }),
		Sink:    rec,
	}, func(id string) { closed = append(closed, id) }, clock.now).refresh(context.Background(), spec)
	if len(rec.emits) != 0 || len(closed) != 1 {
		t.Errorf("no session: emits %v, closed %v", rec.emits, closed)
	}
}

// A class the sink failed to store does not move the hysteresis: the
// candidate a disagreeing probe started is dropped again, so the 24 h count
// from a probe whose verdict was stored.
func TestInfoPassKeepsTheCandidateOfAStoredProbeOnly(t *testing.T) {
	clock := &testClock{t: at(12, 0, 0)}
	spec := edgeproto.DeviceSpec{ID: "r", Name: "r", Online: true, Class: devclass.C3,
		Cadence: map[devclass.Tier]time.Duration{devclass.TierInventory: time.Hour}}
	weak := map[string]string{"architecture-name": "mipsbe", "cpu-count": "1", "total-memory": "67108864"}
	rec := &emitRecorder{err: errors.New("database is locked")}
	p := NewInfoPoller(Seams{
		Connect: connectFunc(func(string) (routeros.Runner, error) { return infoDevice(weak), nil }),
		Sink:    rec,
	}, nil, clock.now)
	p.refresh(context.Background(), spec)
	if len(p.classes.pending) != 0 {
		t.Fatalf("a failed store left a candidate: %v", p.classes.pending)
	}
	rec.err = nil
	p.refresh(context.Background(), spec)
	if c, ok := p.classes.pending["r"]; !ok || c.class != devclass.C1 || !c.since.Equal(clock.now()) {
		t.Fatalf("pending = %v, want the C1 candidate of the stored probe", p.classes.pending)
	}
	// An earlier candidate survives a failed store as it was.
	clock.set(clock.now().Add(time.Hour))
	rec.err = errors.New("database is locked")
	p.refresh(context.Background(), spec)
	if c := p.classes.pending["r"]; !c.since.Equal(clock.now().Add(-time.Hour)) {
		t.Fatalf("pending = %v, want the candidate as it was", p.classes.pending)
	}
}

// The loop and the liveness check's enrichment of a new device never run
// two passes of one device at once.
func TestInfoPassRunsOneAtATimePerDevice(t *testing.T) {
	clock := &testClock{t: at(12, 0, 0)}
	spec := edgeproto.DeviceSpec{ID: "r", Name: "r", Online: true}
	var p *InfoPoller
	inner := 0
	p = NewInfoPoller(Seams{
		Connect: connectFunc(func(string) (routeros.Runner, error) {
			inner++
			p.refresh(context.Background(), spec) // a second pass while the first runs
			return nil, errors.New("stop here")
		}),
		Sink: &emitRecorder{},
	}, nil, clock.now)
	p.refresh(context.Background(), spec)
	if inner != 1 {
		t.Fatalf("connected %d times, want one pass", inner)
	}
	p.refresh(context.Background(), spec)
	if inner != 2 {
		t.Fatalf("a finished pass left the device busy")
	}
}

// A device that is gone from the list takes its class candidate with it: a
// device added again under the same ID starts its 24 h afresh.
func TestInfoPassForgetsTheCandidatesOfDeletedDevices(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "r", Identity: "r", Address: "192.0.2.61"})
	clock := &testClock{t: at(12, 0, 0)}
	seams := monolithSeams(db, nil, nil, NewCadence(db, nil), clock.now)
	seams.Connect = connectFunc(func(string) (routeros.Runner, error) { return nil, errors.New("not in this test") })
	p := NewInfoPoller(seams, nil, clock.now)
	p.clock = newTierClock(NewScheduleRegistry())
	p.classes.pending["r"] = classCandidate{class: devclass.C1, since: clock.now()}
	p.tick(context.Background(), clock.now())
	if _, ok := p.classes.pending["r"]; !ok {
		t.Fatal("a listed device lost its candidate")
	}
	if err := queries.DeleteDevice(db, "r"); err != nil {
		t.Fatal(err)
	}
	p.tick(context.Background(), clock.now())
	if len(p.classes.pending) != 0 {
		t.Errorf("pending = %v after the device was deleted", p.classes.pending)
	}
}

// The liveness check enriches a device it has never had details of (a fresh
// add) at once, instead of an inventory interval later — unless the device is
// paused: then only the ping runs.
func TestLivenessEnrichesANewDeviceUnlessPaused(t *testing.T) {
	routeros.SetDialPolicy(nil)
	db := pollerTestDB(t)
	fake := routerostest.NewDevice(t)
	fake.SetReply("/system/resource/print", map[string]string{"board-name": "CRS326", "version": "7.20", "cpu-count": "1"})
	dev := deviceAt("new", fake, "")
	dev.Status = "offline"
	mustCreateDevice(t, db, &dev)
	if err := queries.PauseDevicePolling(db, "new", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	pool := routeros.NewPool()
	t.Cleanup(pool.CloseAll)
	cadence := NewCadence(db, nil)
	lv := livenessOn(db, pool, cadence)
	stored := func() queries.Device {
		d, err := queries.GetDevice(db, "new")
		if err != nil {
			t.Fatal(err)
		}
		return *d
	}

	lv.pass(context.Background())
	if d := stored(); d.Status != "online" || d.Board != "" || fake.Logins() != 0 {
		t.Fatalf("paused: status %q, board %q, logins %d; want the ping alone", d.Status, d.Board, fake.Logins())
	}
	if err := queries.ResumeDevicePolling(db, "new"); err != nil {
		t.Fatal(err)
	}
	lv.pass(context.Background())
	if d := stored(); d.Board != "CRS326" || d.ROSVersion != "7.20" || d.DeviceClass == "" {
		t.Fatalf("not enriched: board %q, version %q, class %q", d.Board, d.ROSVersion, d.DeviceClass)
	}
}

// A device whose connection was edited — its address, port, TLS flag, pin or
// login — has no session any more: the pool forgot what it dialled it with,
// and no other loop can open one. The info pass, the one read that does,
// runs again at its next tick instead of an inventory interval later; an
// edit of anything else leaves the schedule alone, and a paused device waits
// for the end of its pause.
func TestInfoPassReconnectsADeviceWhoseConnectionChanged(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "r", Identity: "r", Address: "192.0.2.62", Username: "admin", PasswordEnc: "old",
		Status: "online"})
	clock := &testClock{t: at(12, 0, 0)}
	seams := monolithSeams(db, nil, nil, NewCadence(db, nil), clock.now)
	run := infoDevice(mysteryBoard("1400"))
	connects := 0
	seams.Connect = connectFunc(func(string) (routeros.Runner, error) { connects++; return run, nil })
	p := NewInfoPoller(seams, nil, clock.now)
	p.clock = newTierClock(NewScheduleRegistry())
	tick := func() int {
		t.Helper()
		clock.set(clock.now().Add(pollerTick))
		before := connects
		p.tick(context.Background(), clock.now())
		return connects - before
	}
	edit := func(change func(d *queries.Device)) {
		t.Helper()
		d, err := queries.GetDevice(db, "r")
		if err != nil {
			t.Fatal(err)
		}
		change(d)
		if err := queries.UpdateDevice(db, d); err != nil {
			t.Fatal(err)
		}
	}

	if n := tick(); n != 1 {
		t.Fatalf("the first look at the device connected %d times, want 1", n)
	}
	if n := tick() + tick(); n != 0 {
		t.Fatalf("%d more passes right after the first, want none before the next inventory read", n)
	}
	for what, change := range map[string]func(){
		"the address":   func() { edit(func(d *queries.Device) { d.Address = "192.0.2.63" }) },
		"the port":      func() { edit(func(d *queries.Device) { d.APIPort = 8729 }) },
		"TLS and a pin": func() { edit(func(d *queries.Device) { d.UseTLS, d.PinCertSHA256 = true, strings.Repeat("ab", 32) }) },
		"the pin":       func() { edit(func(d *queries.Device) { d.PinCertSHA256 = strings.Repeat("cd", 32) }) },
		"the user name": func() { edit(func(d *queries.Device) { d.Username = "nms-poll" }) },
		"the password": func() {
			if err := queries.SetDevicePassword(db, "r", "new"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		change()
		if n := tick(); n != 1 {
			t.Errorf("after an edit of %s the next tick connected %d times, want 1", what, n)
		}
		if n := tick() + tick(); n != 0 {
			t.Errorf("after an edit of %s: %d more passes, want one per change", what, n)
		}
	}

	// What is not the connection does not move the schedule.
	edit(func(d *queries.Device) { d.Notes, d.Identity = "rack 3", "r-renamed" })
	if n := tick(); n != 0 {
		t.Errorf("an edit of the notes and the name connected %d times", n)
	}

	// Paused: nothing but liveness runs; the new connection is taken up when
	// the pause ends.
	if err := queries.PauseDevicePolling(db, "r", clock.now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := queries.SetDevicePassword(db, "r", "newer"); err != nil {
		t.Fatal(err)
	}
	if n := tick() + tick(); n != 0 {
		t.Errorf("a paused device was connected to %d times", n)
	}
	clock.set(clock.now().Add(2 * time.Minute))
	if n := tick(); n != 1 {
		t.Errorf("after the pause the next tick connected %d times, want 1", n)
	}
}

// DialRev names a device's connection without giving it away: equal for the
// same connection, another value for any other, and nothing of the login to
// be read off it.
func TestDialRev(t *testing.T) {
	base := queries.Device{Address: "192.0.2.62", APIPort: 8728, Username: "admin", PasswordEnc: "s3cret-pass"}
	rev := dialRev(base)
	if rev == "" || rev != dialRev(base) {
		t.Fatalf("dialRev = %q, then %q: want one stable value", rev, dialRev(base))
	}
	if strings.Contains(rev, "s3cret") || strings.Contains(rev, "admin") || len(rev) != 16 {
		t.Errorf("dialRev = %q, want 16 opaque hex digits", rev)
	}
	for what, change := range map[string]func(d *queries.Device){
		"address":  func(d *queries.Device) { d.Address = "192.0.2.63" },
		"port":     func(d *queries.Device) { d.APIPort = 8729 },
		"TLS":      func(d *queries.Device) { d.UseTLS = true },
		"pin":      func(d *queries.Device) { d.PinCertSHA256 = strings.Repeat("ab", 32) },
		"username": func(d *queries.Device) { d.Username = "nms-poll" },
		"password": func(d *queries.Device) { d.PasswordEnc = "another" },
	} {
		d := base
		change(&d)
		if dialRev(d) == rev {
			t.Errorf("a changed %s left the DialRev as it was", what)
		}
	}
	// Fields that run into each other must not: user "ab" + password "c"
	// is not user "a" + password "bc".
	a, b := base, base
	a.Username, a.PasswordEnc = "ab", "c"
	b.Username, b.PasswordEnc = "a", "bc"
	if dialRev(a) == dialRev(b) {
		t.Error("two different logins have one DialRev")
	}
	// What is not the connection does not count.
	other := base
	other.Identity, other.Notes, other.Status, other.ROSVersion = "renamed", "rack 3", "offline", "7.25.2"
	if dialRev(other) != rev {
		t.Error("the name, notes, status or version changed the DialRev")
	}
}
