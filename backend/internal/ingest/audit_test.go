package ingest

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

func passStarted(deviceID string, s edgeproto.AuditPassStarted) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindAuditPassStarted, Subject: deviceID, Body: s}
}

func passFinished(deviceID string, f edgeproto.AuditPassFinished) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindAuditPassFinished, Subject: deviceID, Body: f}
}

const auditRunsQuery = `SELECT device_id, kind, reason, COALESCE(alert_id, 0), COALESCE(requested_by, ''), started_at,
	COALESCE(finished_at, 0), status, reads, failed_reads, COALESCE(hash, ''), COALESCE(detail, ''), COALESCE(runtime, ''),
	findings, checks FROM device_audit_runs ORDER BY id`

const auditFindingsQuery = `SELECT device_id, kind, severity, detail, COALESCE(source, ''), COALESCE(title, ''),
	unixepoch(first_seen), unixepoch(last_seen) FROM device_findings ORDER BY id`

// finishedPass is a complete audit of sw that judged two kinds, found one
// finding of each — the second one a foreign API session, of a kind the
// login watch records too — and read the whole configuration.
func finishedPass(started, finished time.Time, hash string) edgeproto.AuditPassFinished {
	return edgeproto.AuditPassFinished{
		Kind: edgeproto.AuditKindAudit, StartedAt: started, FinishedAt: finished, Status: edgeproto.AuditComplete,
		Reads: 12, Hash: hash, Runtime: `{"cpu_forwarded":1}`, Findings: `[{"kind":"graphing_enabled"}]`, Checks: `[]`,
		Judged: true,
		Found: []edgeproto.AuditFinding{
			{Kind: "graphing_enabled", Severity: "critical", Title: "Graphing", Detail: "interface=all", Explanation: "why",
				Fix: []edgeproto.AuditFixStep{{Text: "turn it off", Commands: []string{"/tool graphing interface print"}, ReadOnly: true}}},
			{Kind: "parallel_api_poller", Severity: "warn", Title: "Another poller", Detail: "user x from 198.51.100.2", Foreign: true},
		},
		Evaluated: []string{"graphing_enabled", "snmp_on_weak_device"}, // a shared kind is never among them
		Shared:    []string{"parallel_api_poller"},
		Snapshot:  &edgeproto.AuditSnapshot{JSON: `{"schema":1}`, ROSVersion: "7.20.4"},
	}
}

// A pass lands as the auditor used to write it: a running row at its start;
// at its end that row — found by device, kind and start — closed with its
// reads, findings and hash, its findings stored with their explanation and
// fix, and its snapshot stored once per hash.
func TestApplyAuditPassStartedAndFinished(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw", "other")
	sink := NewSink(db, nil)
	ctx := context.Background()
	t0 := time.Unix(1_800_000_000, 0).UTC()

	// What the pass must leave alone: another device's run of the same
	// start, a diagnose pass of sw at the same second, an old finding of a
	// kind the pass no longer sees, another device's finding.
	for _, o := range []edgeproto.Observation{
		passStarted("other", edgeproto.AuditPassStarted{Kind: edgeproto.AuditKindAudit, Reason: "scheduled", StartedAt: t0}),
		passStarted("sw", edgeproto.AuditPassStarted{Kind: edgeproto.AuditKindDiagnose, Reason: "cpu_high", AlertID: 5, StartedAt: t0}),
	} {
		if err := sink.Emit(ctx, nil, o); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []*queries.DeviceFinding{
		{DeviceID: "sw", Kind: "snmp_on_weak_device", Severity: "info", Detail: "SNMP enabled", Title: "SNMP"},
		{DeviceID: "other", Kind: "graphing_enabled", Severity: "critical", Detail: "interface=all", Title: "Graphing"},
	} {
		if err := queries.UpsertAuditFinding(db, f, t0.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}

	// The start (the sub-second part goes, as the row keeps seconds).
	if err := sink.Emit(ctx, nil, passStarted("sw", edgeproto.AuditPassStarted{Kind: edgeproto.AuditKindAudit,
		Reason: "admin", RequestedBy: "alice", StartedAt: t0.Add(400 * time.Millisecond)})); err != nil {
		t.Fatal(err)
	}
	s := "1800000000"
	want := []string{
		"other|audit|scheduled|0||" + s + "|0|running|0|0||||[]|[]",
		"sw|diagnose|cpu_high|5||" + s + "|0|running|0|0||||[]|[]",
		"sw|audit|admin|0|alice|" + s + "|0|running|0|0||||[]|[]",
	}
	if got := tableRows(t, db, auditRunsQuery); !slices.Equal(got, want) {
		t.Fatalf("after the start:\n got %q\nwant %q", got, want)
	}

	// The end, one Emit.
	t1 := t0.Add(4 * time.Minute)
	if err := sink.Emit(ctx, nil, passFinished("sw", finishedPass(t0.Add(400*time.Millisecond), t1, "h1"))); err != nil {
		t.Fatal(err)
	}
	want[2] = `sw|audit|admin|0|alice|` + s + `|1800000240|complete|12|0|h1||{"cpu_forwarded":1}|[{"kind":"graphing_enabled"}]|[]`
	if got := tableRows(t, db, auditRunsQuery); !slices.Equal(got, want) {
		t.Fatalf("after the end:\n got %q\nwant %q", got, want)
	}
	f1 := "1800000240"
	wantFindings := []string{
		"other|graphing_enabled|critical|interface=all|audit|Graphing|1799996400|1799996400",
		"sw|graphing_enabled|critical|interface=all|audit|Graphing|" + f1 + "|" + f1,
		"sw|parallel_api_poller|warn|user x from 198.51.100.2|audit|Another poller|" + f1 + "|" + f1,
	}
	if got := tableRows(t, db, auditFindingsQuery); !slices.Equal(got, wantFindings) {
		t.Fatalf("findings:\n got %q\nwant %q", got, wantFindings)
	}
	fix := tableRows(t, db, `SELECT COALESCE(explanation, ''), COALESCE(fix, '') FROM device_findings WHERE device_id = 'sw' AND kind = 'graphing_enabled'`)
	if len(fix) != 1 || fix[0] != `why|[{"text":"turn it off","commands":["/tool graphing interface print"],"read_only":true}]` {
		t.Fatalf("explanation and fix = %q", fix)
	}
	const snaps = `SELECT device_id, taken_at, hash, ros_version, snapshot, findings FROM device_audit ORDER BY id`
	wantSnaps := []string{`sw|` + f1 + `|h1|7.20.4|{"schema":1}|[{"kind":"graphing_enabled"}]`}
	if got := tableRows(t, db, snaps); !slices.Equal(got, wantSnaps) {
		t.Fatalf("snapshots:\n got %q\nwant %q", got, wantSnaps)
	}

	// The next audit: the same configuration (no new snapshot), the foreign
	// session gone (let go of, not removed), the graphing still there.
	t2, t3 := t0.Add(6*time.Hour), t0.Add(6*time.Hour+4*time.Minute)
	next := finishedPass(t2, t3, "h1")
	next.Found = next.Found[:1]
	if err := sink.Emit(ctx, nil, passStarted("sw", edgeproto.AuditPassStarted{Kind: edgeproto.AuditKindAudit, Reason: "scheduled", StartedAt: t2}),
		passFinished("sw", next)); err != nil {
		t.Fatal(err)
	}
	if got := tableRows(t, db, snaps); !slices.Equal(got, wantSnaps) {
		t.Fatalf("an unchanged configuration was stored again: %q", got)
	}
	wantFindings[1] = "sw|graphing_enabled|critical|interface=all|audit|Graphing|" + f1 + "|1800021840"
	wantFindings[2] = "sw|parallel_api_poller|warn|user x from 198.51.100.2||Another poller|" + f1 + "|" + f1
	if got := tableRows(t, db, auditFindingsQuery); !slices.Equal(got, wantFindings) {
		t.Fatalf("findings after the next audit:\n got %q\nwant %q", got, wantFindings)
	}

	// A changed configuration is stored.
	t4 := t0.Add(12 * time.Hour)
	changed := finishedPass(t4, t4.Add(time.Minute), "h2")
	if err := sink.Emit(ctx, nil, passStarted("sw", edgeproto.AuditPassStarted{Kind: edgeproto.AuditKindAudit, Reason: "scheduled", StartedAt: t4}),
		passFinished("sw", changed)); err != nil {
		t.Fatal(err)
	}
	if got := tableRows(t, db, `SELECT hash FROM device_audit ORDER BY id`); !slices.Equal(got, []string{"h1", "h2"}) {
		t.Fatalf("snapshot hashes = %q, want h1 then h2", got)
	}
}

// A pass that judged nothing — aborted — closes its row and leaves every
// finding and snapshot as it was; one whose row is no longer running (a
// restart closed it) or is gone changes nothing.
func TestApplyAuditPassFinishedWithoutJudging(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	sink := NewSink(db, nil)
	ctx := context.Background()
	t0 := time.Unix(1_800_000_000, 0).UTC()
	if err := queries.UpsertAuditFinding(db, &queries.DeviceFinding{DeviceID: "sw", Kind: "graphing_enabled", Severity: "critical",
		Detail: "interface=all", Title: "Graphing"}, t0.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	before := tableRows(t, db, auditFindingsQuery)

	if err := sink.Emit(ctx, nil, passStarted("sw", edgeproto.AuditPassStarted{Kind: edgeproto.AuditKindAudit, Reason: "scheduled", StartedAt: t0})); err != nil {
		t.Fatal(err)
	}
	aborted := edgeproto.AuditPassFinished{Kind: edgeproto.AuditKindAudit, StartedAt: t0, FinishedAt: t0.Add(time.Minute),
		Status: edgeproto.AuditAborted, Reads: 3, Detail: "polling of the device was paused during the pass", Findings: "[]",
		Evaluated: []string{"graphing_enabled"}} // not Judged: Evaluated means nothing
	if err := sink.Emit(ctx, nil, passFinished("sw", aborted)); err != nil {
		t.Fatal(err)
	}
	if got := tableRows(t, db, auditRunsQuery); len(got) != 1 ||
		got[0] != "sw|audit|scheduled|0||1800000000|1800000060|aborted|3|0||polling of the device was paused during the pass||[]|[]" {
		t.Fatalf("aborted run = %q", got)
	}
	if got := tableRows(t, db, auditFindingsQuery); !slices.Equal(got, before) {
		t.Fatalf("an aborted pass changed the findings: %q", got)
	}

	// The row is closed now: a late end of the same pass changes nothing.
	late := finishedPass(t0, t0.Add(2*time.Minute), "h1")
	late.Found = nil
	if err := sink.Emit(ctx, nil, passFinished("sw", late)); err != nil {
		t.Fatal(err)
	}
	if got := tableRows(t, db, `SELECT status FROM device_audit_runs`); !slices.Equal(got, []string{"aborted"}) {
		t.Fatalf("status after a late end = %q", got)
	}
}

// The end of a pass is stored whole or not at all: when its last write fails,
// the row stays running and no finding is written.
func TestApplyAuditPassFinishedIsAllOrNothing(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	sink := NewSink(db, nil)
	ctx := context.Background()
	t0 := time.Unix(1_800_000_000, 0).UTC()
	if err := sink.Emit(ctx, nil, passStarted("sw", edgeproto.AuditPassStarted{Kind: edgeproto.AuditKindAudit, Reason: "scheduled", StartedAt: t0})); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TEMP TRIGGER no_snapshots BEFORE INSERT ON device_audit BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	before := tableRows(t, db, auditRunsQuery)
	if err := sink.Emit(ctx, nil, passFinished("sw", finishedPass(t0, t0.Add(time.Minute), "h1"))); err == nil {
		t.Fatal("the end of the pass was stored although its snapshot was refused")
	}
	if got := tableRows(t, db, auditRunsQuery); !slices.Equal(got, before) {
		t.Fatalf("runs after the failed end = %q, want them as before %q", got, before)
	}
	if n := countOf(t, db, `SELECT COUNT(*) FROM device_findings`); n != 0 {
		t.Fatalf("%d findings stored by a failed end", n)
	}
}

// After a restart nothing runs: every pass on record as running is closed
// as aborted at ObservedAt, with the body's detail; finished ones stay.
func TestApplyAuditPassesCutOff(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "a", "b")
	sink := NewSink(db, nil)
	ctx := context.Background()
	t0 := time.Unix(1_800_000_000, 0).UTC()
	for _, id := range []string{"a", "b"} {
		if err := sink.Emit(ctx, nil, passStarted(id, edgeproto.AuditPassStarted{Kind: edgeproto.AuditKindAudit, Reason: "scheduled", StartedAt: t0})); err != nil {
			t.Fatal(err)
		}
	}
	done := finishedPass(t0, t0.Add(time.Minute), "h1")
	done.Found, done.Snapshot = nil, nil
	if err := sink.Emit(ctx, nil, passFinished("b", done)); err != nil {
		t.Fatal(err)
	}
	cut := edgeproto.Observation{Kind: edgeproto.KindAuditPassesCutOff, ObservedAt: t0.Add(time.Hour),
		Body: edgeproto.AuditPassesCutOff{Detail: "the NMS restarted during the pass"}}
	if err := sink.Emit(ctx, nil, cut); err != nil {
		t.Fatal(err)
	}
	got := tableRows(t, db, `SELECT device_id, status, finished_at, COALESCE(detail, '') FROM device_audit_runs ORDER BY id`)
	want := []string{"a|aborted|1800003600|the NMS restarted during the pass", "b|complete|1800000060|"}
	if !slices.Equal(got, want) {
		t.Fatalf("runs after the cut-off:\n got %q\nwant %q", got, want)
	}
}

func countOf(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
