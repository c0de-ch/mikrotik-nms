package ingest

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

func wifiEvent(mac string, at time.Time, e edgeproto.WifiEvent) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindWifiEvent, Subject: mac, ObservedAt: at, Body: e}
}

func wifiHistoryRows(t *testing.T, db *sql.DB) []string {
	return tableRows(t, db, `SELECT mac_address, ip_address, host_name, ap_name, ssid, band, channel, signal, tx_rate,
		rx_rate, event, controller_id, source, reason, recorded_at >= datetime('now', '-1 minute') FROM wifi_history ORDER BY id`)
}

func cacheClient(t *testing.T, db *sql.DB, m queries.MACLookup) {
	t.Helper()
	if err := queries.UpsertMACLookup(db, &m, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
}

// wifiTold is a Publisher that keeps each notice and how many wifi_history
// rows another connection could read when it came.
type wifiTold struct {
	db      *sql.DB
	notices []Notice
	stored  []int
}

func (p *wifiTold) Publish(topic string, data any) {
	var n int
	_ = p.db.QueryRow(`SELECT COUNT(*) FROM wifi_history`).Scan(&n)
	p.notices = append(p.notices, Notice{Topic: topic, Data: data})
	p.stored = append(p.stored, n)
}

// Each event is one wifi_history row, stamped by the database, the client
// named and addressed by the cache as it stands at the insert: its host name,
// else its DNS name; its address, else — a snapshot join — the
// registration's last-ip. The notices go out after the commit, in order,
// with the tracker's payloads: the tick's time, no prev_ap on a leave, a
// reason only when there is one.
func TestApplyWifiEventStoresTheRowAndTellsIt(t *testing.T) {
	db := dbtest.Open(t)
	const named, dnsOnly, blank, unknown = "02:00:00:00:F0:01", "02:00:00:00:F0:02", "02:00:00:00:F0:03", "02:00:00:00:F0:04"
	cacheClient(t, db, queries.MACLookup{MACAddress: named, IPAddress: "192.0.2.1", HostName: "laptop", DNSName: "laptop.example", Source: "dhcp"})
	cacheClient(t, db, queries.MACLookup{MACAddress: dnsOnly, IPAddress: "192.0.2.2", DNSName: "phone.example", Source: "arp"})
	cacheClient(t, db, queries.MACLookup{MACAddress: blank, Source: "bridge"})
	tick := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	told := &wifiTold{db: db}
	err := NewSink(db, told).Emit(context.Background(), nil,
		wifiEvent(named, tick, edgeproto.WifiEvent{Event: "join", Source: "snapshot", AP: "wifi1", SSID: "lab", Signal: "-60 dBm",
			Band: "5ghz-ax", Channel: "36", TxRate: "286", RxRate: "258", ControllerID: "ctl", LastIP: "192.0.2.99"}),
		wifiEvent(dnsOnly, tick, edgeproto.WifiEvent{Event: "roam", Source: "log", AP: "apB", SSID: "lab", Signal: "-55",
			PrevAP: "apA", ControllerID: "ctl"}),
		wifiEvent(blank, tick, edgeproto.WifiEvent{Event: "join", Source: "snapshot", AP: "wifi2", SSID: "lab", Signal: "-70 dBm",
			ControllerID: "ctl", LastIP: "192.0.2.3"}),
		wifiEvent(unknown, tick, edgeproto.WifiEvent{Event: "leave", Source: "log", AP: "apA", SSID: "lab", Signal: "-80",
			Reason: "connection lost"}),
		wifiEvent(named, tick, edgeproto.WifiEvent{Event: "leave", Source: "absence", AP: "wifi1", SSID: "lab", Signal: "-60 dBm"}),
	)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		named + "|192.0.2.1|laptop|wifi1|lab|5ghz-ax|36|-60 dBm|286|258|join|ctl|snapshot||1",
		dnsOnly + "|192.0.2.2|phone.example|apB|lab|||-55|||roam|ctl|log||1",
		blank + "|192.0.2.3||wifi2|lab|||-70 dBm|||join|ctl|snapshot||1",
		unknown + "|||apA|lab|||-80|||leave||log|connection lost|1", // no cache row: no name, no address
		named + "|192.0.2.1|laptop|wifi1|lab|||-60 dBm|||leave||absence||1",
	}
	if got := wifiHistoryRows(t, db); !reflect.DeepEqual(got, want) {
		t.Errorf("wifi_history =\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	const ts = "2026-09-28T12:00:00Z"
	wantNotices := []Notice{
		{"wifi.event", map[string]interface{}{"mac": named, "ap": "wifi1", "event": "join", "prev_ap": "", "signal": "-60 dBm", "source": "snapshot", "time": ts}},
		{"wifi.event", map[string]interface{}{"mac": dnsOnly, "ap": "apB", "event": "roam", "prev_ap": "apA", "signal": "-55", "source": "log", "time": ts}},
		{"wifi.event", map[string]interface{}{"mac": blank, "ap": "wifi2", "event": "join", "prev_ap": "", "signal": "-70 dBm", "source": "snapshot", "time": ts}},
		{"wifi.event", map[string]interface{}{"mac": unknown, "ap": "apA", "event": "leave", "signal": "-80", "source": "log", "time": ts, "reason": "connection lost"}},
		{"wifi.event", map[string]interface{}{"mac": named, "ap": "wifi1", "event": "leave", "signal": "-60 dBm", "source": "absence", "time": ts}},
	}
	if !reflect.DeepEqual(told.notices, wantNotices) {
		t.Errorf("notices =\n  %v\nwant\n  %v", told.notices, wantNotices)
	}
	if !reflect.DeepEqual(told.stored, []int{5, 5, 5, 5, 5}) {
		t.Errorf("rows readable as each notice went out = %v, want all 5 (after the commit)", told.stored)
	}
}

// A client cached later in the same Emit — a write before the event's — names
// the event's row: the apply reads the cache at the insert, inside the
// transaction.
func TestApplyWifiEventReadsTheCacheAtTheInsert(t *testing.T) {
	db := dbtest.Open(t)
	const mac = "02:00:00:00:F0:05"
	err := NewSink(db, nil).Emit(context.Background(), nil,
		edgeproto.Observation{Kind: edgeproto.KindWifiClientSeen, Subject: mac, Body: edgeproto.WifiClientSeen{IP: "192.0.2.5", Reporter: "ctl"}},
		wifiEvent(mac, time.Now(), edgeproto.WifiEvent{Event: "leave", Source: "absence", AP: "wifi1"}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if got := tableRows(t, db, `SELECT ip_address FROM wifi_history`); !reflect.DeepEqual(got, []string{"192.0.2.5"}) {
		t.Errorf("ip of the row = %v, want the address cached before it", got)
	}
}

// A known client a registration read lists with an address refreshes its
// cache row: source wifi, reported by the controller's name; the fields the
// read leaves empty, and the device a watch pings from, stay.
func TestApplyWifiClientSeenRefreshesTheCache(t *testing.T) {
	db := dbtest.Open(t)
	const mac = "02:00:00:00:F0:06"
	cacheClient(t, db, queries.MACLookup{MACAddress: mac, IPAddress: "192.0.2.6", HostName: "tv", Source: "arp", DeviceName: "router", DeviceID: "probe", Channel: "11"})
	emit(t, db, edgeproto.Observation{Kind: edgeproto.KindWifiClientSeen, Subject: mac, Body: edgeproto.WifiClientSeen{
		IP: "192.0.2.60", Reporter: "ctl", AP: "wifi1", SSID: "lab", Band: "5ghz-ax", Signal: "-60 dBm", TxRate: "286", RxRate: "258"}})
	got := tableRows(t, db, `SELECT mac_address, ip_address, host_name, source, device_name, device_id, ap, ssid, band, channel,
		signal, tx_rate, rx_rate, updated_at >= datetime('now', '-1 minute') FROM mac_lookup`)
	want := []string{mac + "|192.0.2.60|tv|wifi|ctl|probe|wifi1|lab|5ghz-ax|11|-60 dBm|286|258|1"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("mac_lookup = %v\nwant %v", got, want)
	}
}

// A registration read marks the cached clients it lists, at the read's time,
// by the controller — in any case of the MAC; a client the cache does not
// have gets no row.
func TestApplyWifiRegistrationsSeenMarksTheListedClients(t *testing.T) {
	db := dbtest.Open(t)
	const listed, other, uncached = "02:00:00:00:F0:07", "02:00:00:00:F0:08", "02:00:00:00:F0:09"
	cacheClient(t, db, queries.MACLookup{MACAddress: listed, Source: "arp"})
	cacheClient(t, db, queries.MACLookup{MACAddress: other, Source: "arp"})
	read := time.Date(2026, 9, 28, 12, 0, 30, 0, time.UTC)
	emit(t, db, edgeproto.Observation{Kind: edgeproto.KindWifiRegistrationsSeen, Subject: "ctl", ObservedAt: read,
		Body: edgeproto.WifiRegistrationsSeen{MACs: []string{strings.ToLower(listed), uncached}}})
	got := tableRows(t, db, `SELECT mac_address, COALESCE(l2_seen_at, ''), COALESCE(l2_seen_by, '') FROM mac_lookup ORDER BY mac_address`)
	want := []string{listed + "|2026-09-28 12:00:30|ctl", other + "||"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("mac_lookup sightings = %v\nwant %v", got, want)
	}
}

// The wifi apply functions refuse a body of another kind and an observation
// without its subject.
func TestTheWifiApplyFunctionsRefuseWhatIsNotTheirs(t *testing.T) {
	db := dbtest.Open(t)
	for _, o := range []edgeproto.Observation{
		{Kind: edgeproto.KindWifiEvent, Subject: "02:00:00:00:F0:0A", Body: edgeproto.WifiClientSeen{}},
		{Kind: edgeproto.KindWifiEvent, Body: edgeproto.WifiEvent{Event: "join"}},
		{Kind: edgeproto.KindWifiClientSeen, Subject: "02:00:00:00:F0:0A", Body: edgeproto.WifiEvent{}},
		{Kind: edgeproto.KindWifiClientSeen, Body: edgeproto.WifiClientSeen{}},
		{Kind: edgeproto.KindWifiRegistrationsSeen, Subject: "ctl", Body: edgeproto.WifiEvent{}},
		{Kind: edgeproto.KindWifiRegistrationsSeen, Body: edgeproto.WifiRegistrationsSeen{MACs: []string{"02:00:00:00:F0:0A"}}},
	} {
		if _, err := Apply(db, o); err == nil {
			t.Errorf("%s %q with %T applied", o.Kind, o.Subject, o.Body)
		}
	}
	if got := tableRows(t, db, `SELECT COUNT(*) FROM wifi_history`); got[0] != "0" {
		t.Errorf("wifi_history rows after refusals = %s", got[0])
	}
}
