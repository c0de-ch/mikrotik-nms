package centraljobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
)

const (
	// rollupStartupRollback is how many complete hours a start always
	// re-rolls into port_stats_1h and device_hours.
	rollupStartupRollback = 3 * time.Hour
	// rollupMaxRollback bounds every re-roll. Never look back further: an
	// older hour may be only partly present in port_stats_1m and would be
	// overwritten with partial data. The sweep keeps at least one day of 1m
	// rows (port_stats_1m_days >= 1), so every hour starting at or after
	// floorHour(now)-23h is complete.
	rollupMaxRollback = 23 * time.Hour
	// rollupRecent is how many hours every rollup re-rolls: a late reply may
	// have been carried into the first minute of the hour before.
	rollupRecent = 2 * time.Hour
	// rollupFinalLag: where nothing says how far the minutes are final (no
	// collector flushes on this instance), an hour is rolled this long after
	// it ended; rollupCheck is how often the scheduler looks then.
	rollupFinalLag = 5 * time.Minute
	rollupCheck    = time.Minute
)

// PortRollup rolls port_stats_1m into port_stats_1h and device_minutes into
// device_hours, an hour at a time, and keeps how far it got.
type PortRollup struct {
	db    *sql.DB
	final func() time.Time

	mu            sync.Mutex
	rolledThrough time.Time
}

// NewPortRollup returns the hourly rollup of db.
func NewPortRollup(db *sql.DB) *PortRollup {
	return &PortRollup{db: db}
}

// UseFinal says how far the minutes are final: every minute before the time
// final returns is complete in port_stats_1m and device_minutes (the
// port-stats collector's FlushedThrough). Zero, or no final at all: the
// clock minus rollupFinalLag. Call before the first run.
func (r *PortRollup) UseFinal(final func() time.Time) {
	r.final = final
}

// RolledThrough is the exclusive end of the newest rolled hour (UTC); zero
// before the first rollup. Nil-safe.
func (r *PortRollup) RolledThrough() time.Time {
	if r == nil {
		return time.Time{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rolledThrough
}

// CatchUp re-rolls the complete hours before now's hour since the newest
// hourly bucket — at least the last rollupStartupRollback, at most
// rollupMaxRollback — covering the hour a stopped process was in.
func (r *PortRollup) CatchUp(_ context.Context, now time.Time) error {
	hour := now.UTC().Truncate(time.Hour)
	from := hour.Add(-rollupMaxRollback)
	var errs []error
	if newest, ok, err := queries.LatestPortStatsBucket(r.db, queries.PortStats1h); err != nil {
		errs = append(errs, fmt.Errorf("newest hourly bucket: %w", err))
	} else if ok && newest.After(from) {
		from = newest
	}
	from = minTime(from, hour.Add(-rollupStartupRollback))
	if err := queries.RollupPortStats1h(r.db, from, hour); err != nil {
		errs = append(errs, fmt.Errorf("startup rollup: %w", err))
	}
	if err := queries.RollupDeviceHours(r.db, from, hour); err != nil {
		errs = append(errs, fmt.Errorf("startup rollup of device hours: %w", err))
	}
	r.mu.Lock()
	if hour.After(r.rolledThrough) {
		r.rolledThrough = hour
	}
	r.mu.Unlock()
	return errors.Join(errs...)
}

// Roll rolls the hours that are final at now and not rolled yet: the last
// two, and every hour since the last rollup when that is longer ago (a
// stalled process), bounded like CatchUp.
func (r *PortRollup) Roll(_ context.Context, now time.Time) error {
	var through time.Time
	if r.final != nil {
		through = r.final()
	}
	if through.IsZero() {
		through = now.Add(-rollupFinalLag)
	}
	hour := through.UTC().Truncate(time.Hour)
	r.mu.Lock()
	roll := hour.After(r.rolledThrough)
	from := hour.Add(-rollupRecent)
	if !r.rolledThrough.IsZero() && r.rolledThrough.Before(from) {
		from = maxTime(r.rolledThrough, hour.Add(-rollupMaxRollback))
	}
	r.mu.Unlock()
	if !roll {
		return nil
	}
	var errs []error
	if err := queries.RollupPortStats1h(r.db, from, hour); err != nil {
		errs = append(errs, fmt.Errorf("hourly rollup to %s: %w", hour.Format(time.RFC3339), err))
	}
	if err := queries.RollupDeviceHours(r.db, from, hour); err != nil {
		errs = append(errs, fmt.Errorf("hourly rollup of device hours to %s: %w", hour.Format(time.RFC3339), err))
	}
	r.mu.Lock()
	if hour.After(r.rolledThrough) {
		r.rolledThrough = hour
	}
	r.mu.Unlock()
	return errors.Join(errs...)
}

// Job is the rollup as the scheduler runs it: the catch-up at the start of
// leadership, then a look every rollupCheck — or, driven, whenever the
// collector's flush triggers it.
func (r *PortRollup) Job(driven bool) Job {
	return Job{
		Name:   JobPortRollup,
		Begin:  r.CatchUp,
		Run:    r.Roll,
		Every:  func(time.Time) time.Duration { return rollupCheck },
		First:  rollupCheck,
		Driven: driven,
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
