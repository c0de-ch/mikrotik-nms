package poller

import (
	"context"
	"errors"
	"log"
	"runtime/debug"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

const (
	// portHostsStartupDelay holds the first FDB dump back after startup.
	portHostsStartupDelay = 30 * time.Second
	// portHostsRetryDelay is how soon a device skipped for want of a pooled
	// connection gets its FDB dump and stacking prints again (see tick).
	portHostsRetryDelay = noClientRetry
)

// VLANStore keeps the VLAN rows of a device's latest stacking read, which the
// flow ifIndex sync reads instead of printing the VLAN table
// (PortStatsCollector.DeviceVLANs).
type VLANStore interface {
	StoreVLANs(deviceID string, rels []routeros.InterfaceRelation, at time.Time)
}

// sessionCloser ends one device's session. It hands no session out.
type sessionCloser func(deviceID string)

// logTimes is when each error was last logged: the log throttle.
type logTimes map[string]time.Time

// HostsPoller reads, per device, what lies behind its ports at layer 2: the
// bridge FDB (/interface/bridge/host, Tier 3b) and the interface stacking —
// bond members and the carriers of VLAN and PPPoE-client interfaces (Tier 3c)
// — each on the device's own cadence with port_hosts_interval as the floor.
// It reports a dump as one KindPortHostsSeen and, once that is stored, the
// presence of the clients it lists as one KindBridgePresenceSeen in an Emit of
// its own, which may fail alone; a stacking read as one KindRelationsSeen.
// ingest writes port_hosts, mac_lookup's l2_seen_at and l2_seen_by, and
// interface_relations.
//
// It is the collect half of the port-stats collector's hosts loop, built on
// the seams: the devices come from Config, every device read goes through
// Exec — in the monolith counted as one of the collector's
// (DeviceIfaces.CommandsLastMinute) — and nothing is written but through Sink.
// What else it needs of the collector it is given: its latest interface reads,
// which say what stacking menus are worth printing, and the store of the VLAN
// rows.
type HostsPoller struct {
	config edgeproto.ConfigSource
	exec   routeros.DeviceExec
	sink   edgeproto.Sink
	ifaces InterfaceSnapshots
	vlans  VLANStore
	// closeSession closes a device's session after a panic while one of its
	// reads was handled.
	closeSession sessionCloser

	// clock schedules the reads per device and now is the loop's time (test
	// seams, both). lastLog is when each device's error was last logged; only
	// the loop's goroutine uses it.
	clock   *tierClock
	now     func() time.Time
	lastLog logTimes
}

// NewHostsPoller builds the hosts reads on s. ifaces serves the latest
// interface reads (nil: there are none, and every stacking menu is printed),
// vlans keeps the VLAN rows (nil: nobody does), closeSession ends a device's
// session after a panic (nil: nothing does), now is the loop's clock (nil:
// time.Now).
func NewHostsPoller(s Seams, ifaces InterfaceSnapshots, vlans VLANStore, closeSession func(deviceID string),
	now func() time.Time) *HostsPoller {
	if now == nil {
		now = time.Now
	}
	return &HostsPoller{
		config: s.Config, exec: s.Exec, sink: s.Sink, ifaces: ifaces, vlans: vlans, closeSession: closeSession,
		clock:   newTierClock(Schedule()),
		now:     now,
		lastLog: make(logTimes),
	}
}

// Run ticks every pollerTick, from portHostsStartupDelay on, until ctx is done.
func (p *HostsPoller) Run(ctx context.Context) {
	if !sleepCtx(ctx, portHostsStartupDelay) {
		return
	}
	for {
		p.safeTick(ctx)
		if !sleepCtx(ctx, pollerTick) {
			return
		}
	}
}

func (p *HostsPoller) safeTick(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("poller portstats: panic in hosts pass: %v\n%s", r, debug.Stack())
		}
	}()
	p.tick(ctx)
}

// tick runs, device by device, the FDB dumps and stacking reads that are due.
// Offline and paused devices run neither. A device without a pooled connection
// is retried after portHostsRetryDelay — on a cold start the pool has dialled
// only a few devices by the first pass, and without the retry most of the
// fleet would have no FDB rows (so no access/wireless roles) for a whole
// interval.
func (p *HostsPoller) tick(ctx context.Context) {
	devices, err := p.config.Devices()
	if err != nil {
		log.Printf("poller portstats: hosts list devices: %v", err)
		return
	}
	p.clock.retain(specIDs(devices))
	now := p.now()
	for _, dev := range devices {
		if ctx.Err() != nil {
			return
		}
		var fdbIv, relIv time.Duration
		if dev.Online {
			fdbIv = dev.RunInterval(devclass.TierBridgeHosts)
			relIv = dev.RunInterval(devclass.TierRelations)
		}
		fdbDue := p.clock.due(dev.ID, devclass.TierBridgeHosts, fdbIv, now)
		relDue := p.clock.due(dev.ID, devclass.TierRelations, relIv, now)
		if fdbDue || relDue {
			p.visit(ctx, dev, fdbDue, relDue, fdbIv, relIv)
		}
	}
}

// visit runs one device's due reads: the FDB dump first, then the stacking —
// which a device that just failed its dump is not asked for (it waits its
// interval), as the dump's failure says the session is unwell.
func (p *HostsPoller) visit(ctx context.Context, dev edgeproto.DeviceSpec, fdbDue, relDue bool, fdbIv, relIv time.Duration) {
	if fdbDue {
		err := p.collectDeviceHosts(ctx, dev)
		end := p.now()
		if errors.Is(err, errNoClient) {
			p.clock.retryAt(dev.ID, devclass.TierBridgeHosts, end.Add(portHostsRetryDelay))
			if relDue {
				p.clock.retryAt(dev.ID, devclass.TierRelations, end.Add(portHostsRetryDelay))
			}
			return
		}
		p.clock.ran(dev.ID, devclass.TierBridgeHosts, fdbIv, end)
		if err != nil {
			if relDue {
				p.clock.ran(dev.ID, devclass.TierRelations, relIv, end)
			}
			return
		}
	}
	if relDue {
		err := p.collectDeviceRelations(ctx, dev)
		end := p.now()
		if errors.Is(err, errNoClient) {
			p.clock.retryAt(dev.ID, devclass.TierRelations, end.Add(portHostsRetryDelay))
			return
		}
		p.clock.ran(dev.ID, devclass.TierRelations, relIv, end)
	}
}

// collectDeviceHosts dumps one device's FDB and reports it, then the presence
// of the clients it lists. It returns errNoClient when the device had no pooled
// connection, and the read error (logged here) when the dump failed. A dump
// that was read but could not be stored is logged and counts as read.
func (p *HostsPoller) collectDeviceHosts(ctx context.Context, dev edgeproto.DeviceSpec) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = p.recovered(dev, "bridge hosts", r)
		}
	}()

	run := p.exec.Device(ctx, dev.ID)
	if run == nil {
		return errNoClient
	}
	hosts, err := routeros.GetBridgeHosts(run)
	if err != nil {
		p.logThrottled("hosts:"+dev.ID, "poller portstats: bridge hosts for %s: %v", dev.Name, err)
		return err
	}
	dump := edgeproto.PortHostsSeen{Hosts: make([]edgeproto.PortHost, 0, len(hosts))}
	for _, h := range hosts {
		dump.Hosts = append(dump.Hosts, edgeproto.PortHost{
			Interface: h.Interface, MAC: h.MACAddress, VID: h.VID, Bridge: h.Bridge,
		})
	}
	at := p.now()
	// What was read is stored even while the loop is stopping.
	store := context.WithoutCancel(ctx)
	if err := p.sink.Emit(store, nil, edgeproto.Observation{
		Kind: edgeproto.KindPortHostsSeen, Subject: dev.ID, ObservedAt: at, Body: dump,
	}); err != nil {
		log.Printf("poller portstats: store bridge hosts for %s: %v", dev.Name, err)
		return nil
	}
	// The clients this table lists are on the network now (Presence). An Emit
	// of its own: a mark that fails keeps the dump.
	if err := p.sink.Emit(store, nil, edgeproto.Observation{
		Kind: edgeproto.KindBridgePresenceSeen, Subject: dev.ID, ObservedAt: at, Body: edgeproto.BridgePresenceSeen{},
	}); err != nil {
		log.Printf("poller portstats: mark clients of %s seen: %v", dev.Name, err)
	}
	return nil
}

// collectDeviceRelations reads one device's interface stacking, keeps its VLAN
// rows (VLANStore) and reports it. The read prints only the menus the device
// has an interface for (relationMenus): a device without a VLAN interface has
// "no VLANs", not an unknown. A failed read reports nothing, so the previous
// rows stay: stacking rarely changes, and a partial answer must not drop a
// bond's members. A menu the device refuses (a !trap) keeps that kind's
// previous rows — and, for the VLAN menu, the VLAN rows in memory — while the
// kinds the read did settle are replaced. It returns errNoClient when the
// device had no pooled connection.
func (p *HostsPoller) collectDeviceRelations(ctx context.Context, dev edgeproto.DeviceSpec) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = p.recovered(dev, "interface stacking", r)
		}
	}()

	run := p.exec.Device(ctx, dev.ID)
	if run == nil {
		return errNoClient
	}
	read, err := routeros.GetInterfaceRelations(run, p.relationMenus(dev.ID))
	if err != nil {
		p.logThrottled("relations:"+dev.ID, "poller portstats: interface stacking for %s: %v", dev.Name, err)
		return err
	}
	if len(read.Refused) > 0 {
		p.logThrottled("relations-refused:"+dev.ID, "poller portstats: interface stacking for %s: the device refused the %s menus; their previous rows stay",
			dev.Name, strings.Join(read.Refused, ", "))
	}
	at := p.now()
	// The VLAN rows are the latest read's, stored or not.
	if read.Settled(routeros.RelationVLAN) && p.vlans != nil {
		p.vlans.StoreVLANs(dev.ID, read.Relations, at.UTC())
	}
	seen := edgeproto.RelationsSeen{
		Relations: make([]edgeproto.InterfaceRelation, 0, len(read.Relations)),
		Kept:      read.Refused,
	}
	for _, r := range read.Relations {
		seen.Relations = append(seen.Relations, edgeproto.InterfaceRelation{Interface: r.Iface, Kind: r.Kind, Parent: r.Parent})
	}
	if err := p.sink.Emit(context.WithoutCancel(ctx), nil, edgeproto.Observation{
		Kind: edgeproto.KindRelationsSeen, Subject: dev.ID, ObservedAt: at, Body: seen,
	}); err != nil {
		log.Printf("poller portstats: store interface stacking for %s: %v", dev.Name, err)
	}
	return nil
}

// relationMenus is which stacking menus deviceID's Tier 3c read prints: with
// a fresh Tier 0 interface snapshot, only those the device has an interface
// for (a bond, a vlan, a pppoe-out); without one — or with an empty one,
// which never wipes a device — all of them.
func (p *HostsPoller) relationMenus(deviceID string) routeros.RelationMenus {
	if p.ifaces == nil {
		return routeros.AllRelationMenus
	}
	rows, _, ok := p.ifaces.DeviceSnapshot(deviceID)
	if !ok || len(rows) == 0 {
		return routeros.AllRelationMenus
	}
	types := make([]string, len(rows))
	for i, r := range rows {
		types[i] = r.Type
	}
	return routeros.RelationMenusOf(types...)
}

// recovered handles a panic while one of dev's reads, what, was handled: it is
// logged, the device's session is closed, and it is the read's error.
func (p *HostsPoller) recovered(dev edgeproto.DeviceSpec, what string, r any) error {
	log.Printf("poller portstats: panic reading %s of %s (%s): %v\n%s", what, dev.Name, dev.ID, r, debug.Stack())
	if p.closeSession != nil {
		p.closeSession(dev.ID)
	}
	return errors.New("panic reading " + what)
}

// logThrottled logs at most once per portStatsLogEvery per key, so a device
// that keeps failing doesn't flood the log.
func (p *HostsPoller) logThrottled(key, format string, args ...any) {
	now := p.now()
	if last, seen := p.lastLog[key]; seen && now.Sub(last) < portStatsLogEvery {
		return
	}
	p.lastLog[key] = now
	log.Printf(format, args...)
}
