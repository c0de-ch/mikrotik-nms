package centraljobs

import (
	"context"
	"database/sql"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
)

// flowDB is a database with one exporter and a flow minute at the start of
// every hour in hoursBack before end (1 = the hour before end).
func flowDB(t *testing.T, end time.Time, hoursBack ...int) (*sql.DB, int64) {
	t.Helper()
	db := dbtest.Open(t)
	id, err := queries.CreateFlowExporter(db, &queries.FlowExporter{Name: "rtr", Address: "192.0.2.1", Kind: "routeros", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	var rows []queries.FlowRow
	var meta []queries.FlowMeta
	for _, h := range hoursBack {
		b := end.Add(-time.Duration(h) * time.Hour)
		rows = append(rows, queries.FlowRow{ExporterID: id, Bucket: b, InIf: 1, OutIf: 2,
			Src: netip.MustParseAddr("192.0.2.10"), Dst: netip.MustParseAddr("198.51.100.1"), Proto: 6, Port: 443, Bytes: 100, Packets: 1, Flows: 1})
		meta = append(meta, queries.FlowMeta{ExporterID: id, Bucket: b, Datagrams: 1, Records: 1, Bytes: 100})
	}
	if err := queries.InsertFlows1m(db, rows, meta); err != nil {
		t.Fatal(err)
	}
	return db, id
}

// flowRollup is the rollup of db with 100 conversations an hour and flow_1m
// kept for keep.
func flowRollup(db *sql.DB, keep time.Duration) *FlowRollup {
	return NewFlowRollup(db, func() int { return 100 }, func() time.Duration { return keep })
}

// rolledFlowHours lists the hours in flow_1h, as hours before end.
func rolledFlowHours(t *testing.T, db *sql.DB, end time.Time) []int {
	t.Helper()
	rows, err := db.Query(`SELECT bucket FROM flow_1h_meta ORDER BY bucket DESC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var b int64
		if err := rows.Scan(&b); err != nil {
			t.Fatal(err)
		}
		out = append(out, int(end.Sub(time.Unix(b, 0))/time.Hour))
	}
	return out
}

var flowEnd = time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)

// A re-roll never reaches further back than three hours — nor than what
// flow_1m still holds whole: an hour partly swept must not be overwritten
// with what is left of it.
func TestFlowRollupLookBack(t *testing.T) {
	db, _ := flowDB(t, flowEnd, 1, 2, 3, 4, 5)
	r := flowRollup(db, 3*24*time.Hour)
	if err := r.reroll(flowEnd, 5); err != nil {
		t.Fatal(err)
	}
	if got := rolledFlowHours(t, db, flowEnd); !slices.Equal(got, []int{1, 2, 3}) {
		t.Errorf("asked for 5 hours, rolled %v back, want 1..3 (the look-back)", got)
	}
	if !r.RolledThrough().Equal(flowEnd) {
		t.Errorf("rolled through %v, want %v", r.RolledThrough(), flowEnd)
	}

	// flow_1m kept for three hours only: the newest two are whole.
	db, _ = flowDB(t, flowEnd, 1, 2, 3, 4, 5)
	if err := flowRollup(db, 3*time.Hour).reroll(flowEnd, 5); err != nil {
		t.Fatal(err)
	}
	if got := rolledFlowHours(t, db, flowEnd); !slices.Equal(got, []int{1, 2}) {
		t.Errorf("with 3 h of minutes kept, rolled %v back, want 1..2", got)
	}
}

// The catch-up at a start: the last three hours again, and every older hour
// that has minutes and no hourly row — a downtime longer than three hours —
// as far back as flow_1m is kept.
func TestFlowRollupCatchUp(t *testing.T) {
	// Minutes 1, 2, 7 and 30 hours back; the process restarts 10 minutes
	// into the hour.
	db, id := flowDB(t, flowEnd, 1, 2, 7, 30)
	r := flowRollup(db, 24*time.Hour)
	if err := r.CatchUp(context.Background(), flowEnd.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Not the hour 30 back: beyond the 24 h the minutes are kept for (less
	// one), it may be partly swept.
	if got := rolledFlowHours(t, db, flowEnd); !slices.Equal(got, []int{1, 2, 7}) {
		t.Errorf("caught up %v hours back, want 1, 2 and the unrolled 7", got)
	}
	if !r.RolledThrough().Equal(flowEnd) {
		t.Errorf("rolled through %v after the catch-up, want %v", r.RolledThrough(), flowEnd)
	}
	if left, err := queries.UnrolledFlowHours(db, flowEnd.Add(-23*time.Hour), flowEnd); err != nil || len(left) != 0 {
		t.Errorf("still unrolled within retention: %v (err %v)", left, err)
	}
	// The hourly row holds the minute.
	got, err := queries.AggregateFlows(db, queries.Flows1h, id, []uint32{1, 2}, flowEnd.Add(-7*time.Hour), flowEnd.Add(-6*time.Hour), 0)
	if err != nil || len(got) == 0 {
		t.Errorf("the hour 7 back is not in flow_1h: %v (err %v)", got, err)
	}
}

// On the clock (no collector flushes on this instance) an hour is rolled
// five minutes after it ended, not before, and once.
func TestFlowRollupOnTheClock(t *testing.T) {
	db, _ := flowDB(t, flowEnd, 1, 2, 3)
	r := flowRollup(db, 3*24*time.Hour)
	ctx := context.Background()
	if err := r.Roll(ctx, flowEnd.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Four minutes into the hour the minutes are final through 11:59 —
	// the hour before end is not complete yet, the two before it are.
	if got := rolledFlowHours(t, db, flowEnd); !slices.Equal(got, []int{2, 3}) {
		t.Errorf("at +4 min rolled %v back, want 2 and 3 (the hour before is not final)", got)
	}
	if err := r.Roll(ctx, flowEnd.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := rolledFlowHours(t, db, flowEnd); !slices.Equal(got, []int{1, 2, 3}) {
		t.Errorf("at +5 min rolled %v back, want 1..3", got)
	}
	if !r.RolledThrough().Equal(flowEnd) {
		t.Errorf("rolled through %v, want %v", r.RolledThrough(), flowEnd)
	}
	// Nothing more until the next hour is final: a row removed meanwhile
	// stays removed.
	if _, err := db.Exec(`DELETE FROM flow_1h_meta`); err != nil {
		t.Fatal(err)
	}
	if err := r.Roll(ctx, flowEnd.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := rolledFlowHours(t, db, flowEnd); len(got) != 0 {
		t.Errorf("rolled %v again within the same hour", got)
	}
}

// With a collector on this instance, its FlushedThrough says how far the
// minutes are final: an hour is rolled when the flush crosses it, whatever
// the clock says.
func TestFlowRollupFollowsTheCollector(t *testing.T) {
	db, _ := flowDB(t, flowEnd, 1, 2, 3)
	r := flowRollup(db, 3*24*time.Hour)
	flushed := flowEnd.Add(-time.Minute)
	r.UseFinal(func() time.Time { return flushed })
	ctx := context.Background()
	// The clock is well past the hour, the collector's flush is not.
	if err := r.Roll(ctx, flowEnd.Add(20*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := rolledFlowHours(t, db, flowEnd); !slices.Equal(got, []int{2, 3}) {
		t.Errorf("flushed through 11:59: rolled %v back, want 2 and 3", got)
	}
	flushed = flowEnd
	if err := r.Roll(ctx, flowEnd.Add(20*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := rolledFlowHours(t, db, flowEnd); !slices.Equal(got, []int{1, 2, 3}) {
		t.Errorf("flushed through 12:00: rolled %v back, want 1..3", got)
	}
	job := r.Job(true)
	if job.Name != JobFlowRollup || !job.Driven || job.Begin == nil {
		t.Errorf("the job is %+v, want flow-rollup, driven, with the catch-up as its Begin", job)
	}
}
