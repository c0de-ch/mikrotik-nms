package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// Central's receiving end of an edge's stream (M2). An edge sends the
// records of its outbox in order, a batch at a time, and may send a batch
// again — its answer was lost, central was restarted in between. Each record
// counts once: central remembers per edge and epoch how far the stream is
// applied, in the transaction that applies the batch.

// Stream names one run of an edge's sequence numbers.
type Stream struct {
	Edge  string
	Epoch string
}

// Sequenced is a record with its place in its stream.
type Sequenced struct {
	Seq    int64            `json:"seq"`
	Record edgeproto.Record `json:"record"`
}

// BehindError is Receive's refusal of a batch from an edge that believes
// central further along than it is — central was restored from a backup, or
// rebuilt. Nothing of the batch is applied: applied out of order, older
// records would overwrite what newer ones stored. The edge is to send again
// from Applied.
type BehindError struct {
	Stream  Stream
	Applied int64
	After   int64
}

func (e *BehindError) Error() string {
	return fmt.Sprintf("ingest: the stream of edge %s is applied up to %d here, the edge sends from %d: it is to send again from %d",
		e.Stream.Edge, e.Applied, e.After, e.Applied)
}

// ErrBadBatch is Receive's error for a batch that is no part of a stream:
// its sequence numbers do not grow.
var ErrBadBatch = errors.New("ingest: the batch's sequence numbers do not grow")

// Receive applies a batch of an edge's stream, each record once, and returns
// how far the stream is applied then. after is what the edge believes
// central has applied: the batch holds what follows it.
//
// In one transaction it reads how far the stream is applied; refuses the
// batch with a *BehindError when that is less than after; skips the records
// at or below it — they arrived before —; applies the others in order;
// and stores the new point, with when the newest of them was read (how
// recent central's picture of that edge is, queries.SetStreamObserved). So a batch is applied whole or not at all, and
// applying it twice changes nothing. Once committed, the notices of what was
// applied are published.
//
// The records are applied under ingest semantics v2 whatever the sink's
// own: they are stamped with when they were read, not with when they
// arrive, and one the database cannot take is quarantined alone (unit.go).
// So is one that cannot be understood — a kind this build does not know, a
// body that is not its kind's, no time of the read: the stream goes on. Any
// other failure is not the record's and fails the batch; the edge sends it
// again.
func (s *Sink) Receive(ctx context.Context, stream Stream, after int64, batch []Sequenced, now time.Time) (applied int64, err error) {
	if stream.Edge == "" || stream.Epoch == "" {
		return 0, fmt.Errorf("ingest: a stream without an edge or an epoch")
	}
	own, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("ingest: begin: %w", err)
	}
	defer func() { _ = own.Rollback() }()

	was, err := queries.OpenStream(own, stream.Edge, stream.Epoch, now)
	if err != nil {
		return 0, fmt.Errorf("ingest: stream of %s: %w", stream.Edge, err)
	}
	if was < after {
		return was, &BehindError{Stream: stream, Applied: was, After: after}
	}
	var notices []Notice
	var observed time.Time // when the newest of the records applied was read
	last, prev := was, int64(0)
	for i, r := range batch {
		if i > 0 && r.Seq <= prev {
			return was, fmt.Errorf("%w: %d follows %d", ErrBadBatch, r.Seq, prev)
		}
		prev = r.Seq
		if r.Seq <= was {
			continue // arrived before
		}
		n, err := receiveRecord(own, r.Record)
		if err != nil {
			return was, err
		}
		notices = append(notices, n...)
		if at := r.Record.ObservedAt; at.After(observed) {
			observed = at
		}
		last = r.Seq
	}
	if last > was {
		if err := queries.SetStreamApplied(own, stream.Edge, stream.Epoch, last, now); err != nil {
			return was, fmt.Errorf("ingest: stream of %s: %w", stream.Edge, err)
		}
		// How recent the picture is that the stream has given central — by
		// the edge's clock, but never ahead of this one: a clock that runs
		// fast must not make a backlog look like news.
		if observed.After(now) {
			observed = now
		}
		if err := queries.SetStreamObserved(own, stream.Edge, stream.Epoch, observed); err != nil {
			return was, fmt.Errorf("ingest: stream of %s: %w", stream.Edge, err)
		}
	}
	if err := own.Commit(); err != nil {
		return was, fmt.Errorf("ingest: commit: %w", err)
	}
	s.publish(notices)
	return last, nil
}

// Reasons a received record is quarantined for before it is applied.
const (
	// ReasonMalformed: the record is not one of its kind — its body is not
	// JSON of the kind's shape.
	ReasonMalformed = "data_error: malformed record"
	// ReasonNoTime: the record does not say when it was read.
	ReasonNoTime = "data_error: the record has no observed_at"
)

// receiveRecord applies one received record as an apply unit, or sets it
// aside when it cannot be understood.
func receiveRecord(tx queries.DBTX, rec edgeproto.Record) ([]Notice, error) {
	o, err := edgeproto.Decode(rec)
	switch {
	case errors.Is(err, edgeproto.ErrUnknownKind):
		return nil, setAside(tx, rec.Kind, rec.Subject, "", rec.OwnerGen, ReasonUnknownKind, json.RawMessage(rec.Body))
	case err != nil:
		return nil, setAside(tx, rec.Kind, rec.Subject, "", rec.OwnerGen, ReasonMalformed+": "+err.Error(), rawOrText(rec.Body))
	case o.ObservedAt.IsZero():
		return nil, setAside(tx, o.Kind, o.Subject, unitDevice(o), o.OwnerGen, ReasonNoTime, o.Body)
	}
	return applyUnit(tx, o)
}

// rawOrText is a received body for the quarantine: as it is when it is
// JSON, as a string when it is not even that.
func rawOrText(body json.RawMessage) any {
	if json.Valid(body) {
		return body
	}
	return string(body)
}
