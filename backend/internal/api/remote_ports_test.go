package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/poller"
)

// On an instance that reads no devices, the port views are served from what
// its edge sends: the rates of the moment with each device's read time, and
// a history that ends at the newest minute the edge has sent — not at the
// clock, which is a minute or two ahead of it.
func TestTheAPIServesWhatAnEdgeSends(t *testing.T) {
	db := newTestDB(t)
	remote := poller.NewRemotePorts(db, nil, time.Now, nil)
	s := &Server{db: db, portStats: remote}

	// Before anything is sent: no rates, and the history ends at the clock.
	now := time.Now().UTC()
	if snap := s.portSnapshot(); snap.Ready || len(snap.Ports) != 0 {
		t.Fatalf("before the edge sent anything: %+v", snap)
	}
	if end := s.windowEnd(queries.PortStats1m, now); !end.Equal(now.Truncate(time.Minute)) {
		t.Fatalf("history ends at %v, want the current minute %v", end, now.Truncate(time.Minute))
	}

	read := time.Now().Add(-4 * time.Second)
	remote.PutPorts("k1m", edgeproto.LivePorts{
		Snapshot: edgeproto.PortSnapshot{TS: &read, IntervalSeconds: 15, Ready: true, Ports: []edgeproto.PortRate{
			{DeviceID: "sw", Iface: "bridge", Type: "bridge", Running: true, RxBps: 4000, TxBps: 1000},
			{DeviceID: "sw", Iface: "ether1", Type: "ether", Running: true, RxBps: 3000, TxBps: 500},
		}},
		ReadAt: map[string]time.Time{"sw": read},
		SentAt: time.Now(),
	})
	times, snap := s.liveSnapshot()
	if !snap.Ready || len(snap.Ports) != 2 || time.Since(times["sw"]) > 10*time.Second || time.Since(times["sw"]) < 3*time.Second {
		t.Fatalf("live snapshot = %+v with read times %v, want the two ports read about 4 s ago", snap, times)
	}
	rec := httptest.NewRecorder()
	s.handleGetTrafficSummary(rec, httptest.NewRequest(http.MethodGet, "/traffic/summary", nil))
	var summary []struct {
		DeviceID string `json:"device_id"`
		RxBps    int64  `json:"rx_bps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil || len(summary) != 1 || summary[0].DeviceID != "sw" || summary[0].RxBps != 4000 {
		t.Errorf("GET /traffic/summary = %s (%v), want sw at its bridge's 4000 bps", rec.Body.String(), err)
	}

	// A device's faceplate is its inventory — which the stream brings — with
	// the state and rates the edge sent a moment ago.
	if err := queries.CreateDevice(db, &queries.Device{ID: "sw", Identity: "sw", Address: "192.0.2.20", Username: "u", PasswordEnc: "p", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	if _, err := queries.SyncInterfaces(db, "sw", []queries.Interface{{DeviceID: "sw", Name: "ether1", Type: "ether"}}, nil, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/devices/sw/ports", nil)
	req.SetPathValue("id", "sw")
	s.handleGetDevicePorts(rec, req)
	var faceplate struct {
		AgeSeconds *int `json:"age_seconds"`
		Ports      []struct {
			Name    string `json:"name"`
			Running bool   `json:"running"`
			RxBps   int64  `json:"rx_bps"`
		} `json:"ports"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &faceplate); err != nil || len(faceplate.Ports) != 1 || faceplate.Ports[0].Name != "ether1" ||
		!faceplate.Ports[0].Running || faceplate.Ports[0].RxBps != 3000 || faceplate.AgeSeconds == nil || *faceplate.AgeSeconds < 3 || *faceplate.AgeSeconds > 10 {
		t.Errorf("GET /devices/sw/ports = %s (%v), want ether1 running at 3000 bps, read about 4 s ago", rec.Body.String(), err)
	}

	// The edge's minutes reach two minutes back: so does the history.
	newest := now.Truncate(time.Minute).Add(-2 * time.Minute)
	if _, err := db.Exec(`INSERT INTO device_minutes (device_id, bucket, polled_s) VALUES ('sw', ?, 60)`, newest.Unix()); err != nil {
		t.Fatal(err)
	}
	fresh := poller.NewRemotePorts(db, nil, time.Now, nil) // a new one: the first answer is remembered for seconds
	s.portStats = fresh
	if end := s.windowEnd(queries.PortStats1m, now); !end.Equal(newest.Add(time.Minute)) {
		t.Errorf("history ends at %v, want the end of the newest minute sent, %v", end, newest.Add(time.Minute))
	}
}
