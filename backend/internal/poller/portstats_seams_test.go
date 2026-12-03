package poller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/ingest"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// testPortStats is a collector on the monolith's seams over db (nil: no
// devices, and nothing is stored) publishing on hub (nil: nowhere), with no
// device link (set c.exec) and the schedule the collector had before the
// seams by default: Tier 0 at the cycle's base interval, Tier 4a every
// ethernetInterval, nothing while paused (UseCadence replaces it). Config
// judges on the collector's clock, so a test that sets c.now moves both.
func testPortStats(db *sql.DB, hub *ws.Hub) *PortStatsCollector {
	c := NewPortStatsCollector(Seams{}, nil, nil)
	if db == nil {
		c.config = noDevices{}
		var pub ingest.Publisher
		if hub != nil {
			pub = hub
		}
		c.sink = liveOnly{ingest.NewSink(nil, pub)}
		return c
	}
	s := monolithSeams(db, nil, hub, cycleCadence{c: c}, func() time.Time { return c.now() })
	c.config, c.sink = s.Config, s.Sink
	return c
}

// UseCadence schedules c's tiers by cs (on c's database and clock), as the
// manager's CadenceSource did before the seams.
func (c *PortStatsCollector) UseCadence(cs CadenceSource) {
	dc := c.config.(*dbConfig)
	c.config = &dbConfig{db: dc.db, cadence: cs, now: dc.now}
}

// cycleCadence is the schedule testPortStats starts with.
type cycleCadence struct{ c *PortStatsCollector }

func (k cycleCadence) Interval(_ queries.Device, tier devclass.Tier, _ time.Time) time.Duration {
	switch tier {
	case devclass.TierCounters:
		k.c.mu.Lock()
		defer k.c.mu.Unlock()
		return k.c.interval
	case devclass.TierEthernet:
		return ethernetInterval
	}
	return 0
}

func (k cycleCadence) Paused(dev queries.Device, now time.Time) bool { return dev.PollingPaused(now) }

// liveOnly is the monolith's sink without a database: Live publishes, Emit
// stores nothing.
type liveOnly struct{ *ingest.Sink }

func (liveOnly) Emit(context.Context, edgeproto.StateTx, ...edgeproto.Observation) error { return nil }

// noDevices is a ConfigSource without devices or settings.
type noDevices struct{}

func (noDevices) Devices() ([]edgeproto.DeviceSpec, error)       { return nil, nil }
func (noDevices) Setting(string) string                          { return "" }
func (noDevices) LookupSetting(string) (string, bool)            { return "", false }
func (noDevices) SpeedTests() ([]edgeproto.SpeedTestSpec, error) { return nil, nil }
func (noDevices) Probes() ([]edgeproto.ProbeSpec, error)         { return nil, nil }

// FlushMinutes writes the device-minutes before through, as a flush of the
// collector does: MinuteRows over the managed devices, emitted through the
// monolith's sink.
func (r *LoadRecorder) FlushMinutes(through time.Time, coverage []DeviceMinuteCoverage) {
	rows := r.MinuteRows(through, coverage, func() ([]string, bool) {
		devices, err := queries.ListDevices(r.db)
		if err != nil {
			return nil, false
		}
		ids := make([]string, 0, len(devices))
		for _, d := range devices {
			ids = append(ids, d.ID)
		}
		return ids, true
	})
	if len(rows) > 0 {
		if err := applyNow(r.db, nil, false, false, edgeproto.Observation{Kind: edgeproto.KindDeviceMinutesSeen,
			Body: edgeproto.DeviceMinutesSeen{Rows: rows}}); err != nil {
			log.Printf("poller load: write %d device-minutes: %v", len(rows), err)
		}
	}
}

// db is the database c's Config reads.
func (c *PortStatsCollector) db() *sql.DB { return c.config.(*dbConfig).db }

// portRowsBefore is takeMinutesBefore as port_stats_1m stores the rows.
func (c *PortStatsCollector) portRowsBefore(boundary time.Time) []queries.PortStatRow {
	var rows []queries.PortStatRow
	for _, m := range c.takeMinutesBefore(boundary) {
		rows = append(rows, ingest.PortStatRow(m))
	}
	return rows
}

// The collector's inventory report is remembered only once it was stored: a
// failed Emit sends the whole change again with the next read, and a stored
// one is not sent again while nothing changes.
func TestPortStatsInventoryAdvancesOnlyAfterEmit(t *testing.T) {
	run := switchRunner("1000")
	c, clock := newTestPortStats(t, run)
	rec := &emitRecorder{err: errors.New("database is locked")}
	c.sink = rec
	const iv = 15 * time.Second
	inventory := func() []edgeproto.InterfacesSeen {
		var out []edgeproto.InterfacesSeen
		for _, obs := range rec.emits {
			for _, o := range obs {
				if o.Kind == edgeproto.KindInterfacesSeen {
					if o.Subject != "sw" {
						t.Errorf("inventory of %q", o.Subject)
					}
					out = append(out, o.Body.(edgeproto.InterfacesSeen))
				}
			}
		}
		return out
	}

	c.cycle(context.Background(), iv)
	clock.set(at(12, 0, 20))
	rec.err = nil
	c.cycle(context.Background(), iv)
	clock.set(at(12, 0, 35))
	c.cycle(context.Background(), iv)
	got := inventory()
	if len(got) != 2 {
		t.Fatalf("inventory reports = %d, want 2: the failed one and its retry, then nothing", len(got))
	}
	for i, s := range got {
		if len(s.Upserts) != 3 || !slices.Equal(s.Keep, []string{"ether1", "ether2", "bridge"}) {
			t.Errorf("report %d = %+v, want every interface upserted and kept", i, s)
		}
	}
	if u := got[1].Upserts[1]; u != (edgeproto.Interface{Name: "ether2", Type: "ether", MAC: "02:00:00:00:00:02",
		MTU: 1500, Comment: "spare"}) {
		t.Errorf("ether2 = %+v", u)
	}
}

// A flush emits its port rows and its device-minutes in one Emit — the
// hourly rollup that follows reads both — and the rollup is triggered after
// it, whether the Emit succeeded or not; the port snapshot goes to the Sink
// live.
func TestPortStatsFlushIsOneEmit(t *testing.T) {
	run := switchRunner("1000")
	c, clock := newTestPortStats(t, run)
	r := NewLoadRecorder(c.db())
	r.started = at(12, 0, 0)
	c.UseDeviceMinutes(r)
	rec := &snapshotRecorder{}
	c.sink = rec
	var order []string
	c.UseRollup(nil, func(time.Time) { order = append(order, fmt.Sprintf("rollup after %d emits", len(rec.emits))) }, nil)
	const iv = 15 * time.Second

	rx := int64(1000)
	for ts := at(12, 0, 5); !ts.After(at(12, 2, 5)); ts = ts.Add(iv) {
		clock.set(ts)
		run.byCmd["/interface/print"] = switchRunner(strconv.FormatInt(rx, 10)).byCmd["/interface/print"]
		rx += 15_000
		c.cycle(context.Background(), iv)
	}
	var flushes [][]edgeproto.Kind
	for _, obs := range rec.emits {
		var kinds []edgeproto.Kind
		for _, o := range obs {
			kinds = append(kinds, o.Kind)
		}
		if kinds[0] != edgeproto.KindInterfacesSeen {
			flushes = append(flushes, kinds)
		}
	}
	if len(flushes) == 0 {
		t.Fatal("no flush emitted anything")
	}
	for _, kinds := range flushes {
		if !slices.Equal(kinds, []edgeproto.Kind{edgeproto.KindPortMinutesSeen, edgeproto.KindDeviceMinutesSeen}) {
			t.Errorf("a flush emitted %v, want the port minutes and the device-minutes together", kinds)
		}
	}
	if len(order) == 0 || order[len(order)-1] != fmt.Sprintf("rollup after %d emits", len(rec.emits)) {
		t.Errorf("rollup triggers %q: the last must follow the last Emit (%d)", order, len(rec.emits))
	}
	if rec.live == 0 {
		t.Error("no port snapshot went to the Sink live")
	}
}

// snapshotRecorder is an emitRecorder that also counts live observations.
type snapshotRecorder struct {
	emitRecorder
	live int
}

func (s *snapshotRecorder) Live(o edgeproto.Observation) {
	if o.Kind == edgeproto.KindPortsSnapshot {
		s.live++
	}
}
