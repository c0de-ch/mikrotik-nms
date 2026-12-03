package poller

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/flow"
	"github.com/mikrotik-nms/backend/internal/ingest"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// addressDevice answers the address reads: a VLAN interface, IPv4 addresses
// (one of them disabled), an IPv6 global and a link-local one.
func addressDevice() *fakeRunner {
	return &fakeRunner{byCmd: map[string]fakeReply{
		"/interface/vlan/print": rep(map[string]string{"name": "vlan28", "vlan-id": "28"}),
		"/ip/address/print": rep(
			map[string]string{"address": "192.0.2.1/24", "interface": "bridge", "disabled": "false"},
			map[string]string{"address": "10.28.0.1/24", "interface": "vlan28", "disabled": "false"},
			map[string]string{"address": "10.99.0.1/24", "interface": "ether9", "disabled": "true"}),
		"/ipv6/address/print": rep(
			map[string]string{"address": "2001:db8:28::1/64", "interface": "vlan28", "disabled": "false"},
			map[string]string{"address": "fe80::1/64", "interface": "bridge", "disabled": "false"}),
	}}
}

// Each device's addresses are one Emit of its own: what the device has
// configured and enabled, with the VLAN id of a VLAN interface, observed at
// the loop's clock. An offline, a paused and a protected device are not
// read; a device without a session is asked again on the next pass.
func TestAddressPollerReportsEachDevicesAddresses(t *testing.T) {
	rtr, quiet := addressDevice(), addressDevice()
	runners := map[string]*fakeRunner{"rtr": rtr, "sw": addressDevice(), "off": quiet, "paused": quiet, "protected": quiet}
	devices := fixedDevices{
		{ID: "rtr", Name: "rtr", Online: true, Status: "online"},
		{ID: "off", Name: "off", Status: "offline"},
		{ID: "paused", Name: "paused", Online: true, Status: "online", Paused: true, PausedUntil: at(13, 0, 0)},
		{ID: "protected", Name: "protected", Online: true, Status: "online", Protect: devclass.Protect{Level: devclass.ProtectShed, Since: at(11, 0, 0)}},
		{ID: "nosession", Name: "nosession", Online: true, Status: "online"},
		{ID: "sw", Name: "sw", Online: true, Status: "online"},
	}
	rec := &emitRecorder{}
	clock := &testClock{t: at(12, 0, 0)}
	p := NewAddressPoller(Seams{Config: devices, Exec: scriptedExec(runners), Sink: rec}, nil, clock.now)
	if stored := p.poll(context.Background()); stored != 2 {
		t.Fatalf("stored the addresses of %d devices, want the two that are read", stored)
	}
	want := edgeproto.AddressesSeen{Addresses: []edgeproto.DeviceAddress{
		{Address: "192.0.2.1/24", Interface: "bridge", Family: "ip"},
		{Address: "10.28.0.1/24", Interface: "vlan28", VlanID: "28", Family: "ip"},
		{Address: "2001:db8:28::1/64", Interface: "vlan28", VlanID: "28", Family: "ipv6"},
	}}
	if len(rec.emits) != 2 {
		t.Fatalf("%d Emits, want one per device read: %+v", len(rec.emits), rec.emits)
	}
	for i, id := range []string{"rtr", "sw"} {
		e := rec.emits[i]
		if len(e) != 1 || rec.txs[i] != nil || e[0].Kind != edgeproto.KindAddressesSeen || e[0].Subject != id ||
			!e[0].ObservedAt.Equal(at(12, 0, 0)) || !reflect.DeepEqual(e[0].Body, want) {
			t.Errorf("Emit %d = %+v, want the addresses of %s observed at 12:00", i, e, id)
		}
	}
	if len(quiet.calls) != 0 {
		t.Errorf("an offline, paused or protected device was sent %v", quiet.calls)
	}
	if got := rtr.calls; len(got) != 3 {
		t.Errorf("the router was sent %v, want the three address prints", got)
	}
}

// A read without an answer reports nothing, and neither does one that lists
// no address: the device's stored rows stay. A device whose report cannot be
// stored is not counted, and the pass goes on to the next.
func TestAddressPollerReportsNothingOfAReadGoneWrong(t *testing.T) {
	noAnswer := &fakeRunner{byCmd: map[string]fakeReply{
		"/interface/vlan/print": rep(),
		"/ip/address/print":     {err: errors.New("timeout")},
	}}
	empty := &fakeRunner{byCmd: map[string]fakeReply{
		"/interface/vlan/print": rep(), "/ip/address/print": rep(), "/ipv6/address/print": rep(),
	}}
	devices := fixedDevices{
		{ID: "a", Name: "a", Online: true, Status: "online"},
		{ID: "b", Name: "b", Online: true, Status: "online"},
		{ID: "c", Name: "c", Online: true, Status: "online"},
	}
	rec := &emitRecorder{}
	p := NewAddressPoller(Seams{Config: devices, Exec: scriptedExec(map[string]*fakeRunner{"a": noAnswer, "b": empty, "c": addressDevice()}),
		Sink: rec}, nil, nil)
	if stored := p.poll(context.Background()); stored != 1 || len(rec.emits) != 1 || rec.emits[0][0].Subject != "c" {
		t.Fatalf("stored %d, emits %+v; want only the device that answered with addresses", stored, rec.emits)
	}
	rec.emits, rec.err = nil, errors.New("database is locked")
	if stored := p.poll(context.Background()); stored != 0 || len(rec.emits) != 1 {
		t.Fatalf("with a sink that fails: stored %d after %d Emits, want none counted", stored, len(rec.emits))
	}
	// The device list cannot be read: nothing is asked of anyone.
	sent := len(noAnswer.calls)
	failing := &failingConfig{ConfigSource: devices, fail: true}
	if stored := NewAddressPoller(Seams{Config: failing, Exec: scriptedExec(map[string]*fakeRunner{"a": noAnswer}), Sink: rec}, nil, nil).
		poll(context.Background()); stored != 0 || len(noAnswer.calls) != sent {
		t.Fatalf("without the device list: stored %d, %d more commands", stored, len(noAnswer.calls)-sent)
	}
}

// From the device to the plan: the address reads' report is stored by the
// apply half, and the central job's planner builds flow_prefixes from the
// rows — the reads and the plan share nothing but the table.
func TestAddressReadsFeedTheFlowPlan(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "rtr", Identity: "rtr", Address: "192.0.2.1", Status: "online"})
	now := time.Now().UTC().Truncate(time.Second)
	seams := monolithSeams(db, nil, nil, NewCadence(db, nil), func() time.Time { return now })
	p := NewAddressPoller(Seams{Config: seams.Config, Exec: scriptedExec(map[string]*fakeRunner{"rtr": addressDevice()}),
		Sink: ingest.NewSink(db, nil)}, nil, func() time.Time { return now })
	if stored := p.poll(context.Background()); stored != 1 {
		t.Fatalf("stored %d devices' addresses, want 1", stored)
	}
	rows, err := queries.ListDeviceAddresses(db)
	if err != nil || len(rows) != 3 || !rows[0].SeenAt.Equal(now) {
		t.Fatalf("device_addresses = %+v (err %v), want the three addresses seen at %v", rows, err, now)
	}
	planner := flow.NewPlanner(db, AddressAge(NewCadence(db, nil)), UplinkAge(NewCadence(db, nil)))
	if err := planner.Refresh(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	prefixes, err := queries.ListFlowPrefixes(db)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, pr := range prefixes {
		got[pr.Prefix.String()] = pr.Class
	}
	for _, want := range []string{"192.0.2.0/24", "10.28.0.0/24", "2001:db8:28::/64", "192.0.2.1/32"} {
		if got[want] != "internal" {
			t.Errorf("flow_prefixes lacks %s as internal: %v", want, got)
		}
	}
}

// A device's stored addresses are current for three address reads, and do
// not age while it is paused.
func TestAddressAge(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "sw", Identity: "sw", Address: "192.0.2.9", Status: "online"})
	age := AddressAge(NewCadence(db, nil))
	now := at(12, 0, 0)
	dev, err := queries.GetDevice(db, "sw")
	if err != nil {
		t.Fatal(err)
	}
	if window, frozen := age(*dev, now); window != 45*time.Minute || frozen {
		t.Fatalf("AddressAge = %v, frozen %v; want 45 min, aging", window, frozen)
	}
	if err := queries.PauseDevicePolling(db, "sw", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if dev, err = queries.GetDevice(db, "sw"); err != nil {
		t.Fatal(err)
	}
	if _, frozen := age(*dev, now); !frozen {
		t.Fatal("a paused device's addresses age")
	}
}

// The address reads start only where the flow collector listens: on an
// instance without flows nothing would use the plan, and its devices are not
// to be sent the prints. The plan job itself is planned on every instance.
func TestFlowPlanJobIsPlannedEverywhere(t *testing.T) {
	t0 := time.Date(2026, 3, 2, 0, 10, 0, 0, time.UTC)
	for _, c := range []struct {
		name    string
		pollers string
		listen  []string
	}{
		{"polling off", config.PollersOff, []string{"127.0.0.1:0"}},
		{"polling on, no listener", config.PollersLocal, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			noDeviceIO(t)
			cfg := pollingOffConfig()
			cfg.Pollers, cfg.FlowListen = c.pollers, c.listen
			m := NewManager(pollerTestDB(t), routeros.NewPool(), ws.NewHub(), cfg)
			clock := &testClock{t: t0}
			m.now = clock.now
			m.jobs.Step(context.Background(), t0)
			st := jobStatus(m)["flow-plan"]
			if st.Name == "" || st.Driven || !st.Next.Equal(t0.Add(flow.PlanFirstDelay)) {
				t.Fatalf("flow-plan = %+v, want it on the timer, first at %v", st, t0.Add(flow.PlanFirstDelay))
			}
			// Nothing stored to build from: it looks again a minute later.
			m.jobs.Step(context.Background(), t0.Add(flow.PlanFirstDelay))
			if st = jobStatus(m)["flow-plan"]; st.Runs != 1 || !st.Next.Equal(t0.Add(flow.PlanFirstDelay+flow.PlanRetry)) {
				t.Fatalf("after its first run flow-plan = %+v, want the next %v later", st, flow.PlanRetry)
			}
		})
	}
}

// After a pass that stored a device's addresses the plan is built at once —
// not after one that stored nothing, and not while the loop is stopping.
func TestAddressPassHasThePlanBuilt(t *testing.T) {
	devices := fixedDevices{{ID: "rtr", Name: "rtr", Online: true, Status: "online"}}
	clock := &testClock{t: at(12, 0, 0)}
	var built []time.Time
	plan := func(now time.Time) { built = append(built, now) }
	answering := scriptedExec(map[string]*fakeRunner{"rtr": addressDevice()})
	p := NewAddressPoller(Seams{Config: devices, Exec: answering, Sink: &emitRecorder{}}, plan, clock.now)
	p.safePass(context.Background())
	if len(built) != 1 || !built[0].Equal(at(12, 0, 0)) {
		t.Fatalf("plan built at %v, want once, at the end of the pass", built)
	}
	// Nobody answered: there is nothing new to build from.
	silent := NewAddressPoller(Seams{Config: devices, Exec: scriptedExec(nil), Sink: &emitRecorder{}}, plan, clock.now)
	silent.safePass(context.Background())
	if len(built) != 1 {
		t.Fatalf("plan built after a pass that stored nothing: %v", built)
	}
	// The loop is stopped during the pass: what was read is stored, and the
	// plan is left to the job's timer.
	stopping, cancel := context.WithCancel(context.Background())
	last := &stoppingSink{stop: cancel}
	NewAddressPoller(Seams{Config: devices, Exec: answering, Sink: last}, plan, clock.now).safePass(stopping)
	if last.emits != 1 || len(built) != 1 {
		t.Fatalf("stopped mid-pass: %d Emits, plan built %v; want the read stored and no build", last.emits, built)
	}
	// Without a trigger the pass is all there is.
	NewAddressPoller(Seams{Config: devices, Exec: answering, Sink: &emitRecorder{}}, nil, clock.now).safePass(context.Background())
}

// stoppingSink stores nothing and stops the loop with the first Emit.
type stoppingSink struct {
	stop  func()
	emits int
}

func (s *stoppingSink) Emit(context.Context, edgeproto.StateTx, ...edgeproto.Observation) error {
	s.emits++
	s.stop()
	return nil
}

func (s *stoppingSink) Live(edgeproto.Observation) {}
