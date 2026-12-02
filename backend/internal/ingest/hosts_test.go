package ingest

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// dumpAt is when the first dump of these tests was read, on a clock that is not
// UTC: the rows store UTC.
var dumpAt = time.Date(2026, 9, 28, 14, 0, 0, 0, time.FixedZone("CEST", 2*3600))

func portHostsSeen(deviceID string, at time.Time, hosts ...edgeproto.PortHost) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindPortHostsSeen, Subject: deviceID, ObservedAt: at,
		Body: edgeproto.PortHostsSeen{Hosts: hosts}}
}

func bridgePresenceSeen(deviceID string, at time.Time) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindBridgePresenceSeen, Subject: deviceID, ObservedAt: at,
		Body: edgeproto.BridgePresenceSeen{}}
}

func relationsSeen(deviceID string, r edgeproto.RelationsSeen) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindRelationsSeen, Subject: deviceID, ObservedAt: dumpAt, Body: r}
}

func portHostRows(t *testing.T, db *sql.DB) []string {
	return tableRows(t, db, `SELECT device_id, interface_name, mac_address, vid, bridge,
		CAST(first_seen AS TEXT), CAST(last_seen AS TEXT) FROM port_hosts ORDER BY device_id, interface_name, mac_address`)
}

// The rows, except the clock's column (updated_at).
func relationRows(t *testing.T, db *sql.DB) []string {
	return tableRows(t, db, `SELECT device_id, interface_name, kind, parent FROM interface_relations
		ORDER BY device_id, interface_name, kind`)
}

func emit(t *testing.T, db *sql.DB, obs ...edgeproto.Observation) {
	t.Helper()
	if err := NewSink(db, nil).Emit(context.Background(), nil, obs...); err != nil {
		t.Fatal(err)
	}
}

// A dump is upserted entry by entry: a new one is first and last seen at the
// dump's time, ObservedAt; a known one is last seen then, keeping its first
// time; one the dump no longer lists stays as it is.
func TestApplyPortHostsSeenStoresTheDump(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	emit(t, db, portHostsSeen("sw", dumpAt,
		edgeproto.PortHost{Interface: "ether7", MAC: "02:00:5e:10:00:01", VID: 28, Bridge: "bridge"},
		edgeproto.PortHost{Interface: "ether8", MAC: "02:00:5E:10:00:02", Bridge: "bridge"},
		edgeproto.PortHost{Interface: "ether9", MAC: " "}, // no address: skipped
	))
	emit(t, db, portHostsSeen("sw", dumpAt.Add(5*time.Minute),
		edgeproto.PortHost{Interface: "ether7", MAC: "02:00:5E:10:00:01", VID: 30, Bridge: "bridge2"},
	))
	want := []string{
		"sw|ether7|02:00:5E:10:00:01|30|bridge2|2026-09-28 12:00:00|2026-09-28 12:05:00",
		"sw|ether8|02:00:5E:10:00:02|0|bridge|2026-09-28 12:00:00|2026-09-28 12:00:00",
	}
	if got := portHostRows(t, db); !slices.Equal(got, want) {
		t.Errorf("port_hosts =\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// Presence marks the cached clients the device's dump of that time lists —
// not those of an earlier dump, of another device's, or none at all — and
// adds no client.
func TestApplyBridgePresenceSeenMarksTheClientsOfTheDump(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw", "sw2")
	for _, mac := range []string{"02:00:5E:10:00:01", "02:00:5E:10:00:02", "02:00:5E:10:00:03", "02:00:5E:10:00:04"} {
		if err := queries.UpsertMACLookup(db, &queries.MACLookup{MACAddress: mac, IPAddress: "192.0.2.101", Source: "arp"}, queries.Stamp{}); err != nil {
			t.Fatal(err)
		}
	}
	host := func(mac string) edgeproto.PortHost { return edgeproto.PortHost{Interface: "ether7", MAC: mac} }
	later := dumpAt.Add(5 * time.Minute)
	emit(t, db, portHostsSeen("sw", dumpAt, host("02:00:5E:10:00:01"), host("02:00:5E:10:00:02")))
	emit(t, db, portHostsSeen("sw2", later, host("02:00:5E:10:00:03")))
	emit(t, db, portHostsSeen("sw", later, host("02:00:5E:10:00:01"), host("02:00:5E:10:00:09")))
	emit(t, db, bridgePresenceSeen("sw", later))

	want := []string{
		"02:00:5E:10:00:01|2026-09-28 12:05:00|sw",
		"02:00:5E:10:00:02||",
		"02:00:5E:10:00:03||",
		"02:00:5E:10:00:04||",
	}
	got := tableRows(t, db, `SELECT mac_address, CAST(l2_seen_at AS TEXT), l2_seen_by FROM mac_lookup ORDER BY mac_address`)
	if !slices.Equal(got, want) {
		t.Errorf("mac_lookup =\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// A stacking read replaces the device's rows of every kind but the refused
// ones (Kept), stamped CURRENT_TIMESTAMP; a read of nothing removes them.
func TestApplyRelationsSeenReplacesWhatTheReadSettled(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw", "rtr")
	rel := func(iface, kind, parent string) edgeproto.InterfaceRelation {
		return edgeproto.InterfaceRelation{Interface: iface, Kind: kind, Parent: parent}
	}
	emit(t, db, relationsSeen("rtr", edgeproto.RelationsSeen{Relations: []edgeproto.InterfaceRelation{rel("pppoe-out1", "pppoe", "ether1")}}))
	emit(t, db, relationsSeen("sw", edgeproto.RelationsSeen{Relations: []edgeproto.InterfaceRelation{
		rel("ether1", "bond", "bond1"), rel("vlan10", "vlan", "bridge"),
	}}))
	emit(t, db, relationsSeen("sw", edgeproto.RelationsSeen{
		Relations: []edgeproto.InterfaceRelation{rel("vlan11", "vlan", "bridge")},
		Kept:      []string{"bond"},
	}))
	want := []string{"rtr|pppoe-out1|pppoe|ether1", "sw|ether1|bond|bond1", "sw|vlan11|vlan|bridge"}
	if got := relationRows(t, db); !slices.Equal(got, want) {
		t.Errorf("interface_relations = %q, want %q", got, want)
	}
	var stamped int
	if err := db.QueryRow(`SELECT COUNT(*) FROM interface_relations
		WHERE updated_at >= datetime('now', '-1 hour')`).Scan(&stamped); err != nil || stamped != 3 {
		t.Errorf("rows stamped CURRENT_TIMESTAMP = %d (err %v), want 3", stamped, err)
	}

	emit(t, db, relationsSeen("sw", edgeproto.RelationsSeen{}))
	if got := relationRows(t, db); !slices.Equal(got, want[:1]) {
		t.Errorf("after a read of nothing: %q, want %q", got, want[:1])
	}
}

// A dump or a stacking read that cannot be stored whole is not stored at all:
// the query functions write row by row, the Emit's transaction makes them one.
func TestAHostsEmitIsStoredWholeOrNot(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	emit(t, db, portHostsSeen("sw", dumpAt, edgeproto.PortHost{Interface: "ether7", MAC: "02:00:5E:10:00:01"}))
	emit(t, db, relationsSeen("sw", edgeproto.RelationsSeen{Relations: []edgeproto.InterfaceRelation{
		{Interface: "ether1", Kind: "bond", Parent: "bond1"},
	}}))
	hosts, relations := portHostRows(t, db), relationRows(t, db)
	for _, stmt := range []string{
		`CREATE TRIGGER planted_host BEFORE INSERT ON port_hosts WHEN NEW.interface_name = 'ether9' BEGIN SELECT RAISE(ABORT, 'planted'); END`,
		`CREATE TRIGGER planted_rel BEFORE INSERT ON interface_relations WHEN NEW.interface_name = 'ether9' BEGIN SELECT RAISE(ABORT, 'planted'); END`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	for name, o := range map[string]edgeproto.Observation{
		"a dump": portHostsSeen("sw", dumpAt.Add(time.Minute),
			edgeproto.PortHost{Interface: "ether7", MAC: "02:00:5E:10:00:01"},
			edgeproto.PortHost{Interface: "ether8", MAC: "02:00:5E:10:00:02"},
			edgeproto.PortHost{Interface: "ether9", MAC: "02:00:5E:10:00:03"}),
		"a stacking read": relationsSeen("sw", edgeproto.RelationsSeen{Relations: []edgeproto.InterfaceRelation{
			{Interface: "ether2", Kind: "bond", Parent: "bond2"}, {Interface: "ether9", Kind: "bond", Parent: "bond2"},
		}}),
	} {
		if err := NewSink(db, nil).Emit(context.Background(), nil, o); err == nil || !strings.Contains(err.Error(), "planted") {
			t.Errorf("%s with a row that fails: Emit = %v, want its error", name, err)
		}
	}
	if got := portHostRows(t, db); !slices.Equal(got, hosts) {
		t.Errorf("port_hosts = %q after a failed dump, want %q", got, hosts)
	}
	if got := relationRows(t, db); !slices.Equal(got, relations) {
		t.Errorf("interface_relations = %q after a failed read, want %q", got, relations)
	}
}

// Every apply function of the hosts reads writes before it reads: with another
// writer in the way, its Emit waits for it rather than failing at once with
// SQLITE_BUSY (ingest.Sink.Emit).
func TestTheHostsApplyFunctionsWaitForAnotherWriter(t *testing.T) {
	for name, o := range map[string]edgeproto.Observation{
		"a dump":      portHostsSeen("sw", dumpAt, edgeproto.PortHost{Interface: "ether7", MAC: "02:00:5E:10:00:01"}),
		"presence":    bridgePresenceSeen("sw", dumpAt),
		"a stacking":  relationsSeen("sw", edgeproto.RelationsSeen{Relations: []edgeproto.InterfaceRelation{{Interface: "e1", Kind: "bond", Parent: "b1"}}}),
		"an emptying": relationsSeen("sw", edgeproto.RelationsSeen{Kept: []string{"vlan"}}),
	} {
		t.Run(name, func(t *testing.T) {
			db := dbtest.Open(t)
			addDevices(t, db, "sw")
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
			go func() { done <- NewSink(db, nil).Emit(ctx, nil, o) }()
			select {
			case err := <-done:
				_, _ = writer.ExecContext(ctx, "ROLLBACK")
				t.Fatalf("Emit returned while another writer held the database: %v", err)
			case <-time.After(200 * time.Millisecond):
			}
			if _, err := writer.ExecContext(ctx, "COMMIT"); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("Emit once the writer was done = %v", err)
			}
		})
	}
}

// What is not a dump, its presence or a stacking read, or names no device (or,
// for the dump and its presence, no time), is refused and changes nothing.
func TestTheHostsApplyFunctionsRefuseWhatIsNotTheirs(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	emit(t, db, relationsSeen("sw", edgeproto.RelationsSeen{Relations: []edgeproto.InterfaceRelation{{Interface: "e1", Kind: "bond", Parent: "b1"}}}))
	relations := relationRows(t, db)
	host := edgeproto.PortHost{Interface: "ether7", MAC: "02:00:5E:10:00:01"}
	for name, o := range map[string]edgeproto.Observation{
		"a dump without a device":     portHostsSeen("", dumpAt, host),
		"a dump without a time":       portHostsSeen("sw", time.Time{}, host),
		"a pointer to a dump":         {Kind: edgeproto.KindPortHostsSeen, Subject: "sw", ObservedAt: dumpAt, Body: &edgeproto.PortHostsSeen{}},
		"presence without a device":   bridgePresenceSeen("", dumpAt),
		"presence without a time":     bridgePresenceSeen("sw", time.Time{}),
		"presence with another body":  {Kind: edgeproto.KindBridgePresenceSeen, Subject: "sw", ObservedAt: dumpAt, Body: host},
		"a stacking without a device": relationsSeen("", edgeproto.RelationsSeen{}),
		"a stacking with no body":     {Kind: edgeproto.KindRelationsSeen, Subject: "sw"},
	} {
		if _, err := Apply(db, o); err == nil {
			t.Errorf("%s: applied, want an error", name)
		}
	}
	if got := portHostRows(t, db); len(got) != 0 {
		t.Errorf("port_hosts written by refused observations: %q", got)
	}
	if got := relationRows(t, db); !slices.Equal(got, relations) {
		t.Errorf("interface_relations = %q after refused observations, want %q", got, relations)
	}
}
