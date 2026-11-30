package poller

import (
	"context"
	"fmt"
	"log"
	"math"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// NetworkHealthPoller tracks bridge / STP state and surfaces L2 loop signals.
//
// Every pollerTick it visits each online, unpaused device and runs what is due
// on the device's own cadence (MIKROTIK_NMS_NETWORK_HEALTH_INTERVAL is the
// floor):
//  1. Tier 2a–2c: /interface/bridge/print → the bridges (proplisted), then
//     /interface/bridge/port/print → ports with their STP runtime state on
//     RouterOS >= 7.24, else one batched (or, last resort, per-port) monitor;
//     one batched /interface/bridge/monitor for the bridge summary
//     (routeros.ReadBridgeState learns what each device accepts)
//  2. Tier 3a: /interface/bridge/vlan/print → the VLAN table
//  3. TierLogs: the shared log read → loop / mac flap events, login lines
//  4. the port monitor over the port-stats collector's interface snapshot
//     (Tier 0 + the Tier 4a loop-protect state) — no command of its own, run
//     per device every max(floor, its counter cadence)
//
// Anomaly detection reports events (loop_events rows):
//   - stp_disabled: bridge has STP off and >1 non-edge port
//   - tcn_storm:    the ports' topology-changes counters rose by >= tcn_storm_threshold per minute
//   - loop_detected / mac_flap / bpdu_on_edge: directly from parsed bridge log
//   - port_link_down / port_disabled / port_link_flap / port_loop_protect: the port monitor
//
// It is a collect half built on the seams: the devices, their cadence and
// pause, and the settings come from Config; every device read goes through
// Exec; what its detectors resume from after a start (the port monitor's
// last states, the bridges known to run STP) and the stored interface types
// come from State; and each read is reported to Sink in an Emit of its own,
// its rows together with the events its detectors fired (KindBridgesSeen,
// KindBridgeVLANsSeen, KindPortStatesSeen, KindLoopEvent, and the login
// watch's KindDeviceFindingSeen). A detector's memory of a device advances
// only once that Emit returned nil: after a failed one the next read is
// judged against what is stored, and its events are not lost.
//
// Once per floor interval it has the rows devices no longer report pruned —
// a central job it triggers (healthPrune) — and reports the network.health
// summary (KindNetworkHealthSummary).
type NetworkHealthPoller struct {
	config edgeproto.ConfigSource
	exec   routeros.DeviceExec
	state  edgeproto.StateSource
	sink   edgeproto.Sink
	// ifaces serves the port monitor's input (UseInterfaceSnapshots).
	ifaces InterfaceSnapshots

	interval time.Duration
	// floor, when set, replaces interval (UseFloor); prune runs the central
	// prune job (UsePrune; nil: nothing is pruned).
	floor floorFunc
	prune pruneTrigger

	// previous per-port topology_changes (key device|bridge|interface) and the
	// time of each bridge's previous sample: TCN deltas are summed per bridge
	// and normalised per elapsed minute, so a slower per-device cadence does
	// not read as a storm.
	prevPortTC map[string]int
	prevTCAt   map[string]time.Time // key = device_id|bridge_name
	// per-device RouterOS capabilities learned by the bridge reader (which
	// print / monitor forms give STP state), and the path last logged so a
	// change is reported once.
	bridgeCaps map[string]routeros.BridgeCaps
	bridgePath map[string]string
	// bridges ever observed running STP — used to suppress false stp_disabled
	// when RouterOS 7.23 intermittently reports an rstp bridge as protocol=none.
	bridgeSTPSeen map[string]bool // key = device_id|bridge_name
	// log fingerprints already processed per device.
	seenLogs       map[string]map[string]time.Time
	lastLogPruneAt time.Time
	// per-device per-interface state for port-deactivation / flap detection.
	ports *portMonitor

	// logs is the shared per-device log read (UseLogReader); logins turns
	// its account lines into findings (UseLoginWatch).
	logs   *LogReader
	logins *LoginWatch

	// clock schedules the tiers per device; now is the loop's clock (a test
	// seam).
	clock *tierClock
	now   func() time.Time
	// lastPortScan is when the port monitor last ran per device.
	lastPortScan map[string]time.Time
	// The once-per-floor pass: the prune and the network.health summary,
	// with the per-device bridge/port counts of the latest visits and the
	// events stored since the last summary.
	lastMaint    time.Time
	bridgeCounts map[string]int
	portCounts   map[string]int
	newEvents    int
}

// floorFunc answers the fleet floor interval of network health
// (NetworkHealthFloor through the manager's floors cache).
type floorFunc func() time.Duration

// pruneTrigger runs the central prune job at now (Scheduler.Trigger in the
// monolith) and returns nothing.
type pruneTrigger func(now time.Time)

// InterfaceSnapshots serves each device's latest scheduled interface read:
// PortStatsCollector.DeviceSnapshot.
type InterfaceSnapshots interface {
	DeviceSnapshot(deviceID string) (rows []routeros.InterfaceSnapshot, at time.Time, ok bool)
}

// NewNetworkHealthPoller builds the network-health loop on s, with interval
// its floor until UseFloor; now is the loop's clock (nil: time.Now). It
// reads a log reader of its own, and its login watch knows no outbound
// address, until UseLogReader and UseLoginWatch hand it the shared ones.
func NewNetworkHealthPoller(s Seams, interval time.Duration, now func() time.Time) *NetworkHealthPoller {
	if interval <= 0 {
		interval = 60 * time.Second
	}
	if now == nil {
		now = time.Now
	}
	return &NetworkHealthPoller{
		config:        s.Config,
		exec:          s.Exec,
		state:         s.State,
		sink:          s.Sink,
		interval:      interval,
		prevPortTC:    make(map[string]int),
		prevTCAt:      make(map[string]time.Time),
		bridgeCaps:    make(map[string]routeros.BridgeCaps),
		bridgePath:    make(map[string]string),
		bridgeSTPSeen: make(map[string]bool),
		seenLogs:      make(map[string]map[string]time.Time),
		ports:         newPortMonitor(),
		logs:          NewLogReader(),
		logins:        NewLoginWatch(s.Config, nil),
		clock:         newTierClock(Schedule()),
		now:           now,
		lastPortScan:  make(map[string]time.Time),
		bridgeCounts:  make(map[string]int),
		portCounts:    make(map[string]int),
	}
}

// UseLogReader shares one log reader with the other pollers, so a device's
// buffer is read once per window for all of them.
func (n *NetworkHealthPoller) UseLogReader(r *LogReader) {
	if r != nil {
		n.logs = r
	}
}

// UseLoginWatch hands the account lines of the log read to w.
func (n *NetworkHealthPoller) UseLoginWatch(w *LoginWatch) {
	if w != nil {
		n.logins = w
	}
}

// UseInterfaceSnapshots feeds the port monitor from src instead of a device
// read. Without a source the port monitor does not run: it never prints the
// interface table itself.
func (n *NetworkHealthPoller) UseInterfaceSnapshots(src InterfaceSnapshots) {
	n.ifaces = src
}

// UseFloor makes the poller ask fn for its fleet floor interval (how often
// it prunes, publishes the summary and at most scans ports) instead of the
// fixed interval it was built with: the manager hands it NetworkHealthFloor,
// so the network_health_interval setting applies without a restart.
func (n *NetworkHealthPoller) UseFloor(fn func() time.Duration) {
	n.floor = fn
}

// UsePrune has fn run the central prune of the rows devices no longer
// report, once per floor interval, right before the summary.
func (n *NetworkHealthPoller) UsePrune(fn func(now time.Time)) {
	n.prune = fn
}

// defaultTCNStormThreshold is the topology-changes-per-cycle delta above which a
// bridge is considered to be in a TCN storm (unstable L2 — a flapping link or
// active loop) when the admin hasn't configured tcn_storm_threshold. The default
// is deliberately high: STP normally emits a handful of topology changes during
// routine port up/down, so a low threshold produced a lot of false positives.
const defaultTCNStormThreshold = 30

// tcnStormCriticalDelta is the per-cycle topology-changes delta at or above which
// a tcn_storm event is escalated from "warn" to "critical".
const tcnStormCriticalDelta = 100

const bridgeLogFingerprintTTL = 30 * time.Minute

// filterRealBridges drops entries that are not genuinely bridges. RouterOS 7.23's
// /interface/bridge/print can return non-bridge interfaces (ethernet ports, the
// loopback, WireGuard/veth, VLANs), which would otherwise be tracked as bridges
// and drive bogus topology-change "storms". nonBridgeNames is the set of interface
// names known (from their type) NOT to be bridges. Any entry in that set is
// removed; names not positively identified as non-bridge are kept (so real bridges
// are never lost), and the function is a no-op when the set is empty.
func filterRealBridges(bridges []routeros.BridgeInfo, nonBridgeNames map[string]bool) []routeros.BridgeInfo {
	if len(nonBridgeNames) == 0 {
		return bridges
	}
	out := make([]routeros.BridgeInfo, 0, len(bridges))
	for _, b := range bridges {
		if !nonBridgeNames[b.Name] {
			out = append(out, b)
		}
	}
	return out
}

func countNonEdgePorts(ports []routeros.BridgePortInfo) int {
	n := 0
	for _, p := range ports {
		if !p.Edge {
			n++
		}
	}
	return n
}

// shouldFlagSTPDisabled reports whether a bridge with STP off and multiple
// non-edge ports is a genuine loop risk worth a warning. everSTP suppresses the
// warning for any bridge we've ever seen running STP: RouterOS 7.23 intermittently
// reports an rstp bridge's protocol as "none", and trusting the "STP on" read over
// the flickering "off" read avoids a flood of false stp_disabled warnings. The
// loopback is always skipped (it never carries external traffic).
func shouldFlagSTPDisabled(b routeros.BridgeInfo, everSTP bool, nonEdgeCount int) bool {
	if b.STPEnabled() || everSTP {
		return false
	}
	switch strings.ToLower(b.Name) {
	case "lo", "loopback":
		return false
	}
	return nonEdgeCount > 1
}

// nonBridgeInterfaceNames returns the set of a device's interface names that are
// known (by stored type) not to be bridges. It asks State for the stored
// interface types rather than the device, because on RouterOS 7.23 the live
// interface fetch can fail (go-routeros parse errors) while the stored types
// stay valid — interface types effectively never change. nil when they cannot
// be read: no filter.
func (n *NetworkHealthPoller) nonBridgeInterfaceNames(deviceID string) map[string]bool {
	if n.state == nil {
		return nil
	}
	types, err := n.state.InterfaceTypes(deviceID)
	if err != nil {
		return nil
	}
	set := make(map[string]bool, len(types))
	for name, typ := range types {
		if typ != "" && !strings.EqualFold(typ, "bridge") {
			set[name] = true
		}
	}
	return set
}

// tcnStormSeverity decides whether a bridge's topology-change rate (the ports'
// counter deltas per minute, see bridgeTCNDelta) is a TCN storm and at what
// severity. Topology-change notifications are an STP concept, so only an
// STP-running bridge can storm — a non-STP "bridge" (incl. any interface
// mis-reported as a bridge) never fires, which is the definitive guard against
// the false positives.
func tcnStormSeverity(b routeros.BridgeInfo, deltaPerMinute, threshold int) (severity string, fire bool) {
	if !b.STPEnabled() {
		return "", false
	}
	if deltaPerMinute < threshold {
		return "", false
	}
	if deltaPerMinute >= tcnStormCriticalDelta {
		return "critical", true
	}
	return "warn", true
}

// normalizeTCNDelta converts a raw topology-change delta into a per-minute
// rate, so tcn_storm_threshold keeps its meaning at any poll cadence. Gaps
// up to a minute count as one minute: a fast cycle must not inflate a
// handful of changes into a storm.
func normalizeTCNDelta(delta int, elapsed time.Duration) int {
	if delta <= 0 {
		return 0
	}
	if minutes := elapsed.Minutes(); minutes > 1 {
		return int(math.Round(float64(delta) / minutes))
	}
	return delta
}

// bridgeTCNDelta sums the member ports' topology-changes deltas since the
// previous cycle and normalises the sum per elapsed minute. ok is false on a
// bridge's first sample (nothing to compare) and when no port carries a
// counter (RouterOS without the field). A port seen for the first time
// contributes nothing, so a port joining with a large counter is not a storm;
// neither is a counter that went backwards (a reboot).
func (n *NetworkHealthPoller) bridgeTCNDelta(key string, ports []routeros.BridgePortInfo, now time.Time) (perMinute int, ok bool) {
	sum, compared := 0, false
	for i := range ports {
		p := &ports[i]
		if !p.HasTopologyChanges {
			continue
		}
		pk := key + "|" + p.Interface
		prev, had := n.prevPortTC[pk]
		n.prevPortTC[pk] = p.TopologyChanges
		if !had {
			continue
		}
		compared = true
		if p.TopologyChanges > prev {
			sum += p.TopologyChanges - prev
		}
	}
	last, hadLast := n.prevTCAt[key]
	n.prevTCAt[key] = now
	if !hadLast || !compared {
		return 0, false
	}
	return normalizeTCNDelta(sum, now.Sub(last)), true
}

// keyDevice is the device of a detector key (device|bridge[|interface]).
func keyDevice(key string) string {
	if i := strings.IndexByte(key, '|'); i >= 0 {
		return key[:i]
	}
	return key
}

// pruneTCState forgets the TCN samples and reader capabilities of devices
// that no longer exist.
func (n *NetworkHealthPoller) pruneTCState(active map[string]bool) {
	for k := range n.prevPortTC {
		if !active[keyDevice(k)] {
			delete(n.prevPortTC, k)
		}
	}
	for k := range n.prevTCAt {
		if !active[keyDevice(k)] {
			delete(n.prevTCAt, k)
		}
	}
	for id := range n.bridgeCaps {
		if !active[id] {
			delete(n.bridgeCaps, id)
			delete(n.bridgePath, id)
		}
	}
}

// bridgeDetectors saves the bridge read's detector memory of deviceID — the
// TCN samples and the bridges seen running STP — and returns what puts it
// back: the read's Emit failed, and the next read is to be judged against
// what was stored.
func (n *NetworkHealthPoller) bridgeDetectors(deviceID string) (restore func()) {
	portTC := keyedOf(n.prevPortTC, deviceID)
	tcAt := keyedOf(n.prevTCAt, deviceID)
	stp := keyedOf(n.bridgeSTPSeen, deviceID)
	return func() {
		putKeyed(n.prevPortTC, deviceID, portTC)
		putKeyed(n.prevTCAt, deviceID, tcAt)
		putKeyed(n.bridgeSTPSeen, deviceID, stp)
	}
}

// keyedOf copies the entries of m whose key belongs to deviceID.
func keyedOf[V any](m map[string]V, deviceID string) map[string]V {
	out := make(map[string]V)
	for k, v := range m {
		if keyDevice(k) == deviceID {
			out[k] = v
		}
	}
	return out
}

// putKeyed replaces deviceID's entries of m with saved.
func putKeyed[V any](m map[string]V, deviceID string, saved map[string]V) {
	for k := range m {
		if keyDevice(k) == deviceID {
			delete(m, k)
		}
	}
	for k, v := range saved {
		m[k] = v
	}
}

func ptr[T any](v T) *T { return &v }

// Run resumes the detectors' state, waits for the topology loop's first
// reads, then visits the devices every pollerTick until ctx is done.
func (n *NetworkHealthPoller) Run(ctx context.Context) {
	n.restore()
	// Stagger after the topology poller's initial run.
	if !sleepCtx(ctx, 20*time.Second) {
		return
	}
	for {
		n.safePoll(ctx)
		if !sleepCtx(ctx, pollerTick) {
			return
		}
	}
}

// restore seeds the detectors from State, once at the start: the port
// monitor's last states, so the first poll after a restart only suppresses
// transitions of interfaces it has genuinely never seen (every disabled or
// down port would stay invisible until it changed otherwise), and "has run
// STP" for the bridges stored as running it, so a flickering protocol read
// right after a restart does not produce a false stp_disabled.
func (n *NetworkHealthPoller) restore() {
	if n.state == nil {
		return
	}
	if states, err := n.state.PortStates(); err != nil {
		log.Printf("network health: restore port state: %v", err)
	} else {
		n.ports.Restore(states)
	}
	if bridges, err := n.state.STPBridges(); err == nil {
		for _, b := range bridges {
			n.bridgeSTPSeen[b.DeviceID+"|"+b.Bridge] = true
		}
	}
}

func (n *NetworkHealthPoller) safePoll(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("network health: panic: %v", r)
		}
	}()
	n.poll(ctx)
}

// poll is one tick: every device's due work, then — once per floor interval —
// the prune and the network.health summary.
func (n *NetworkHealthPoller) poll(ctx context.Context) {
	devices, err := n.config.Devices()
	if err != nil {
		return
	}
	now := n.now()

	active := specIDs(devices)
	n.ports.pruneDevices(active)
	n.pruneTCState(active)
	n.logs.Prune(activeSet(active))
	n.clock.retain(active)
	for id := range n.lastPortScan {
		if !active[id] {
			delete(n.lastPortScan, id)
		}
	}
	for _, m := range []map[string]int{n.bridgeCounts, n.portCounts} {
		for id := range m {
			if !active[id] {
				delete(m, id)
			}
		}
	}

	var settings *healthSettings
	for _, dev := range devices {
		if ctx.Err() != nil {
			return
		}
		n.visit(ctx, dev, now, &settings)
	}
	n.maintain(ctx, now)
}

// activeSet is ids as the log reader's Prune takes them.
func activeSet(ids map[string]bool) map[string]struct{} {
	out := make(map[string]struct{}, len(ids))
	for id := range ids {
		out[id] = struct{}{}
	}
	return out
}

// healthSettings are the runtime-tunable knobs a visit reads, loaded at most
// once per tick and only when some device has work to do.
type healthSettings struct {
	ports PortMonitorSettings
	tcn   int
}

func (n *NetworkHealthPoller) settingsOnce(s **healthSettings) *healthSettings {
	if *s == nil {
		*s = &healthSettings{ports: loadPortMonitorSettings(n.config), tcn: n.tcnStormThreshold()}
	}
	return *s
}

// portScanInterval is how often the port monitor runs over dev's snapshot:
// every floor interval, or every counter read when that is slower. The
// snapshot only changes on a counter read; interface_state rows are written
// per scan.
func (n *NetworkHealthPoller) portScanInterval(dev edgeproto.DeviceSpec) time.Duration {
	return max(n.floorInterval(), dev.Cadence[devclass.TierCounters])
}

func (n *NetworkHealthPoller) floorInterval() time.Duration {
	if n.floor != nil {
		if d := n.floor(); d > 0 {
			return d
		}
	}
	return n.interval
}

// visit runs dev's work that is due at now: the port monitor, then the bridge
// (Tier 2a–2c), VLAN (3a) and log reads on one pooled client. A device whose
// bridge read fails is not asked for the rest this tick.
func (n *NetworkHealthPoller) visit(ctx context.Context, dev edgeproto.DeviceSpec, now time.Time, s **healthSettings) {
	if !dev.Online {
		delete(n.bridgeCounts, dev.ID)
		delete(n.portCounts, dev.ID)
	}
	var bpIv, vlIv, lgIv time.Duration
	if dev.Online {
		bpIv = dev.RunInterval(devclass.TierBridgePorts)
		vlIv = dev.RunInterval(devclass.TierBridgeVLAN)
		lgIv = dev.RunInterval(devclass.TierLogs)
	}
	bpDue := n.clock.due(dev.ID, devclass.TierBridgePorts, bpIv, now)
	vlDue := n.clock.due(dev.ID, devclass.TierBridgeVLAN, vlIv, now)
	lgDue := n.clock.due(dev.ID, devclass.TierLogs, lgIv, now)

	// Port monitoring: link down / admin disable / flap / loop-protect on
	// every matching interface. This is independent of bridge state because
	// it surfaces issues on uplink interfaces and unbridged WAN ports too,
	// and it reads the shared interface snapshot — no device command, so
	// neither a pooled connection nor a successful bridge read is needed. A
	// paused device has no new snapshot to look at.
	if dev.Online && !dev.Paused && now.Sub(n.lastPortScan[dev.ID]) >= n.portScanInterval(dev) {
		if set := n.settingsOnce(s); set.ports.Enabled {
			n.monitorPorts(ctx, dev, set.ports)
		}
		n.lastPortScan[dev.ID] = now
	}

	if !bpDue && !vlDue && !lgDue {
		return
	}
	run := n.exec.Device(ctx, dev.ID)
	if run == nil {
		retry := now.Add(noClientRetry)
		for _, t := range []struct {
			tier devclass.Tier
			due  bool
		}{{devclass.TierBridgePorts, bpDue}, {devclass.TierBridgeVLAN, vlDue}, {devclass.TierLogs, lgDue}} {
			if t.due {
				n.clock.retryAt(dev.ID, t.tier, retry)
			}
		}
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("network health: panic on %s: %v\n%s", dev.Name, r, debug.Stack())
		}
	}()
	if bpDue {
		ok := n.readBridges(ctx, dev, run, now, n.settingsOnce(s).tcn)
		n.clock.ran(dev.ID, devclass.TierBridgePorts, bpIv, n.now())
		if !ok {
			return
		}
	}
	if vlDue {
		n.readVLANs(ctx, dev, run)
		n.clock.ran(dev.ID, devclass.TierBridgeVLAN, vlIv, n.now())
	}
	if lgDue {
		n.readLogs(ctx, dev, run, now, lgIv)
		n.clock.ran(dev.ID, devclass.TierLogs, lgIv, n.now())
	}
}

// emit reports obs in one Emit; what was read is stored even while the loop
// is stopping.
func (n *NetworkHealthPoller) emit(ctx context.Context, obs []edgeproto.Observation) error {
	return n.sink.Emit(context.WithoutCancel(ctx), nil, obs...)
}

// loopEvent is an event of the device as an observation at at.
func loopEvent(deviceID string, at time.Time, e edgeproto.LoopEvent) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindLoopEvent, Subject: deviceID, ObservedAt: at, Body: e}
}

// readBridges is Tier 2a–2c: the bridges, their ports' STP state and the
// bridge summary, reported with what the stp_disabled and tcn_storm
// detectors make of them. It reports whether the device answered.
func (n *NetworkHealthPoller) readBridges(ctx context.Context, dev edgeproto.DeviceSpec, run routeros.Runner, cycleStart time.Time, tcnThreshold int) bool {
	bridges, err := routeros.ListBridges(run)
	if err != nil {
		return false
	}
	// Keep only genuine bridges — some RouterOS versions report
	// non-bridge interfaces via /interface/bridge/print, which would
	// otherwise be tracked as bridges, monitored, and drive false TCN
	// storms. Use stored interface types (a live fetch can fail on 7.23).
	bridges = filterRealBridges(bridges, n.nonBridgeInterfaceNames(dev.ID))
	state, err := routeros.ReadBridgeState(run, bridges, n.bridgeCaps[dev.ID], dev.Version, cycleStart)
	if err != nil {
		return false
	}
	n.bridgeCaps[dev.ID] = state.Caps
	if prev := n.bridgePath[dev.ID]; prev != state.Path {
		n.bridgePath[dev.ID] = state.Path
		log.Printf("network health: %s: STP state via %s (%d commands for %d bridges, %d ports)",
			dev.Name, state.Path, 1+state.Commands, len(state.Bridges), len(state.Ports))
	}
	bridges, ports := state.Bridges, state.Ports

	// Group ports by bridge for port_count and stp_disabled detection.
	portsByBridge := make(map[string][]routeros.BridgePortInfo)
	for _, p := range ports {
		portsByBridge[p.Bridge] = append(portsByBridge[p.Bridge], p)
	}

	restore := n.bridgeDetectors(dev.ID)
	var seen edgeproto.BridgesSeen
	var events []edgeproto.Observation
	for _, b := range bridges {
		seen.Bridges = append(seen.Bridges, edgeproto.BridgeRow{
			Name:               b.Name,
			Protocol:           b.ProtocolMode,
			STPEnabled:         b.STPEnabled(),
			BridgeID:           b.BridgeID,
			RootBridgeID:       b.RootBridgeID,
			RootPathCost:       b.RootPathCost,
			RootPort:           b.RootPort,
			TopologyChanges:    b.TopologyChanges,
			LastTopologyChange: b.LastTopologyChange,
			PortCount:          len(portsByBridge[b.Name]),
			STPSource:          state.Path,
		})

		key := dev.ID + "|" + b.Name
		// The bridge monitor has no topology-changes field: the TCN
		// rate is the sum of the ports' counter deltas, per minute.
		tcnDelta, hadPrev := n.bridgeTCNDelta(key, portsByBridge[b.Name], cycleStart)

		// Remember bridges that run STP so a later flickering "none" read
		// (RouterOS 7.23) doesn't produce a false stp_disabled warning.
		if b.STPEnabled() {
			n.bridgeSTPSeen[key] = true
		}

		// stp_disabled: bridge has multiple *non-edge* ports but no STP.
		// A loop needs at least two non-edge ports to physically form, so
		// counting only non-edge ports stops access-only bridges (all
		// edge ports) and single-uplink bridges from false-firing.
		nonEdgeCount := countNonEdgePorts(portsByBridge[b.Name])
		if shouldFlagSTPDisabled(b, n.bridgeSTPSeen[key], nonEdgeCount) {
			events = append(events, loopEvent(dev.ID, cycleStart, edgeproto.LoopEvent{
				Type: "stp_disabled", Severity: "warn", Bridge: b.Name,
				Message: fmt.Sprintf("bridge %q runs %d non-edge ports with STP disabled (protocol=%s)",
					b.Name, nonEdgeCount, nonempty(b.ProtocolMode, "none")),
			}))
		}

		// tcn_storm: topology changes rising fast. Only STP-running
		// bridges can storm (see tcnStormSeverity); the threshold is
		// runtime-tunable, per minute, and escalates to critical past
		// a hard ceiling regardless of the configured warn threshold.
		if hadPrev {
			if severity, fire := tcnStormSeverity(b, tcnDelta, tcnThreshold); fire {
				events = append(events, loopEvent(dev.ID, cycleStart, edgeproto.LoopEvent{
					Type: "tcn_storm", Severity: severity, Bridge: b.Name,
					Message: fmt.Sprintf("bridge %q topology-changes rose by %d/min since last poll (now %d)",
						b.Name, tcnDelta, b.TopologyChanges),
				}))
			}
		}
	}

	for _, p := range ports {
		row := edgeproto.BridgePortRow{
			Bridge:           p.Bridge,
			Interface:        p.Interface,
			Role:             p.Role,
			Status:           p.Status,
			Edge:             p.Edge,
			PointToPoint:     p.PointToPoint,
			PathCost:         p.PathCost,
			DesignatedBridge: p.DesignatedBridge,
			Inactive:         ptr(p.Inactive),
			Disabled:         ptr(p.Disabled),
			HWOffloadGroup:   p.HWOffloadGroup,
			PortState:        p.PortState,
			EdgeConfig:       p.EdgeConfig,
			Horizon:          p.Horizon,
		}
		if p.HWReported {
			row.HW = ptr(p.HW)
		}
		// Unknown stays NULL: a device that reports no runtime state
		// or counter must not look like "not forwarding, 0 changes".
		if p.HasRuntime {
			row.Forwarding, row.Learning = ptr(p.Forwarding), ptr(p.Learning)
		}
		if p.HasTopologyChanges {
			row.TopologyChanges = ptr(p.TopologyChanges)
		}
		if p.HWOffloadReported {
			row.HWOffload = ptr(p.HWOffload)
		}
		if p.PVID > 0 {
			row.PVID = ptr(p.PVID)
		}
		seen.Ports = append(seen.Ports, row)
	}

	obs := append([]edgeproto.Observation{{
		Kind: edgeproto.KindBridgesSeen, Subject: dev.ID, ObservedAt: cycleStart, Body: seen,
	}}, events...)
	if err := n.emit(ctx, obs); err != nil {
		restore()
		log.Printf("network health: store the bridges of %s: %v", dev.Name, err)
		return true
	}
	n.bridgeCounts[dev.ID] = len(bridges)
	n.newEvents += len(events)
	return true
}

// readVLANs is Tier 3a: the bridge VLAN table — which VLANs exist and where
// they're tagged / untagged. Best-effort: devices without bridge VLAN
// filtering return an empty table.
func (n *NetworkHealthPoller) readVLANs(ctx context.Context, dev edgeproto.DeviceSpec, run routeros.Runner) {
	vlans, err := routeros.GetBridgeVLANs(run)
	if err != nil {
		return
	}
	var seen edgeproto.BridgeVLANsSeen
	for _, v := range vlans {
		seen.VLANs = append(seen.VLANs, edgeproto.BridgeVLANRow{
			Bridge:          v.Bridge,
			VLANIDs:         v.VLANIDs,
			Tagged:          v.Tagged,
			Untagged:        v.Untagged,
			CurrentTagged:   v.CurrentTagged,
			CurrentUntagged: v.CurrentUntagged,
			Comment:         v.Comment,
		})
	}
	if err := n.emit(ctx, []edgeproto.Observation{{
		Kind: edgeproto.KindBridgeVLANsSeen, Subject: dev.ID, ObservedAt: n.now(), Body: seen,
	}}); err != nil {
		log.Printf("network health: store the bridge VLANs of %s: %v", dev.Name, err)
	}
}

// readLogs is TierLogs: bridge log events (loop / mac flap / bpdu on edge) and
// account lines from the shared per-device log read, whose window follows the
// device's log cadence — reported in one Emit.
func (n *NetworkHealthPoller) readLogs(ctx context.Context, dev edgeproto.DeviceSpec, run routeros.Runner, now time.Time, interval time.Duration) {
	entries, err := n.logs.Entries(logConsumerBridge, dev.ID, run, now, logReadWindow(interval))
	if err != nil {
		return
	}
	restoreSeen := n.logFingerprints(dev.ID)
	events := n.bridgeLogEvents(dev.ID, routeros.BridgeLogEventsFrom(entries), now)
	findings, restoreLogins := n.logins.Process(dev, run, entries, now)
	obs := append(events, findings...)
	if len(obs) == 0 {
		return
	}
	if err := n.emit(ctx, obs); err != nil {
		restoreSeen()
		restoreLogins()
		log.Printf("network health: store the log events of %s: %v", dev.Name, err)
		return
	}
	n.newEvents += len(events)
}

// logFingerprints saves deviceID's bridge-log fingerprints and returns what
// puts them back.
func (n *NetworkHealthPoller) logFingerprints(deviceID string) (restore func()) {
	saved, had := n.seenLogs[deviceID]
	var copied map[string]time.Time
	if had {
		copied = make(map[string]time.Time, len(saved))
		for k, v := range saved {
			copied[k] = v
		}
	}
	return func() {
		if had {
			n.seenLogs[deviceID] = copied
		} else {
			delete(n.seenLogs, deviceID)
		}
	}
}

// maintain runs once per floor interval: it has the central job prune the
// rows of bridges, ports, VLANs and interfaces devices stopped reporting
// (healthPrune), prunes the log fingerprints and reports the network.health
// summary.
func (n *NetworkHealthPoller) maintain(ctx context.Context, now time.Time) {
	if !n.lastMaint.IsZero() && now.Sub(n.lastMaint) < n.floorInterval() {
		return
	}
	n.lastMaint = now

	if n.prune != nil {
		n.prune(now)
	}

	if now.Sub(n.lastLogPruneAt) > 5*time.Minute {
		n.pruneLogFingerprints(now)
		n.lastLogPruneAt = now
	}

	// Report a summary so the UI can refresh: the bridges and ports of each
	// device's latest visit, and the events since the last summary.
	totalBridges, totalPorts := 0, 0
	for _, c := range n.bridgeCounts {
		totalBridges += c
	}
	for _, c := range n.portCounts {
		totalPorts += c
	}
	if err := n.emit(ctx, []edgeproto.Observation{{
		Kind: edgeproto.KindNetworkHealthSummary, ObservedAt: now,
		Body: edgeproto.NetworkHealthSummary{Bridges: totalBridges, Ports: totalPorts, NewEvents: n.newEvents},
	}}); err != nil {
		log.Printf("network health: summary: %v", err)
	}

	if n.newEvents > 0 {
		log.Printf("network health: %d bridges polled, %d new loop events", totalBridges, n.newEvents)
	}
	n.newEvents = 0
}

// bridgeLogEvents turns new bridge log events of one device into events to
// report. Every line the shared LogReader hands out is new — the buffer it
// found on its first read of the device is handed to nobody, so a backend
// restart does not replay old loops — and the fingerprints only guard
// against a line delivered twice.
func (n *NetworkHealthPoller) bridgeLogEvents(devID string, events []routeros.BridgeLogEvent, now time.Time) []edgeproto.Observation {
	seen := n.seenLogs[devID]
	if seen == nil {
		seen = make(map[string]time.Time)
		n.seenLogs[devID] = seen
	}

	var out []edgeproto.Observation
	for i := range events {
		ev := &events[i]
		fp := ev.Fingerprint()
		if _, ok := seen[fp]; ok {
			seen[fp] = now
			continue
		}
		seen[fp] = now

		severity := "warn"
		switch ev.Kind {
		case "loop_detected", "mac_flap":
			severity = "critical"
		}
		message := ev.Message
		if message == "" {
			message = ev.Kind
		}
		port := ev.Port
		if ev.OtherPort != "" {
			port = ev.Port + " ↔ " + ev.OtherPort
		}
		out = append(out, loopEvent(devID, now, edgeproto.LoopEvent{
			Type: ev.Kind, Severity: severity, Bridge: ev.Bridge, Interface: port, MAC: ev.MAC, Message: message,
		}))
	}
	return out
}

// monitorPorts runs the port monitor over dev's latest interface snapshot —
// the port-stats collector's Tier 0 read with the Tier 4a loop-protect state
// merged in — and reports the scanned interfaces' states with the events it
// found, in one Emit. The rows are processed as of the snapshot's read time,
// so a snapshot seen on two cycles counts its link-downs once. A device
// without a fresh snapshot (offline, or not read since startup) is skipped
// this cycle, as a failed interface print was before.
func (n *NetworkHealthPoller) monitorPorts(ctx context.Context, dev edgeproto.DeviceSpec, settings PortMonitorSettings) {
	if n.ifaces == nil {
		n.portCounts[dev.ID] = 0
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("network health: panic monitoring ports of %s: %v\n%s", dev.Name, r, debug.Stack())
		}
	}()
	rows, at, ok := n.ifaces.DeviceSnapshot(dev.ID)
	if !ok {
		n.portCounts[dev.ID] = 0
		return
	}
	restore := n.ports.save(dev.ID)
	n.ports.rememberFirstRun(dev.ID)
	var scan edgeproto.PortStatesSeen
	var events []edgeproto.Observation
	for _, iface := range rows {
		if !settings.includeInterface(iface) {
			continue
		}
		pevents, state := n.ports.processInterface(dev.ID, iface, settings, at)
		scan.Ports = append(scan.Ports, state)
		for _, pe := range pevents {
			events = append(events, loopEvent(dev.ID, at, edgeproto.LoopEvent{
				Type: pe.Kind, Severity: pe.Severity, Interface: pe.Interface, Message: pe.Message,
			}))
		}
	}
	n.ports.markDeviceProcessed(dev.ID)
	obs := append([]edgeproto.Observation{{
		Kind: edgeproto.KindPortStatesSeen, Subject: dev.ID, ObservedAt: at, Body: scan,
	}}, events...)
	if err := n.emit(ctx, obs); err != nil {
		restore()
		log.Printf("network health: store the port states of %s: %v", dev.Name, err)
		return
	}
	n.newEvents += len(events)
	n.portCounts[dev.ID] = len(scan.Ports)
}

func (n *NetworkHealthPoller) pruneLogFingerprints(now time.Time) {
	cutoff := now.Add(-bridgeLogFingerprintTTL)
	for devID, seen := range n.seenLogs {
		for fp, t := range seen {
			if t.Before(cutoff) {
				delete(seen, fp)
			}
		}
		if len(seen) == 0 {
			delete(n.seenLogs, devID)
		}
	}
}

// tcnStormThreshold reads the runtime-tunable TCN-storm delta (the
// tcn_storm_threshold setting), falling back to the default. Read each tick so
// Settings changes apply without a backend restart.
func (n *NetworkHealthPoller) tcnStormThreshold() int {
	t, err := strconv.Atoi(strings.TrimSpace(n.config.Setting("tcn_storm_threshold")))
	if err != nil || t <= 0 {
		return defaultTCNStormThreshold
	}
	return t
}

func nonempty(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
