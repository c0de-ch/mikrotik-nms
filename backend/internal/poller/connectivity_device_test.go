package poller

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/icmpprobe"
	"github.com/mikrotik-nms/backend/internal/pingstats"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/routeros/routerostest"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// newConnectivityOn is the loop as the manager builds it, on db, pool and
// hub: its seams the monolith's, judging presence and pause on the wall
// clock with the fleet-wide cadence, its interval a minute.
func newConnectivityOn(db *sql.DB, pool *routeros.Pool, hub *ws.Hub) *ConnectivityPoller {
	return NewConnectivityPoller(monolithSeams(db, pool, hub, newFleetCadence(db), time.Now), time.Minute,
		closePooledSession(pool), nil)
}

// connRig is a connectivity loop on a database, a pool and a hub, with a
// fake host prober and what the loop published on connectivity.sample and
// connectivity.traceroute.
type connRig struct {
	db   *sql.DB
	pool *routeros.Pool
	cp   *ConnectivityPoller
	host *fakeHostProber

	mu        sync.Mutex
	published []queries.PingSample
	traced    []queries.TracerouteRun
}

func newConnRig(t *testing.T) *connRig {
	t.Helper()
	routeros.SetDialPolicy(nil)
	r := &connRig{db: pollerTestDB(t), pool: routeros.NewPool(), host: &fakeHostProber{}}
	t.Cleanup(r.pool.CloseAll)
	hub := ws.NewHub()
	t.Cleanup(hub.Listen("connectivity.sample", func(data any) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.published = append(r.published, *data.(*queries.PingSample))
	}))
	t.Cleanup(hub.Listen("connectivity.traceroute", func(data any) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.traced = append(r.traced, *data.(*queries.TracerouteRun))
	}))
	r.cp = newConnectivityOn(r.db, r.pool, hub)
	r.cp.UseHostProber(r.host)
	return r
}

func (r *connRig) poll() { r.cp.poll(context.Background()) }

// device adds a device at a documentation address whose pooled session is
// the fake (no dial reads its row on that path).
func (r *connRig) device(t *testing.T, id, address string, class devclass.Class) *routerostest.Device {
	t.Helper()
	fake := routerostest.NewDevice(t)
	mustCreateDevice(t, r.db, &queries.Device{ID: id, Identity: id, Address: address})
	setClass(t, r.db, id, class)
	fake.Dial(t, r.pool, id)
	return fake
}

func (r *connRig) target(t *testing.T, target queries.PingTarget) {
	t.Helper()
	mustTarget(t, r.db, target)
}

// samples are the stored samples of target, oldest first.
func (r *connRig) samples(t *testing.T, target string) []queries.PingSample {
	t.Helper()
	got := samplesOf(t, r.db, target)
	slices.Reverse(got)
	return got
}

func (r *connRig) publishedSamples() []queries.PingSample {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]queries.PingSample(nil), r.published...)
}

func (r *connRig) publishedTraces() []queries.TracerouteRun {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]queries.TracerouteRun(nil), r.traced...)
}

// waitTraces waits for target to have n stored traceroutes (they run on a
// goroutine of their own) and returns them, newest first.
func (r *connRig) waitTraces(t *testing.T, target string, n int) []queries.TracerouteRun {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		runs, err := queries.GetTracerouteRuns(r.db, target, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) >= n && len(r.publishedTraces()) >= n {
			return runs
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d traceroute(s) of %s stored, %d published; want %d", len(runs), target, len(r.publishedTraces()), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// answeredPings is a device's /ping reply for a burst of three, all answered.
func answeredPings() []map[string]string {
	return []map[string]string{
		{"seq": "0", "time": "7ms", "sent": "1", "received": "1", "packet-loss": "0"},
		{"seq": "1", "time": "9ms", "sent": "2", "received": "2", "packet-loss": "0"},
		{"seq": "2", "time": "8ms", "sent": "3", "received": "3", "packet-loss": "0",
			"min-rtt": "7ms", "avg-rtt": "8ms", "max-rtt": "9ms"},
	}
}

func ms(v float64) *float64 { return &v }

func sameMs(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// samePingSample compares two samples field by field, the time to the
// second (the driver keeps it to the nanosecond; JSON would not).
func samePingSample(a, b queries.PingSample) bool {
	return a.ID == b.ID && a.TargetID == b.TargetID && a.DeviceID == b.DeviceID && a.Address == b.Address &&
		a.Sent == b.Sent && a.Received == b.Received && a.LossPct == b.LossPct &&
		sameMs(a.RTTMinMs, b.RTTMinMs) && sameMs(a.RTTAvgMs, b.RTTAvgMs) && sameMs(a.RTTMaxMs, b.RTTMaxMs) &&
		sameMs(a.JitterMs, b.JitterMs) && a.Error == b.Error && a.ProbeFrom == b.ProbeFrom &&
		a.RecordedAt.Truncate(time.Second).Equal(b.RecordedAt.Truncate(time.Second)) &&
		(a.AwaySince == nil) == (b.AwaySince == nil)
}

// A target set to ping from a device runs /ping on the device's pooled
// session — the address, the setting's count, 0.2 s apart, from its source
// address and interface — and stores the device's statistics; browsers get
// the stored sample, id included.
func TestDeviceProbePingsOnThePooledSession(t *testing.T) {
	r := newConnRig(t)
	rtr := r.device(t, "rtr", "192.0.2.1", devclass.C3)
	rtr.SetReply("/ping", answeredPings()...)
	if err := queries.SetSetting(r.db, "connectivity_ping_count", "3"); err != nil {
		t.Fatal(err)
	}
	r.target(t, queries.PingTarget{ID: "isp", Kind: "internet", Address: "198.51.100.7", DeviceID: "rtr",
		SrcAddress: "192.0.2.77", SrcInterface: "ether1"})

	before := time.Now().UTC().Add(-time.Second)
	r.poll()

	if got := rtr.Commands(); !slices.Equal(got, []string{"/ping"}) {
		t.Fatalf("commands = %q, want one /ping", got)
	}
	want := []string{"=address=198.51.100.7", "=count=3", "=interval=0.2", "=src-address=192.0.2.77", "=interface=ether1"}
	if got := rtr.Args()[0]; !slices.Equal(got, want) {
		t.Fatalf("words = %q, want %q", got, want)
	}
	if rtr.Logins() != 1 {
		t.Fatalf("logins = %d, want the pooled session's one", rtr.Logins())
	}
	got := r.samples(t, "isp")
	if len(got) != 1 {
		t.Fatalf("samples = %+v, want one", got)
	}
	s := got[0]
	wantSample := queries.PingSample{ID: s.ID, TargetID: "isp", DeviceID: "rtr", Address: "198.51.100.7", Sent: 3, Received: 3,
		RTTMinMs: ms(7), RTTAvgMs: ms(8), RTTMaxMs: ms(9), JitterMs: ms(1.5), ProbeFrom: queries.ProbeFromDevice,
		RecordedAt: s.RecordedAt}
	if !samePingSample(s, wantSample) {
		t.Fatalf("sample = %+v, want %+v", s, wantSample)
	}
	if s.RecordedAt.Before(before) || s.RecordedAt.After(time.Now().UTC().Add(time.Second)) {
		t.Fatalf("recorded_at = %v, want the time of the burst", s.RecordedAt)
	}
	if p := r.publishedSamples(); len(p) != 1 || !samePingSample(p[0], s) {
		t.Fatalf("published = %+v, want the stored sample %+v", p, s)
	}
}

// A device-sourced probe that cannot run records why, as a sample without
// statistics, and publishes it: no device chosen, the device gone, offline or
// not responding, no session to it, or the device refusing the command.
// Nothing is sent to a device that is not online.
func TestDeviceProbeRecordsWhyItCouldNotRun(t *testing.T) {
	r := newConnRig(t)
	down := r.device(t, "down", "192.0.2.2", devclass.C3)
	if _, err := r.db.Exec(`UPDATE devices SET status = 'offline' WHERE id = 'down'`); err != nil {
		t.Fatal(err)
	}
	quiet := r.device(t, "quiet", "192.0.2.3", devclass.C3)
	if _, err := r.db.Exec(`UPDATE devices SET status = 'unknown' WHERE id = 'quiet'`); err != nil {
		t.Fatal(err)
	}
	mustCreateDevice(t, r.db, &queries.Device{ID: "nos", Identity: "nos", Address: "192.0.2.4"})
	trapping := r.device(t, "trap", "192.0.2.5", devclass.C3)
	trapping.SetTrap("/ping", "invalid value for argument address")
	cases := map[string]struct {
		deviceID, want string
	}{
		"unset":     {"", "no probing device configured"},
		"gone":      {"ghost", "probing device no longer exists"},
		"offline":   {"down", "probing device is offline"},
		"quiet":     {"quiet", "probing device is unknown"},
		"nosession": {"nos", "no API connection to probing device"},
		"refused":   {"trap", "invalid value for argument address"},
	}
	for id, c := range cases {
		r.target(t, queries.PingTarget{ID: id, Kind: "internet", Address: "198.51.100.8", DeviceID: c.deviceID,
			ProbeFrom: queries.ProbeFromDevice})
	}

	r.poll()

	for id, c := range cases {
		got := r.samples(t, id)
		if len(got) != 1 || got[0].DeviceID != c.deviceID || got[0].Address != "198.51.100.8" || got[0].Sent != 0 ||
			got[0].Received != 0 || got[0].RTTAvgMs != nil || got[0].ProbeFrom != queries.ProbeFromDevice ||
			!strings.Contains(got[0].Error, c.want) {
			t.Errorf("%s: samples %+v, want one with error %q", id, got, c.want)
		}
	}
	if p := r.publishedSamples(); len(p) != len(cases) {
		t.Errorf("published %d samples, want %d", len(p), len(cases))
	}
	if got := trapping.Commands(); !slices.Equal(got, []string{"/ping"}) {
		t.Errorf("the refusing device was sent %q, want one /ping", got)
	}
	for name, fake := range map[string]*routerostest.Device{"offline": down, "not responding": quiet} {
		if got := fake.Commands(); len(got) != 0 {
			t.Errorf("the %s device was sent %q", name, got)
		}
	}
}

// A host-sourced sample is stored and published like a device's.
func TestHostProbeIsStoredAndPublished(t *testing.T) {
	r := newConnRig(t)
	r.target(t, queries.PingTarget{ID: "dns", Kind: "internet", Address: "198.51.100.53"})
	r.poll()
	got := r.samples(t, "dns")
	if len(got) != 1 || got[0].ProbeFrom != queries.ProbeFromHost || got[0].DeviceID != "" || got[0].Sent != 5 ||
		got[0].Received != 5 || got[0].Error != "" {
		t.Fatalf("samples = %+v, want one answered host sample", got)
	}
	if p := r.publishedSamples(); len(p) != 1 || !samePingSample(p[0], got[0]) {
		t.Fatalf("published = %+v, want the stored sample %+v", p, got[0])
	}
}

// A watch set to ping from a device pings its client's cached address from
// the device the resolution picks — a strong device on the client's network
// before the weak one that reported it — and caches the address in the
// target for the UI; the next pass follows a new address.
func TestWatchFromADeviceGoesToTheResolvedDevice(t *testing.T) {
	r := newConnRig(t)
	rtr := r.device(t, "rtr", "192.0.2.1", devclass.C3)
	rtr.SetReply("/ping", answeredPings()...)
	sw := r.device(t, "sw", "198.51.100.2", devclass.C1)
	const mac = "02:00:5E:10:00:0A"
	if err := queries.UpsertMACLookup(r.db, &queries.MACLookup{MACAddress: mac, IPAddress: "192.0.2.101", Source: "arp", DeviceID: "sw"}, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	r.target(t, queries.PingTarget{ID: "watch", Kind: "client", MACAddress: mac, ProbeFrom: queries.ProbeFromDevice})

	r.poll()

	if got := rtr.Args(); len(got) != 1 || got[0][0] != "=address=192.0.2.101" {
		t.Fatalf("the router was sent %q, want one /ping of the client", got)
	}
	if got := sw.Commands(); len(got) != 0 {
		t.Fatalf("the weak switch was sent %q", got)
	}
	got := r.samples(t, "watch")
	if len(got) != 1 || got[0].DeviceID != "rtr" || got[0].Address != "192.0.2.101" || got[0].Received != 3 ||
		got[0].ProbeFrom != queries.ProbeFromDevice {
		t.Fatalf("samples = %+v, want one from the router", got)
	}
	if tgt, err := queries.GetPingTarget(r.db, "watch"); err != nil || tgt.Address != "192.0.2.101" {
		t.Fatalf("target = %+v (%v), want the address cached", tgt, err)
	}

	if err := queries.UpsertMACLookup(r.db, &queries.MACLookup{MACAddress: mac, IPAddress: "192.0.2.102", Source: "arp", DeviceID: "sw"}, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	r.poll()
	if got := rtr.Args(); len(got) != 2 || got[1][0] != "=address=192.0.2.102" {
		t.Fatalf("the router was sent %q, want the new address pinged", got)
	}
	if tgt, err := queries.GetPingTarget(r.db, "watch"); err != nil || tgt.Address != "192.0.2.102" {
		t.Fatalf("target = %+v (%v), want the new address cached", tgt, err)
	}
}

// A device-sourced watch with nothing to ping records why: a client the
// cache does not know, one without an address, no device online to ping
// from.
func TestWatchFromADeviceWithoutAProbe(t *testing.T) {
	for name, c := range map[string]struct {
		lookup  *queries.MACLookup
		offline bool
		address string
		want    string
	}{
		"unknown client":   {want: "client not seen in ARP/DHCP (no mac_lookup entry)"},
		"no address":       {lookup: &queries.MACLookup{Source: "dhcp"}, want: "no known IP address for client"},
		"no device online": {lookup: &queries.MACLookup{IPAddress: "192.0.2.103", Source: "arp"}, offline: true, address: "192.0.2.103", want: "no online device available to probe from"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newConnRig(t)
			rtr := r.device(t, "rtr", "192.0.2.1", devclass.C3)
			if c.offline {
				if _, err := r.db.Exec(`UPDATE devices SET status = 'offline'`); err != nil {
					t.Fatal(err)
				}
			}
			const mac = "02:00:5E:10:00:0B"
			if c.lookup != nil {
				l := *c.lookup
				l.MACAddress = mac
				if err := queries.UpsertMACLookup(r.db, &l, queries.Stamp{}); err != nil {
					t.Fatal(err)
				}
			}
			r.target(t, queries.PingTarget{ID: "watch", Kind: "client", MACAddress: mac, ProbeFrom: queries.ProbeFromDevice})
			r.poll()
			got := r.samples(t, "watch")
			if len(got) != 1 || got[0].Error != c.want || got[0].DeviceID != "" || got[0].Address != c.address ||
				got[0].Sent != 0 || got[0].ProbeFrom != queries.ProbeFromDevice {
				t.Fatalf("samples = %+v, want one with error %q and address %q", got, c.want, c.address)
			}
			if p := r.publishedSamples(); len(p) != 1 {
				t.Fatalf("published = %+v, want the sample", p)
			}
			if got := rtr.Commands(); len(got) != 0 {
				t.Fatalf("the router was sent %q", got)
			}
		})
	}
}

// A watch whose chosen device is paused is skipped without a sample — its
// address is still resolved and cached.
func TestWatchOfAPausedDeviceIsSkippedButResolved(t *testing.T) {
	r := newConnRig(t)
	rtr := r.device(t, "rtr", "192.0.2.1", devclass.C3)
	if err := queries.PauseDevicePolling(r.db, "rtr", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	const mac = "02:00:5E:10:00:0C"
	if err := queries.UpsertMACLookup(r.db, &queries.MACLookup{MACAddress: mac, IPAddress: "192.0.2.104", Source: "arp"}, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	r.target(t, queries.PingTarget{ID: "watch", Kind: "client", MACAddress: mac, DeviceID: "rtr", ProbeFrom: queries.ProbeFromDevice})
	r.poll()
	if got := r.samples(t, "watch"); len(got) != 0 || len(r.publishedSamples()) != 0 || len(rtr.Commands()) != 0 {
		t.Fatalf("paused: samples %+v, published %+v, commands %q", got, r.publishedSamples(), rtr.Commands())
	}
	if tgt, err := queries.GetPingTarget(r.db, "watch"); err != nil || tgt.Address != "192.0.2.104" {
		t.Fatalf("target = %+v (%v), want the address cached", tgt, err)
	}
}

// lossyPings is a device's /ping reply for a burst of five, two answered.
func lossyPings() []map[string]string {
	return []map[string]string{
		{"seq": "0", "time": "7ms", "sent": "1", "received": "1", "packet-loss": "0"},
		{"seq": "1", "status": "timeout", "sent": "2", "received": "1", "packet-loss": "50"},
		{"seq": "2", "status": "timeout", "sent": "3", "received": "1", "packet-loss": "66"},
		{"seq": "3", "time": "9ms", "sent": "4", "received": "2", "packet-loss": "50"},
		{"seq": "4", "status": "timeout", "sent": "5", "received": "2", "packet-loss": "60",
			"min-rtt": "7ms", "avg-rtt": "8ms", "max-rtt": "9ms"},
	}
}

// tracedPath is a device's /tool/traceroute reply: a first pass and the
// final one, whose second hop never answered.
func tracedPath() []map[string]string {
	return []map[string]string{
		{".section": "0", "address": "192.0.2.254", "loss": "0%", "sent": "1", "last": "1.5ms", "avg": "1.5", "best": "1.5", "worst": "1.5"},
		{".section": "1", "address": "192.0.2.254", "loss": "0%", "sent": "1", "last": "1.2ms", "avg": "1.2", "best": "1.2", "worst": "1.2"},
		{".section": "1", "address": "", "loss": "100%", "sent": "1", "status": "timeout"},
	}
}

// A device-sourced internet target that loses at least
// traceroute_loss_threshold gets a traceroute from its device, on a session
// of its own — the target's address and source, one probe per hop, at most
// 20 hops — stored with the final pass's hop table and published; within the
// cooldown a second lossy pass traces nothing. A watch is never traced.
func TestLossyDeviceTargetIsTracedOnASessionOfItsOwn(t *testing.T) {
	r := newConnRig(t)
	fake := routerostest.NewDevice(t)
	dev := deviceAt("rtr", fake, "")
	mustCreateDevice(t, r.db, &dev)
	setClass(t, r.db, "rtr", devclass.C3)
	fake.Dial(t, r.pool, "rtr")
	fake.SetReply("/ping", lossyPings()...)
	fake.SetReply("/tool/traceroute", tracedPath()...)
	if err := queries.SetSetting(r.db, "traceroute_loss_threshold", "50"); err != nil {
		t.Fatal(err)
	}
	r.target(t, queries.PingTarget{ID: "isp", Kind: "internet", Address: "198.51.100.7", DeviceID: "rtr",
		SrcAddress: "192.0.2.77", SrcInterface: "ether1"})
	const mac = "02:00:5E:10:00:0D"
	if err := queries.UpsertMACLookup(r.db, &queries.MACLookup{MACAddress: mac, IPAddress: "192.0.2.105", Source: "arp"}, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	r.target(t, queries.PingTarget{ID: "watch", Kind: "client", MACAddress: mac, DeviceID: "rtr", ProbeFrom: queries.ProbeFromDevice})

	r.poll()
	runs := r.waitTraces(t, "isp", 1)

	run := runs[0]
	if run.ProbeFrom != queries.ProbeFromDevice || run.DeviceID != "rtr" || run.Address != "198.51.100.7" || run.Error != "" {
		t.Fatalf("run = %+v, want the router's", run)
	}
	wantHops := []edgeproto.TracerouteHop{
		{Hop: 1, Address: "192.0.2.254", Sent: 1, LastMs: ms(1.2), AvgMs: ms(1.2), BestMs: ms(1.2), WorstMs: ms(1.2)},
		{Hop: 2, LossPct: 100, Sent: 1, Status: "timeout"},
	}
	if len(run.Hops) != len(wantHops) {
		t.Fatalf("hops = %+v, want %+v", run.Hops, wantHops)
	}
	for i, h := range run.Hops {
		w := wantHops[i]
		if h.Hop != w.Hop || h.Address != w.Address || h.LossPct != w.LossPct || h.Sent != w.Sent || h.Status != w.Status ||
			!sameMs(h.LastMs, w.LastMs) || !sameMs(h.AvgMs, w.AvgMs) || !sameMs(h.BestMs, w.BestMs) || !sameMs(h.WorstMs, w.WorstMs) {
			t.Fatalf("hop %d = %+v, want %+v", i+1, h, w)
		}
	}
	if fake.Logins() != 2 {
		t.Fatalf("logins = %d, want the pooled session's and the traceroute's own", fake.Logins())
	}
	var traceArgs [][]string
	for i, c := range fake.Commands() {
		if c == "/tool/traceroute" {
			traceArgs = append(traceArgs, fake.Args()[i])
		}
	}
	want := []string{"=address=198.51.100.7", "=count=1", "=max-hops=20", "=src-address=192.0.2.77", "=interface=ether1"}
	if len(traceArgs) != 1 || !slices.Equal(traceArgs[0], want) {
		t.Fatalf("traceroutes sent = %q, want one with %q", traceArgs, want)
	}
	p := r.publishedTraces()
	if len(p) != 1 || p[0].ID != run.ID || p[0].TargetID != "isp" || p[0].DeviceID != "rtr" || len(p[0].Hops) != 2 {
		t.Fatalf("published = %+v, want the stored run %+v", p, run)
	}
	if runs, err := queries.GetTracerouteRuns(r.db, "watch", 10); err != nil || len(runs) != 0 {
		t.Fatalf("the watch was traced: %+v (%v)", runs, err)
	}

	// Lossy again within the cooldown: no second traceroute.
	r.poll()
	time.Sleep(50 * time.Millisecond)
	if runs, err := queries.GetTracerouteRuns(r.db, "isp", 10); err != nil || len(runs) != 1 || fake.Logins() != 2 {
		t.Fatalf("after a second lossy pass: runs %+v (%v), logins %d; want still one run", runs, err, fake.Logins())
	}
}

// An auto-traceroute waits for a run-now of the same target: it is skipped
// while one runs, without starting the cooldown, so the next lossy pass
// traces. A pass that does not lose enough traces nothing.
func TestAutoTracerouteWaitsForARunNow(t *testing.T) {
	r := newConnRig(t)
	r.host.ping = func(_ context.Context, req icmpprobe.PingRequest) (icmpprobe.PingResult, error) {
		return icmpprobe.PingResult{Result: pingstats.Summarize(5, []float64{3, 4})}, nil // 60 % loss
	}
	r.target(t, queries.PingTarget{ID: "dns", Kind: "internet", Address: "198.51.100.53"})

	if err := queries.SetSetting(r.db, "traceroute_loss_threshold", "61"); err != nil {
		t.Fatal(err)
	}
	r.poll()
	if err := queries.SetSetting(r.db, "traceroute_loss_threshold", "50"); err != nil {
		t.Fatal(err)
	}
	if !TryBeginRun("traceroute:dns") {
		t.Fatal("the run guard is taken")
	}
	r.poll()
	EndRun("traceroute:dns")
	time.Sleep(50 * time.Millisecond)
	if _, traces := r.host.calls(); len(traces) != 0 {
		t.Fatalf("%d traceroutes below the threshold or beside a run-now, want none", len(traces))
	}

	r.poll()
	r.waitTraces(t, "dns", 1)
}

// The loop's settings, re-read each pass: connectivity_interval in whole
// seconds up to a day (else the constructed interval), connectivity_ping_count
// clamped to 1..10 (else 5), traceroute_loss_threshold a percentage above 0
// up to 100 (else 0: no traceroutes).
func TestConnectivitySettings(t *testing.T) {
	r := newConnRig(t)
	set := func(key, value string) {
		t.Helper()
		if err := queries.SetSetting(r.db, key, value); err != nil {
			t.Fatal(err)
		}
	}
	for value, want := range map[string]time.Duration{
		"": time.Minute, "soon": time.Minute, " 120 ": 2 * time.Minute, "0": time.Minute, "-5": time.Minute,
		"86400": 24 * time.Hour, "86401": time.Minute,
	} {
		set("connectivity_interval", value)
		if got := r.cp.currentInterval(); got != want {
			t.Errorf("connectivity_interval %q = %v, want %v", value, got, want)
		}
	}
	for value, want := range map[string]int{"": 5, "many": 5, " 3 ": 3, "0": 1, "-2": 1, "10": 10, "11": 10} {
		set("connectivity_ping_count", value)
		if got := r.cp.pingCount(); got != want {
			t.Errorf("connectivity_ping_count %q = %d, want %d", value, got, want)
		}
	}
	for value, want := range map[string]float64{"": 0, "lots": 0, "0": 0, "-1": 0, "101": 0, " 50 ": 50, "100": 100, "0.5": 0.5} {
		set("traceroute_loss_threshold", value)
		if got := r.cp.tracerouteLossThreshold(); got != want {
			t.Errorf("traceroute_loss_threshold %q = %v, want %v", value, got, want)
		}
	}
}
