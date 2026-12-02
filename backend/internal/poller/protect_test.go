package poller

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/alerts"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/devsched"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/hygiene/hygienetest"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/routeros/routerostest"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// Protect mode on the loops' side (design 4.5): what the cadence makes of a
// device the per-device scheduler backs off from, and that its rows do not
// age meanwhile — each rule a twin of its pause test.

// protectStates is a settable protect state per device, as the scheduler's
// Protect answers it.
type protectStates struct {
	mu sync.Mutex
	m  map[string]devclass.Protect
}

func (p *protectStates) set(id string, pr devclass.Protect) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[string]devclass.Protect{}
	}
	p.m[id] = pr
}

func (p *protectStates) of(id string) devclass.Protect {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.m[id]
}

var (
	atL1 = devclass.Protect{Level: devclass.ProtectShed, Reason: "test"}
	atL2 = devclass.Protect{Level: devclass.ProtectMinimal, Reason: "test"}
)

// The manager's cadence applies the scheduler's protect state: at L1 the
// stretched tiers run ×4 and the shed ones not at all, at L2 only the CPU
// sample, every 120 s; while the reads get their cadence back, the groups
// not yet restored run stretched. Every device spec carries the state.
func TestCadenceAppliesProtectMode(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"sw": devclass.C1})
	cs := NewCadence(db, nil)
	dev, err := queries.GetDevice(db, "sw")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	counters := cs.Interval(*dev, devclass.TierCounters, now)
	arp := cs.Interval(*dev, devclass.TierARP, now)
	if counters != time.Minute || arp != 30*time.Minute {
		t.Fatalf("C1 plan: counters %v, ARP %v", counters, arp)
	}
	var states protectStates
	useProtect(cs, states.of)

	states.set("sw", atL1)
	if got := cs.Interval(*dev, devclass.TierCounters, now); got != 4*counters {
		t.Errorf("L1 counters interval = %v, want ×4", got)
	}
	if got := cs.Interval(*dev, devclass.TierARP, now); got != 4*arp {
		t.Errorf("L1 ARP interval (what its rows are written at) = %v, want ×4", got)
	}
	if runInterval(cs, *dev, devclass.TierARP, now) != 0 || runInterval(cs, *dev, devclass.TierCounters, now) != 4*counters {
		t.Error("L1: ARP not suspended, or Tier 0 not run stretched")
	}
	if !frozen(cs, *dev, now) {
		t.Error("an L1 device's rows age")
	}
	spec := deviceSpec(*dev, cs, now)
	if spec.Protect.Level != devclass.ProtectShed || !spec.Frozen() || spec.RunInterval(devclass.TierARP) != 0 ||
		spec.RunInterval(devclass.TierCounters) != 4*counters || spec.RunInterval(devclass.TierCPU) != time.Minute {
		t.Errorf("L1 spec: protect %+v, ARP %v, counters %v, CPU %v", spec.Protect, spec.RunInterval(devclass.TierARP),
			spec.RunInterval(devclass.TierCounters), spec.RunInterval(devclass.TierCPU))
	}

	states.set("sw", atL2)
	spec = deviceSpec(*dev, cs, now)
	if spec.RunInterval(devclass.TierCPU) != 2*time.Minute || spec.RunInterval(devclass.TierCounters) != 0 || !spec.Frozen() {
		t.Errorf("L2 spec: CPU %v, counters %v, frozen %v", spec.RunInterval(devclass.TierCPU), spec.RunInterval(devclass.TierCounters), spec.Frozen())
	}

	states.set("sw", devclass.Protect{Restoring: true, Restored: 1})
	spec = deviceSpec(*dev, cs, now)
	if spec.Frozen() || spec.RunInterval(devclass.TierCounters) != counters || spec.RunInterval(devclass.TierARP) != 4*arp {
		t.Errorf("restoring spec: frozen %v, counters %v, ARP %v; want Tier 0 back, ARP still stretched",
			spec.Frozen(), spec.RunInterval(devclass.TierCounters), spec.RunInterval(devclass.TierARP))
	}
	if frozen(newFleetCadence(db), *dev, now) || protectOf(newFleetCadence(db), *dev, now).Protected() {
		t.Error("a cadence without protect mode reports it")
	}
}

// The staleness rules of the map, the role graph and the FDB freeze while a
// device is protected, as they do while it is paused.
func TestAgeRulesFreezeWhileProtected(t *testing.T) {
	cs := &stubCadence{iv: map[devclass.Tier]time.Duration{
		devclass.TierNeighbors: 2 * time.Minute, devclass.TierRoutes: time.Minute, devclass.TierBridgeHosts: 5 * time.Minute,
	}}
	dev := queries.Device{ID: "sw"}
	now := time.Now()
	if _, frozenRows := NeighborAge(cs)(dev, now); frozenRows {
		t.Fatal("neighbor rows of an unprotected device frozen")
	}
	cs.protect = map[string]devclass.Protect{"sw": atL1}
	if _, frozenRows := NeighborAge(cs)(dev, now); !frozenRows {
		t.Error("neighbor rows of an L1 device age")
	}
	if _, frozenRows := UplinkAge(cs)(dev, now); !frozenRows {
		t.Error("egress rows of an L1 device age")
	}
	newest := map[string]time.Time{"sw": now.Add(-3 * time.Hour)}
	cut := portHostsCutoffs(cs, []queries.Device{dev}, newest, now)
	if want := newest["sw"].Add(-portHostsWindow(cs, dev, now)); !cut["sw"].Equal(want) {
		t.Errorf("FDB cutoff of an L1 device = %v, want its newest dump less the window (%v)", cut["sw"], want)
	}
	// While the reads get their cadence back, nothing is frozen any more —
	// the neighbor tier still runs stretched, and its rows are judged by it.
	cs.protect["sw"] = devclass.Protect{Restoring: true, Restored: 1}
	window, frozenRows := NeighborAge(cs)(dev, now)
	if frozenRows || window != neighborWindowReads*4*2*time.Minute {
		t.Errorf("restoring: neighbor window %v (frozen %v), want 3 stretched reads", window, frozenRows)
	}
}

// The network-health prune leaves a protected device's rows alone.
func TestNetworkHealthPruneKeepsAProtectedDevicesRows(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"r3": devclass.C3, "held": devclass.C3})
	now := time.Now().UTC().Truncate(time.Second)
	for _, id := range []string{"r3", "held"} {
		if err := queries.UpsertInterfaceState(db, &queries.InterfaceState{ID: id + ":ether1", DeviceID: id, InterfaceName: "ether1"}, queries.Stamp{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE interface_state SET last_polled = ?`, sqlStamp(now.Add(-2*time.Hour))); err != nil {
		t.Fatal(err)
	}
	cs := healthCadence(db)
	var states protectStates
	states.set("held", atL2)
	useProtect(cs, states.of)
	prune := newHealthPrune(db, cs, func(time.Time) time.Duration { return time.Minute })
	if err := prune.run(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	if n, held := countRows(t, db, `SELECT COUNT(*) FROM interface_state`), countRows(t, db,
		`SELECT COUNT(*) FROM interface_state WHERE device_id = 'held'`); n != 1 || held != 1 {
		t.Errorf("interface rows left = %d (%d of the protected device), want only the protected device's", n, held)
	}
}

// The neighbor sweep leaves a protected device's rows alone.
func TestSweepNeighborsKeepsAProtectedDevicesRows(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "sw", Identity: "sw", Address: "192.0.2.10"})
	mustCreateDevice(t, db, &queries.Device{ID: "held", Identity: "held", Address: "192.0.2.11"})
	now := time.Now().UTC()
	for _, id := range []string{"sw", "held"} {
		if err := queries.UpsertNeighbor(db, &queries.Neighbor{ID: id + ":ether1:x", DeviceID: id, LocalInterface: "ether1", NeighborMAC: "02:00:00:00:10:01"}, queries.Stamp{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE neighbors SET last_seen = ?`, sqlStamp(now.Add(-30*time.Hour))); err != nil {
		t.Fatal(err)
	}
	cs := NewCadence(db, nil)
	var states protectStates
	states.set("held", atL1)
	useProtect(cs, states.of)
	(&Manager{db: db, cadence: cs}).sweepNeighbors(now)
	rows, _ := queries.ListAllNeighbors(db)
	if len(rows) != 1 || rows[0].DeviceID != "held" {
		t.Errorf("neighbors left = %+v, want only the protected device's", rows)
	}
}

// A switch protect mode backs off from cannot tell a client away: its table
// is not being read as its cadence says.
func TestPresenceIgnoresAProtectedSwitch(t *testing.T) {
	db := pollerTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	mustCreateDevice(t, db, &queries.Device{ID: "sw", Identity: "sw", Address: "192.0.2.2"})
	setClass(t, db, "sw", devclass.C1)
	// Long enough ago that even L1's stretched dump window (3 × 4 × 15 min)
	// would not hide the absence: only the freeze does.
	left := now.Add(-13 * time.Hour)
	arpRead(t, db, leftMAC, "192.0.2.101")
	dumpBridge(t, db, "sw", left, leftMAC, otherMAC)
	dumpBridge(t, db, "sw", now.Add(-time.Minute), otherMAC)
	cs := NewCadence(db, nil)
	m, err := queries.GetMACLookup(db, leftMAC)
	if err != nil {
		t.Fatal(err)
	}
	p, err := LoadPresence(db, cs, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, away := p.Away(m); !away {
		t.Fatal("the client is not away from a switch that is read (the test's premise)")
	}
	var states protectStates
	states.set("sw", atL1)
	useProtect(cs, states.of)
	if p, err = LoadPresence(db, cs, now); err != nil {
		t.Fatal(err)
	}
	if _, away := p.Away(m); away {
		t.Error("a protected switch's table told a client away")
	}
	if got := ClientInactiveAfter(db, cs, now); got != defaultClientInactiveAfter {
		t.Errorf("inactive time with only a protected ARP reader = %v, want the default %v", got, defaultClientInactiveAfter)
	}
}

// At L1 a device's Tier 0 read runs every fourth counter interval; at L2 it
// is not read at all, and its snapshot and rates do not expire.
func TestPortStatsProtectedDeviceStretchesAndNothingAges(t *testing.T) {
	run := switchRunner("1000")
	c, clock := newTestPortStats(t, run)
	cs := &stubCadence{
		iv:      map[devclass.Tier]time.Duration{devclass.TierCounters: 15 * time.Second, devclass.TierEthernet: 5 * time.Minute},
		paused:  map[string]bool{},
		protect: map[string]devclass.Protect{},
	}
	c.UseCadence(cs)
	const iv = 15 * time.Second
	ctx := context.Background()
	c.cycle(ctx, iv) // 12:00:05: baseline
	clock.set(at(12, 0, 20))
	c.cycle(ctx, iv)

	tier0 := func(from int) int {
		n := 0
		for _, call := range run.calls[from:] {
			if strings.HasPrefix(call, "/interface/print") {
				n++
			}
		}
		return n
	}
	cs.protect["sw"] = atL1
	before := len(run.calls)
	for ts := at(12, 0, 35); ts.Before(at(12, 10, 35)); ts = ts.Add(iv) {
		clock.set(ts)
		c.cycle(ctx, iv)
	}
	if n := tier0(before); n < 9 || n > 11 {
		t.Errorf("Tier 0 reads in 10 min at L1 = %d, want one a minute (×4 of 15 s)", n)
	}

	cs.protect["sw"] = atL2
	before = len(run.calls)
	_, lastRead, _ := c.DeviceSnapshot("sw")
	for ts := at(12, 10, 35); ts.Before(at(13, 10, 35)); ts = ts.Add(iv) {
		clock.set(ts)
		c.cycle(ctx, iv)
	}
	if len(run.calls) != before {
		t.Errorf("an L2 device was read: %q", run.calls[before:])
	}
	if _, readAt, ok := c.DeviceSnapshot("sw"); !ok || !readAt.Equal(lastRead) {
		t.Errorf("L2 snapshot: ok=%v read at %v, want the last read (%v) still served", ok, readAt, lastRead)
	}
	if r := snapshotRate(t, c, "sw", "ether1"); r.DeviceID != "sw" {
		t.Errorf("L2 rate gone: %+v", r)
	}
}

// A protected controller's registration read does not expire and its
// clients are not taken for gone, as with a paused one.
func TestWifiTrackerProtectedControllerNoAbsence(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"ap3": devclass.C3, "held": devclass.C3})
	const x, z = "02:00:00:00:A0:01", "02:00:00:00:A0:03"
	runners := map[string]*fakeRunner{"ap3": wifiController(x), "held": wifiController(z)}
	clock := &testClock{t: at(12, 0, 0)}
	cs := NewCadence(db, nil)
	var states protectStates
	useProtect(cs, states.of)
	seams := monolithSeams(db, nil, ws.NewHub(), cs, clock.now)
	seams.Exec = scriptedExec(runners)
	wt := newWifiOn(seams, clock)

	wt.poll(context.Background())
	if joins := wifiEvents(t, db, "join"); len(joins) != 2 {
		t.Fatalf("joins after the first reads = %v, want x and z", joins)
	}
	states.set("held", atL2)
	heldCalls := len(runners["held"].calls)
	for ts := at(12, 0, 30); !ts.After(at(13, 0, 0)); ts = ts.Add(30 * time.Second) {
		clock.set(ts)
		wt.poll(context.Background())
	}
	if len(runners["held"].calls) != heldCalls {
		t.Errorf("an L2 controller was read: %q", runners["held"].calls[heldCalls:])
	}
	if left := wifiEvents(t, db, "leave"); len(left) != 0 {
		t.Errorf("leaves = %v, want none: z is on a protected controller", left)
	}
	// Its last read stands (a watched client's signal is taken from it).
	if _, ok := wt.Reading(z); !ok {
		t.Error("the protected controller's last registration read expired")
	}

	// A restart: the tracker has only the positions wifi_history restores,
	// no read of the protected controller — z is unobserved, not absent.
	wt2 := newWifiOn(seams, clock)
	wt2.restore() // what Run does first
	if len(wt2.clients) != 2 {
		t.Fatalf("restored %d client positions, want x and z", len(wt2.clients))
	}
	for ts := at(13, 0, 30); !ts.After(at(14, 0, 0)); ts = ts.Add(30 * time.Second) {
		clock.set(ts)
		wt2.poll(context.Background())
	}
	if left := wifiEvents(t, db, "leave"); len(left) != 0 {
		t.Errorf("after a restart: leaves = %v, want none — z's controller is protected, not read", left)
	}
}

// Device pings and speed tests are refused at L1 and L2: the probe is
// skipped without a sample.
func TestProbesSkipAProtectedDevice(t *testing.T) {
	devices := map[string]*edgeproto.DeviceSpec{"r": {ID: "r", Name: "r", Online: true, Protect: atL1}}
	if reason, skip := probingDevice(edgeproto.ProbeSpec{DeviceID: "r"}, devices); reason != "" || !skip {
		t.Errorf("probe from an L1 device: reason %q, skipped %v; want skipped without a sample", reason, skip)
	}
	devices["r"].Protect = devclass.Protect{Restoring: true, Restored: 2}
	if reason, skip := probingDevice(edgeproto.ProbeSpec{DeviceID: "r"}, devices); reason != "" || skip {
		t.Errorf("probe from a device back at L0: reason %q, skipped %v", reason, skip)
	}
}

// A scheduled audit steps aside while protect mode backs off from the
// device, and the audit tier is not started at L1.
func TestScheduledAuditStepsAsideWhileProtected(t *testing.T) {
	h := newAuditHarness(t)
	h.add("sw", hygienetest.Load(t, "switch48_clean")) // C1: a read every 20 s
	h.cs.protect = map[string]devclass.Protect{}
	h.run(auditStartupDelay + 30*time.Second)
	if n := h.count("sw"); n < 1 || n > 3 {
		t.Fatalf("%d audit reads before protect mode, want the pass started", n)
	}
	h.cs.protect["sw"] = atL1
	sent := h.count("sw")
	h.run(10 * time.Minute)
	if h.count("sw") != sent || h.a.Running("sw") != edgeproto.AuditKindAudit {
		t.Fatalf("at L1: %d more reads, running %q; want the audit waiting", h.count("sw")-sent, h.a.Running("sw"))
	}
	h.cs.protect["sw"] = devclass.Protect{}
	h.run(10 * time.Minute)
	if h.count("sw") <= sent {
		t.Fatal("the audit did not go on after protect mode")
	}
}

// The device-minutes carry the highest protect level of each minute, and a
// minute without coverage at L2 is a protected gap.
func TestDeviceMinutesCarryTheProtectLevel(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "sw", Identity: "sw", Address: "192.0.2.5"})
	r := NewLoadRecorder(db)
	r.started = at(12, 0, 0)
	r.NoteProtect("sw", devclass.ProtectShed, at(12, 1, 30))
	r.NoteProtect("sw", devclass.ProtectMinimal, at(12, 3, 0))
	r.NoteProtect("sw", devclass.ProtectShed, at(12, 5, 10))
	cov := []DeviceMinuteCoverage{
		{DeviceID: "sw", Minute: at(12, 0, 0), PolledSeconds: 60, Reads: 1},
		{DeviceID: "sw", Minute: at(12, 1, 0), PolledSeconds: 60, Reads: 1},
	}
	rows := r.MinuteRows(at(12, 7, 0), cov, func() ([]string, bool) { return []string{"sw"}, true })
	want := []struct {
		level int64
		gap   string
	}{
		{0, ""}, {1, ""}, {1, queries.GapNotPolled}, {2, queries.GapProtected}, {2, queries.GapProtected},
		{2, queries.GapProtected}, {1, queries.GapNotPolled},
	}
	if len(rows) != len(want) {
		t.Fatalf("%d rows, want %d", len(rows), len(want))
	}
	for i, w := range want {
		if rows[i].ProtectLevel != w.level || rows[i].GapReason != w.gap {
			t.Errorf("minute 12:%02d: level %d gap %q, want %d %q", i, rows[i].ProtectLevel, rows[i].GapReason, w.level, w.gap)
		}
	}
}

// The device page's polling view shows the protect state while the device
// is protected or its reads get their cadence back, and nothing otherwise.
func TestPollingViewShowsProtectMode(t *testing.T) {
	reg := NewScheduleRegistry()
	dev := queries.Device{ID: "sw"}
	now := time.Now()
	if p := reg.Polling(dev, now); p.Protect != nil {
		t.Fatalf("protect without the scheduler: %+v", p.Protect)
	}
	var states protectStates
	reg.UseProtect(states.of)
	if p := reg.Polling(dev, now); p.Protect != nil {
		t.Fatalf("protect at L0: %+v", p.Protect)
	}
	since := now.Add(-time.Hour)
	states.set("sw", devclass.Protect{Level: devclass.ProtectShed, Since: since, Reason: "CPU at or above 70 %"})
	p := reg.Polling(dev, now)
	if p.Protect == nil || p.Protect.Level != "L1" || p.Protect.Reason != "CPU at or above 70 %" ||
		p.Protect.Since == nil || !p.Protect.Since.Equal(since.UTC().Truncate(time.Second)) {
		t.Fatalf("L1 view = %+v", p.Protect)
	}
	states.set("sw", devclass.Protect{Restoring: true, Restored: 3})
	if p := reg.Polling(dev, now); p.Protect == nil || !p.Protect.Restoring || p.Protect.RestoredGroups != 3 ||
		p.Protect.Groups != devclass.RestoreGroups() || p.Protect.Level != "L0" {
		t.Fatalf("restoring view = %+v", p.Protect)
	}
}

// Protect mode starts a diagnose pass once per episode (design 4.5): at the
// next look after the device entered L1, budgeted like any other.
func TestProtectEpisodeStartsADiagnosePass(t *testing.T) {
	h := newAuditHarness(t)
	h.add("sw", hygienetest.Load(t, "switch48_clean"))
	h.cs.protect = map[string]devclass.Protect{}
	h.run(time.Minute) // before the start-up delay: no audit yet
	since := h.clock.now()
	h.cs.protect["sw"] = devclass.Protect{Level: devclass.ProtectShed, Since: since, Reason: "test"}
	h.run(alertScanEvery + time.Second)
	if got := h.a.Running("sw"); got != edgeproto.AuditKindDiagnose {
		t.Fatalf("running %q after entering L1, want the diagnose pass", got)
	}
	h.run(10 * time.Minute)
	run := h.lastRun("sw", queries.AuditKindDiagnose)
	if run == nil || run.Reason != PassProtectMode || run.Status != queries.AuditComplete || run.StartedAt.Before(since.Truncate(time.Second)) {
		t.Fatalf("diagnose run = %+v, want a complete pass for the episode", run)
	}
	// The same episode is answered: no second pass while it lasts.
	h.run(2 * time.Hour)
	if n := countRows(t, h.db, `SELECT COUNT(*) FROM device_audit_runs WHERE kind = ?`, queries.AuditKindDiagnose); n != 1 {
		t.Fatalf("%d diagnose passes in one episode, want 1", n)
	}
	// A new episode, past the hourly budget: another one.
	h.cs.protect["sw"] = devclass.Protect{Level: devclass.ProtectShed, Since: h.clock.now(), Reason: "again"}
	h.run(alertScanEvery + 10*time.Minute)
	if n := countRows(t, h.db, `SELECT COUNT(*) FROM device_audit_runs WHERE kind = ?`, queries.AuditKindDiagnose); n != 2 {
		t.Fatalf("%d diagnose passes after a second episode, want 2", n)
	}
	if PassProtectMode != alerts.RuleNMSProtectMode {
		t.Fatalf("PassProtectMode = %q, want the alert rule's name %q: the pass is that alert's likely cause",
			PassProtectMode, alerts.RuleNMSProtectMode)
	}
}

// slowRefusing is a Dedicated whose slow lane refuses every session.
type slowRefusing struct{ dials int }

func (s *slowRefusing) Dedicated(context.Context, string, time.Duration) (routeros.Runner, func(), error) {
	s.dials++
	return nil, nil, &devsched.BusyError{DeviceID: "d1", RetryAfter: time.Minute}
}

// A speed test or an auto-traceroute the slow lane refuses leaves nothing
// behind: no sample, no traceroute run — it was not tried; the next cycle
// asks again.
func TestSlowLaneRefusalLeavesNoSample(t *testing.T) {
	r := newSpeedRig(t)
	fake := routerostest.NewDevice(t)
	dev := deviceAt("d1", fake, "")
	mustCreateDevice(t, r.db, &dev)
	r.addTest(t, queries.SpeedTest{ID: "st", DeviceID: "d1", URL: "http://192.0.2.1/x", Enabled: true})
	seams := monolithSeams(r.db, nil, ws.NewHub(), NewCadence(r.db, nil), time.Now)
	refusing := &slowRefusing{}
	seams.Dedicated = refusing
	NewSpeedTestPoller(seams, time.Hour, nil).poll(context.Background())
	if got := r.samples(t, "st"); len(got) != 0 || refusing.dials != 1 || fake.Conns() != 0 {
		t.Fatalf("refused: samples %+v, %d session asks, %d connections; want one ask and nothing else", got, refusing.dials, fake.Conns())
	}
	if run, refused := traceFromDevice(context.Background(), refusing, edgeproto.ProbeSpec{DeviceID: "d1", Address: "198.51.100.7"}); refused == nil || run.Error != "" {
		t.Fatalf("traceroute refused by the slow lane: run %+v, refused %v; want a refusal and no run error", run, refused)
	}
	if _, refused := traceFromDevice(context.Background(), refusingDedicated{}, edgeproto.ProbeSpec{DeviceID: "d1"}); refused != nil {
		t.Fatalf("an ordinary session failure counted as a slow-lane refusal: %v", refused)
	}
}

// With MIKROTIK_NMS_TENURE=enforce the pollers list only the devices this
// process owns, each observation is stamped with its device's generation,
// and what is read of a device another owner holds is quarantined, not
// written.
func TestManagerUnderTenure(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "mine", Identity: "mine", Address: "192.0.2.21", Status: "online"})
	mustCreateDevice(t, db, &queries.Device{ID: "theirs", Identity: "theirs", Address: "192.0.2.22", Status: "online"})
	for _, q := range []string{
		`INSERT INTO edges (id, name, created_at) VALUES ('edge-a', 'site A', 0)`,
		`UPDATE ownership_tenure SET state = 'released', released_at = 0 WHERE subject_id = 'theirs'`,
		`INSERT INTO ownership_tenure (subject_kind, subject_id, generation, edge_id, state, granted_at, actor)
		 VALUES ('device', 'theirs', 2, 'edge-a', 'active', 0, 'test')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	cfg := pollingOffConfig()
	cfg.Tenure, cfg.FlowListen = config.TenureEnforce, nil
	m := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg)
	specs, err := m.seams.Config.Devices()
	if err != nil || len(specs) != 1 || specs[0].ID != "mine" || specs[0].OwnerGen != 1 {
		t.Fatalf("device list under tenure = %+v (%v), want only mine, generation 1", specs, err)
	}
	seen := func(id string) edgeproto.Observation {
		return edgeproto.Observation{Kind: edgeproto.KindInterfacesSeen, Subject: id,
			Body: edgeproto.InterfacesSeen{Upserts: []edgeproto.Interface{{Name: "ether1", Type: "ether"}}}}
	}
	if err := m.seams.Sink.Emit(context.Background(), nil, seen("mine"), seen("theirs")); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM interfaces WHERE device_id = 'mine'`); n != 1 {
		t.Errorf("the owned device's record was not written (%d rows)", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM interfaces WHERE device_id = 'theirs'`); n != 0 {
		t.Errorf("another owner's device was written in this process's name (%d rows)", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM ingest_quarantine WHERE device_id = 'theirs' AND owner_gen = 0`); n != 1 {
		t.Errorf("%d quarantined records of the other owner's device, want 1, stamped with no generation", n)
	}

	// Off: every device is listed and nothing is fenced.
	cfg.Tenure = config.TenureOff
	if specs, _ := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg).seams.Config.Devices(); len(specs) != 2 {
		t.Errorf("tenure off lists %d devices, want both", len(specs))
	}
}

// Both flags: the fenced sink tenure puts in place stamps under the
// configured ingest semantics too — under v2 the record's read time.
func TestManagerUnderTenureAndIngestV2(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "mine", Identity: "mine", Address: "192.0.2.21", Status: "online"})
	cfg := pollingOffConfig()
	cfg.Tenure, cfg.IngestSemantics, cfg.FlowListen = config.TenureEnforce, config.IngestV2, nil
	m := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg)
	read := time.Date(2025, 6, 1, 10, 0, 0, 0, time.UTC)
	if err := m.seams.Sink.Emit(context.Background(), nil, edgeproto.Observation{Kind: edgeproto.KindInterfacesSeen,
		Subject: "mine", ObservedAt: read,
		Body: edgeproto.InterfacesSeen{Upserts: []edgeproto.Interface{{Name: "ether1", Type: "ether"}}}}); err != nil {
		t.Fatal(err)
	}
	var stamped string
	if err := db.QueryRow(`SELECT CAST(last_updated AS TEXT) FROM interfaces WHERE device_id = 'mine'`).Scan(&stamped); err != nil {
		t.Fatal(err)
	}
	if stamped != "2025-06-01 10:00:00" {
		t.Fatalf("last_updated = %q under tenure and v2, want the read's time", stamped)
	}
	// Without its read's time the record is refused, fence or not.
	if err := m.seams.Sink.Emit(context.Background(), nil, edgeproto.Observation{Kind: edgeproto.KindInterfacesSeen,
		Subject: "mine", Body: edgeproto.InterfacesSeen{Upserts: []edgeproto.Interface{{Name: "ether2", Type: "ether"}}}}); err == nil {
		t.Fatal("a record without observed_at was applied under v2")
	}
}
