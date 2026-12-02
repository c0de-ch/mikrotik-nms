package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/icmpprobe"
	"github.com/mikrotik-nms/backend/internal/pingstats"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/routeros/routerostest"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// apiHostProber is the NMS host's prober for the API tests.
type apiHostProber struct {
	checkErr error
	pingErr  error
	silent   bool // pings are sent, nothing answers
	state    icmpprobe.State

	mu     sync.Mutex
	pings  []icmpprobe.PingRequest
	traces []icmpprobe.TraceRequest
}

func (p *apiHostProber) Check(_ context.Context, target string) (netip.Addr, error) {
	if p.checkErr != nil {
		return netip.Addr{}, p.checkErr
	}
	return netip.ParseAddr(target)
}

func (p *apiHostProber) Ping(ctx context.Context, req icmpprobe.PingRequest) (icmpprobe.PingResult, error) {
	p.mu.Lock()
	p.pings = append(p.pings, req)
	p.mu.Unlock()
	if _, err := p.Check(ctx, req.Target); err != nil {
		return icmpprobe.PingResult{}, err
	}
	if p.pingErr != nil {
		return icmpprobe.PingResult{}, p.pingErr
	}
	if p.silent {
		return icmpprobe.PingResult{Result: pingstats.Summarize(req.Count, nil)}, nil
	}
	return icmpprobe.PingResult{Result: pingstats.Summarize(req.Count, []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}[:req.Count])}, nil
}

func (p *apiHostProber) Traceroute(_ context.Context, req icmpprobe.TraceRequest) (icmpprobe.TraceResult, error) {
	p.mu.Lock()
	p.traces = append(p.traces, req)
	p.mu.Unlock()
	return icmpprobe.TraceResult{Hops: []icmpprobe.Hop{
		icmpprobe.HopOf(1, "192.0.2.1", 1, []float64{0.4}, ""),
		icmpprobe.HopOf(2, req.Target, 1, []float64{9.5}, ""),
	}}, nil
}

func (p *apiHostProber) State() icmpprobe.State { return p.state }

type targetResp struct {
	ID                 string `json:"id"`
	DeviceID           string `json:"device_id"`
	DeviceName         string `json:"device_name"`
	ProbeFrom          string `json:"probe_from"`
	EffectiveProbeFrom string `json:"effective_probe_from"`
	ProbeFromReason    string `json:"probe_from_reason"`
	SrcInterface       string `json:"src_interface"`
	Error              string `json:"error"`
}

func decodeTarget(t *testing.T, body []byte) targetResp {
	t.Helper()
	var r targetResp
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return r
}

// Creating a target: the host by default, a device when a source is set or
// chosen — and then the C3 rule — and a source never with the host.
func TestCreateTargetProbeFrom(t *testing.T) {
	_, h := probeSourceFixture(t)
	for _, c := range []struct {
		name, body string
		code       int
		from       string
		device     string
		errHas     string
	}{
		{"internet without a device: the host", `{"kind":"internet","address":"198.51.100.1"}`, http.StatusCreated, "host", "", ""},
		{"internet naming the router: still the host, the device kept",
			`{"kind":"internet","address":"198.51.100.2","device_id":"router"}`, http.StatusCreated, "host", "router", ""},
		{"internet from the router", `{"kind":"internet","address":"198.51.100.3","device_id":"router","probe_from":"device"}`,
			http.StatusCreated, "device", "router", ""},
		{"from a device, none named", `{"kind":"internet","address":"198.51.100.4","probe_from":"device"}`,
			http.StatusBadRequest, "", "", "device_id is required"},
		{"a source interface: a device", `{"kind":"internet","address":"198.51.100.5","device_id":"router","src_interface":"vlan88"}`,
			http.StatusCreated, "device", "router", ""},
		{"a source and the host", `{"kind":"internet","address":"198.51.100.6","device_id":"router","src_address":"192.0.2.10","probe_from":"host"}`,
			http.StatusUnprocessableEntity, "", "", "cannot send from a VLAN"},
		{"a bad value", `{"kind":"internet","address":"198.51.100.7","probe_from":"edge"}`, http.StatusBadRequest, "", "", `probe_from must be "host" or "device"`},
		{"a weak device named: refused as before", `{"kind":"internet","address":"198.51.100.8","device_id":"weak"}`,
			http.StatusUnprocessableEntity, "", "", "weak"},
		{"a watch: the host", `{"kind":"client","mac_address":"02:00:5E:10:00:01"}`, http.StatusCreated, "host", "", ""},
		{"a watch from a weak device", `{"kind":"client","mac_address":"02:00:5E:10:00:02","device_id":"weak","probe_from":"device"}`,
			http.StatusUnprocessableEntity, "", "", "weak"},
		{"a watch following its client from a device", `{"kind":"client","mac_address":"02:00:5E:10:00:03","probe_from":"device"}`,
			http.StatusCreated, "device", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := doJSON(t, h, http.MethodPost, "/connectivity/targets", c.body)
			if rec.Code != c.code {
				t.Fatalf("= %d %s, want %d", rec.Code, rec.Body.String(), c.code)
			}
			got := decodeTarget(t, rec.Body.Bytes())
			if c.code != http.StatusCreated {
				if !strings.Contains(got.Error, c.errHas) {
					t.Errorf("error %q, want it to say %q", got.Error, c.errHas)
				}
				return
			}
			if got.ProbeFrom != c.from || got.EffectiveProbeFrom != c.from || got.DeviceID != c.device || got.ProbeFromReason == "" {
				t.Errorf("= %+v, want probe_from %s (effective too), device %q and a reason", got, c.from, c.device)
			}
		})
	}
}

// Editing a target: switching a host-sourced target (moved there on deploy,
// stored with a weak device) back to its device is choosing a probe source
// — the C3 rule — and switching it back to the host keeps the device.
func TestUpdateTargetProbeFrom(t *testing.T) {
	s, h := probeSourceFixture(t)
	if err := queries.CreatePingTarget(s.db, &queries.PingTarget{ID: "legacy", Kind: "internet", Address: "198.51.100.1", DeviceID: "weak", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	put := func(body string) (*targetResp, int, string) {
		rec := doJSON(t, h, http.MethodPut, "/connectivity/targets/legacy", body)
		got := decodeTarget(t, rec.Body.Bytes())
		return &got, rec.Code, rec.Body.String()
	}
	if got, code, body := put(`{"label":"renamed"}`); code != http.StatusOK || got.EffectiveProbeFrom != "host" || got.DeviceID != "weak" ||
		got.ProbeFromReason != "pinged from the NMS host" {
		t.Errorf("an edit that changes nothing of the source = %d %s", code, body)
	}
	if got, code, _ := put(`{"probe_from":"device"}`); code != http.StatusUnprocessableEntity || !strings.Contains(got.Error, "weak") {
		t.Errorf("back to its weak device = %d %q, want 422 naming it", code, got.Error)
	}
	if got, code, body := put(`{"probe_from":"device","device_id":"router"}`); code != http.StatusOK || got.EffectiveProbeFrom != "device" ||
		got.DeviceID != "router" || !strings.Contains(got.ProbeFromReason, "router") {
		t.Errorf("to the router = %d %s", code, body)
	}
	if got, code, body := put(`{"probe_from":"host"}`); code != http.StatusOK || got.EffectiveProbeFrom != "host" || got.DeviceID != "router" {
		t.Errorf("back to the host = %d %s, want the host with the router kept", code, body)
	}
	if _, code, body := put(`{"probe_from":"nowhere"}`); code != http.StatusBadRequest {
		t.Errorf("a bad value = %d %s", code, body)
	}

	// A source makes the target a device's (the C3 rule applies on the way),
	// and the host refuses one until it is cleared.
	if got, code, body := put(`{"src_interface":"vlan88"}`); code != http.StatusOK || got.EffectiveProbeFrom != "device" || got.ProbeFrom != "device" {
		t.Errorf("a source on a host target = %d %s, want it on its device", code, body)
	}
	if got, code, _ := put(`{"probe_from":"host"}`); code != http.StatusUnprocessableEntity || !strings.Contains(got.Error, "clear them") {
		t.Errorf("the host with a source = %d %q, want 422", code, got.Error)
	}
	if got, code, body := put(`{"probe_from":"host","src_interface":"","src_address":""}`); code != http.StatusOK || got.EffectiveProbeFrom != "host" {
		t.Errorf("the host with the source cleared = %d %s", code, body)
	}
	// A source added to a host target stored with a weak device: refused.
	if _, code, _ := put(`{"device_id":"router"}`); code != http.StatusOK {
		t.Fatalf("moving the kept device to the router = %d", code)
	}
	if err := queries.UpdatePingTarget(s.db, &queries.PingTarget{ID: "legacy", Kind: "internet", Address: "198.51.100.1", DeviceID: "weak", ProbeFrom: "host", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if got, code, _ := put(`{"src_address":"192.0.2.10"}`); code != http.StatusUnprocessableEntity || !strings.Contains(got.Error, "weak") {
		t.Errorf("a source on a host target kept with a weak device = %d %q, want 422 naming it", code, got.Error)
	}
}

// hostRunFixture: a router on a routerostest fake (it must hear nothing of
// a host-sourced target), the API's run-now routes, a fake host prober.
func hostRunFixture(t *testing.T) (*Server, http.Handler, *apiHostProber, *routerostest.Device) {
	t.Helper()
	db := newTestDB(t)
	fake := routerostest.NewDevice(t)
	pool := routeros.NewPool()
	t.Cleanup(pool.CloseAll)
	if err := queries.CreateDevice(db, &queries.Device{ID: "rtr", Identity: "rtr", Address: fake.Host, APIPort: fake.Port, Username: "nms", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	fake.Dial(t, pool, "rtr")
	hub := ws.NewHub()
	go hub.Run()
	probe := &apiHostProber{state: icmpprobe.State{Status: icmpprobe.StatusOK, IPv4: icmpprobe.StatusOK, IPv6: icmpprobe.StatusUnsupported, Allowed: []string{"0.0.0.0/0"}}}
	s := &Server{db: db, pool: pool, hub: hub, cfg: &config.Config{Pollers: config.PollersLocal}, hostProbe: probe}
	r := chi.NewRouter()
	r.Post("/connectivity/targets/{id}/run", s.handleRunPingTarget)
	r.Post("/connectivity/targets/{id}/traceroute", s.handleRunTraceroute)
	r.Get("/connectivity/prober", s.handleProberState)
	for _, target := range []*queries.PingTarget{
		{ID: "host", Kind: "internet", Address: "198.51.100.53", DeviceID: "rtr", Enabled: true},
		{ID: "watch", Kind: "client", MACAddress: "02:00:5E:10:00:01", Enabled: true},
	} {
		if err := queries.CreatePingTarget(db, target); err != nil {
			t.Fatal(err)
		}
	}
	return s, r, probe, fake
}

type sampleResp struct {
	DeviceID  string `json:"device_id"`
	ProbeFrom string `json:"probe_from"`
	Sent      int    `json:"sent"`
	Received  int    `json:"received"`
	Error     string `json:"error"`
}

func TestRunNowFromTheHost(t *testing.T) {
	s, h, probe, fake := hostRunFixture(t)
	// The stored device is paused: a host-sourced target does not use it.
	if err := queries.PauseDevicePolling(s.db, "rtr", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/host/run", "")
	var got sampleResp
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != http.StatusOK || got.ProbeFrom != "host" || got.DeviceID != "" || got.Sent != 5 || got.Received != 5 {
		t.Errorf("run-now of a host target = %d %s", rec.Code, rec.Body.String())
	}

	// A watch's address comes from the client cache.
	if rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/watch/run", ""); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), "cannot probe client") {
		t.Errorf("a watch without an address = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if err := queries.UpsertMACLookup(s.db, &queries.MACLookup{MACAddress: "02:00:5E:10:00:01", IPAddress: "192.0.2.101", Source: "arp"}, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	if rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/watch/run", ""); rec.Code != http.StatusOK {
		t.Errorf("a watch = %d %s", rec.Code, rec.Body.String())
	}
	if len(probe.pings) != 2 || probe.pings[1].Target != "192.0.2.101" {
		t.Errorf("the prober was asked %+v", probe.pings)
	}

	// Not permitted: the error sample, with the fix — no device instead.
	probe.pingErr = &icmpprobe.NotPermittedError{Errno: syscall.EACCES, GID: 998, Range: "1 0"}
	rec = doJSON(t, h, http.MethodPost, "/connectivity/targets/host/run", "")
	got = sampleResp{}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != http.StatusOK || got.Sent != 0 || !strings.Contains(got.Error, "ping_group_range") || got.ProbeFrom != "host" {
		t.Errorf("not permitted = %d %s, want 200 with the error sample", rec.Code, rec.Body.String())
	}
	var stored int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM ping_samples WHERE target_id = 'host'`).Scan(&stored); err != nil || stored != 2 {
		t.Errorf("%d samples of the host target stored (%v), want 2", stored, err)
	}

	// The fence: off is 503, outside the allow-list 403; nothing stored.
	probe.pingErr = nil
	probe.checkErr = icmpprobe.ErrOff
	if rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/host/run", ""); rec.Code != http.StatusServiceUnavailable ||
		!strings.Contains(rec.Body.String(), "MIKROTIK_NMS_POLLERS=off") {
		t.Errorf("polling off = %d %s", rec.Code, rec.Body.String())
	}
	probe.checkErr = &icmpprobe.TargetNotAllowedError{Target: "198.51.100.53", Addr: netip.MustParseAddr("198.51.100.53"),
		Allowed: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}}
	if rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/host/run", ""); rec.Code != http.StatusForbidden ||
		!strings.Contains(rec.Body.String(), "MIKROTIK_NMS_PROBE_CIDRS") {
		t.Errorf("outside the allow-list = %d %s", rec.Code, rec.Body.String())
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM ping_samples WHERE target_id = 'host'`).Scan(&stored); err != nil || stored != 2 {
		t.Errorf("%d samples stored after the refusals, want still 2", stored)
	}
	if cmds := fake.Commands(); len(cmds) != 0 {
		t.Errorf("the stored device was sent %v", cmds)
	}

	// Without a prober: 503.
	s.hostProbe = nil
	if rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/host/run", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no prober = %d %s", rec.Code, rec.Body.String())
	}
}

func TestTracerouteFromTheHost(t *testing.T) {
	s, h, probe, fake := hostRunFixture(t)
	if rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/host/traceroute", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("host traceroute = %d %s", rec.Code, rec.Body.String())
	}
	var runs []queries.TracerouteRun
	deadline := time.Now().Add(5 * time.Second)
	for len(runs) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no traceroute run stored")
		}
		time.Sleep(5 * time.Millisecond)
		var err error
		if runs, err = queries.GetTracerouteRuns(s.db, "host", 5); err != nil {
			t.Fatal(err)
		}
	}
	if r := runs[0]; r.ProbeFrom != "host" || r.DeviceID != "" || len(r.Hops) != 2 || r.Hops[1].Address != "198.51.100.53" {
		t.Errorf("run = %+v, want the host's two hops", r)
	}
	if cmds := fake.Commands(); len(cmds) != 0 {
		t.Errorf("the stored device was sent %v", cmds)
	}

	probe.checkErr = icmpprobe.ErrOff
	if rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/host/traceroute", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("polling off = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/watch/traceroute", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("a watch = %d %s, want 400 (internet targets only)", rec.Code, rec.Body.String())
	}
}

func TestProberState(t *testing.T) {
	s, h, _, _ := hostRunFixture(t)
	rec := doJSON(t, h, http.MethodGet, "/connectivity/prober", "")
	var st icmpprobe.State
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || rec.Code != http.StatusOK || st.Status != "ok" || st.IPv6 != "unsupported" {
		t.Errorf("prober state = %d %s", rec.Code, rec.Body.String())
	}
	s.hostProbe = nil
	rec = doJSON(t, h, http.MethodGet, "/connectivity/prober", "")
	st = icmpprobe.State{}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || st.Status != "off" || st.Detail == "" || st.Allowed == nil {
		t.Errorf("no prober = %s, want off with a detail", rec.Body.String())
	}
}

// A device-sourced target's run-now pings on the device's pooled session —
// its address, the default count, 0.2 s apart, from its source interface —
// and stores and returns the sample; its traceroute runs on a session of its
// own and is stored. The host prober is not asked.
func TestRunNowFromADevice(t *testing.T) {
	s, h, probe, fake := hostRunFixture(t)
	fake.SetReply("/ping", map[string]string{"seq": "0", "time": "7ms", "sent": "1", "received": "1", "packet-loss": "0",
		"min-rtt": "7ms", "avg-rtt": "7ms", "max-rtt": "7ms"})
	fake.SetReply("/tool/traceroute", map[string]string{".section": "0", "address": "192.0.2.254", "loss": "0%", "sent": "1",
		"last": "1.2ms", "avg": "1.2", "best": "1.2", "worst": "1.2"})
	if err := queries.CreatePingTarget(s.db, &queries.PingTarget{ID: "isp", Kind: "internet", Address: "203.0.113.53",
		DeviceID: "rtr", SrcInterface: "ether1", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/isp/run", "")
	var got sampleResp
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || got.DeviceID != "rtr" ||
		got.ProbeFrom != queries.ProbeFromDevice || got.Sent != 1 || got.Received != 1 || got.Error != "" {
		t.Fatalf("run-now = %d %s", rec.Code, rec.Body.String())
	}
	wantPing := "=address=203.0.113.53 =count=5 =interval=0.2 =interface=ether1"
	if cmds, args := fake.Commands(), fake.Args(); len(cmds) != 1 || cmds[0] != "/ping" || strings.Join(args[0], " ") != wantPing {
		t.Fatalf("the device was sent %q %q, want one /ping %s", cmds, args, wantPing)
	}
	if stored, err := queries.GetLatestPingSamples(s.db); err != nil || stored["isp"] == nil || stored["isp"].DeviceID != "rtr" {
		t.Fatalf("stored = %+v (%v)", stored, err)
	}

	if rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/isp/traceroute", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("traceroute = %d %s", rec.Code, rec.Body.String())
	}
	var runs []queries.TracerouteRun
	for deadline := time.Now().Add(5 * time.Second); len(runs) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("no traceroute run stored")
		}
		time.Sleep(5 * time.Millisecond)
		var err error
		if runs, err = queries.GetTracerouteRuns(s.db, "isp", 10); err != nil {
			t.Fatal(err)
		}
	}
	if r := runs[0]; r.ProbeFrom != queries.ProbeFromDevice || r.DeviceID != "rtr" || r.Error != "" || len(r.Hops) != 1 ||
		r.Hops[0].Address != "192.0.2.254" {
		t.Fatalf("run = %+v", r)
	}
	if fake.Logins() != 2 {
		t.Fatalf("logins = %d, want the pooled session's and the traceroute's own", fake.Logins())
	}
	wantTrace := "=address=203.0.113.53 =count=1 =max-hops=20 =interface=ether1"
	if cmds, args := fake.Commands(), fake.Args(); len(cmds) != 2 || cmds[1] != "/tool/traceroute" || strings.Join(args[1], " ") != wantTrace {
		t.Fatalf("the device was sent %q %q, want a /tool/traceroute %s", cmds, args, wantTrace)
	}
	probe.mu.Lock()
	defer probe.mu.Unlock()
	if len(probe.pings) != 0 || len(probe.traces) != 0 {
		t.Fatalf("the host prober was asked %+v %+v", probe.pings, probe.traces)
	}
}
