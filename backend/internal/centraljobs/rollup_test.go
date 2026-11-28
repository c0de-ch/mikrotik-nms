package centraljobs

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
)

func rollupDB(t *testing.T, from, to time.Time) *sql.DB {
	t.Helper()
	db := dbtest.Open(t)
	if err := queries.CreateDevice(db, &queries.Device{ID: "d1", Identity: "d1", Address: "192.0.2.1", Username: "u", PasswordEnc: "p", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	var rows []queries.PortStatRow
	var mins []queries.DeviceMinute
	for m := from; m.Before(to); m = m.Add(time.Minute) {
		rows = append(rows, queries.PortStatRow{DeviceID: "d1", InterfaceName: "ether1", Bucket: m, RxBytes: 100, Samples: 1})
		mins = append(mins, queries.DeviceMinute{DeviceID: "d1", Bucket: m, PolledS: 60})
	}
	if err := queries.InsertPortStats1m(db, rows); err != nil {
		t.Fatal(err)
	}
	if err := queries.UpsertDeviceMinutes(db, mins); err != nil {
		t.Fatal(err)
	}
	return db
}

func rolledHours(t *testing.T, db *sql.DB) []time.Time {
	t.Helper()
	rows, err := queries.GetPortStatsSeries(db, queries.PortStats1h, "d1", "ether1", t0.Add(-48*time.Hour), t0.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var out []time.Time
	for _, r := range rows {
		out = append(out, r.Bucket)
	}
	return out
}

// Without a flushing collector (polling off) an hour is rolled
// rollupFinalLag after it ended, not before; the device hours with it.
func TestPortRollupOnTheClock(t *testing.T) {
	db := rollupDB(t, t0, t0.Add(3*time.Hour))
	r := NewPortRollup(db)
	r.UseFinal(func() time.Time { return time.Time{} }) // a collector that never flushes
	ctx := context.Background()
	if err := r.CatchUp(ctx, t0.Add(10*time.Minute)); err != nil || !r.RolledThrough().Equal(t0) {
		t.Fatalf("catch-up: %v, rolled through %v", err, r.RolledThrough())
	}
	if err := r.Roll(ctx, t0.Add(time.Hour+rollupFinalLag-time.Second)); err != nil || len(rolledHours(t, db)) != 0 {
		t.Fatalf("rolled before the lag: %v %v", err, rolledHours(t, db))
	}
	if err := r.Roll(ctx, t0.Add(time.Hour+rollupFinalLag)); err != nil {
		t.Fatal(err)
	}
	if got := rolledHours(t, db); len(got) != 1 || !got[0].Equal(t0) || !r.RolledThrough().Equal(t0.Add(time.Hour)) {
		t.Fatalf("hours = %v, rolled through %v", got, r.RolledThrough())
	}
	if hours, err := queries.ListDeviceHours(db, "d1", t0, t0.Add(time.Hour)); err != nil || len(hours) != 1 || hours[0].CoveredS != 3600 {
		t.Fatalf("device hours = %+v (%v)", hours, err)
	}
	// A process frozen for two hours rolls both, not just the last.
	if err := r.Roll(ctx, t0.Add(3*time.Hour+rollupFinalLag)); err != nil {
		t.Fatal(err)
	}
	if got := rolledHours(t, db); len(got) != 3 {
		t.Fatalf("after the stall: %v", got)
	}
}

// With a flushing collector its watermark decides, whatever the clock says.
func TestPortRollupFollowsTheFlush(t *testing.T) {
	db := rollupDB(t, t0, t0.Add(2*time.Hour))
	r := NewPortRollup(db)
	flushed := t0.Add(59 * time.Minute)
	r.UseFinal(func() time.Time { return flushed })
	ctx := context.Background()
	_ = r.CatchUp(ctx, t0)
	if err := r.Roll(ctx, t0.Add(5*time.Hour)); err != nil || len(rolledHours(t, db)) != 0 {
		t.Fatalf("rolled an hour the flush had not crossed: %v", rolledHours(t, db))
	}
	flushed = t0.Add(time.Hour)
	if err := r.Roll(ctx, t0.Add(time.Hour)); err != nil || len(rolledHours(t, db)) != 1 {
		t.Fatalf("the crossing flush: %v, hours %v", err, rolledHours(t, db))
	}
}
