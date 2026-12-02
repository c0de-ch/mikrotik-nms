package poller

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/icmpprobe"
	"github.com/mikrotik-nms/backend/internal/pingstats"
	"github.com/mikrotik-nms/backend/internal/routeros/routerostest"
)

const (
	leftMAC   = "02:00:5E:10:00:0A" // was on a switch port, is gone
	routedMAC = "02:00:5E:10:00:0B" // never in a bridge table
	otherMAC  = "02:00:5E:10:00:FF" // what the table still lists
)

// dumpBridge reads device's bridge table as the hosts reads do, storing it, at
// a moment of the test's choosing.
func dumpBridge(t *testing.T, db *sql.DB, device string, at time.Time, macs ...string) {
	t.Helper()
	c := testPortStats(db, nil)
	c.now = func() time.Time { return at }
	rows := make([]map[string]string, 0, len(macs))
	for _, mac := range macs {
		rows = append(rows, map[string]string{"mac-address": mac, "on-interface": "ether7", "bridge": "bridge", "dynamic": "true"})
	}
	p := hostsReadsOn(c, scriptedExec(map[string]*fakeRunner{device: hostsDevice(rows...)}), newFleetCadence(db))
	if err := p.collectDeviceHosts(context.Background(), edgeproto.DeviceSpec{ID: device, Name: device}); err != nil {
		t.Fatal(err)
	}
}

// arpRead refreshes a client's cache row as a read of a leftover ARP entry
// does.
func arpRead(t *testing.T, db *sql.DB, mac, ip string) {
	t.Helper()
	if err := queries.UpsertMACLookup(db, &queries.MACLookup{MACAddress: mac, IPAddress: ip, Source: "arp", DeviceName: "sw"}, queries.Stamp{}); err != nil {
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

// While its client is away a watch still pings — a quiet host may well
// answer, and that counts — but silence is "away", not loss. An address
// another client has been listed at since is left alone.
func TestAWatchOfAnAwayClient(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	left := now.Add(-3 * time.Hour)
	setup := func(t *testing.T) (*sql.DB, *ConnectivityPoller, *fakeHostProber, *routerostest.Device) {
		t.Helper()
		db, cp, host, router, _ := connectivityFixture(t)
		arpRead(t, db, leftMAC, "192.0.2.101")
		dumpBridge(t, db, "sw", left, leftMAC, otherMAC)
		dumpBridge(t, db, "sw", now.Add(-time.Minute), otherMAC)
		arpRead(t, db, leftMAC, "192.0.2.101") // the leftover entry
		mustTarget(t, db, queries.PingTarget{ID: "fromhost", Kind: "client", MACAddress: leftMAC})
		mustTarget(t, db, queries.PingTarget{ID: "fromrouter", Kind: "client", MACAddress: leftMAC, DeviceID: "rtr", ProbeFrom: queries.ProbeFromDevice})
		return db, cp, host, router
	}
	silence := func(host *fakeHostProber, router *routerostest.Device) {
		host.ping = func(_ context.Context, req icmpprobe.PingRequest) (icmpprobe.PingResult, error) {
			return icmpprobe.PingResult{Result: pingstats.Summarize(req.Count, nil)}, nil
		}
		router.SetReply("/ping", map[string]string{"seq": "0", "status": "timeout", "sent": "1", "received": "0", "packet-loss": "100"})
	}
	pinged := func(t *testing.T, host *fakeHostProber, router *routerostest.Device, times int) {
		t.Helper()
		if pings, _ := host.calls(); len(pings) != times {
			t.Errorf("the host prober was asked %+v, want %d pings", pings, times)
		}
		if cmds := router.Commands(); len(cmds) != times {
			t.Errorf("the router was sent %v, want %d pings", cmds, times)
		}
	}
	latest := func(t *testing.T, db *sql.DB) map[string]*queries.PingSample {
		t.Helper()
		l, err := queries.GetLatestPingSamples(db)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	wantAway := func(t *testing.T, db *sql.DB) {
		t.Helper()
		for id, from := range map[string]string{"fromhost": queries.ProbeFromHost, "fromrouter": queries.ProbeFromDevice} {
			s := latest(t, db)[id]
			if s == nil || s.Error != ClientAwayError || s.AwaySince == nil || !s.AwaySince.Equal(left) ||
				s.Sent != 0 || s.LossPct != 0 || s.Address != "192.0.2.101" || s.ProbeFrom != from {
				t.Errorf("%s: latest sample %+v, want away since %v", id, s, left)
			}
		}
	}
	wantProbe := func(t *testing.T, db *sql.DB, received bool) {
		t.Helper()
		for _, id := range []string{"fromhost", "fromrouter"} {
			s := latest(t, db)[id]
			if s == nil || s.AwaySince != nil || s.Error != "" || s.Sent == 0 || (s.Received > 0) != received {
				t.Errorf("%s: latest sample %+v, want a probe, answered %v", id, s, received)
			}
		}
	}

	t.Run("silence is away, not loss", func(t *testing.T) {
		db, cp, host, router := setup(t)
		silence(host, router)
		cp.poll(context.Background())
		pinged(t, host, router, 1)
		wantAway(t, db)
	})
	t.Run("an answer counts: the client was only quiet", func(t *testing.T) {
		db, cp, host, router := setup(t)
		cp.poll(context.Background())
		pinged(t, host, router, 1)
		wantProbe(t, db, true)
	})
	t.Run("silence of a client that is not away is loss", func(t *testing.T) {
		db, cp, host, router := setup(t)
		silence(host, router)
		dumpBridge(t, db, "sw", now, leftMAC, otherMAC)
		cp.poll(context.Background())
		pinged(t, host, router, 1)
		wantProbe(t, db, false)
	})
	t.Run("an address another client has now is not pinged", func(t *testing.T) {
		db, cp, host, router := setup(t)
		arpRead(t, db, routedMAC, "192.0.2.101")
		dumpBridge(t, db, "sw", now, routedMAC, otherMAC)
		cp.poll(context.Background())
		pinged(t, host, router, 0)
		wantAway(t, db)
	})
}
