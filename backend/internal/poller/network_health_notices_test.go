package poller

import (
	"context"
	"database/sql"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// heardNotices records what is published on the network-health topics.
type heardNotices struct {
	mu      sync.Mutex
	events  []map[string]any
	summary []map[string]any
}

func listenNetworkHealth(t *testing.T, hub *ws.Hub) *heardNotices {
	t.Helper()
	h := &heardNotices{}
	t.Cleanup(hub.Listen("network.health.event", func(d any) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.events = append(h.events, d.(map[string]any))
	}))
	t.Cleanup(hub.Listen("network.health", func(d any) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.summary = append(h.summary, d.(map[string]any))
	}))
	return h
}

// stpOffSwitch answers the network-health reads of a switch whose bridge runs
// two non-edge ports with STP off; /interface/bridge/print also lists ether1,
// as RouterOS 7.23 can, which the stored interface types filter out.
func stpOffSwitch() *fakeRunner {
	port := func(id, iface string) map[string]string {
		return map[string]string{".id": id, "bridge": "bridge", "interface": iface, "edge": "no",
			"status": "in-bridge", "role": "designated-port", "forwarding": "true", "learning": "true", "topology-changes": "0"}
	}
	return &fakeRunner{byCmd: map[string]fakeReply{
		"/interface/bridge/print": rep(
			map[string]string{".id": "*1", "name": "bridge", "protocol-mode": "none", "running": "true"},
			map[string]string{".id": "*2", "name": "ether1", "protocol-mode": "none", "running": "true"},
		),
		"/interface/bridge/port/print": rep(port("*1", "ether2"), port("*2", "ether3")),
		"/interface/bridge/monitor":    rep(map[string]string{"bridge-id": "0x8000.02:00:00:00:00:01", "port-count": "2"}),
		"/interface/bridge/vlan/print": rep(map[string]string{".id": "*1", "bridge": "bridge", "vlan-ids": "10", "tagged": "ether2"}),
		"/log/print":                   rep(),
	}}
}

// One tick of the network-health loop on a C3 switch: the bridge read records
// stp_disabled and tells the browsers of it on network.health.event, the
// port monitor stores the snapshot's interface, the VLAN read its row, and
// the summary on network.health counts the tick's bridges, ports and events.
// A non-bridge interface /interface/bridge/print lists is not stored as a
// bridge.
func TestNetworkHealthTickNotices(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"sw": devclass.C3})
	if _, err := db.Exec(`UPDATE devices SET ros_version = '7.24.5' WHERE id = 'sw'`); err != nil {
		t.Fatal(err)
	}
	if err := queries.UpsertInterface(db, &queries.Interface{ID: "sw:ether1", DeviceID: "sw", Name: "ether1", Type: "ether"}); err != nil {
		t.Fatal(err)
	}
	hub := ws.NewHub()
	heard := listenNetworkHealth(t, hub)
	t0 := at(12, 0, 0)
	n := newHealthUnderTest(t, db, hub, map[string]*fakeRunner{"sw": stpOffSwitch()}, &fakeSnapshots{
		rows: map[string][]routeros.InterfaceSnapshot{"sw": {linkRow("ether2", true, 0), linkRow("ether3", true, 0)}},
		at:   t0, asked: map[string]int{},
	}, &testClock{t: t0})

	n.poll(context.Background())

	bridges, err := queries.ListBridgeStatus(db)
	if err != nil || len(bridges) != 1 || bridges[0].BridgeName != "bridge" || bridges[0].PortCount != 2 {
		t.Fatalf("bridge_status = %+v, %v; want the one bridge with its 2 ports", bridges, err)
	}
	events, err := queries.ListLoopEvents(db, 10)
	if err != nil || len(events) != 1 || events[0].EventType != "stp_disabled" {
		t.Fatalf("loop events = %+v, %v; want one stp_disabled", events, err)
	}
	vlans, err := queries.ListBridgeVLANs(db)
	if err != nil || len(vlans) != 1 {
		t.Fatalf("bridge_vlans = %+v, %v", vlans, err)
	}
	states, err := queries.ListInterfaceStates(db)
	if err != nil || len(states) != 2 {
		t.Fatalf("interface_state = %+v, %v", states, err)
	}

	heard.mu.Lock()
	defer heard.mu.Unlock()
	if len(heard.events) != 1 {
		t.Fatalf("network.health.event notices = %v, want one", heard.events)
	}
	ev := heard.events[0]
	if s, _ := ev["recorded_at"].(string); s == "" {
		t.Errorf("recorded_at = %v, want a time", ev["recorded_at"])
	} else if _, err := time.Parse(time.RFC3339, s); err != nil {
		t.Errorf("recorded_at %q: %v", s, err)
	}
	delete(ev, "recorded_at")
	want := map[string]any{
		"id": events[0].ID, "device_id": "sw", "event_type": "stp_disabled", "severity": "warn",
		"bridge_name": "bridge", "port_interface": "", "mac_address": "",
		"message": `bridge "bridge" runs 2 non-edge ports with STP disabled (protocol=none)`,
	}
	if !reflect.DeepEqual(ev, want) {
		t.Errorf("network.health.event = %#v\nwant %#v", ev, want)
	}
	if len(heard.summary) != 1 {
		t.Fatalf("network.health notices = %v, want one", heard.summary)
	}
	wantSummary := map[string]any{
		"bridges": 1, "ports": 2, "new_events": 1, "warn_24h": 1, "critical_24h": 0,
		"polled_at": t0.Format(time.RFC3339),
	}
	if !reflect.DeepEqual(heard.summary[0], wantSummary) {
		t.Errorf("network.health = %#v\nwant %#v", heard.summary[0], wantSummary)
	}
}

// healthCadence is the cadence of the network-health tests: the class
// cadences, floored by one-minute fleet intervals.
func healthCadence(db *sql.DB) CadenceSource {
	return NewCadence(db, &config.Config{TopologyInterval: time.Minute, NetworkHealthInterval: time.Minute})
}

// testHealth builds the network-health loop as the tests drive it: on the
// monolith's seams over db and hub (nil: nothing is published), with each
// device's link from runners (none: no pooled session), on clock, without
// jitter.
func testHealth(t *testing.T, db *sql.DB, hub *ws.Hub, runners map[string]*fakeRunner, clock *testClock) *NetworkHealthPoller {
	t.Helper()
	s := monolithSeams(db, nil, hub, healthCadence(db), clock.now)
	s.Exec = scriptedExec(runners)
	n := NewNetworkHealthPoller(s, time.Minute, clock.now)
	n.clock = newTierClock(NewScheduleRegistry())
	n.clock.phase, n.clock.spread = noJitter, noSpread
	return n
}

// newHealthUnderTest is testHealth fed by snaps.
func newHealthUnderTest(t *testing.T, db *sql.DB, hub *ws.Hub, runners map[string]*fakeRunner, snaps InterfaceSnapshots, clock *testClock) *NetworkHealthPoller {
	t.Helper()
	n := testHealth(t, db, hub, runners, clock)
	n.UseInterfaceSnapshots(snaps)
	return n
}
