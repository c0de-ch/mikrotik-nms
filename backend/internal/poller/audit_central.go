package poller

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/alerts"
	"github.com/mikrotik-nms/backend/internal/database/queries"
)

// The central, database-only side of the hygiene audit: the CPU watch that
// follows an accepted flow exporter (G6) and the retention of the audit
// tables. Neither reads a device; the passes themselves are the Auditor's.

const (
	// flowBaselineWindow is the span the CPU baseline of a flow-export watch
	// is taken over, and flowBaselineMinMinutes how many sampled minutes it
	// needs to count.
	flowBaselineWindow     = 24 * time.Hour
	flowBaselineMinMinutes = 30
	// flowWatchFirst is when the watcher first runs after the start, and
	// flowWatchEvery how often after that: the accepted exporters become
	// watches within it. The watches that are over are looked for every
	// alertScanEvery.
	flowWatchFirst = auditLoopDelay
	flowWatchEvery = pollerTick
)

// Retention of the audit tables: passes for 30 days, superseded snapshots
// for a year (a device's newest one is always kept), flow-export watches
// for a week.
const (
	auditRunRetention      = 30 * 24 * time.Hour
	auditSnapshotRetention = 365 * 24 * time.Hour
	flowWatchRetention     = 7 * 24 * time.Hour
)

// acceptedExporter is one call of the flow collector's accept hook.
type acceptedExporter struct {
	exporter queries.FlowExporter
	at       time.Time
}

// FlowExportWatcher starts the CPU watch of a device whose flow exporter was
// accepted (flow_export_watches, read by the flow_export_cpu_high rule) and
// ends the watches that are over. It runs as the central job
// flow-export-watch, on an instance that polls: the accepts come from its
// flow collector.
type FlowExportWatcher struct {
	db *sql.DB
	// collectorPort is the flow collector's listen port (0 = none), for the
	// watch's rollback text.
	collectorPort int
	accepted      chan acceptedExporter

	mu      sync.Mutex
	endedAt time.Time // when the watches that are over were last looked for
}

// NewFlowExportWatcher builds the watcher; collectorPort is the flow
// collector's listen port.
func NewFlowExportWatcher(db *sql.DB, collectorPort int) *FlowExportWatcher {
	return &FlowExportWatcher{db: db, collectorPort: collectorPort, accepted: make(chan acceptedExporter, 32)}
}

// NoteExporterAccepted is the flow collector's accept hook
// (flow.Collector.UseAcceptHook): the collector started accepting an
// exporter, and the CPU watch of its device begins (G6). It never blocks —
// a full queue drops the watch rather than hold the collector's worker up.
func (w *FlowExportWatcher) NoteExporterAccepted(e queries.FlowExporter, at time.Time) {
	select {
	case w.accepted <- acceptedExporter{exporter: e, at: at}:
	default:
		log.Printf("poller audit: the flow-export watch of %s could not be queued", e.Address)
	}
}

// run is one run of the job: the accepts since the last become watches, and
// — every alertScanEvery — the watches that are over end.
func (w *FlowExportWatcher) run(_ context.Context, now time.Time) error {
	w.startWatches(now)
	w.mu.Lock()
	due := w.endedAt.IsZero() || now.Sub(w.endedAt) >= alertScanEvery || now.Before(w.endedAt)
	if due {
		w.endedAt = now
	}
	w.mu.Unlock()
	if !due {
		return nil
	}
	open, err := queries.ListOpenAlerts(w.db)
	if err != nil {
		return fmt.Errorf("list the open alerts: %w", err)
	}
	w.endWatches(open, now)
	return nil
}

// endWatches removes the CPU watches that are over: the half hour after the
// accept has passed (alerts.FlowExportWatchRunning) and no
// flow_export_cpu_high alert is open for the device — it never fired, or it
// has resolved. From then on the rule could only keep an open alert, and
// there is none: the row has nothing left to say. open are the open alerts.
// (A removed exporter takes its watch with it at once: queries.DeleteFlowExporter.)
func (w *FlowExportWatcher) endWatches(open []queries.Alert, now time.Time) {
	watches, err := queries.ListFlowExportWatches(w.db)
	if err != nil || len(watches) == 0 {
		return
	}
	alerting := map[string]bool{}
	for _, al := range open {
		if al.Rule == alerts.RuleFlowExportCPUHigh {
			alerting[al.DeviceID] = true
		}
	}
	for _, wt := range watches {
		if alerts.FlowExportWatchRunning(wt.AcceptedAt, now) || alerting[wt.DeviceID] {
			continue
		}
		// By the accept it belongs to: a watch started again meanwhile stays.
		if err := queries.EndFlowExportWatch(w.db, wt.DeviceID, wt.AcceptedAt); err != nil {
			log.Printf("poller audit: end the flow-export watch of %s: %v", wt.Address, err)
		}
	}
}

// startWatches turns the exporters the flow collector accepted since the
// last run into CPU watches (flow_export_watches): the device, when it was
// accepted, and its average quiet-window CPU of the 24 hours before. The
// flow_export_cpu_high rule does the watching; it reads the database only.
func (w *FlowExportWatcher) startWatches(now time.Time) {
	for {
		var ev acceptedExporter
		select {
		case ev = <-w.accepted:
		default:
			return
		}
		deviceID := ev.exporter.DeviceID
		if deviceID == "" {
			// An exporter an admin added by address: it is a managed
			// device's when the address is one.
			devices, err := queries.ListDevices(w.db)
			if err != nil {
				continue
			}
			for _, d := range devices {
				if d.Address == ev.exporter.Address {
					deviceID = d.ID
				}
			}
		}
		if deviceID == "" {
			continue // not a managed device: nothing to watch
		}
		wt := &queries.FlowExportWatch{DeviceID: deviceID, ExporterID: ev.exporter.ID, Address: ev.exporter.Address,
			CollectorPort: w.collectorPort, AcceptedAt: ev.at}
		avg, minutes, err := queries.DeviceCPUBaseline(w.db, deviceID, ev.at.Add(-flowBaselineWindow), ev.at.Truncate(time.Minute))
		if err == nil && minutes >= flowBaselineMinMinutes {
			wt.Baseline = &avg
		}
		if err := queries.StartFlowExportWatch(w.db, wt); err != nil {
			log.Printf("poller audit: start the flow-export watch of %s: %v", ev.exporter.Address, err)
			continue
		}
		baseline := "no CPU baseline yet"
		if wt.Baseline != nil {
			baseline = fmt.Sprintf("24 h CPU baseline %.0f %%", avg)
		}
		log.Printf("poller audit: watching the CPU of %s for 30 min after its flow export was accepted (%s)", ev.exporter.Address, baseline)
	}
}

// sweepAudit applies the retention of the audit tables (database only).
func sweepAudit(db *sql.DB, now time.Time) {
	if n, err := queries.DeleteOldAuditRuns(db, now.Add(-auditRunRetention)); err != nil {
		log.Printf("poller retention: audit passes: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d old audit passes", n)
	}
	if n, err := queries.DeleteOldDeviceAudits(db, now.Add(-auditSnapshotRetention)); err != nil {
		log.Printf("poller retention: audit snapshots: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d old audit snapshots", n)
	}
	if _, err := queries.DeleteOldFlowExportWatches(db, now.Add(-flowWatchRetention)); err != nil {
		log.Printf("poller retention: flow-export watches: %v", err)
	}
}
