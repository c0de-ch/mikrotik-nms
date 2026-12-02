package poller

import (
	"context"
	"log"
	"time"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// inventoryRefresh bounds how long an unchanged interfaces row goes without
// a rewrite. Rows are written when their inventory changes, and all of them
// at least this often, so last_updated keeps the meaning it had when the
// hourly info pass rewrote the table.
const inventoryRefresh = time.Hour

// DeviceIfaces is one device's interface state as the port-stats collector
// holds it.
type DeviceIfaces struct {
	// At is when the Tier 0 /interface/print behind Rows was read (UTC).
	At time.Time
	// EthernetAt is when the merged Tier 4a ethernet rows were read; zero
	// when none is merged (not read yet, or stale).
	EthernetAt time.Time
	// Rows is the Tier 0 read in the device's print order, ethernet ports
	// with their Tier 4a row merged in by name. A copy: callers may keep it.
	Rows []routeros.InterfaceSnapshot
	// CommandsLastMinute counts the RouterOS commands this collector issued
	// to the device during the last complete minute (Tier 0, Tier 4a, and the
	// HostsPoller's FDB and stacking reads, which count as the collector's) —
	// the seed of the per-device NMS self-metrics.
	CommandsLastMinute int
}

// deviceState is the collector's per-device memory.
type deviceState struct {
	// Tier 0: the latest rows (the shared interface snapshot), when they
	// were read, and at which interval (every age rule of the device
	// follows it).
	at       time.Time
	interval time.Duration
	rows     []routeros.InterfaceStats
	// Tier 4a: the latest ethernet rows by name.
	ethAt       time.Time
	ethInterval time.Duration
	eth         map[string]routeros.EthernetStats
	// Tier 3c: the /interface/vlan rows of the latest stacking read and when
	// it was read (zero = not since startup).
	vlans   []routeros.VLANInfo
	vlansAt time.Time
	// When each tier is due next; zero = at the next wake-up.
	nextStats, nextEthernet time.Time
	// ethAnchor anchors Tier 4a's slot grid: the first cycle that planned the
	// read (zero = none yet). Tier 0 runs every counter interval and is not
	// arranged around anything; it counts from the end of its last read.
	ethAnchor time.Time
	// What the interfaces table last received, by name; invAt is when every
	// row was last written. nil = nothing written since startup.
	inv   map[string]inventoryRow
	invAt time.Time
	// Commands issued to the device: cmdCount in unix minute cmdMinute,
	// cmdPrev in the minute before it.
	cmdMinute         int64
	cmdCount, cmdPrev int
	// An admin pause or protect mode seen by the last cycle, and the end of
	// the pause (zero = until a cycle sees it lifted; protect mode has no
	// end time): nothing of the device expires meanwhile.
	frozen      bool
	frozenUntil time.Time
}

// frozenAt reports whether the device's rows do not age at now: it is paused
// or protected.
func (st *deviceState) frozenAt(now time.Time) bool {
	return st.frozen && (st.frozenUntil.IsZero() || now.Before(st.frozenUntil))
}

// current reports whether the Tier 0 rows are within 3× the device's
// interval of now — the wall-clock rule that expires its rates and that the
// counter-delta gap rule mirrors.
func (st *deviceState) current(now time.Time) bool {
	return !st.at.IsZero() && now.Sub(st.at) <= 3*st.interval
}

// openFor is how long after its last Tier 0 read the device's next counter
// delta is still expected — its interval with the full ±10 % jitter, plus the
// cycle's reply wait — and the flush keeps the minutes it will credit open
// (flushBoundaryLocked).
func (st *deviceState) openFor() time.Duration {
	return st.interval + st.interval/10 + portStatsMaxWait
}

// fresh reports whether the Tier 0 rows may still be served at now: current,
// or the device is paused or protected — its last read stays the device's
// state while nobody reads it as its cadence says, it does not age into
// "gone".
func (st *deviceState) fresh(now time.Time) bool {
	return st.current(now) || (!st.at.IsZero() && st.frozenAt(now))
}

// ethernetFresh is fresh for the Tier 4a rows.
func (st *deviceState) ethernetFresh(now time.Time) bool {
	if st.ethAt.IsZero() {
		return false
	}
	return now.Sub(st.ethAt) <= 3*st.ethInterval || st.frozenAt(now)
}

// commandsLastMinute is the command count of the last complete minute
// before now.
func (st *deviceState) commandsLastMinute(now time.Time) int {
	switch now.Unix() / 60 {
	case st.cmdMinute:
		return st.cmdPrev
	case st.cmdMinute + 1:
		return st.cmdCount
	}
	return 0
}

// deviceLocked returns (creating) deviceID's state. c.mu held.
func (c *PortStatsCollector) deviceLocked(deviceID string) *deviceState {
	st := c.devs[deviceID]
	if st == nil {
		st = &deviceState{}
		c.devs[deviceID] = st
	}
	return st
}

// forgetDevicesNotIn drops the state of devices that no longer exist.
func (c *PortStatsCollector) forgetDevicesNotIn(devices []edgeproto.DeviceSpec) {
	keep := make(map[string]bool, len(devices))
	for _, d := range devices {
		keep[d.ID] = true
	}
	c.mu.Lock()
	for id := range c.devs {
		if !keep[id] {
			delete(c.devs, id)
		}
	}
	c.mu.Unlock()
}

// retryEthernet makes deviceID's Tier 4a read due again at the next wake-up.
func (c *PortStatsCollector) retryEthernet(deviceID string) {
	c.mu.Lock()
	c.deviceLocked(deviceID).nextEthernet = time.Time{}
	c.mu.Unlock()
}

// retryStats makes deviceID's Tier 0 read due again at the next wake-up.
func (c *PortStatsCollector) retryStats(deviceID string) {
	c.mu.Lock()
	c.deviceLocked(deviceID).nextStats = time.Time{}
	c.mu.Unlock()
}

// ingestEthernet stores one device's Tier 4a rows read at t.
func (c *PortStatsCollector) ingestEthernet(deviceID string, rows []routeros.EthernetStats, t time.Time, interval time.Duration) {
	byName := make(map[string]routeros.EthernetStats, len(rows))
	for _, e := range rows {
		byName[e.Name] = e
	}
	c.mu.Lock()
	st := c.deviceLocked(deviceID)
	st.eth, st.ethAt, st.ethInterval = byName, t, interval
	c.mu.Unlock()
}

// DeviceSnapshot returns deviceID's latest Tier 0 interface read with the
// Tier 4a ethernet rows merged in by name, and when it was read. ok is false
// before the first read and once the read is older than 3× the device's
// counter interval (offline or failing device) — not while the device's
// polling is paused, when the last read stays served; consumers then fall
// back to what they cached — none of them prints the interface table on a
// schedule of its own. Safe for concurrent use; the rows are a copy. A nil
// collector has no snapshots.
func (c *PortStatsCollector) DeviceSnapshot(deviceID string) (rows []routeros.InterfaceSnapshot, at time.Time, ok bool) {
	d, ok := c.DeviceIfaces(deviceID)
	return d.Rows, d.At, ok
}

// DeviceIfaces is DeviceSnapshot with the rest of the device's state. ok
// reports a servable snapshot as DeviceSnapshot does; CommandsLastMinute is
// filled for every device the collector knows, ok or not (a device that
// stopped answering still received the commands).
func (c *PortStatsCollector) DeviceIfaces(deviceID string) (DeviceIfaces, bool) {
	if c == nil {
		return DeviceIfaces{}, false
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.devs[deviceID]
	if st == nil {
		return DeviceIfaces{}, false
	}
	d := DeviceIfaces{CommandsLastMinute: st.commandsLastMinute(now)}
	if !st.fresh(now) {
		return d, false
	}
	var eth map[string]routeros.EthernetStats
	if st.ethernetFresh(now) {
		eth, d.EthernetAt = st.eth, st.ethAt
	}
	d.At = st.at
	d.Rows = routeros.MergeEthernet(st.rows, eth)
	return d, true
}

// LastTier0 is when deviceID's latest successful Tier 0 read ended (the
// reading its snapshot and rates come from); zero before the first one and
// once it has expired. The post-poll CPU sample is timed by it. A nil
// collector has none.
func (c *PortStatsCollector) LastTier0(deviceID string) time.Time {
	if c == nil {
		return time.Time{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if st := c.devs[deviceID]; st != nil {
		return st.at
	}
	return time.Time{}
}

// DeviceVLANs returns deviceID's /interface/vlan rows (name, vlan-id, parent)
// from its latest stacking read (Tier 3c) and when that was read; ok is false
// until the first read since startup. Unlike the counter snapshot it does
// not expire: VLAN stacking rarely changes, a failing read leaves the last
// one standing (as interface_relations does), and the flow ifIndex sync that
// reads it uses it next to a fresh interface snapshot only. Safe for
// concurrent use; the rows are a copy. A nil collector has none.
func (c *PortStatsCollector) DeviceVLANs(deviceID string) (vlans []routeros.VLANInfo, at time.Time, ok bool) {
	if c == nil {
		return nil, time.Time{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.devs[deviceID]
	if st == nil || st.vlansAt.IsZero() {
		return nil, time.Time{}, false
	}
	return append([]routeros.VLANInfo{}, st.vlans...), st.vlansAt, true
}

// StoreVLANs keeps the VLAN rows of a stacking read taken at t (the
// HostsPoller's VLANStore).
func (c *PortStatsCollector) StoreVLANs(deviceID string, rels []routeros.InterfaceRelation, t time.Time) {
	vlans := routeros.VLANs(rels)
	c.mu.Lock()
	st := c.deviceLocked(deviceID)
	st.vlans, st.vlansAt = vlans, t
	c.mu.Unlock()
}

// inventoryRow is the part of an interface the interfaces table stores.
type inventoryRow struct {
	typ, mac, comment string
	mtu               int
	running, disabled bool
}

func inventoryOf(s routeros.InterfaceStats) inventoryRow {
	return inventoryRow{typ: s.Type, mac: s.MAC, comment: s.Comment, mtu: s.MTU, running: s.Running, disabled: s.Disabled}
}

func interfaceRow(s routeros.InterfaceStats) edgeproto.Interface {
	return edgeproto.Interface{
		Name: s.Name, Type: s.Type, MAC: s.MAC, MTU: s.MTU, Running: s.Running, Disabled: s.Disabled, Comment: s.Comment,
	}
}

// syncInventory keeps the interfaces table in step with a Tier 0 read taken
// at t — the job the hourly info pass's own /interface/print used to do —
// through one KindInterfacesSeen. A row is upserted when one of its inventory
// fields changed since the last stored report, and every row at least each
// inventoryRefresh (and on the first read after startup). The device's rows
// the print no longer lists — interfaces removed or renamed, dynamic CAPsMAN
// radios that went away — are pruned in the same Emit, with the same guard as
// before: an empty print never wipes a device. What was reported is
// remembered only once the Emit succeeded.
func (c *PortStatsCollector) syncInventory(dev edgeproto.DeviceSpec, stats []routeros.InterfaceStats, t time.Time) {
	if c.sink == nil || len(stats) == 0 {
		return
	}
	current := make(map[string]inventoryRow, len(stats))
	names := make([]string, 0, len(stats))
	for _, s := range stats {
		if _, dup := current[s.Name]; !dup {
			names = append(names, s.Name)
		}
		current[s.Name] = inventoryOf(s)
	}

	c.mu.Lock()
	st := c.deviceLocked(dev.ID)
	full := st.inv == nil || t.Sub(st.invAt) >= inventoryRefresh
	var upserts []edgeproto.Interface
	for _, s := range stats {
		if prev, ok := st.inv[s.Name]; full || !ok || prev != inventoryOf(s) {
			upserts = append(upserts, interfaceRow(s))
		}
	}
	gone := false
	for name := range st.inv {
		if _, ok := current[name]; !ok {
			gone = true
			break
		}
	}
	c.mu.Unlock()
	if len(upserts) == 0 && !gone {
		return
	}

	var keep []string
	if full || gone {
		keep = names
	}
	err := c.sink.Emit(context.WithoutCancel(context.Background()), nil, edgeproto.Observation{
		Kind: edgeproto.KindInterfacesSeen, Subject: dev.ID, ObservedAt: t,
		Body: edgeproto.InterfacesSeen{Upserts: upserts, Keep: keep}})
	if err != nil {
		c.logThrottled("inventory:"+dev.ID, "poller portstats: store interfaces of %s: %v", dev.Name, err)
		return // retried with the next read: inv still holds the last write
	}
	c.mu.Lock()
	if st := c.devs[dev.ID]; st != nil {
		st.inv = current
		if full {
			st.invAt = t
		}
	}
	c.mu.Unlock()
}

// countedLink returns deviceID's link from Exec with every command on it
// counted against the device (DeviceIfaces.CommandsLastMinute), or
// errNoClient when there is no session now.
func (c *PortStatsCollector) countedLink(deviceID string) (routeros.Runner, error) {
	run := c.exec.Device(context.Background(), deviceID)
	if run == nil {
		return nil, errNoClient
	}
	return c.counting(deviceID, run), nil
}

// counting is run with every command on it counted against deviceID: the
// collector's own reads (countedLink) and the hosts reads (hostsSeams).
func (c *PortStatsCollector) counting(deviceID string, run routeros.Runner) routeros.Runner {
	return routeros.CountingRunner(run, func() { c.countCommand(deviceID, c.now()) })
}

// deviceIDs lists the managed devices' IDs for a flush's device-minutes;
// listed is false when Config could not list them.
func (c *PortStatsCollector) deviceIDs() (ids []string, listed bool) {
	devices, err := c.config.Devices()
	if err != nil {
		log.Printf("poller load: list devices: %v", err)
		return nil, false
	}
	ids = make([]string, 0, len(devices))
	for _, d := range devices {
		ids = append(ids, d.ID)
	}
	return ids, true
}

// countCommand records one RouterOS command issued to deviceID at t.
func (c *PortStatsCollector) countCommand(deviceID string, t time.Time) {
	m := t.Unix() / 60
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.deviceLocked(deviceID)
	switch m {
	case st.cmdMinute:
	case st.cmdMinute + 1:
		st.cmdPrev, st.cmdCount, st.cmdMinute = st.cmdCount, 0, m
	default: // first command, a quiet minute in between, or a clock step
		st.cmdPrev, st.cmdCount, st.cmdMinute = 0, 0, m
	}
	st.cmdCount++
}
