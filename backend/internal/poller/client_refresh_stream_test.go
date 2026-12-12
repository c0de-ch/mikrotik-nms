package poller

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/ingest"
	"github.com/mikrotik-nms/backend/internal/leasesource"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// cacheRows is the client cache, a row a line, with its time.
func cacheRows(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT mac_address || '|' || ip_address || '|' || host_name || '|' || dns_name || '|' || source || '|' ||
		device_name || '|' || interface_name || '|' || device_id || '|' || ap || '|' || ssid || '|' || band || '|' || signal || '|' ||
		strftime('%Y-%m-%d %H:%M:%S', updated_at) FROM mac_lookup ORDER BY mac_address`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		out = append(out, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// refreshFleet is a router with a wired client, a wireless one and a lease,
// and an external lease source that knows a third client.
func refreshFleet(t *testing.T) *ClientRefresher {
	t.Helper()
	router := &fakeRunner{byCmd: map[string]fakeReply{
		"/ip/arp/print": rep(
			map[string]string{"address": "192.0.2.10", "mac-address": "02:00:00:00:00:0a", "interface": "vlan10"},
			map[string]string{"address": "192.0.2.11", "mac-address": "02:00:00:00:00:0B", "interface": "vlan10"},
		),
		"/ip/dhcp-server/lease/print": rep(
			map[string]string{"address": "192.0.2.10", "mac-address": "02:00:00:00:00:0A", "host-name": "laptop", "server": "dhcp10"},
		),
		routeros.WifiProbeCommand:       count("2"),
		routeros.DHCPServerProbeCommand: count("1"),
		routeros.BridgeProbeCommand:     count("1"),
		"/interface/wifi/registration-table/print": rep(
			map[string]string{"mac-address": "02:00:00:00:00:0B", "interface": "ap1/wifi1", "ssid": "lab", "band": "5ghz-ax", "signal": "-55", "last-ip": "192.0.2.11"},
		),
	}}
	cr, _ := newTestRefresher(t, map[string]*fakeRunner{"r3": router})
	classFleet(t, cr.db, map[string]devclass.Class{"r3": devclass.C3})
	cr.external = func() []leasesource.Lease {
		return []leasesource.Lease{{MAC: "02:00:00:00:00:0c", IP: "192.0.2.12", Hostname: "camera", Origin: "kea"}}
	}
	return cr
}

// What a refresh found is kept for central where the instance keeps an
// outbox: one client.refreshed record per client, in the transaction that
// stored the cache rows, and the state says where in the stream they end.
// Applied on central they give the same cache — the device that lists a
// client and what its registration says included — stamped with the time of
// the refresh.
func TestClientRefreshIsKeptForCentral(t *testing.T) {
	cr := refreshFleet(t)
	cr.ingestV2, cr.outbox = true, true
	meta, err := queries.EnsureOutbox(cr.db, "k1m", func() string { return "epoch-1" })
	if err != nil {
		t.Fatal(err)
	}
	// Something the loops stored before: the stream does not start with the
	// refresh.
	if err := applyNow(cr.db, nil, true, true, edgeproto.Observation{Kind: edgeproto.KindClientSeen, Subject: "02:00:00:00:00:FF",
		ObservedAt: at(11, 0, 0), Body: edgeproto.ClientSeen{IP: "192.0.2.99", Source: "arp", DeviceName: "r3"}}); err != nil {
		t.Fatal(err)
	}

	if _, err := cr.Start(); err != nil {
		t.Fatal(err)
	}
	cr.jobs.Wait()

	want := []string{
		"02:00:00:00:00:0A|192.0.2.10|laptop||dhcp|r3|vlan10|r3|||||2026-09-28 12:00:00",
		"02:00:00:00:00:0B|192.0.2.11|||wifi|r3|vlan10|r3|ap1|lab|5ghz-ax|-55 dBm|2026-09-28 12:00:00",
		"02:00:00:00:00:0C|192.0.2.12|camera||dhcp|kea|||||||2026-09-28 12:00:00",
		"02:00:00:00:00:FF|192.0.2.99|||arp|r3|||||||2026-09-28 11:00:00",
	}
	if got := cacheRows(t, cr.db); !slices.Equal(got, want) {
		t.Fatalf("the edge's cache after the refresh:\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}

	rows, err := queries.OutboxBatch(cr.db, 0, 100, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	batch := make([]ingest.Sequenced, 0, len(rows))
	for _, row := range rows {
		rec, err := ingest.UnpackRecord(row.Record)
		if err != nil {
			t.Fatal(err)
		}
		kept = append(kept, string(rec.Kind)+" "+rec.Subject)
		batch = append(batch, ingest.Sequenced{Seq: row.Seq, Record: rec})
	}
	wantKept := []string{
		"client.seen 02:00:00:00:00:FF",
		"client.refreshed 02:00:00:00:00:0A",
		"client.refreshed 02:00:00:00:00:0B",
		"client.refreshed 02:00:00:00:00:0C",
	}
	if !slices.Equal(kept, wantKept) {
		t.Fatalf("the outbox holds\n  %s\nwant\n  %s", strings.Join(kept, "\n  "), strings.Join(wantKept, "\n  "))
	}

	st := cr.Status()
	last := rows[len(rows)-1].Seq
	if st.Clients != 3 || st.Stream == nil || st.Stream.Epoch != meta.Epoch || st.Stream.Seq != last {
		t.Errorf("the state after the refresh = %+v (stream %+v), want 3 clients and the stream at %s/%d", st, st.Stream, meta.Epoch, last)
	}

	// Central, which knows the device, applies the stream.
	central := pollerTestDB(t)
	classFleet(t, central, map[string]devclass.Class{"r3": devclass.C3})
	applied, err := ingest.NewSink(central, nil).Receive(context.Background(), ingest.Stream{Edge: "k1m", Epoch: meta.Epoch}, 0, batch, time.Now())
	if err != nil || applied != last {
		t.Fatalf("central applied the stream up to %d, %v; want %d", applied, err, last)
	}
	if got := cacheRows(t, central); !slices.Equal(got, want) {
		t.Errorf("central's cache after the stream:\n  %s\nwant the edge's\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	var quarantined int
	if err := central.QueryRow(`SELECT COUNT(*) FROM ingest_quarantine`).Scan(&quarantined); err != nil || quarantined != 0 {
		t.Errorf("central set %d records aside (%v), want none", quarantined, err)
	}
}

// An instance that keeps no outbox stores the refresh all the same, and its
// state names no point in a stream — not even where an outbox is left from
// when it kept one: nothing of this refresh is in it.
func TestClientRefreshWithoutAnOutbox(t *testing.T) {
	for name, leftOver := range map[string]bool{"never kept one": false, "one is left over": true} {
		cr := refreshFleet(t)
		was := 0
		if leftOver {
			if _, err := queries.EnsureOutbox(cr.db, "k1m", func() string { return "epoch-0" }); err != nil {
				t.Fatal(err)
			}
			if err := applyNow(cr.db, nil, false, true, edgeproto.Observation{Kind: edgeproto.KindClientSeen, Subject: "02:00:00:00:00:0A",
				ObservedAt: at(11, 0, 0), Body: edgeproto.ClientSeen{IP: "192.0.2.10", Source: "arp", DeviceName: "r3"}}); err != nil {
				t.Fatal(err)
			}
			was = 1
		}
		if _, err := cr.Start(); err != nil {
			t.Fatal(err)
		}
		cr.jobs.Wait()
		if got := len(cacheRows(t, cr.db)); got != 3 {
			t.Errorf("%s: the cache holds %d clients, want 3", name, got)
		}
		if st := cr.Status(); st.Clients != 3 || st.Stream != nil {
			t.Errorf("%s: the state = %+v (stream %+v), want 3 clients and no stream", name, st, st.Stream)
		}
		var kept int
		if err := cr.db.QueryRow(`SELECT COUNT(*) FROM edge_outbox`).Scan(&kept); err != nil || kept != was {
			t.Errorf("%s: the outbox holds %d records (%v), want %d: nobody is sent this refresh", name, kept, err, was)
		}
	}
}

// A refresh is stored whole or not at all: when a client's row cannot be
// written, none is — neither in the cache nor for central — and the state
// does not count clients that were not stored.
func TestClientRefreshThatCannotBeStoredStoresNothing(t *testing.T) {
	cr := refreshFleet(t)
	cr.outbox = true
	if _, err := queries.EnsureOutbox(cr.db, "k1m", func() string { return "epoch-1" }); err != nil {
		t.Fatal(err)
	}
	if _, err := cr.db.Exec(`CREATE TRIGGER no_camera BEFORE INSERT ON mac_lookup WHEN NEW.mac_address = '02:00:00:00:00:0C'
		BEGIN SELECT RAISE(ABORT, 'no camera'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := cr.Start(); err != nil {
		t.Fatal(err)
	}
	cr.jobs.Wait()
	if got := cacheRows(t, cr.db); len(got) != 0 {
		t.Errorf("the cache holds part of a refresh that failed: %v", got)
	}
	var kept int
	if err := cr.db.QueryRow(`SELECT COUNT(*) FROM edge_outbox`).Scan(&kept); err != nil || kept != 0 {
		t.Errorf("%d records of a refresh that failed were kept for central (%v)", kept, err)
	}
	if st := cr.Status(); st.Running || st.Clients != 0 || st.Stream != nil || st.DevicesRead != 1 || st.FinishedAt == nil {
		t.Errorf("the state after a refresh that could not be stored = %+v (stream %+v)", st, st.Stream)
	}
}

// The manager's refresher stores as its loops' sink does: with
// MIKROTIK_NMS_EDGE_OUTBOX=on what a refresh finds is kept for central, and
// with it off nothing is.
func TestManagerKeepsWhatItsClientRefreshFinds(t *testing.T) {
	for name, on := range map[string]bool{"off": false, "on": true} {
		db := pollerTestDB(t)
		mustCreateDevice(t, db, &queries.Device{ID: "r", Identity: "r", Address: "192.0.2.12", Status: "online"})
		cfg := pollingOffConfig()
		cfg.FlowListen = nil
		if on {
			cfg.EdgeOutbox, cfg.EdgeID = config.EdgeOutboxOn, "k1m"
		}
		cr := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg).ClientRefresh()
		cr.runner = scriptedRunners(map[string]*fakeRunner{"r": {byCmd: map[string]fakeReply{
			"/ip/arp/print": rep(map[string]string{"address": "192.0.2.10", "mac-address": "02:00:00:00:00:0a"}),
		}}})
		cr.external = func() []leasesource.Lease { return nil }

		res := cr.safePass(context.Background())
		if res.clients != 1 || len(cacheRows(t, db)) != 1 {
			t.Fatalf("outbox %s: the refresh stored %d clients (%d cache rows), want 1", name, res.clients, len(cacheRows(t, db)))
		}
		kept := keptKinds(t, db)
		if !on {
			if len(kept) != 0 || res.stream != nil {
				t.Errorf("outbox off: kept %q, stream %+v; want nothing kept", kept, res.stream)
			}
			continue
		}
		if !slices.Equal(kept, []string{"client.refreshed 02:00:00:00:00:0A"}) || res.stream == nil || res.stream.Seq == 0 {
			t.Errorf("outbox on: kept %q, stream %+v; want the client and where its record is", kept, res.stream)
		}
	}
}

// The state says how long ago the last refresh finished, on this instance's
// clock as of the answer — a duration another instance can use whatever its
// own clock says — and nothing while one runs or before the first.
func TestClientRefreshSaysHowLongAgoItFinished(t *testing.T) {
	gate := make(chan struct{})
	slow := &blockingRunner{fakeRunner: fakeRunner{byCmd: map[string]fakeReply{"/ip/arp/print": rep()}}, gate: gate}
	cr, clock := newTestRefresher(t, nil)
	cr.runner = func(string) routeros.Runner { return slow }
	classFleet(t, cr.db, map[string]devclass.Class{"s1": devclass.C1})

	if st := cr.Status(); st.FinishedAgoMs != nil {
		t.Errorf("before any refresh: finished %d ms ago, want nothing", *st.FinishedAgoMs)
	}
	if _, err := cr.Start(); err != nil {
		t.Fatal(err)
	}
	if st := cr.Status(); !st.Running || st.FinishedAgoMs != nil {
		t.Errorf("while it runs: %+v (finished %v ms ago), want running and nothing", st, st.FinishedAgoMs)
	}
	close(gate)
	cr.jobs.Wait()
	clock.set(at(12, 0, 30))
	if st := cr.Status(); st.FinishedAgoMs == nil || *st.FinishedAgoMs != 30000 {
		t.Errorf("30 s after it finished: finished %v ms ago, want 30000", st.FinishedAgoMs)
	}
}
