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

// How recent a stream's records are is noted with the batch that brought
// them, never moves back, and is unknown — the zero time — for a stream no
// record has said it of (one the release before opened).
func TestStreamObservedThrough(t *testing.T) {
	db := dbtest.Open(t)
	at := time.Unix(1_767_700_000, 0).UTC()
	if _, err := OpenStream(db, "k1m", "e1", at); err != nil {
		t.Fatal(err)
	}
	observed := func() time.Time {
		t.Helper()
		streams, err := ListEdgeStreams(db)
		if err != nil || len(streams) != 1 {
			t.Fatalf("streams = %+v (%v)", streams, err)
		}
		return streams[0].ObservedThrough
	}
	if got := observed(); !got.IsZero() {
		t.Fatalf("a stream nothing was said of is observed through %v, want the zero time", got)
	}
	// The zero time says nothing.
	if err := SetStreamObserved(db, "k1m", "e1", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got := observed(); !got.IsZero() {
		t.Fatalf("the zero time was stored as %v", got)
	}
	var unsaid bool
	if err := db.QueryRow(`SELECT observed_through IS NULL FROM edge_streams WHERE edge_id = 'k1m' AND epoch = 'e1'`).Scan(&unsaid); err != nil || !unsaid {
		t.Fatalf("after the zero time the column is set (NULL: %v, %v); want it left unsaid", unsaid, err)
	}
	if err := SetStreamObserved(db, "k1m", "e1", at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := observed(); !got.Equal(at.Add(time.Minute)) {
		t.Fatalf("observed through %v, want %v", got, at.Add(time.Minute))
	}
	// A record read earlier takes nothing away.
	if err := SetStreamObserved(db, "k1m", "e1", at); err != nil {
		t.Fatal(err)
	}
	if got := observed(); !got.Equal(at.Add(time.Minute)) {
		t.Errorf("an earlier record moved it back to %v", got)
	}
	// A later one moves it on.
	if err := SetStreamObserved(db, "k1m", "e1", at.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := observed(); !got.Equal(at.Add(2 * time.Minute)) {
		t.Fatalf("a later record left it at %v, want %v", got, at.Add(2*time.Minute))
	}
	if err := SetStreamObserved(db, "k1m", "e1", at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Another stream's is its own.
	if err := SetStreamObserved(db, "k1m", "e2", at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := observed(); !got.Equal(at.Add(2 * time.Minute)) {
		t.Errorf("another epoch's records moved it to %v", got)
	}
}

// A copy of an edge's database is as recent as the newest record its outbox
// kept — and never more recent than the clock that adopts it.
func TestAdoptedCopyIsAsRecentAsItsOutbox(t *testing.T) {
	kept := time.Unix(1_767_700_000, 0).UTC()
	for name, tc := range map[string]struct {
		adoptedAt time.Time
		want      time.Time
	}{
		"adopted ten minutes after the copy": {kept.Add(10 * time.Minute), kept},
		"the edge's clock runs ahead":        {kept.Add(-time.Minute), kept.Add(-time.Minute)},
	} {
		db := dbtest.Open(t)
		if _, err := EnsureOutbox(db, "k1m", func() string { return "epoch-1" }); err != nil {
			t.Fatal(err)
		}
		if err := AppendOutbox(db, [][]byte{[]byte("r")}, kept.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := AppendOutbox(db, [][]byte{[]byte("r")}, kept); err != nil {
			t.Fatal(err)
		}
		stream, adopted, err := AdoptCopiedOutbox(db, tc.adoptedAt)
		if err != nil || !adopted {
			t.Fatalf("%s: adopted %v, %v", name, adopted, err)
		}
		streams, err := ListEdgeStreams(db)
		if err != nil || len(streams) != 1 {
			t.Fatalf("%s: streams = %+v (%v)", name, streams, err)
		}
		if got := streams[0].ObservedThrough; !got.Equal(tc.want) || !stream.ObservedThrough.Equal(tc.want) {
			t.Errorf("%s: observed through %v (returned %v), want %v", name, got, stream.ObservedThrough, tc.want)
		}
	}
	// An outbox whose records were all trimmed says nothing of how recent
	// the copy is.
	db := dbtest.Open(t)
	if _, err := EnsureOutbox(db, "k1m", func() string { return "epoch-1" }); err != nil {
		t.Fatal(err)
	}
	if _, adopted, err := AdoptCopiedOutbox(db, kept); err != nil || !adopted {
		t.Fatalf("an empty outbox: adopted %v, %v", adopted, err)
	}
	if streams, _ := ListEdgeStreams(db); len(streams) != 1 || !streams[0].ObservedThrough.IsZero() {
		t.Errorf("an empty outbox: streams = %+v, want one observed through nothing", streams)
	}
}
