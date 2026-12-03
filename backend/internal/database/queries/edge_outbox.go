package queries

import (
	"database/sql"
	"errors"
	"time"
)

// The edge's outbox (migration 040): the records an instance that reads
// devices has still to hand to central, in the order they were emitted.

// OutboxMeta says whose outbox the database holds and how far central has
// confirmed it.
type OutboxMeta struct {
	EdgeID string
	// Epoch names this run of sequence numbers: random, made when the
	// outbox is first used or handed to another edge id.
	Epoch string
	// AckedSeq: central has confirmed every record up to it.
	AckedSeq int64
}

// OutboxRow is one record of the outbox, as stored.
type OutboxRow struct {
	Seq int64
	// Record is gzip(JSON of edgeproto.Record).
	Record []byte
}

// EnsureOutbox returns the outbox's meta row for edgeID, making it — with the
// epoch newEpoch gives — when there is none. An outbox that belongs to
// another edge id (a database that came from elsewhere) is started afresh:
// its records are not this edge's to send, so they are dropped, and a new
// epoch tells central the numbers begin again.
func EnsureOutbox(db DBTX, edgeID string, newEpoch func() string) (OutboxMeta, error) {
	var meta OutboxMeta
	err := inOwnTx(db, func(tx DBTX) error {
		// The write first: an Emit may be appending at this moment.
		if _, err := tx.Exec(`INSERT OR IGNORE INTO edge_outbox_meta (id, edge_id, epoch, acked_seq) VALUES (1, ?, ?, 0)`,
			edgeID, newEpoch()); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT edge_id, epoch, acked_seq FROM edge_outbox_meta WHERE id = 1`).
			Scan(&meta.EdgeID, &meta.Epoch, &meta.AckedSeq); err != nil {
			return err
		}
		if meta.EdgeID == edgeID {
			return nil
		}
		meta = OutboxMeta{EdgeID: edgeID, Epoch: newEpoch()}
		if _, err := tx.Exec(`UPDATE edge_outbox_meta SET edge_id = ?, epoch = ?, acked_seq = 0 WHERE id = 1`,
			meta.EdgeID, meta.Epoch); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM edge_outbox`)
		return err
	})
	return meta, err
}

// GetOutboxMeta reads the outbox's meta row; ok is false when the database
// holds no outbox.
func GetOutboxMeta(db DBTX) (meta OutboxMeta, ok bool, err error) {
	err = db.QueryRow(`SELECT edge_id, epoch, acked_seq FROM edge_outbox_meta WHERE id = 1`).
		Scan(&meta.EdgeID, &meta.Epoch, &meta.AckedSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return OutboxMeta{}, false, nil
	}
	return meta, err == nil, err
}

// AppendOutbox appends records, in order, to the outbox within tx — the
// transaction that applied them, so that a record is in the outbox exactly
// when its rows are in the database.
func AppendOutbox(tx DBTX, records [][]byte, at time.Time) error {
	if len(records) == 0 {
		return nil
	}
	return inOwnTx(tx, func(tx DBTX) error {
		stmt, err := tx.Prepare(`INSERT INTO edge_outbox (record, created_at) VALUES (?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, r := range records {
			if _, err := stmt.Exec(r, at.Unix()); err != nil {
				return err
			}
		}
		return nil
	})
}

// OutboxBatch returns the records after seq in order: at most limit of
// them, and no more than maxBytes together — but always one, however large.
func OutboxBatch(db DBTX, after int64, limit, maxBytes int) ([]OutboxRow, error) {
	rows, err := db.Query(`SELECT seq, record FROM edge_outbox WHERE seq > ? ORDER BY seq LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxRow
	size := 0
	for rows.Next() {
		var r OutboxRow
		if err := rows.Scan(&r.Seq, &r.Record); err != nil {
			return nil, err
		}
		if len(out) > 0 && size+len(r.Record) > maxBytes {
			break
		}
		size += len(r.Record)
		out = append(out, r)
	}
	return out, rows.Err()
}

// OutboxLastSeq is the highest sequence number the outbox has given out, 0
// when it never held a record — also after its records were trimmed.
func OutboxLastSeq(db DBTX) (int64, error) {
	var seq int64
	err := db.QueryRow(`SELECT seq FROM sqlite_sequence WHERE name = 'edge_outbox'`).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return seq, err
}

// AdvanceOutbox moves the outbox's numbering on: the next record gets a
// number above to. It never moves back. A start calls it with the clock in
// microseconds, so that a number is never given out twice — not even by a
// database that was restored from a backup, whose own count stands where it
// stood when the backup was taken while central may hold what was numbered
// after it. What the restored database numbers anew then lies above
// everything it numbered before, and central takes it as new.
func AdvanceOutbox(db DBTX, to int64) error {
	return inOwnTx(db, func(tx DBTX) error {
		if _, err := tx.Exec(`INSERT INTO sqlite_sequence (name, seq) SELECT 'edge_outbox', ?
			WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = 'edge_outbox')`, to); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE sqlite_sequence SET seq = ? WHERE name = 'edge_outbox' AND seq < ?`, to, to)
		return err
	})
}

// AckOutbox records that central has confirmed every record up to seq. It
// never moves back.
func AckOutbox(db DBTX, seq int64) error {
	_, err := db.Exec(`UPDATE edge_outbox_meta SET acked_seq = MAX(acked_seq, ?) WHERE id = 1`, seq)
	return err
}

// RewindOutbox moves what central has confirmed back to seq: central said
// it holds the stream only up to there (it came back from a backup). The
// records after seq that the outbox still has are sent again.
func RewindOutbox(db DBTX, seq int64) error {
	_, err := db.Exec(`UPDATE edge_outbox_meta SET acked_seq = ? WHERE id = 1 AND acked_seq > ?`, seq, seq)
	return err
}

// OutboxPending counts the records central has not confirmed, and gives the
// time the oldest of them was appended (zero when there is none).
func OutboxPending(db DBTX) (n int64, oldest time.Time, err error) {
	var at sql.NullInt64
	err = db.QueryRow(`SELECT COUNT(*), MIN(created_at) FROM edge_outbox
		WHERE seq > COALESCE((SELECT acked_seq FROM edge_outbox_meta WHERE id = 1), 0)`).Scan(&n, &at)
	if err == nil && at.Valid {
		oldest = time.Unix(at.Int64, 0).UTC()
	}
	return n, oldest, err
}

// TrimOutbox deletes the confirmed records appended before ackedBefore —
// they are kept that long so that a central restored from a backup can be
// sent them again — and every record appended before anyBefore, confirmed or
// not: an outbox nobody takes from must not fill the disk. It returns how
// many of each it deleted; lost are records central never confirmed.
func TrimOutbox(db DBTX, ackedBefore, anyBefore time.Time) (acked, lost int64, err error) {
	err = inOwnTx(db, func(tx DBTX) error {
		res, err := tx.Exec(`DELETE FROM edge_outbox WHERE created_at < ?
			AND seq > COALESCE((SELECT acked_seq FROM edge_outbox_meta WHERE id = 1), 0)`, anyBefore.Unix())
		if err != nil {
			return err
		}
		if lost, err = res.RowsAffected(); err != nil {
			return err
		}
		res, err = tx.Exec(`DELETE FROM edge_outbox WHERE created_at < ?
			AND seq <= COALESCE((SELECT acked_seq FROM edge_outbox_meta WHERE id = 1), 0)`, ackedBefore.Unix())
		if err != nil {
			return err
		}
		acked, err = res.RowsAffected()
		return err
	})
	return acked, lost, err
}
