package poller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// portListeners is a hub that counts who listens to the rates and keeps what
// is published.
type portListeners struct {
	listeners int
	published []PortSnapshot
}

func (p *portListeners) TopicSubscriberCount(topic string) int {
	if topic == PortRatesTopic {
		return p.listeners
	}
	return 0
}

func (p *portListeners) Publish(topic string, data any) {
	if topic == PortRatesTopic {
		p.published = append(p.published, data.(PortSnapshot))
	}
}

func rate(dev, iface string, rx int64) PortRate {
	return PortRate{DeviceID: dev, Iface: iface, Type: "ether", Running: true, RxBps: rx, TxBps: rx / 2}
}

func portNames(snap PortSnapshot) []string {
	out := make([]string, 0, len(snap.Ports))
	for _, p := range snap.Ports {
		out = append(out, p.DeviceID+"/"+p.Iface)
	}
	return out
}

// An instance that reads no devices serves the port rates its edges last
// sent: each edge's ports while what it sent still stands, merged and sorted,
// with every time moved onto this instance's clock.
func TestRemotePortsServeWhatTheEdgesSent(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)}
	hub := &portListeners{}
	r := NewRemotePorts(nil, hub, clock.now, nil)

	// Nothing sent yet: the empty snapshot, never a nil list.
	if snap, times := r.SnapshotWithReadTimes(); snap.Ready || snap.TS != nil || snap.Ports == nil || len(snap.Ports) != 0 || len(times) != 0 {
		t.Fatalf("before anything was sent: %+v, %v", snap, times)
	}

	// k1m's clock is ten minutes ahead of this instance's.
	skew := 10 * time.Minute
	edgeNow := clock.now().Add(skew)
	cycle := edgeNow.Add(-2 * time.Second)
	r.PutPorts("k1m", edgeproto.LivePorts{
		Snapshot: PortSnapshot{TS: &cycle, IntervalSeconds: 15, Ready: true, Ports: []PortRate{rate("sw", "ether2", 200), rate("rtr", "ether1", 100)}},
		ReadAt:   map[string]time.Time{"sw": edgeNow.Add(-40 * time.Second), "rtr": edgeNow.Add(-3 * time.Second)},
		SentAt:   edgeNow,
	})
	snap, times := r.SnapshotWithReadTimes()
	if got := portNames(snap); len(got) != 2 || got[0] != "rtr/ether1" || got[1] != "sw/ether2" {
		t.Fatalf("ports = %v, want rtr/ether1 then sw/ether2", got)
	}
	if !snap.Ready || snap.IntervalSeconds != 15 || snap.TS == nil || !snap.TS.Equal(clock.now().Add(-2*time.Second)) {
		t.Errorf("snapshot = %+v, want ready, 15 s, its cycle 2 s ago on this instance's clock", snap)
	}
	if !times["sw"].Equal(clock.now().Add(-40*time.Second)) || !times["rtr"].Equal(clock.now().Add(-3*time.Second)) {
		t.Errorf("read times = %v, want 40 s and 3 s ago on this instance's clock", times)
	}
	if len(hub.published) != 0 {
		t.Errorf("published %d snapshots with nobody listening", len(hub.published))
	}

	// A second edge, read more slowly; and somebody watches now.
	hub.listeners = 1
	clock.set(clock.now().Add(10 * time.Second))
	other := clock.now()
	r.PutPorts("site2", edgeproto.LivePorts{
		Snapshot: PortSnapshot{TS: &other, IntervalSeconds: 60, Ready: true, Ports: []PortRate{rate("ap", "wlan1", 50)}},
		ReadAt:   map[string]time.Time{"ap": other},
		SentAt:   other,
	})
	if len(hub.published) != 1 || len(hub.published[0].Ports) != 3 {
		t.Fatalf("published %d snapshots (%v), want the merged one, once", len(hub.published), hub.published)
	}
	snap = r.Snapshot()
	if got := portNames(snap); len(got) != 3 || got[0] != "ap/wlan1" {
		t.Errorf("ports of both edges = %v", got)
	}
	if snap.IntervalSeconds != 15 || !snap.TS.Equal(other) {
		t.Errorf("merged snapshot = %+v, want the shorter interval and the newer cycle", snap)
	}

	// What an edge sends replaces what it sent before.
	clock.set(clock.now().Add(5 * time.Second))
	again := clock.now()
	r.PutPorts("k1m", edgeproto.LivePorts{
		Snapshot: PortSnapshot{TS: &again, IntervalSeconds: 15, Ready: true, Ports: []PortRate{rate("rtr", "ether1", 900)}},
		ReadAt:   map[string]time.Time{"rtr": again}, SentAt: again,
	})
	snap = r.Snapshot()
	if got := portNames(snap); len(got) != 2 || snap.Ports[1].DeviceID != "rtr" || snap.Ports[1].RxBps != 900 {
		t.Errorf("after k1m sent again: %v (%+v), want its one port at 900", got, snap.Ports)
	}

	// k1m goes quiet: after three of its intervals its rates have expired —
	// site2's, read every minute, stand three minutes.
	clock.set(clock.now().Add(46 * time.Second))
	if got := portNames(r.Snapshot()); len(got) != 1 || got[0] != "ap/wlan1" {
		t.Errorf("46 s after k1m last sent: %v, want site2's port alone", got)
	}
	// site2 sent 51 s ago. At 175 s its rates still stand, at 181 s not.
	clock.set(clock.now().Add(124 * time.Second))
	if got := portNames(r.Snapshot()); len(got) != 1 || got[0] != "ap/wlan1" {
		t.Errorf("175 s after site2 last sent: %v, want its port: three of its 60 s intervals have not passed", got)
	}
	clock.set(clock.now().Add(6 * time.Second))
	if snap := r.Snapshot(); len(snap.Ports) != 0 || snap.Ready || snap.TS != nil {
		t.Errorf("after both went quiet: %+v, want the empty snapshot", snap)
	}
}

// How far the stored minutes reach, on an instance that is sent them: the
// end of the newest one while it is recent, nothing once the edge has gone
// quiet — a chart then ends at the clock and shows the gap.
func TestRemotePortsFlushedThrough(t *testing.T) {
	db := pollerTestDB(t)
	clock := &testClock{t: time.Date(2026, 12, 4, 10, 0, 30, 0, time.UTC)}
	rolled := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	r := NewRemotePorts(db, nil, clock.now, func() time.Time { return rolled })
	if got := r.FlushedThrough(); !got.IsZero() {
		t.Fatalf("no minutes stored: %v, want none", got)
	}
	minute := func(at time.Time) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO device_minutes (device_id, bucket, polled_s) VALUES ('d1', ?, 60)`, at.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	// The minute 09:58 arrived: the history reaches 09:59.
	minute(time.Date(2026, 12, 4, 9, 58, 0, 0, time.UTC))
	clock.set(clock.now().Add(remoteMinutesCache)) // the answer above is remembered that long
	want := time.Date(2026, 12, 4, 9, 59, 0, 0, time.UTC)
	if got := r.FlushedThrough(); !got.Equal(want) {
		t.Fatalf("history reaches %v, want %v", got, want)
	}
	// A minute that arrives now is seen once the remembered answer is old.
	minute(time.Date(2026, 12, 4, 9, 59, 0, 0, time.UTC))
	if got := r.FlushedThrough(); !got.Equal(want) {
		t.Errorf("within %s the answer changed to %v", remoteMinutesCache, got)
	}
	clock.set(clock.now().Add(remoteMinutesCache))
	if got := r.FlushedThrough(); !got.Equal(want.Add(time.Minute)) {
		t.Errorf("history reaches %v, want %v", got, want.Add(time.Minute))
	}
	// Nothing more arrives: after five minutes the history's end is the
	// clock's again.
	clock.set(clock.now().Add(remoteMinutesLag + time.Minute))
	if got := r.FlushedThrough(); !got.IsZero() {
		t.Errorf("%s after the newest minute: %v, want none", remoteMinutesLag+time.Minute, got)
	}
	if got := r.RolledThrough(); !got.Equal(rolled) {
		t.Errorf("rolled through %v, want the rollup's own %v", got, rolled)
	}
	var none *RemotePorts
	if !none.FlushedThrough().IsZero() || !none.RolledThrough().IsZero() || len(none.Snapshot().Ports) != 0 {
		t.Error("a nil source answered something")
	}
}

// The manager of an instance that reads no devices serves what its edges
// send; one that reads them, its own collector.
func TestManagerPortSource(t *testing.T) {
	off := NewManager(pollerTestDB(t), routeros.NewPool(), ws.NewHub(), pollingOffConfig())
	if off.RemotePorts() == nil || off.PortSource() != PortSource(off.RemotePorts()) {
		t.Errorf("polling off: the port source is %T, want what the edges send", off.PortSource())
	}
	cfg := pollingOffConfig()
	cfg.Pollers, cfg.FlowListen = config.PollersLocal, nil
	on := NewManager(pollerTestDB(t), routeros.NewPool(), ws.NewHub(), cfg)
	if on.RemotePorts() != nil || on.PortSource() != PortSource(on.PortStats()) {
		t.Errorf("polling on: the port source is %T, want the collector", on.PortSource())
	}
}

// End to end on central: while the map is watched, what an edge sends turns
// into one topology.traffic message — the link's rate, read on the end the
// edge read last.
func TestTheMapShowsWhatAnEdgeSends(t *testing.T) {
	db := liveDB(t)
	liveDevice(t, db, "a", devclass.C1, "sfp1")
	liveDevice(t, db, "b", devclass.C3, "ether1")
	if err := queries.UpsertLink(db, &queries.Link{ID: "L", DeviceAID: "a", InterfaceA: "sfp1", DeviceBID: "b",
		InterfaceB: "ether1", LinkType: "ethernet", DiscoveredBy: "mndp", Status: "up"}); err != nil {
		t.Fatal(err)
	}
	hub := ws.NewHub()
	go hub.Run()
	remote := NewRemotePorts(db, hub, time.Now, nil)
	c := NewLiveTrafficCollector(db, remote, hub)
	c.watchEvery = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); c.Run(ctx) }()
	defer func() { cancel(); wg.Wait() }()

	send := func(aAge, bAge time.Duration) {
		now := time.Now()
		remote.PutPorts("k1m", edgeproto.LivePorts{
			Snapshot: PortSnapshot{TS: &now, IntervalSeconds: 15, Ready: true, Ports: []PortRate{
				{DeviceID: "a", Iface: "sfp1", Type: "ether", Running: true, RxBps: 80, TxBps: 720},
				{DeviceID: "b", Iface: "ether1", Type: "ether", Running: true, RxBps: 728, TxBps: 88},
			}},
			ReadAt: map[string]time.Time{"a": now.Add(-aAge), "b": now.Add(-bAge)},
			SentAt: now,
		})
	}

	// Nobody watches the map: what the edge sends is kept, and told nobody.
	send(time.Second, time.Second)
	payloads := make(chan LinkTrafficPayload, 4)
	stopWatching := hub.Listen(LiveTrafficTopic, func(v any) { payloads <- v.(LinkTrafficPayload) })
	defer stopWatching()
	waitUntil(t, func() bool { return hub.TopicSubscriberCount(PortRatesTopic) == 1 })
	select {
	case p := <-payloads:
		t.Fatalf("a message with nothing sent since the map was opened: %+v", p)
	case <-time.After(50 * time.Millisecond):
	}

	// b was read 40 s ago, a just now: the link is read on a.
	send(time.Second, 40*time.Second)
	select {
	case p := <-payloads:
		if p.Source != SourceSnapshot || len(p.Links) != 1 {
			t.Fatalf("payload = %+v", p)
		}
		if l := p.Links[0]; l.DeviceID != "a" || l.RxBps != 80 || l.TxBps != 720 {
			t.Errorf("link = %+v, want it read on a, the fresher end", l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no topology.traffic message after an edge sent its rates")
	}
}
