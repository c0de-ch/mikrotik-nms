package ingest

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// speedTold is a Publisher that keeps each notice and how many speed samples
// another connection could read when it came.
type speedTold struct {
	db      *sql.DB
	notices []Notice
	stored  []int
}

func (p *speedTold) Publish(topic string, data any) {
	var n int
	_ = p.db.QueryRow(`SELECT COUNT(*) FROM speed_samples`).Scan(&n)
	p.notices = append(p.notices, Notice{Topic: topic, Data: data})
	p.stored = append(p.stored, n)
}

// A run is stored as one sample, recorded at the time it was observed, and
// the browsers are told the stored sample — its id included — once the write
// has committed.
func TestSinkStoresASpeedTestRunAndTellsTheSample(t *testing.T) {
	db := dbtest.Open(t)
	if err := queries.CreateSpeedTest(db, &queries.SpeedTest{ID: "st", DeviceID: "gone-long-ago", URL: "http://192.0.2.1/x", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	l := &speedTold{db: db}
	sink := NewSink(db, l)
	at := time.Date(2026, 1, 5, 12, 0, 0, 0, time.FixedZone("CET", 3600))
	mbps := 93.5
	err := sink.Emit(context.Background(), nil, edgeproto.Observation{
		Kind: edgeproto.KindSpeedTestRun, Subject: "st", ObservedAt: at,
		Body: edgeproto.SpeedTestRun{DeviceID: "gone-long-ago", Mbps: &mbps, Bytes: 1 << 20, DurationMs: 8000},
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := queries.GetSpeedSamples(db, "st", at.UTC().Add(-time.Hour), at.UTC().Add(time.Hour), 10)
	if err != nil || len(stored) != 1 {
		t.Fatalf("samples = %+v, %v; want one", stored, err)
	}
	s := stored[0]
	if s.DeviceID != "gone-long-ago" || s.Mbps == nil || *s.Mbps != mbps || s.Bytes != 1<<20 || s.DurationMs != 8000 ||
		s.Error != "" || !s.RecordedAt.Equal(at) {
		t.Fatalf("stored = %+v", s)
	}
	if len(l.notices) != 1 || l.notices[0].Topic != "connectivity.speed" || l.stored[0] != 1 {
		t.Fatalf("published = %+v with %v stored, want one on connectivity.speed after the commit", l.notices, l.stored)
	}
	told, ok := l.notices[0].Data.(*queries.SpeedSample)
	if !ok || told.ID != s.ID || told.ID == 0 || told.TestID != "st" || !told.RecordedAt.Equal(at) ||
		told.RecordedAt.Location() != time.UTC {
		t.Fatalf("told = %#v, want the stored sample with its id, in UTC", l.notices[0].Data)
	}
}

// A run of a test that is gone cannot be stored: the emit fails, nothing is
// stored and nobody is told.
func TestSinkRefusesASpeedTestRunOfATestThatIsGone(t *testing.T) {
	db := dbtest.Open(t)
	l := &speedTold{db: db}
	err := NewSink(db, l).Emit(context.Background(), nil, edgeproto.Observation{
		Kind: edgeproto.KindSpeedTestRun, Subject: "no-such-test", ObservedAt: time.Now(),
		Body: edgeproto.SpeedTestRun{DeviceID: "d", Error: "device no longer exists"},
	})
	if err == nil {
		t.Fatal("no error for a sample of a test that does not exist")
	}
	if got := tableRows(t, db, `SELECT test_id FROM speed_samples`); !slices.Equal(got, []string(nil)) {
		t.Fatalf("stored = %q", got)
	}
	if len(l.notices) != 0 {
		t.Fatalf("published = %+v", l.notices)
	}
}

// A run needs its test and its body.
func TestApplySpeedTestRunRefusesAWrongObservation(t *testing.T) {
	db := dbtest.Open(t)
	for name, o := range map[string]edgeproto.Observation{
		"no test":    {Kind: edgeproto.KindSpeedTestRun, Body: edgeproto.SpeedTestRun{}},
		"other body": {Kind: edgeproto.KindSpeedTestRun, Subject: "st", Body: edgeproto.DeviceLoadSeen{}},
	} {
		if notices, err := Apply(db, o); err == nil || len(notices) != 0 {
			t.Errorf("%s: notices %v, err %v; want an error and nothing to tell", name, notices, err)
		}
	}
}
