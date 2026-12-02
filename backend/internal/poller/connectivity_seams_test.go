package poller

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// The monolith's ConfigSource resolves each enabled target as the loop did
// at the start of its pass: an internet target as configured — from the
// host unless it is set to a device or names a source —, a watch's address
// from the client cache, cached in its row, and its probing device when it
// pings from one; what cannot be resolved says why.
func TestDBConfigResolvesTheProbes(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "rtr", Identity: "rtr", Address: "192.0.2.1"})
	setClass(t, db, "rtr", devclass.C3)
	mustCreateDevice(t, db, &queries.Device{ID: "sw", Identity: "sw", Address: "198.51.100.2"})
	setClass(t, db, "sw", devclass.C1)
	const mac, unknown = "02:00:5E:10:00:21", "02:00:5E:10:00:22"
	if err := queries.UpsertMACLookup(db, &queries.MACLookup{MACAddress: mac, IPAddress: "192.0.2.101", Source: "arp", DeviceID: "sw"}, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	for _, target := range []queries.PingTarget{
		{ID: "dns", Kind: "internet", Address: "198.51.100.53", DeviceID: "sw"},
		{ID: "isp", Kind: "internet", Address: "203.0.113.53", DeviceID: "rtr", SrcAddress: "192.0.2.77", SrcInterface: "ether1"},
		{ID: "nodev", Kind: "internet", Address: "198.51.100.9", ProbeFrom: queries.ProbeFromDevice},
		{ID: "w-host", Kind: "client", MACAddress: mac},
		{ID: "w-dev", Kind: "client", MACAddress: mac, ProbeFrom: queries.ProbeFromDevice},
		{ID: "w-unknown", Kind: "client", MACAddress: unknown, ProbeFrom: queries.ProbeFromDevice},
	} {
		mustTarget(t, db, target)
	}
	if err := queries.CreatePingTarget(db, &queries.PingTarget{ID: "off", Kind: "internet", Address: "198.51.100.1"}); err != nil {
		t.Fatal(err)
	}

	specs, err := monolithSeams(db, nil, nil, newFleetCadence(db), time.Now).Config.Probes()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]edgeproto.ProbeSpec{}
	for _, s := range specs {
		got[s.TargetID] = s
	}
	want := map[string]edgeproto.ProbeSpec{
		"dns":    {TargetID: "dns", FromHost: true, Address: "198.51.100.53"},
		"isp":    {TargetID: "isp", DeviceID: "rtr", Address: "203.0.113.53", SrcAddress: "192.0.2.77", SrcInterface: "ether1"},
		"nodev":  {TargetID: "nodev", Address: "198.51.100.9"},
		"w-host": {TargetID: "w-host", Watch: true, MAC: mac, FromHost: true, Address: "192.0.2.101"},
		// A strong device on the client's network before the weak one that
		// reported it.
		"w-dev": {TargetID: "w-dev", Watch: true, MAC: mac, DeviceID: "rtr", Address: "192.0.2.101"},
		"w-unknown": {TargetID: "w-unknown", Watch: true, MAC: unknown,
			Unresolved: "client not seen in ARP/DHCP (no mac_lookup entry)"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("probes =\n%+v\nwant\n%+v", got, want)
	}
	cached := map[string]string{}
	for _, id := range []string{"dns", "w-host", "w-dev", "w-unknown"} {
		tgt, err := queries.GetPingTarget(db, id)
		if err != nil {
			t.Fatal(err)
		}
		cached[id] = tgt.Address
	}
	if want := map[string]string{"dns": "198.51.100.53", "w-host": "192.0.2.101", "w-dev": "192.0.2.101", "w-unknown": ""}; !reflect.DeepEqual(cached, want) {
		t.Fatalf("addresses in the rows = %v, want %v", cached, want)
	}
}

// A watch whose client is away keeps its absence in its spec; one whose
// address another client has been listed at since is resolved no further:
// no device is chosen and nothing is cached.
func TestDBConfigCarriesAWatchsAbsence(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	left := now.Add(-3 * time.Hour)
	db, _, _, _, _ := connectivityFixture(t)
	arpRead(t, db, leftMAC, "192.0.2.101")
	dumpBridge(t, db, "sw", left, leftMAC, otherMAC)
	dumpBridge(t, db, "sw", now.Add(-time.Minute), otherMAC)
	arpRead(t, db, leftMAC, "192.0.2.101") // the leftover entry
	mustTarget(t, db, queries.PingTarget{ID: "fromhost", Kind: "client", MACAddress: leftMAC})
	mustTarget(t, db, queries.PingTarget{ID: "fromrouter", Kind: "client", MACAddress: leftMAC, DeviceID: "rtr", ProbeFrom: queries.ProbeFromDevice})
	cfg := monolithSeams(db, nil, nil, newFleetCadence(db), time.Now).Config

	probes := func() map[string]edgeproto.ProbeSpec {
		t.Helper()
		specs, err := cfg.Probes()
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]edgeproto.ProbeSpec{}
		for _, s := range specs {
			out[s.TargetID] = s
		}
		return out
	}
	got := probes()
	for id, deviceID := range map[string]string{"fromhost": "", "fromrouter": "rtr"} {
		s := got[id]
		if !s.AwaySince.Equal(left) || s.AddressReused || s.DeviceID != deviceID || s.Address != "192.0.2.101" || s.Unresolved != "" {
			t.Errorf("%s while away = %+v, want away since %v, pinged from %q", id, s, left, deviceID)
		}
	}

	// Another client is listed at the address now.
	mustExecSQL(t, db, `UPDATE ping_targets SET address = ''`)
	arpRead(t, db, routedMAC, "192.0.2.101")
	dumpBridge(t, db, "sw", now, routedMAC, otherMAC)
	got = probes()
	for _, id := range []string{"fromhost", "fromrouter"} {
		s := got[id]
		if !s.AwaySince.Equal(left) || !s.AddressReused || s.DeviceID != "" || s.Address != "192.0.2.101" || s.Unresolved != "" {
			t.Errorf("%s with its address reused = %+v, want it left alone", id, s)
		}
		if tgt, err := queries.GetPingTarget(db, id); err != nil || tgt.Address != "" {
			t.Errorf("%s: row %+v (%v), want nothing cached", id, tgt, err)
		}
	}
}

// failingProbes is a ConfigSource whose targets cannot be read.
type failingProbes struct{ edgeproto.ConfigSource }

func (failingProbes) Probes() ([]edgeproto.ProbeSpec, error) {
	return nil, errors.New("database is locked")
}

// Without its targets, or without the device list, the loop probes nothing
// and reports nothing — a host target included: the pass ends before any
// probe runs.
func TestConnectivityReportsNothingWithoutItsLists(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "rtr", Identity: "rtr", Address: "192.0.2.1"})
	mustTarget(t, db, queries.PingTarget{ID: "dns", Kind: "internet", Address: "198.51.100.53"})
	mustTarget(t, db, queries.PingTarget{ID: "isp", Kind: "internet", Address: "203.0.113.53", DeviceID: "rtr", ProbeFrom: queries.ProbeFromDevice})
	seams := monolithSeams(db, nil, nil, newFleetCadence(db), time.Now)
	for name, cfg := range map[string]edgeproto.ConfigSource{
		"no targets": failingProbes{seams.Config},
		"no devices": &failingConfig{ConfigSource: seams.Config, fail: true},
	} {
		rec := &emitRecorder{}
		host := &fakeHostProber{}
		cp := NewConnectivityPoller(Seams{Config: cfg, Exec: seams.Exec, Dedicated: seams.Dedicated, Sink: rec}, time.Minute, nil, nil)
		cp.UseHostProber(host)
		cp.poll(context.Background())
		if pings, _ := host.calls(); len(rec.emits) != 0 || len(pings) != 0 {
			t.Errorf("%s: reported %+v, pinged %+v", name, rec.emits, pings)
		}
	}
}

// Each probe is one observation of its own, outside any collect-half
// transaction, at the loop's clock: its target, where it ran from and what
// came of it.
func TestConnectivityReportsEachProbeToTheSink(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "down", Identity: "down", Address: "192.0.2.30", Status: "offline"})
	mustTarget(t, db, queries.PingTarget{ID: "dns", Kind: "internet", Address: "198.51.100.53"})
	mustTarget(t, db, queries.PingTarget{ID: "isp", Kind: "internet", Address: "203.0.113.53", DeviceID: "down", ProbeFrom: queries.ProbeFromDevice})
	seams := monolithSeams(db, nil, nil, newFleetCadence(db), time.Now)
	rec := &emitRecorder{}
	clock := &testClock{t: at(12, 0, 0)}
	cp := NewConnectivityPoller(Seams{Config: seams.Config, Exec: seams.Exec, Dedicated: seams.Dedicated, Sink: rec}, time.Minute, nil, clock.now)
	cp.UseHostProber(&fakeHostProber{})
	cp.poll(context.Background())

	got := map[string]edgeproto.Observation{}
	for i, obs := range rec.emits {
		if rec.txs[i] != nil || len(obs) != 1 {
			t.Fatalf("emit %d = %+v in tx %v, want one observation of its own", i, obs, rec.txs[i])
		}
		got[obs[0].Subject] = obs[0]
	}
	want := map[string]edgeproto.Observation{
		"dns": {Kind: edgeproto.KindProbePing, Subject: "dns", ObservedAt: at(12, 0, 0).UTC(), Body: edgeproto.ProbePing{
			FromHost: true, Address: "198.51.100.53", Sent: 5, Received: 5,
			RTTMinMs: ms(1), RTTAvgMs: ms(3), RTTMaxMs: ms(5), JitterMs: ms(1)}},
		"isp": {Kind: edgeproto.KindProbePing, Subject: "isp", ObservedAt: at(12, 0, 0).UTC(), Body: edgeproto.ProbePing{
			DeviceID: "down", Address: "203.0.113.53", Error: "probing device is offline"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("observations =\n%+v\nwant\n%+v", got, want)
	}
}

// A traceroute from a device asks for a session whose commands may run as
// long as a trace takes and ends it, once, whatever came of the trace; a
// session that cannot be had is the run's error.
func TestTracerouteFromADeviceEndsItsSession(t *testing.T) {
	p := edgeproto.ProbeSpec{TargetID: "isp", DeviceID: "rtr", Address: "198.51.100.7"}
	for name, link := range map[string]*fakeRunner{
		"traced":  {byCmd: map[string]fakeReply{"/tool/traceroute": rep(tracedPath()...)}},
		"refused": {byCmd: map[string]fakeReply{}},
	} {
		exec := &countedDedicated{link: link}
		run, _ := traceFromDevice(context.Background(), exec, p)
		if exec.ended != 1 || exec.timeout != tracerouteTimeout {
			t.Errorf("%s: session ended %d times, deadline %v (run %+v)", name, exec.ended, exec.timeout, run)
		}
		if traced := run.Error == ""; traced != (name == "traced") || traced != (len(run.Hops) == 2) {
			t.Errorf("%s: run = %+v", name, run)
		}
	}
	run, _ := traceFromDevice(context.Background(), refusingDedicated{}, p)
	if run.Error != "device no longer exists" || len(run.Hops) != 0 || run.DeviceID != "rtr" || run.Address != "198.51.100.7" {
		t.Errorf("without a session: run = %+v", run)
	}
}

// refusingDedicated is a DedicatedExec that has no session to give.
type refusingDedicated struct{}

func (refusingDedicated) Dedicated(context.Context, string, time.Duration) (routeros.Runner, func(), error) {
	return nil, nil, errors.New("device no longer exists")
}

// A watched client's signal reading whose report fails is reported again on
// the next pass, while it is still the latest read; once stored, not again.
func TestASignalThatWasNotStoredIsReportedAgain(t *testing.T) {
	db := pollerTestDB(t)
	const mac = "02:00:5E:10:00:31"
	watchClient(t, db, mac)
	seams := monolithSeams(db, nil, nil, newFleetCadence(db), time.Now)
	rec := &emitRecorder{err: errors.New("database is locked")}
	cp := NewConnectivityPoller(Seams{Config: seams.Config, Exec: seams.Exec, Dedicated: seams.Dedicated, Sink: rec}, time.Minute, nil, nil)
	cp.UseHostProber(&fakeHostProber{})
	read := at(12, 0, 0)
	cp.UseWifiReadings(staticReadings{mac: {AP: "wifi1", Signal: "-61", At: read}})

	signals := func() int {
		n := 0
		for _, obs := range rec.emits {
			if obs[0].Kind == edgeproto.KindProbeSignal {
				n++
			}
		}
		return n
	}
	cp.poll(context.Background())
	rec.err = nil
	cp.poll(context.Background())
	cp.poll(context.Background())
	if n := signals(); n != 2 {
		t.Fatalf("signal reports = %d, want 2: the failed one again, then nothing", n)
	}
	var last edgeproto.Observation
	for _, obs := range rec.emits {
		if obs[0].Kind == edgeproto.KindProbeSignal {
			last = obs[0]
		}
	}
	dbm := -61
	want := edgeproto.Observation{Kind: edgeproto.KindProbeSignal, Subject: mac, ObservedAt: read,
		Body: edgeproto.ProbeSignal{AP: "wifi1", SignalDBm: &dbm}}
	if !reflect.DeepEqual(last, want) {
		t.Fatalf("signal = %+v, want %+v", last, want)
	}
}

// markAway is Absence.Mark's rule, on an observation's body.
func TestMarkAwayIsAbsenceMarksRule(t *testing.T) {
	since := at(9, 0, 0)
	for name, c := range map[string]struct {
		since          time.Time
		sent, received int
		err            string
	}{
		"away, silent":       {since: since, sent: 5},
		"away, answered":     {since: since, sent: 5, received: 1},
		"away, not run":      {since: since, err: "no route"},
		"present, silent":    {sent: 5},
		"present, answered":  {sent: 5, received: 5},
		"present, not run":   {err: "no route"},
		"away, nothing sent": {since: since},
	} {
		var rtt *float64
		if c.received > 0 {
			rtt = ms(2)
		}
		loss := 0.0
		if c.sent > 0 {
			loss = float64(c.sent-c.received) * 100 / float64(c.sent)
		}
		body := edgeproto.ProbePing{Sent: c.sent, Received: c.received, LossPct: loss, RTTAvgMs: rtt, JitterMs: rtt, Error: c.err}
		sample := queries.PingSample{Sent: c.sent, Received: c.received, LossPct: loss, RTTAvgMs: rtt, JitterMs: rtt, Error: c.err}
		markAway(&body, c.since)
		Absence{Since: c.since}.Mark(&sample)
		awaySince := time.Time{}
		if sample.AwaySince != nil {
			awaySince = *sample.AwaySince
		}
		if body.Sent != sample.Sent || body.LossPct != sample.LossPct || body.Error != sample.Error ||
			!sameMs(body.RTTAvgMs, sample.RTTAvgMs) || !sameMs(body.JitterMs, sample.JitterMs) || !body.AwaySince.Equal(awaySince) {
			t.Errorf("%s: markAway gives %+v, Absence.Mark %+v", name, body, sample)
		}
	}
}

// panicExec hands out a panicking link for one device and none for the rest.
type panicExec struct{ deviceID string }

func (e panicExec) Device(_ context.Context, deviceID string) routeros.Runner {
	if deviceID == e.deviceID {
		return panickingRunner{}
	}
	return nil
}

// A panic while probing from a device ends that device's session and costs
// the other devices' probes nothing.
func TestAPanicWhileProbingFromADeviceEndsItsSession(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "bad", Identity: "bad", Address: "192.0.2.40"})
	mustCreateDevice(t, db, &queries.Device{ID: "nos", Identity: "nos", Address: "192.0.2.41"})
	mustTarget(t, db, queries.PingTarget{ID: "a", Kind: "internet", Address: "198.51.100.1", DeviceID: "bad", ProbeFrom: queries.ProbeFromDevice})
	mustTarget(t, db, queries.PingTarget{ID: "b", Kind: "internet", Address: "198.51.100.2", DeviceID: "nos", ProbeFrom: queries.ProbeFromDevice})
	seams := monolithSeams(db, nil, ws.NewHub(), newFleetCadence(db), time.Now)
	var closed []string
	cp := NewConnectivityPoller(Seams{Config: seams.Config, Exec: panicExec{deviceID: "bad"}, Dedicated: seams.Dedicated, Sink: seams.Sink},
		time.Minute, func(id string) { closed = append(closed, id) }, nil)
	cp.poll(context.Background())
	if len(closed) != 1 || closed[0] != "bad" {
		t.Fatalf("sessions ended = %v, want bad's", closed)
	}
	if s := samplesOf(t, db, "b"); len(s) != 1 || !strings.Contains(s[0].Error, "no API connection") {
		t.Fatalf("the other device's samples = %+v", s)
	}
}
