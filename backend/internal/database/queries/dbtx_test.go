package queries

import (
	"database/sql"
	"net/netip"
	"testing"
	"time"
)

// tableCounts counts the rows of each table.
func tableCounts(t *testing.T, db *sql.DB, tables []string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, tb := range tables {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + tb).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", tb, err)
		}
		out[tb] = n
	}
	return out
}

// Every writer that used to open a transaction of its own takes a DBTX now
// (design 7.6): given the caller's transaction it writes in it — a rollback
// takes everything back — and given the database it opens its own, as before.
func TestWritersRunInTheCallersTransaction(t *testing.T) {
	db := testDB(t)
	if err := CreateUser(db, &User{ID: "u1", Username: "u1@example.com", PasswordHash: "h", Role: "viewer"}); err != nil {
		t.Fatal(err)
	}
	if err := CreateDevice(db, &Device{ID: "d1", Address: "192.0.2.1", Username: "u", PasswordEnc: "p", Status: "online", Tags: "[]"}); err != nil {
		t.Fatal(err)
	}
	expID, err := CreateFlowExporter(db, &FlowExporter{Name: "r1", Address: "192.0.2.1", Kind: "routeros", DeviceID: "d1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	// An exporter of its own for DeleteFlowExporterBlocking: deleting r1 would
	// take the rows the other writers add to it along.
	doomedID, err := CreateFlowExporter(db, &FlowExporter{Name: "r3", Address: "192.0.2.3", Kind: "routeros", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0).UTC()
	minute := now.Truncate(time.Minute)
	if err := UpsertDeviceMinutes(db, []DeviceMinute{{DeviceID: "d1", Bucket: minute, PolledS: 60, CPUSum: 10, CPUSamples: 1, CPUMax: 10}}); err != nil {
		t.Fatal(err)
	}
	writers := []struct {
		name string
		call func(tx DBTX) error
	}{
		{"ReplaceMapPositions", func(tx DBTX) error {
			return ReplaceMapPositions(tx, map[string]MapPosition{"d1": {X: 1, Y: 2}}, "admin", now)
		}},
		{"IssueResetToken", func(tx DBTX) error { return IssueResetToken(tx, "u1", "hash", now.Add(time.Hour)) }},
		{"ReplaceDeviceUplinks", func(tx DBTX) error {
			return ReplaceDeviceUplinks(tx, "d1", []DeviceUplink{{ID: "d1:dr", DeviceID: "d1", Kind: "default-route", Interface: "ether1", GatewayIP: "192.0.2.254"}})
		}},
		{"ReplaceGatewayHosts", func(tx DBTX) error {
			return ReplaceGatewayHosts(tx, []DeviceUplink{{DeviceID: "d1", Interface: "ether2", GatewayIP: "192.0.2.254"}})
		}},
		{"UpsertAddressProposal", func(tx DBTX) error {
			_, err := UpsertAddressProposal(tx, "d1", "192.0.2.1", "192.0.2.9", "02:00:00:00:00:01", now)
			return err
		}},
		{"UpsertDeviceFlowIfaces", func(tx DBTX) error {
			return UpsertDeviceFlowIfaces(tx, expID, []FlowIface{{IfIndex: 3, Name: "ether3", Type: "ether"}})
		}},
		{"TouchFlowIfaces", func(tx DBTX) error {
			return TouchFlowIfaces(tx, expID, []FlowIfaceSeen{{IfIndex: 7}}, now)
		}},
		{"EnsureNativeFlowPoints", func(tx DBTX) error {
			_, err := EnsureNativeFlowPoints(tx, []FlowPoint{{ExporterID: expID, Name: "ether7", IfIndexes: []uint32{7}, Facing: "up", Enabled: true}})
			return err
		}},
		{"InsertFlows1m", func(tx DBTX) error {
			return InsertFlows1m(tx, []FlowRow{{ExporterID: expID, Bucket: minute, InIf: 1, OutIf: 2,
				Src: netip.MustParseAddr("192.0.2.10"), Dst: netip.MustParseAddr("198.51.100.1"), Proto: 6, Port: 443, Bytes: 1000, Packets: 2, Flows: 1}},
				[]FlowMeta{{ExporterID: expID, Bucket: minute, Datagrams: 1, Records: 1, Bytes: 1000}})
		}},
		{"ReplaceFlowPrefixes", func(tx DBTX) error {
			return ReplaceFlowPrefixes(tx, []FlowPrefix{{Prefix: netip.MustParsePrefix("192.0.2.0/24"), Class: "internal", DeviceID: "d1", Iface: "bridge", UpdatedAt: now}})
		}},
		{"CreateFlowExporterChecked", func(tx DBTX) error {
			_, err := CreateFlowExporterChecked(tx, &FlowExporter{Name: "r2", Address: "192.0.2.2", Kind: "routeros", Enabled: true}, false)
			return err
		}},
		{"DeleteFlowExporterBlocking", func(tx DBTX) error {
			_, err := DeleteFlowExporterBlocking(tx, doomedID, "test", "admin", now)
			return err
		}},
		{"DeleteFlowTemplateKeys", func(tx DBTX) error {
			return DeleteFlowTemplateKeys(tx, expID, []FlowTemplateKey{{Version: 10, ObsDomain: 1, TemplateID: 256}})
		}},
		{"RollupDeviceHours", func(tx DBTX) error { return RollupDeviceHours(tx, minute.Truncate(time.Hour), minute.Add(time.Hour)) }},
		{"RollupFlows1h", func(tx DBTX) error { return RollupFlows1h(tx, expID, minute.Truncate(time.Hour), 50) }},
	}
	tables := []string{"map_positions", "password_reset_tokens", "device_uplinks", "device_address_proposals", "flow_exporter_ifaces",
		"flow_points", "flow_1m", "flow_1m_meta", "flow_prefixes", "flow_exporters", "flow_sender_policy", "flow_templates",
		"device_hours", "flow_1h", "flow_1h_meta"}
	before := tableCounts(t, db, tables)

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range writers {
		if err := w.call(tx); err != nil {
			_ = tx.Rollback()
			t.Fatalf("%s in the caller's transaction: %v", w.name, err)
		}
	}
	// Inside the transaction the writes are there: every table moved but the
	// template keys (the key deleted was never stored) and the exporters (one
	// created, one deleted — checked by name).
	for _, tb := range tables {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM ` + tb).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == before[tb] && tb != "flow_templates" && tb != "flow_exporters" {
			t.Errorf("%s did not change inside the caller's transaction (%d rows): its writer wrote nothing", tb, n)
		}
	}
	var names string
	if err := tx.QueryRow(`SELECT group_concat(name, ',') FROM (SELECT name FROM flow_exporters ORDER BY name)`).Scan(&names); err != nil || names != "r1,r2" {
		t.Errorf("exporters inside the transaction = %q (%v), want r1 and the created r2, without the deleted r3", names, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if after := tableCounts(t, db, tables); !equalCounts(before, after) {
		t.Fatalf("a rolled-back caller's transaction left rows behind:\nbefore %v\nafter  %v — a writer committed on its own", before, after)
	}

	// Given the database, each still writes on its own (a fresh transaction);
	// the rolled-back delete left r3 in place for its second try.
	for _, w := range writers {
		if err := w.call(db); err != nil {
			t.Errorf("%s on the database: %v", w.name, err)
		}
	}
}

func equalCounts(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
