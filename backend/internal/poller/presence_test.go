package poller

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

const (
	leftMAC   = "02:00:5E:10:00:0A" // was on a switch port, is gone
	routedMAC = "02:00:5E:10:00:0B" // never in a bridge table
	otherMAC  = "02:00:5E:10:00:FF" // what the table still lists
)

// dumpBridge stores sw's bridge table as the port-stats collector does, at a
// moment of the test's choosing.
func dumpBridge(t *testing.T, db *sql.DB, device string, at time.Time, macs ...string) {
	t.Helper()
	c := NewPortStatsCollector(db, nil, nil)
	c.now = func() time.Time { return at }
	c.fetchHosts = func(string) ([]routeros.BridgeHost, error) {
		hosts := make([]routeros.BridgeHost, 0, len(macs))
		for _, mac := range macs {
			hosts = append(hosts, routeros.BridgeHost{MACAddress: mac, Interface: "ether7", Bridge: "bridge", Dynamic: true})
		}
		return hosts, nil
	}
	dev, err := queries.GetDevice(db, device)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.collectDeviceHosts(*dev); err != nil {
		t.Fatal(err)
	}
}

// arpRead refreshes a client's cache row as a read of a leftover ARP entry
// does.
func arpRead(t *testing.T, db *sql.DB, mac, ip string) {
	t.Helper()
	if err := queries.UpsertMACLookup(db, &queries.MACLookup{MACAddress: mac, IPAddress: ip, Source: "arp", DeviceName: "sw"}); err != nil {
		t.Fatal(err)
	}
}

func mustExecSQL(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func awayNow(t *testing.T, db *sql.DB, mac string) (time.Time, bool) {
	t.Helper()
	p, err := LoadPresence(db, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m, err := queries.GetMACLookup(db, mac)
	if err != nil {
		t.Fatal(err)
	}
	return p.Away(m)
}

// A client the switch listed and then stopped listing is away since it was
// last listed, although ARP reads keep refreshing it. Absence is concluded
// only from a table that is being read, long enough after the sighting.
func TestPresenceIsWhatTheBridgeTablesShow(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	left := now.Add(-3 * time.Hour)
	for _, tc := range []struct {
		name string
		// after the client was listed at left and the switch dumped again a
		// minute ago without it
		change func(t *testing.T, db *sql.DB)
		away   bool
	}{
		{"gone from a table that is read", func(*testing.T, *sql.DB) {}, true},
		{"listed again", func(t *testing.T, db *sql.DB) {
			dumpBridge(t, db, "sw", now, leftMAC, otherMAC)
		}, false},
		{"listed by another switch", func(t *testing.T, db *sql.DB) {
			dumpBridge(t, db, "sw2", now, leftMAC)
		}, false},
		{"in a wifi registration table", func(t *testing.T, db *sql.DB) {
			if err := queries.MarkSeenRegistered(db, "sw2", []string{"02:00:5e:10:00:0a"}, now); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"the switch is offline", func(t *testing.T, db *sql.DB) {
			mustExecSQL(t, db, `UPDATE devices SET status = 'offline' WHERE id = 'sw'`)
		}, false},
		{"the switch is paused", func(t *testing.T, db *sql.DB) {
			if err := queries.PauseDevicePolling(db, "sw", now.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"the switch's table has not been read for an hour", func(t *testing.T, db *sql.DB) {
			mustExecSQL(t, db, `UPDATE port_hosts SET last_seen = datetime(last_seen, '-61 minutes') WHERE device_id = 'sw' AND mac_address = ?`, otherMAC)
		}, false},
		{"the switch is no longer managed", func(t *testing.T, db *sql.DB) {
			mustExecSQL(t, db, `DELETE FROM devices WHERE id = 'sw'`)
		}, false},
		{"the inactive time is longer than the absence", func(t *testing.T, db *sql.DB) {
			if err := queries.SetSetting(db, "client_inactive_after_seconds", "14400"); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := pollerTestDB(t)
			mustCreateDevice(t, db, &queries.Device{ID: "sw", Identity: "sw", Address: "192.0.2.2"})
			mustCreateDevice(t, db, &queries.Device{ID: "sw2", Identity: "sw2", Address: "192.0.2.3"})
			setClass(t, db, "sw", devclass.C1)
			arpRead(t, db, leftMAC, "192.0.2.101")
			arpRead(t, db, routedMAC, "192.0.2.102")
			dumpBridge(t, db, "sw", left, leftMAC, otherMAC)
			dumpBridge(t, db, "sw", now.Add(-time.Minute), otherMAC)
			arpRead(t, db, leftMAC, "192.0.2.101") // the leftover entry

			tc.change(t, db)

			since, away := awayNow(t, db, leftMAC)
			if away != tc.away || (away && !since.Equal(left)) {
				t.Errorf("away = %v since %v, want %v since %v", away, since, tc.away, left)
			}
			if _, away := awayNow(t, db, routedMAC); away {
				t.Error("a client no bridge table ever listed is judged away")
			}
		})
	}
}

// A dump minutes after the last sighting is no absence yet: a quiet client
// ages out of a table and back, and a drop-off must show as loss first.
func TestPresenceWaitsBeforeConcludingAbsence(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "sw", Identity: "sw", Address: "192.0.2.2"})
	setClass(t, db, "sw", devclass.C3)
	if err := queries.SetSetting(db, "client_inactive_after_seconds", "60"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	arpRead(t, db, leftMAC, "192.0.2.101")
	// Ten minutes without it: longer than the setting, shorter than the 15
	// minutes a dump's rows stay current.
	dumpBridge(t, db, "sw", now.Add(-11*time.Minute), leftMAC, otherMAC)
	dumpBridge(t, db, "sw", now.Add(-time.Minute), otherMAC)
	if since, away := awayNow(t, db, leftMAC); away {
		t.Errorf("away since %v after ten minutes", since)
	}
}

// A watch whose client left is not pinged — neither from the host nor from a
// device — however fresh its cache row is: the sample says the client is away
// and since when. It is pinged again once a table lists it.
func TestAWatchOfAClientThatLeftIsNotPinged(t *testing.T) {
	db, cp, host, router, _ := connectivityFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	left := now.Add(-3 * time.Hour)
	arpRead(t, db, leftMAC, "192.0.2.101")
	dumpBridge(t, db, "sw", left, leftMAC, otherMAC)
	dumpBridge(t, db, "sw", now.Add(-time.Minute), otherMAC)
	arpRead(t, db, leftMAC, "192.0.2.101")
	mustTarget(t, db, queries.PingTarget{ID: "fromhost", Kind: "client", MACAddress: leftMAC})
	mustTarget(t, db, queries.PingTarget{ID: "fromrouter", Kind: "client", MACAddress: leftMAC, DeviceID: "rtr", ProbeFrom: queries.ProbeFromDevice})

	cp.poll(context.Background())

	if pings, _ := host.calls(); len(pings) != 0 {
		t.Errorf("the host prober was asked %+v for a client that left", pings)
	}
	if cmds := router.Commands(); len(cmds) != 0 {
		t.Errorf("the router was sent %v for a client that left", cmds)
	}
	for id, from := range map[string]string{"fromhost": queries.ProbeFromHost, "fromrouter": queries.ProbeFromDevice} {
		s := samplesOf(t, db, id)
		if len(s) != 1 || s[0].Error != ClientAwayError || s[0].AwaySince == nil || !s[0].AwaySince.Equal(left) ||
			s[0].Sent != 0 || s[0].Address != "192.0.2.101" || s[0].ProbeFrom != from || s[0].DeviceID != "" {
			t.Errorf("%s: samples %+v, want one away sample since %v", id, s, left)
		}
	}

	dumpBridge(t, db, "sw", now, leftMAC, otherMAC)
	cp.poll(context.Background())

	if pings, _ := host.calls(); len(pings) != 1 || pings[0].Target != "192.0.2.101" {
		t.Errorf("the host prober was asked %+v once the client was back", pings)
	}
	if cmds := router.Commands(); len(cmds) != 1 || cmds[0] != "/ping" {
		t.Errorf("the router was sent %v once the client was back", cmds)
	}
	latest, err := queries.GetLatestPingSamples(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"fromhost", "fromrouter"} {
		if s := latest[id]; s == nil || s.AwaySince != nil || s.Error != "" {
			t.Errorf("%s: latest sample %+v, want a probe again", id, s)
		}
	}
}
