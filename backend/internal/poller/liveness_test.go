package poller

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// livenessOn is the liveness check on the monolith's seams over db and
// pool, enriching through an info pass on the same seams; its schedule view
// is its own.
func livenessOn(db *sql.DB, pool *routeros.Pool, cadence CadenceSource) *LivenessPoller {
	seams := monolithSeams(db, pool, ws.NewHub(), cadence, time.Now)
	info := NewInfoPoller(seams, closePooledSession(pool), nil)
	info.clock = newTierClock(NewScheduleRegistry())
	lv := NewLivenessPoller(seams, time.Minute, nil, info, resetPoolBackoff(pool), closePooledSession(pool), nil)
	lv.reg = NewScheduleRegistry()
	return lv
}

// reachFunc is a routeros.DeviceReach a test scripts.
type reachFunc func(deviceID string) error

func (f reachFunc) Reach(_ context.Context, deviceID string, _ time.Duration) error {
	return f(deviceID)
}

// enrichRecorder records the devices the liveness check enriches.
type enrichRecorder []string

func (e *enrichRecorder) Enrich(_ context.Context, dev edgeproto.DeviceSpec) { *e = append(*e, dev.ID) }

// livenessRecorder records what the check tells the load recorder.
type livenessRecorder map[string][]bool

func (r livenessRecorder) NoteLiveness(deviceID string, _ time.Time, ok bool) {
	r[deviceID] = append(r[deviceID], ok)
}

// What a check reports: one KindLivenessChecked per device and check — a
// device that answers on the second try is reachable; one that answers on
// neither carries the error and the grace period, read from the setting at
// the check (the default when it is unset or not a positive number). The
// load recorder hears every result; a device that answers after it was
// reported down has its backoff ended; a device without details is enriched
// once it answers, unless paused.
func TestLivenessReportsEachCheck(t *testing.T) {
	tries := map[string]int{}
	answers := map[string]func(try int) error{
		"up":     func(int) error { return nil },
		"second": func(try int) error { return map[bool]error{true: errors.New("dropped")}[try == 1] },
		"down":   func(int) error { return errors.New("dial tcp: i/o timeout") },
		"new":    func(int) error { return nil },
		"held":   func(int) error { return nil },
		"lost":   func(int) error { return errors.New("connection refused") },
	}
	specs := []edgeproto.DeviceSpec{
		{ID: "up", Name: "up", Online: true, Status: "online", HasDetails: true},
		{ID: "second", Name: "second", Online: false, Status: "unknown", HasDetails: true},
		{ID: "down", Name: "down", Online: true, Status: "online", HasDetails: true},
		{ID: "new", Name: "new", Status: "offline"},
		{ID: "held", Name: "held", Status: "offline", Paused: true},
		{ID: "lost", Name: "lost", Status: "offline"}, // no details, and no answer: nothing to read
	}
	setting := ""
	cfg := &stubConfig{devices: specs, setting: func(key string) string {
		if key != "offline_threshold_seconds" {
			t.Errorf("read setting %q", key)
		}
		return setting
	}}
	rec, enriched, load := &emitRecorder{}, &enrichRecorder{}, livenessRecorder{}
	var reset []string
	lv := NewLivenessPoller(Seams{Config: cfg, Sink: rec,
		Reach: reachFunc(func(id string) error { tries[id]++; return answers[id](tries[id]) })},
		time.Minute, load, enriched, func(id string) { reset = append(reset, id) }, nil, nil)
	lv.reg, lv.retryGap = NewScheduleRegistry(), 0

	lv.pass(context.Background())
	if len(rec.emits) != len(specs) {
		t.Fatalf("%d emits, want one per device", len(rec.emits))
	}
	got := map[string]edgeproto.LivenessChecked{}
	for _, e := range rec.emits {
		if len(e) != 1 || e[0].Kind != edgeproto.KindLivenessChecked {
			t.Fatalf("emit = %+v", e)
		}
		got[e[0].Subject] = e[0].Body.(edgeproto.LivenessChecked)
	}
	want := map[string]edgeproto.LivenessChecked{
		"up": {Reachable: true}, "second": {Reachable: true}, "new": {Reachable: true}, "held": {Reachable: true},
		"down": {Error: "dial tcp: i/o timeout", OfflineAfter: defaultOfflineThreshold},
		"lost": {Error: "connection refused", OfflineAfter: defaultOfflineThreshold},
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: %+v, want %+v", id, got[id], w)
		}
	}
	if tries["up"] != 1 || tries["second"] != 2 || tries["down"] != 2 {
		t.Errorf("tries = %v, want one connect when the first answers, two at most", tries)
	}
	if load["down"][0] || !load["up"][0] || len(load) != len(specs) {
		t.Errorf("load recorder heard %v", load)
	}
	if len(reset) != 3 || reset[0] != "second" || reset[1] != "new" || reset[2] != "held" {
		t.Errorf("backoff reset for %v, want the devices reported down that answered", reset)
	}
	if len(*enriched) != 1 || (*enriched)[0] != "new" {
		t.Errorf("enriched %v, want the unpaused device without details", *enriched)
	}

	for value, want := range map[string]time.Duration{"300": 5 * time.Minute, " 45 ": 45 * time.Second,
		"0": defaultOfflineThreshold, "-5": defaultOfflineThreshold, "2m": defaultOfflineThreshold} {
		setting = value
		if got := lv.offlineThreshold(); got != want {
			t.Errorf("offline_threshold_seconds %q: %v, want %v", value, got, want)
		}
	}

	// A store that fails is logged; the next device is still checked.
	rec.emits, rec.err = nil, errors.New("database is locked")
	lv.pass(context.Background())
	if len(rec.emits) != len(specs) {
		t.Errorf("%d emits after a failed store, want every device checked", len(rec.emits))
	}
}

// stubConfig is a ConfigSource with a fixed device list and settings.
type stubConfig struct {
	edgeproto.ConfigSource
	devices []edgeproto.DeviceSpec
	setting func(key string) string
}

func (c *stubConfig) Devices() ([]edgeproto.DeviceSpec, error) { return c.devices, nil }
func (c *stubConfig) Setting(key string) string                { return c.setting(key) }
