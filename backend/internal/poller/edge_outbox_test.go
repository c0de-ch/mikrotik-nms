package poller

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/ingest"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// keptKinds is the kind and subject of every record in the outbox, in order.
func keptKinds(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := queries.OutboxBatch(db, 0, 10000, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		rec, err := ingest.UnpackRecord(r.Record)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(rec.Kind)+" "+rec.Subject)
	}
	return out
}

func loadSeen(deviceID string, at time.Time) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindDeviceLoadSeen, Subject: deviceID, ObservedAt: at,
		Body: edgeproto.DeviceLoadSeen{CPULoad: 7, FreeMemory: 100, HasFreeMemory: true, Uptime: "1d"}}
}

// With MIKROTIK_NMS_EDGE_OUTBOX=on the manager's sink keeps what the loops
// report for central — under the edge's name, whether or not the ownership
// fence wraps the sink — and with it off nothing is kept and no outbox made.
func TestManagerKeepsWhatItsLoopsReport(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	for name, change := range map[string]func(*config.Config){
		"off": func(c *config.Config) {},
		"on":  func(c *config.Config) { c.EdgeOutbox, c.EdgeID = config.EdgeOutboxOn, "k1m" },
		"on, with tenure": func(c *config.Config) {
			c.EdgeOutbox, c.EdgeID, c.Tenure = config.EdgeOutboxOn, "k1m", config.TenureEnforce
		},
	} {
		db := pollerTestDB(t)
		mustCreateDevice(t, db, &queries.Device{ID: "r", Identity: "r", Address: "192.0.2.12", Status: "online"})
		cfg := pollingOffConfig()
		cfg.FlowListen = nil
		change(cfg)
		m := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg)
		if err := m.seams.Sink.Emit(context.Background(), nil, loadSeen("r", at)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		meta, ok, err := queries.GetOutboxMeta(db)
		if err != nil {
			t.Fatal(err)
		}
		kept := keptKinds(t, db)
		if name == "off" {
			if ok || len(kept) != 0 {
				t.Errorf("outbox off: meta %+v (%v), kept %q; want no outbox", meta, ok, kept)
			}
			continue
		}
		if !ok || meta.EdgeID != "k1m" || len(meta.Epoch) != 32 {
			t.Errorf("%s: outbox meta %+v (%v), want edge k1m with an epoch", name, meta, ok)
		}
		if !slices.Equal(kept, []string{"device_load.seen r"}) {
			t.Errorf("%s: kept %q, want the one record emitted", name, kept)
		}
		// A restart keeps the epoch: the stream goes on.
		again := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg)
		if next, _, _ := queries.GetOutboxMeta(db); next.Epoch != meta.Epoch {
			t.Errorf("%s: a second start made the epoch %q out of %q", name, next.Epoch, meta.Epoch)
		}
		_ = again
	}
}

// A start numbers the outbox from the clock on: what is kept after it has a
// number above every number a start before it could have given out — also
// when the database was put back to an earlier state in between.
func TestAStartNumbersTheOutboxFromTheClock(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "r", Identity: "r", Address: "192.0.2.12", Status: "online"})
	cfg := pollingOffConfig()
	cfg.FlowListen, cfg.EdgeOutbox, cfg.EdgeID = nil, config.EdgeOutboxOn, "k1m"
	lastSeq := func() int64 {
		t.Helper()
		rows, err := queries.OutboxBatch(db, 0, 10000, 1<<30)
		if err != nil || len(rows) == 0 {
			t.Fatalf("outbox: %d rows, %v", len(rows), err)
		}
		return rows[len(rows)-1].Seq
	}

	before := time.Now().UnixMicro()
	m := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg)
	if err := m.seams.Sink.Emit(context.Background(), nil, loadSeen("r", at)); err != nil {
		t.Fatal(err)
	}
	first := lastSeq()
	if first <= before || first > time.Now().UnixMicro()+1 {
		t.Fatalf("the first record after a start is numbered %d, want just above the clock in microseconds (%d)", first, before)
	}

	// The database is put back to before that record, and the NMS started
	// again: the next record is not numbered as the lost one was.
	if _, err := db.Exec(`DELETE FROM edge_outbox`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE sqlite_sequence SET seq = 0 WHERE name = 'edge_outbox'`); err != nil {
		t.Fatal(err)
	}
	m = NewManager(db, routeros.NewPool(), ws.NewHub(), cfg)
	if err := m.seams.Sink.Emit(context.Background(), nil, loadSeen("r", at)); err != nil {
		t.Fatal(err)
	}
	if again := lastSeq(); again <= first {
		t.Errorf("after the database was put back and the NMS restarted, a record is numbered %d — not above %d, which central may hold", again, first)
	}
}

// What an admin's firmware action reads is reported outside the loops; with
// the outbox on central learns of it all the same.
func TestFirmwareRereadIsKeptForCentral(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "r", Identity: "r", Address: "192.0.2.12", Status: "online"})
	pkg := &routeros.FirmwareInfo{Channel: "stable", InstalledVersion: "7.16.2"}

	NewFirmwareChecker(db, nil).UseConfig(&config.Config{}).RecordDevice("r", pkg, nil)
	if kept := keptKinds(t, db); len(kept) != 0 {
		t.Fatalf("outbox off: kept %q", kept)
	}
	NewFirmwareChecker(db, nil).UseConfig(nil).RecordDevice("r", pkg, nil)
	if kept := keptKinds(t, db); len(kept) != 0 {
		t.Fatalf("no config: kept %q", kept)
	}
	NewFirmwareChecker(db, nil).UseConfig(&config.Config{EdgeOutbox: config.EdgeOutboxOn, EdgeID: "k1m"}).RecordDevice("r", pkg, nil)
	if kept := keptKinds(t, db); !slices.Equal(kept, []string{"firmware.seen r"}) {
		t.Fatalf("outbox on: kept %q, want the firmware read", kept)
	}
}

// The hourly retention pass trims the outbox: confirmed records after two
// days, any record after a week — whatever the flag says now.
func TestRetentionTrimsTheOutbox(t *testing.T) {
	db := pollerTestDB(t)
	cfg := pollingOffConfig()
	cfg.FlowListen = nil
	m := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg) // outbox off: a table left from before
	if _, err := queries.EnsureOutbox(db, "k1m", func() string { return "e" }); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	for _, age := range []time.Duration{8 * 24 * time.Hour, 3 * 24 * time.Hour, 3 * 24 * time.Hour, time.Hour, time.Hour} {
		if err := queries.AppendOutbox(db, [][]byte{[]byte("r")}, now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	if err := queries.AckOutbox(db, 2); err != nil { // the first two are confirmed
		t.Fatal(err)
	}
	if err := m.retentionPass(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	rows, err := queries.OutboxBatch(db, 0, 100, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	var left []int64
	for _, r := range rows {
		left = append(left, r.Seq)
	}
	// 1: confirmed, 8 d → gone. 2: confirmed, 3 d → gone. 3: unconfirmed,
	// 3 d → kept. 4, 5: an hour old → kept.
	if !slices.Equal(left, []int64{3, 4, 5}) {
		t.Errorf("after retention the outbox holds %v, want 3, 4 and 5", left)
	}
}
