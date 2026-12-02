package poller

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// newWifiUnderTest is the wifi tracker on the monolith's seams over db and
// hub, on clock, reading runners, with the per-class cadence and no jitter.
func newWifiUnderTest(t *testing.T, db *sql.DB, hub *ws.Hub, clock *testClock, runners map[string]*fakeRunner) *WifiTracker {
	t.Helper()
	seams := monolithSeams(db, nil, hub, NewCadence(db, nil), clock.now)
	seams.Exec = scriptedExec(runners)
	return newWifiOn(seams, clock)
}

// newWifiOn is the wifi tracker on seams, on clock, with no jitter.
func newWifiOn(seams Seams, clock *testClock) *WifiTracker {
	wt := NewWifiTracker(seams, 30*time.Second, clock.now)
	wt.clock = newTierClock(NewScheduleRegistry())
	wt.clock.phase = noJitter
	return wt
}

// heardWifi records what is published on wifi.event.
type heardWifi struct {
	mu     sync.Mutex
	events []map[string]any
}

func listenWifi(t *testing.T, hub *ws.Hub) *heardWifi {
	t.Helper()
	h := &heardWifi{}
	t.Cleanup(hub.Listen("wifi.event", func(d any) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.events = append(h.events, d.(map[string]any))
	}))
	return h
}

// take returns what was heard since the last take, sorted by mac and event
// (one read's joins come in the order of a Go map).
func (h *heardWifi) take() []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.events
	h.events = nil
	sort.SliceStable(out, func(i, j int) bool {
		return fmt.Sprint(out[i]["mac"], out[i]["event"]) < fmt.Sprint(out[j]["mac"], out[j]["event"])
	})
	return out
}

// wifiRows are the wifi_history rows, without id and recorded_at, sorted.
func wifiRows(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT mac_address, ip_address, host_name, ap_name, ssid, band, channel, signal,
		tx_rate, rx_rate, event, controller_id, source, reason FROM wifi_history`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var f [14]string
		ptrs := make([]any, len(f))
		for i := range f {
			ptrs[i] = &f[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s ip=%s host=%s ap=%s ssid=%s band=%s ch=%s sig=%s tx=%s rx=%s %s ctl=%s src=%s reason=%s",
			f[0], f[1], f[2], f[3], f[4], f[5], f[6], f[7], f[8], f[9], f[10], f[11], f[12], f[13]))
	}
	sort.Strings(out)
	return out
}

const (
	wifiX = "02:00:00:00:E0:01"
	wifiY = "02:00:00:00:E0:02"
	wifiZ = "02:00:00:00:E0:03"
)

// What the tracker records and tells the browsers, tick by tick, on a C3
// controller (read every 30 s): joins from the first registration read
// (named and addressed from the client cache, else the registration's
// last-ip), a log join, a redundant connect, a log roam, a log disconnect
// the registration read suppresses, a reconnect within one read, a log leave
// the read confirms (named by the cache as it stands then), the client cache
// refreshed for a known client with a last-ip, and the absence net's leave
// after 10 of the controller's reads.
func TestWifiTrackerEventsAndNotices(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"ctl": devclass.C3})
	if err := queries.UpsertMACLookup(db, &queries.MACLookup{MACAddress: wifiX, IPAddress: "192.0.2.10", DNSName: "x.example", Source: "arp"}, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	ctl := wifiController()
	g := &growingLog{f: ctl}
	g.add("11:59:00", "wireless,info", wifiX+"@wifi1(lab) connected, signal strength -60") // history: primes the cursor
	reg := func(mac, ap, lastIP string) map[string]string {
		r := map[string]string{"mac-address": mac, "interface": ap, "ssid": "lab", "signal": "-60", "band": "5ghz-ax"}
		if lastIP != "" {
			r["last-ip"] = lastIP
		}
		return r
	}
	const regCmd = "/interface/wifi/registration-table/print"
	ctl.byCmd[regCmd] = rep(reg(wifiX, "wifi1", ""), reg(wifiY, "wifi1", "192.0.2.20"))
	hub := ws.NewHub()
	heard := listenWifi(t, hub)
	clock := &testClock{t: at(12, 0, 0)}
	wt := newWifiUnderTest(t, db, hub, clock, map[string]*fakeRunner{"ctl": ctl})
	tick := func(h, m, s int) {
		clock.set(at(h, m, s))
		wt.poll(context.Background())
	}
	notice := func(mac, ap, event, prevAP, signal, source string, ts string, reason string) map[string]any {
		n := map[string]any{"mac": mac, "ap": ap, "event": event, "signal": signal, "source": source, "time": ts}
		if event != "leave" {
			n["prev_ap"] = prevAP
		}
		if reason != "" {
			n["reason"] = reason
		}
		return n
	}
	check := func(when string, wantRows []string, wantNotices []map[string]any) {
		t.Helper()
		if got := wifiRows(t, db); !reflect.DeepEqual(got, wantRows) {
			t.Fatalf("%s: wifi_history =\n  %s\nwant\n  %s", when, joinLines(got), joinLines(wantRows))
		}
		if got := heard.take(); !reflect.DeepEqual(got, wantNotices) {
			t.Fatalf("%s: wifi.event notices =\n  %v\nwant\n  %v", when, got, wantNotices)
		}
	}

	tick(12, 0, 0)
	rows := []string{
		wifiX + " ip=192.0.2.10 host=x.example ap=wifi1 ssid=lab band=5ghz-ax ch= sig=-60 dBm tx= rx= join ctl=ctl src=snapshot reason=",
		wifiY + " ip=192.0.2.20 host= ap=wifi1 ssid=lab band=5ghz-ax ch= sig=-60 dBm tx= rx= join ctl=ctl src=snapshot reason=",
	}
	check("the first read", rows, []map[string]any{
		notice(wifiX, "wifi1", "join", "", "-60 dBm", "snapshot", "2026-09-28T12:00:00Z", ""),
		notice(wifiY, "wifi1", "join", "", "-60 dBm", "snapshot", "2026-09-28T12:00:00Z", ""),
	})
	if m, err := queries.GetMACLookup(db, wifiY); err == nil {
		t.Fatalf("a new client's join wrote the client cache: %+v", m)
	}

	g.add("12:01:50", "wireless,info", wifiZ+"@apA(lab) connected, signal strength -50")
	g.add("12:01:51", "wireless,info", wifiZ+"@apA(lab) connected, signal strength -51") // redundant
	g.add("12:01:52", "wireless,info", wifiX+"@wifi1(lab) roamed to "+wifiX+"@apB(lab), signal strength -55")
	g.add("12:01:53", "wireless,info", wifiY+"@wifi1(lab) disconnected, connection lost, signal strength -70") // suppressed
	ctl.byCmd[regCmd] = rep(reg(wifiX, "apB", ""), reg(wifiY, "wifi1", "192.0.2.21"), reg(wifiZ, "apA", ""))
	tick(12, 2, 0) // the controller's next log read (C3: 2 min)
	rows = append(rows,
		wifiZ+" ip= host= ap=apA ssid=lab band= ch= sig=-50 tx= rx= join ctl=ctl src=log reason=",
		wifiX+" ip=192.0.2.10 host=x.example ap=apB ssid=lab band= ch= sig=-55 tx= rx= roam ctl=ctl src=log reason=",
	)
	sort.Strings(rows)
	check("the log join and roam", rows, []map[string]any{
		notice(wifiX, "apB", "roam", "wifi1", "-55", "log", "2026-09-28T12:02:00Z", ""),
		notice(wifiZ, "apA", "join", "", "-50", "log", "2026-09-28T12:02:00Z", ""),
	})
	m, err := queries.GetMACLookup(db, wifiY)
	if err != nil || m.Source != "wifi" || m.IPAddress != "192.0.2.21" || m.DeviceName != "ctl" || m.AP != "wifi1" ||
		m.SSID != "lab" || m.Band != "5ghz-ax" || m.Signal != "-60 dBm" {
		t.Fatalf("client cache of a known client with a last-ip = %+v, %v", m, err)
	}

	// The cache names Z by the time it leaves.
	if err := queries.UpsertMACLookup(db, &queries.MACLookup{MACAddress: wifiZ, IPAddress: "192.0.2.30", HostName: "z-host", Source: "dhcp"}, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	g.add("12:03:50", "wireless,info", wifiZ+"@apA(lab) disconnected, connection lost, signal strength -80")
	g.add("12:03:51", "wireless,info", wifiY+"@wifi1(lab) disconnected, signal strength -70")
	g.add("12:03:52", "wireless,info", wifiY+"@wifi1(lab) connected, signal strength -61") // a transient reconnect
	ctl.byCmd[regCmd] = rep(reg(wifiY, "wifi1", ""))                                       // X and Z are gone
	tick(12, 4, 0)
	rows = append(rows, wifiZ+" ip=192.0.2.30 host=z-host ap=apA ssid=lab band= ch= sig=-80 tx= rx= leave ctl= src=log reason=connection lost")
	sort.Strings(rows)
	check("the log leave", rows, []map[string]any{
		notice(wifiZ, "apA", "leave", "", "-80", "log", "2026-09-28T12:04:00Z", "connection lost"),
	})

	// X has no leave in the log: the absence net lets it go after 10 of
	// the controller's reads (5 min at 30 s).
	for s := 4*60 + 30; s <= 10*60; s += 30 {
		tick(12, s/60, s%60)
		if s == 8*60+30 {
			check("before the grace", rows, nil)
		}
	}
	rows = append(rows, wifiX+" ip=192.0.2.10 host=x.example ap=apB ssid=lab band= ch= sig=-60 dBm tx= rx= leave ctl= src=absence reason=")
	sort.Strings(rows)
	check("the absence leave", rows, []map[string]any{
		notice(wifiX, "apB", "leave", "", "-60 dBm", "absence", "2026-09-28T12:09:00Z", ""),
	})
}

// After a restart the tracker resumes the clients wifi_history last placed on
// an access point: a client still listed is not joined again, one whose last
// row is a leave is joined anew, and a restored client gone from every read
// leaves through the absence net under its stored controller.
func TestWifiTrackerRestoresClientPositions(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"ctl": devclass.C3})
	for _, e := range []queries.WifiHistoryEntry{
		{MACAddress: wifiX, APName: "wifi1", SSID: "lab", Event: "join", ControllerID: "ctl", Source: "log"},
		{MACAddress: wifiY, APName: "wifi1", SSID: "lab", Event: "leave", Source: "log"},
		{MACAddress: wifiZ, APName: "wifi2", SSID: "lab", Event: "join", ControllerID: "ctl", Source: "snapshot"},
	} {
		if err := queries.InsertWifiHistory(db, &e); err != nil {
			t.Fatal(err)
		}
	}
	ctl := wifiController(wifiX, wifiY)
	hub := ws.NewHub()
	heard := listenWifi(t, hub)
	clock := &testClock{t: at(12, 0, 0)}
	wt := newWifiUnderTest(t, db, hub, clock, map[string]*fakeRunner{"ctl": ctl})
	restoreWifi(wt)
	for s := 0; s <= 6*60; s += 30 {
		clock.set(at(12, s/60, s%60))
		wt.poll(context.Background())
	}
	var got []string
	for _, n := range heard.take() {
		got = append(got, fmt.Sprint(n["mac"], " ", n["event"], " ", n["source"], " ", n["ap"]))
	}
	want := []string{wifiY + " join snapshot wifi1", wifiZ + " leave absence wifi2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("events after the restart = %q, want %q", got, want)
	}
}

func joinLines(ls []string) string {
	out := ""
	for i, l := range ls {
		if i > 0 {
			out += "\n  "
		}
		out += l
	}
	return out
}

// restoreWifi is what Run does first: the tracker resumes its clients.
func restoreWifi(wt *WifiTracker) { wt.restore() }

// A logged disconnect followed in the same read by a connect to another
// access point is a leave and then a roam from the first one.
func TestWifiTrackerDisconnectThenConnectElsewhereIsARoam(t *testing.T) {
	db := pollerTestDB(t)
	classFleet(t, db, map[string]devclass.Class{"ctl": devclass.C3})
	ctl := wifiController(wifiY)
	g := &growingLog{f: ctl}
	g.add("11:59:00", "wireless,info", "router started")
	hub := ws.NewHub()
	heard := listenWifi(t, hub)
	clock := &testClock{t: at(12, 0, 0)}
	wt := newWifiUnderTest(t, db, hub, clock, map[string]*fakeRunner{"ctl": ctl})
	wt.poll(context.Background()) // Y joins on wifi1 from the snapshot
	heard.take()

	g.add("12:01:50", "wireless,info", wifiY+"@wifi1(lab) disconnected, connection lost, signal strength -70")
	g.add("12:01:51", "wireless,info", wifiY+"@apB(lab) connected, signal strength -52")
	clock.set(at(12, 2, 0))
	wt.poll(context.Background())
	var got []string
	for _, n := range heard.events {
		got = append(got, fmt.Sprint(n["event"], " ", n["source"], " ", n["ap"], " prev=", n["prev_ap"], " reason=", n["reason"]))
	}
	want := []string{"leave log wifi1 prev=<nil> reason=connection lost", "roam log apB prev=wifi1 reason=<nil>"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("notices = %q, want %q", got, want)
	}
	if rows := wifiRows(t, db); len(rows) != 3 {
		t.Fatalf("wifi_history = %q, want the join, the leave and the roam", rows)
	}
}
