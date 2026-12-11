// Package ingest is the apply half of the pollers (design 3.5): the database
// writes moved out of the collect halves, one apply function per
// edgeproto.Kind, each writing within the transaction it is given (a
// queries.DBTX). Under ingest semantics v1 (the code default; Semantics) they
// keep the pollers' write semantics exactly: the same query functions, the
// same statements in the same order, and the same timestamps —
// CURRENT_TIMESTAMP where a statement sets one, and
// Observation.ObservedAt only where a poller stamped rows with its own clock
// (the FDB dumps: ApplyPortHostsSeen, ApplyBridgePresenceSeen; a speed test's
// recorded_at: ApplySpeedTestRun; a watched client's signal, stamped with its
// registration read: ApplyProbeSignal; the wifi registration read's presence
// mark: ApplyWifiRegistrationsSeen; the time the audit closes the passes a
// restart cut off: ApplyAuditPassesCutOff) — a ping sample and a traceroute
// keep the time of their insert. Under v2 every row an observation writes is
// stamped with its ObservedAt instead (the at an apply function is given:
// the database's clock under v1, the read's time under v2). What a poller
// read from the database before writing is read here after the write begins:
// the interfaces table that stands in for a missing interface list
// (ApplyUplinksSeen), the device's memory_total that its memory in use is
// worked out from, which the CPU sampler took from its device list
// (ApplyDeviceLoadSeen, in the statement that stores it), and the client
// cache's name and address of a wireless client, which the wifi tracker read
// once per tick (ApplyWifiEvent, in the statement that stores the row).
//
// What the browsers are told of a write is for its apply function to say
// (Notice) and for whoever committed the write to publish: an apply function
// publishes nothing, and a collect half never talks to browsers.
//
// Sink is the monolith's edgeproto.Sink: each Emit applied in one
// transaction, all of it or none (what that asks of a collect half is in
// edgeproto.Sink; what it asks of an apply function — write before you read —
// in Sink.Emit), and its notices published once that transaction committed.
//
// The package reaches no device and no network: of this module it imports
// only edgeproto and database/queries, and nothing they link reaches
// internal/routeros, a library or a socket (internal/fences).
package ingest

import (
	"fmt"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// Semantics is how the apply functions stamp the rows they write
// (MIKROTIK_NMS_INGEST_SEMANTICS, design 12.2; the wiring maps the setting).
type Semantics int

const (
	// V1 keeps the rows as the pollers wrote them before the split: a time
	// column a statement stamps gets the database's clock (CURRENT_TIMESTAMP),
	// a ping sample, a traceroute and an audit-log entry the time of their
	// insert. Rows a poller stamped with its own clock keep that clock (the
	// FDB dumps, a speed test, a watched client's signal, the registration
	// read's presence mark, the audit passes).
	V1 Semantics = iota
	// V2 stamps every row an observation writes with the observation's time
	// (observed_at): when the device was read, however long after the read
	// the row is applied — as an edge's backlog will be (design 5.4). An
	// observation without that time is refused. And its minutes are additive:
	// a port- or device-minute row is a part of its minute, merged into what
	// is stored field by field (edgeproto.PortMinuteMerges,
	// DeviceMinuteMerges) where V1 replaces the row — what was read before a
	// restart and the rest after it, or two owners' shares around a transfer,
	// make one minute.
	V2
)

// stamp is what o's rows are stamped with under sem.
func (sem Semantics) stamp(o edgeproto.Observation) (queries.Stamp, error) {
	if sem != V2 {
		return queries.Stamp{}, nil
	}
	if o.ObservedAt.IsZero() {
		return queries.Stamp{}, fmt.Errorf("ingest: %s %q has no observed_at, which ingest semantics v2 stamps its rows with",
			o.Kind, o.Subject)
	}
	return queries.StampAt(o.ObservedAt), nil
}

// applyFunc writes one observation of its kind within tx, the times it
// stamps taken from at, and returns the notices of that write, in the order
// they are to be published.
type applyFunc func(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) ([]Notice, error)

// applyFuncs holds every kind's one apply function. Those that stamp a time
// of the write — or, the minute kinds, write differently under v2 — take at
// (silentAt, or an applyFunc as it is); the others (silent, unstamped) write
// only times the observation carries — the same under either semantics.
var applyFuncs = map[edgeproto.Kind]applyFunc{
	edgeproto.KindClientSeen:            silentAt(ApplyClientSeen),
	edgeproto.KindClientRefreshed:       silentAt(ApplyClientRefreshed),
	edgeproto.KindNeighborSeen:          silentAt(ApplyNeighborSeen),
	edgeproto.KindUplinksSeen:           silentAt(ApplyUplinksSeen),
	edgeproto.KindPortHostsSeen:         silent(ApplyPortHostsSeen),
	edgeproto.KindBridgePresenceSeen:    silent(ApplyBridgePresenceSeen),
	edgeproto.KindRelationsSeen:         silentAt(ApplyRelationsSeen),
	edgeproto.KindDeviceLoadSeen:        ApplyDeviceLoadSeen,
	edgeproto.KindSpeedTestRun:          unstamped(ApplySpeedTestRun),
	edgeproto.KindProbePing:             ApplyProbePing,
	edgeproto.KindProbeSignal:           silent(ApplyProbeSignal),
	edgeproto.KindTracerouteRun:         ApplyTracerouteRun,
	edgeproto.KindDeviceInfoSeen:        ApplyDeviceInfoSeen,
	edgeproto.KindFirmwareSeen:          ApplyFirmwareSeen,
	edgeproto.KindLivenessChecked:       ApplyLivenessChecked,
	edgeproto.KindBridgesSeen:           silentAt(ApplyBridgesSeen),
	edgeproto.KindBridgeVLANsSeen:       silentAt(ApplyBridgeVLANsSeen),
	edgeproto.KindPortStatesSeen:        silentAt(ApplyPortStatesSeen),
	edgeproto.KindLoopEvent:             ApplyLoopEvent,
	edgeproto.KindDeviceFindingSeen:     silentAt(ApplyDeviceFindingSeen),
	edgeproto.KindNetworkHealthSummary:  unstamped(ApplyNetworkHealthSummary),
	edgeproto.KindWifiEvent:             ApplyWifiEvent,
	edgeproto.KindWifiClientSeen:        silentAt(ApplyWifiClientSeen),
	edgeproto.KindWifiRegistrationsSeen: silent(ApplyWifiRegistrationsSeen),
	edgeproto.KindInterfacesSeen:        silentAt(ApplyInterfacesSeen),
	edgeproto.KindPortMinutesSeen:       silentAt(ApplyPortMinutesSeen),
	edgeproto.KindDeviceMinutesSeen:     silentAt(ApplyDeviceMinutesSeen),
	edgeproto.KindAuditPassStarted:      silent(ApplyAuditPassStarted),
	edgeproto.KindAuditPassFinished:     silent(ApplyAuditPassFinished),
	edgeproto.KindAuditPassesCutOff:     silent(ApplyAuditPassesCutOff),
	edgeproto.KindAddressesSeen:         silent(ApplyAddressesSeen),
}

// silent is an apply function whose writes tell the browsers nothing and
// stamp no time of their own.
func silent(apply func(queries.DBTX, edgeproto.Observation) error) applyFunc {
	return func(tx queries.DBTX, o edgeproto.Observation, _ queries.Stamp) ([]Notice, error) {
		return nil, apply(tx, o)
	}
}

// silentAt is an apply function whose writes tell the browsers nothing and
// are stamped with at.
func silentAt(apply func(queries.DBTX, edgeproto.Observation, queries.Stamp) error) applyFunc {
	return func(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) ([]Notice, error) {
		return nil, apply(tx, o, at)
	}
}

// unstamped is an apply function with notices whose writes stamp no time of
// their own.
func unstamped(apply func(queries.DBTX, edgeproto.Observation) ([]Notice, error)) applyFunc {
	return func(tx queries.DBTX, o edgeproto.Observation, _ queries.Stamp) ([]Notice, error) {
		return apply(tx, o)
	}
}

// Apply writes o within tx through its kind's apply function under ingest
// semantics v1 (V1.Apply).
func Apply(tx queries.DBTX, o edgeproto.Observation) ([]Notice, error) {
	return V1.Apply(tx, o)
}

// Apply writes o within tx through its kind's apply function, its rows
// stamped as sem says, and returns the notices of the write: whoever commits
// tx publishes them once it has committed, and only then. A failed apply has
// none.
func (sem Semantics) Apply(tx queries.DBTX, o edgeproto.Observation) ([]Notice, error) {
	apply, ok := applyFuncs[o.Kind]
	if !ok {
		return nil, fmt.Errorf("ingest: no apply function for kind %q", o.Kind)
	}
	at, err := sem.stamp(o)
	if err != nil {
		return nil, err
	}
	notices, err := apply(tx, o, at)
	if err != nil {
		return nil, err
	}
	return notices, nil
}
