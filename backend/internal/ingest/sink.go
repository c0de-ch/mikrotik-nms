package ingest

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// Sink is the monolith's edgeproto.Sink: the collect halves of this process
// report to it, it applies what they report through Apply and publishes the
// notices of what it has committed. Safe for concurrent use.
type Sink struct {
	db  *sql.DB
	pub Publisher // nil: notices are published nowhere
}

// NewSink returns the in-process sink writing to db and publishing on pub
// (nil: it publishes nothing).
func NewSink(db *sql.DB, pub Publisher) *Sink {
	return &Sink{db: db, pub: pub}
}

var _ edgeproto.Sink = (*Sink)(nil)

// Emit applies obs in order. With a nil tx they go into one transaction of
// their own, committed when every one applied and rolled back at the first
// that did not — nothing of obs is then written. Once that transaction has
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
		return applyInCallersTx(tx, obs)
	}
	own, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ingest: begin: %w", err)
	}
	// After a Commit this returns sql.ErrTxDone and does nothing.
	defer func() { _ = own.Rollback() }()
	notices, err := applyAll(own, obs)
	if err != nil {
		return err
	}
	if err := own.Commit(); err != nil {
		return fmt.Errorf("ingest: commit: %w", err)
	}
	s.publish(notices)
	return nil
}

// applyAll applies obs in order and returns their notices, in that order.
func applyAll(tx queries.DBTX, obs []edgeproto.Observation) ([]Notice, error) {
	var notices []Notice
	for _, o := range obs {
		n, err := Apply(tx, o)
		if err != nil {
			return nil, err
		}
		notices = append(notices, n...)
	}
	return notices, nil
}

// applyInCallersTx applies obs in the caller's tx. The sink does not learn
// when the caller commits it, so it refuses an observation with a notice:
// published now, the notice could tell of a write that is then rolled back;
// held, it would be lost without a word.
func applyInCallersTx(tx queries.DBTX, obs []edgeproto.Observation) error {
	for _, o := range obs {
		notices, err := Apply(tx, o)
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

// publish sends the notices of a committed Emit on, in order.
func (s *Sink) publish(notices []Notice) {
	if s.pub == nil {
		return
	}
	for _, n := range notices {
		s.pub.Publish(n.Topic, n.Data)
	}
}

// Live delivers nothing yet: no kind is live — every kind there is is stored
// through Emit. The first collect half with a live observation (the port
// snapshot) adds its delivery here.
func (s *Sink) Live(edgeproto.Observation) {}
