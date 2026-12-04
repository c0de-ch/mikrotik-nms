package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

var k1m = Stream{Edge: "k1m", Epoch: "epoch-1"}

// numbered are obs as a batch of a stream, numbered from first.
func numbered(t *testing.T, first int64, obs ...edgeproto.Observation) []Sequenced {
	t.Helper()
	out := make([]Sequenced, 0, len(obs))
	for i, o := range obs {
		rec, err := edgeproto.Encode(o)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, Sequenced{Seq: first + int64(i), Record: rec})
	}
	return out
}

// central is a sink as central has it: over a database with the device sw
// and the ping target isp, its own semantics the default (v1).
func central(t *testing.T) *Sink {
	t.Helper()
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	pingTarget(t, db, "isp")
	return NewSink(db, nil)
}

func applied(t *testing.T, s *Sink, stream Stream) int64 {
	t.Helper()
	streams, err := queries.ListEdgeStreams(s.db)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range streams {
		if st.EdgeID == stream.Edge && st.Epoch == stream.Epoch {
			return st.AppliedSeq
		}
	}
	return -1
}

// A batch is applied once, however often it arrives: the answer to it may be
// lost, and the edge then sends it again — alone, or with more behind it.
func TestReceiveAppliesEachRecordOnce(t *testing.T) {
	s := central(t)
	now := time.Unix(1_767_700_000, 0)
	first := numbered(t, 1, linkDown("ether1"), linkDown("ether2"), ping("isp"))
	got, err := s.Receive(context.Background(), k1m, 0, first, now)
	if err != nil || got != 3 {
		t.Fatalf("first batch: applied up to %d, %v; want 3", got, err)
	}
	if n, m := count(t, s.db, "loop_events"), count(t, s.db, "ping_samples"); n != 2 || m != 1 {
		t.Fatalf("after the first batch: %d loop events, %d ping samples; want 2 and 1", n, m)
	}

	// The same batch again.
	if got, err := s.Receive(context.Background(), k1m, 0, first, now); err != nil || got != 3 {
		t.Fatalf("the batch again: applied up to %d, %v; want 3 and nothing done", got, err)
	}
	// Its tail again with two new records behind it.
	more := append(first[1:], numbered(t, 4, linkDown("ether3"), ping("isp"))...)
	if got, err := s.Receive(context.Background(), k1m, 1, more, now); err != nil || got != 5 {
		t.Fatalf("an overlapping batch: applied up to %d, %v; want 5", got, err)
	}
	if n, m := count(t, s.db, "loop_events"), count(t, s.db, "ping_samples"); n != 3 || m != 2 {
		t.Fatalf("after the resends: %d loop events, %d ping samples; want 3 and 2 — each record once", n, m)
	}
	if got := applied(t, s, k1m); got != 5 {
		t.Errorf("stored point = %d, want 5", got)
	}
	// An empty batch asks where the stream stands and changes nothing.
	if got, err := s.Receive(context.Background(), k1m, 5, nil, now); err != nil || got != 5 {
		t.Errorf("an empty batch: %d, %v", got, err)
	}

	// Another epoch, and another edge, are streams of their own.
	for _, other := range []Stream{{Edge: "k1m", Epoch: "epoch-2"}, {Edge: "site2", Epoch: "epoch-1"}} {
		if got, err := s.Receive(context.Background(), other, 0, numbered(t, 1, linkDown("ether9")), now); err != nil || got != 1 {
			t.Errorf("stream %+v: applied up to %d, %v; want its own count from 1", other, got, err)
		}
	}
	if n := count(t, s.db, "loop_events"); n != 5 {
		t.Errorf("%d loop events, want 5", n)
	}
	if _, err := s.Receive(context.Background(), Stream{Edge: "k1m"}, 0, nil, now); err == nil {
		t.Error("a stream without an epoch was accepted")
	}
}

// An edge that believes central further along than it is — central came
// back from a backup — is told where central stands, and nothing of its
// batch is applied: older records applied after newer ones would overwrite
// what those stored.
func TestReceiveRefusesAnEdgeThatIsAhead(t *testing.T) {
	s := central(t)
	now := time.Unix(1_767_700_000, 0)
	if _, err := s.Receive(context.Background(), k1m, 0, numbered(t, 1, linkDown("ether1"), linkDown("ether2")), now); err != nil {
		t.Fatal(err)
	}
	got, err := s.Receive(context.Background(), k1m, 7, numbered(t, 8, linkDown("ether8")), now)
	var behind *BehindError
	if !errors.As(err, &behind) || behind.Applied != 2 || behind.After != 7 || got != 2 {
		t.Fatalf("a batch after 7 with 2 applied: %d, %v; want a BehindError naming 2", got, err)
	}
	if n, point := count(t, s.db, "loop_events"), applied(t, s, k1m); n != 2 || point != 2 {
		t.Fatalf("after the refusal: %d loop events, point %d; want 2 and 2", n, point)
	}
	// Told so, the edge sends from 2 what it still has: a gap in the
	// numbers (records it no longer holds) is its loss, not a reason to stop.
	if got, err := s.Receive(context.Background(), k1m, 2, numbered(t, 6, linkDown("ether6"), linkDown("ether7")), now); err != nil || got != 7 {
		t.Fatalf("sent again from 2: %d, %v; want 7", got, err)
	}
}

// A batch whose numbers do not grow is no part of a stream: nothing of it is
// applied.
func TestReceiveRefusesABatchOutOfOrder(t *testing.T) {
	s := central(t)
	batch := numbered(t, 1, linkDown("ether1"), linkDown("ether2"), linkDown("ether3"))
	batch[2].Seq = 2
	if _, err := s.Receive(context.Background(), k1m, 0, batch, time.Now()); !errors.Is(err, ErrBadBatch) {
		t.Fatalf("a batch numbered 1, 2, 2: %v, want ErrBadBatch", err)
	}
	if n, point := count(t, s.db, "loop_events"), applied(t, s, k1m); n != 0 || point > 0 {
		t.Fatalf("%d loop events, point %d; want nothing applied", n, point)
	}
}

// A record that cannot be understood or stored is set aside alone, and the
// stream goes on past it: one bad record never stops an edge's stream.
func TestReceiveQuarantinesWhatItCannotTake(t *testing.T) {
	s := central(t)
	batch := numbered(t, 1, linkDown("ether1"), ping("isp"), ping("isp"), ping("deleted-target"), ping("isp"), linkDown("ether2"))
	batch[1].Record.Kind = "kind.of.a.later.release"
	batch[2].Record.Body = json.RawMessage(`{"Sent":"five"}`)
	batch[4].Record.ObservedAt = time.Time{}
	got, err := s.Receive(context.Background(), k1m, 0, batch, time.Now())
	if err != nil || got != 6 {
		t.Fatalf("applied up to %d, %v; want the stream to go on to 6", got, err)
	}
	if n, m := count(t, s.db, "loop_events"), count(t, s.db, "ping_samples"); n != 2 || m != 0 {
		t.Errorf("%d loop events and %d ping samples stored, want the 2 good records only", n, m)
	}
	q := tableRows(t, s.db, `SELECT kind || '|' || subject || '|' || reason FROM ingest_quarantine ORDER BY id`)
	want := []string{
		"kind.of.a.later.release|isp|unknown_kind",
		"probe.ping|isp|data_error: malformed record",
		"probe.ping|deleted-target|data_error: ",
		"probe.ping|isp|data_error: the record has no observed_at",
	}
	if len(q) != len(want) {
		t.Fatalf("quarantine = %q, want %d records", q, len(want))
	}
	for i := range want {
		if !strings.HasPrefix(q[i], want[i]) {
			t.Errorf("quarantined %q, want it to begin %q", q[i], want[i])
		}
	}
}

// A failure that is not the record's fails the batch whole — nothing of it
// is stored, the point stays — and the batch is applied when it is sent
// again.
func TestReceiveFailsTheBatchOnAnErrorThatIsNotTheRecords(t *testing.T) {
	s := central(t)
	// The database is out of order for one kind's rows: no fault of a record.
	if _, err := s.db.Exec(`ALTER TABLE ping_samples RENAME TO ping_samples_away`); err != nil {
		t.Fatal(err)
	}
	batch := numbered(t, 1, linkDown("ether1"), ping("isp"), linkDown("ether2"))
	if _, err := s.Receive(context.Background(), k1m, 0, batch, time.Now()); err == nil || !strings.Contains(err.Error(), "ping_samples") {
		t.Fatalf("Receive = %v, want the failure passed on", err)
	}
	if n, point, q := count(t, s.db, "loop_events"), applied(t, s, k1m), count(t, s.db, "ingest_quarantine"); n != 0 || point > 0 || q != 0 {
		t.Fatalf("after the failed batch: %d loop events, point %d, %d quarantined; want nothing", n, point, q)
	}
	if _, err := s.db.Exec(`ALTER TABLE ping_samples_away RENAME TO ping_samples`); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Receive(context.Background(), k1m, 0, batch, time.Now()); err != nil || got != 3 {
		t.Fatalf("the batch again: %d, %v; want 3", got, err)
	}
	if n, m := count(t, s.db, "loop_events"), count(t, s.db, "ping_samples"); n != 2 || m != 1 {
		t.Fatalf("after the batch was sent again: %d loop events, %d ping samples; want 2 and 1", n, m)
	}
}

// What was applied is told to the browsers once the batch is committed, in
// the order of the stream; a refused batch tells nothing.
func TestReceivePublishesAfterTheCommit(t *testing.T) {
	s := central(t)
	pub := &topics{}
	s.pub = pub
	if _, err := s.Receive(context.Background(), k1m, 0, numbered(t, 1, linkDown("ether1"), ping("isp"), linkDown("ether2")), time.Now()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"network.health.event", "connectivity.sample", "network.health.event"}; !slices.Equal(pub.got, want) {
		t.Errorf("published %q, want %q", pub.got, want)
	}
	pub.got = nil
	if _, err := s.Receive(context.Background(), k1m, 9, numbered(t, 10, linkDown("ether3")), time.Now()); err == nil {
		t.Fatal("a batch from an edge that is ahead was accepted")
	}
	if len(pub.got) != 0 {
		t.Errorf("a refused batch published %q", pub.got)
	}
}

// What an edge read is stamped with when it was read, not with when it
// arrives — also by a sink whose own writes are stamped the old way.
func TestReceiveStampsWithTheTimeOfTheRead(t *testing.T) {
	s := central(t) // semantics v1
	if _, err := s.Receive(context.Background(), k1m, 0, numbered(t, 1, linkDown("ether1")), time.Now()); err != nil {
		t.Fatal(err)
	}
	got := tableRows(t, s.db, `SELECT recorded_at FROM loop_events`)
	if len(got) != 1 || !strings.HasPrefix(strings.Replace(got[0], "T", " ", 1), readAt.UTC().Format("2006-01-02 15:04:05")) {
		t.Errorf("loop event stamped %q, want the read's time %s", got, readAt.UTC().Format("2006-01-02 15:04:05"))
	}
}

// observedThrough is how recent the stream's records are, as stored.
func observedThrough(t *testing.T, s *Sink, stream Stream) time.Time {
	t.Helper()
	streams, err := queries.ListEdgeStreams(s.db)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range streams {
		if st.EdgeID == stream.Edge && st.Epoch == stream.Epoch {
			return st.ObservedThrough
		}
	}
	t.Fatalf("no stream %+v", stream)
	return time.Time{}
}

// With each batch central notes how recent the records are it has now —
// when the newest of them was read on the edge. That is what tells a stream
// that keeps up from one that is being caught up: a backlog is applied now
// and shows the past.
func TestReceiveNotesHowRecentTheRecordsAre(t *testing.T) {
	s := central(t)
	now := time.Unix(1_767_700_000, 0).UTC()
	readAt := func(o edgeproto.Observation, at time.Time) edgeproto.Observation {
		o.ObservedAt = at
		return o
	}

	// A backlog: read an hour ago, applied now. The newest of the batch
	// counts, wherever it stands in it.
	hourAgo := now.Add(-time.Hour)
	batch := numbered(t, 1, readAt(linkDown("ether1"), hourAgo.Add(20*time.Second)), readAt(ping("isp"), hourAgo.Add(40*time.Second)),
		readAt(linkDown("ether2"), hourAgo.Add(30*time.Second)))
	if _, err := s.Receive(context.Background(), k1m, 0, batch, now); err != nil {
		t.Fatal(err)
	}
	if got, want := observedThrough(t, s, k1m), hourAgo.Add(40*time.Second); !got.Equal(want) {
		t.Fatalf("after a backlog batch the stream is observed through %v, want %v — when its newest record was read, not when it arrived", got, want)
	}

	// The batch again changes nothing: its records arrived before.
	if _, err := s.Receive(context.Background(), k1m, 0, batch, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, want := observedThrough(t, s, k1m), hourAgo.Add(40*time.Second); !got.Equal(want) {
		t.Errorf("a batch that arrived before moved it to %v", got)
	}

	// A record that waited longer than those before it takes nothing away.
	if _, err := s.Receive(context.Background(), k1m, 3, numbered(t, 4, readAt(linkDown("ether3"), hourAgo.Add(-time.Hour))), now); err != nil {
		t.Fatal(err)
	}
	if got, want := observedThrough(t, s, k1m), hourAgo.Add(40*time.Second); !got.Equal(want) {
		t.Errorf("an older record moved it back to %v", got)
	}

	// A record from a clock that runs ahead does not make the stream more
	// recent than this clock: a backlog must not look like news.
	if _, err := s.Receive(context.Background(), k1m, 4, numbered(t, 5, readAt(linkDown("ether4"), now.Add(3*time.Hour))), now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, want := observedThrough(t, s, k1m), now.Add(2*time.Second); !got.Equal(want) {
		t.Errorf("a record dated three hours ahead: observed through %v, want this clock's %v", got, want)
	}

	// A record that is set aside is a record of the stream all the same:
	// what the edge read then has arrived.
	other := Stream{Edge: "site2", Epoch: "epoch-1"}
	if _, err := s.Receive(context.Background(), other, 0, numbered(t, 1, readAt(ping("deleted-target"), now.Add(-5*time.Second))), now); err != nil {
		t.Fatal(err)
	}
	if got, want := observedThrough(t, s, other), now.Add(-5*time.Second); !got.Equal(want) {
		t.Errorf("a quarantined record: observed through %v, want %v", got, want)
	}
	// And another stream's records do not move this one's.
	if got, want := observedThrough(t, s, k1m), now.Add(2*time.Second); !got.Equal(want) {
		t.Errorf("another edge's batch moved k1m's to %v", got)
	}
}

// A batch that fails leaves the stream as recent as it was: nothing of it
// is stored.
func TestAFailedBatchDoesNotMakeTheStreamMoreRecent(t *testing.T) {
	s := central(t)
	now := time.Unix(1_767_700_000, 0).UTC()
	first := linkDown("ether1")
	first.ObservedAt = now.Add(-10 * time.Minute)
	if _, err := s.Receive(context.Background(), k1m, 0, numbered(t, 1, first), now); err != nil {
		t.Fatal(err)
	}
	// Numbers that do not grow: the batch is refused whole.
	late := linkDown("ether2")
	late.ObservedAt = now
	bad := numbered(t, 2, late, late)
	bad[1].Seq = 2
	if _, err := s.Receive(context.Background(), k1m, 1, bad, now); err == nil {
		t.Fatal("a batch whose numbers do not grow was accepted")
	}
	if got, want := observedThrough(t, s, k1m), now.Add(-10*time.Minute); !got.Equal(want) {
		t.Errorf("a refused batch moved the stream to %v, want %v", got, want)
	}
}
