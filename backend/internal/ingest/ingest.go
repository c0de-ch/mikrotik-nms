// Package ingest is the apply half of the pollers (design 3.5): the database
// writes moved out of the collect halves, one apply function per
// edgeproto.Kind, each writing within the transaction it is given (a
// queries.DBTX). In M1 they keep the pollers' write semantics exactly: the
// same query functions, the same statements in the same order, and the same
// timestamps — CURRENT_TIMESTAMP where a statement sets one, and
// Observation.ObservedAt only where a poller stamped rows with its own clock
// (the FDB dumps: ApplyPortHostsSeen, ApplyBridgePresenceSeen; a speed test's
// recorded_at: ApplySpeedTestRun; a watched client's signal, stamped with its
// registration read: ApplyProbeSignal; the wifi registration read's presence
// mark: ApplyWifiRegistrationsSeen; the time the audit closes the passes a
// restart cut off: ApplyAuditPassesCutOff) — a ping sample and a traceroute
// keep the time of their insert. What a poller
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

// applyFunc writes one observation of its kind within tx and returns the
// notices of that write, in the order they are to be published.
type applyFunc func(tx queries.DBTX, o edgeproto.Observation) ([]Notice, error)

// applyFuncs holds every kind's one apply function.
var applyFuncs = map[edgeproto.Kind]applyFunc{
	edgeproto.KindClientSeen:            silent(ApplyClientSeen),
	edgeproto.KindNeighborSeen:          silent(ApplyNeighborSeen),
	edgeproto.KindUplinksSeen:           silent(ApplyUplinksSeen),
	edgeproto.KindPortHostsSeen:         silent(ApplyPortHostsSeen),
	edgeproto.KindBridgePresenceSeen:    silent(ApplyBridgePresenceSeen),
	edgeproto.KindRelationsSeen:         silent(ApplyRelationsSeen),
	edgeproto.KindDeviceLoadSeen:        ApplyDeviceLoadSeen,
	edgeproto.KindSpeedTestRun:          ApplySpeedTestRun,
	edgeproto.KindProbePing:             ApplyProbePing,
	edgeproto.KindProbeSignal:           silent(ApplyProbeSignal),
	edgeproto.KindTracerouteRun:         ApplyTracerouteRun,
	edgeproto.KindDeviceInfoSeen:        ApplyDeviceInfoSeen,
	edgeproto.KindFirmwareSeen:          ApplyFirmwareSeen,
	edgeproto.KindLivenessChecked:       ApplyLivenessChecked,
	edgeproto.KindBridgesSeen:           silent(ApplyBridgesSeen),
	edgeproto.KindBridgeVLANsSeen:       silent(ApplyBridgeVLANsSeen),
	edgeproto.KindPortStatesSeen:        silent(ApplyPortStatesSeen),
	edgeproto.KindLoopEvent:             ApplyLoopEvent,
	edgeproto.KindDeviceFindingSeen:     silent(ApplyDeviceFindingSeen),
	edgeproto.KindNetworkHealthSummary:  ApplyNetworkHealthSummary,
	edgeproto.KindWifiEvent:             ApplyWifiEvent,
	edgeproto.KindWifiClientSeen:        silent(ApplyWifiClientSeen),
	edgeproto.KindWifiRegistrationsSeen: silent(ApplyWifiRegistrationsSeen),
	edgeproto.KindInterfacesSeen:        silent(ApplyInterfacesSeen),
	edgeproto.KindPortMinutesSeen:       silent(ApplyPortMinutesSeen),
	edgeproto.KindDeviceMinutesSeen:     silent(ApplyDeviceMinutesSeen),
	edgeproto.KindAuditPassStarted:      silent(ApplyAuditPassStarted),
	edgeproto.KindAuditPassFinished:     silent(ApplyAuditPassFinished),
	edgeproto.KindAuditPassesCutOff:     silent(ApplyAuditPassesCutOff),
}

// silent is an apply function whose writes tell the browsers nothing.
func silent(apply func(queries.DBTX, edgeproto.Observation) error) applyFunc {
	return func(tx queries.DBTX, o edgeproto.Observation) ([]Notice, error) {
		return nil, apply(tx, o)
	}
}

// Apply writes o within tx through its kind's apply function and returns the
// notices of the write: whoever commits tx publishes them once it has
// committed, and only then. A failed apply has none.
func Apply(tx queries.DBTX, o edgeproto.Observation) ([]Notice, error) {
	apply, ok := applyFuncs[o.Kind]
	if !ok {
		return nil, fmt.Errorf("ingest: no apply function for kind %q", o.Kind)
	}
	notices, err := apply(tx, o)
	if err != nil {
		return nil, err
	}
	return notices, nil
}
