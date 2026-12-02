package ingest

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// addDevices stores bare devices for the rows to belong to.
func addDevices(t *testing.T, db *sql.DB, ids ...string) {
	t.Helper()
	for i, id := range ids {
		if _, err := db.Exec(`INSERT INTO devices (id, address) VALUES (?, ?)`, id, fmt.Sprintf("192.0.2.%d", i+1)); err != nil {
			t.Fatal(err)
		}
	}
}

// addInterface stores an interfaces row, as the port-stats collector keeps
// them.
func addInterface(t *testing.T, db *sql.DB, deviceID, name, typ string, running, disabled bool) {
	t.Helper()
	if err := queries.UpsertInterface(db, &queries.Interface{
		ID: deviceID + ":" + name, DeviceID: deviceID, Name: name, Type: typ, Running: running, Disabled: disabled,
	}); err != nil {
		t.Fatal(err)
	}
}

func neighborSeen(deviceID string, n edgeproto.NeighborSeen) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindNeighborSeen, Subject: deviceID, ObservedAt: time.Unix(1_767_614_400, 0), Body: n}
}

func uplinksSeen(deviceID string, u edgeproto.UplinksSeen) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindUplinksSeen, Subject: deviceID, ObservedAt: time.Unix(1_767_614_400, 0), Body: u}
}

// The rows, except the clock's column (last_seen).
func neighborRows(t *testing.T, db *sql.DB) []string {
	return tableRows(t, db, `SELECT id, device_id, local_interface, neighbor_address, neighbor_mac, neighbor_identity,
		neighbor_platform, neighbor_board, neighbor_version, neighbor_interface, discovered_by FROM neighbors ORDER BY id`)
}

func uplinkRows(t *testing.T, db *sql.DB) []string {
	return tableRows(t, db, `SELECT id, device_id, kind, interface, iface_type, gateway_ip FROM device_uplinks ORDER BY id`)
}

// neighborsStoredBeforeTheSplit is what Manager.collectNeighbors wrote for a
// read, row for row — the code ApplyNeighborSeen replaces.
func neighborsStoredBeforeTheSplit(db *sql.DB, deviceID string, read []edgeproto.NeighborSeen) {
	for _, n := range read {
		_ = queries.UpsertNeighbor(db, &queries.Neighbor{
			ID: deviceID + ":" + n.LocalInterface + ":" + n.MAC, DeviceID: deviceID, LocalInterface: n.LocalInterface,
			NeighborAddress: n.Address, NeighborMAC: n.MAC, NeighborIdentity: n.Identity, NeighborPlatform: n.Platform,
			NeighborBoard: n.Board, NeighborVersion: n.Version, NeighborInterface: n.RemoteInterface, DiscoveredBy: n.DiscoveredBy,
		}, queries.Stamp{})

	}
}

// ApplyNeighborSeen leaves exactly the rows the topology loop's own writes
// left: each row inserted or updated by (device, interface, MAC), a MAC a read
// lists twice keeping the later row, a neighbor no longer reported staying.
func TestApplyNeighborSeenStoresWhatTheTopologyLoopStored(t *testing.T) {
	uplink := edgeproto.NeighborSeen{LocalInterface: "ether1", Address: "192.0.2.2", MAC: "02:00:00:00:00:02",
		Identity: "sw", Platform: "MikroTik", Board: "CRS326-24G-2S+", Version: "7.20", RemoteInterface: "sfp1", DiscoveredBy: "mndp"}
	ap := edgeproto.NeighborSeen{LocalInterface: "ether2", Address: "192.0.2.3", MAC: "02:00:00:00:00:03",
		Identity: "ap", Platform: "MikroTik", Board: "cAP ax", Version: "7.19", RemoteInterface: "ether1", DiscoveredBy: "mndp,lldp"}
	again := uplink // the same MAC on the same interface, heard by another protocol
	again.Identity, again.DiscoveredBy, again.RemoteInterface = "sw-lldp", "lldp", "sfp2"
	upgraded := uplink
	upgraded.Address, upgraded.Version = "192.0.2.22", "7.21"
	reads := [][]edgeproto.NeighborSeen{{uplink, ap, again}, {upgraded}}

	before, after := dbtest.Open(t), dbtest.Open(t)
	addDevices(t, before, "r1")
	addDevices(t, after, "r1")
	for i, read := range reads {
		neighborsStoredBeforeTheSplit(before, "r1", read)
		obs := make([]edgeproto.Observation, len(read))
		for j, n := range read {
			obs[j] = neighborSeen("r1", n)
		}
		if err := NewSink(after, nil).Emit(context.Background(), nil, obs...); err != nil {
			t.Fatalf("read %d: %v", i+1, err)
		}
		if want, got := neighborRows(t, before), neighborRows(t, after); !slices.Equal(got, want) {
			t.Errorf("after read %d:\n  %s\nwant (the loop's writes):\n  %s", i+1, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}
	}
	want := []string{
		"r1:ether1:02:00:00:00:00:02|r1|ether1|192.0.2.22|02:00:00:00:00:02|sw|MikroTik|CRS326-24G-2S+|7.21|sfp1|mndp",
		"r1:ether2:02:00:00:00:00:03|r1|ether2|192.0.2.3|02:00:00:00:00:03|ap|MikroTik|cAP ax|7.19|ether1|mndp,lldp",
	}
	if got := neighborRows(t, after); !slices.Equal(got, want) {
		t.Errorf("neighbors = %q, want %q", got, want)
	}
}

// uplinksStoredBeforeTheSplit is what Manager.collectUplinks wrote for a
// route read: the types and tunnels from the snapshot it had (nil: none — the
// interfaces table), then queries.ReplaceDeviceUplinks.
func uplinksStoredBeforeTheSplit(t *testing.T, db *sql.DB, deviceID string, routes []edgeproto.DefaultRoute, snapshot []edgeproto.DeviceInterface) {
	t.Helper()
	typeByName := make(map[string]string)
	var vpnNames []string
	add := func(name, typ string, running, disabled bool) {
		typeByName[name] = typ
		if running && !disabled && queries.IsVPNIfaceType(typ) {
			vpnNames = append(vpnNames, name)
		}
	}
	if snapshot != nil {
		for _, i := range snapshot {
			add(i.Name, i.Type, i.Running, i.Disabled)
		}
	} else if cached, err := queries.ListInterfacesByDevice(db, deviceID); err == nil {
		for _, i := range cached {
			add(i.Name, i.Type, i.Running, i.Disabled)
		}
	}
	var ups []queries.DeviceUplink
	for _, r := range routes {
		ups = append(ups, queries.DeviceUplink{DeviceID: deviceID, Kind: "default-route",
			Interface: r.Interface, IfaceType: typeByName[r.Interface], GatewayIP: r.Gateway})
	}
	for _, name := range vpnNames {
		ups = append(ups, queries.DeviceUplink{DeviceID: deviceID, Kind: "vpn", Interface: name, IfaceType: typeByName[name]})
	}
	if err := queries.ReplaceDeviceUplinks(db, deviceID, ups); err != nil {
		t.Fatal(err)
	}
}

// ApplyUplinksSeen leaves exactly the rows the topology loop's own writes
// left, with the interface list of the observation, with the interfaces
// table when the observation has none, and with neither when the list is
// known and empty; a read replaces the device's default-route and vpn rows
// and keeps the gateway-host rows.
func TestApplyUplinksSeenStoresWhatTheTopologyLoopStored(t *testing.T) {
	snapshot := []edgeproto.DeviceInterface{
		{Name: "ether1", Type: "ether", Running: true},
		{Name: "lte1", Type: "lte", Running: true},
		{Name: "wg0", Type: "wg", Running: true},
		{Name: "wg1", Type: "wg", Running: true, Disabled: true},
		{Name: "gre1", Type: "gre-tunnel"},
		{Name: "zt1", Type: "ZeroTier", Running: true},
	}
	routes := []edgeproto.DefaultRoute{
		{Gateway: "198.51.100.1", Interface: "ether1"},
		{Interface: "lte1"},
		{Gateway: "192.0.2.254"}, // a route that names no interface
	}
	steps := []struct {
		name     string
		routes   []edgeproto.DefaultRoute
		snapshot []edgeproto.DeviceInterface // nil: none
	}{
		{"the snapshot", routes, snapshot},
		{"the interfaces table, no snapshot", routes, nil},
		{"a snapshot of no interfaces", routes[:1], []edgeproto.DeviceInterface{}},
		{"no default route any more", nil, snapshot},
		{"a route without a snapshot again", routes[1:2], nil},
	}

	before, after := dbtest.Open(t), dbtest.Open(t)
	for _, db := range []*sql.DB{before, after} {
		addDevices(t, db, "r1", "sw1")
		addInterface(t, db, "r1", "ether1", "vlan", true, false)
		addInterface(t, db, "r1", "lte1", "lte", true, false)
		addInterface(t, db, "r1", "wg9", "wg", true, false)
		addInterface(t, db, "r1", "wg8", "wg", false, false)
		if err := queries.ReplaceGatewayHosts(db, []queries.DeviceUplink{{DeviceID: "r1", Interface: "ether1", GatewayIP: "192.0.2.254"}}); err != nil {
			t.Fatal(err)
		}
		if err := queries.ReplaceDeviceUplinks(db, "sw1", []queries.DeviceUplink{{DeviceID: "sw1", Kind: "default-route", Interface: "bridge", GatewayIP: "192.0.2.1"}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, st := range steps {
		uplinksStoredBeforeTheSplit(t, before, "r1", st.routes, st.snapshot)
		body := edgeproto.UplinksSeen{Routes: st.routes, InterfacesKnown: st.snapshot != nil, Interfaces: st.snapshot}
		if err := NewSink(after, nil).Emit(context.Background(), nil, uplinksSeen("r1", body)); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		if want, got := uplinkRows(t, before), uplinkRows(t, after); !slices.Equal(got, want) {
			t.Errorf("after %s:\n  %s\nwant (the loop's writes):\n  %s", st.name, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}
	}

	// The last step, spelled out: the table's types, its running tunnel, and
	// the rows of the other device and the attachment pass as they were.
	want := []string{
		"gwhost:192.0.2.254|r1|gateway-host|ether1||192.0.2.254",
		"r1:default-route:lte1:|r1|default-route|lte1|lte|",
		"r1:vpn:wg9:|r1|vpn|wg9|wg|",
		"sw1:default-route:bridge:192.0.2.1|sw1|default-route|bridge||192.0.2.1",
	}
	if got := uplinkRows(t, after); !slices.Equal(got, want) {
		t.Errorf("device_uplinks = %q, want %q", got, want)
	}
}

// Both apply functions keep the rows' clock: SQLite's CURRENT_TIMESTAMP, not
// the observation's time.
func TestTheTopologyRowsAreStampedAsBefore(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "r1")
	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	n := neighborSeen("r1", edgeproto.NeighborSeen{LocalInterface: "ether1", MAC: "02:00:00:00:00:02"})
	u := uplinksSeen("r1", edgeproto.UplinksSeen{Routes: []edgeproto.DefaultRoute{{Gateway: "198.51.100.1", Interface: "ether1"}}, InterfacesKnown: true})
	n.ObservedAt, u.ObservedAt = old, old
	if err := NewSink(db, nil).Emit(context.Background(), nil, n, u); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"neighbors", "device_uplinks"} {
		var stamped int
		q := fmt.Sprintf(`SELECT COUNT(*) FROM %s
			WHERE last_seen GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9] [0-9][0-9]:[0-9][0-9]:[0-9][0-9]'
			  AND last_seen >= datetime('now', '-1 hour')`, table)
		if err := db.QueryRow(q).Scan(&stamped); err != nil {
			t.Fatal(err)
		}
		if stamped != 1 {
			t.Errorf("%s.last_seen is not SQLite's CURRENT_TIMESTAMP of the write", table)
		}
	}
}

// ApplyUplinksSeen writes before it reads: when another writer is in the way,
// an Emit that has to fall back to the interfaces table waits for it and
// stores the rows. Reading first, its transaction would be a reader, which
// fails at once with SQLITE_BUSY instead of waiting (ingest.Sink.Emit).
func TestApplyUplinksSeenWritesBeforeItReads(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "r1")
	addInterface(t, db, "r1", "wg0", "wg", true, false)
	ctx := context.Background()
	writer, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	for _, stmt := range []string{"BEGIN IMMEDIATE", `INSERT INTO app_settings (key, value) VALUES ('test_writer', '1')`} {
		if _, err := writer.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	done := make(chan error, 1)
	go func() {
		done <- NewSink(db, nil).Emit(ctx, nil, uplinksSeen("r1", edgeproto.UplinksSeen{
			Routes: []edgeproto.DefaultRoute{{Interface: "wg0"}},
		}))
	}()
	select {
	case err := <-done:
		_, _ = writer.ExecContext(ctx, "ROLLBACK")
		t.Fatalf("Emit returned while another writer held the database: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := writer.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Emit once the writer was done = %v", err)
	}
	want := []string{"r1:default-route:wg0:|r1|default-route|wg0|wg|", "r1:vpn:wg0:|r1|vpn|wg0|wg|"}
	if got := uplinkRows(t, db); !slices.Equal(got, want) {
		t.Errorf("device_uplinks = %q, want %q", got, want)
	}
}

// What is not a neighbor or a device's egress, or names no device (or no
// neighbor MAC), is refused and changes nothing.
func TestTheTopologyApplyFunctionsRefuseWhatIsNotTheirs(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "r1")
	if err := queries.ReplaceDeviceUplinks(db, "r1", []queries.DeviceUplink{{DeviceID: "r1", Kind: "default-route", Interface: "ether1", GatewayIP: "198.51.100.1"}}); err != nil {
		t.Fatal(err)
	}
	stored := uplinkRows(t, db)
	neighbor := edgeproto.NeighborSeen{LocalInterface: "ether1", MAC: "02:00:00:00:00:02"}
	for name, o := range map[string]edgeproto.Observation{
		"a neighbor without a device": neighborSeen("", neighbor),
		"a neighbor without a MAC":    neighborSeen("r1", edgeproto.NeighborSeen{LocalInterface: "ether1"}),
		"a pointer to a neighbor":     {Kind: edgeproto.KindNeighborSeen, Subject: "r1", Body: &neighbor},
		"no neighbor":                 {Kind: edgeproto.KindNeighborSeen, Subject: "r1"},
		"egress without a device":     uplinksSeen("", edgeproto.UplinksSeen{}),
		"egress with another body":    {Kind: edgeproto.KindUplinksSeen, Subject: "r1", Body: neighbor},
		"egress with a pointer body":  {Kind: edgeproto.KindUplinksSeen, Subject: "r1", Body: &edgeproto.UplinksSeen{}},
		"egress with no body":         {Kind: edgeproto.KindUplinksSeen, Subject: "r1"},
	} {
		if _, err := Apply(db, o); err == nil {
			t.Errorf("%s: applied, want an error", name)
		}
	}
	if got := neighborRows(t, db); len(got) != 0 {
		t.Errorf("neighbors written by refused observations: %q", got)
	}
	if got := uplinkRows(t, db); !slices.Equal(got, stored) {
		t.Errorf("device_uplinks = %q after refused observations, want %q", got, stored)
	}
}
