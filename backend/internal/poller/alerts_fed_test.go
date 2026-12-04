package poller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/alerts"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/ingest"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// fedConfig is a central's: it reads no device and takes edge k1m's records.
func fedConfig() *config.Config {
	cfg := pollingOffConfig()
	cfg.FlowListen = nil
	cfg.EdgeTokens = map[string]string{"k1m": strings.Repeat("t", config.MinEdgeTokenLen)}
	return cfg
}

// The alert rules are judged where what they read is kept current: where
// the devices are read — every rule, with the notifications —, and on a
// central that edges feed — the rules whose inputs are in the stream, and
// nothing is sent from there. A copy of a database that nothing feeds
// judges none: its rows are as old as the copy.
func TestWhichInstanceJudgesTheAlertRules(t *testing.T) {
	now := time.Now()

	polling := NewManager(pollerTestDB(t), routeros.NewPool(), ws.NewHub(), &config.Config{Pollers: config.PollersLocal,
		HealthInterval: 30 * time.Second, TopologyInterval: time.Minute, NetworkHealthInterval: time.Minute, RetentionInterval: time.Hour})
	st := polling.AlertStatus(now)
	if !st.Running || !st.Judging || !st.Notifies || !slices.Equal(st.Rules, alerts.RuleNames()) {
		t.Errorf("an instance that polls: %+v; want every rule judged and notified from here", st)
	}

	copied := NewManager(pollerTestDB(t), routeros.NewPool(), ws.NewHub(), func() *config.Config {
		cfg := pollingOffConfig()
		cfg.FlowListen = nil
		return cfg
	}())
	if st := copied.AlertStatus(now); st.Running || st.Judging || st.Notifies || len(st.Rules) != 0 {
		t.Errorf("a copy that nothing feeds: %+v; want no engine", st)
	}

	fed := NewManager(pollerTestDB(t), routeros.NewPool(), ws.NewHub(), fedConfig())
	st = fed.AlertStatus(now)
	if !st.Running || st.Notifies {
		t.Errorf("a fed central: %+v; want an engine that sends nothing", st)
	}
	if st.Judging || st.Waiting != "no edge has sent anything yet" {
		t.Errorf("a fed central nothing has arrived at: judging %v, waiting %q; want it to wait for the first record", st.Judging, st.Waiting)
	}
	var want []string
	for _, name := range alerts.RuleNames() {
		if !slices.Contains(alerts.EdgeOnlyRules(), name) {
			want = append(want, name)
		}
	}
	if !slices.Equal(st.Rules, want) || len(want) == len(alerts.RuleNames()) {
		t.Errorf("a fed central judges %q, want %q", st.Rules, want)
	}
}

// A central that its edge feeds opens and resolves alerts from what
// arrives — and leaves them as they are while the edge's records are not
// current: rows that are no longer refreshed say neither that a device is
// down nor that it is back.
func TestAFedCentralJudgesWhatItsEdgeSends(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "r", Identity: "r", Address: "192.0.2.12", Status: "online"})
	if _, err := queries.InsertNotificationChannel(db, &queries.NotificationChannel{Name: "ops", Kind: "webhook",
		Target: "http://127.0.0.1:9/hook", MinSeverity: alerts.SeverityInfo, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	m := NewManager(db, routeros.NewPool(), ws.NewHub(), fedConfig())
	sink := ingest.NewSink(db, nil)
	stream := ingest.Stream{Edge: "k1m", Epoch: "epoch-1"}
	seq := int64(0)
	arrives := func(readAt time.Time) {
		t.Helper()
		rec, err := edgeproto.Encode(loadSeen("r", readAt))
		if err != nil {
			t.Fatal(err)
		}
		seq++
		if _, err := sink.Receive(context.Background(), stream, seq-1, []ingest.Sequenced{{Seq: seq, Record: rec}}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	setStatus := func(status string) {
		t.Helper()
		if _, err := db.Exec(`UPDATE devices SET status = ? WHERE id = 'r'`, status); err != nil {
			t.Fatal(err)
		}
	}
	open := func() []queries.Alert {
		t.Helper()
		list, err := queries.ListOpenAlerts(db)
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	tick := func() {
		t.Helper()
		if err := m.alerts.Tick(); err != nil {
			t.Fatal(err)
		}
	}

	// Nothing has arrived: a device the copied database calls offline is
	// not judged.
	setStatus("offline")
	tick()
	if got := open(); len(got) != 0 {
		t.Fatalf("before anything arrived %d alerts were opened", len(got))
	}

	// The edge's records are current: the device is down, says the alert.
	arrives(time.Now())
	if st := m.AlertStatus(time.Now()); !st.Judging {
		t.Fatalf("with a record read just now the engine waits: %q", st.Waiting)
	}
	tick()
	got := open()
	if len(got) != 1 || got[0].Rule != alerts.RuleDeviceUnreachable || got[0].DeviceID != "r" {
		t.Fatalf("open alerts = %+v, want device_unreachable for r", got)
	}
	// Nothing is sent from a central: the instance that reads the devices
	// notifies.
	if got[0].LastNotifiedAt != nil {
		t.Errorf("the fed central notified at %v", got[0].LastNotifiedAt)
	}

	// The edge falls silent. What the device's row says meanwhile is not
	// believed: the alert stays.
	if _, err := db.Exec(`UPDATE edge_streams SET observed_through = ?`, time.Now().Add(-10*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	setStatus("online")
	tick()
	if got := open(); len(got) != 1 {
		t.Fatalf("while the edge's records are 10 min old the alert was resolved: %+v", got)
	}
	if st := m.AlertStatus(time.Now()); st.Judging || !strings.HasPrefix(st.Waiting, "the records of edge k1m end ") {
		t.Errorf("status while the edge is silent: judging %v, waiting %q", st.Judging, st.Waiting)
	}

	// A backlog arrives — read long ago, applied now: still the past.
	arrives(time.Now().Add(-5 * time.Minute))
	tick()
	if got := open(); len(got) != 1 {
		t.Fatalf("while a backlog is caught up the alert was resolved: %+v", got)
	}

	// The records are current again: the device answers, the alert resolves.
	arrives(time.Now())
	tick()
	if got := open(); len(got) != 0 {
		t.Errorf("with current records and the device online the alert stays open: %+v", got)
	}
}
