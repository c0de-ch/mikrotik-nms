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

// probeTold is a Publisher that keeps each notice and how many rows of table
// another connection could read when it came.
type probeTold struct {
	db      *sql.DB
	table   string
	notices []Notice
	stored  []int
}

func (p *probeTold) Publish(topic string, data any) {
	var n int
	_ = p.db.QueryRow(`SELECT COUNT(*) FROM ` + p.table).Scan(&n)
	p.notices = append(p.notices, Notice{Topic: topic, Data: data})
	p.stored = append(p.stored, n)
}

func pingTarget(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	if err := queries.CreatePingTarget(db, &queries.PingTarget{ID: id, Kind: "internet", Address: "198.51.100.1", Enabled: true}); err != nil {
		t.Fatal(err)
	}
}

func f64(v float64) *float64 { return &v }

// A probe is stored as one sample — where it was taken from as probe_from,
// an away client's sample with its away_since — recorded at the time of the
// insert, and the browsers are told the stored sample, its id included, once
// the write has committed.
func TestSinkStoresAProbeAndTellsTheSample(t *testing.T) {
	away := time.Date(2026, 1, 5, 9, 30, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		body edgeproto.ProbePing
		want queries.PingSample
	}{
		"from a device": {
			body: edgeproto.ProbePing{DeviceID: "rtr", Address: "198.51.100.1", Sent: 5, Received: 4, LossPct: 20,
				RTTMinMs: f64(1), RTTAvgMs: f64(2), RTTMaxMs: f64(3), JitterMs: f64(0.5)},
			want: queries.PingSample{DeviceID: "rtr", Address: "198.51.100.1", Sent: 5, Received: 4, LossPct: 20,
				RTTMinMs: f64(1), RTTAvgMs: f64(2), RTTMaxMs: f64(3), JitterMs: f64(0.5), ProbeFrom: queries.ProbeFromDevice},
		},
		"from the host, not run": {
			body: edgeproto.ProbePing{FromHost: true, Address: "198.51.100.1", Error: "not permitted"},
			want: queries.PingSample{Address: "198.51.100.1", Error: "not permitted", ProbeFrom: queries.ProbeFromHost},
		},
		"an away client": {
			body: edgeproto.ProbePing{FromHost: true, Address: "192.0.2.101", Error: "client is not on the network", AwaySince: away},
			want: queries.PingSample{Address: "192.0.2.101", Error: "client is not on the network", ProbeFrom: queries.ProbeFromHost,
				AwaySince: &away},
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := dbtest.Open(t)
			pingTarget(t, db, "isp")
			l := &probeTold{db: db, table: "ping_samples"}
			before := time.Now().UTC().Add(-time.Second)
			err := NewSink(db, l).Emit(context.Background(), nil, edgeproto.Observation{
				Kind: edgeproto.KindProbePing, Subject: "isp", ObservedAt: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), Body: c.body,
			})
			if err != nil {
				t.Fatal(err)
			}
			stored, err := queries.GetPingSamples(db, "isp", before, time.Now().UTC().Add(time.Second), 10)
			if err != nil || len(stored) != 1 {
				t.Fatalf("samples = %+v, %v; want one, recorded at the insert", stored, err)
			}
			s := stored[0]
			w := c.want
			w.ID, w.TargetID, w.RecordedAt = s.ID, "isp", s.RecordedAt
			if !sameSample(s, w) {
				t.Fatalf("stored = %+v, want %+v", s, w)
			}
			if len(l.notices) != 1 || l.notices[0].Topic != "connectivity.sample" || l.stored[0] != 1 {
				t.Fatalf("published = %+v with %v stored, want one on connectivity.sample after the commit", l.notices, l.stored)
			}
			if told, ok := l.notices[0].Data.(*queries.PingSample); !ok || told.ID != s.ID || told.ID == 0 || !sameSample(*told, s) {
				t.Fatalf("told = %#v, want the stored sample with its id", l.notices[0].Data)
			}
		})
	}
}

func sameSample(a, b queries.PingSample) bool {
	ms := func(x, y *float64) bool { return (x == nil) == (y == nil) && (x == nil || *x == *y) }
	at := func(x, y *time.Time) bool { return (x == nil) == (y == nil) && (x == nil || x.Equal(*y)) }
	return a.ID == b.ID && a.TargetID == b.TargetID && a.DeviceID == b.DeviceID && a.Address == b.Address &&
		a.Sent == b.Sent && a.Received == b.Received && a.LossPct == b.LossPct && ms(a.RTTMinMs, b.RTTMinMs) &&
		ms(a.RTTAvgMs, b.RTTAvgMs) && ms(a.RTTMaxMs, b.RTTMaxMs) && ms(a.JitterMs, b.JitterMs) && a.Error == b.Error &&
		a.ProbeFrom == b.ProbeFrom && a.RecordedAt.Equal(b.RecordedAt) && at(a.AwaySince, b.AwaySince)
}

// A probe or traceroute of a target that is gone cannot be stored: the emit
// fails, nothing is stored and nobody is told.
func TestSinkRefusesAProbeOfATargetThatIsGone(t *testing.T) {
	for name, o := range map[string]edgeproto.Observation{
		"probe":      {Kind: edgeproto.KindProbePing, Subject: "gone", Body: edgeproto.ProbePing{Error: "no probing device configured"}},
		"traceroute": {Kind: edgeproto.KindTracerouteRun, Subject: "gone", Body: edgeproto.TracerouteRun{Error: "timeout"}},
	} {
		db := dbtest.Open(t)
		l := &probeTold{db: db, table: "ping_samples"}
		if err := NewSink(db, l).Emit(context.Background(), nil, o); err == nil {
			t.Errorf("%s: no error for a target that does not exist", name)
		}
		for _, table := range []string{"ping_samples", "traceroute_runs"} {
			if got := tableRows(t, db, `SELECT target_id FROM `+table); len(got) != 0 {
				t.Errorf("%s: %s = %q", name, table, got)
			}
		}
		if len(l.notices) != 0 {
			t.Errorf("%s: published = %+v", name, l.notices)
		}
	}
}

// A watched client's signal is stored at the time of the registration read
// it came from, and nobody is told.
func TestSinkStoresASignalAtTheTimeOfItsRead(t *testing.T) {
	db := dbtest.Open(t)
	l := &probeTold{db: db, table: "client_signal_samples"}
	read := time.Date(2026, 1, 5, 12, 0, 31, 0, time.FixedZone("CET", 3600))
	dbm := -61
	err := NewSink(db, l).Emit(context.Background(), nil, edgeproto.Observation{
		Kind: edgeproto.KindProbeSignal, Subject: "02:00:5E:10:00:01", ObservedAt: read,
		Body: edgeproto.ProbeSignal{AP: "wifi1", SSID: "lab", Band: "5ghz-ax", SignalDBm: &dbm, TxRate: "866Mbps", RxRate: "780Mbps"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The bounds in UTC, as the API passes them: the column compares as text.
	got, err := queries.GetClientSignalSamples(db, "02:00:5E:10:00:01", read.UTC().Add(-time.Hour), read.UTC().Add(time.Hour), 10)
	if err != nil || len(got) != 1 {
		t.Fatalf("samples = %+v, %v; want one", got, err)
	}
	s := got[0]
	if s.APName != "wifi1" || s.SSID != "lab" || s.Band != "5ghz-ax" || s.SignalDBm == nil || *s.SignalDBm != -61 ||
		s.TxRate != "866Mbps" || s.RxRate != "780Mbps" || !s.RecordedAt.Equal(read) {
		t.Fatalf("stored = %+v, want the reading at %v", s, read)
	}
	if len(l.notices) != 0 {
		t.Fatalf("published = %+v, want nothing", l.notices)
	}
}

// A traceroute is stored with its hop table — where it was traced from as
// probe_from — and the browsers are told the stored run once it committed.
func TestSinkStoresATracerouteAndTellsTheRun(t *testing.T) {
	db := dbtest.Open(t)
	pingTarget(t, db, "isp")
	l := &probeTold{db: db, table: "traceroute_runs"}
	hops := []edgeproto.TracerouteHop{{Hop: 1, Address: "192.0.2.254", Sent: 1, LastMs: f64(1.2)}, {Hop: 2, LossPct: 100, Sent: 1, Status: "timeout"}}
	err := NewSink(db, l).Emit(context.Background(), nil, edgeproto.Observation{
		Kind: edgeproto.KindTracerouteRun, Subject: "isp", ObservedAt: time.Now(),
		Body: edgeproto.TracerouteRun{DeviceID: "rtr", Address: "198.51.100.1", Hops: hops},
	})
	if err != nil {
		t.Fatal(err)
	}
	runs, err := queries.GetTracerouteRuns(db, "isp", 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, %v; want one", runs, err)
	}
	r := runs[0]
	if r.ProbeFrom != queries.ProbeFromDevice || r.DeviceID != "rtr" || r.Address != "198.51.100.1" || r.Error != "" ||
		len(r.Hops) != 2 || r.Hops[0].Address != "192.0.2.254" || r.Hops[1].Status != "timeout" {
		t.Fatalf("stored = %+v", r)
	}
	if len(l.notices) != 1 || l.notices[0].Topic != "connectivity.traceroute" || l.stored[0] != 1 {
		t.Fatalf("published = %+v with %v stored, want one on connectivity.traceroute after the commit", l.notices, l.stored)
	}
	if told, ok := l.notices[0].Data.(*queries.TracerouteRun); !ok || told.ID != r.ID || told.ID == 0 || told.DeviceID != "rtr" {
		t.Fatalf("told = %#v, want the stored run with its id", l.notices[0].Data)
	}

	// From the host, and failed: no hops, an empty table stored.
	err = NewSink(db, l).Emit(context.Background(), nil, edgeproto.Observation{
		Kind: edgeproto.KindTracerouteRun, Subject: "isp", Body: edgeproto.TracerouteRun{FromHost: true, Address: "198.51.100.1", Error: "no route"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := tableRows(t, db, `SELECT probe_from, COALESCE(device_id, 'NULL'), hops, error FROM traceroute_runs ORDER BY id`); !slices.Equal(got,
		[]string{`device|rtr|[{"hop":1,"address":"192.0.2.254","loss_pct":0,"sent":1,"last_ms":1.2,"avg_ms":null,"best_ms":null,"worst_ms":null,"status":""},{"hop":2,"address":"","loss_pct":100,"sent":1,"last_ms":null,"avg_ms":null,"best_ms":null,"worst_ms":null,"status":"timeout"}]|`,
			`host|NULL|[]|no route`}) {
		t.Fatalf("rows = %q", got)
	}
}

// Each kind needs its subject and its body.
func TestApplyConnectivityRefusesAWrongObservation(t *testing.T) {
	db := dbtest.Open(t)
	for name, o := range map[string]edgeproto.Observation{
		"probe without a target":      {Kind: edgeproto.KindProbePing, Body: edgeproto.ProbePing{}},
		"probe, other body":           {Kind: edgeproto.KindProbePing, Subject: "isp", Body: edgeproto.ProbeSignal{}},
		"probe, a pointer":            {Kind: edgeproto.KindProbePing, Subject: "isp", Body: &edgeproto.ProbePing{}},
		"signal without a client":     {Kind: edgeproto.KindProbeSignal, Body: edgeproto.ProbeSignal{}},
		"signal, other body":          {Kind: edgeproto.KindProbeSignal, Subject: "02:00:5E:10:00:01", Body: edgeproto.ProbePing{}},
		"traceroute without a target": {Kind: edgeproto.KindTracerouteRun, Body: edgeproto.TracerouteRun{}},
		"traceroute, other body":      {Kind: edgeproto.KindTracerouteRun, Subject: "isp", Body: edgeproto.ProbePing{}},
	} {
		if notices, err := Apply(db, o); err == nil || len(notices) != 0 {
			t.Errorf("%s: notices %v, err %v; want an error and nothing to tell", name, notices, err)
		}
	}
}
