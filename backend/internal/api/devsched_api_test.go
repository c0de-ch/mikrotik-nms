package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/devsched"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// With the per-device scheduler on, an on-demand read beyond the device's
// budget is answered 429 device_busy with Retry-After — nothing is sent, and
// a run-now ping records no sample for it.
func TestOnDemandReadsAnswer429WhenTheSchedulerRefuses(t *testing.T) {
	s, h, _, fake := hostRunFixture(t)
	fake.SetReply("/ping", map[string]string{"seq": "0", "time": "7ms", "sent": "1", "received": "1", "packet-loss": "0",
		"min-rtt": "7ms", "avg-rtt": "7ms", "max-rtt": "7ms"})
	if err := queries.CreatePingTarget(s.db, &queries.PingTarget{ID: "isp", Kind: "internet", Address: "203.0.113.53",
		DeviceID: "rtr", SrcInterface: "ether1", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	sched := devsched.New(func(string) devclass.Class { return devclass.C1 }, nil) // burst: 6 commands
	exec := sched.Exec(routeros.PoolExec{Pool: s.pool}, devsched.Interactive)
	s.link = func(ctx context.Context, id string) routeros.Runner { return exec.Device(ctx, id) }

	for i := 1; i <= 6; i++ {
		if rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/isp/run", ""); rec.Code != http.StatusOK {
			t.Fatalf("run-now %d = %d %s", i, rec.Code, rec.Body.String())
		}
	}
	rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/isp/run", "")
	var body struct{ Error, Code string }
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusTooManyRequests || body.Code != CodeDeviceBusy || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("a run-now beyond the budget = %d %s (Retry-After %q), want 429 device_busy",
			rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"))
	}
	if n := len(fake.Commands()); n != 6 {
		t.Fatalf("the device got %d commands, want 6", n)
	}
	var stored int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM ping_samples WHERE target_id = 'isp'`).Scan(&stored); err != nil || stored != 6 {
		t.Fatalf("%d samples stored (%v), want 6 — none for the refused run", stored, err)
	}

	// The addresses read meets the same budget.
	req := httptest.NewRequest(http.MethodGet, "/devices/rtr/addresses", nil)
	req.SetPathValue("id", "rtr")
	ar := httptest.NewRecorder()
	s.handleDeviceAddresses(ar, req)
	if ar.Code != http.StatusTooManyRequests {
		t.Fatalf("addresses beyond the budget = %d %s, want 429", ar.Code, ar.Body.String())
	}
}

func TestWriteSchedRefusal(t *testing.T) {
	for _, c := range []struct {
		name  string
		err   error
		ok    bool
		code  string
		retry bool
	}{
		{"none", nil, false, "", false},
		{"other", errors.New("device said no"), false, "", false},
		{"busy", &devsched.BusyError{DeviceID: "d", RetryAfter: 2500 * time.Millisecond}, true, CodeDeviceBusy, true},
		{"stale", devsched.ErrStale, true, CodeDeviceBusy, true},
		{"protected", &devsched.ProtectedError{DeviceID: "d", Level: devclass.ProtectMinimal}, true, CodeDeviceProtected, false},
	} {
		rec := httptest.NewRecorder()
		if got := writeSchedRefusal(rec, c.err); got != c.ok {
			t.Errorf("%s: handled = %v, want %v", c.name, got, c.ok)
			continue
		}
		if !c.ok {
			continue
		}
		var body struct{ Code string }
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusTooManyRequests || body.Code != c.code || (rec.Header().Get("Retry-After") != "") != c.retry {
			t.Errorf("%s: %d %s Retry-After %q", c.name, rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"))
		}
	}
	rec := httptest.NewRecorder()
	writeSchedRefusal(rec, &devsched.BusyError{RetryAfter: 2500 * time.Millisecond})
	if got := rec.Header().Get("Retry-After"); got != "3" {
		t.Errorf("Retry-After for 2.5 s = %q, want 3 (rounded up)", got)
	}
}

// A run-now traceroute or speed test the slow lane refuses is answered 429
// before it is accepted: nothing is stored, the device hears nothing, and the
// run's slots are free for the next try.
func TestRunNowSlowSessionsAnswer429WhenRefused(t *testing.T) {
	s, _, _, fake := hostRunFixture(t)
	h := chi.NewRouter()
	h.Post("/connectivity/targets/{id}/traceroute", s.handleRunTraceroute)
	h.Post("/connectivity/speedtests/{id}/run", s.handleRunSpeedTest)
	if err := queries.CreatePingTarget(s.db, &queries.PingTarget{ID: "isp", Kind: "internet", Address: "203.0.113.53",
		DeviceID: "rtr", ProbeFrom: queries.ProbeFromDevice, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := queries.CreateSpeedTest(s.db, &queries.SpeedTest{ID: "st", DeviceID: "rtr", URL: "http://198.51.100.9/10MB.bin", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	refused := 0
	s.slow = func(id string, kind devsched.SlowKind) (func(), error) {
		refused++
		return nil, &devsched.BusyError{DeviceID: id, RetryAfter: 20 * time.Minute}
	}
	for _, path := range []string{"/connectivity/targets/isp/traceroute", "/connectivity/speedtests/st/run"} {
		rec := doJSON(t, h, http.MethodPost, path, "")
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1200" {
			t.Fatalf("%s refused by the slow lane = %d %s (Retry-After %q), want 429 retrying in 20 min",
				path, rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"))
		}
	}
	if refused != 2 || len(fake.Commands()) != 0 || fake.Logins() != 1 {
		t.Fatalf("gate asked %d times; the device got %q and %d logins — want nothing past the pooled session's login",
			refused, fake.Commands(), fake.Logins())
	}
	var runs, samples int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM traceroute_runs`).Scan(&runs)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM speed_samples`).Scan(&samples)
	if runs != 0 || samples != 0 {
		t.Fatalf("stored %d traceroute runs and %d speed samples for refused runs", runs, samples)
	}
	// The slots were given back: with the lane open the traceroute starts.
	fake.SetReply("/tool/traceroute", map[string]string{".section": "0", "address": "192.0.2.254", "loss": "0%", "sent": "1",
		"last": "1.2ms", "avg": "1.2", "best": "1.2", "worst": "1.2"})
	released := make(chan struct{})
	s.slow = func(string, devsched.SlowKind) (func(), error) { return func() { close(released) }, nil }
	if rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/isp/traceroute", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("traceroute with the lane open = %d %s", rec.Code, rec.Body.String())
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the traceroute's slow-lane session was never released")
	}
}
