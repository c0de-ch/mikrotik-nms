package ingest

import (
	"fmt"
	"log"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// ApplyAuditPassStarted records the start of a pass
// (edgeproto.KindAuditPassStarted; queries.InsertAuditRun): a running
// device_audit_runs row, started_at the pass's start in unix seconds.
func ApplyAuditPassStarted(tx queries.DBTX, o edgeproto.Observation) error {
	s, ok := o.Body.(edgeproto.AuditPassStarted)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.AuditPassStarted", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" {
		return fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	if _, err := queries.InsertAuditRun(tx, &queries.AuditRun{DeviceID: o.Subject, Kind: s.Kind, Reason: s.Reason,
		AlertID: s.AlertID, RequestedBy: s.RequestedBy, StartedAt: s.StartedAt}); err != nil {
		return fmt.Errorf("ingest: start the %s of %s: %w", s.Kind, o.Subject, err)
	}
	return nil
}

// ApplyAuditPassFinished stores how a pass ended
// (edgeproto.KindAuditPassFinished), all of it in the Emit's transaction:
//
//   - the pass's row (queries.FinishAuditPass, by device, kind and start) —
//     first, so the transaction writes before it reads;
//   - for a pass that judged: each finding upserted with its explanation and
//     fix, seen at the pass's end (queries.UpsertAuditFinding), in the
//     pass's order; the device's audit findings of the evaluated kinds it no
//     longer found removed (DeleteAuditFindingsExcept); and those of the
//     shared kinds it no longer saw let go of (ReleaseAuditFindings) — a
//     foreign finding is held, never kept by the removal;
//   - the snapshot, only when its hash differs from the device's newest
//     stored one (queries.LatestDeviceAudit, then InsertDeviceAudit, taken at
//     the pass's end, with the pass's findings). A new snapshot that
//     replaces an older one is a configuration change, and is logged.
func ApplyAuditPassFinished(tx queries.DBTX, o edgeproto.Observation) error {
	f, ok := o.Body.(edgeproto.AuditPassFinished)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.AuditPassFinished", o.Kind, o.Subject, o.Body)
	}
	id := o.Subject
	if id == "" {
		return fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	if err := queries.FinishAuditPass(tx, &queries.AuditRun{DeviceID: id, Kind: f.Kind, StartedAt: f.StartedAt,
		FinishedAt: f.FinishedAt, Status: f.Status, Reads: f.Reads, FailedReads: f.FailedReads, Hash: f.Hash,
		Detail: f.Detail, Runtime: f.Runtime, Findings: f.Findings, Checks: f.Checks}); err != nil {
		return fmt.Errorf("ingest: finish the %s of %s: %w", f.Kind, id, err)
	}
	if f.Judged {
		if err := storeAuditFindings(tx, id, f); err != nil {
			return err
		}
	}
	if f.Snapshot != nil {
		last, err := queries.LatestDeviceAudit(tx, id)
		if err != nil {
			return fmt.Errorf("ingest: the last snapshot of %s: %w", id, err)
		}
		if last == nil || last.Hash != f.Hash {
			if err := queries.InsertDeviceAudit(tx, &queries.DeviceAudit{DeviceID: id, TakenAt: f.FinishedAt, Hash: f.Hash,
				ROSVersion: f.Snapshot.ROSVersion, Snapshot: f.Snapshot.JSON, Findings: f.Findings}); err != nil {
				return fmt.Errorf("ingest: store the snapshot of %s: %w", id, err)
			}
			if last != nil {
				log.Printf("ingest: the configuration of %s changed (audit snapshot %.12s)", id, f.Hash)
			}
		}
	}
	return nil
}

// storeAuditFindings writes what a judging pass found (ApplyAuditPassFinished).
func storeAuditFindings(tx queries.DBTX, id string, f edgeproto.AuditPassFinished) error {
	keep := make([]queries.FindingKey, 0, len(f.Found))
	held := map[string][]string{} // shared kind → the details this pass saw
	for _, found := range f.Found {
		row := &queries.DeviceFinding{DeviceID: id, Kind: found.Kind, Severity: found.Severity, Detail: found.Detail,
			Title: found.Title, Explanation: found.Explanation}
		for _, step := range found.Fix {
			row.Fix = append(row.Fix, queries.FindingFix{Text: step.Text, Commands: step.Commands, ReadOnly: step.ReadOnly, Window: step.Window})
		}
		if err := queries.UpsertAuditFinding(tx, row, f.FinishedAt); err != nil {
			return fmt.Errorf("ingest: finding %s of %s: %w", found.Kind, id, err)
		}
		if found.Foreign {
			held[found.Kind] = append(held[found.Kind], found.Detail)
			continue
		}
		keep = append(keep, queries.FindingKey{Kind: found.Kind, Detail: found.Detail})
	}
	if _, err := queries.DeleteAuditFindingsExcept(tx, id, f.Evaluated, keep); err != nil {
		return fmt.Errorf("ingest: remove the findings that are gone from %s: %w", id, err)
	}
	for _, kind := range f.Shared {
		if _, err := queries.ReleaseAuditFindings(tx, id, kind, held[kind]); err != nil {
			return fmt.Errorf("ingest: let go of the %s findings that are gone from %s: %w", kind, id, err)
		}
	}
	return nil
}

// ApplyAuditPassesCutOff closes every pass still marked running
// (edgeproto.KindAuditPassesCutOff; queries.AbortRunningAuditRuns): aborted,
// finished at ObservedAt, with the body's detail.
func ApplyAuditPassesCutOff(tx queries.DBTX, o edgeproto.Observation) error {
	c, ok := o.Body.(edgeproto.AuditPassesCutOff)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.AuditPassesCutOff", o.Kind, o.Subject, o.Body)
	}
	n, err := queries.AbortRunningAuditRuns(tx, o.ObservedAt, c.Detail)
	if err != nil {
		return fmt.Errorf("ingest: close the passes cut off: %w", err)
	}
	if n > 0 {
		log.Printf("ingest: %d audit pass(es) were cut off (%s)", n, c.Detail)
	}
	return nil
}
