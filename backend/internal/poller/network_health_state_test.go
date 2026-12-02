package poller

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// The monolith's State answers from the tables the apply half writes: the
// stored interface states, the bridges whose protocol runs STP (any case),
// and a device's interface types.
func TestStoredStateAnswersFromTheTables(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"sw": devclass.C3})
	for _, b := range []queries.BridgeStatus{
		{ID: "sw:b1", DeviceID: "sw", BridgeName: "b1", Protocol: "RSTP"},
		{ID: "sw:b2", DeviceID: "sw", BridgeName: "b2", Protocol: "none"},
		{ID: "sw:b3", DeviceID: "sw", BridgeName: "b3", Protocol: "mstp"},
		{ID: "sw:b4", DeviceID: "sw", BridgeName: "b4", Protocol: "stp"},
	} {
		if err := queries.UpsertBridgeStatus(db, &b, queries.Stamp{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := queries.UpsertInterfaceState(db, &queries.InterfaceState{ID: "sw:ether1", DeviceID: "sw", InterfaceName: "ether1",
		Running: true, Disabled: true, LastLinkUp: "up", LastLinkDown: "down", LoopProtectStatus: "on"}, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	if err := queries.UpsertInterface(db, &queries.Interface{ID: "sw:ether1", DeviceID: "sw", Name: "ether1", Type: "ether"}); err != nil {
		t.Fatal(err)
	}
	st := storedState{db: db}
	ports, err := st.PortStates()
	if want := []edgeproto.PortState{{DeviceID: "sw", Interface: "ether1", Running: true, Disabled: true,
		LastLinkUp: "up", LastLinkDown: "down", LoopProtectStatus: "on"}}; err != nil || !reflect.DeepEqual(ports, want) {
		t.Errorf("port states = %+v, %v; want %+v", ports, err, want)
	}
	stp, err := st.STPBridges()
	if want := []edgeproto.BridgeKey{{DeviceID: "sw", Bridge: "b1"}, {DeviceID: "sw", Bridge: "b3"},
		{DeviceID: "sw", Bridge: "b4"}}; err != nil || !reflect.DeepEqual(stp, want) {
		t.Errorf("STP bridges = %+v, %v; want %+v", stp, err, want)
	}
	types, err := st.InterfaceTypes("sw")
	if want := map[string]string{"ether1": "ether"}; err != nil || !reflect.DeepEqual(types, want) {
		t.Errorf("interface types = %v, %v; want %v", types, err, want)
	}
}

// A port the device reports no runtime state or counter for is stored with
// them unknown (NULL), not as "not forwarding, 0 changes".
func TestBridgeReadKeepsUnknownPortStateUnknown(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"sw": devclass.C3})
	run := tcnSwitch("3")
	run.byCmd["/interface/bridge/port/print"] = rep(
		map[string]string{".id": "*1", "bridge": "bridge", "interface": "ether2", "edge": "yes",
			"status": "in-bridge", "role": "designated-port", "forwarding": "true", "learning": "true", "topology-changes": "3"},
		map[string]string{".id": "*2", "bridge": "bridge", "interface": "ether3", "edge": "yes"},
	)
	n := testHealth(t, db, nil, nil, &testClock{t: at(12, 0, 0)})
	if !n.readBridges(context.Background(), edgeproto.DeviceSpec{ID: "sw", Name: "sw", Version: "7.24.5"}, run, at(12, 0, 0), 30) {
		t.Fatalf("the bridge read failed: %v", run.calls)
	}
	var known, unknown string
	if err := db.QueryRow(`SELECT coalesce(forwarding, 'NULL') || '|' || coalesce(learning, 'NULL') || '|' || coalesce(topology_changes, 'NULL')
		FROM bridge_port_status WHERE port_interface = 'ether2'`).Scan(&known); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT coalesce(forwarding, 'NULL') || '|' || coalesce(learning, 'NULL') || '|' || coalesce(topology_changes, 'NULL')
		FROM bridge_port_status WHERE port_interface = 'ether3'`).Scan(&unknown); err != nil {
		t.Fatal(err)
	}
	if known != "1|1|3" || unknown != "NULL|NULL|NULL" {
		t.Errorf("ether2 = %s, ether3 = %s; want 1|1|3 and NULL|NULL|NULL", known, unknown)
	}
}

// The port monitor's settings: the defaults when unset; a stored empty
// filter means every interface (not the default filter) and a stored empty
// switch means off; thresholds that are not positive numbers keep their
// defaults.
func TestPortMonitorSettingsFromConfig(t *testing.T) {
	db := pollerTestDB(t)
	cfg := &dbConfig{db: db}
	if got := loadPortMonitorSettings(cfg); !reflect.DeepEqual(got, portMonitorDefaults) {
		t.Errorf("unset = %+v, want the defaults", got)
	}
	set := func(values map[string]string) {
		for k, v := range values {
			if err := queries.SetSetting(db, k, v); err != nil {
				t.Fatal(err)
			}
		}
	}
	set(map[string]string{"port_monitor_filter": "", "port_monitor_enabled": "",
		"port_flap_threshold": "0", "port_flap_window_seconds": "x"})
	got := loadPortMonitorSettings(cfg)
	if got.TypeFilter != nil || got.Enabled || got.FlapThreshold != portMonitorDefaults.FlapThreshold ||
		got.FlapWindow != portMonitorDefaults.FlapWindow {
		t.Errorf("stored empty values = %+v", got)
	}
	set(map[string]string{"port_monitor_filter": " ether, sfp ,", "port_monitor_enabled": "1",
		"port_flap_threshold": "5", "port_flap_window_seconds": "120"})
	want := PortMonitorSettings{Enabled: true, TypeFilter: []string{"ether", "sfp"}, FlapThreshold: 5, FlapWindow: 2 * time.Minute}
	if got := loadPortMonitorSettings(cfg); !reflect.DeepEqual(got, want) {
		t.Errorf("stored values = %+v, want %+v", got, want)
	}
}
