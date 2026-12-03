package ingest

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// outboxed is what the outbox holds, decoded, in order.
func outboxed(t *testing.T, db *sql.DB) []edgeproto.Observation {
	t.Helper()
	rows, err := queries.OutboxBatch(db, 0, 10000, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	var out []edgeproto.Observation
	for i, r := range rows {
		if r.Seq != rows[0].Seq+int64(i) {
			t.Fatalf("outbox sequence %d follows %d: want no gap", r.Seq, rows[0].Seq+int64(i)-1)
		}
		rec, err := UnpackRecord(r.Record)
		if err != nil {
			t.Fatal(err)
		}
		o, err := edgeproto.Decode(rec)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, o)
	}
	return out
}

func sameObservations(got, want []edgeproto.Observation) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		g, w := got[i], want[i]
		if !g.ObservedAt.Equal(w.ObservedAt) {
			return false
		}
		g.ObservedAt, w.ObservedAt = time.Time{}, time.Time{}
		if !reflect.DeepEqual(g, w) {
			return false
		}
	}
	return true
}

// A record comes out of its packed form as it went in, and what is no
// packed record is an error, not a panic.
func TestPackRecord(t *testing.T) {
	o := seen("02:00:5E:10:00:01", edgeproto.ClientSeen{IP: "192.0.2.101", HostName: "laptop-1", Source: "dhcp", DeviceName: "rtr"})
	o.OwnerGen, o.UID = 3, "uid-1"
	packed, err := PackRecord(o)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := UnpackRecord(packed)
	if err != nil {
		t.Fatal(err)
	}
	back, err := edgeproto.Decode(rec)
	if err != nil || !sameObservations([]edgeproto.Observation{back}, []edgeproto.Observation{o}) {
		t.Fatalf("unpacked %+v (%v), want %+v", back, err, o)
	}
	for name, bad := range map[string][]byte{"nothing": nil, "no gzip": []byte(`{"kind":"client.seen"}`), "a cut record": packed[:len(packed)/2]} {
		if _, err := UnpackRecord(bad); err == nil {
			t.Errorf("unpacking %s succeeded", name)
		}
	}
	if _, err := PackRecord(edgeproto.Observation{Kind: "no.such.kind", Body: 1}); err == nil {
		t.Error("an observation of an unknown kind was packed")
	}

	// A packed record is inflated only up to a bound: a few bytes must not
	// become gigabytes in memory.
	old := maxPackedRecord
	maxPackedRecord = 512
	t.Cleanup(func() { maxPackedRecord = old })
	if _, err := UnpackRecord(packed); err != nil {
		t.Errorf("a record within the bound: %v", err)
	}
	big := o
	big.Body = edgeproto.ClientSeen{HostName: strings.Repeat("a", 4096)}
	bigPacked, err := PackRecord(big)
	if err != nil {
		t.Fatal(err)
	}
	if len(bigPacked) >= 512 {
		t.Fatalf("the test's large record packs to %d bytes; it is meant to be small packed and large inflated", len(bigPacked))
	}
	if _, err := UnpackRecord(bigPacked); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("a record that inflates past the bound: %v, want it refused", err)
	}
}

// With the outbox on, an Emit leaves each of its observations there, in
// order, exactly as emitted; without it, nothing.
func TestSinkKeepsWhatItIsEmitted(t *testing.T) {
	db := dbtest.Open(t)
	if err := NewSink(db, nil).Emit(context.Background(), nil, aPass()...); err != nil {
		t.Fatal(err)
	}
	if got := outboxed(t, db); len(got) != 0 {
		t.Fatalf("a sink without an outbox kept %d records", len(got))
	}

	sink := NewSink(db, nil)
	at := time.Unix(1_767_700_000, 0)
	sink.UseOutbox(func() time.Time { return at })
	pass := aPass()
	pass[1].OwnerGen = 4
	if err := sink.Emit(context.Background(), nil, pass...); err != nil {
		t.Fatal(err)
	}
	more := seen("02:00:5E:10:00:04", edgeproto.ClientSeen{IP: "192.0.2.104", Source: "arp", DeviceName: "sw24"})
	if err := sink.Emit(context.Background(), nil, more); err != nil {
		t.Fatal(err)
	}
	if got, want := outboxed(t, db), append(pass, more); !sameObservations(got, want) {
		t.Fatalf("outbox = %+v\nwant %+v", got, want)
	}
	if got := tableRows(t, db, `SELECT DISTINCT created_at FROM edge_outbox`); len(got) != 1 || got[0] != "1767700000" {
		t.Errorf("records stamped %q, want the sink's clock", got)
	}
}

// The outbox holds a record exactly when the database holds its rows: an
// Emit that fails leaves neither, in its own transaction and in a caller's.
func TestOutboxIsPartOfTheEmit(t *testing.T) {
	db := dbtest.Open(t)
	sink := NewSink(db, nil)
	sink.UseOutbox(nil)

	if err := sink.Emit(context.Background(), nil, append(aPass(), broken)...); err == nil {
		t.Fatal("an Emit with a broken observation succeeded")
	}
	if n, kept := count(t, db, "mac_lookup"), len(outboxed(t, db)); n != 0 || kept != 0 {
		t.Fatalf("after a failed Emit: %d rows stored, %d records kept; want neither", n, kept)
	}

	// A caller's transaction: kept when the caller commits, not before, and
	// not when it rolls back.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.Emit(context.Background(), tx, aPass()...); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if n, kept := count(t, db, "mac_lookup"), len(outboxed(t, db)); n != 0 || kept != 0 {
		t.Fatalf("after the caller rolled back: %d rows stored, %d records kept; want neither", n, kept)
	}
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.Emit(context.Background(), tx, aPass()...); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if n, kept := count(t, db, "mac_lookup"), len(outboxed(t, db)); n != 3 || kept != 3 {
		t.Fatalf("after the caller committed: %d rows stored, %d records kept; want 3 and 3", n, kept)
	}
}

// An observation that has no wire form cannot be kept: the Emit fails and
// stores nothing, rather than store here what central would never get.
func TestAnObservationThatCannotTravelFailsTheEmit(t *testing.T) {
	db := dbtest.Open(t)
	registerKind(t, kindNotifies, notifies(nil))
	sink := NewSink(db, nil)
	sink.UseOutbox(nil)
	err := sink.Emit(context.Background(), nil, aPass()[0], edgeproto.Observation{Kind: kindNotifies, Subject: "x"})
	if err == nil || !strings.Contains(err.Error(), "unknown kind") {
		t.Fatalf("Emit = %v, want the kind without a wire form refused", err)
	}
	if n, kept := count(t, db, "mac_lookup"), len(outboxed(t, db)); n != 0 || kept != 0 {
		t.Fatalf("%d rows stored, %d records kept; want neither", n, kept)
	}
	// Without the outbox the same Emit is this instance's own business.
	if err := NewSink(db, nil).Emit(context.Background(), nil, edgeproto.Observation{Kind: kindNotifies, Subject: "y"}); err != nil {
		t.Fatalf("the same kind without an outbox: %v", err)
	}
}

// Under ingest semantics v2 a record this database refuses is quarantined
// here and still kept for central: what central makes of it is central's to
// decide.
func TestAQuarantinedRecordIsStillKept(t *testing.T) {
	sink, _ := v2Sink(t)
	sink.UseOutbox(nil)
	obs := []edgeproto.Observation{linkDown("ether1"), ping("deleted-target"), ping("isp")}
	if err := sink.Emit(context.Background(), nil, obs...); err != nil {
		t.Fatal(err)
	}
	if q := tableRows(t, sink.db, quarantineQuery); len(q) != 1 {
		t.Fatalf("quarantine = %q, want the one refused record", q)
	}
	if got := outboxed(t, sink.db); !sameObservations(got, obs) {
		t.Fatalf("outbox = %+v\nwant all three, the refused one among them", got)
	}
}
