package queries

import (
	"database/sql"
	"errors"
	"time"
)

// Central's side of the edge link (migration 040): how far the stream of
// each edge, in each of its epochs, is applied.

// EdgeStream is one edge's stream as central knows it.
type EdgeStream struct {
	EdgeID string
	Epoch  string
	// AppliedSeq: every record of the stream up to it is applied (or
	// quarantined). A record at or below it is not applied again.
	AppliedSeq int64
	UpdatedAt  time.Time
	// ObservedThrough is when the newest record applied from the stream was
	// read on the edge — how recent the picture is that the stream has given
	// central (never later than central's clock when the record arrived).
	// Zero while no record has said: a stream the release before opened.
	ObservedThrough time.Time
}

// OpenStream returns how far the stream of edgeID's epoch is applied,
// starting it at 0 when central has not heard of it. It writes first, so the
// transaction it is the first statement of holds the write lock from here.
func OpenStream(tx DBTX, edgeID, epoch string, at time.Time) (int64, error) {
	if _, err := tx.Exec(`INSERT OR IGNORE INTO edge_streams (edge_id, epoch, applied_seq, updated_at) VALUES (?, ?, 0, ?)`,
		edgeID, epoch, at.Unix()); err != nil {
		return 0, err
	}
	var applied int64
	err := tx.QueryRow(`SELECT applied_seq FROM edge_streams WHERE edge_id = ? AND epoch = ?`, edgeID, epoch).Scan(&applied)
	return applied, err
}

// SetStreamApplied moves the stream's applied point to seq. It never moves
// back.
func SetStreamApplied(tx DBTX, edgeID, epoch string, seq int64, at time.Time) error {
	_, err := tx.Exec(`UPDATE edge_streams SET applied_seq = ?, updated_at = ?
		WHERE edge_id = ? AND epoch = ? AND applied_seq < ?`, seq, at.Unix(), edgeID, epoch, seq)
	return err
}

// SetStreamObserved notes that the stream has brought central records read
// on the edge up to through. It never moves back: a record read earlier —
// one that waited, or one whose time is a device's — takes nothing away.
func SetStreamObserved(tx DBTX, edgeID, epoch string, through time.Time) error {
	if through.IsZero() {
		return nil
	}
	_, err := tx.Exec(`UPDATE edge_streams SET observed_through = ?
		WHERE edge_id = ? AND epoch = ? AND (observed_through IS NULL OR observed_through < ?)`,
		through.Unix(), edgeID, epoch, through.Unix())
	return err
}

// HoldsNothingFor reports whether this database has nothing an edge's
// records could be stored against: no device at all, and no stream of
// edgeID. Such a central does not take the edge's records — the devices,
// the settings, the probes they refer to are not in the stream — but starts
// from a copy of the edge's database first.
func HoldsNothingFor(db DBTX, edgeID string) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM devices) + (SELECT COUNT(*) FROM edge_streams WHERE edge_id = ?)`, edgeID).Scan(&n)
	return n == 0, err
}

// ListEdgeStreams lists every stream central knows, by edge and the most
// recently fed first.
func ListEdgeStreams(db DBTX) ([]EdgeStream, error) {
	rows, err := db.Query(`SELECT edge_id, epoch, applied_seq, updated_at, observed_through FROM edge_streams ORDER BY edge_id, updated_at DESC, epoch`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EdgeStream
	for rows.Next() {
		var s EdgeStream
		var at int64
		var observed sql.NullInt64
		if err := rows.Scan(&s.EdgeID, &s.Epoch, &s.AppliedSeq, &at, &observed); err != nil {
			return nil, err
		}
		s.UpdatedAt = time.Unix(at, 0).UTC()
		if observed.Valid {
			s.ObservedThrough = time.Unix(observed.Int64, 0).UTC()
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// AdoptCopiedOutbox turns the outbox a database was copied with into the
// point central continues that edge's stream from. A database copied from an
// edge holds the edge's outbox: every record the outbox ever numbered was
// applied to that database before it was copied — record and rows are
// written in one transaction — so the stream is applied up to the outbox's
// last number, and what the edge sends from there on is new. The outbox
// itself is not central's and is emptied. The copy is as recent as the
// newest record its outbox kept (ObservedThrough; never later than at).
// adopted is false when the database holds no outbox.
func AdoptCopiedOutbox(db DBTX, at time.Time) (stream EdgeStream, adopted bool, err error) {
	err = inOwnTx(db, func(tx DBTX) error {
		// The write first; it changes nothing when there is no outbox.
		if _, err := tx.Exec(`UPDATE edge_outbox_meta SET acked_seq = acked_seq WHERE id = 1`); err != nil {
			return err
		}
		var meta OutboxMeta
		err := tx.QueryRow(`SELECT edge_id, epoch FROM edge_outbox_meta WHERE id = 1`).Scan(&meta.EdgeID, &meta.Epoch)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		last, err := OutboxLastSeq(tx)
		if err != nil {
			return err
		}
		if _, err := OpenStream(tx, meta.EdgeID, meta.Epoch, at); err != nil {
			return err
		}
		if err := SetStreamApplied(tx, meta.EdgeID, meta.Epoch, last, at); err != nil {
			return err
		}
		// How recent the copy is: when its newest record was kept.
		var newest sql.NullInt64
		if err := tx.QueryRow(`SELECT MAX(created_at) FROM edge_outbox`).Scan(&newest); err != nil {
			return err
		}
		var observed time.Time
		if newest.Valid {
			observed = time.Unix(min(newest.Int64, at.Unix()), 0).UTC()
			if err := SetStreamObserved(tx, meta.EdgeID, meta.Epoch, observed); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`DELETE FROM edge_outbox`); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM edge_outbox_meta`); err != nil {
			return err
		}
		stream, adopted = EdgeStream{EdgeID: meta.EdgeID, Epoch: meta.Epoch, AppliedSeq: last, UpdatedAt: at.UTC(), ObservedThrough: observed}, true
		return nil
	})
	return stream, adopted, err
}
