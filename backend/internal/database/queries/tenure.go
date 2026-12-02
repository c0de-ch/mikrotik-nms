package queries

import (
	"database/sql"
	"time"
)

// Ownership tenure (design 5.5): one owner per device at a time. Until the
// edges exist (M2) the only owner is EdgeLocal, this process's own pollers.

// EdgeLocal is the pseudo-edge of the monolith's pollers.
const EdgeLocal = "local"

// Subject kinds and states of an ownership_tenure row.
const (
	TenureDevice = "device"

	TenurePending   = "pending"
	TenureActive    = "active"
	TenureReleasing = "releasing"
	TenureReleased  = "released"
	TenureForced    = "forced"
)

// Tenure is one generation of a subject's ownership.
type Tenure struct {
	SubjectKind string
	SubjectID   string
	Generation  int64
	EdgeID      string
	State       string
	GrantedAt   time.Time
	// ReleaseObservedAt is, after a release, the owner's clock time of the
	// last record read under this generation (zero: none).
	ReleaseObservedAt time.Time
}

// grantLocalTenure gives deviceID generation 1 under EdgeLocal unless it has
// any tenure already.
func grantLocalTenure(db DBTX, deviceID, actor string, now time.Time) error {
	_, err := db.Exec(`INSERT INTO ownership_tenure (subject_kind, subject_id, generation, edge_id, state, granted_at, actor, reason)
		SELECT ?, ?, 1, ?, ?, ?, ?, 'the monolith''s pollers'
		WHERE NOT EXISTS (SELECT 1 FROM ownership_tenure WHERE subject_kind = ? AND subject_id = ?)`,
		TenureDevice, deviceID, EdgeLocal, TenureActive, now.Unix(), actor, TenureDevice, deviceID)
	return err
}

// EnsureLocalTenures gives every device without a tenure generation 1 under
// EdgeLocal — at a start, for the devices an older binary created — and
// reports how many it gave one.
func EnsureLocalTenures(db *sql.DB, now time.Time) (int64, error) {
	res, err := db.Exec(`INSERT INTO ownership_tenure (subject_kind, subject_id, generation, edge_id, state, granted_at, actor, reason)
		SELECT ?, d.id, 1, ?, ?, ?, 'startup', 'the monolith''s pollers'
		FROM devices d
		WHERE NOT EXISTS (SELECT 1 FROM ownership_tenure t WHERE t.subject_kind = ? AND t.subject_id = d.id)`,
		TenureDevice, EdgeLocal, TenureActive, now.Unix(), TenureDevice)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListDeviceTenures returns every generation of every device's tenure.
func ListDeviceTenures(db *sql.DB) ([]Tenure, error) {
	rows, err := db.Query(`SELECT subject_kind, subject_id, generation, edge_id, state, granted_at, COALESCE(release_observed_at, 0)
		FROM ownership_tenure WHERE subject_kind = ? ORDER BY subject_id, generation`, TenureDevice)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tenure
	for rows.Next() {
		var t Tenure
		var granted, observed int64
		if err := rows.Scan(&t.SubjectKind, &t.SubjectID, &t.Generation, &t.EdgeID, &t.State, &granted, &observed); err != nil {
			return nil, err
		}
		t.GrantedAt = time.Unix(granted, 0).UTC()
		if observed > 0 {
			t.ReleaseObservedAt = time.Unix(observed, 0).UTC()
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// deleteDeviceTenures removes a deleted device's tenure rows.
func deleteDeviceTenures(db DBTX, deviceID string) error {
	_, err := db.Exec(`DELETE FROM ownership_tenure WHERE subject_kind = ? AND subject_id = ?`, TenureDevice, deviceID)
	return err
}

// Quarantined is a record ingest kept out: fenced by ownership
// (MIKROTIK_NMS_TENURE=enforce), or one an apply unit could not store
// (ingest semantics v2: a data error, a minute's coverage overflow, an
// unknown kind — Reason says which).
type Quarantined struct {
	At       time.Time
	Kind     string
	Subject  string
	DeviceID string // "" when the record names none
	OwnerGen int64
	Reason   string
	Body     string // the record's body as JSON
}

// InsertQuarantined keeps a record that was kept out.
func InsertQuarantined(db DBTX, q Quarantined) error {
	_, err := db.Exec(`INSERT INTO ingest_quarantine (at, kind, subject, device_id, owner_gen, reason, body)
		VALUES (?, ?, ?, NULLIF(?, ''), ?, ?, ?)`, q.At.Unix(), q.Kind, q.Subject, q.DeviceID, q.OwnerGen, q.Reason, q.Body)
	return err
}

// ListQuarantined returns the newest fenced records, newest first.
func ListQuarantined(db *sql.DB, limit int) ([]Quarantined, error) {
	rows, err := db.Query(`SELECT at, kind, subject, COALESCE(device_id, ''), owner_gen, reason, COALESCE(body, '')
		FROM ingest_quarantine ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Quarantined
	for rows.Next() {
		var q Quarantined
		var at int64
		if err := rows.Scan(&at, &q.Kind, &q.Subject, &q.DeviceID, &q.OwnerGen, &q.Reason, &q.Body); err != nil {
			return nil, err
		}
		q.At = time.Unix(at, 0).UTC()
		out = append(out, q)
	}
	return out, rows.Err()
}

// DeleteOldQuarantined removes the quarantined records older than before.
func DeleteOldQuarantined(db *sql.DB, before time.Time) (int64, error) {
	res, err := db.Exec(`DELETE FROM ingest_quarantine WHERE at < ?`, before.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// TrimQuarantined keeps the newest keep quarantined records and removes the
// older ones: a record that is refused on every pass must not fill the disk
// before its week is over.
func TrimQuarantined(db *sql.DB, keep int) (int64, error) {
	res, err := db.Exec(`DELETE FROM ingest_quarantine
		 WHERE id <= (SELECT id FROM ingest_quarantine ORDER BY id DESC LIMIT 1 OFFSET ?)`, keep)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
