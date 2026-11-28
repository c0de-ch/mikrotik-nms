package poller

import (
	"context"
	"database/sql"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// routerDevice answers the topology reads: two neighbors — one listed twice —
// and a row without a MAC address, and one default route.
func routerDevice() *fakeRunner {
	return &fakeRunner{byCmd: map[string]fakeReply{
		"/ip/neighbor/print": rep(
			map[string]string{"interface": "ether2", "address": "192.0.2.3", "mac-address": "02:00:00:00:00:03",
				"identity": "ap", "platform": "MikroTik", "board": "cAP ax", "version": "7.19", "interface-name": "ether1",
				"discovered-by": "mndp"},
			map[string]string{"interface": "ether3", "address": "192.0.2.9", "identity": "no-mac"},
			map[string]string{"interface": "ether1", "address": "192.0.2.2", "mac-address": "02:00:00:00:00:02",
				"identity": "sw", "interface-name": "sfp1", "discovered-by": "mndp"},
			map[string]string{"interface": "ether1", "address": "192.0.2.2", "mac-address": "02:00:00:00:00:02",
				"identity": "sw", "interface-name": "sfp1", "discovered-by": "lldp"},
		),
		"/ip/route/print": rep(map[string]string{"active": "true", "dst-address": "0.0.0.0/0", "gateway": "198.51.100.1",
			"immediate-gw": "198.51.100.1%ether1"}),
	}}
}

// topoReadsOn builds the topology reads over db with scripted devices, the
// given sink (nil: the monolith's) and a fake clock.
func topoReadsOn(t *testing.T, db *sql.DB, sink edgeproto.Sink, portStats *PortStatsCollector,
	devices map[string]*fakeRunner) (*TopologyPoller, *testClock) {
	t.Helper()
	clock := &testClock{t: at(12, 0, 0)}
	seams := monolithSeams(db, nil, NewCadence(db, nil), clock.now)
	seams.Exec = scriptedExec(devices)
	if sink != nil {
		seams.Sink = sink
	}
	p := NewTopologyPoller(seams, portStats, clock.now)
	p.clock, p.stagger = newTierClock(NewScheduleRegistry()), 0
	p.clock.phase, p.clock.spread = noJitter, noSpread
	return p, clock
}

// Each read goes to the sink in an Emit of its own, per device: the
// neighbors as one observation per row with a MAC address, in the reply's
// order, then the egress with the interfaces of the port-stats snapshot, or
// without one when there is none. A device that is not online is not read.
func TestTopologyReadsReportEachReadToTheSink(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "a", Identity: "a", Address: "192.0.2.1"})
	mustCreateDevice(t, db, &queries.Device{ID: "b", Identity: "b", Address: "192.0.2.12"})
	mustCreateDevice(t, db, &queries.Device{ID: "c", Identity: "c", Address: "192.0.2.13", Status: "offline"})
	portStats := NewPortStatsCollector(db, nil, nil)
	portStats.ingest("b", []routeros.InterfaceStats{
		{Name: "ether1", Type: "ether", Running: true},
		{Name: "wg0", Type: "wg", Running: true, Disabled: true},
	}, time.Now().UTC(), 15*time.Second)
	runners := map[string]*fakeRunner{"a": routerDevice(), "b": routerDevice(), "c": routerDevice()}
	sink := &emitRecorder{}
	p, clock := topoReadsOn(t, db, sink, portStats, runners)

	if !p.poll(context.Background()) {
		t.Fatal("poll did not finish its tick")
	}
	if n := len(runners["c"].calls); n != 0 {
		t.Errorf("the offline device was sent %d commands", n)
	}
	if len(sink.emits) != 4 {
		t.Fatalf("%d Emits, want the neighbors and the egress of a and of b, one each", len(sink.emits))
	}
	for i, want := range []struct {
		device string
		kind   edgeproto.Kind
	}{{"a", edgeproto.KindNeighborSeen}, {"a", edgeproto.KindUplinksSeen}, {"b", edgeproto.KindNeighborSeen}, {"b", edgeproto.KindUplinksSeen}} {
		if sink.txs[i] != nil {
			t.Errorf("Emit %d with a transaction", i)
		}
		for _, o := range sink.emits[i] {
			if o.Kind != want.kind || o.Subject != want.device || !o.ObservedAt.Equal(clock.now()) || o.OwnerGen != 0 || o.UID != "" {
				t.Errorf("Emit %d: %+v, want a %s of %s at the read's time, no owner generation, no UID", i, o, want.kind, want.device)
			}
		}
	}

	ap := edgeproto.NeighborSeen{LocalInterface: "ether2", Address: "192.0.2.3", MAC: "02:00:00:00:00:03", Identity: "ap",
		Platform: "MikroTik", Board: "cAP ax", Version: "7.19", RemoteInterface: "ether1", DiscoveredBy: "mndp"}
	sw := edgeproto.NeighborSeen{LocalInterface: "ether1", Address: "192.0.2.2", MAC: "02:00:00:00:00:02", Identity: "sw",
		RemoteInterface: "sfp1", DiscoveredBy: "mndp"}
	swAgain := sw
	swAgain.DiscoveredBy = "lldp"
	var neighbors []edgeproto.NeighborSeen
	for _, o := range sink.emits[0] {
		neighbors = append(neighbors, o.Body.(edgeproto.NeighborSeen))
	}
	if want := []edgeproto.NeighborSeen{ap, sw, swAgain}; !slices.Equal(neighbors, want) {
		t.Errorf("a's neighbors reported = %+v, want %+v", neighbors, want)
	}

	route := []edgeproto.DefaultRoute{{Gateway: "198.51.100.1", Interface: "ether1"}}
	for i, want := range map[int]edgeproto.UplinksSeen{
		1: {Routes: route},
		3: {Routes: route, InterfacesKnown: true, Interfaces: []edgeproto.DeviceInterface{
			{Name: "ether1", Type: "ether", Running: true},
			{Name: "wg0", Type: "wg", Running: true, Disabled: true},
		}},
	} {
		if got := sink.emits[i]; len(got) != 1 || !reflect.DeepEqual(got[0].Body, want) {
			t.Errorf("%s's egress reported = %+v, want %+v", sink.emits[i][0].Subject, got, want)
		}
	}

	// Nothing is due five seconds later.
	clock.set(at(12, 0, 5))
	if !p.poll(context.Background()) || len(sink.emits) != 4 {
		t.Errorf("a tick with nothing due: %d Emits more", len(sink.emits)-4)
	}

	// A deleted device leaves the schedule.
	if err := queries.DeleteDevice(db, "b"); err != nil {
		t.Fatal(err)
	}
	p.poll(context.Background())
	if end := p.clock.lastEnd("b", devclass.TierNeighbors); !end.IsZero() {
		t.Errorf("the deleted device's neighbor read is still in the schedule (%v)", end)
	}
	if end := p.clock.lastEnd("a", devclass.TierNeighbors); end.IsZero() {
		t.Error("a's neighbor read left the schedule")
	}
}

// A read that fails reports nothing — the stored rows stay — and counts as
// the tier's run.
func TestTopologyReadsThatFailReportNothing(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "a", Identity: "a", Address: "192.0.2.1"})
	run := &fakeRunner{byCmd: map[string]fakeReply{}} // both reads trap
	sink := &emitRecorder{}
	p, clock := topoReadsOn(t, db, sink, nil, map[string]*fakeRunner{"a": run})
	p.poll(context.Background())
	clock.set(at(12, 0, 30))
	p.poll(context.Background())
	if len(sink.emits) != 0 {
		t.Errorf("failed reads reported %+v", sink.emits)
	}
	if len(run.calls) != 2 {
		t.Errorf("calls = %q, want one neighbor and one route read", run.calls)
	}
}

func storedNeighbors(t *testing.T, db *sql.DB, deviceID string) []string {
	t.Helper()
	rows, err := queries.ListNeighborsByDevice(db, deviceID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		out = append(out, r.NeighborMAC+" "+r.NeighborIdentity)
	}
	slices.Sort(out)
	return out
}

// A device's neighbor read is stored whole or not at all: one row that cannot
// be written rolls the read's others back, and what was stored before stays.
func TestADevicesNeighborReadIsStoredWholeOrNot(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "a", Identity: "a", Address: "192.0.2.1"})
	if err := queries.UpsertNeighbor(db, &queries.Neighbor{ID: "a:ether9:02:00:00:00:00:09", DeviceID: "a",
		LocalInterface: "ether9", NeighborMAC: "02:00:00:00:00:09", NeighborIdentity: "old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER planted BEFORE INSERT ON neighbors WHEN NEW.neighbor_mac = '02:00:00:00:00:02'
		BEGIN SELECT RAISE(ABORT, 'planted'); END`); err != nil {
		t.Fatal(err)
	}
	p, _ := topoReadsOn(t, db, nil, nil, map[string]*fakeRunner{"a": routerDevice()})
	if !p.poll(context.Background()) {
		t.Fatal("a failed write stopped the tick")
	}
	if got, want := storedNeighbors(t, db, "a"), []string{"02:00:00:00:00:09 old"}; !slices.Equal(got, want) {
		t.Errorf("neighbors = %q, want %q: the read with a row that failed is not stored in part", got, want)
	}
	// The egress read is an Emit of its own.
	if ups, err := queries.ListDeviceUplinks(db, time.Hour); err != nil || len(ups) != 1 {
		t.Errorf("uplinks = %+v (err %v), want the route", ups, err)
	}
}

// A device that vanishes while it is read costs only its own rows: each read
// of each device is an Emit of its own.
func TestADeviceThatVanishesCostsOnlyItsOwnRows(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "a", Identity: "a", Address: "192.0.2.1"})
	mustCreateDevice(t, db, &queries.Device{ID: "b", Identity: "b", Address: "192.0.2.12"})
	p, _ := topoReadsOn(t, db, nil, nil, nil)
	vanishing := onCommand{routerDevice(), func(command string) {
		if command == "/ip/neighbor/print" {
			if err := queries.DeleteDevice(db, "a"); err != nil {
				t.Fatal(err)
			}
		}
	}}
	b := routerDevice()
	p.exec = execFunc(func(id string) routeros.Runner {
		if id == "a" {
			return vanishing
		}
		return b
	})
	if !p.poll(context.Background()) {
		t.Fatal("a failed write stopped the tick")
	}
	if got := storedNeighbors(t, db, "b"); len(got) != 2 {
		t.Errorf("b's neighbors = %q, want its two", got)
	}
	ups, err := queries.ListDeviceUplinks(db, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(ups) != 1 || ups[0].DeviceID != "b" {
		t.Errorf("uplinks = %+v, want b's route only", ups)
	}
}

// A stop during a device's reads: what was read is stored, the next device
// is not read, and the tick runs no topology pass.
func TestTopologyReadsStoreWhatWasReadWhileStopping(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "a", Identity: "a", Address: "192.0.2.1"})
	mustCreateDevice(t, db, &queries.Device{ID: "b", Identity: "b", Address: "192.0.2.12"})
	b := routerDevice()
	m, _, _ := topoTestManager(t, db, map[string]*fakeRunner{"b": b})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := onCommand{routerDevice(), func(command string) {
		if command == "/ip/neighbor/print" {
			cancel()
		}
	}}
	m.topoReads.exec = execFunc(func(id string) routeros.Runner {
		if id == "a" {
			return a
		}
		return b
	})

	m.pollTopology(ctx)
	if got := storedNeighbors(t, db, "a"); len(got) != 2 {
		t.Errorf("a's neighbors = %q, want its two: read before the stop", got)
	}
	if ups, err := queries.ListDeviceUplinks(db, time.Hour); err != nil || len(ups) != 1 || ups[0].DeviceID != "a" {
		t.Errorf("uplinks = %+v (err %v), want a's route", ups, err)
	}
	if len(b.calls) != 0 {
		t.Errorf("b was read after the stop: %q", b.calls)
	}
	if !m.lastBuild.IsZero() {
		t.Error("a stopped tick ran the topology pass")
	}
}

// A device list the reads cannot get stops the tick: nothing is read, no
// topology pass runs, and every device's schedule is kept.
func TestTopologyTickWithoutADeviceList(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"r3": devclass.C3})
	router := routerDevice()
	m, clock, _ := topoTestManager(t, db, map[string]*fakeRunner{"r3": router})
	cfg := &failingConfig{ConfigSource: m.topoReads.config}
	m.topoReads.config = cfg
	tick := func(at time.Time, fail bool) {
		cfg.fail = fail
		clock.set(at)
		m.pollTopology(context.Background())
	}

	tick(at(12, 0, 0), true)
	if len(router.calls) != 0 || !m.lastBuild.IsZero() {
		t.Fatalf("a tick without a device list: calls %q, pass at %v; want neither", router.calls, m.lastBuild)
	}
	tick(at(12, 0, 5), false) // first reads, first pass
	tick(at(12, 0, 30), true)
	tick(at(12, 0, 35), false)
	if n := router.countCalls("/ip/neighbor/print"); n != 1 {
		t.Errorf("neighbors read %d times by 12:00:35, want once: the failed tick must not reset the schedule", n)
	}
	if n := router.countCalls("/ip/route/print"); n != 1 {
		t.Errorf("routes read %d times by 12:00:35, want once", n)
	}
	if !m.lastBuild.Equal(at(12, 0, 5)) {
		t.Errorf("last topology pass at %v, want 12:00:05", m.lastBuild)
	}
}
