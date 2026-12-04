package edgelink

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// liveKept is central's sink for live data: it keeps what it was sent.
type liveKept struct {
	mu   sync.Mutex
	got  []edgeproto.LivePorts
	from []string
}

func (k *liveKept) PutPorts(edge string, live edgeproto.LivePorts) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.got, k.from = append(k.got, live), append(k.from, edge)
}

func (k *liveKept) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.got)
}

func (k *liveKept) last() edgeproto.LivePorts {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.got[len(k.got)-1]
}

// runLive drives up.RunLive with a scripted clock, as run drives Run.
func runLive(t *testing.T, up *Uplink, step func(n int, d time.Duration) bool) (waits []time.Duration) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up.sleep = func(_ context.Context, d time.Duration) bool {
		waits = append(waits, d)
		if !step(len(waits), d) {
			cancel()
			return false
		}
		return true
	}
	done := make(chan struct{})
	go func() { up.RunLive(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RunLive did not stop")
	}
	return waits
}

// liveLink is a link whose central takes live data into kept.
func liveLink(t *testing.T) (*link, *liveKept) {
	t.Helper()
	l := newLink(t, nil)
	kept := &liveKept{}
	l.live = kept
	l.listen()
	l.up.url = l.srv.URL
	return l, kept
}

func snapshotAt(ts time.Time, rx int64) edgeproto.LivePorts {
	return edgeproto.LivePorts{
		Snapshot: edgeproto.PortSnapshot{TS: &ts, IntervalSeconds: 15, Ready: true,
			Ports: []edgeproto.PortRate{{DeviceID: "sw", Iface: "ether1", Type: "ether", Running: true, RxBps: rx}}},
		ReadAt: map[string]time.Time{"sw": ts},
	}
}

// The live port snapshot goes to central when it has changed, unchanged only
// as a keep-alive, and never queued: what was not sent while central was away
// is replaced by what there is when it is back.
func TestLivePortsAreSentWhenTheyChange(t *testing.T) {
	l, kept := liveLink(t)
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	l.up.now = func() time.Time { return now }
	var mu sync.Mutex
	have := edgeproto.LivePorts{Snapshot: edgeproto.PortSnapshot{Ports: []edgeproto.PortRate{}}} // nothing read yet
	l.up.UseLivePorts(func() edgeproto.LivePorts { mu.Lock(); defer mu.Unlock(); return have })
	set := func(live edgeproto.LivePorts) { mu.Lock(); have = live; mu.Unlock() }
	sent := func(step, want int) {
		t.Helper()
		if got := kept.count(); got != want {
			t.Errorf("before wait %d central has %d snapshots, want %d", step, got, want)
		}
	}
	t1, t2, t3, t4 := now.Add(time.Second), now.Add(16*time.Second), now.Add(31*time.Second), now.Add(46*time.Second)
	waits := runLive(t, l.up, func(n int, _ time.Duration) bool {
		switch n {
		case 2: // nothing was read yet: nothing was sent. Now there is a snapshot.
			sent(n, 0)
			set(snapshotAt(t1, 100))
		case 3: // sent, with the edge's clock on it
			sent(n, 1)
			if got := kept.last(); !got.SentAt.Equal(now) || got.Snapshot.Ports[0].RxBps != 100 {
				t.Errorf("central got %+v, want the snapshot stamped %v", got, now)
			}
			now = now.Add(liveEvery)
		case 4: // unchanged: not sent again — until the keep-alive is due
			sent(n, 1)
			now = now.Add(liveKeepAlive)
		case 5:
			sent(n, 2)
			set(snapshotAt(t2, 200))
		case 6: // changed: sent. Central goes away, and the rates move on twice.
			sent(n, 3)
			l.away.Store(true)
			set(snapshotAt(t3, 300))
		case 7:
			sent(n, 3)
			set(snapshotAt(t4, 400))
			l.away.Store(false)
		case 8: // back: the newest is sent, the one in between is not
			sent(n, 4)
			if got := kept.last(); got.Snapshot.Ports[0].RxBps != 400 {
				t.Errorf("after central was away it got %+v, want the newest snapshot", got.Snapshot.Ports)
			}
			return false
		}
		return true
	})
	if !slices.Equal(waits, slices.Repeat([]time.Duration{liveEvery}, 8)) {
		t.Errorf("waits = %v, want %v each", waits, liveEvery)
	}
	if kept.from[0] != "k1m" {
		t.Errorf("central got the snapshot as edge %q's", kept.from[0])
	}
	// Live data is no record: nothing of it is in the outbox or the stream.
	if n := count(t, l.edge, "edge_outbox"); n != 0 {
		t.Errorf("%d records in the outbox after live snapshots", n)
	}
}

// A central that takes no live data — an older release — is asked again
// much later, not every few seconds; and an edge without a source sends
// nothing at all.
func TestLivePortsAreNotPressedOnACentralThatTakesNone(t *testing.T) {
	l := newLink(t, nil) // its central has no live endpoint
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	l.up.now = func() time.Time { return now }
	before := l.posts.Load()
	if waits := runLive(t, l.up, func(int, time.Duration) bool { return true }); len(waits) != 0 || l.posts.Load() != before {
		t.Fatalf("an uplink without a source waited %v and sent %d requests", waits, l.posts.Load()-before)
	}
	l.up.UseLivePorts(func() edgeproto.LivePorts { return snapshotAt(now, 100) })
	waits := runLive(t, l.up, func(n int, _ time.Duration) bool { return n < 3 })
	if want := []time.Duration{liveEvery, liveNotTaken, liveNotTaken}; !slices.Equal(waits, want) {
		t.Errorf("waits = %v, want %v: after each 404, a long pause", waits, want)
	}
}
