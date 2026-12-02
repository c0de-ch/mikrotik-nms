package ingest

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

func ptrTo[T any](v T) *T { return &v }

// healthTold is a Publisher that keeps the topics it is given.
type healthTold struct{ got []string }

func (p *healthTold) Publish(topic string, _ any) { p.got = append(p.got, topic) }
func (p *healthTold) topics() []string            { return p.got }

func healthObs(kind edgeproto.Kind, deviceID string, body any) edgeproto.Observation {
	return edgeproto.Observation{Kind: kind, Subject: deviceID, ObservedAt: time.Unix(1_767_614_400, 0), Body: body}
}

// A bridge read: the bridges, then the ports, each with the id the loop gave
// it; a port field the device did not report stays NULL; a second read
// updates the rows in place.
func TestApplyBridgesSeenUpsertsBridgesAndPorts(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	read := edgeproto.BridgesSeen{
		Bridges: []edgeproto.BridgeRow{{Name: "bridge", Protocol: "rstp", STPEnabled: true, BridgeID: "0x8000.02",
			RootBridgeID: "0x7000.01", RootPathCost: 10, RootPort: "ether1", TopologyChanges: 4,
			LastTopologyChange: "1h", PortCount: 2, STPSource: "port-print"}},
		Ports: []edgeproto.BridgePortRow{
			{Bridge: "bridge", Interface: "ether1", Role: "root-port", Status: "forwarding", Edge: false, PointToPoint: true,
				PathCost: 10, DesignatedBridge: "0x7000.01", TopologyChanges: ptrTo(3), Forwarding: ptrTo(true),
				Learning: ptrTo(true), Inactive: ptrTo(false), Disabled: ptrTo(false), HWOffload: ptrTo(true),
				HWOffloadGroup: "switch1", HW: ptrTo(true), Horizon: "none", PVID: ptrTo(1), PortState: "in-bridge", EdgeConfig: "auto"},
			{Bridge: "bridge", Interface: "wifi1", Inactive: ptrTo(false), Disabled: ptrTo(false)},
		},
	}
	if err := ApplyBridgesSeen(db, healthObs(edgeproto.KindBridgesSeen, "sw", read), queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	got := tableRows(t, db, `SELECT id, device_id, bridge_name, protocol, stp_enabled, bridge_id, root_bridge_id,
		root_path_cost, root_port, topology_changes, last_topology_change, port_count, stp_source,
		last_polled >= datetime('now', '-1 minute') FROM bridge_status`)
	if want := []string{"sw:bridge|sw|bridge|rstp|1|0x8000.02|0x7000.01|10|ether1|4|1h|2|port-print|1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("bridge_status = %v\nwant %v", got, want)
	}
	got = tableRows(t, db, `SELECT id, port_interface, role, status, edge, point_to_point, path_cost, designated_bridge,
		coalesce(topology_changes, 'NULL'), coalesce(forwarding, 'NULL'), coalesce(learning, 'NULL'), inactive, disabled,
		coalesce(hw_offload, 'NULL'), hw_offload_group, coalesce(pvid, 'NULL'), port_state, edge_config,
		coalesce(hw, 'NULL'), horizon FROM bridge_port_status ORDER BY id`)
	want := []string{
		"sw:bridge:ether1|ether1|root-port|forwarding|0|1|10|0x7000.01|3|1|1|0|0|1|switch1|1|in-bridge|auto|1|none",
		"sw:bridge:wifi1|wifi1|||0|0|0||NULL|NULL|NULL|0|0|NULL||NULL|||NULL|",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("bridge_port_status = %v\nwant %v", got, want)
	}

	read.Bridges[0].TopologyChanges = 9
	if err := ApplyBridgesSeen(db, healthObs(edgeproto.KindBridgesSeen, "sw", read), queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	if got := tableRows(t, db, `SELECT COUNT(*), max(topology_changes) FROM bridge_status`); !reflect.DeepEqual(got, []string{"1|9"}) {
		t.Errorf("after a second read: %v", got)
	}

	for _, bad := range []edgeproto.Observation{
		healthObs(edgeproto.KindBridgesSeen, "", read),
		healthObs(edgeproto.KindBridgesSeen, "sw", edgeproto.BridgeVLANsSeen{}),
	} {
		if err := ApplyBridgesSeen(db, bad, queries.Stamp{}); err == nil {
			t.Errorf("%+v applied", bad)
		}
	}
}

// A VLAN read and a port scan: one row each, keyed as the loop keyed them.
func TestApplyBridgeVLANsAndPortStates(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	if err := ApplyBridgeVLANsSeen(db, healthObs(edgeproto.KindBridgeVLANsSeen, "sw", edgeproto.BridgeVLANsSeen{
		VLANs: []edgeproto.BridgeVLANRow{{Bridge: "bridge", VLANIDs: "10,20", Tagged: "ether1", Untagged: "ether2",
			CurrentTagged: "ether1", CurrentUntagged: "ether2", Comment: "lab"}},
	}), queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	got := tableRows(t, db, `SELECT id, bridge_name, vlan_ids, tagged, untagged, current_tagged, current_untagged, comment FROM bridge_vlans`)
	if want := []string{"sw:bridge:10,20|bridge|10,20|ether1|ether2|ether1|ether2|lab"}; !reflect.DeepEqual(got, want) {
		t.Errorf("bridge_vlans = %v\nwant %v", got, want)
	}
	if err := ApplyPortStatesSeen(db, healthObs(edgeproto.KindPortStatesSeen, "sw", edgeproto.PortStatesSeen{
		Ports: []edgeproto.PortStateRow{{Interface: "ether1", Type: "ether", Running: true, Disabled: false, Slave: true,
			LastLinkUp: "up", LastLinkDown: "down", FlapCountWindow: 3, LoopProtectStatus: "on", Comment: "uplink"}},
	}), queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	got = tableRows(t, db, `SELECT id, interface_name, interface_type, running, disabled, slave, last_link_up, last_link_down,
		flap_count_window, loop_protect_status, comment FROM interface_state`)
	if want := []string{"sw:ether1|ether1|ether|1|0|1|up|down|3|on|uplink"}; !reflect.DeepEqual(got, want) {
		t.Errorf("interface_state = %v\nwant %v", got, want)
	}
	if err := ApplyPortStatesSeen(db, healthObs(edgeproto.KindPortStatesSeen, "", edgeproto.PortStatesSeen{}), queries.Stamp{}); err == nil {
		t.Error("a scan without a device applied")
	}
	if err := ApplyBridgeVLANsSeen(db, healthObs(edgeproto.KindBridgeVLANsSeen, "sw", edgeproto.PortStatesSeen{}), queries.Stamp{}); err == nil {
		t.Error("a VLAN read with another body applied")
	}
}

// An event is a loop_events row with its MAC upper-cased, and its notice
// carries the row's id.
func TestApplyLoopEventStoresAndTells(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	notices, err := ApplyLoopEvent(db, healthObs(edgeproto.KindLoopEvent, "sw", edgeproto.LoopEvent{
		Type: "mac_flap", Severity: "critical", Bridge: "bridge", Interface: "ether1 ↔ ether2",
		MAC: "02:aa:bb:cc:dd:ee", Message: "flapping"}), queries.Stamp{})

	if err != nil {
		t.Fatal(err)
	}
	got := tableRows(t, db, `SELECT id, device_id, event_type, severity, bridge_name, port_interface, mac_address, message,
		recorded_at >= datetime('now', '-1 minute'), acknowledged FROM loop_events`)
	if want := []string{"1|sw|mac_flap|critical|bridge|ether1 ↔ ether2|02:AA:BB:CC:DD:EE|flapping|1|0"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("loop_events = %v\nwant %v", got, want)
	}
	if len(notices) != 1 || notices[0].Topic != "network.health.event" {
		t.Fatalf("notices = %v", notices)
	}
	data := notices[0].Data.(map[string]any)
	if _, err := time.Parse(time.RFC3339, data["recorded_at"].(string)); err != nil {
		t.Errorf("recorded_at: %v", err)
	}
	delete(data, "recorded_at")
	want := map[string]any{"id": int64(1), "device_id": "sw", "event_type": "mac_flap", "severity": "critical",
		"bridge_name": "bridge", "port_interface": "ether1 ↔ ether2", "mac_address": "02:AA:BB:CC:DD:EE", "message": "flapping"}
	if !reflect.DeepEqual(data, want) {
		t.Errorf("notice = %#v\nwant %#v", data, want)
	}
	// A device that is gone: no row, no notice.
	if notices, err := ApplyLoopEvent(db, healthObs(edgeproto.KindLoopEvent, "gone", edgeproto.LoopEvent{Type: "x"}), queries.Stamp{}); err == nil || notices != nil {
		t.Errorf("an event of a gone device: %v, %v", notices, err)
	}
}

// A finding repeats into the same row: count up, the latest severity.
func TestApplyDeviceFindingSeenRepeats(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	for _, sev := range []string{"info", "warn"} {
		if err := ApplyDeviceFindingSeen(db, healthObs(edgeproto.KindDeviceFindingSeen, "sw", edgeproto.DeviceFindingSeen{
			Kind: "parallel_api_poller", Severity: sev, Detail: "user x from 192.0.2.9 via api"}), queries.Stamp{}); err != nil {
			t.Fatal(err)
		}
	}
	got := tableRows(t, db, `SELECT device_id, kind, severity, detail, count, source FROM device_findings`)
	if want := []string{"sw|parallel_api_poller|warn|user x from 192.0.2.9 via api|2|"}; !reflect.DeepEqual(got, want) {
		t.Errorf("device_findings = %v\nwant %v", got, want)
	}
}

// The summary writes nothing; it counts the unacknowledged events of the 24
// hours before its time, by severity, and says when it was taken in the
// zone it was taken in.
func TestApplyNetworkHealthSummaryCounts(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	now := time.Now().UTC().Truncate(time.Second)
	for _, e := range []struct {
		sev   string
		ago   time.Duration
		acked int
	}{{"warn", time.Hour, 0}, {"warn", 2 * time.Hour, 0}, {"critical", time.Minute, 0}, {"critical", time.Hour, 1},
		{"warn", 25 * time.Hour, 0}} {
		if _, err := db.Exec(`INSERT INTO loop_events (device_id, event_type, severity, message, recorded_at, acknowledged)
			VALUES ('sw', 'x', ?, '', ?, ?)`, e.sev, now.Add(-e.ago), e.acked); err != nil {
			t.Fatal(err)
		}
	}
	zone := time.FixedZone("lab", 3600)
	notices, err := ApplyNetworkHealthSummary(db, edgeproto.Observation{Kind: edgeproto.KindNetworkHealthSummary,
		ObservedAt: now.In(zone), Body: edgeproto.NetworkHealthSummary{Bridges: 3, Ports: 40, NewEvents: 2}})
	if err != nil {
		t.Fatal(err)
	}
	want := []Notice{{Topic: "network.health", Data: map[string]interface{}{"bridges": 3, "ports": 40, "new_events": 2,
		"warn_24h": 2, "critical_24h": 1, "polled_at": now.In(zone).Format(time.RFC3339)}}}
	if !reflect.DeepEqual(notices, want) {
		t.Errorf("notices = %#v\nwant %#v", notices, want)
	}
	if !strings.HasSuffix(want[0].Data.(map[string]any)["polled_at"].(string), "+01:00") {
		t.Error("polled_at lost its zone")
	}
	if got := tableRows(t, db, `SELECT COUNT(*) FROM loop_events`); !reflect.DeepEqual(got, []string{"5"}) {
		t.Errorf("the summary wrote: %v", got)
	}
}

// Through the sink: a read's rows and the events its detectors fired land
// together and are told of once committed; when one of them cannot be
// stored, none is, and nothing is told.
func TestNetworkHealthEmitIsAllOrNothing(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	pub := &healthTold{}
	sink := NewSink(db, pub)
	read := healthObs(edgeproto.KindBridgesSeen, "sw", edgeproto.BridgesSeen{Bridges: []edgeproto.BridgeRow{{Name: "bridge"}}})
	event := healthObs(edgeproto.KindLoopEvent, "sw", edgeproto.LoopEvent{Type: "stp_disabled", Severity: "warn", Bridge: "bridge"})
	if err := sink.Emit(context.Background(), nil, read, event); err != nil {
		t.Fatal(err)
	}
	if got := tableRows(t, db, `SELECT (SELECT COUNT(*) FROM bridge_status), (SELECT COUNT(*) FROM loop_events)`); !reflect.DeepEqual(got, []string{"1|1"}) {
		t.Fatalf("rows after the emit = %v", got)
	}
	if len(pub.topics()) != 1 || pub.topics()[0] != "network.health.event" {
		t.Fatalf("told %v", pub.topics())
	}

	// The second event's device is gone: the whole Emit rolls back.
	if _, err := db.Exec(`UPDATE bridge_status SET topology_changes = 0`); err != nil {
		t.Fatal(err)
	}
	again := healthObs(edgeproto.KindBridgesSeen, "sw", edgeproto.BridgesSeen{Bridges: []edgeproto.BridgeRow{{Name: "bridge", TopologyChanges: 7}}})
	gone := healthObs(edgeproto.KindLoopEvent, "gone", edgeproto.LoopEvent{Type: "tcn_storm"})
	if err := sink.Emit(context.Background(), nil, again, event, gone); err == nil {
		t.Fatal("an emit with an event of a gone device committed")
	}
	if got := tableRows(t, db, `SELECT (SELECT max(topology_changes) FROM bridge_status), (SELECT COUNT(*) FROM loop_events)`); !reflect.DeepEqual(got, []string{"0|1"}) {
		t.Errorf("rows after the failed emit = %v, want them as they were", got)
	}
	if len(pub.topics()) != 1 {
		t.Errorf("told %v after a rollback", pub.topics())
	}
}
