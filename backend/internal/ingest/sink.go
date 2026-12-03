package ingest

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// Sink is the monolith's edgeproto.Sink: the collect halves of this process
// report to it, it applies what they report through Apply and publishes the
// notices of what it has committed. Safe for concurrent use.
type Sink struct {
	db  *sql.DB
	pub Publisher // nil: notices are published nowhere
	// fence screens every observation by its sender's ownership
	// (MIKROTIK_NMS_TENURE=enforce); nil = nothing is fenced.
	fence *Tenures
	// sem is how the applied rows are stamped (MIKROTIK_NMS_INGEST_SEMANTICS).
	sem Semantics
	// outbox, when set, is the clock the records kept for central are
	// stamped with (UseOutbox); nil = nothing is kept.
	outbox func() time.Time
}

// UseSemantics makes the sink stamp the rows it applies as sem says (V1
// until then). Call before the sink is used.
func (s *Sink) UseSemantics(sem Semantics) {
	s.sem = sem
}

// UseFence makes the sink accept a record only as its sender's ownership
// allows (fence.go): a fenced record, or a minute row of a device the
// sender does not own, is quarantined instead of applied, and the rest of
// the Emit goes on. Call before the sink is used.
func (s *Sink) UseFence(t *Tenures) {
	s.fence = t
}

// NewSink returns the in-process sink writing to db and publishing on pub
// (nil: it publishes nothing).
func NewSink(db *sql.DB, pub Publisher) *Sink {
	return &Sink{db: db, pub: pub}
}

var _ edgeproto.Sink = (*Sink)(nil)

// Emit applies obs in order. With a nil tx they go into one transaction of
// their own, committed when every one applied and rolled back at the first
// that did not — nothing of obs is then written. Under ingest semantics v2
// "did not" excludes a data error (unit.go): a record the database cannot
// take is quarantined alone, in that transaction, the others are stored and
// Emit returns nil — a stream never stops on one bad record. Under v1 any
// failed apply fails the Emit. Once that transaction has
// committed, and only then, the notices of its applies are published, in the
// order of obs; after a rollback none is. With the caller's tx they are
// applied in it and the caller commits or rolls back: nothing here learns
// which, so an observation whose apply has a notice is refused there with an
// error, and the caller rolls back as after any other.
//
// Its own transaction begins DEFERRED: SQLite takes the write lock at the
// first write and waits out busy_timeout for it, as the pollers' single
// writes did. An apply function therefore writes before it reads — a read
// first would make the transaction a reader that fails at once with
// SQLITE_BUSY when another writer got in between. One that must read first
// needs this Emit to begin IMMEDIATE, not a workaround of its own.
//
// ctx bounds the wait for the connection; a flush at shutdown passes
// context.WithoutCancel. A panic in an apply function rolls the transaction
// back before it travels on, and nothing is published.
func (s *Sink) Emit(ctx context.Context, tx edgeproto.StateTx, obs ...edgeproto.Observation) error {
	if len(obs) == 0 {
		return nil
	}
	if tx != nil {
		if err := applyInCallersTx(tx, obs, s.fence, s.sem); err != nil {
			return err
		}
		return s.keep(tx, obs)
	}
	own, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ingest: begin: %w", err)
	}
	// After a Commit this returns sql.ErrTxDone and does nothing.
	defer func() { _ = own.Rollback() }()
	notices, err := applyAll(own, obs, s.fence, s.sem)
	if err != nil {
		return err
	}
	if err := s.keep(own, obs); err != nil {
		return err
	}
	if err := own.Commit(); err != nil {
		return fmt.Errorf("ingest: commit: %w", err)
	}
	s.publish(notices)
	return nil
}

// applyAll applies obs in order and returns their notices, in that order;
// fence (nil: none) screens each first.
func applyAll(tx queries.DBTX, obs []edgeproto.Observation, fence *Tenures, sem Semantics) ([]Notice, error) {
	var notices []Notice
	for _, o := range obs {
		o, fenced, err := screened(tx, o, fence)
		if err != nil {
			return nil, err
		}
		if fenced {
			continue
		}
		n, err := sem.applyRecord(tx, o)
		if err != nil {
			return nil, err
		}
		notices = append(notices, n...)
	}
	return notices, nil
}

// applyRecord applies one observation of an Emit as sem says: under V1
// straight into tx, where its failure is the Emit's; under V2 as an apply
// unit (unit.go), which quarantines a record with a data error and goes on.
func (sem Semantics) applyRecord(tx queries.DBTX, o edgeproto.Observation) ([]Notice, error) {
	if sem == V2 {
		return applyUnit(tx, o)
	}
	return sem.Apply(tx, o)
}

// applyInCallersTx applies obs in the caller's tx. The sink does not learn
// when the caller commits it, so it refuses an observation with a notice:
// published now, the notice could tell of a write that is then rolled back;
// held, it would be lost without a word.
func applyInCallersTx(tx queries.DBTX, obs []edgeproto.Observation, fence *Tenures, sem Semantics) error {
	for _, o := range obs {
		o, fenced, err := screened(tx, o, fence)
		if err != nil {
			return err
		}
		if fenced {
			continue
		}
		notices, err := sem.applyRecord(tx, o)
		if err != nil {
			return err
		}
		if len(notices) > 0 {
			return fmt.Errorf("ingest: %s %q has a notice to publish once committed, and the sink cannot see a caller's "+
				"transaction commit: emit it without one", o.Kind, o.Subject)
		}
	}
	return nil
}

// screened is o as fence accepts it (fence nil: as it is), and whether it
// was fenced whole.
func screened(tx queries.DBTX, o edgeproto.Observation, fence *Tenures) (edgeproto.Observation, bool, error) {
	if fence == nil {
		return o, false, nil
	}
	return fence.screen(tx, o)
}

// publish sends the notices of a committed Emit on, in order.
func (s *Sink) publish(notices []Notice) {
	if s.pub == nil {
		return
	}
	for _, n := range notices {
		s.pub.Publish(n.Topic, n.Data)
	}
}

// Live hands a live observation to the browsers that want it now. The one
// live kind is the fleet's port snapshot (edgeproto.KindPortsSnapshot),
// published on traffic.ports while anyone — a browser, or an in-process
// listener such as the map's link overlay — is subscribed to it; never
// stored, never waited for (the hub drops it for a slow client). Any other
// kind is not live and is dropped.
func (s *Sink) Live(o edgeproto.Observation) {
	if s.pub == nil || o.Kind != edgeproto.KindPortsSnapshot {
		return
	}
	if c, ok := s.pub.(subscriberCounter); ok && c.TopicSubscriberCount("traffic.ports") == 0 {
		return
	}
	s.pub.Publish("traffic.ports", o.Body)
}

// subscriberCounter is a Publisher that knows who listens (*ws.Hub): a live
// observation nobody wants is not sent.
type subscriberCounter interface {
	TopicSubscriberCount(topic string) int
}
