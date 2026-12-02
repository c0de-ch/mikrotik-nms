package ingest

import (
	"errors"
	"fmt"
	"log"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// Apply units (design 5.6, ingest semantics v2): every observation of an
// Emit is applied under a savepoint of its own, so a record the database
// cannot take — a row for a target that was deleted, a value a constraint
// refuses, a part that would fill its minute past 60 seconds — is taken back
// alone and kept in ingest_quarantine, and the records around it are stored.
// One bad record can then never stop a stream; under v1 it fails its whole
// Emit, as it always did.
//
// What a unit isolates is a data error — an error of the record: SQLite's
// CONSTRAINT, MISMATCH, TOOBIG and RANGE, and a minute's coverage overflow
// (queries.CoverageError). Anything else still fails the Emit whole and is
// rolled back with it: a database that is busy, locked, full or failing
// (retrying makes sense, and nothing is quarantined for it), and an error of
// this program — a body of the wrong type, an observation without its time,
// a statement that does not parse — which must stay loud.
//
// A minute batch (port_minutes.seen, device_minutes.seen) holds the rows of
// many devices: when it fails with a data error it is taken back and applied
// again row by row, each under its own savepoint, so only the rows at fault
// are quarantined.

// unitSavepoint names the savepoint of the unit being applied; units do not
// nest.
const unitSavepoint = "ingest_unit"

// Reasons a record is quarantined for by an apply unit: the reason column
// starts with one of them, followed by what the database said.
const (
	// ReasonDataError: a constraint, type or size the database refused.
	ReasonDataError = "data_error"
	// ReasonClock: with the record its minute would be covered for more
	// seconds than a minute has.
	ReasonClock = "clock"
	// ReasonUnknownKind: no apply function for the record's kind (a newer
	// sender's).
	ReasonUnknownKind = "unknown_kind"
)

// SQLite's primary result codes of an error that is the record's.
const (
	sqliteTooBig     = 18
	sqliteConstraint = 19
	sqliteMismatch   = 20
	sqliteRange      = 25
)

// dataError reports whether err is an error of the record being applied —
// one that applying it again would meet again — and the quarantine reason
// for it.
func dataError(err error) (reason string, ok bool) {
	var over *queries.CoverageError
	if errors.As(err, &over) {
		return ReasonClock + ": " + over.Error(), true
	}
	// The driver's error says which SQLite result code it is; the low byte is
	// the primary code (787, FOREIGN KEY, is CONSTRAINT 19).
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		switch coded.Code() & 0xff {
		case sqliteConstraint, sqliteMismatch, sqliteTooBig, sqliteRange:
			return ReasonDataError + ": " + err.Error(), true
		}
	}
	return "", false
}

// inSavepoint runs apply under a savepoint in tx: released when it succeeds,
// rolled back to — nothing of apply is then written — when it fails. An
// error of the savepoint statements themselves is no data error: it fails
// the Emit.
func inSavepoint(tx queries.DBTX, apply func() ([]Notice, error)) ([]Notice, error) {
	if _, err := tx.Exec(`SAVEPOINT ` + unitSavepoint); err != nil {
		return nil, fmt.Errorf("ingest: begin an apply unit: %w", err)
	}
	notices, err := apply()
	if err != nil {
		if _, undo := tx.Exec(`ROLLBACK TO ` + unitSavepoint); undo != nil {
			return nil, fmt.Errorf("ingest: take an apply unit back (it failed: %v): %w", err, undo)
		}
		if _, undo := tx.Exec(`RELEASE ` + unitSavepoint); undo != nil {
			return nil, fmt.Errorf("ingest: end an apply unit (it failed: %v): %w", err, undo)
		}
		return nil, err
	}
	if _, err := tx.Exec(`RELEASE ` + unitSavepoint); err != nil {
		return nil, fmt.Errorf("ingest: end an apply unit: %w", err)
	}
	return notices, nil
}

// applyUnit applies o under v2 as an apply unit: stored, or — for a data
// error — quarantined in tx with nothing of it written, a minute batch row
// by row. Its error is one that fails the Emit.
func applyUnit(tx queries.DBTX, o edgeproto.Observation) ([]Notice, error) {
	if _, known := applyFuncs[o.Kind]; !known {
		return nil, setAside(tx, o.Kind, o.Subject, unitDevice(o), o.OwnerGen, ReasonUnknownKind, o.Body)
	}
	notices, err := inSavepoint(tx, func() ([]Notice, error) { return V2.Apply(tx, o) })
	if err == nil {
		return notices, nil
	}
	reason, isData := dataError(err)
	if !isData {
		return nil, err
	}
	rows := batchRows(o)
	if len(rows) == 0 {
		return nil, setAside(tx, o.Kind, o.Subject, unitDevice(o), o.OwnerGen, reason, o.Body)
	}
	// The batch is taken back; its rows one by one.
	for _, row := range rows {
		n, err := inSavepoint(tx, func() ([]Notice, error) { return V2.Apply(tx, row.obs) })
		if err == nil {
			notices = append(notices, n...)
			continue
		}
		reason, isData := dataError(err)
		if !isData {
			return nil, err
		}
		if err := setAside(tx, o.Kind, o.Subject, row.deviceID, o.OwnerGen, reason, row.body); err != nil {
			return nil, err
		}
	}
	return notices, nil
}

// setAside quarantines a record (or a row of a batch) an apply unit could
// not store, in tx, and logs it.
func setAside(tx queries.DBTX, kind edgeproto.Kind, subject, deviceID string, gen int64, reason string, body any) error {
	log.Printf("ingest: quarantined a %s record of %s: %s", kind, nonemptyDevice(deviceID, subject), reason)
	return keepQuarantined(tx, kind, subject, deviceID, gen, reason, body)
}

// unitDevice is the device a quarantined record is filed under: its subject
// for a kind keyed to a device, none for the others.
func unitDevice(o edgeproto.Observation) string {
	if edgeproto.ScopeOf(o.Kind) == edgeproto.ScopeDevice {
		return o.Subject
	}
	return ""
}

// batchRow is one row of a minute batch as an observation of its own.
type batchRow struct {
	obs      edgeproto.Observation
	deviceID string
	body     any // what is quarantined: the row
}

// batchRows splits a minute batch into one observation per row; nil for
// every other kind.
func batchRows(o edgeproto.Observation) []batchRow {
	switch b := o.Body.(type) {
	case edgeproto.PortMinutesSeen:
		rows := make([]batchRow, 0, len(b.Rows))
		for _, r := range b.Rows {
			one := o
			one.Body = edgeproto.PortMinutesSeen{Rows: []edgeproto.PortMinute{r}}
			rows = append(rows, batchRow{obs: one, deviceID: r.DeviceID, body: r})
		}
		return rows
	case edgeproto.DeviceMinutesSeen:
		rows := make([]batchRow, 0, len(b.Rows))
		for _, r := range b.Rows {
			one := o
			one.Body = edgeproto.DeviceMinutesSeen{Rows: []edgeproto.DeviceMinute{r}}
			rows = append(rows, batchRow{obs: one, deviceID: r.DeviceID, body: r})
		}
		return rows
	}
	return nil
}
