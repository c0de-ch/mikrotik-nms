package edgeproto

// Scope is what a stored observation is fenced by at ingest (design 5.5:
// exactly one owner per device). The edges' fuller rules — a MAC fact
// accepted by the device it names, a probe by the targets assigned to its
// sender — come with the edges (M2); until then the one owner is the
// monolith's own pollers, and these three cover what can be fenced.
type Scope int

const (
	// ScopeDevice: Subject is the ID of the device the record was read
	// from, and the record is accepted only under that device's tenure
	// generation (Observation.OwnerGen).
	ScopeDevice Scope = iota + 1
	// ScopeRows: the body holds rows of several devices (the minute
	// batches); each row is accepted only while its device is owned by the
	// sender.
	ScopeRows
	// ScopeEdge: keyed by a client, a target, a test or nothing; accepted
	// from the sender as it is.
	ScopeEdge
)

// scopes is the scope of every stored kind. A kind missing here is a test
// failure (TestEveryKindHasAScope), not an unfenced record.
var scopes = map[Kind]Scope{
	KindNeighborSeen:          ScopeDevice,
	KindUplinksSeen:           ScopeDevice,
	KindPortHostsSeen:         ScopeDevice,
	KindBridgePresenceSeen:    ScopeDevice,
	KindRelationsSeen:         ScopeDevice,
	KindDeviceLoadSeen:        ScopeDevice,
	KindDeviceInfoSeen:        ScopeDevice,
	KindFirmwareSeen:          ScopeDevice,
	KindLivenessChecked:       ScopeDevice,
	KindBridgesSeen:           ScopeDevice,
	KindBridgeVLANsSeen:       ScopeDevice,
	KindPortStatesSeen:        ScopeDevice,
	KindLoopEvent:             ScopeDevice,
	KindDeviceFindingSeen:     ScopeDevice,
	KindWifiRegistrationsSeen: ScopeDevice,
	KindInterfacesSeen:        ScopeDevice,
	KindAuditPassStarted:      ScopeDevice,
	KindAuditPassFinished:     ScopeDevice,
	KindAddressesSeen:         ScopeDevice,

	KindPortMinutesSeen:   ScopeRows,
	KindDeviceMinutesSeen: ScopeRows,

	KindClientSeen:           ScopeEdge, // a client merged from every device's ARP and leases
	KindClientRefreshed:      ScopeEdge, // the same, from the on-demand refresh
	KindWifiEvent:            ScopeEdge, // a client's join, roam or leave
	KindWifiClientSeen:       ScopeEdge, // a client's cache refresh
	KindProbePing:            ScopeEdge, // a target's sample
	KindProbeSignal:          ScopeEdge, // a watched client's signal
	KindTracerouteRun:        ScopeEdge, // a target's traceroute
	KindSpeedTestRun:         ScopeEdge, // a test's sample
	KindNetworkHealthSummary: ScopeEdge, // stores nothing
	KindAuditPassesCutOff:    ScopeEdge, // the sender's own passes after its start
}

// ScopeOf is kind's scope; 0 for a kind that has none (a live kind, or one
// this build does not know).
func ScopeOf(kind Kind) Scope {
	return scopes[kind]
}
