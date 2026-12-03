package queries

import (
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
)

// A stream starts at 0, its applied point only ever grows, and the streams
// of other edges and epochs are their own.
func TestEdgeStreams(t *testing.T) {
	db := dbtest.Open(t)
	at := time.Unix(1_767_700_000, 0)
	if got, err := OpenStream(db, "k1m", "e1", at); err != nil || got != 0 {
		t.Fatalf("a new stream opens at %d (%v), want 0", got, err)
	}
	if err := SetStreamApplied(db, "k1m", "e1", 7, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := SetStreamApplied(db, "k1m", "e1", 3, at.Add(2*time.Minute)); err != nil { // never back
		t.Fatal(err)
	}
	if got, err := OpenStream(db, "k1m", "e1", at.Add(3*time.Minute)); err != nil || got != 7 {
		t.Fatalf("the stream reopens at %d (%v), want 7", got, err)
	}
	if got, _ := OpenStream(db, "k1m", "e2", at); got != 0 {
		t.Errorf("another epoch opens at %d, want 0", got)
	}
	if got, _ := OpenStream(db, "site2", "e1", at); got != 0 {
		t.Errorf("another edge opens at %d, want 0", got)
	}
	streams, err := ListEdgeStreams(db)
	if err != nil || len(streams) != 3 {
		t.Fatalf("streams = %+v (%v)", streams, err)
	}
	if s := streams[0]; s.EdgeID != "k1m" || s.Epoch != "e1" || s.AppliedSeq != 7 || !s.UpdatedAt.Equal(at.Add(time.Minute)) {
		t.Errorf("the first stream = %+v, want k1m/e1 at 7, updated when it moved", s)
	}
}

// A database copied from an edge carries the edge's outbox. Central turns it
// into the point the stream continues from — the last number the outbox gave
// out, whether or not the rows were trimmed — and empties it: the outbox is
// not central's to send.
func TestAdoptCopiedOutbox(t *testing.T) {
	at := time.Unix(1_767_700_000, 0)
	// No outbox: nothing to adopt.
	plain := dbtest.Open(t)
	if _, adopted, err := AdoptCopiedOutbox(plain, at); err != nil || adopted {
		t.Fatalf("a database without an outbox: adopted %v, %v", adopted, err)
	}

	db := dbtest.Open(t)
	if _, err := EnsureOutbox(db, "k1m", func() string { return "epoch-1" }); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if err := AppendOutbox(db, [][]byte{[]byte("r")}, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := AckOutbox(db, 2); err != nil {
		t.Fatal(err)
	}
	// The first three were trimmed on the edge before the copy was taken.
	if _, err := db.Exec(`DELETE FROM edge_outbox WHERE seq <= 3`); err != nil {
		t.Fatal(err)
	}
	stream, adopted, err := AdoptCopiedOutbox(db, at)
	if err != nil || !adopted || stream.EdgeID != "k1m" || stream.Epoch != "epoch-1" || stream.AppliedSeq != 5 {
		t.Fatalf("adopted %v: %+v (%v); want edge k1m, epoch-1, applied up to 5", adopted, stream, err)
	}
	if got, err := OpenStream(db, "k1m", "epoch-1", at); err != nil || got != 5 {
		t.Fatalf("the stream continues from %d (%v), want 5", got, err)
	}
	if rows, _ := OutboxBatch(db, 0, 100, 1<<20); len(rows) != 0 {
		t.Errorf("the adopted outbox still holds %d records", len(rows))
	}
	if _, ok, _ := GetOutboxMeta(db); ok {
		t.Error("the adopted database still has an outbox of its own")
	}
	// Once adopted there is nothing more to adopt, and the point stays.
	if _, again, err := AdoptCopiedOutbox(db, at); err != nil || again {
		t.Errorf("adopting again: %v, %v", again, err)
	}
	if got, _ := OpenStream(db, "k1m", "epoch-1", at); got != 5 {
		t.Errorf("the point moved to %d", got)
	}
}

// A database with no device and no stream of the edge holds nothing the
// edge's records could be stored against; a device, or the edge's stream,
// ends that — another edge's stream does not.
func TestHoldsNothingFor(t *testing.T) {
	at := time.Unix(1_767_700_000, 0)
	holds := func(db DBTX, edge string) bool {
		t.Helper()
		nothing, err := HoldsNothingFor(db, edge)
		if err != nil {
			t.Fatal(err)
		}
		return !nothing
	}
	db := dbtest.Open(t)
	if holds(db, "k1m") {
		t.Fatal("a new database holds something for k1m")
	}
	if _, err := OpenStream(db, "site2", "e1", at); err != nil {
		t.Fatal(err)
	}
	if holds(db, "k1m") {
		t.Error("site2's stream counts for k1m")
	}
	if !holds(db, "site2") {
		t.Error("site2's stream does not count for site2")
	}
	other := dbtest.Open(t)
	if _, err := other.Exec(`INSERT INTO devices (id, address) VALUES ('d1', '192.0.2.1')`); err != nil {
		t.Fatal(err)
	}
	if !holds(other, "k1m") {
		t.Error("a database with a device holds nothing for k1m")
	}
}
