// Package edgeproto is the boundary between the two halves of a poller
// (design 3.5). The collect half learns what to read from a ConfigSource,
// reads its devices and reports what it saw as Observations to a Sink; the
// apply half, internal/ingest, writes them to the database.
//
// In the monolith the Sink applies each Emit through ingest in one
// transaction, with the write semantics the pollers had before the split, and
// once it has committed publishes what the writes give browsers to know: a
// collect half never talks to them. From M2 the edge's Sink writes them to
// its outbox instead and central applies the records it receives — the
// collect halves do not change.
//
// The package is shared by both sides, so it imports nothing but the
// standard library and internal/devclass (internal/fences). That is why the
// third seam, the device-call seam, is not here: it hands out a
// routeros.Runner, and central must not link the device package. It is
// routeros.DeviceExec.
//
// Placeholders until the pieces exist that fill them: Observation.OwnerGen
// is 0 until ownership tenure (MIKROTIK_NMS_TENURE), Observation.UID is ""
// until the edge's outbox stamps every record with its UUIDv7 (M2). Nothing
// reads either yet.
package edgeproto

import (
	"context"
	"database/sql"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
)

// Kind names what an Observation reports. Each kind has one body type, and
// each stored kind (Kinds) exactly one apply function in internal/ingest; a
// live kind (LiveKinds) is delivered by Sink.Live instead.
type Kind string

// Kinds lists every stored kind: what goes through Sink.Emit.
func Kinds() []Kind {
	return []Kind{KindClientSeen, KindClientRefreshed, KindNeighborSeen, KindUplinksSeen,
		KindPortHostsSeen, KindBridgePresenceSeen, KindRelationsSeen, KindDeviceLoadSeen, KindSpeedTestRun,
		KindProbePing, KindProbeSignal, KindTracerouteRun, KindDeviceInfoSeen, KindFirmwareSeen, KindLivenessChecked,
		KindBridgesSeen, KindBridgeVLANsSeen, KindPortStatesSeen, KindLoopEvent, KindDeviceFindingSeen, KindNetworkHealthSummary,
		KindWifiEvent, KindWifiClientSeen, KindWifiRegistrationsSeen,
		KindInterfacesSeen, KindPortMinutesSeen, KindDeviceMinutesSeen,
		KindAuditPassStarted, KindAuditPassFinished, KindAuditPassesCutOff,
		KindAddressesSeen}
}

// LiveKinds lists the kinds handed over through Sink.Live: they are never
// stored, so they have no apply function, and an Emit of one fails.
func LiveKinds() []Kind {
	return []Kind{KindPortsSnapshot}
}

// Observation is one thing a collect half saw.
type Observation struct {
	Kind Kind
	// Subject is what the observation is about, as its kind defines it.
	Subject string
	// OwnerGen is the generation of the reading process's ownership of the
	// subject's device; 0 until tenure exists.
	OwnerGen int64
	// ObservedAt is when the collect half saw it, on its own clock. The rows
	// keep the timestamps they had before the split (CURRENT_TIMESTAMP where
	// the statement sets one), so an apply function reads it only where that
	// timestamp was the collect half's clock: the FDB dumps (KindPortHostsSeen,
	// KindBridgePresenceSeen), a speed test's recorded_at (KindSpeedTestRun),
	// a watched client's signal (KindProbeSignal: the time of the
	// registration read), the wifi registration read's presence mark
	// (KindWifiRegistrationsSeen) and the time the audit closes the passes a
	// restart cut off (KindAuditPassesCutOff); a notice may carry it too
	// (KindWifiEvent: the time of the tracker's tick). The audit's passes
	// carry their own times in their bodies, as the auditor stamped them.
	ObservedAt time.Time
	// UID identifies the record so that applying it twice is harmless; ""
	// until the edge's outbox stamps one.
	UID string
	// Body is the kind's body type, by value.
	Body any
}

// StateTx is a transaction the observations of an Emit are written in
// together with a collect half's own state (a detector's cursor, a
// checkpoint): both land, or neither does. In the monolith it is a
// transaction on the database, on the edge one on its local store (M2).
// *sql.Tx satisfies it, and its methods are those of queries.DBTX, so the
// apply functions write into it as they are.
type StateTx interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
	Prepare(query string) (*sql.Stmt, error)
}

// Sink is where a collect half reports what it saw.
type Sink interface {
	// Emit makes obs durable: all of them, or — when it returns an error —
	// none. With a nil tx the sink commits them itself. With a collect
	// half's tx they are written into it, and the collect half commits or
	// rolls back its own writes and them together; Emit never ends a tx it
	// is given, and after an error that tx must be rolled back. A sink that
	// tells browsers of writes (the monolith's) does so after its own
	// commit, and so refuses with an error, in a collect half's tx, an
	// observation with something to tell: it cannot know when that tx
	// commits.
	//
	// So an Emit is the unit that fails together, and a collect half
	// chooses it by what may fail alone:
	//   - observations of a kind keyed to a device go in one Emit per
	//     device (as the per-device Replace* transactions did before the
	//     split), unless every apply function of the kind skips a device
	//     that is gone (WHERE EXISTS (SELECT 1 FROM devices WHERE id = ?), as
	//     the port-minute and device-minute batches do): a device deleted
	//     during a pass must not cost the others their rows;
	//   - in-memory state derived from what is emitted (a detector's
	//     previous reading, a cursor) advances only once Emit returned nil,
	//     or is written in the same tx — after an error it stays as it was,
	//     so the next pass reports the same thing again.
	//
	// A sink may set a record aside that its store cannot take — one that
	// breaks a constraint, or would fill a minute past its 60 seconds — and
	// store the rest (the monolith's does under ingest semantics v2: it
	// quarantines the record in the same transaction). That is no error:
	// the record is accounted for, reporting it again would meet the same
	// refusal, and Emit returns nil. An error means nothing of obs was
	// written and trying again makes sense.
	// ctx bounds the wait to begin, not the writes once begun.
	Emit(ctx context.Context, tx StateTx, obs ...Observation) error
	// Live hands over an observation that matters only now (a port snapshot,
	// a live sample): best effort, nothing is stored and nothing waits.
	Live(o Observation)
}

// ConfigSource is what a collect half reads and how often. In the monolith
// it is the device table, the app settings and the per-class cadence, read at
// each call; on the edge the configuration snapshot central sends (M2), which
// adds the design's Revision and Changed.
type ConfigSource interface {
	// Devices lists the devices to read, as they stand at the call. An error
	// means the list could not be read, not that there are none: the caller
	// keeps what it knows of every device and asks again later.
	Devices() ([]DeviceSpec, error)
	// Setting is the stored value of an app setting, "" when it is not set
	// or cannot be read; the caller applies its default and its bounds. It
	// is the row, not the value in force: a setting an environment variable
	// fixes (config.EnvLocked — topology_interval, network_health_interval,
	// retention_days) answers what is stored, so a poller that reads one
	// keeps its floor helper (TopologyFloor, NetworkHealthFloor,
	// RetentionDays) until ConfigSource answers effective values.
	Setting(key string) string
	// LookupSetting is Setting with whether the setting is stored at all:
	// for a setting whose empty value means something of its own
	// (port_monitor_filter: every interface), which "" from Setting cannot
	// tell apart from no row. ok is false also when it cannot be read.
	LookupSetting(key string) (value string, ok bool)
	// SpeedTests lists the enabled speed tests, as they stand at the call,
	// the oldest first.
	SpeedTests() ([]SpeedTestSpec, error)
	// Probes lists the enabled ping targets, the oldest first, each resolved
	// for a probe pass at the call (ProbeSpec). An error means the targets
	// could not be read.
	Probes() ([]ProbeSpec, error)
}

// DeviceSpec is one device as a ConfigSource describes it at the call.
type DeviceSpec struct {
	ID string
	// Name is what rows written from the device's reads call it: its
	// identity, else its address.
	Name string
	// Online is the liveness verdict (devices.status): only a device that
	// answers is read. It is not configuration — on the edge it will come
	// from the edge's own liveness.
	Online bool
	// Address and APIPort are where the device's API is reached: the login
	// watch tells the NMS's own sessions by the address this host would use
	// towards it.
	Address string
	APIPort int
	// DialRev changes whenever what a session to the device is dialled with
	// changes — its address, port, TLS flag, pin or login. A session opened
	// before the change is gone and none can be reopened from what was
	// remembered, so the read that opens a device's session (the info pass)
	// runs again when it sees another DialRev. Opaque, and comparable only
	// with values of the same process.
	DialRev string
	// Version is the RouterOS version the info pass stored, "" before it
	// read the device: the bridge read picks its print forms by it.
	Version string
	// Status is that verdict as stored ("online", "offline", or "unknown":
	// not responding, not yet offline), for a record that has to say why the
	// device was not read.
	Status string
	// Paused: an admin pause of the device's polling is in force; nothing
	// but liveness runs.
	Paused bool
	// PausedUntil is when that pause ends; zero while the device is not
	// paused.
	PausedUntil time.Time
	// Class is the CPU class the probes stored for the device, "" when it was
	// never probed (devices.device_class as it stands: "C0" is a probe that
	// found no facts); CPUMHzMax is the highest CPU frequency a probe ever
	// saw, 0 when none did. The info pass judges a new probe against them.
	Class     devclass.Class
	CPUMHzMax int
	// BudgetClass is the class the device's reads are paced as: C1 on the
	// light profile, else the probed class or the admin's gentler override
	// (never C0 — an unprobed device is budgeted as C1). The hygiene audit
	// spaces its reads by it.
	BudgetClass devclass.Class
	// Board and Architecture are what the info pass stored ("" before it
	// read the device), and Username the login the NMS's sessions use: the
	// hygiene audit judges with them (a board's switch chip, its own
	// sessions among the device's).
	Board        string
	Architecture string
	Username     string
	// MemoryTotal is the device's total memory as the info pass stored it,
	// in bytes (0 = unknown): protect mode judges free memory against it.
	MemoryTotal int64
	// OwnerGen is the generation of the device's ownership tenure the reader
	// holds (design 5.5): with MIKROTIK_NMS_TENURE=enforce only owned devices
	// are listed, each with its generation; 0 otherwise.
	OwnerGen int64
	// HasDetails: the info pass has stored the device's board and RouterOS
	// version. A device without them is new to the NMS, and the liveness
	// check that first reaches it starts its info pass at once.
	HasDetails bool
	// Cadence is the interval each tier of the device's plan runs at — the
	// class cadence, floored by the fleet setting, stretched while protect
	// mode stretches it — paused or not, suspended or not: a staleness rule
	// needs the cadence the rows were written at. A tier that is not in the
	// plan is absent.
	Cadence map[devclass.Tier]time.Duration
	// Protect is the device's protect state (design 4.5): at L1 some tiers
	// stretch and some stop, at L2 all but the CPU sample stop
	// (RunInterval), and while it is at either level its rows do not age
	// (Frozen).
	Protect devclass.Protect
}

// RunInterval is the interval a loop schedules tier at on the device: its
// cadence, or 0 — the tier does not run — while the device is paused, while
// protect mode suspends the tier, or when the tier is not in its plan.
func (d DeviceSpec) RunInterval(tier devclass.Tier) time.Duration {
	if d.Paused || d.Protect.Suspends(tier) {
		return 0
	}
	return d.Cadence[tier]
}

// Frozen reports whether the device's rows do not age: nobody reads it as its
// cadence says — it is paused, or protected (L1 or L2).
func (d DeviceSpec) Frozen() bool {
	return d.Paused || d.Protect.Protected()
}
