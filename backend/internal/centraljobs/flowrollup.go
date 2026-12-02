package centraljobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
)

const (
	// flowRollupMaxLookback bounds every re-roll of flow_1h: an older hour
	// may already be partly swept from flow_1m and would be overwritten with
	// what is left of it. The bound is the shorter of this and flow_1m's
	// retention less an hour.
	flowRollupMaxLookback = 3 * time.Hour
	// flowRollupStartupHours is how many complete hours a start re-rolls.
	flowRollupStartupHours = 3
	// flowRollupRecentHours is how many every rollup re-rolls: a flow that
	// ended late may still have added to the hour before.
	flowRollupRecentHours = 2
	// flowFinalLag: where nothing says how far the flow minutes are final (no
	// collector flushes on this instance), an hour is rolled this long after
	// it ended. A minute is flushed three minutes after it ended.
	flowFinalLag = 5 * time.Minute
)

// FlowRollup rolls flow_1m into flow_1h — rows and meta, per exporter, an
// hour at a time — and keeps how far it got. It ran inside the flow
// collector's writer, so an instance without a flow listener rolled nothing
// up; as a job it runs wherever the minutes are stored.
type FlowRollup struct {
	db    *sql.DB
	topN  func() int           // conversations kept per interface pair and hour (flow_top_n_hourly)
	keep  func() time.Duration // how long flow_1m is kept (flow_1m_days)
	final func() time.Time

	mu            sync.Mutex
	rolledThrough time.Time
}

// NewFlowRollup returns the hourly flow rollup of db. topN is how many
// conversations an hour keeps per interface pair, keep how long the 1-minute
// rows are kept; both are asked at every run, so the settings behind them
// apply without a restart.
func NewFlowRollup(db *sql.DB, topN func() int, keep func() time.Duration) *FlowRollup {
	return &FlowRollup{db: db, topN: topN, keep: keep}
}

// UseFinal says how far the flow minutes are final: every minute before the
// time final returns is complete in flow_1m (the flow collector's
// FlushedThrough). Zero, or no final at all: the clock minus flowFinalLag.
// Call before the first run.
func (r *FlowRollup) UseFinal(final func() time.Time) {
	r.final = final
}

// RolledThrough is the exclusive end of the newest hour rolled into flow_1h
// (UTC); zero before the first rollup. Nil-safe.
func (r *FlowRollup) RolledThrough() time.Time {
	if r == nil {
		return time.Time{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rolledThrough
}

// CatchUp re-rolls the last flowRollupStartupHours complete hours before
// now's — covering the hour a stopped process was in — and then every older
// hour that has minutes but no hourly row (a downtime longer than that: the
// hour in progress at shutdown, or one whose rollup never ran), within
// flow_1m's retention less an hour. Such an hour has no hourly row to
// overwrite, so the look-back bound does not apply to it.
func (r *FlowRollup) CatchUp(_ context.Context, now time.Time) error {
	hour := now.UTC().Truncate(time.Hour)
	errs := []error{r.reroll(hour, flowRollupStartupHours)}

	lo := hour.Add(-(r.keep() - time.Hour))
	hours, err := queries.UnrolledFlowHours(r.db, lo, hour)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("hours left unrolled: %w", err))...)
	}
	topN := r.topN()
	for _, h := range hours {
		if err := queries.RollupFlows1h(r.db, h.ExporterID, h.Hour, topN); err != nil {
			errs = append(errs, fmt.Errorf("rollup %s of exporter %d: %w", h.Hour.Format("2006-01-02 15:04"), h.ExporterID, err))
		}
	}
	if len(hours) > 0 {
		log.Printf("flow rollup: rolled %d hour(s) left unrolled by the previous run", len(hours))
	}
	return errors.Join(errs...)
}

// Roll re-rolls the last flowRollupRecentHours hours once the minutes are
// final through an hour it has not rolled yet.
func (r *FlowRollup) Roll(_ context.Context, now time.Time) error {
	var through time.Time
	if r.final != nil {
		through = r.final()
	}
	if through.IsZero() {
		through = now.Add(-flowFinalLag)
	}
	hour := through.UTC().Truncate(time.Hour)
	r.mu.Lock()
	due := hour.After(r.rolledThrough)
	r.mu.Unlock()
	if !due {
		return nil
	}
	return r.reroll(hour, flowRollupRecentHours)
}

// reroll rolls the hours complete hours before end into flow_1h for every
// exporter — never one further back than the look-back bound — and advances
// RolledThrough to end.
func (r *FlowRollup) reroll(end time.Time, hours int) error {
	lookback := min(flowRollupMaxLookback, r.keep()-time.Hour)
	exporters, err := queries.ListFlowExporters(r.db)
	if err != nil {
		return fmt.Errorf("list exporters: %w", err)
	}
	topN := r.topN()
	var errs []error
	for h := end.Add(-time.Duration(hours) * time.Hour); h.Before(end); h = h.Add(time.Hour) {
		if h.Before(end.Add(-lookback)) {
			continue
		}
		for _, e := range exporters {
			if err := queries.RollupFlows1h(r.db, e.ID, h, topN); err != nil {
				errs = append(errs, fmt.Errorf("rollup %s of %s: %w", h.Format("15:04"), e.Name, err))
			}
		}
	}
	r.mu.Lock()
	if end.After(r.rolledThrough) {
		r.rolledThrough = end
	}
	r.mu.Unlock()
	return errors.Join(errs...)
}

// Job is the rollup as the scheduler runs it: the catch-up at the start of
// leadership, then a look every rollupCheck — or, driven, whenever a flush of
// the flow collector crosses an hour.
func (r *FlowRollup) Job(driven bool) Job {
	return Job{
		Name:   JobFlowRollup,
		Begin:  r.CatchUp,
		Run:    r.Roll,
		Every:  func(time.Time) time.Duration { return rollupCheck },
		First:  rollupCheck,
		Driven: driven,
	}
}
