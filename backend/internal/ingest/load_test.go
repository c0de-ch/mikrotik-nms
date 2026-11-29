package ingest

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

func loadSeen(deviceID string, l edgeproto.DeviceLoadSeen) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindDeviceLoadSeen, Subject: deviceID,
		ObservedAt: time.Unix(1_767_614_400, 0), Body: l}
}

// staleDevice adds the device "sw" as the liveness check and an earlier
// sample left it: not responding, with a load of its own and memory_total.
func staleDevice(t *testing.T, db *sql.DB, total any) {
	t.Helper()
	addDevices(t, db, "sw")
	if _, err := db.Exec(`UPDATE devices SET status = 'unknown', last_error = 'no answer', cpu_load = 99,
		memory_used = 7, memory_total = ?, uptime = '5d', updated_at = '2000-01-01 00:00:00' WHERE id = 'sw'`, total); err != nil {
		t.Fatal(err)
	}
}

// loadRow is the load on each device row, with status and last_error, which a
// sample leaves alone, and whether updated_at is of now.
func loadRow(t *testing.T, db *sql.DB) []string {
	t.Helper()
	return tableRows(t, db, `SELECT cpu_load, memory_used, memory_total, uptime, status, last_seen, last_error,
		updated_at >= datetime('now', '-1 minute') FROM devices ORDER BY id`)
}

// A sample lands on the device row — the memory in use worked out from the
// row's total, never below 0, and only with the sample's free memory and a
// total above 0; the uptime when it has one — and the browsers are told the
// same: memory_pct only when the memory was stored, uptime only when carried.
func TestApplyDeviceLoadSeenStoresAndTellsTheSample(t *testing.T) {
	full := edgeproto.DeviceLoadSeen{CPULoad: 12, FreeMemory: 20 << 20, HasFreeMemory: true, Uptime: "1h2m3s"}
	told := func(extra map[string]any) map[string]any {
		m := map[string]any{"device_id": "sw", "status": "online", "cpu_load": 12}
		maps.Copy(m, extra)
		return m
	}
	with := func(f func(*edgeproto.DeviceLoadSeen)) edgeproto.DeviceLoadSeen {
		l := full
		f(&l)
		return l
	}
	for name, c := range map[string]struct {
		total any // memory_total on the row
		body  edgeproto.DeviceLoadSeen
		row   string
		told  map[string]any
	}{
		"everything": {total: 64 << 20, body: full,
			row:  "12|46137344|67108864|1h2m3s|unknown||no answer|1",
			told: told(map[string]any{"memory_pct": 68, "uptime": "1h2m3s"})},
		"more free than the total": {total: 16 << 20, body: full,
			row:  "12|0|16777216|1h2m3s|unknown||no answer|1",
			told: told(map[string]any{"memory_pct": 0, "uptime": "1h2m3s"})},
		"no free memory": {total: 64 << 20,
			body: with(func(l *edgeproto.DeviceLoadSeen) { l.HasFreeMemory = false }),
			row:  "12|7|67108864|1h2m3s|unknown||no answer|1",
			told: told(map[string]any{"uptime": "1h2m3s"})},
		"no total yet": {total: nil, body: full,
			row:  "12|7||1h2m3s|unknown||no answer|1",
			told: told(map[string]any{"uptime": "1h2m3s"})},
		"a total of 0": {total: 0, body: full,
			row:  "12|7|0|1h2m3s|unknown||no answer|1",
			told: told(map[string]any{"uptime": "1h2m3s"})},
		"no uptime": {total: 64 << 20,
			body: with(func(l *edgeproto.DeviceLoadSeen) { l.Uptime = "" }),
			row:  "12|46137344|67108864|5d|unknown||no answer|1",
			told: told(map[string]any{"memory_pct": 68})},
	} {
		t.Run(name, func(t *testing.T) {
			db := dbtest.Open(t)
			staleDevice(t, db, c.total)
			notices, err := Apply(db, loadSeen("sw", c.body))
			if err != nil {
				t.Fatal(err)
			}
			if got := loadRow(t, db); !slices.Equal(got, []string{c.row}) {
				t.Errorf("device row = %q, want %q", got, c.row)
			}
			if len(notices) != 1 || notices[0].Topic != "device.health" {
				t.Fatalf("notices = %+v, want one on device.health", notices)
			}
			if data, ok := notices[0].Data.(map[string]any); !ok || !maps.Equal(data, c.told) {
				t.Errorf("payload = %#v, want %#v", notices[0].Data, c.told)
			}
		})
	}
}

// A device that is gone is neither stored nor told of; what is not a load
// sample, or names no device, is refused.
func TestApplyDeviceLoadSeenWithoutADevice(t *testing.T) {
	db := dbtest.Open(t)
	staleDevice(t, db, 64<<20)
	before := loadRow(t, db)
	if notices, err := Apply(db, loadSeen("gone", edgeproto.DeviceLoadSeen{CPULoad: 1})); err != nil || len(notices) != 0 {
		t.Errorf("a deleted device: notices %+v, err %v; want neither", notices, err)
	}
	for name, o := range map[string]edgeproto.Observation{
		"no device":    loadSeen("", edgeproto.DeviceLoadSeen{CPULoad: 1}),
		"a pointer":    {Kind: edgeproto.KindDeviceLoadSeen, Subject: "sw", Body: &edgeproto.DeviceLoadSeen{CPULoad: 1}},
		"another body": {Kind: edgeproto.KindDeviceLoadSeen, Subject: "sw", Body: edgeproto.BridgePresenceSeen{}},
	} {
		if notices, err := Apply(db, o); err == nil || len(notices) != 0 {
			t.Errorf("%s: notices %+v, err %v; want an error and no notice", name, notices, err)
		}
	}
	if got := loadRow(t, db); !slices.Equal(got, before) {
		t.Errorf("device row = %q, want it as before: %q", got, before)
	}
}

// heard is a Publisher that keeps each notice's payload and the cpu_load
// another connection reads from the row when it comes.
type heard struct {
	t     *testing.T
	db    *sql.DB
	got   []any
	atCPU []int
}

func (h *heard) Publish(topic string, data any) {
	if topic != "device.health" {
		h.t.Errorf("published on %q", topic)
	}
	var cpu int
	if err := h.db.QueryRow(`SELECT cpu_load FROM devices WHERE id = 'sw'`).Scan(&cpu); err != nil {
		h.t.Error(err)
	}
	h.got = append(h.got, data)
	h.atCPU = append(h.atCPU, cpu)
}

// Through the sink a sample is told once it is stored, and one whose Emit
// fails is neither stored nor told.
func TestSinkTellsADeviceLoadOnceItIsStored(t *testing.T) {
	db := dbtest.Open(t)
	staleDevice(t, db, 64<<20)
	pub := &heard{t: t, db: db}
	sink := NewSink(db, pub)
	before := loadRow(t, db)
	err := sink.Emit(context.Background(), nil, loadSeen("sw", edgeproto.DeviceLoadSeen{CPULoad: 5}), broken)
	if err == nil {
		t.Fatal("Emit with a broken observation succeeded")
	}
	if got := loadRow(t, db); !slices.Equal(got, before) || len(pub.got) != 0 {
		t.Errorf("after a failed Emit: row %q, told %v; want neither", got, pub.got)
	}
	if err := sink.Emit(context.Background(), nil, loadSeen("sw", edgeproto.DeviceLoadSeen{CPULoad: 5})); err != nil {
		t.Fatal(err)
	}
	if len(pub.got) != 1 || pub.atCPU[0] != 5 {
		t.Errorf("told %v, with cpu_load %v readable then; want one notice once the row holds 5", pub.got, pub.atCPU)
	}
}

// The apply function writes before it reads: with another writer in the way,
// its Emit waits for it rather than failing at once with SQLITE_BUSY.
func TestTheDeviceLoadApplyWaitsForAnotherWriter(t *testing.T) {
	db := dbtest.Open(t)
	staleDevice(t, db, 64<<20)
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
	go func() {
		done <- NewSink(db, nil).Emit(ctx, nil, loadSeen("sw", edgeproto.DeviceLoadSeen{CPULoad: 5}))
	}()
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
	if got := loadRow(t, db); len(got) != 1 || !strings.HasPrefix(got[0], "5|") {
		t.Errorf("device row = %q, want the sample's cpu_load", got)
	}
}
