package edgeproto

// KindBridgesSeen is one device's bridge read (Tier 2a–2c): its bridges with
// their STP summary and the bridge ports with their STP runtime state.
// Subject is the device's ID; Body is a BridgesSeen. A failed read reports
// nothing. Applied by ingest.ApplyBridgesSeen (bridge_status, then
// bridge_port_status, each row upserted and stamped with the database's
// clock); rows the device no longer reports are left to the central prune.
const KindBridgesSeen Kind = "bridges.seen"

// BridgesSeen is the body of KindBridgesSeen.
type BridgesSeen struct {
	Bridges []BridgeRow
	Ports   []BridgePortRow
}

// BridgeRow is one bridge as its read saw it.
type BridgeRow struct {
	Name               string
	Protocol           string // protocol-mode: none | stp | rstp | mstp
	STPEnabled         bool
	BridgeID           string
	RootBridgeID       string
	RootPathCost       int
	RootPort           string
	TopologyChanges    int
	LastTopologyChange string
	// PortCount is how many of the read's ports are the bridge's.
	PortCount int
	// STPSource is how the ports' STP state was read (routeros.BridgePath*).
	STPSource string
}

// BridgePortRow is one bridge port as its read saw it. A nil field is one
// the device did not report: unknown, never 0 or false.
type BridgePortRow struct {
	Bridge           string
	Interface        string
	Role             string
	Status           string
	Edge             bool
	PointToPoint     bool
	PathCost         int
	DesignatedBridge string
	TopologyChanges  *int
	Forwarding       *bool
	Learning         *bool
	Inactive         *bool
	Disabled         *bool
	HWOffload        *bool
	HWOffloadGroup   string
	HW               *bool
	Horizon          string
	PVID             *int
	PortState        string
	EdgeConfig       string
}

// KindBridgeVLANsSeen is one device's bridge VLAN table (Tier 3a). Subject is
// the device's ID; Body is a BridgeVLANsSeen. A failed read reports nothing.
// Applied by ingest.ApplyBridgeVLANsSeen (bridge_vlans, each row upserted);
// rows the device no longer reports are left to the central prune.
const KindBridgeVLANsSeen Kind = "bridge_vlans.seen"

// BridgeVLANsSeen is the body of KindBridgeVLANsSeen.
type BridgeVLANsSeen struct {
	VLANs []BridgeVLANRow
}

// BridgeVLANRow is one row of a device's bridge VLAN table.
type BridgeVLANRow struct {
	Bridge          string
	VLANIDs         string
	Tagged          string
	Untagged        string
	CurrentTagged   string
	CurrentUntagged string
	Comment         string
}

// KindPortStatesSeen is one scan of a device's interfaces by the port monitor
// (over the port-stats collector's latest interface read; no command of its
// own): the state of every interface the port_monitor_filter setting
// includes. Subject is the device's ID; Body is a PortStatesSeen. Applied by
// ingest.ApplyPortStatesSeen (interface_state, each row upserted); rows of
// interfaces no longer scanned are left to the central prune.
const KindPortStatesSeen Kind = "port_states.seen"

// PortStatesSeen is the body of KindPortStatesSeen.
type PortStatesSeen struct {
	Ports []PortStateRow
}

// PortStateRow is one interface's state as the port monitor stores it.
type PortStateRow struct {
	Interface         string
	Type              string
	Running           bool
	Disabled          bool
	Slave             bool
	LastLinkUp        string
	LastLinkDown      string
	FlapCountWindow   int // link-downs within port_flap_window_seconds
	LoopProtectStatus string
	Comment           string
}

// KindLoopEvent is one network-health event of a device: a detector of the
// bridge read (stp_disabled, tcn_storm), a bridge log line (loop_detected,
// mac_flap, bpdu_on_edge) or the port monitor (port_link_down,
// port_disabled, port_link_flap, port_loop_protect). Subject is the device's
// ID; Body is a LoopEvent. Applied by ingest.ApplyLoopEvent (a loop_events
// row, recorded at the database's clock), which tells the browsers on
// network.health.event.
const KindLoopEvent Kind = "loop_event"

// LoopEvent is the body of KindLoopEvent.
type LoopEvent struct {
	Type      string // stp_disabled, tcn_storm, loop_detected, ...
	Severity  string // warn | critical
	Bridge    string
	Interface string
	MAC       string // stored upper-case
	Message   string
}

// KindDeviceFindingSeen is a finding about a device that a collect half saw
// (the login watch: parallel_api_poller, login_failure). Subject is the
// device's ID; Body is a DeviceFindingSeen. Applied by
// ingest.ApplyDeviceFindingSeen (device_findings: a new kind and detail
// inserts a row, a repeat bumps its count and last_seen and takes the
// severity).
const KindDeviceFindingSeen Kind = "device_finding.seen"

// DeviceFindingSeen is the body of KindDeviceFindingSeen.
type DeviceFindingSeen struct {
	Kind     string
	Severity string // info | warn | critical
	Detail   string
}

// KindNetworkHealthSummary is the network-health loop's summary, once per
// floor interval: it stores nothing. Subject is ""; Body is a
// NetworkHealthSummary; ObservedAt is the time of the loop's tick, which is
// the summary's polled_at, and the 24 hours before it are what its event
// counts cover. Applied by ingest.ApplyNetworkHealthSummary, which reads
// those counts and tells the browsers on network.health.
const KindNetworkHealthSummary Kind = "network_health.summary"

// NetworkHealthSummary is the body of KindNetworkHealthSummary.
type NetworkHealthSummary struct {
	// Bridges and Ports are the bridges and the scanned ports of every
	// device's latest visit.
	Bridges int
	Ports   int
	// NewEvents is how many events the loop stored since its last summary.
	NewEvents int
}

// StateSource is what the collect halves' detectors resume from after a
// start — the network-health loop's and the wifi tracker's: the state they
// keep in memory, as the stored rows last left it. In the monolith it reads the central tables; on the edge
// (M2) its own state.db (design 4.12). An error means it could not be read:
// the detectors start without it.
type StateSource interface {
	// PortStates are the port monitor's last stored interface states.
	PortStates() ([]PortState, error)
	// STPBridges are the bridges last stored as running STP (protocol stp,
	// rstp or mstp).
	STPBridges() ([]BridgeKey, error)
	// InterfaceTypes maps a device's interface names to their types, as its
	// latest interface read stored them ("" when it did not say).
	InterfaceTypes(deviceID string) (map[string]string, error)
	// WifiClients are the wireless clients last placed on an access point:
	// each client's newest wifi_history row, unless that is a leave.
	WifiClients() ([]WifiClientPosition, error)
}

// PortState is one interface's state as the port monitor last stored it.
type PortState struct {
	DeviceID          string
	Interface         string
	Running           bool
	Disabled          bool
	LastLinkUp        string
	LastLinkDown      string
	LoopProtectStatus string
}

// BridgeKey names one bridge of one device.
type BridgeKey struct {
	DeviceID string
	Bridge   string
}
