package queries

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
)

func outboxSeqs(t *testing.T, db *sql.DB) []int64 {
	t.Helper()
	rows, err := OutboxBatch(db, 0, 1000, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	var out []int64
	for _, r := range rows {
		out = append(out, r.Seq)
	}
	return out
}

// The outbox belongs to one edge and one run of sequence numbers: asking for
// it again changes nothing, and a database that came from another edge
// starts a new run with nothing in it.
func TestEnsureOutbox(t *testing.T) {
	db := dbtest.Open(t)
	if _, ok, err := GetOutboxMeta(db); err != nil || ok {
		t.Fatalf("a database without an outbox: ok %v, %v", ok, err)
	}
	n := 0
	epoch := func() string { n++; return fmt.Sprintf("epoch-%d", n) }
	first, err := EnsureOutbox(db, "k1m", epoch)
	if err != nil || first.EdgeID != "k1m" || first.Epoch == "" || first.AckedSeq != 0 {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if err := AppendOutbox(db, [][]byte{[]byte("a"), []byte("b")}, time.Unix(1000, 0)); err != nil {
		t.Fatal(err)
	}
	if err := AckOutbox(db, 1); err != nil {
		t.Fatal(err)
	}
	again, err := EnsureOutbox(db, "k1m", epoch)
	if err != nil || again.Epoch != first.Epoch || again.AckedSeq != 1 {
		t.Fatalf("asked again = %+v (%v), want the epoch %q and what was confirmed", again, err, first.Epoch)
	}
	if got := outboxSeqs(t, db); !slices.Equal(got, []int64{1, 2}) {
		t.Fatalf("records after asking again = %v", got)
	}

	other, err := EnsureOutbox(db, "site2", epoch)
	if err != nil || other.EdgeID != "site2" || other.Epoch == first.Epoch || other.AckedSeq != 0 {
		t.Fatalf("another edge's = %+v (%v), want a new epoch and nothing confirmed", other, err)
	}
	if got := outboxSeqs(t, db); len(got) != 0 {
		t.Fatalf("another edge's outbox still holds %v", got)
	}
	if meta, ok, err := GetOutboxMeta(db); err != nil || !ok || meta != other {
		t.Fatalf("stored meta = %+v %v %v, want %+v", meta, ok, err, other)
	}
}

// Records leave the outbox in the order they went in, a batch at a time: so
// many records, so many bytes, but never none while there is one.
func TestOutboxBatches(t *testing.T) {
	db := dbtest.Open(t)
	var records [][]byte
	for i := range 7 {
		records = append(records, []byte(fmt.Sprintf("record-%d-%s", i, "xxxxxxxxxx")))
	}
	if err := AppendOutbox(db, records[:3], time.Unix(1000, 0)); err != nil {
		t.Fatal(err)
	}
	if err := AppendOutbox(db, records[3:], time.Unix(1001, 0)); err != nil {
		t.Fatal(err)
	}
	if err := AppendOutbox(db, nil, time.Unix(1002, 0)); err != nil {
		t.Fatal(err)
	}
	all, err := OutboxBatch(db, 0, 100, 1<<20)
	if err != nil || len(all) != 7 {
		t.Fatalf("all = %d records, %v", len(all), err)
	}
	for i, r := range all {
		if r.Seq != int64(i+1) || string(r.Record) != string(records[i]) {
			t.Fatalf("record %d = seq %d %q, want seq %d %q", i, r.Seq, r.Record, i+1, records[i])
		}
	}
	if got, _ := OutboxBatch(db, 2, 3, 1<<20); len(got) != 3 || got[0].Seq != 3 || got[2].Seq != 5 {
		t.Errorf("three after seq 2 = %+v", got)
	}
	size := len(records[0])
	if got, _ := OutboxBatch(db, 0, 100, 2*size+1); len(got) != 2 {
		t.Errorf("a batch of at most two records' bytes holds %d", len(got))
	}
	if got, _ := OutboxBatch(db, 0, 100, 1); len(got) != 1 {
		t.Errorf("a batch smaller than one record holds %d, want that one record", len(got))
	}
	if got, _ := OutboxBatch(db, 7, 100, 1<<20); len(got) != 0 {
		t.Errorf("after the last record: %+v", got)
	}
}

// A record appended in a transaction is in the outbox exactly when that
// transaction is.
func TestOutboxFollowsItsTransaction(t *testing.T) {
	db := dbtest.Open(t)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := AppendOutbox(tx, [][]byte{[]byte("gone")}, time.Unix(1000, 0)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got := outboxSeqs(t, db); len(got) != 0 {
		t.Fatalf("a rolled-back append left %v", got)
	}
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := AppendOutbox(tx, [][]byte{[]byte("kept")}, time.Unix(1000, 0)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := outboxSeqs(t, db); len(got) != 1 {
		t.Fatalf("a committed append left %v", got)
	}
}

// What central has confirmed only ever grows; what it has not is counted,
// with the age of the oldest. Confirmed records are kept a while and then
// deleted, unconfirmed ones longer — and a sequence number is never given
// out twice, whatever was deleted.
func TestOutboxAckAndTrim(t *testing.T) {
	db := dbtest.Open(t)
	if _, err := EnsureOutbox(db, "k1m", func() string { return "e" }); err != nil {
		t.Fatal(err)
	}
	day := func(d int) time.Time { return time.Unix(int64(d)*86400, 0).UTC() }
	for d := 1; d <= 10; d++ { // seq d was appended on day d
		if err := AppendOutbox(db, [][]byte{[]byte("r")}, day(d)); err != nil {
			t.Fatal(err)
		}
	}
	if n, oldest, err := OutboxPending(db); err != nil || n != 10 || !oldest.Equal(day(1)) {
		t.Fatalf("pending = %d since %v (%v), want 10 since day 1", n, oldest, err)
	}
	if err := AckOutbox(db, 6); err != nil {
		t.Fatal(err)
	}
	if err := AckOutbox(db, 4); err != nil { // an older confirmation arriving late
		t.Fatal(err)
	}
	if meta, _, _ := GetOutboxMeta(db); meta.AckedSeq != 6 {
		t.Fatalf("confirmed up to %d after 6 then 4, want 6", meta.AckedSeq)
	}
	if n, oldest, err := OutboxPending(db); err != nil || n != 4 || !oldest.Equal(day(7)) {
		t.Fatalf("pending = %d since %v (%v), want 4 since day 7", n, oldest, err)
	}

	// Today is day 10: confirmed records older than 5 days go (seq 1-4),
	// unconfirmed ones older than 2 days too (seq 7).
	acked, lost, err := TrimOutbox(db, day(5), day(8))
	if err != nil || acked != 4 || lost != 1 {
		t.Fatalf("trimmed %d confirmed and %d unconfirmed (%v), want 4 and 1", acked, lost, err)
	}
	if got := outboxSeqs(t, db); !slices.Equal(got, []int64{5, 6, 8, 9, 10}) {
		t.Fatalf("left after the trim: %v", got)
	}
	// Everything gone: the next record is still number 11.
	if _, _, err := TrimOutbox(db, day(100), day(100)); err != nil {
		t.Fatal(err)
	}
	if last, err := OutboxLastSeq(db); err != nil || last != 10 {
		t.Fatalf("last sequence number of an emptied outbox = %d (%v), want 10", last, err)
	}
	if err := AppendOutbox(db, [][]byte{[]byte("next")}, day(11)); err != nil {
		t.Fatal(err)
	}
	if got := outboxSeqs(t, db); !slices.Equal(got, []int64{11}) {
		t.Fatalf("the record after an emptied outbox = %v, want seq 11", got)
	}
	if n, _, _ := OutboxPending(db); n != 1 {
		t.Fatalf("pending = %d, want the new record", n)
	}
}

// An outbox that never held a record has given out no number.
func TestOutboxLastSeqOfANewOutbox(t *testing.T) {
	if last, err := OutboxLastSeq(dbtest.Open(t)); err != nil || last != 0 {
		t.Fatalf("last = %d, %v", last, err)
	}
}

// The numbering moves on and never back: after a start that moved it past
// the clock, a record gets a number no record had before — whatever the
// database's own count was.
func TestAdvanceOutbox(t *testing.T) {
	db := dbtest.Open(t)
	at := time.Unix(1_767_700_000, 0)
	next := func() int64 {
		t.Helper()
		if err := AppendOutbox(db, [][]byte{[]byte("r")}, at); err != nil {
			t.Fatal(err)
		}
		rows, err := OutboxBatch(db, 0, 1000, 1<<20)
		if err != nil || len(rows) == 0 {
			t.Fatalf("outbox: %v, %v", rows, err)
		}
		return rows[len(rows)-1].Seq
	}
	// Before any record: the first one is numbered after the move.
	if err := AdvanceOutbox(db, 1000); err != nil {
		t.Fatal(err)
	}
	if got := next(); got != 1001 {
		t.Fatalf("the first record after moving to 1000 is %d, want 1001", got)
	}
	if got := next(); got != 1002 {
		t.Fatalf("the next record is %d, want 1002", got)
	}
	// Never back — also not once the records it numbered are trimmed, and
	// the table itself no longer says how far the numbering went.
	if _, err := db.Exec(`DELETE FROM edge_outbox`); err != nil {
		t.Fatal(err)
	}
	if err := AdvanceOutbox(db, 10); err != nil {
		t.Fatal(err)
	}
	if got := next(); got != 1003 {
		t.Fatalf("after a move back to 10 the next record is %d, want 1003", got)
	}
	// Not to where it stands either.
	if err := AdvanceOutbox(db, 1003); err != nil {
		t.Fatal(err)
	}
	if got := next(); got != 1004 {
		t.Fatalf("after a move to where it stands the next record is %d, want 1004", got)
	}
	if err := AdvanceOutbox(db, 5000); err != nil {
		t.Fatal(err)
	}
	if got := next(); got != 5001 {
		t.Fatalf("after moving on to 5000 the next record is %d, want 5001", got)
	}
	if last, err := OutboxLastSeq(db); err != nil || last != 5001 {
		t.Errorf("last number = %d (%v), want 5001", last, err)
	}
}

// Central said it holds less than it once confirmed: the confirmation goes
// back to there — and only back.
func TestRewindOutbox(t *testing.T) {
	db := dbtest.Open(t)
	if _, err := EnsureOutbox(db, "k1m", func() string { return "e1" }); err != nil {
		t.Fatal(err)
	}
	if err := AckOutbox(db, 40); err != nil {
		t.Fatal(err)
	}
	acked := func() int64 {
		t.Helper()
		meta, _, err := GetOutboxMeta(db)
		if err != nil {
			t.Fatal(err)
		}
		return meta.AckedSeq
	}
	if err := RewindOutbox(db, 25); err != nil || acked() != 25 {
		t.Fatalf("rewound to 25: %d, %v", acked(), err)
	}
	if err := RewindOutbox(db, 30); err != nil || acked() != 25 {
		t.Fatalf("a rewind to 30 from 25 moved the confirmation to %d (%v): it only goes back", acked(), err)
	}
	if err := RewindOutbox(db, 0); err != nil || acked() != 0 {
		t.Fatalf("rewound to 0: %d, %v", acked(), err)
	}
}
