package poller

import (
	"context"
	"database/sql"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/icmpprobe"
	"github.com/mikrotik-nms/backend/internal/pingstats"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/routeros/routerostest"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// fakeHostProber is the host's prober for the connectivity tests: ping and
// trace answer, every call is recorded, and how many ran at once is kept.
type fakeHostProber struct {
	ping  func(ctx context.Context, req icmpprobe.PingRequest) (icmpprobe.PingResult, error)
	trace func(req icmpprobe.TraceRequest) (icmpprobe.TraceResult, error)

	mu             sync.Mutex
	pings          []icmpprobe.PingRequest
	traces         []icmpprobe.TraceRequest
	inFlight, peak atomic.Int32
}

func (f *fakeHostProber) Check(_ context.Context, target string) (netip.Addr, error) {
	return netip.ParseAddr(target)
}

func (f *fakeHostProber) Ping(ctx context.Context, req icmpprobe.PingRequest) (icmpprobe.PingResult, error) {
	n := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	f.mu.Lock()
	f.pings = append(f.pings, req)
	f.mu.Unlock()
	if f.ping != nil {
		return f.ping(ctx, req)
	}
	return icmpprobe.PingResult{Result: pingstats.Summarize(req.Count, []float64{1, 2, 3, 4, 5}[:req.Count])}, nil
}

func (f *fakeHostProber) Traceroute(_ context.Context, req icmpprobe.TraceRequest) (icmpprobe.TraceResult, error) {
	f.mu.Lock()
	f.traces = append(f.traces, req)
	f.mu.Unlock()
	if f.trace != nil {
		return f.trace(req)
	}
	return icmpprobe.TraceResult{Hops: []icmpprobe.Hop{icmpprobe.HopOf(1, req.Target, 1, []float64{0.5}, "")}}, nil
}

func (f *fakeHostProber) State() icmpprobe.State { return icmpprobe.State{Status: icmpprobe.StatusOK} }

func (f *fakeHostProber) calls() ([]icmpprobe.PingRequest, []icmpprobe.TraceRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]icmpprobe.PingRequest(nil), f.pings...), append([]icmpprobe.TraceRequest(nil), f.traces...)
}

func samplesOf(t *testing.T, db *sql.DB, target string) []queries.PingSample {
	t.Helper()
	s, err := queries.GetPingSamples(db, target, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustTarget(t *testing.T, db *sql.DB, target queries.PingTarget) {
	t.Helper()
	target.Enabled = true
	if err := queries.CreatePingTarget(db, &target); err != nil {
		t.Fatal(err)
	}
}

// connectivityFixture: a router whose pooled session is a routerostest fake
// (it answers /ping), a weak switch, and a connectivity poller with a fake
// host prober.
func connectivityFixture(t *testing.T) (db *sql.DB, cp *ConnectivityPoller, host *fakeHostProber, router, sw *routerostest.Device) {
	t.Helper()
	db = pollerTestDB(t)
	pool := routeros.NewPool()
	t.Cleanup(pool.CloseAll)
	router, sw = routerostest.NewDevice(t), routerostest.NewDevice(t)
	router.SetReply("/ping", map[string]string{"seq": "0", "time": "7ms", "sent": "1", "received": "1", "packet-loss": "0",
		"min-rtt": "7ms", "avg-rtt": "7ms", "max-rtt": "7ms"})
	mustCreateDevice(t, db, &queries.Device{ID: "rtr", Identity: "rtr", Address: "192.0.2.1"})
	mustCreateDevice(t, db, &queries.Device{ID: "sw", Identity: "sw", Address: "192.0.2.2"})
	setClass(t, db, "rtr", devclass.C3)
	setClass(t, db, "sw", devclass.C1)
	router.Dial(t, pool, "rtr")
	sw.Dial(t, pool, "sw")
	host = &fakeHostProber{}
	cp = NewConnectivityPoller(db, pool, ws.NewHub(), time.Minute)
	cp.UseHostProber(host)
	return db, cp, host, router, sw
}

// A plain internet target and a client watch ping from the host: the
// prober is asked with the target's address (the watch's from the client
// cache) and the setting's count, the samples say "host" with no device —
// and the device they are stored with (a weak switch, as on deploy) is sent
// nothing. A target with a source interface still pings from its device.
func TestHostSourcedTargetsPingFromTheHost(t *testing.T) {
	db, cp, host, router, sw := connectivityFixture(t)
	if err := queries.SetSetting(db, "connectivity_ping_count", "3"); err != nil {
		t.Fatal(err)
	}
	if err := queries.UpsertMACLookup(db, &queries.MACLookup{MACAddress: "02:00:5E:10:00:01", IPAddress: "192.0.2.101", Source: "arp", DeviceID: "sw"}); err != nil {
		t.Fatal(err)
	}
	mustTarget(t, db, queries.PingTarget{ID: "internet", Kind: "internet", Address: "198.51.100.53", DeviceID: "sw"})
	mustTarget(t, db, queries.PingTarget{ID: "watch", Kind: "client", MACAddress: "02:00:5E:10:00:01"})
	mustTarget(t, db, queries.PingTarget{ID: "isp", Kind: "internet", Address: "203.0.113.53", DeviceID: "rtr", SrcInterface: "ether1"})

	cp.poll(context.Background())

	pings, _ := host.calls()
	asked := map[string]int{}
	for _, p := range pings {
		asked[p.Target] = p.Count
	}
	if len(pings) != 2 || asked["198.51.100.53"] != 3 || asked["192.0.2.101"] != 3 {
		t.Errorf("the host prober was asked %+v, want the internet target and the watch's cached address, 3 each", pings)
	}
	for _, id := range []string{"internet", "watch"} {
		s := samplesOf(t, db, id)
		if len(s) != 1 || s[0].ProbeFrom != queries.ProbeFromHost || s[0].DeviceID != "" || s[0].Error != "" || s[0].Sent != 3 || s[0].Received != 3 {
			t.Errorf("%s: samples %+v, want one answered host sample without a device", id, s)
		}
	}
	if cmds := sw.Commands(); len(cmds) != 0 {
		t.Errorf("the switch the internet target is stored with was sent %v", cmds)
	}
	s := samplesOf(t, db, "isp")
	if len(s) != 1 || s[0].ProbeFrom != queries.ProbeFromDevice || s[0].DeviceID != "rtr" || s[0].Received != 1 {
		t.Errorf("isp: samples %+v, want one from the router", s)
	}
	args := router.Args()
	if cmds := router.Commands(); len(cmds) != 1 || cmds[0] != "/ping" || !strings.Contains(strings.Join(args[0], " "), "=interface=ether1") {
		t.Errorf("the router was sent %v %v, want one /ping with its source interface", cmds, args)
	}
}

// A host-sourced watch whose client has no known address records why, and
// nothing is pinged; its signal still comes from the wifi tracker.
func TestHostSourcedWatchWithoutAnAddressAndItsSignal(t *testing.T) {
	db, cp, host, _, _ := connectivityFixture(t)
	const mac = "02:00:5E:10:00:02"
	mustTarget(t, db, queries.PingTarget{ID: "watch", Kind: "client", MACAddress: mac})
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	cp.UseWifiReadings(staticReadings{mac: {AP: "ap1", SSID: "lab", Signal: "-61", At: at}})

	cp.poll(context.Background())

	s := samplesOf(t, db, "watch")
	if len(s) != 1 || s[0].Error != "client not seen in ARP/DHCP (no mac_lookup entry)" || s[0].ProbeFrom != queries.ProbeFromHost || s[0].DeviceID != "" {
		t.Errorf("samples %+v, want one error sample from the host", s)
	}
	if pings, _ := host.calls(); len(pings) != 0 {
		t.Errorf("the prober was asked %+v for a client without an address", pings)
	}
	sig, err := queries.GetClientSignalSamples(db, mac, at.Add(-time.Minute), time.Now().Add(time.Minute), 10)
	if err != nil || len(sig) != 1 || sig[0].SignalDBm == nil || *sig[0].SignalDBm != -61 {
		t.Errorf("signal samples %+v (%v), want the wifi tracker's reading: a host-sourced watch keeps its signal", sig, err)
	}
}

type staticReadings map[string]WifiReading

func (r staticReadings) Reading(mac string) (WifiReading, bool) {
	x, ok := r[mac]
	return x, ok
}

// A host that may not ping records that — with the fix — and the target's
// stored device is never used instead; one outside the probe allow-list
// says so too.
func TestHostRefusalsAreErrorSamplesNotFallbacks(t *testing.T) {
	db, cp, host, router, _ := connectivityFixture(t)
	mustTarget(t, db, queries.PingTarget{ID: "np", Kind: "internet", Address: "198.51.100.1", DeviceID: "rtr"})
	mustTarget(t, db, queries.PingTarget{ID: "out", Kind: "internet", Address: "203.0.113.1", DeviceID: "rtr"})
	host.ping = func(_ context.Context, req icmpprobe.PingRequest) (icmpprobe.PingResult, error) {
		if req.Target == "203.0.113.1" {
			return icmpprobe.PingResult{}, &icmpprobe.TargetNotAllowedError{Target: req.Target, Addr: netip.MustParseAddr(req.Target),
				Allowed: []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}}
		}
		return icmpprobe.PingResult{}, &icmpprobe.NotPermittedError{Errno: syscall.EACCES, GID: 998, Range: "65534 65534"}
	}

	cp.poll(context.Background())

	np := samplesOf(t, db, "np")
	if len(np) != 1 || !strings.Contains(np[0].Error, "net.ipv4.ping_group_range") || !strings.Contains(np[0].Error, `"998 998"`) ||
		np[0].Sent != 0 || np[0].ProbeFrom != queries.ProbeFromHost {
		t.Errorf("not permitted: samples %+v, want an error sample naming the fix", np)
	}
	out := samplesOf(t, db, "out")
	if len(out) != 1 || !strings.Contains(out[0].Error, "MIKROTIK_NMS_PROBE_CIDRS") || out[0].Sent != 0 {
		t.Errorf("outside the allow-list: samples %+v, want an error sample naming the variable", out)
	}
	if cmds := router.Commands(); len(cmds) != 0 {
		t.Errorf("the stored device was sent %v: a host target never falls back to it", cmds)
	}
}

// A lossy host-sourced internet target gets a traceroute from the host —
// its own vantage point — with the device path's cooldown.
func TestLossyHostTargetGetsAHostTraceroute(t *testing.T) {
	db, cp, host, router, _ := connectivityFixture(t)
	mustTarget(t, db, queries.PingTarget{ID: "lossy", Kind: "internet", Address: "198.51.100.9", DeviceID: "rtr"})
	host.ping = func(_ context.Context, req icmpprobe.PingRequest) (icmpprobe.PingResult, error) {
		return icmpprobe.PingResult{Result: pingstats.Summarize(5, []float64{3, 4})}, nil // 60 % loss
	}
	if err := queries.SetSetting(db, "traceroute_loss_threshold", "50"); err != nil {
		t.Fatal(err)
	}

	cp.poll(context.Background())
	var runs []queries.TracerouteRun
	deadline := time.Now().Add(5 * time.Second)
	for len(runs) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no traceroute was stored for a lossy host target")
		}
		time.Sleep(5 * time.Millisecond)
		var err error
		if runs, err = queries.GetTracerouteRuns(db, "lossy", 10); err != nil {
			t.Fatal(err)
		}
	}
	r := runs[0]
	if r.ProbeFrom != queries.ProbeFromHost || r.DeviceID != "" || r.Error != "" || len(r.Hops) != 1 || r.Hops[0].Address != "198.51.100.9" {
		t.Errorf("run = %+v, want the host's hop table", r)
	}

	// Lossy again within the cooldown: no second run.
	cp.poll(context.Background())
	time.Sleep(50 * time.Millisecond)
	if _, traces := host.calls(); len(traces) != 1 {
		t.Errorf("%d host traceroutes, want 1: the cooldown applies to host targets too", len(traces))
	}
	if cmds := router.Commands(); len(cmds) != 0 {
		t.Errorf("the stored device was sent %v", cmds)
	}
}

// The host's targets of a cycle are pinged at most hostConcurrency at a
// time, beside the devices'; a cancelled cycle stores nothing for what it
// did not finish.
func TestHostConcurrencyAndCancellation(t *testing.T) {
	db, cp, host, _, _ := connectivityFixture(t)
	for i := range 8 {
		mustTarget(t, db, queries.PingTarget{ID: "t" + string(rune('0'+i)), Kind: "internet", Address: "198.51.100." + string(rune('1'+i))})
	}
	host.ping = func(ctx context.Context, req icmpprobe.PingRequest) (icmpprobe.PingResult, error) {
		select {
		case <-time.After(20 * time.Millisecond):
		case <-ctx.Done():
			return icmpprobe.PingResult{}, ctx.Err()
		}
		return icmpprobe.PingResult{Result: pingstats.Summarize(1, []float64{1})}, nil
	}
	cp.poll(context.Background())
	if peak := host.peak.Load(); peak > hostConcurrency || peak < 2 {
		t.Errorf("%d host bursts at once, want 2..%d", peak, hostConcurrency)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ping_samples WHERE probe_from = 'host'`).Scan(&n); err != nil || n != 8 {
		t.Errorf("%d host samples (%v), want 8", n, err)
	}

	// Cancelled while the bursts wait: no sample is stored for them.
	ctx, cancel := context.WithCancel(context.Background())
	host.ping = func(ctx context.Context, req icmpprobe.PingRequest) (icmpprobe.PingResult, error) {
		cancel()
		<-ctx.Done()
		return icmpprobe.PingResult{}, ctx.Err()
	}
	cp.poll(ctx)
	if err := db.QueryRow(`SELECT COUNT(*) FROM ping_samples`).Scan(&n); err != nil || n != 8 {
		t.Errorf("%d samples after a cancelled cycle (%v), want still 8", n, err)
	}
}

// A paused device is not used by a host-sourced target, which therefore
// keeps its samples; the device-sourced one on it is skipped.
func TestHostTargetOfAPausedDeviceStillPings(t *testing.T) {
	db, cp, host, router, _ := connectivityFixture(t)
	if err := queries.PauseDevicePolling(db, "rtr", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	mustTarget(t, db, queries.PingTarget{ID: "host", Kind: "internet", Address: "198.51.100.1", DeviceID: "rtr"})
	mustTarget(t, db, queries.PingTarget{ID: "dev", Kind: "internet", Address: "198.51.100.2", DeviceID: "rtr", ProbeFrom: queries.ProbeFromDevice})

	cp.poll(context.Background())

	if s := samplesOf(t, db, "host"); len(s) != 1 || s[0].Error != "" {
		t.Errorf("host-sourced target of a paused device: %+v, want its sample", s)
	}
	if s := samplesOf(t, db, "dev"); len(s) != 0 {
		t.Errorf("device-sourced target of a paused device: %+v, want no sample", s)
	}
	if pings, _ := host.calls(); len(pings) != 1 || len(router.Commands()) != 0 {
		t.Errorf("host bursts %v, device commands %v", pings, router.Commands())
	}
}

// Without a prober wired, a host-sourced target says so; no device is used.
func TestHostTargetWithoutAProber(t *testing.T) {
	db, cp, _, router, _ := connectivityFixture(t)
	cp.UseHostProber(nil)
	mustTarget(t, db, queries.PingTarget{ID: "host", Kind: "internet", Address: "198.51.100.1", DeviceID: "rtr"})
	cp.poll(context.Background())
	if s := samplesOf(t, db, "host"); len(s) != 1 || s[0].Error != ErrNoHostProber.Error() {
		t.Errorf("samples %+v, want %q", s, ErrNoHostProber)
	}
	if cmds := router.Commands(); len(cmds) != 0 {
		t.Errorf("the device was sent %v", cmds)
	}
}
