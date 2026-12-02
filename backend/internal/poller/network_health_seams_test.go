package poller

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/centraljobs"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// healthSink is the loop's real sink with every Emit's kinds recorded; the
// next fail Emits fail without writing anything.
type healthSink struct {
	inner edgeproto.Sink
	emits [][]edgeproto.Kind
	fail  int
}

func (s *healthSink) Emit(ctx context.Context, tx edgeproto.StateTx, obs ...edgeproto.Observation) error {
	kinds := make([]edgeproto.Kind, 0, len(obs))
	for _, o := range obs {
		kinds = append(kinds, o.Kind)
	}
	s.emits = append(s.emits, kinds)
	if s.fail > 0 {
		s.fail--
		return errors.New("planted: database is locked")
	}
	return s.inner.Emit(ctx, tx, obs...)
}

func (s *healthSink) Live(edgeproto.Observation) {}

// recordEmits puts a recording sink in front of n's.
func recordEmits(n *NetworkHealthPoller) *healthSink {
	s := &healthSink{inner: n.sink}
	n.sink = s
	return s
}

// Each read is one Emit: the port scan's states, the bridge read's rows with
// the events its detectors fired, the VLAN table, the log read's events with
// the login watch's findings; and once per floor the summary. A log read
// with nothing to report emits nothing.
func TestNetworkHealthEmitsEachReadWithItsEvents(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"sw": devclass.C3})
	if _, err := db.Exec(`UPDATE devices SET ros_version = '7.24.5' WHERE id = 'sw'`); err != nil {
		t.Fatal(err)
	}
	run := stpOffSwitch()
	run.byCmd["/user/active/print"] = rep(map[string]string{"name": "other", "address": "192.0.2.50", "via": "api"})
	g := &growingLog{f: run}
	g.add("11:59:00", "system,info", "router started")
	t0 := at(12, 0, 0)
	clock := &testClock{t: t0}
	n := newHealthUnderTest(t, db, ws.NewHub(), map[string]*fakeRunner{"sw": run}, &fakeSnapshots{
		rows: map[string][]routeros.InterfaceSnapshot{"sw": {linkRow("ether2", true, 0)}}, at: t0, asked: map[string]int{},
	}, clock)
	sink := recordEmits(n)

	n.poll(context.Background())
	want := [][]edgeproto.Kind{
		{edgeproto.KindPortStatesSeen},
		{edgeproto.KindBridgesSeen, edgeproto.KindLoopEvent},
		{edgeproto.KindBridgeVLANsSeen},
		// the log read only primed the cursor: nothing to report
		{edgeproto.KindNetworkHealthSummary},
	}
	if !reflect.DeepEqual(sink.emits, want) {
		t.Fatalf("emits of the first tick = %v\nwant %v", sink.emits, want)
	}

	g.add("12:01:00", "bridge,info", "bridge: loop detected on ether5")
	g.add("12:01:10", "system,info,account", "user other logged in from 192.0.2.50 via api")
	sink.emits = nil
	clock.set(t0.Add(2 * time.Minute))
	n.poll(context.Background())
	logEmit := []edgeproto.Kind{edgeproto.KindLoopEvent, edgeproto.KindDeviceFindingSeen}
	found := false
	for _, e := range sink.emits {
		if reflect.DeepEqual(e, logEmit) {
			found = true
		}
	}
	if !found {
		t.Errorf("emits of the second tick = %v, want one with the log read's %v", sink.emits, logEmit)
	}
	var loops, findings int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM loop_events WHERE event_type = 'loop_detected'),
		(SELECT COUNT(*) FROM device_findings WHERE kind = 'parallel_api_poller' AND severity = 'warn')`).Scan(&loops, &findings); err != nil {
		t.Fatal(err)
	}
	if loops != 1 || findings != 1 {
		t.Errorf("stored %d loops and %d warn findings, want 1 and 1", loops, findings)
	}
}

// A detector's memory of a device advances only with an Emit that
// succeeded: the port that went down while the store failed is reported
// down at the next scan, and the events of a failed Emit are not counted in
// the summary.
func TestNetworkHealthPortMonitorHoldsWhenTheEmitFails(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"sw": devclass.C3})
	t0 := at(12, 0, 0)
	clock := &testClock{t: t0}
	snaps := &fakeSnapshots{rows: map[string][]routeros.InterfaceSnapshot{"sw": {linkRow("ether1", true, 0)}}, at: t0, asked: map[string]int{}}
	n := newHealthUnderTest(t, db, nil, nil, snaps, clock)
	sink := recordEmits(n)
	settings := portMonitorDefaults
	spec := edgeproto.DeviceSpec{ID: "sw", Name: "sw"}

	n.monitorPorts(context.Background(), spec, settings) // the baseline: ether1 running
	snaps.rows["sw"], snaps.at = []routeros.InterfaceSnapshot{linkRow("ether1", false, 1)}, t0.Add(time.Minute)
	sink.fail = 1
	n.monitorPorts(context.Background(), spec, settings) // ether1 went down; the store fails
	if n.newEvents != 0 {
		t.Errorf("events counted from a failed Emit: %d", n.newEvents)
	}
	if st := n.ports.prev["sw"]["ether1"]; st == nil || !st.running || len(st.flaps) != 0 {
		t.Fatalf("ether1's state after the failed Emit = %+v, want it as the baseline left it", st)
	}
	snaps.at = t0.Add(2 * time.Minute)
	n.monitorPorts(context.Background(), spec, settings) // the same snapshot read again: stored now
	events, err := queries.ListLoopEvents(db, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].EventType != "port_link_down" || events[0].PortInterface != "ether1" {
		t.Fatalf("loop events = %+v, want ether1's port_link_down", events)
	}
	if n.newEvents != 1 || n.portCounts["sw"] != 1 {
		t.Errorf("counted %d events, %d ports; want 1 and 1", n.newEvents, n.portCounts["sw"])
	}
	states, _ := queries.ListInterfaceStates(db)
	if len(states) != 1 || states[0].Running || states[0].FlapCountWindow != 1 {
		t.Errorf("interface_state = %+v, want ether1 down with 1 flap", states)
	}
}

// tcnSwitch answers a bridge read of an rstp bridge whose two ports' topology
// changes read tc.
func tcnSwitch(tc string) *fakeRunner {
	port := func(id, iface string) map[string]string {
		return map[string]string{".id": id, "bridge": "bridge", "interface": iface, "edge": "no",
			"status": "in-bridge", "role": "designated-port", "forwarding": "true", "learning": "true", "topology-changes": tc}
	}
	return &fakeRunner{byCmd: map[string]fakeReply{
		"/interface/bridge/print":      rep(map[string]string{".id": "*1", "name": "bridge", "protocol-mode": "rstp", "running": "true"}),
		"/interface/bridge/port/print": rep(port("*1", "ether2"), port("*2", "ether3")),
		"/interface/bridge/monitor":    rep(map[string]string{"bridge-id": "0x8000.02:00:00:00:00:01", "port-count": "2"}),
	}}
}

// The TCN samples and the bridges seen running STP advance only with a
// stored read: after a failed one, the next is compared with the last
// stored sample — a storm whose read could not be stored is reported at the
// next read.
func TestNetworkHealthBridgeDetectorsHoldWhenTheEmitFails(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"sw": devclass.C3})
	clock := &testClock{t: at(12, 0, 0)}
	n := testHealth(t, db, nil, nil, clock)
	sink := recordEmits(n)
	spec := edgeproto.DeviceSpec{ID: "sw", Name: "sw", Version: "7.24.5"}
	ctx := context.Background()

	if !n.readBridges(ctx, spec, tcnSwitch("0"), at(12, 0, 0), defaultTCNStormThreshold) {
		t.Fatal("first read failed")
	}
	baseline := keyedOf(n.prevPortTC, "sw")
	sink.fail = 1
	if !n.readBridges(ctx, spec, tcnSwitch("100"), at(12, 2, 0), defaultTCNStormThreshold) {
		t.Fatal("second read failed")
	}
	if got := keyedOf(n.prevPortTC, "sw"); !reflect.DeepEqual(got, baseline) || !n.prevTCAt["sw|bridge"].Equal(at(12, 0, 0)) {
		t.Fatalf("TCN samples after a failed Emit = %v at %v, want the first read's %v", got, n.prevTCAt["sw|bridge"], baseline)
	}
	var storms int
	_ = db.QueryRow(`SELECT COUNT(*) FROM loop_events WHERE event_type = 'tcn_storm'`).Scan(&storms)
	if storms != 0 {
		t.Fatalf("a storm of a failed Emit was stored")
	}
	// +200 over the 4 minutes since the stored sample: 50/min, a storm.
	if !n.readBridges(ctx, spec, tcnSwitch("100"), at(12, 4, 0), defaultTCNStormThreshold) {
		t.Fatal("third read failed")
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM loop_events WHERE event_type = 'tcn_storm' AND severity = 'warn'`).Scan(&storms)
	if storms != 1 {
		t.Errorf("tcn_storm rows = %d after the stored read, want 1 (judged against the last stored sample)", storms)
	}
	if !n.bridgeSTPSeen["sw|bridge"] || n.bridgeCounts["sw"] != 1 {
		t.Errorf("bridge seen running STP = %v, bridges counted %d", n.bridgeSTPSeen["sw|bridge"], n.bridgeCounts["sw"])
	}

	// A first rstp read whose Emit fails leaves no "has run STP" behind.
	sink.fail = 1
	n.readBridges(ctx, edgeproto.DeviceSpec{ID: "sw2", Name: "sw2", Version: "7.24.5"}, tcnSwitch("0"), at(12, 6, 0), defaultTCNStormThreshold)
	if n.bridgeSTPSeen["sw2|bridge"] || len(keyedOf(n.prevTCAt, "sw2")) != 0 {
		t.Errorf("a failed read's detector state was kept: stp %v, samples %v", n.bridgeSTPSeen["sw2|bridge"], keyedOf(n.prevTCAt, "sw2"))
	}
}

// The log read's fingerprints and the login watch's confirmations advance
// only with a stored read: a foreign login whose finding could not be stored
// is confirmed again at its next login.
func TestNetworkHealthLogReadHoldsWhenTheEmitFails(t *testing.T) {
	db, dev := loginTestDB(t)
	run := bridgeDevice()
	run.byCmd["/user/active/print"] = rep(map[string]string{"name": "other", "address": "192.0.2.50", "via": "api"})
	g := &growingLog{f: run}
	g.add("11:59:00", "system,info", "router started")
	t0 := at(12, 0, 0)
	n := testHealth(t, db, nil, nil, &testClock{t: t0})
	sink := recordEmits(n)
	spec := deviceSpec(*dev, NewCadence(db, nil), t0)
	ctx := context.Background()

	n.readLogs(ctx, spec, run, t0, 2*time.Minute) // primes the cursor
	g.add("12:01:00", "bridge,info", "bridge: loop detected on ether5")
	g.add("12:01:10", "system,info,account", "user other logged in from 192.0.2.50 via api")
	sink.fail = 1
	n.readLogs(ctx, spec, run, t0.Add(2*time.Minute), 2*time.Minute)
	if len(n.seenLogs[dev.ID]) != 0 {
		t.Errorf("fingerprints of a failed Emit kept: %v", n.seenLogs[dev.ID])
	}
	if got := run.countCalls("/user/active/print"); got != 1 {
		t.Fatalf("/user/active reads = %d, want 1", got)
	}
	g.add("12:03:10", "system,info,account", "user other logged in from 192.0.2.50 via api")
	n.readLogs(ctx, spec, run, t0.Add(4*time.Minute), 2*time.Minute)
	if got := run.countCalls("/user/active/print"); got != 2 {
		t.Errorf("/user/active reads = %d, want the login confirmed again after the failed Emit", got)
	}
	if par, ok := findingsByKind(t, db)[FindingParallelAPIPoller]; !ok || par.Severity != "warn" || par.Count != 1 {
		t.Errorf("finding = %+v (%v), want one warn", par, ok)
	}
	if n.newEvents != 0 {
		t.Errorf("events counted: %d (the loop line was in the failed Emit only)", n.newEvents)
	}
}

// stubState is a StateSource with fixed answers.
type stubState struct {
	ports   []edgeproto.PortState
	stp     []edgeproto.BridgeKey
	types   map[string]map[string]string
	typeErr error
	wifi    []edgeproto.WifiClientPosition
}

func (s stubState) PortStates() ([]edgeproto.PortState, error) { return s.ports, nil }
func (s stubState) STPBridges() ([]edgeproto.BridgeKey, error) { return s.stp, nil }
func (s stubState) InterfaceTypes(id string) (map[string]string, error) {
	return s.types[id], s.typeErr
}
func (s stubState) WifiClients() ([]edgeproto.WifiClientPosition, error) { return s.wifi, nil }

// After a start the detectors resume from State: a port stored running and
// now down is reported down at the first scan, a bridge stored as running
// STP that reads protocol none is not flagged, and the stored interface types
// keep a non-bridge out of the bridge rows — unless they cannot be read.
func TestNetworkHealthResumesFromState(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"sw": devclass.C3})
	t0 := at(12, 0, 0)
	n := newHealthUnderTest(t, db, nil, map[string]*fakeRunner{"sw": stpOffSwitch()}, &fakeSnapshots{
		rows: map[string][]routeros.InterfaceSnapshot{"sw": {linkRow("ether2", false, 0)}}, at: t0, asked: map[string]int{},
	}, &testClock{t: t0})
	n.state = stubState{
		ports: []edgeproto.PortState{{DeviceID: "sw", Interface: "ether2", Running: true}},
		stp:   []edgeproto.BridgeKey{{DeviceID: "sw", Bridge: "bridge"}},
		types: map[string]map[string]string{"sw": {"ether1": "ether", "bridge": "bridge"}},
	}
	n.restore()
	n.poll(context.Background())

	events, err := queries.ListLoopEvents(db, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].EventType != "port_link_down" {
		t.Errorf("events = %+v, want only ether2's port_link_down (no stp_disabled for a bridge known to run STP)", events)
	}
	bridges, _ := queries.ListBridgeStatus(db)
	if len(bridges) != 1 || bridges[0].BridgeName != "bridge" {
		t.Errorf("bridges = %+v, want ether1 filtered out", bridges)
	}

	// Types that cannot be read filter nothing.
	n.state = stubState{typeErr: errors.New("database is locked")}
	if got := n.nonBridgeInterfaceNames("sw"); got != nil {
		t.Errorf("non-bridge names without types = %v, want none", got)
	}
}

// The prune is a central job only where devices are polled, driven by the
// network-health loop; with polling off it does not exist — nothing would
// refresh the rows it ages out.
func TestNetworkHealthPruneOnlyWithPolling(t *testing.T) {
	for _, pollers := range []string{config.PollersLocal, config.PollersOff} {
		db := pollerTestDB(t)
		m := NewManager(db, nil, nil, &config.Config{Pollers: pollers, HealthInterval: 30 * time.Second,
			TopologyInterval: time.Minute, NetworkHealthInterval: time.Minute, RetentionInterval: time.Hour})
		st, ok := jobStatus(m)[centraljobs.JobNetworkHealthPrune]
		if want := pollers == config.PollersLocal; ok != want || (ok && !st.Driven) {
			t.Errorf("pollers %s: prune job registered %v (driven %v), want %v and driven", pollers, ok, st.Driven, want)
		}
		if !ok {
			continue
		}
		// The loop's trigger runs it: a row its device stopped reporting
		// an hour ago goes.
		classFleet(t, db, map[string]devclass.Class{"sw": devclass.C3})
		if err := queries.UpsertBridgeVLAN(db, &queries.BridgeVLAN{ID: "sw:bridge:10", DeviceID: "sw", BridgeName: "bridge", VLANIDs: "10"}, queries.Stamp{}); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Second)
		if _, err := db.Exec(`UPDATE bridge_vlans SET last_polled = ?`, sqlStamp(now.Add(-time.Hour))); err != nil {
			t.Fatal(err)
		}
		m.triggerHealthPrune(now)
		var left int
		if err := db.QueryRow(`SELECT COUNT(*) FROM bridge_vlans`).Scan(&left); err != nil || left != 0 {
			t.Errorf("rows left after the triggered prune = %d (%v), want none", left, err)
		}
		if st := jobStatus(m)[centraljobs.JobNetworkHealthPrune]; st.Runs != 1 {
			t.Errorf("prune runs = %d, want 1", st.Runs)
		}
	}
}
