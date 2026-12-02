package queries

import "time"

// Stamp is the time a write stores in the time columns it stamps (last_seen,
// last_polled, updated_at, recorded_at …). Ingest chooses it by its
// semantics (MIKROTIK_NMS_INGEST_SEMANTICS, design 12.2):
//
//   - The zero Stamp is the database's own clock: the statement writes
//     CURRENT_TIMESTAMP, as every one did before v2 — ingest semantics v1,
//     and every write that is no observation (an admin's action, a central
//     job).
//   - StampAt(t) is the time the device was read — the observation's
//     observed_at, ingest semantics v2 — however long after the read the row
//     is written.
//
// Either way the column holds the same text: CURRENT_TIMESTAMP's layout, in
// UTC (sqlTime), so every reader compares both alike.
type Stamp struct{ t time.Time }

// StampAt is the stamp of an observation made at t. A zero t is the
// database's clock.
func StampAt(t time.Time) Stamp {
	return Stamp{t: t}
}

// arg binds s for a statement that writes COALESCE(?, CURRENT_TIMESTAMP):
// NULL for the database's clock, the time in CURRENT_TIMESTAMP's layout for
// an observation's.
func (s Stamp) arg() any {
	if s.t.IsZero() {
		return nil
	}
	return sqlTime(s.t)
}

// Observed reports whether s is an observation's time — ingest semantics v2
// — and not the database's clock. Under v2 the parts of a minute are merged
// (MergePortMinutes, MergeDeviceMinutes) where v1 replaces the row.
func (s Stamp) Observed() bool {
	return !s.t.IsZero()
}

// Time is the observation's time in UTC, zero for the database's clock: for
// the writers that take a Go time and fall back to time.Now() when it is
// zero (a ping sample, a traceroute, an audit-log entry).
func (s Stamp) Time() time.Time {
	if s.t.IsZero() {
		return time.Time{}
	}
	return s.t.UTC()
}
