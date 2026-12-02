package poller

import (
	"context"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/centraljobs"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/topology"
	"github.com/mikrotik-nms/backend/internal/ws"

	ros "github.com/go-routeros/routeros/v3"
)

// The counters loop's first cycle — and its first flush, whose minutes the
// hourly rollups read — comes after the startup catch-up, as when the
// catch-up ran on the loop's own goroutine: Run waits for it, whether the
// scheduler or the loop gets to it first. Here a writer holds the database,
// so the catch-up cannot end; a loop that did not wait for it would be in its
// startup delay already, and return as soon as it is stopped.
func TestTheCountersLoopWaitsForTheStartupCatchUp(t *testing.T) {
	db := pollerTestDB(t)
	m := NewManager(db, routeros.NewPool(), ws.NewHub(), &config.Config{Pollers: config.PollersLocal,
		HealthInterval: 30 * time.Second, TopologyInterval: time.Minute, NetworkHealthInterval: time.Minute,
		RetentionInterval: time.Hour})

	writer, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	held := true
	release := func() {
		if held {
			held = false
			if _, err := writer.ExecContext(context.Background(), "ROLLBACK"); err != nil {
				t.Error(err)
			}
		}
	}
	defer release()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.jobs.Run(ctx)
	done := make(chan struct{})
	go func() { m.portStats.Run(ctx); close(done) }()
	time.Sleep(50 * time.Millisecond) // both started; the catch-up waits for the writer
	cancel()
	select {
	case <-done:
		t.Fatal("the counters loop went on before the startup catch-up had finished")
	case <-time.After(300 * time.Millisecond):
	}
	release()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the counters loop did not go on once the catch-up could finish")
	}
	if m.PortStats().RolledThrough().IsZero() {
		t.Error("the startup catch-up did not run")
	}
}

// onCommand is a scripted device that calls on before it answers a command.
type onCommand struct {
	*fakeRunner
	on func(command string)
}

func (o onCommand) Run(command string, args ...string) (*ros.Reply, error) {
	o.on(command)
	return o.fakeRunner.Run(command, args...)
}

// The topology pass a tick triggers judges the gateway attachment on that
// tick's own device list, as when it ran inline at the end of the tick: a
// switch the health loop marks offline while the tick reads the router still
// holds the gateway for that tick's pass.
func TestTheTopologyPassJudgesTheTicksDevices(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "r1", Identity: "a-router", Address: "192.0.2.1"})
	mustCreateDevice(t, db, &queries.Device{ID: "sw1", Identity: "b-switch", Address: "192.0.2.2"})
	const gwIP, gwMAC = "10.0.0.1", "02:00:00:00:AA:01"
	if err := queries.UpsertMACLookup(db, &queries.MACLookup{MACAddress: gwMAC, IPAddress: gwIP, Source: "arp"}, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	m, clock, _ := topoTestManager(t, db, nil)
	if err := queries.UpsertPortHosts(db, "sw1", []queries.PortHost{{InterfaceName: "ether5", MACAddress: gwMAC}},
		clock.now().Add(-2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	r1 := &fakeRunner{byCmd: map[string]fakeReply{
		"/ip/neighbor/print": rep(),
		"/ip/route/print":    rep(map[string]string{"active": "true", "dst-address": "0.0.0.0/0", "gateway": gwIP, "immediate-gw": gwIP + "%ether1"}),
	}}
	router := onCommand{r1, func(command string) {
		if command == "/ip/neighbor/print" { // the health loop, meanwhile
			if _, err := db.Exec(`UPDATE devices SET status = 'offline' WHERE id = 'sw1'`); err != nil {
				t.Fatal(err)
			}
		}
	}}
	sw1 := topoRunner()
	m.topoReads.exec = execFunc(func(id string) routeros.Runner {
		switch id {
		case "r1":
			return router
		case "sw1":
			return sw1
		}
		return nil
	})

	m.pollTopology(context.Background())
	if n := r1.countCalls("/ip/route/print"); n != 1 {
		t.Fatalf("the router's default routes were read %d times, want once", n)
	}
	ups, err := queries.ListDeviceUplinks(db, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var hosts []queries.DeviceUplink
	for _, u := range ups {
		if u.Kind == "gateway-host" {
			hosts = append(hosts, queries.DeviceUplink{DeviceID: u.DeviceID, Interface: u.Interface, GatewayIP: u.GatewayIP})
		}
	}
	if want := (queries.DeviceUplink{DeviceID: "sw1", Interface: "ether5", GatewayIP: gwIP}); len(hosts) != 1 || hosts[0] != want {
		t.Errorf("gateway-host rows after the tick = %+v, want %+v: the pass judged a device list other than the tick's", hosts, want)
	}
}

// The topology pass runs after the tick's reads, in the same tick: a link
// the first tick's neighbor reads bring is in the links table, and in the
// graph the tick publishes, at the end of that very tick — not a floor later.
func TestTheTopologyPassFollowsTheTicksReads(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "a", Identity: "a", Address: "192.0.2.1"})
	mustCreateDevice(t, db, &queries.Device{ID: "b", Identity: "b", Address: "192.0.2.2"})
	a := topoRunner()
	a.byCmd["/ip/neighbor/print"] = rep(map[string]string{"interface": "ether1", "address": "192.0.2.2",
		"mac-address": "02:00:00:00:00:02", "identity": "b", "interface-name": "ether2", "discovered-by": "mndp"})
	m, _, _ := topoTestManager(t, db, map[string]*fakeRunner{"a": a, "b": topoRunner()})
	var graphs []*topology.Graph
	m.hub.Listen("topology.update", func(v any) { graphs = append(graphs, v.(*topology.Graph)) })

	m.pollTopology(context.Background())
	if n := a.countCalls("/ip/neighbor/print"); n != 1 {
		t.Fatalf("a's neighbors were read %d times in the first tick, want once", n)
	}
	links, err := queries.ListLinks(db)
	if err != nil || len(links) != 1 || links[0].DeviceAID != "a" || links[0].DeviceBID != "b" {
		t.Errorf("links after the first tick = %+v (err %v), want a–b from the tick's neighbor read", links, err)
	}
	edge := false
	if len(graphs) == 1 {
		for _, e := range graphs[0].Edges {
			edge = edge || (e.Data.Source == "a" && e.Data.Target == "b")
		}
	}
	if len(graphs) != 1 || !edge {
		t.Errorf("the first tick published %d graphs, edge a–b in it: %v; want one graph with the edge", len(graphs), edge)
	}
}

// With polling off the topology pass is never more frequent than the
// topology loop's tick makes it with polling on: a topology floor set below
// the tick in the environment means one pass per tick, not one per floor.
func TestThePollingOffTopologyPassKeepsToTheTick(t *testing.T) {
	noDeviceIO(t)
	cfg := pollingOffConfig()
	cfg.TopologyInterval, cfg.EnvLocked = 50*time.Millisecond, map[string]bool{"topology_interval": true}
	m := NewManager(pollerTestDB(t), routeros.NewPool(), ws.NewHub(), cfg)
	t0 := time.Date(2026, 3, 2, 0, 10, 0, 0, time.UTC)
	clock := &testClock{t: t0}
	m.now = clock.now
	m.jobs.Step(context.Background(), t0)
	first := t0.Add(topologyFirstRun)
	clock.set(first)
	m.jobs.Step(context.Background(), first)
	st := jobStatus(m)[centraljobs.JobTopology]
	if st.Runs != 1 || !st.Next.Equal(first.Add(pollerTick)) {
		t.Errorf("topology pass: %d runs, next at +%v; want one run and the next a tick (%v) later, at +%v",
			st.Runs, st.Next.Sub(t0), pollerTick, first.Add(pollerTick).Sub(t0))
	}
}
