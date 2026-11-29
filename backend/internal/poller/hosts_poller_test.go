package poller

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/routeros/routerostest"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// hostsReadsOn builds the hosts reads over c as NewManager wires them to it:
// the monolith's seams on c's database and clock, with exec as the device link
// and its commands counted by c, c's interface snapshot and VLAN rows, and no
// session to close. Every read is due at the first tick.
func hostsReadsOn(c *PortStatsCollector, exec routeros.DeviceExec, cadence CadenceSource) *HostsPoller {
	seams := monolithSeams(c.db, nil, nil, cadence, c.now)
	seams.Exec = exec
	p := NewHostsPoller(hostsSeams(seams, c), c, c, nil, c.now)
	p.clock = newTierClock(NewScheduleRegistry())
	p.clock.spread = noSpread
	return p
}

// hostsReadsOf is hostsReadsOn over c's own scripted device link (c.runner),
// at the fleet-wide cadence.
func hostsReadsOf(c *PortStatsCollector) *HostsPoller {
	return hostsReadsOn(c, execFunc(func(id string) routeros.Runner { return c.runner(id) }), newFleetCadence(c.db))
}

// hostsFixture is a database with the devices ids (192.0.2.10 on, online) and
// the hosts reads over it at hostsCadence, on a clock at 12:00, with runners
// as their links.
func hostsFixture(t *testing.T, runners map[string]routeros.Runner, ids ...string) (*sql.DB, *HostsPoller, *testClock) {
	t.Helper()
	db := pollerTestDB(t)
	for i, id := range ids {
		mustCreateDevice(t, db, &queries.Device{ID: id, Identity: id, Address: fmt.Sprintf("192.0.2.%d", 10+i)})
	}
	c := NewPortStatsCollector(db, nil, nil)
	clock := &testClock{t: at(12, 0, 0)}
	c.now = clock.now
	p := hostsReadsOn(c, execFunc(func(id string) routeros.Runner { return runners[id] }), hostsCadence())
	p.clock.phase = noJitter
	return db, p, clock
}

// hostsDevice answers the hosts reads: an FDB dump of hosts, and the stacking
// menus with a bond of ether7, a VLAN over the bridge and a PPPoE client.
func hostsDevice(hosts ...map[string]string) *fakeRunner {
	return &fakeRunner{byCmd: map[string]fakeReply{
		"/interface/bridge/host/print":  rep(hosts...),
		"/interface/bonding/print":      rep(map[string]string{"name": "bond1", "slaves": "ether7"}),
		"/interface/vlan/print":         rep(map[string]string{"name": "net28", "interface": "bridge", "vlan-id": "28"}),
		"/interface/pppoe-client/print": rep(map[string]string{"name": "pppoe-out1", "interface": "ether1"}),
	}}
}

func fdbRow(mac, iface string) map[string]string {
	return map[string]string{"mac-address": mac, "on-interface": iface, "bridge": "bridge"}
}

// dumps is how many FDB dumps r was sent.
func dumps(r *fakeRunner) int { return r.countCalls("/interface/bridge/host/print") }

// sinkFunc is a function as an edgeproto.Sink.
type sinkFunc func(obs []edgeproto.Observation) error

func (f sinkFunc) Emit(_ context.Context, _ edgeproto.StateTx, obs ...edgeproto.Observation) error {
	return f(obs)
}

func (sinkFunc) Live(edgeproto.Observation) {}

// capturedLog collects what is logged for the rest of the test.
func capturedLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(orig) })
	return &buf
}

func storedHosts(t *testing.T, db *sql.DB, deviceID string) []string {
	t.Helper()
	rows, err := queries.ListPortHosts(db, time.Time{}, deviceID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, h := range rows {
		out = append(out, h.InterfaceName+" "+h.MACAddress)
	}
	return out
}

func storedRelations(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := queries.ListInterfaceRelations(db)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		out = append(out, r.DeviceID+" "+r.Kind+" "+r.InterfaceName+"<"+r.Parent)
	}
	return out
}

// Each device's dump is reported in an Emit of its own, the presence of what
// it lists in another after it, and the stacking in a third — none with a
// transaction of the collect half's. A device that is offline or paused is not
// read at all.
func TestHostsReadsReportToTheSink(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "sw", Identity: "sw", Address: "192.0.2.10"})
	mustCreateDevice(t, db, &queries.Device{ID: "off", Identity: "off", Address: "192.0.2.11", Status: "offline"})
	mustCreateDevice(t, db, &queries.Device{ID: "held", Identity: "held", Address: "192.0.2.12"})
	sw := hostsDevice(fdbRow("02:00:5E:10:00:01", "ether7"),
		map[string]string{"mac-address": "02:00:5e:10:00:02", "on-interface": "wifi2", "bridge": "bridge", "vid": "28"})
	sw.byCmd["/interface/bonding/print"] = fakeReply{err: trapErr("not enough permissions (9)")}
	off, held := hostsDevice(), hostsDevice()

	c := NewPortStatsCollector(db, nil, nil)
	clock := &testClock{t: at(12, 0, 0)}
	c.now = clock.now
	cadence := hostsCadence()
	cadence.paused = map[string]bool{"held": true}
	p := hostsReadsOn(c, scriptedExec(map[string]*fakeRunner{"sw": sw, "off": off, "held": held}), cadence)
	sink := &emitRecorder{}
	p.sink = sink

	p.tick(context.Background())

	if n := len(off.calls) + len(held.calls); n != 0 {
		t.Errorf("the offline and the paused device were sent %q and %q", off.calls, held.calls)
	}
	read := at(12, 0, 0)
	want := [][]edgeproto.Observation{
		{{Kind: edgeproto.KindPortHostsSeen, Subject: "sw", ObservedAt: read, Body: edgeproto.PortHostsSeen{Hosts: []edgeproto.PortHost{
			{Interface: "ether7", MAC: "02:00:5E:10:00:01", Bridge: "bridge"},
			{Interface: "wifi2", MAC: "02:00:5E:10:00:02", VID: 28, Bridge: "bridge"},
		}}}},
		{{Kind: edgeproto.KindBridgePresenceSeen, Subject: "sw", ObservedAt: read, Body: edgeproto.BridgePresenceSeen{}}},
		{{Kind: edgeproto.KindRelationsSeen, Subject: "sw", ObservedAt: read, Body: edgeproto.RelationsSeen{
			Relations: []edgeproto.InterfaceRelation{
				{Interface: "net28", Kind: "vlan", Parent: "bridge"},
				{Interface: "pppoe-out1", Kind: "pppoe", Parent: "ether1"},
			},
			Kept: []string{"bond"},
		}}},
	}
	if !reflect.DeepEqual(sink.emits, want) {
		t.Errorf("Emits = %+v,\nwant %+v", sink.emits, want)
	}
	for i, tx := range sink.txs {
		if tx != nil {
			t.Errorf("Emit %d with a transaction", i)
		}
	}

	// Nothing is due five seconds later.
	clock.set(at(12, 0, 5))
	p.tick(context.Background())
	if len(sink.emits) != 3 {
		t.Errorf("a tick with nothing due: %d Emits more", len(sink.emits)-3)
	}
}

// A dump that could not be stored marks no client seen — nothing of it is
// stored to mark — and still counts as the device's read: the stacking
// follows, and the next dump is a cadence away rather than a retry.
func TestADumpThatCannotBeStoredMarksNothingAndCountsAsRead(t *testing.T) {
	run := hostsDevice(fdbRow("02:00:5E:10:00:01", "ether7"))
	_, p, clock := hostsFixture(t, map[string]routeros.Runner{"sw": run}, "sw")
	var kinds []edgeproto.Kind
	p.sink = sinkFunc(func(obs []edgeproto.Observation) error {
		kinds = append(kinds, obs[0].Kind)
		if obs[0].Kind == edgeproto.KindPortHostsSeen {
			return errors.New("database is locked")
		}
		return nil
	})
	logged := capturedLog(t)

	p.tick(context.Background())
	if want := []edgeproto.Kind{edgeproto.KindPortHostsSeen, edgeproto.KindRelationsSeen}; !slices.Equal(kinds, want) {
		t.Errorf("emitted %q, want %q: no presence of a dump that is not stored", kinds, want)
	}
	if !strings.Contains(logged.String(), "store bridge hosts for sw: database is locked") {
		t.Errorf("the failed store was not logged:\n%s", logged)
	}
	clock.set(clock.now().Add(portHostsRetryDelay))
	p.tick(context.Background())
	if n := dumps(run); n != 1 {
		t.Errorf("dumps = %d %v after the failed store, want 1: it counts as the read", n, portHostsRetryDelay)
	}
}

// The presence mark is an Emit of its own: one that fails keeps the stored
// dump, as before the split, when the mark was a statement after the dump's
// transaction.
func TestAFailedPresenceMarkKeepsTheDump(t *testing.T) {
	db, p, _ := hostsFixture(t, map[string]routeros.Runner{"sw": hostsDevice(fdbRow("02:00:5E:10:00:01", "ether7"))}, "sw")
	arpRead(t, db, "02:00:5E:10:00:01", "192.0.2.101") // a cached client the dump lists
	mustExecSQL(t, db, `CREATE TRIGGER planted BEFORE UPDATE OF l2_seen_at ON mac_lookup
		BEGIN SELECT RAISE(ABORT, 'planted'); END`)
	logged := capturedLog(t)

	p.tick(context.Background())

	if got := storedHosts(t, db, "sw"); !slices.Equal(got, []string{"ether7 02:00:5E:10:00:01"}) {
		t.Errorf("port_hosts = %q, want the dump: the failed mark must not cost it", got)
	}
	if !strings.Contains(logged.String(), "mark clients of sw seen:") || !strings.Contains(logged.String(), "planted") {
		t.Errorf("the failed mark was not logged:\n%s", logged)
	}
	if got := storedRelations(t, db); len(got) != 3 {
		t.Errorf("interface_relations = %q, want the stacking read too", got)
	}
}

// A device that vanishes while it is read costs only its own rows: each read
// of each device is reported in Emits of its own.
func TestAVanishedDeviceCostsOnlyItsOwnHostRows(t *testing.T) {
	a := hostsDevice(fdbRow("02:00:5E:10:00:01", "ether7"))
	b := hostsDevice(fdbRow("02:00:5E:10:00:02", "ether8"))
	var db *sql.DB
	runners := map[string]routeros.Runner{"b": b}
	runners["a"] = onCommand{a, func(command string) {
		if command == "/interface/bridge/host/print" {
			if err := queries.DeleteDevice(db, "a"); err != nil {
				t.Fatal(err)
			}
		}
	}}
	db, p, _ := hostsFixture(t, runners, "a", "b")
	p.tick(context.Background())
	if got := storedHosts(t, db, "b"); !slices.Equal(got, []string{"ether8 02:00:5E:10:00:02"}) {
		t.Errorf("b's port_hosts = %q, want its dump", got)
	}
	if got := storedRelations(t, db); len(got) != 3 || !strings.HasPrefix(got[0], "b ") {
		t.Errorf("interface_relations = %q, want b's three", got)
	}
}

// A stop during a device's dump: what was read is stored, the rest of that
// device's reads are made and stored, and the next device is not read.
func TestHostsReadsStoreWhatWasReadWhileStopping(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := hostsDevice(fdbRow("02:00:5E:10:00:01", "ether7"))
	b := hostsDevice()
	runners := map[string]routeros.Runner{"b": b, "a": onCommand{a, func(command string) {
		if command == "/interface/bridge/host/print" {
			cancel()
		}
	}}}
	db, p, _ := hostsFixture(t, runners, "a", "b")
	arpRead(t, db, "02:00:5E:10:00:01", "192.0.2.101")

	p.tick(ctx)

	if got := storedHosts(t, db, "a"); len(got) != 1 {
		t.Errorf("a's port_hosts = %q, want the dump read before the stop", got)
	}
	m, err := queries.GetMACLookup(db, "02:00:5E:10:00:01")
	if err != nil || m.L2SeenBy != "a" {
		t.Errorf("client = %+v (err %v), want listed by a", m, err)
	}
	if got := storedRelations(t, db); len(got) != 3 {
		t.Errorf("interface_relations = %q, want a's stacking", got)
	}
	if len(b.calls) != 0 {
		t.Errorf("b was read after the stop: %q", b.calls)
	}
}

// A device list that cannot be read stops the tick before anything else: the
// schedule of every device is kept.
func TestHostsTickWithoutADeviceList(t *testing.T) {
	run := hostsDevice()
	_, p, clock := hostsFixture(t, map[string]routeros.Runner{"sw": run}, "sw")
	cfg := &failingConfig{ConfigSource: p.config}
	p.config = cfg
	tick := func(at time.Time, fail bool) {
		cfg.fail = fail
		clock.set(at)
		p.tick(context.Background())
	}
	tick(at(12, 0, 0), false)
	tick(at(12, 0, 5), true)
	tick(at(12, 0, 10), false)
	if n := dumps(run); n != 1 {
		t.Errorf("dumps = %d by 12:00:10, want 1: the failed tick must not reset the schedule", n)
	}
}

// A panic while a read is handled — or stored — closes the device's session and
// fails the read: nothing is retried early, and a device whose dump panicked
// waits for its stacking too.
func TestAPanicInAHostsReadClosesTheSession(t *testing.T) {
	for _, tc := range []struct {
		name  string
		on    string // the command whose handling panics; "" the store
		reads int    // commands sent
	}{
		{"the dump", "/interface/bridge/host/print", 1},
		{"a stacking print", "/interface/vlan/print", 3},
		{"the store", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := hostsDevice(fdbRow("02:00:5E:10:00:01", "ether7"))
			sent := 0
			_, p, clock := hostsFixture(t, map[string]routeros.Runner{"sw": onCommand{run, func(command string) {
				sent++
				if command == tc.on {
					panic("planted")
				}
			}}}, "sw")
			if tc.on == "" {
				p.sink = sinkFunc(func([]edgeproto.Observation) error { panic("planted") })
			}
			var closed []string
			p.closeSession = func(id string) { closed = append(closed, id) }
			logged := capturedLog(t)

			p.tick(context.Background())
			if !slices.Equal(closed, []string{"sw"}) {
				t.Errorf("sessions closed: %q, want sw's", closed)
			}
			if !strings.Contains(logged.String(), "panic reading") || !strings.Contains(logged.String(), "planted") {
				t.Errorf("the panic was not logged:\n%s", logged)
			}
			clock.set(clock.now().Add(portHostsRetryDelay))
			p.tick(context.Background())
			if sent != tc.reads {
				t.Errorf("commands sent = %d, want %d and no retry", sent, tc.reads)
			}
		})
	}
}

// A device that keeps failing is logged once in ten minutes for each way it
// fails, not at every read.
func TestHostsErrorsAreLoggedOnceInTenMinutes(t *testing.T) {
	broken := hostsDevice()
	broken.byCmd["/interface/bridge/host/print"] = fakeReply{err: errors.New("i/o timeout")}
	half := hostsDevice()
	half.byCmd["/interface/vlan/print"] = fakeReply{err: errors.New("i/o timeout")}
	refusing := hostsDevice()
	refusing.byCmd["/interface/bonding/print"] = fakeReply{err: trapErr("not enough permissions (9)")}
	_, p, clock := hostsFixture(t, map[string]routeros.Runner{"broken": broken, "half": half, "refusing": refusing},
		"broken", "half", "refusing")
	logged := capturedLog(t)
	lines := []string{"bridge hosts for broken:", "interface stacking for half:", "interface stacking for refusing: the device refused the bond menus"}
	count := func(want int, when string) {
		t.Helper()
		for _, line := range lines {
			if n := strings.Count(logged.String(), line); n != want {
				t.Errorf("%s: %q logged %d times, want %d:\n%s", when, line, n, want, logged)
			}
		}
	}

	for m := 0; m < 10; m += 5 {
		clock.set(at(12, m, 0))
		p.tick(context.Background())
	}
	if n := dumps(broken); n != 2 {
		t.Fatalf("dumps = %d in ten minutes at a 5 min cadence, want 2", n)
	}
	count(1, "within ten minutes")
	clock.set(at(12, 10, 0))
	p.tick(context.Background())
	count(2, "after ten minutes")
}

// NewManager wires the hosts reads to the port-stats collector: their commands
// count as its own, the stacking menus follow its interface snapshot, it keeps
// their VLAN rows, ingest stores what they read, and a panic in one closes the
// device's pooled session.
func TestTheManagerWiresTheHostsReads(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "sw", Identity: "sw", Address: "192.0.2.10"})
	pool := routeros.NewPool()
	fake := routerostest.NewDevice(t)
	fake.SetReply("/interface/bridge/host/print", fdbRow("02:00:5E:10:00:01", "ether7"))
	fake.SetReply("/interface/vlan/print", map[string]string{"name": "net28", "interface": "bridge", "vlan-id": "28"})
	fake.Dial(t, pool, "sw")
	m := NewManager(db, pool, ws.NewHub(), &config.Config{Pollers: config.PollersLocal,
		HealthInterval: 30 * time.Second, TopologyInterval: time.Minute, NetworkHealthInterval: time.Minute,
		RetentionInterval: time.Hour})
	clock := &testClock{t: at(12, 0, 10)}
	m.now, m.portStats.now = clock.now, clock.now
	m.portStats.ingest("sw", []routeros.InterfaceStats{{Name: "ether7", Type: "ether"}, {Name: "net28", Type: "vlan"}},
		clock.now(), time.Minute)
	m.hostReads.clock = newTierClock(NewScheduleRegistry())
	m.hostReads.clock.spread = noSpread

	m.hostReads.tick(context.Background())

	if cmds := fake.Commands(); len(cmds) != 2 || !strings.HasPrefix(cmds[0], "/interface/bridge/host/print") ||
		!strings.HasPrefix(cmds[1], "/interface/vlan/print") {
		t.Fatalf("commands = %q, want the dump and, going by the snapshot, the VLAN print alone", cmds)
	}
	if got := storedHosts(t, db, "sw"); !slices.Equal(got, []string{"ether7 02:00:5E:10:00:01"}) {
		t.Errorf("port_hosts = %q", got)
	}
	if got := storedRelations(t, db); !slices.Equal(got, []string{"sw vlan net28<bridge"}) {
		t.Errorf("interface_relations = %q", got)
	}
	if vlans, _, ok := m.portStats.DeviceVLANs("sw"); !ok || len(vlans) != 1 || vlans[0].VLANID != 28 {
		t.Errorf("VLAN rows = %+v (%v), want net28's", vlans, ok)
	}
	clock.set(at(12, 1, 0))
	if d, _ := m.portStats.DeviceIfaces("sw"); d.CommandsLastMinute != 2 {
		t.Errorf("CommandsLastMinute = %d, want the 2 of the hosts reads", d.CommandsLastMinute)
	}

	// A panic: here in the store of the next dump.
	if pool.Get("sw") == nil {
		t.Fatal("no pooled session before the panic")
	}
	m.hostReads.sink = sinkFunc(func([]edgeproto.Observation) error { panic("planted") })
	capturedLog(t)
	clock.set(at(13, 0, 10)) // past any cadence
	m.hostReads.tick(context.Background())
	if len(fake.Commands()) == 2 {
		t.Fatal("the second dump was not due: the panic was never reached")
	}
	if pool.Get("sw") != nil {
		t.Error("the panic left the pooled session open")
	}
}
