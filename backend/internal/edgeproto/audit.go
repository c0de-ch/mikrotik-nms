package edgeproto

import (
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
)

// The hygiene audit and the diagnose pass (design 3.5, 9.6): the collect half
// reads a device's configuration and judges it (hygiene.Evaluate is pure, so
// the edge evaluates); it reports when a pass starts and how it ended, with
// what it found and the snapshot it read. Central owns what only it can know
// — the role from the stored facts, the passes on record, the alerts that ask
// for a diagnose pass — and answers it through an AuditSource.

// Kinds of pass (device_audit_runs.kind).
const (
	AuditKindAudit    = "audit"
	AuditKindDiagnose = "diagnose"
)

// How a pass ended (device_audit_runs.status).
const (
	AuditComplete = "complete" // every read was answered
	AuditPartial  = "partial"  // a read failed: what was read was judged, the rest is unknown
	AuditAborted  = "aborted"  // stopped before the end (a pause, no session, a restart)
)

// KindAuditPassStarted is the start of an audit or diagnose pass on a device.
// Subject is the device's ID; Body is an AuditPassStarted. Applied by
// ingest.ApplyAuditPassStarted (a running device_audit_runs row). A pass is
// identified by its device, its kind and its start (to the second): one pass
// runs on a device at a time, and two of a kind start an hour apart at least.
const KindAuditPassStarted Kind = "audit_pass.started"

// AuditPassStarted is the body of KindAuditPassStarted.
type AuditPassStarted struct {
	Kind string // AuditKindAudit | AuditKindDiagnose
	// Reason is why the pass runs: "scheduled", "admin", or the rule of the
	// alert that asked for it.
	Reason string
	// AlertID is the alert that asked for a diagnose pass (0 = none).
	AlertID int64
	// RequestedBy is the admin who asked ("" = nobody).
	RequestedBy string
	StartedAt   time.Time
}

// KindAuditPassFinished is how a pass ended, with what it judged. Subject is
// the device's ID; Body is an AuditPassFinished. It is one Emit: the pass's
// row, its findings and its snapshot land together or not at all. Applied by
// ingest.ApplyAuditPassFinished (device_audit_runs, device_findings,
// device_audit).
const KindAuditPassFinished Kind = "audit_pass.finished"

// AuditPassFinished is the body of KindAuditPassFinished.
type AuditPassFinished struct {
	// Kind and StartedAt identify the pass (KindAuditPassStarted).
	Kind      string
	StartedAt time.Time

	FinishedAt  time.Time
	Status      string // AuditComplete | AuditPartial | AuditAborted
	Reads       int
	FailedReads int
	Detail      string
	// Hash is the snapshot's hash ("" = the pass read no whole
	// configuration); Runtime, Findings and Checks are JSON as the pass row
	// stores them ("" for an aborted pass).
	Hash     string
	Runtime  string
	Findings string
	Checks   string

	// Judged: the pass judged the device. Only then are the findings below
	// stored and the ones it no longer saw removed or let go of; an aborted
	// pass leaves every finding as it was.
	Judged bool
	// Found are the findings, most severe first.
	Found []AuditFinding
	// Evaluated are the kinds the pass could judge: a stored finding of one
	// of them that it did not find is removed. Shared are the kinds it judged
	// that another watcher records too: such a finding it no longer saw is
	// let go of, never removed.
	Evaluated []string
	Shared    []string

	// Snapshot is the device's configuration as a complete audit read it;
	// nil when the pass read no whole configuration. It is stored only when
	// Hash differs from the device's newest stored snapshot.
	Snapshot *AuditSnapshot
}

// AuditFinding is one finding of a pass.
type AuditFinding struct {
	Kind        string
	Severity    string
	Title       string
	Detail      string
	Explanation string
	Fix         []AuditFixStep
	// Foreign: a finding of a kind the audit shares with another watcher
	// (the login watch's parallel_api_poller): held while seen, let go of
	// when not.
	Foreign bool
}

// AuditFixStep is one step of a finding's suggested fix.
type AuditFixStep struct {
	Text     string
	Commands []string
	ReadOnly bool
	Window   bool
}

// AuditSnapshot is a configuration snapshot: its JSON and the RouterOS
// version the device ran.
type AuditSnapshot struct {
	JSON       string
	ROSVersion string
}

// KindAuditPassesCutOff closes every pass still on record as running: a
// collect half that starts has nothing running, so they were cut off by its
// restart. Subject is ""; Body is an AuditPassesCutOff; ObservedAt is the
// time they are closed at. Applied by ingest.ApplyAuditPassesCutOff.
const KindAuditPassesCutOff Kind = "audit_passes.cut_off"

// AuditPassesCutOff is the body of KindAuditPassesCutOff.
type AuditPassesCutOff struct {
	// Detail is what the closed passes say of their end.
	Detail string
}

// AuditSource is what the hygiene audit asks of central: the facts of a
// device it keeps in the database, the passes on record — the hourly budget
// counts from them and the schedule continues from them after a restart —
// and the open alerts that ask for a diagnose pass. Each read is made at the
// call. An error means "cannot tell", never "none".
type AuditSource interface {
	// AuditFacts are the stored facts a pass on dev judges with, at now.
	// What cannot be read stays unknown (it is logged): the facts never
	// fail as a whole.
	AuditFacts(dev DeviceSpec, now time.Time) AuditFacts
	// LastPassStart is when the device's newest pass of kind started —
	// running, finished or aborted; ok is false when there is none.
	LastPassStart(deviceID, kind string) (at time.Time, ok bool, err error)
	// LastJudgedPassStart is when the device's newest pass of kind that
	// judged something (complete or partial; the newest by its end)
	// started; ok is false when there is none.
	LastJudgedPassStart(deviceID, kind string) (at time.Time, ok bool, err error)
	// LastAudits is each device's newest audit that judged something.
	LastAudits() (map[string]LastAudit, error)
	// DiagnoseAlerts are the open alerts that ask for a diagnose pass on
	// their device, the oldest first: of a rule whose alerts start one, and
	// — for a flow export on a device that must not export — only once the
	// export is confirmed and the alert critical. Whether one is owed a
	// pass now is the collect half's to judge.
	DiagnoseAlerts() ([]DiagnoseAlert, error)
}

// AuditFacts are the stored facts of a device a pass judges with: what the
// scheduled reads and the topology pass left in the database.
type AuditFacts struct {
	// Role is the device's role, RoleReason why. RoleMissing: the role
	// could not be told — the lookup failed, or the device is unknown only
	// because its route rows are stale — and the checks that depend on it
	// are not made.
	Role        devclass.Role
	RoleReason  string
	RoleMissing bool
	// Trunks are the device's ports that are an end of a link to another
	// managed device.
	Trunks []string
	// BridgePorts are the device's stored bridge ports (empty: none known).
	BridgePorts []AuditBridgePort
	// PrevRuntime is the runtime (JSON) the device's newest judged pass
	// stored, "" when none did.
	PrevRuntime string
}

// AuditBridgePort is one stored bridge port; a nil flag is unknown.
type AuditBridgePort struct {
	Interface string
	Bridge    string
	Horizon   string
	Disabled  *bool
	Inactive  *bool
	HW        *bool
	HWOffload *bool
}

// LastAudit is how a device's newest audit that judged something ended.
type LastAudit struct {
	FinishedAt time.Time
	// Partial: a read failed, or the audit ended early; it is run again an
	// hour later, not six.
	Partial bool
}

// DiagnoseAlert is an open alert that asks for a diagnose pass.
type DiagnoseAlert struct {
	ID       int64
	Rule     string
	DeviceID string
	// FirstAt is when the alert opened: a pass started since answers it.
	FirstAt time.Time
}
