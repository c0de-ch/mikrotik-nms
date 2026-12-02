package ingest

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

func setTenure(t *testing.T, db *sql.DB, device string, gen int64, edge, state string, releaseObserved time.Time) {
	t.Helper()
	var observed any
	if !releaseObserved.IsZero() {
		observed = releaseObserved.Unix()
	}
	if _, err := db.Exec(`INSERT OR REPLACE INTO ownership_tenure (subject_kind, subject_id, generation, edge_id, state, granted_at,
		release_observed_at, actor) VALUES ('device', ?, ?, ?, ?, 0, ?, 'test')`, device, gen, edge, state, observed); err != nil {
		t.Fatal(err)
	}
}

func addEdge(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO edges (id, name, created_at) VALUES (?, ?, 0)`, id, id); err != nil {
		t.Fatal(err)
	}
}

// What the fence accepts of a device's records: the edge's active (or
// releasing) generation; a released one's records read up to the release;
// nothing of another edge's generation, an unknown one, or none.
func TestFenceAcceptRules(t *testing.T) {
	db := dbtest.Open(t)
	addEdge(t, db, "edge-a")
	released := time.Unix(1_800_000_000, 0).UTC()
	setTenure(t, db, "dev", 1, queries.EdgeLocal, queries.TenureReleased, released)
	setTenure(t, db, "dev", 2, "edge-a", queries.TenureActive, time.Time{})
	setTenure(t, db, "rel", 3, queries.EdgeLocal, queries.TenureReleasing, time.Time{})
	f := NewTenures(db, queries.EdgeLocal)
	for _, c := range []struct {
		device string
		gen    int64
		at     time.Time
		want   string // "" = accepted, else a part of the reason
	}{
		{"dev", 1, released.Add(-time.Minute), ""},        // backlog read before the release
		{"dev", 1, released, ""},                          // the last one read under it
		{"dev", 1, released.Add(time.Second), "released"}, // read after it
		{"dev", 1, time.Time{}, "released"},               // no time to tell by
		{"dev", 2, time.Now(), "edge edge-a's"},           // the new owner's generation, sent by the old
		{"dev", 7, time.Now(), "not one of the device's"},
		{"dev", 0, time.Now(), "no owner generation"},
		{"rel", 3, time.Time{}, ""}, // releasing: still the owner's until released
		{"gone", 1, time.Now(), "no owner"},
	} {
		got := f.accept(c.device, c.gen, c.at)
		if (c.want == "") != (got == "") || (c.want != "" && !strings.Contains(got, c.want)) {
			t.Errorf("%s generation %d at %v: %q, want %q", c.device, c.gen, c.at, got, c.want)
		}
	}
	if g := f.Generation("dev"); g != 0 {
		t.Errorf("Generation of a device another edge owns = %d, want 0", g)
	}
	if g := f.Generation("rel"); g != 0 {
		t.Errorf("Generation of a releasing device = %d, want 0: only an active tenure is the edge's to read under", g)
	}
}

// Through the sink: a fenced record is quarantined and the rest of the Emit
// is written; a minute batch loses only the rows of devices the edge does not
// own.
func TestSinkFencesAndQuarantines(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "own", "gone")
	setTenure(t, db, "own", 1, queries.EdgeLocal, queries.TenureActive, time.Time{})
	if _, err := db.Exec(`DELETE FROM ownership_tenure WHERE subject_id = 'gone'`); err != nil {
		t.Fatal(err)
	}
	sink := NewSink(db, nil)
	sink.UseFence(NewTenures(db, queries.EdgeLocal))
	minute := time.Unix(1_800_000_000, 0).UTC().Truncate(time.Minute)
	err := sink.Emit(context.Background(), nil,
		edgeproto.Observation{Kind: edgeproto.KindInterfacesSeen, Subject: "gone", OwnerGen: 1,
			Body: edgeproto.InterfacesSeen{Upserts: []edgeproto.Interface{{Name: "ether9", Type: "ether"}}}},
		edgeproto.Observation{Kind: edgeproto.KindInterfacesSeen, Subject: "own", OwnerGen: 1,
			Body: edgeproto.InterfacesSeen{Upserts: []edgeproto.Interface{{Name: "ether1", Type: "ether"}}}},
		edgeproto.Observation{Kind: edgeproto.KindDeviceMinutesSeen, Body: edgeproto.DeviceMinutesSeen{Rows: []edgeproto.DeviceMinute{
			{DeviceID: "own", Minute: minute, PolledSeconds: 60},
			{DeviceID: "gone", Minute: minute, PolledSeconds: 60},
		}}},
	)
	if err != nil {
		t.Fatalf("an Emit with fenced records failed: %v", err)
	}
	if got := tableRows(t, db, `SELECT id FROM interfaces ORDER BY id`); len(got) != 1 || got[0] != "own:ether1" {
		t.Fatalf("interfaces = %q, want only the owned device's", got)
	}
	if got := tableRows(t, db, `SELECT device_id FROM device_minutes`); len(got) != 1 || got[0] != "own" {
		t.Fatalf("device minutes = %q, want only the owned device's", got)
	}
	q, err := queries.ListQuarantined(db, 10)
	if err != nil || len(q) != 2 {
		t.Fatalf("quarantine = %+v (%v), want the fenced record and the fenced row", q, err)
	}
	byKind := map[string]queries.Quarantined{}
	for _, r := range q {
		byKind[r.Kind] = r
	}
	if r := byKind["interfaces.seen"]; r.DeviceID != "gone" || r.OwnerGen != 1 || !strings.Contains(r.Body, "ether9") || !strings.Contains(r.Reason, "no owner") {
		t.Errorf("quarantined record = %+v", r)
	}
	if r := byKind["device_minutes.seen"]; r.DeviceID != "gone" || !strings.Contains(r.Reason, "not owned") {
		t.Errorf("quarantined row = %+v", r)
	}
}

// A device added after the copy was read is the edge's at once: a miss reads
// the tenures again.
func TestFenceSeesANewDeviceAtOnce(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "old")
	setTenure(t, db, "old", 1, queries.EdgeLocal, queries.TenureActive, time.Time{})
	f := NewTenures(db, queries.EdgeLocal)
	if f.Generation("old") != 1 {
		t.Fatal("the existing device is not owned")
	}
	setTenure(t, db, "new", 1, queries.EdgeLocal, queries.TenureActive, time.Time{})
	if g := f.Generation("new"); g != 1 {
		t.Fatalf("a device added after the copy was read: generation %d, want 1 at once", g)
	}
}
