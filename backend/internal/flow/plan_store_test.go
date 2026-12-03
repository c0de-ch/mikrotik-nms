package flow

import (
	"database/sql"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
)

// planRig is a database with two devices whose addresses the address reads
// stored: rb, a router with a WAN (its default route), a LAN and a WireGuard
// tunnel, and sw, a switch on that LAN with a VLAN of its own.
type planRig struct {
	t   *testing.T
	db  *sql.DB
	now time.Time
}

func newPlanRig(t *testing.T) *planRig {
	t.Helper()
	r := &planRig{t: t, db: testDB(t), now: time.Now().UTC().Truncate(time.Second)}
	for id, addr := range map[string]string{"rb": "192.0.2.1", "sw": "192.0.2.2"} {
		if err := queries.CreateDevice(r.db, &queries.Device{ID: id, Identity: id, Address: addr, Username: "u", Status: "online"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := queries.UpsertInterface(r.db, &queries.Interface{ID: "rb:wg0", DeviceID: "rb", Name: "wg0", Type: "wg"}); err != nil {
		t.Fatal(err)
	}
	// The router's egress, as the topology reads store it: current.
	if err := queries.ReplaceDeviceUplinks(r.db, "rb", []queries.DeviceUplink{
		{DeviceID: "rb", Kind: "default-route", Interface: "ether1", IfaceType: "ether", GatewayIP: "198.51.100.1"}}); err != nil {
		t.Fatal(err)
	}
	return r
}

// read stores what an address read of id found age ago.
func (r *planRig) read(id string, age time.Duration, addrs ...queries.DeviceAddress) {
	r.t.Helper()
	if err := queries.ReplaceDeviceAddresses(r.db, id, addrs, r.now.Add(-age)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *planRig) readBoth(age time.Duration) {
	r.t.Helper()
	r.read("rb", age,
		queries.DeviceAddress{Address: "198.51.100.2/30", Interface: "ether1", Family: "ip"},
		queries.DeviceAddress{Address: "192.0.2.1/24", Interface: "bridge", Family: "ip"},
		queries.DeviceAddress{Address: "10.8.0.1/24", Interface: "wg0", Family: "ip"})
	r.read("sw", age,
		queries.DeviceAddress{Address: "192.0.2.2/24", Interface: "bridge", Family: "ip"},
		queries.DeviceAddress{Address: "10.20.0.1/24", Interface: "vlan20", VlanID: "20", Family: "ip"})
}

// plan is flow_prefixes as prefix → "class/device".
func (r *planRig) plan() map[string]string {
	r.t.Helper()
	rows, err := queries.ListFlowPrefixes(r.db)
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[string]string{}
	for _, p := range rows {
		out[p.Prefix.String()] = p.Class + "/" + p.DeviceID
	}
	return out
}

func (r *planRig) wantPlan(what string, want map[string]string) {
	r.t.Helper()
	got := r.plan()
	if len(got) != len(want) {
		r.t.Errorf("%s: plan = %v, want %v", what, got, want)
		return
	}
	for p, c := range want {
		if got[p] != c {
			r.t.Errorf("%s: %s = %q, want %q (plan %v)", what, p, got[p], c, got)
		}
	}
}

var bothDevicesPlan = map[string]string{
	"198.51.100.0/30": "transit/rb", "198.51.100.2/32": "transit/rb",
	"192.0.2.0/24": "internal/rb", "192.0.2.1/32": "internal/rb", "192.0.2.2/32": "internal/sw",
	"10.8.0.0/24": "vpn/rb", "10.8.0.1/32": "vpn/rb",
	"10.20.0.0/24": "internal/sw", "10.20.0.1/32": "internal/sw",
}

// The plan is built from the stored addresses alone — the function is handed
// no device link: the WAN of the router's default route is transit, the
// tunnel's network vpn (by the stored interface type), the rest internal.
func TestPlanIsBuiltFromTheStoredAddresses(t *testing.T) {
	r := newPlanRig(t)
	r.readBoth(10 * time.Minute)
	res, err := refreshPlan(r.db, nil, nil, r.now)
	if err != nil || res.devices != 2 || res.prefixes != len(bothDevicesPlan) || res.staleUplinks {
		t.Fatalf("refreshPlan = %+v, %v; want a plan of %d prefixes from 2 devices", res, err, len(bothDevicesPlan))
	}
	r.wantPlan("both devices read 10 min ago", bothDevicesPlan)
}

// A device whose addresses were not read for three reads' time drops out of
// the plan: what only it held goes, what another device holds too stays.
// When no device's addresses are current the previous plan is kept — never
// an empty one.
func TestPlanDropsADeviceWhoseAddressesAged(t *testing.T) {
	r := newPlanRig(t)
	r.readBoth(10 * time.Minute)
	if _, err := refreshPlan(r.db, nil, nil, r.now); err != nil {
		t.Fatal(err)
	}
	r.read("sw", 46*time.Minute,
		queries.DeviceAddress{Address: "192.0.2.2/24", Interface: "bridge", Family: "ip"},
		queries.DeviceAddress{Address: "10.20.0.1/24", Interface: "vlan20", VlanID: "20", Family: "ip"})
	res, err := refreshPlan(r.db, nil, nil, r.now)
	if err != nil || res.devices != 1 {
		t.Fatalf("refreshPlan = %+v, %v; want a plan from the one device read in time", res, err)
	}
	r.wantPlan("the switch not read for 46 min", map[string]string{
		"198.51.100.0/30": "transit/rb", "198.51.100.2/32": "transit/rb",
		"192.0.2.0/24": "internal/rb", "192.0.2.1/32": "internal/rb",
		"10.8.0.0/24": "vpn/rb", "10.8.0.1/32": "vpn/rb",
	})

	// Nobody read in time: the plan stands as it was.
	before := r.plan()
	res, err = refreshPlan(r.db, nil, nil, r.now.Add(2*time.Hour))
	if err != nil || res.devices != 0 || res.prefixes != 0 {
		t.Fatalf("refreshPlan two hours later = %+v, %v; want no plan built", res, err)
	}
	r.wantPlan("no device's addresses current", before)
}

// A frozen device's addresses do not age — nobody reads it — so it stays in
// the plan: a paused one without any rule, a protected one by the rule the
// wiring hands over.
func TestPlanKeepsAFrozenDevicesAddresses(t *testing.T) {
	r := newPlanRig(t)
	r.readBoth(5 * time.Hour)
	r.read("rb", 10*time.Minute,
		queries.DeviceAddress{Address: "198.51.100.2/30", Interface: "ether1", Family: "ip"},
		queries.DeviceAddress{Address: "192.0.2.1/24", Interface: "bridge", Family: "ip"},
		queries.DeviceAddress{Address: "10.8.0.1/24", Interface: "wg0", Family: "ip"})
	if err := queries.PauseDevicePolling(r.db, "sw", r.now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if res, err := refreshPlan(r.db, nil, nil, r.now); err != nil || res.devices != 2 {
		t.Fatalf("with the switch paused: %+v, %v; want both devices in the plan", res, err)
	}
	r.wantPlan("the switch paused, last read 5 h ago", bothDevicesPlan)

	if err := queries.ResumeDevicePolling(r.db, "sw"); err != nil {
		t.Fatal(err)
	}
	protected := func(dev queries.Device, _ time.Time) (time.Duration, bool) { return 45 * time.Minute, dev.ID == "sw" }
	if res, err := refreshPlan(r.db, protected, nil, r.now); err != nil || res.devices != 2 {
		t.Fatalf("with the switch protected: %+v, %v; want both devices in the plan", res, err)
	}
	r.wantPlan("the switch protected, last read 5 h ago", bothDevicesPlan)
	if res, err := refreshPlan(r.db, nil, nil, r.now); err != nil || res.devices != 1 {
		t.Fatalf("neither paused nor protected: %+v, %v; want the switch aged out", res, err)
	}
}

// A device frozen since before its addresses were first stored keeps the
// prefixes the plan held of it.
func TestPlanCarriesAFrozenDeviceWithoutStoredAddresses(t *testing.T) {
	r := newPlanRig(t)
	r.readBoth(10 * time.Minute)
	if _, err := refreshPlan(r.db, nil, nil, r.now); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(`DELETE FROM device_addresses WHERE device_id = 'sw'`); err != nil {
		t.Fatal(err)
	}
	if err := queries.PauseDevicePolling(r.db, "sw", r.now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if res, err := refreshPlan(r.db, nil, nil, r.now); err != nil || res.devices != 1 {
		t.Fatalf("refreshPlan = %+v, %v", res, err)
	}
	r.wantPlan("the paused switch has no stored addresses", bothDevicesPlan)

	// Protected instead of paused: the same, by the rule the wiring hands
	// over.
	if err := queries.ResumeDevicePolling(r.db, "sw"); err != nil {
		t.Fatal(err)
	}
	protected := func(dev queries.Device, _ time.Time) (time.Duration, bool) { return 45 * time.Minute, dev.ID == "sw" }
	if res, err := refreshPlan(r.db, protected, nil, r.now); err != nil || res.devices != 1 {
		t.Fatalf("refreshPlan = %+v, %v", res, err)
	}
	r.wantPlan("the protected switch has no stored addresses", bothDevicesPlan)
	// Neither: what only the switch held is gone.
	if _, err := refreshPlan(r.db, nil, nil, r.now); err != nil {
		t.Fatal(err)
	}
	if got := r.plan(); got["10.20.0.0/24"] != "" || got["192.0.2.0/24"] != "internal/rb" {
		t.Fatalf("with the switch neither frozen nor read: %v, want its own prefix gone", got)
	}
}

// stale makes the router's uplink rows older than any window.
func (r *planRig) staleUplinks() {
	r.t.Helper()
	if _, err := r.db.Exec(`UPDATE device_uplinks SET last_seen = datetime('now', '-2 days')`); err != nil {
		r.t.Fatal(err)
	}
}

// A plan built while a device's uplink rows are stale is built again a
// minute later — its WAN would be internal for a quarter of an hour — five
// times at most, and at once back on the quarter-hour when the rows are
// current.
func TestPlannerRepeatsSoonWhileUplinksAreStale(t *testing.T) {
	r := newPlanRig(t)
	r.readBoth(time.Minute)
	r.staleUplinks()
	p := NewPlanner(r.db, nil, nil)
	if p.Period() != PlanInterval {
		t.Fatalf("period before the first run = %v, want %v", p.Period(), PlanInterval)
	}
	for i := 1; i <= PlanMaxRetries; i++ {
		if err := p.Refresh(r.now); err != nil {
			t.Fatal(err)
		}
		if p.Period() != PlanRetry {
			t.Fatalf("after run %d with stale uplinks the next is %v away, want %v", i, p.Period(), PlanRetry)
		}
	}
	if got := r.plan()["198.51.100.0/30"]; got != "internal/rb" {
		t.Fatalf("the WAN prefix with stale uplinks = %q, want internal (nothing says it is the egress)", got)
	}
	if err := p.Refresh(r.now); err != nil {
		t.Fatal(err)
	}
	if p.Period() != PlanInterval {
		t.Fatalf("after %d repeats the next run is %v away, want back to %v", PlanMaxRetries, p.Period(), PlanInterval)
	}
	// The next quarter-hour finds them still stale: repeats again; then the
	// topology reads refresh them.
	if err := p.Refresh(r.now); err != nil {
		t.Fatal(err)
	}
	if p.Period() != PlanRetry {
		t.Fatalf("a new round with stale uplinks: next run %v away, want %v", p.Period(), PlanRetry)
	}
	if err := queries.ReplaceDeviceUplinks(r.db, "rb", []queries.DeviceUplink{
		{DeviceID: "rb", Kind: "default-route", Interface: "ether1", IfaceType: "ether", GatewayIP: "198.51.100.1"}}); err != nil {
		t.Fatal(err)
	}
	if err := p.Refresh(r.now); err != nil {
		t.Fatal(err)
	}
	if p.Period() != PlanInterval || r.plan()["198.51.100.0/30"] != "transit/rb" {
		t.Fatalf("with current uplinks: next run %v away, WAN %q; want %v and transit", p.Period(), r.plan()["198.51.100.0/30"], PlanInterval)
	}
}

// After a start no addresses may be stored yet — the first reads are under
// way: the plan is looked at again a minute later, a few times, and then
// only every quarter of an hour (an instance no addresses ever reach). Once
// a plan was built, a build without addresses waits for the next slot.
func TestPlannerLooksAgainSoonAfterAStartWithoutAddresses(t *testing.T) {
	r := newPlanRig(t)
	p := NewPlanner(r.db, nil, nil)
	for i := 1; i <= PlanMaxRetries; i++ {
		if err := p.Refresh(r.now); err != nil {
			t.Fatal(err)
		}
		if p.Period() != PlanRetry {
			t.Fatalf("run %d without stored addresses: next %v away, want %v", i, p.Period(), PlanRetry)
		}
	}
	if err := p.Refresh(r.now); err != nil {
		t.Fatal(err)
	}
	if p.Period() != PlanInterval {
		t.Fatalf("after %d looks without addresses: next %v away, want %v", PlanMaxRetries, p.Period(), PlanInterval)
	}
	if err := p.Refresh(r.now); err != nil || p.Period() != PlanInterval {
		t.Fatalf("a later run without addresses: next %v away (err %v), want it to stay at %v", p.Period(), err, PlanInterval)
	}
	if len(r.plan()) != 0 {
		t.Fatalf("a plan from no addresses: %v", r.plan())
	}

	// The first reads arrive: the plan is built, and from then on a run that
	// finds nothing current waits.
	fresh := NewPlanner(r.db, nil, nil)
	if err := fresh.Refresh(r.now); err != nil || fresh.Period() != PlanRetry {
		t.Fatalf("a new start without addresses: next %v away (err %v)", fresh.Period(), err)
	}
	r.readBoth(time.Minute)
	if err := fresh.Refresh(r.now); err != nil || fresh.Period() != PlanInterval {
		t.Fatalf("with the first reads stored: next %v away (err %v), want %v", fresh.Period(), err, PlanInterval)
	}
	r.wantPlan("the first reads", bothDevicesPlan)
	if err := fresh.Refresh(r.now.Add(3 * time.Hour)); err != nil || fresh.Period() != PlanInterval {
		t.Fatalf("addresses aged, a plan already built: next %v away (err %v), want %v", fresh.Period(), err, PlanInterval)
	}
	r.wantPlan("addresses aged: the previous plan", bothDevicesPlan)
}
