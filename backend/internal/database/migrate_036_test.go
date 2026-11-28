package database

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

// Migration 036 only adds: the previous release's statements against
// mac_lookup and ping_samples, each by column name, work on the new schema.
// It fills the sighting columns from the bridge tables still stored — a
// client that had already left is known to have been there — and leaves a
// client no table listed without one.
func TestMigration036BackfillsSightingsAndKeepsThePreviousReleaseWorking(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "upgrade.db")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	goose.SetBaseFS(migrations)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, "migrations", 35); err != nil {
		t.Fatalf("migrate to the schema before 036: %v", err)
	}
	before := schemaNames(t, db)

	// The statements of the release before (queries/mac_lookup.go and
	// connectivity.go at 4934f50).
	const (
		upsertClient = `INSERT INTO mac_lookup (mac_address, ip_address, host_name, dns_name, source, device_name,
			interface_name, device_id, ap, ssid, band, channel, frequency, signal, tx_rate, rx_rate, uptime, updated_at)
			VALUES (?, ?, '', '', 'arp', '', '', '', '', '', '', '', '', '', '', '', '', CURRENT_TIMESTAMP)
			ON CONFLICT(mac_address) DO UPDATE SET ip_address = excluded.ip_address, updated_at = CURRENT_TIMESTAMP`
		listClients = `SELECT mac_address, ip_address, host_name, dns_name, source, device_name, updated_at,
			interface_name, device_id, ap, ssid, band, channel, frequency, signal, tx_rate, rx_rate, uptime FROM mac_lookup`
		insertSample = `INSERT INTO ping_samples (target_id, device_id, address, sent, received, loss_pct,
			rtt_min_ms, rtt_avg_ms, rtt_max_ms, jitter_ms, error, recorded_at, probe_from)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	)
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	for _, d := range []string{"sw", "ap"} {
		mustExec(`INSERT INTO devices (id, address, identity) VALUES (?, ?, ?)`, d, "192.0.2."+map[string]string{"sw": "2", "ap": "3"}[d], d)
	}
	// One client two devices listed, the access point later; one only the
	// switch did, long ago; one nothing listed.
	for _, mac := range []string{"02:00:5E:10:00:01", "02:00:5E:10:00:02", "02:00:5E:10:00:03"} {
		mustExec(upsertClient, mac, "192.0.2.101")
	}
	host := func(device, iface, mac, lastSeen string) {
		mustExec(`INSERT INTO port_hosts (device_id, interface_name, mac_address, first_seen, last_seen) VALUES (?, ?, ?, ?, ?)`,
			device, iface, mac, lastSeen, lastSeen)
	}
	host("sw", "ether1", "02:00:5E:10:00:01", "2026-01-05 10:00:00")
	host("ap", "wifi1", "02:00:5E:10:00:01", "2026-01-05 11:00:00")
	host("sw", "ether2", "02:00:5E:10:00:02", "2026-01-02 08:30:00")
	mustExec(`INSERT INTO ping_targets (id, kind, address, mac_address) VALUES ('watch', 'client', '', '02:00:5E:10:00:02')`)

	if err := goose.Up(db, "migrations"); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	after := schemaNames(t, db)
	for name := range before {
		if !after[name] {
			t.Errorf("036 removed %s", name)
		}
	}

	for mac, want := range map[string][2]string{
		"02:00:5E:10:00:01": {"2026-01-05 11:00:00", "ap"},
		"02:00:5E:10:00:02": {"2026-01-02 08:30:00", "sw"},
		"02:00:5E:10:00:03": {"", ""},
	} {
		var at, by sql.NullString
		if err := db.QueryRow(`SELECT strftime('%Y-%m-%d %H:%M:%S', l2_seen_at), l2_seen_by FROM mac_lookup WHERE mac_address = ?`, mac).Scan(&at, &by); err != nil {
			t.Fatal(err)
		}
		if at.String != want[0] || by.String != want[1] {
			t.Errorf("%s after 036: seen %q by %q, want %q by %q", mac, at.String, by.String, want[0], want[1])
		}
	}

	// The release before keeps writing and reading.
	mustExec(upsertClient, "02:00:5E:10:00:01", "192.0.2.102")
	mustExec(upsertClient, "02:00:5E:10:00:04", "192.0.2.103")
	mustExec(insertSample, "watch", "", "192.0.2.101", 5, 5, 0, 1.0, 2.0, 3.0, 0.5, "", "2026-01-05 12:00:00+00:00", "host")
	rows, err := db.Query(listClients)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	if n != 4 {
		t.Errorf("the release before lists %d clients, want 4", n)
	}
}
