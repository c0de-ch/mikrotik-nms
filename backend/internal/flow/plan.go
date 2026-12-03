package flow

import (
	"database/sql"
	"fmt"
	"log"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/topology"
)

// The address plan's cadence (§7.1): the central job flow-plan builds it
// PlanFirstDelay after a start and every PlanInterval.
const (
	PlanFirstDelay = 60 * time.Second
	PlanInterval   = 15 * time.Minute
	// PlanRetry re-runs the plan soon when it could not be what it should:
	// built while a device's uplink rows were stale by their device's window
	// — after a restart that followed a longer downtime the topology reads
	// refresh them within about a minute, and a plan built before that
	// classifies WAN prefixes (default-route interfaces) as internal for a
	// whole PlanInterval — or, after a start, not built at all because no
	// device's addresses are stored yet (the first address reads are under
	// way). Bounded by PlanMaxRetries, so a device whose routes cannot be
	// read, or an instance no addresses ever reach, does not keep the plan
	// on a 60 s cadence.
	PlanRetry      = 60 * time.Second
	PlanMaxRetries = 5
)

// planAddr is one address a managed device reported.
type planAddr struct {
	host     netip.Addr   // the configured address
	prefix   netip.Prefix // its network (masked)
	deviceID string
	iface    string
	ifType   string // from the interfaces table
}

var planClassRank = map[string]int{"transit": 1, "vpn": 2, "internal": 3}

// buildPlan classifies the reported addresses (contract §7.1):
//  1. vpn when the interface is of a VPN type or a fresh vpn uplink;
//  2. transit when it is a fresh non-VPN default-route uplink whose gateway
//     does not lie in a shared prefix of that interface (a LAN client's
//     default route via the LAN router), no other device reported an
//     address inside the prefix and no other device's management address
//     lies inside it;
//  3. internal otherwise.
//
// Duplicates of a prefix merge internal > vpn > transit, except that a
// prefix inside a flow_external_prefixes entry is never upgraded to
// internal. Every address also gets a host-length row (/32, /128) with the
// class of the most specific prefix holding it: classification does not
// change, and the views recognise the device's own interface addresses as
// "self". deviceAddrs maps device id -> devices.address.
func buildPlan(addrs []planAddr, deviceAddrs map[string]netip.Addr, uplinks []queries.DeviceUplink,
	external []netip.Prefix, now time.Time) []queries.FlowPrefix {
	type upKey struct{ device, iface string }
	vpnUp, wanUp := map[upKey]bool{}, map[upKey]bool{}
	for _, u := range uplinks {
		k := upKey{u.DeviceID, u.Interface}
		switch u.Kind {
		case "vpn":
			vpnUp[k] = true
		case "default-route":
			if !topology.IsVPNIfaceType(u.IfaceType) {
				wanUp[k] = true
			}
		}
	}
	insideExternal := func(p netip.Prefix) bool {
		for _, e := range external {
			if e.Bits() <= p.Bits() && e.Contains(p.Addr()) {
				return true
			}
		}
		return false
	}
	shared := func(a planAddr) bool {
		for _, o := range addrs {
			if o.deviceID != a.deviceID && a.prefix.Contains(o.host) {
				return true
			}
		}
		for id, da := range deviceAddrs {
			if id != a.deviceID && da.IsValid() && a.prefix.Contains(da) {
				return true
			}
		}
		return false
	}
	// A default route whose gateway lies in a shared prefix of the same
	// interface is a LAN client's route via the LAN router (a switch on the
	// LAN, a firewall's LAN leg), not an Internet uplink.
	for _, u := range uplinks {
		k := upKey{u.DeviceID, u.Interface}
		if !wanUp[k] {
			continue
		}
		gwStr, _, _ := strings.Cut(strings.TrimSpace(u.GatewayIP), "%")
		gw, err := netip.ParseAddr(gwStr)
		if err != nil {
			continue
		}
		gw = gw.Unmap()
		for _, a := range addrs {
			if a.deviceID == u.DeviceID && a.iface == u.Interface && a.prefix.Contains(gw) && shared(a) {
				delete(wanUp, k)
				break
			}
		}
	}
	rank := func(r queries.FlowPrefix) int {
		if r.Class == "internal" && insideExternal(r.Prefix) {
			return 0
		}
		return planClassRank[r.Class]
	}
	best := map[netip.Prefix]queries.FlowPrefix{}
	merge := func(row queries.FlowPrefix) {
		if cur, ok := best[row.Prefix]; !ok || rank(row) > rank(cur) {
			best[row.Prefix] = row
		}
	}
	for _, a := range addrs {
		k := upKey{a.deviceID, a.iface}
		class := "internal"
		switch {
		case topology.IsVPNIfaceType(a.ifType) || vpnUp[k]:
			class = "vpn"
		case wanUp[k] && !shared(a):
			class = "transit"
		}
		merge(queries.FlowPrefix{Prefix: a.prefix, Class: class, DeviceID: a.deviceID, Iface: a.iface, UpdatedAt: now})
	}
	// Host rows: the class of the most specific (merged) prefix holding the
	// address; a configured /32 or /128 already is one.
	nets := make([]queries.FlowPrefix, 0, len(best))
	for _, r := range best {
		nets = append(nets, r)
	}
	slices.SortFunc(nets, func(a, b queries.FlowPrefix) int { return b.Prefix.Bits() - a.Prefix.Bits() })
	for _, a := range addrs {
		host := netip.PrefixFrom(a.host, a.host.BitLen())
		if _, ok := best[host]; ok {
			continue
		}
		for _, r := range nets {
			if r.Prefix.Contains(a.host) {
				merge(queries.FlowPrefix{Prefix: host, Class: r.Class, DeviceID: a.deviceID, Iface: a.iface, UpdatedAt: now})
				break
			}
		}
	}
	out := make([]queries.FlowPrefix, 0, len(best))
	for _, r := range best {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b queries.FlowPrefix) int {
		if c := a.Prefix.Addr().Compare(b.Prefix.Addr()); c != 0 {
			return c
		}
		return a.Prefix.Bits() - b.Prefix.Bits()
	})
	return out
}

// planAddrsOf converts a device's reported addresses (skipping parse
// errors, link-local and loopback). A host-length global IPv6 address (a
// DHCPv6 IA_NA /128 on a LAN client) is widened to its /64: nothing else can
// lie inside a /128, so the LAN /64 would never be learned and the LAN's
// IPv6 hosts would classify as external. Other lengths (e.g. a pool /80)
// are kept as configured.
func planAddrsOf(deviceID string, list []queries.DeviceAddress, types map[string]string) []planAddr {
	var out []planAddr
	for _, a := range list {
		p, err := netip.ParsePrefix(a.Address)
		if err != nil {
			continue
		}
		host := p.Addr().Unmap()
		if host.IsLinkLocalUnicast() || host.IsLoopback() || host.IsUnspecified() {
			continue
		}
		p = netip.PrefixFrom(host, p.Bits()-(p.Addr().BitLen()-host.BitLen())).Masked()
		if host.Is6() && p.Bits() == 128 && host.IsGlobalUnicast() {
			p = netip.PrefixFrom(host, 64).Masked()
		}
		out = append(out, planAddr{host: host, prefix: p, deviceID: deviceID, iface: a.Interface, ifType: types[a.Interface]})
	}
	return out
}

// carryFrozenPrefixes adds the stored plan rows of the frozen devices —
// paused, or protected — whose prefix the new plan lacks: nobody reads those
// devices' addresses, so what the plan held of them stays. Their stored
// addresses do not age either (queries.AddressAge), so this only matters for
// a device frozen since before its addresses were first stored.
func carryFrozenPrefixes(db *sql.DB, plan []queries.FlowPrefix, frozen map[string]bool) []queries.FlowPrefix {
	if len(frozen) == 0 {
		return plan
	}
	prev, err := queries.ListFlowPrefixes(db)
	if err != nil {
		log.Printf("flow plan: previous prefixes: %v", err)
		return plan
	}
	have := make(map[netip.Prefix]bool, len(plan))
	for _, p := range plan {
		have[p.Prefix] = true
	}
	for _, p := range prev {
		if frozen[p.DeviceID] && !have[p.Prefix] {
			plan = append(plan, p)
			have[p.Prefix] = true
		}
	}
	return plan
}

// staleUplinks reports whether a device whose addresses are in the plan has
// default-route / vpn uplink rows, none of them fresh: its egress
// classification (transit / vpn) is then not known yet.
func staleUplinks(answered map[string]bool, fresh, all []queries.DeviceUplink) bool {
	hasFresh, hasAny := map[string]bool{}, map[string]bool{}
	for _, u := range fresh {
		hasFresh[u.DeviceID] = true
	}
	for _, u := range all {
		if u.Kind == "default-route" || u.Kind == "vpn" {
			hasAny[u.DeviceID] = true
		}
	}
	for id := range answered {
		if hasAny[id] && !hasFresh[id] {
			return true
		}
	}
	return false
}

// planResult is what one build of the plan came to.
type planResult struct {
	// devices is how many devices' stored addresses are current; 0 = no plan
	// was built, and the previous one stands.
	devices  int
	prefixes int
	// staleUplinks: the plan was built while one of those devices' uplink
	// rows were stale.
	staleUplinks bool
}

// refreshPlan builds the plan from the stored device addresses
// (device_addresses, written by the address reads' apply half) and replaces
// flow_prefixes — database only, so any instance can. A device's addresses
// count while they are current by addrAge: read within its window, or of any
// age while the device is paused or protected. When no device's are, the
// previous plan is kept: never an empty plan. Uplink rows are judged by
// uplinkAge.
func refreshPlan(db *sql.DB, addrAge queries.AddressAge, uplinkAge queries.UplinkAge, now time.Time) (planResult, error) {
	var res planResult
	devices, err := queries.ListDevices(db)
	if err != nil {
		return res, fmt.Errorf("list devices: %w", err)
	}
	deviceAddrs := map[string]netip.Addr{}
	frozen := map[string]bool{}
	for i := range devices {
		d := &devices[i]
		if a, err := netip.ParseAddr(d.Address); err == nil {
			deviceAddrs[d.ID] = a.Unmap()
		}
		isFrozen := d.PollingPaused(now)
		if addrAge != nil {
			_, isFrozen = addrAge(*d, now)
		}
		if isFrozen {
			frozen[d.ID] = true
		}
	}
	stored, err := queries.ListFreshDeviceAddresses(db, addrAge, now)
	if err != nil {
		return res, fmt.Errorf("device addresses: %w", err)
	}
	byDevice := map[string][]queries.DeviceAddress{}
	for _, a := range stored {
		byDevice[a.DeviceID] = append(byDevice[a.DeviceID], a)
	}
	// In the device list's order, as when the plan read the devices itself:
	// of two devices on one network the first is the one the prefix names.
	var order []string
	for i := range devices {
		if len(byDevice[devices[i].ID]) > 0 {
			order = append(order, devices[i].ID)
		}
	}
	if len(order) == 0 {
		return res, nil
	}
	answered := map[string]bool{}
	var addrs []planAddr
	for _, id := range order {
		answered[id] = true
		types := map[string]string{}
		if ifs, err := queries.ListInterfacesByDevice(db, id); err == nil {
			for _, i := range ifs {
				types[i.Name] = i.Type
			}
		}
		addrs = append(addrs, planAddrsOf(id, byDevice[id], types)...)
	}
	uplinks, err := queries.ListFreshDeviceUplinks(db, uplinkAge, now)
	if err != nil {
		return res, fmt.Errorf("uplinks: %w", err)
	}
	all, err := queries.ListDeviceUplinks(db, 365*24*time.Hour)
	if err != nil {
		return res, fmt.Errorf("uplinks: %w", err)
	}
	plan := buildPlan(addrs, deviceAddrs, uplinks, prefixListSetting(db, "flow_external_prefixes"), now)
	plan = carryFrozenPrefixes(db, plan, frozen)
	if err := queries.ReplaceFlowPrefixes(db, plan); err != nil {
		return res, fmt.Errorf("store: %w", err)
	}
	return planResult{devices: len(answered), prefixes: len(plan), staleUplinks: staleUplinks(answered, uplinks, all)}, nil
}

// Planner builds the flow address plan: the body of the central job
// flow-plan. It reads and writes the database only — the devices' addresses
// are stored by the address reads (poller.AddressPoller, where the flow
// collector listens) — and remembers whether the last build is to be
// repeated soon (PlanRetry).
type Planner struct {
	db        *sql.DB
	addrAge   queries.AddressAge
	uplinkAge queries.UplinkAge

	mu      sync.Mutex
	soon    bool // the next run is PlanRetry away
	retries int  // repeats in a row for stale uplinks
	// built: a plan was built since the start; starting counts the repeats
	// made for want of stored addresses before that.
	built    bool
	starting int
}

// NewPlanner builds the plan on db: a device's addresses current by addrAge
// (nil: queries.DefaultAddressWindow, a pause honoured), its uplinks by
// uplinkAge (nil: queries.DefaultUplinkWindow).
func NewPlanner(db *sql.DB, addrAge queries.AddressAge, uplinkAge queries.UplinkAge) *Planner {
	return &Planner{db: db, addrAge: addrAge, uplinkAge: uplinkAge}
}

// Refresh builds the plan at now. An error leaves the previous plan and the
// period as they are.
func (p *Planner) Refresh(now time.Time) error {
	res, err := refreshPlan(p.db, p.addrAge, p.uplinkAge, now)
	if err != nil {
		return fmt.Errorf("flow plan: %w", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case res.devices == 0:
		// Nothing to build from. After a start the first address reads may
		// still be under way: look again soon, a few times.
		p.retries = 0
		p.soon = !p.built && p.starting < PlanMaxRetries
		if p.soon {
			p.starting++
		}
		return nil
	case res.staleUplinks && p.retries < PlanMaxRetries:
		p.retries++
		p.soon = true
		log.Printf("flow plan: %d prefixes from %d devices (uplinks not refreshed yet; retrying in %s)", res.prefixes, res.devices, PlanRetry)
	default:
		p.retries, p.soon = 0, false
		log.Printf("flow plan: %d prefixes from %d devices", res.prefixes, res.devices)
	}
	p.built = true
	return nil
}

// Period is how long after the last run the next is due: PlanRetry while the
// last build is to be repeated, else PlanInterval.
func (p *Planner) Period() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.soon {
		return PlanRetry
	}
	return PlanInterval
}
