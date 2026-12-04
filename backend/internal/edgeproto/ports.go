package edgeproto

import "time"

// KindInterfacesSeen is what a device's Tier 0 interface read
// (/interface/print, proplisted; the port-stats collector's counter read)
// changed in its interface inventory. Subject is the device's ID; Body is an
// InterfacesSeen. The collector sends only what changed since its last
// stored report, every row at least hourly, and nothing when nothing did: it
// is a change set, not a whole read. A failed read reports nothing. Applied
// by ingest.ApplyInterfacesSeen (interfaces).
const KindInterfacesSeen Kind = "interfaces.seen"

// InterfacesSeen is the body of KindInterfacesSeen.
type InterfacesSeen struct {
	// Upserts are the interfaces to insert or update, in the read's order.
	Upserts []Interface
	// Keep, when not empty, is every interface name the read listed: the
	// device's stored rows of any other name are deleted. Empty: nothing is
	// deleted (a read without rows never wipes a device).
	Keep []string
}

// Interface is one interface's inventory as the interfaces table stores it.
type Interface struct {
	Name     string
	Type     string
	MAC      string
	MTU      int
	Running  bool
	Disabled bool
	Comment  string
}

// KindPortMinutesSeen is the port counters of the minutes a flush of the
// port-stats collector made final: per interface and minute, the traffic its
// counter deltas credited to the minute (each poll interval prorated across
// the minutes it overlaps). Subject is ""; Body is a PortMinutesSeen. Idle
// minutes are not sent. It is emitted with the KindDeviceMinutesSeen of the
// same flush, in one Emit: the hourly rollup that follows reads both. Rows of
// a device that no longer exists are skipped. Applied by
// ingest.ApplyPortMinutesSeen (port_stats_1m).
const KindPortMinutesSeen Kind = "port_minutes.seen"

// PortMinutesSeen is the body of KindPortMinutesSeen.
type PortMinutesSeen struct {
	Rows []PortMinute
}

// PortMinute is one interface's counters over one minute, as one sender
// counted them: the whole minute, or a part of it — how two parts of the
// same minute combine, field by field, is PortMinuteMerges (merge.go).
type PortMinute struct {
	DeviceID  string
	Interface string
	// Minute is the minute's start (UTC).
	Minute time.Time
	// Rates in bits (packets) per second: the average over the seconds the
	// port was observed, and the highest interval rate.
	RxBpsAvg, TxBpsAvg int64
	RxBpsMax, TxBpsMax int64
	RxPpsAvg, TxPpsAvg int64
	RxBytes, TxBytes   int64
	// RxPackets and TxPackets are the packets counted in the minute: what a
	// merged minute's packet rates are worked out from (Merge).
	RxPackets, TxPackets int64
	// Samples counts the intervals with usable byte counters that ended in
	// the minute.
	Samples int64
	// The drop, error and link-down deltas; nil for a counter the interface
	// does not carry.
	RxDrop, TxDrop, RxError, TxError, TxQueueDrop, LinkDowns *int64
	// CoveredSeconds is how much of the minute the port was observed for,
	// 0..60.
	CoveredSeconds int64
}

// KindDeviceMinutesSeen is one row per managed device and minute a flush of
// the port-stats collector made final (design 2.5): the device's Tier 0
// coverage of the minute — or a gap and its reason —, its CPU, memory and
// uptime samples and what the NMS sent it. Subject is ""; Body is a
// DeviceMinutesSeen. Rows of a device that no longer exists are skipped.
// Applied by ingest.ApplyDeviceMinutesSeen (device_minutes).
const KindDeviceMinutesSeen Kind = "device_minutes.seen"

// DeviceMinutesSeen is the body of KindDeviceMinutesSeen.
type DeviceMinutesSeen struct {
	Rows []DeviceMinute
}

// DeviceMinute is one device's minute as one sender saw it: the whole
// minute, or a part of it — how two parts combine is DeviceMinuteMerges
// (merge.go).
type DeviceMinute struct {
	DeviceID string
	// Minute is the minute's start (UTC).
	Minute time.Time
	// PolledSeconds lies between two usable Tier 0 reads; Tier0OK counts the
	// reads that landed in the minute; ReachableSeconds is what successful
	// liveness results cover.
	PolledSeconds, Tier0OK, ReachableSeconds int64
	Paused                                   bool
	// ProtectLevel is the highest protect level in force during the minute
	// (devclass.ProtectLevel: 0 L0, 1 L1, 2 L2).
	ProtectLevel int64
	// GapReason says why the minute is not covered ("" when it is).
	GapReason string
	// The quiet-window CPU samples: their sum, count and highest; the
	// post-poll sample, the lowest free memory and the last uptime, nil when
	// none was taken.
	CPUSum, CPUSamples, CPUMax int64
	CPUPost, FreeMemoryMin     *int64
	UptimeSeconds              *int64
	// UptimeAt is when UptimeSeconds was read: of two parts of a minute the
	// uptime read later stands (Merge). Zero: the observation's ObservedAt.
	UptimeAt time.Time
	Rebooted bool
	// What the NMS sent the device, counted in the minute a command ended.
	NMSCmds, NMSWallMs, NMSRows, NMSTimeouts, NMSReconnects int64
}

// KindPortsSnapshot is the fleet's latest port rates, handed over live
// (Sink.Live) each time a port-stats cycle changed them: nothing is stored.
// Subject is ""; Body is a PortSnapshot. The monolith's sink publishes it to
// the browsers subscribed to traffic.ports.
const KindPortsSnapshot Kind = "ports.snapshot"

// PortRate is one interface's latest computed rates (bits/s, packets/s).
type PortRate struct {
	DeviceID string `json:"device_id"`
	Iface    string `json:"iface"`
	Type     string `json:"type"`
	Comment  string `json:"comment,omitempty"`
	Running  bool   `json:"running"`
	Disabled bool   `json:"disabled"`
	RxBps    int64  `json:"rx_bps"`
	TxBps    int64  `json:"tx_bps"`
	RxPps    int64  `json:"rx_pps"`
	TxPps    int64  `json:"tx_pps"`
}

// PortSnapshot is the fleet-wide view of the port rates: the body of
// KindPortsSnapshot, and what the API serves.
type PortSnapshot struct {
	TS              *time.Time `json:"ts"`               // end of the last completed cycle (UTC); nil before the first cycle
	IntervalSeconds int        `json:"interval_seconds"` // current port_stats_interval
	Ready           bool       `json:"ready"`            // true once any port has a computed rate (≥2 samples)
	Ports           []PortRate `json:"ports"`            // never nil; sorted by device_id, then iface
}

// LivePorts is the live port snapshot as an edge sends it to central: the
// rates, when each device in them was last read, and when the edge sent it.
// It is no observation: nothing of it is stored. Central keeps the latest in
// memory, for the views an instance that reads devices serves from its own
// collector — the map's link rates, the port grid, the top talkers.
type LivePorts struct {
	Snapshot PortSnapshot         `json:"snapshot"`
	ReadAt   map[string]time.Time `json:"read_at"`
	// SentAt is the edge's clock when it sent this: central measures every
	// time in here from when it arrived, so the two clocks need not agree.
	SentAt time.Time `json:"sent_at"`
}
