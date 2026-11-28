package database

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

// Migration 035 only adds: the previous release's binary must run on the new
// schema. Its statements against the three tables that gained a column —
// ping_targets, ping_samples, traceroute_runs, each by column name — work
// unchanged; the targets it had move to the host unless they name a source
// address or interface, and keep their device; rows written before the
// migration read back with NULL provenance; nothing that existed is gone.
func TestMigration035KeepsThePreviousReleaseWorking(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "upgrade.db")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	goose.SetBaseFS(migrations)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, "migrations", 34); err != nil {
		t.Fatalf("migrate to the schema before 035: %v", err)
	}
	before := schemaNames(t, db)

	// The statements of the release before, as that release writes them
	// (queries/connectivity.go at 1022f17).
	const (
		createTarget = `INSERT INTO ping_targets (id, kind, address, mac_address, label, device_id, src_address, src_interface, enabled)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
		updateTarget = `UPDATE ping_targets SET kind=?, address=?, mac_address=?, label=?, device_id=?,
			src_address=?, src_interface=?, enabled=? WHERE id=?`
		listTargets  = `SELECT id, kind, address, mac_address, label, device_id, src_address, src_interface, enabled, created_at FROM ping_targets ORDER BY created_at`
		insertSample = `INSERT INTO ping_samples (target_id, device_id, address, sent, received, loss_pct,
			rtt_min_ms, rtt_avg_ms, rtt_max_ms, jitter_ms, error, recorded_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
		listSamples = `SELECT id, target_id, device_id, address, sent, received, loss_pct,
			rtt_min_ms, rtt_avg_ms, rtt_max_ms, jitter_ms, error, recorded_at FROM ping_samples WHERE target_id = ?`
		insertRun = `INSERT INTO traceroute_runs (target_id, address, hops, error, recorded_at) VALUES (?, ?, ?, ?, ?)`
		listRuns  = `SELECT id, target_id, address, hops, error, recorded_at FROM traceroute_runs WHERE target_id = ?`
	)
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	const at = "2026-01-05 12:00:00+00:00"
	// A plain internet target on a device, one with a source interface, and
	// a client watch following its client.
	mustExec(createTarget, "plain", "internet", "198.51.100.53", "", "dns", "d1", "", "", 1)
	mustExec(createTarget, "isp", "internet", "198.51.100.54", "", "isp path", "d1", "", "vlan88", 1)
	mustExec(createTarget, "watch", "client", "", "02:00:5E:10:00:01", "laptop", "", "", "", 1)
	mustExec(insertSample, "plain", "d1", "198.51.100.53", 5, 5, 0, 1.0, 2.0, 3.0, 0.5, "", at)
	mustExec(insertRun, "plain", "198.51.100.53", "[]", "", at)

	if err := goose.Up(db, "migrations"); err != nil {
		t.Fatalf("migrate up: %v", err)
	}

	// Everything that existed still exists.
	after := schemaNames(t, db)
	for name := range before {
		if !after[name] {
			t.Errorf("035 removed %s", name)
		}
	}

	// The targets: moved to the host where they can, their device kept.
	for id, want := range map[string][2]string{"plain": {"host", "d1"}, "isp": {"device", "d1"}, "watch": {"host", ""}} {
		var from, device string
		if err := db.QueryRow(`SELECT probe_from, device_id FROM ping_targets WHERE id = ?`, id).Scan(&from, &device); err != nil {
			t.Fatal(err)
		}
		if from != want[0] || device != want[1] {
			t.Errorf("target %s after 035: probe_from %q device %q, want %q %q", id, from, device, want[0], want[1])
		}
	}
	// What was recorded before: no provenance.
	var sampleFrom, runFrom, runDevice sql.NullString
	if err := db.QueryRow(`SELECT probe_from FROM ping_samples WHERE target_id = 'plain'`).Scan(&sampleFrom); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT probe_from, device_id FROM traceroute_runs WHERE target_id = 'plain'`).Scan(&runFrom, &runDevice); err != nil {
		t.Fatal(err)
	}
	if sampleFrom.Valid || runFrom.Valid || runDevice.Valid {
		t.Errorf("rows from before 035: sample %v, run %v / %v; want NULLs", sampleFrom, runFrom, runDevice)
	}

	// The old statements, on the new schema: a target the old release
	// creates gets the default; it edits one by column name.
	mustExec(createTarget, "new", "internet", "198.51.100.55", "", "new", "d1", "", "", 1)
	mustExec(createTarget, "new-isp", "internet", "198.51.100.56", "", "new isp", "d1", "192.0.2.10", "", 1)
	mustExec(updateTarget, "internet", "198.51.100.57", "", "renamed", "d2", "", "", 0, "plain")
	mustExec(insertSample, "plain", "d1", "198.51.100.53", 5, 4, 20, 1.0, 2.0, 3.0, 0.5, "", at)
	mustExec(insertRun, "plain", "198.51.100.53", "[]", "", at)
	for _, c := range []struct {
		q    string
		args []any
		n    int
	}{
		{listTargets, nil, 5},
		{listSamples, []any{"plain"}, 2},
		{listRuns, []any{"plain"}, 2},
	} {
		rows, err := db.Query(c.q, c.args...)
		if err != nil {
			t.Fatalf("%v\n%s", err, c.q)
		}
		n := 0
		for rows.Next() {
			n++
		}
		rows.Close()
		if n != c.n {
			t.Errorf("%d rows, want %d:\n%s", n, c.n, c.q)
		}
	}
	for id, want := range map[string]string{"new": "host", "new-isp": "host", "plain": "host"} {
		var from string
		if err := db.QueryRow(`SELECT probe_from FROM ping_targets WHERE id = ?`, id).Scan(&from); err != nil {
			t.Fatal(err)
		}
		// The old release cannot say; the new one still pings new-isp from
		// its device: a source address needs one (EffectiveProbeFrom,
		// tested with the queries).
		if from != want {
			t.Errorf("target %s written by the old release: probe_from %q, want the default %q", id, from, want)
		}
	}
}
