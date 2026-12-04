package poller

import (
	"context"
	"database/sql"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/ingest"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// runNowDB is a database with a device, a ping target and a speed test, and
// — like an instance that keeps for central — an outbox.
func runNowDB(t *testing.T) *sql.DB {
	t.Helper()
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "r", Identity: "r", Address: "192.0.2.12", Status: "online"})
	if err := queries.CreatePingTarget(db, &queries.PingTarget{ID: "isp", Kind: "internet", Address: "198.51.100.1", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := queries.CreateSpeedTest(db, &queries.SpeedTest{ID: "dl", DeviceID: "r", URL: "http://198.51.100.1/x", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := queries.EnsureOutbox(db, "k1m", func() string { return "epoch-1" }); err != nil {
		t.Fatal(err)
	}
	return db
}

var (
	keeping    = &config.Config{EdgeOutbox: config.EdgeOutboxOn, EdgeID: "k1m"}
	notKeeping = &config.Config{}
)

func f(v float64) *float64 { return &v }

// heard collects what a hub publishes on topic.
func heard(hub *ws.Hub, topic string) *[]any {
	var got []any
	hub.Listen(topic, func(data any) { got = append(got, data) })
	return &got
}

// replayed applies the edge's outbox to a copy of its tables as central
// does, and returns central's database.
func replayed(t *testing.T, edge *sql.DB) *sql.DB {
	t.Helper()
	central := runNowDB(t)
	if _, err := central.Exec(`DELETE FROM edge_outbox_meta`); err != nil {
		t.Fatal(err)
	}
	rows, err := queries.OutboxBatch(edge, 0, 100, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	var batch []ingest.Sequenced
	for _, r := range rows {
		rec, err := ingest.UnpackRecord(r.Record)
		if err != nil {
			t.Fatal(err)
		}
		batch = append(batch, ingest.Sequenced{Seq: r.Seq, Record: rec})
	}
	if _, err := ingest.NewSink(central, nil).Receive(context.Background(), ingest.Stream{Edge: "k1m", Epoch: "epoch-1"}, 0, batch, time.Now()); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, central, `SELECT COUNT(*) FROM ingest_quarantine`); n != 0 {
		t.Fatalf("central set %d of the records aside", n)
	}
	return central
}

// A probe the API runs now is stored as a scheduled one is: its sample is
// in the database, the browsers are told of it once, and — where the
// instance keeps for central — its record is in the outbox, from which
// central stores the same sample.
func TestARunNowPingIsKeptForCentral(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	since := at.Add(-3 * time.Hour)
	for name, sample := range map[string]*queries.PingSample{
		"a burst from the host": {TargetID: "isp", Address: "198.51.100.1", ProbeFrom: queries.ProbeFromHost,
			Sent: 5, Received: 4, LossPct: 20, RTTMinMs: f(1.5), RTTAvgMs: f(2.25), RTTMaxMs: f(4), JitterMs: f(0.5)},
		"a burst from a device": {TargetID: "isp", DeviceID: "r", Address: "198.51.100.1", ProbeFrom: queries.ProbeFromDevice,
			Sent: 3, Received: 3, RTTMinMs: f(9), RTTAvgMs: f(10), RTTMaxMs: f(11), JitterMs: f(1)},
		"a probe that could not run": {TargetID: "isp", DeviceID: "r", Address: "bad address", ProbeFrom: queries.ProbeFromDevice,
			Error: "invalid value for argument address"},
		"a client that is away": {TargetID: "isp", Address: "192.0.2.77", ProbeFrom: queries.ProbeFromHost,
			Error: ClientAwayError, AwaySince: &since},
	} {
		db := runNowDB(t)
		hub := ws.NewHub()
		go hub.Run()
		told := heard(hub, "connectivity.sample")

		stored, err := StorePingSample(db, hub, keeping, sample, at)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if stored.ID == 0 || stored.RecordedAt.IsZero() {
			t.Errorf("%s: the stored sample has id %d and time %v", name, stored.ID, stored.RecordedAt)
		}
		rows, err := queries.GetPingSamples(db, "isp", at.Add(-time.Hour), at.Add(time.Hour), 10)
		if err != nil || len(rows) != 1 {
			t.Fatalf("%s: %d samples in the database (%v), want 1", name, len(rows), err)
		}
		want := *sample
		want.ID, want.RecordedAt = rows[0].ID, rows[0].RecordedAt
		if !reflect.DeepEqual(rows[0], want) {
			t.Errorf("%s: stored\n  %+v\nwant\n  %+v", name, rows[0], want)
		}
		if len(*told) != 1 || (*told)[0] != any(stored) {
			t.Errorf("%s: the browsers were told %d times, want once and of the stored sample", name, len(*told))
		}
		if kept := keptKinds(t, db); !slices.Equal(kept, []string{"probe.ping isp"}) {
			t.Fatalf("%s: the outbox holds %q, want the one probe", name, kept)
		}

		// Central stores the same sample from the record.
		there, err := queries.GetPingSamples(replayed(t, db), "isp", at.Add(-time.Hour), at.Add(time.Hour), 10)
		if err != nil || len(there) != 1 {
			t.Fatalf("%s: central holds %d samples (%v), want 1", name, len(there), err)
		}
		// Central stamps it with when it was taken.
		want.ID, want.RecordedAt = there[0].ID, at
		if !reflect.DeepEqual(there[0], want) {
			t.Errorf("%s: central stored\n  %+v\nwant\n  %+v", name, there[0], want)
		}
	}
}

// An instance that keeps no outbox stores the sample and keeps nothing.
func TestARunNowPingWithoutAnOutbox(t *testing.T) {
	db := runNowDB(t)
	sample := &queries.PingSample{TargetID: "isp", Address: "198.51.100.1", ProbeFrom: queries.ProbeFromHost, Sent: 5, Received: 5}
	if _, err := StorePingSample(db, nil, notKeeping, sample, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := StorePingSample(db, nil, nil, sample, time.Now()); err != nil { // no config at all
		t.Fatal(err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM ping_samples`); n != 2 {
		t.Errorf("%d samples stored, want 2", n)
	}
	if kept := keptKinds(t, db); len(kept) != 0 {
		t.Errorf("an instance that keeps no outbox kept %q", kept)
	}
}

// A sample that cannot be stored — its target is gone — is an error, and
// nothing of it stays: no row, no record for central.
func TestARunNowPingThatCannotBeStored(t *testing.T) {
	db := runNowDB(t)
	sample := &queries.PingSample{TargetID: "deleted", Address: "198.51.100.1", ProbeFrom: queries.ProbeFromHost, Sent: 5}
	if _, err := StorePingSample(db, nil, keeping, sample, time.Now()); err == nil {
		t.Fatal("a sample of a target that is gone was stored")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM ping_samples`); n != 0 {
		t.Errorf("%d samples stored", n)
	}
	if kept := keptKinds(t, db); len(kept) != 0 {
		t.Errorf("the outbox holds %q for a sample that was not stored", kept)
	}
}

// A traceroute and a speed test the API runs now go the same way.
func TestARunNowTracerouteAndSpeedTestAreKeptForCentral(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	db := runNowDB(t)
	hub := ws.NewHub()
	go hub.Run()
	traces, speeds := heard(hub, "connectivity.traceroute"), heard(hub, "connectivity.speed")

	run := &queries.TracerouteRun{TargetID: "isp", Address: "198.51.100.1", ProbeFrom: queries.ProbeFromDevice, DeviceID: "r",
		Hops: []edgeproto.TracerouteHop{{Hop: 1, Address: "192.0.2.1", LossPct: 0, Sent: 3, AvgMs: f(1.2)}, {Hop: 2, Address: "198.51.100.1", Sent: 3, AvgMs: f(8)}}}
	storedRun, err := StoreTracerouteRun(db, hub, keeping, run, at)
	if err != nil {
		t.Fatal(err)
	}
	failed := &queries.TracerouteRun{TargetID: "isp", Address: "198.51.100.1", ProbeFrom: queries.ProbeFromHost, Error: "no route to host"}
	if _, err := StoreTracerouteRun(db, hub, keeping, failed, at); err != nil {
		t.Fatal(err)
	}
	sample := &queries.SpeedSample{TestID: "dl", DeviceID: "r", Mbps: f(93.4), Bytes: 104857600, DurationMs: 8980}
	storedSample, err := StoreSpeedSample(db, hub, keeping, sample, at)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StoreSpeedSample(db, hub, keeping, &queries.SpeedSample{TestID: "dl", DeviceID: "r", Error: "fetch: timeout"}, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	if storedRun.ID == 0 || storedSample.ID == 0 || !storedSample.RecordedAt.Equal(at) {
		t.Errorf("stored run id %d, sample id %d at %v; want ids, and the sample at %v", storedRun.ID, storedSample.ID, storedSample.RecordedAt, at)
	}
	if len(*traces) != 2 || len(*speeds) != 2 {
		t.Errorf("the browsers were told of %d traceroutes and %d speed samples, want 2 and 2", len(*traces), len(*speeds))
	}
	if kept := keptKinds(t, db); !slices.Equal(kept, []string{"traceroute.run isp", "traceroute.run isp", "speed_test.run dl", "speed_test.run dl"}) {
		t.Fatalf("the outbox holds %q", kept)
	}

	central := replayed(t, db)
	for _, c := range []struct {
		name string
		db   *sql.DB
	}{{"here", db}, {"on central", central}} {
		runs, err := queries.GetTracerouteRuns(c.db, "isp", 10)
		if err != nil || len(runs) != 2 {
			t.Fatalf("%s: %d traceroutes (%v), want 2", c.name, len(runs), err)
		}
		slices.SortFunc(runs, func(a, b queries.TracerouteRun) int { return int(a.ID - b.ID) })
		if got := runs[0]; got.ProbeFrom != queries.ProbeFromDevice || got.DeviceID != "r" || got.Address != "198.51.100.1" ||
			got.Error != "" || !reflect.DeepEqual(got.Hops, run.Hops) {
			t.Errorf("%s: the traceroute is %+v, want the device's with its two hops", c.name, got)
		}
		if got := runs[1]; got.ProbeFrom != queries.ProbeFromHost || got.DeviceID != "" || got.Error != "no route to host" || len(got.Hops) != 0 {
			t.Errorf("%s: the failed traceroute is %+v", c.name, got)
		}
		samples, err := queries.GetSpeedSamples(c.db, "dl", at.Add(-time.Hour), at.Add(time.Hour), 10)
		if err != nil || len(samples) != 2 {
			t.Fatalf("%s: %d speed samples (%v), want 2", c.name, len(samples), err)
		}
		slices.SortFunc(samples, func(a, b queries.SpeedSample) int { return a.RecordedAt.Compare(b.RecordedAt) })
		if got := samples[0]; got.DeviceID != "r" || got.Mbps == nil || *got.Mbps != 93.4 || got.Bytes != 104857600 ||
			got.DurationMs != 8980 || got.Error != "" || !got.RecordedAt.Equal(at) {
			t.Errorf("%s: the speed sample is %+v", c.name, got)
		}
		if got := samples[1]; got.Mbps != nil || got.Error != "fetch: timeout" {
			t.Errorf("%s: the failed speed sample is %+v", c.name, got)
		}
	}
}

// Under ingest semantics v2 a record the database refuses is set aside
// instead of failing its Emit: the API is still told that nothing was
// stored, so it does not answer with a sample that does not exist.
func TestARunNowPingThatIsSetAside(t *testing.T) {
	db := runNowDB(t)
	v2 := &config.Config{IngestSemantics: config.IngestV2, EdgeOutbox: config.EdgeOutboxOn, EdgeID: "k1m"}
	sample := &queries.PingSample{TargetID: "deleted", Address: "198.51.100.1", ProbeFrom: queries.ProbeFromHost, Sent: 5}
	stored, err := StorePingSample(db, nil, v2, sample, time.Now())
	if err == nil || stored != nil {
		t.Fatalf("a sample that was set aside was returned as stored: %+v, %v", stored, err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM ping_samples`); n != 0 {
		t.Errorf("%d samples stored", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM ingest_quarantine`); n != 1 {
		t.Errorf("%d records set aside, want the one", n)
	}
	// And one that is stored under v2 carries the time it was taken.
	at := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)
	ok := &queries.PingSample{TargetID: "isp", Address: "198.51.100.1", ProbeFrom: queries.ProbeFromHost, Sent: 5, Received: 5}
	stored, err = StorePingSample(db, nil, v2, ok, at)
	if err != nil || !stored.RecordedAt.Equal(at) {
		t.Fatalf("under v2: %+v, %v; want it stored at %v", stored, err, at)
	}
}
