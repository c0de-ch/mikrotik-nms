package poller

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	ros "github.com/go-routeros/routeros/v3"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// cancelAfter is a runner that cancels a context after its registration
// print: the loop is being stopped mid-tick.
type cancelAfter struct {
	*fakeRunner
	cancel context.CancelFunc
}

func (c cancelAfter) Run(command string, args ...string) (*ros.Reply, error) {
	r, err := c.fakeRunner.Run(command, args...)
	if strings.HasSuffix(command, "/registration-table/print") {
		c.cancel()
	}
	return r, err
}

// A tick stopped between two controllers still stores what the first one's
// log told: the history it read is not lost to the shutdown.
func TestWifiTrackerStoresWhatWasReadWhenStopped(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"a": devclass.C3, "b": devclass.C3})
	a, b := wifiController(), wifiController()
	g := &growingLog{f: a}
	g.add("11:59:00", "wireless,info", "router started")
	clock := &testClock{t: at(12, 0, 0)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seams := monolithSeams(db, nil, nil, NewCadence(db, nil), clock.now)
	armed := false
	seams.Exec = execFunc(func(id string) routeros.Runner {
		switch {
		case id == "a" && armed:
			return cancelAfter{fakeRunner: a, cancel: cancel}
		case id == "a":
			return a
		case id == "b":
			return b
		}
		return nil
	})
	wt := newWifiOn(seams, clock)
	wt.poll(context.Background()) // primes the log cursors

	g.add("12:01:50", "wireless,info", wifiZ+"@apA(lab) connected, signal strength -50")
	clock.set(at(12, 2, 0))
	armed = true
	wt.poll(ctx)
	if got := wifiEvents(t, db, "join"); got[wifiZ] != "log" {
		t.Fatalf("joins after a stopped tick = %v, want Z's logged join stored", got)
	}
	if n := b.countCalls("/interface/wifi/registration-table/print"); n != 1 {
		t.Fatalf("the second controller was read %d times, want once: the stopped tick reads no more", n)
	}
}

// recordWifiEmits puts a recording sink in front of wt's.
func recordWifiEmits(wt *WifiTracker) *healthSink {
	s := &healthSink{inner: wt.sink}
	wt.sink = s
	return s
}

// A controller's registration read is an Emit of its own, right after the
// read: the clients it lists are on the network. The tick's history — the
// joins, roams and leaves, the client cache refreshes — is one Emit at the end
// of the tick; a tick with nothing to report emits nothing.
func TestWifiTrackerEmitsEachReadAndTheTicksHistory(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"ap1": devclass.C3, "ap2": devclass.C3})
	ap1 := wifiController(wifiX)
	ap2 := wifiController(wifiY)
	ap2.byCmd["/interface/wifi/registration-table/print"] = rep(
		map[string]string{"mac-address": wifiY, "interface": "wifi1", "ssid": "lab", "signal": "-60", "last-ip": "192.0.2.20"})
	clock := &testClock{t: at(12, 0, 0)}
	wt := newWifiUnderTest(t, db, ws.NewHub(), clock, map[string]*fakeRunner{"ap1": ap1, "ap2": ap2})
	sink := recordWifiEmits(wt)

	wt.poll(context.Background())
	want := [][]edgeproto.Kind{
		{edgeproto.KindWifiRegistrationsSeen},
		{edgeproto.KindWifiRegistrationsSeen},
		{edgeproto.KindWifiEvent, edgeproto.KindWifiEvent},
	}
	if !reflect.DeepEqual(sink.emits, want) {
		t.Fatalf("emits of the first tick = %v\nwant %v", sink.emits, want)
	}

	// Nothing due: nothing to report.
	sink.emits = nil
	clock.set(at(12, 0, 10))
	wt.poll(context.Background())
	if len(sink.emits) != 0 {
		t.Fatalf("a tick that read nothing emitted %v", sink.emits)
	}

	// The next reads: still listed, Y refreshed in the client cache (it has
	// a last-ip); X has none.
	clock.set(at(12, 0, 30))
	wt.poll(context.Background())
	want = [][]edgeproto.Kind{
		{edgeproto.KindWifiRegistrationsSeen},
		{edgeproto.KindWifiRegistrationsSeen},
		{edgeproto.KindWifiClientSeen},
	}
	if !reflect.DeepEqual(sink.emits, want) {
		t.Fatalf("emits of the second reads = %v\nwant %v", sink.emits, want)
	}

	// A read that lists nobody marks nobody.
	sink.emits = nil
	setRegistrations(ap1)
	setRegistrations(ap2)
	clock.set(at(12, 1, 0))
	wt.poll(context.Background())
	if len(sink.emits) != 0 {
		t.Fatalf("reads listing nobody emitted %v (the absence net waits 10 reads)", sink.emits)
	}
}

// When the tick's history cannot be stored, what the tick moved on is put
// back: the next tick reports the snapshot join again, the absence net's
// leave again, and the presence mark of a read is not held back by it.
func TestWifiTrackerKeepsItsStateWhenTheEmitFails(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"ap": devclass.C3})
	ap := wifiController(wifiX)
	clock := &testClock{t: at(12, 0, 0)}
	hub := ws.NewHub()
	heard := listenWifi(t, hub)
	wt := newWifiUnderTest(t, db, hub, clock, map[string]*fakeRunner{"ap": ap})
	sink := recordWifiEmits(wt)

	sink.fail = 1 // the read's presence mark
	wt.poll(context.Background())
	if got := wifiEvents(t, db, "join"); got[wifiX] != "snapshot" {
		t.Fatalf("joins = %v: a failed presence mark held back the tick's history", got)
	}
	heard.take()

	// X leaves; at its tenth missing read the leave cannot be stored.
	setRegistrations(ap)
	ts := at(12, 0, 30)
	for ; ; ts = ts.Add(30 * time.Second) {
		clock.set(ts)
		if ts.Equal(at(12, 5, 30)) {
			sink.fail = 1
		}
		wt.poll(context.Background())
		if ts.Equal(at(12, 5, 30)) {
			break
		}
	}
	if got := wifiEvents(t, db, "leave"); len(got) != 0 {
		t.Fatalf("leaves after a failed Emit = %v", got)
	}
	if n := len(heard.take()); n != 0 {
		t.Fatalf("%d notices of a history that was not stored", n)
	}
	clock.set(ts.Add(30 * time.Second))
	wt.poll(context.Background())
	if got := wifiEvents(t, db, "leave"); got[wifiX] != "absence" {
		t.Fatalf("leaves after the next tick = %v, want X's absence leave reported again", got)
	}
	if n := len(heard.take()); n != 1 {
		t.Fatalf("notices of the stored leave = %d, want 1", n)
	}

	// A new client's join that cannot be stored is reported by the next
	// read of its controller.
	setRegistrations(ap, wifiY)
	sink.fail = 2 // the read's presence mark and the history
	clock.set(ts.Add(60 * time.Second))
	wt.poll(context.Background())
	if got := wifiEvents(t, db, "join"); got[wifiY] != "" {
		t.Fatalf("joins = %v: Y's join was stored by a failed Emit", got)
	}
	clock.set(ts.Add(90 * time.Second))
	wt.poll(context.Background())
	if got := wifiEvents(t, db, "join"); got[wifiY] != "snapshot" {
		t.Fatalf("joins after the next read = %v, want Y's join reported again", got)
	}
}

// A logged join whose Emit fails puts the client back to unknown — the
// controller's next registration read joins it from the snapshot — and its
// fingerprint is forgotten with it; the log line is not read again.
func TestWifiTrackerForgetsALoggedEventThatWasNotStored(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"ap": devclass.C3})
	ap := wifiController()
	g := &growingLog{f: ap}
	g.add("11:59:00", "wireless,info", "router started")
	clock := &testClock{t: at(12, 0, 0)}
	wt := newWifiUnderTest(t, db, ws.NewHub(), clock, map[string]*fakeRunner{"ap": ap})
	sink := recordWifiEmits(wt)
	wt.poll(context.Background())

	g.add("12:01:50", "wireless,info", wifiZ+"@apA(lab) connected, signal strength -50")
	setRegistrations(ap, wifiZ)
	sink.fail = 2 // the read's presence mark and the history
	clock.set(at(12, 2, 0))
	wt.poll(context.Background())
	if _, known := wt.clients[wifiZ]; known {
		t.Fatal("a client whose logged join was not stored is still known")
	}
	if len(wt.seenLogs["ap"]) != 0 {
		t.Fatalf("fingerprints of a log read that was not stored: %v", wt.seenLogs["ap"])
	}
	clock.set(at(12, 2, 30))
	wt.poll(context.Background())
	if got := wifiEvents(t, db, "join"); got[wifiZ] != "snapshot" {
		t.Fatalf("joins = %v, want Z joined from the next registration read", got)
	}

	// Z's logged leave cannot be stored: Z is back as it was before that
	// tick — on wifi1, no pending leave, not yet missed.
	g.add("12:03:50", "wireless,info", wifiZ+"@wifi1(lab) disconnected, connection lost, signal strength -80")
	setRegistrations(ap)
	sink.fail = 1 // the history (a read listing nobody marks nobody)
	clock.set(at(12, 4, 0))
	wt.poll(context.Background())
	if c := wt.clients[wifiZ]; c == nil || c.PendingLeave != nil || c.AP != "wifi1" || c.Signal != "-60 dBm" || !c.AbsentSince.IsZero() {
		t.Fatalf("Z after a leave that was not stored = %+v, want it as before the tick", c)
	}
	if got := wifiEvents(t, db, "leave"); len(got) != 0 {
		t.Fatalf("leaves = %v after a failed Emit", got)
	}
}

// The tracker resumes from State; a State that cannot be read leaves it
// starting with no clients.
func TestWifiTrackerResumesFromState(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"ap": devclass.C3})
	clock := &testClock{t: at(12, 0, 0)}
	seams := monolithSeams(db, nil, nil, NewCadence(db, nil), clock.now)
	seams.Exec = scriptedExec(map[string]*fakeRunner{"ap": wifiController()})
	seams.State = stubState{wifi: []edgeproto.WifiClientPosition{{MAC: wifiX, AP: "wifi1", ControllerID: "ap"}}}
	wt := newWifiOn(seams, clock)
	wt.restore()
	if c := wt.clients[wifiX]; c == nil || c.AP != "wifi1" || c.Controller != "ap" {
		t.Fatalf("restored client = %+v, want X on wifi1 of ap", c)
	}

	seams.State = failingWifiState{}
	wt = newWifiOn(seams, clock)
	wt.restore()
	if len(wt.clients) != 0 {
		t.Fatalf("clients restored from a State that failed: %v", wt.clients)
	}
}

// failingWifiState is a StateSource whose wifi clients cannot be read.
type failingWifiState struct{ stubState }

func (failingWifiState) WifiClients() ([]edgeproto.WifiClientPosition, error) {
	return nil, errors.New("planted: no such table")
}
