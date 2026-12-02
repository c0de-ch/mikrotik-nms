package poller

import (
	"context"
	"database/sql"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/routeros/routerostest"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// newSpeedTestOn is the loop as the manager builds it, on db and hub.
func newSpeedTestOn(db *sql.DB, hub *ws.Hub, interval time.Duration) *SpeedTestPoller {
	return NewSpeedTestPoller(monolithSeams(db, nil, hub, NewCadence(db, nil), time.Now), interval, nil)
}

// speedRig is a speed-test loop on a database and a hub, with what it
// published on connectivity.speed.
type speedRig struct {
	db        *sql.DB
	poll      func()
	published []queries.SpeedSample
}

func newSpeedRig(t *testing.T) *speedRig {
	t.Helper()
	routeros.SetDialPolicy(nil)
	r := &speedRig{db: pollerTestDB(t)}
	hub := ws.NewHub()
	t.Cleanup(hub.Listen("connectivity.speed", func(data any) {
		r.published = append(r.published, *data.(*queries.SpeedSample))
	}))
	p := newSpeedTestOn(r.db, hub, time.Hour)
	r.poll = func() { p.poll(context.Background()) }
	return r
}

func (r *speedRig) addTest(t *testing.T, test queries.SpeedTest) {
	t.Helper()
	if err := queries.CreateSpeedTest(r.db, &test); err != nil {
		t.Fatal(err)
	}
}

// samples are the stored samples of testID, oldest first.
func (r *speedRig) samples(t *testing.T, testID string) []queries.SpeedSample {
	t.Helper()
	got, err := queries.GetSpeedSamples(r.db, testID, time.Unix(0, 0), time.Now().Add(time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(got)
	return got
}

// finishedFetch is what a device answers a /tool/fetch output=none with: a
// progress sentence, then the finished one (1 MiB in 8 s).
func finishedFetch() []map[string]string {
	return []map[string]string{
		{"status": "downloading", "downloaded": "512", "duration": "4s"},
		{"status": "finished", "downloaded": "1024", "duration": "8s"},
	}
}

// A scheduled test runs /tool/fetch on a session of its own and stores the
// throughput the device reported; browsers get the stored sample, id and
// time included.
func TestSpeedTestMeasuresOnADedicatedSession(t *testing.T) {
	r := newSpeedRig(t)
	fake := routerostest.NewDevice(t)
	fake.SetReply("/tool/fetch", finishedFetch()...)
	dev := deviceAt("d1", fake, "")
	mustCreateDevice(t, r.db, &dev)
	r.addTest(t, queries.SpeedTest{ID: "st", DeviceID: "d1", URL: "http://192.0.2.1/100MB.bin",
		SrcAddress: "192.0.2.77", Enabled: true})

	before := time.Now().Add(-time.Second)
	r.poll()

	if got := fake.Commands(); !slices.Equal(got, []string{"/tool/fetch"}) {
		t.Fatalf("commands = %q, want one /tool/fetch", got)
	}
	want := []string{"=url=http://192.0.2.1/100MB.bin", "=output=none", "=src-address=192.0.2.77"}
	if got := fake.Args()[0]; !slices.Equal(got, want) {
		t.Fatalf("words = %q, want %q", got, want)
	}
	if fake.Logins() != 1 {
		t.Fatalf("logins = %d, want one", fake.Logins())
	}
	got := r.samples(t, "st")
	if len(got) != 1 {
		t.Fatalf("samples = %+v, want one", got)
	}
	s := got[0]
	if s.DeviceID != "d1" || s.Mbps == nil || *s.Mbps != 1.048576 || s.Bytes != 1048576 || s.DurationMs != 8000 || s.Error != "" {
		t.Fatalf("sample = %+v (mbps %v)", s, s.Mbps)
	}
	if s.RecordedAt.Before(before) || s.RecordedAt.After(time.Now().Add(time.Second)) {
		t.Fatalf("recorded_at = %v, want the time of the run", s.RecordedAt)
	}
	if len(r.published) != 1 {
		t.Fatalf("published = %+v, want one", r.published)
	}
	p := r.published[0]
	if p.ID != s.ID || p.TestID != "st" || p.DeviceID != "d1" || p.Mbps == nil || *p.Mbps != *s.Mbps ||
		p.Bytes != s.Bytes || p.DurationMs != s.DurationMs || p.Error != "" || !p.RecordedAt.Equal(s.RecordedAt) {
		t.Fatalf("published = %+v, want the stored sample %+v", p, s)
	}
}

// Without a source address the fetch names none.
func TestSpeedTestWithoutASourceAddress(t *testing.T) {
	r := newSpeedRig(t)
	fake := routerostest.NewDevice(t)
	fake.SetReply("/tool/fetch", finishedFetch()...)
	dev := deviceAt("d1", fake, "")
	mustCreateDevice(t, r.db, &dev)
	r.addTest(t, queries.SpeedTest{ID: "st", DeviceID: "d1", URL: "http://192.0.2.1/x", Enabled: true})
	r.poll()
	if got := fake.Args(); len(got) != 1 || !slices.Equal(got[0], []string{"=url=http://192.0.2.1/x", "=output=none"}) {
		t.Fatalf("words = %q", got)
	}
}

// A test that cannot run records why, as a sample without a throughput, and
// publishes it: the device offline or "not responding", gone, refusing the
// fetch, or not answering at all. Nothing is sent to a device that is not
// online. A disabled test does nothing.
func TestSpeedTestRecordsWhyItCouldNotRun(t *testing.T) {
	trapping := routerostest.NewDevice(t)
	trapping.SetTrap("/tool/fetch", "not enough permissions (9)")
	unused := routerostest.NewDevice(t)
	closed := routerostest.NewDevice(t)
	dead := deviceAt("dead", closed, "")
	dead.APIPort = 1 // nothing listens there

	for _, tc := range []struct {
		name string
		dev  *queries.Device // nil: the test points at no device
		want string
		sent bool // a command reached the device
	}{
		{name: "offline", dev: withStatus(deviceAt("down", unused, ""), "offline"), want: "device is offline"},
		{name: "not responding", dev: withStatus(deviceAt("quiet", unused, ""), "unknown"), want: "device is unknown"},
		{name: "gone", want: "device no longer exists"},
		{name: "trap", dev: withStatus(deviceAt("d1", trapping, ""), "online"), want: "not enough permissions", sent: true},
		{name: "no session", dev: &dead, want: "refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSpeedRig(t)
			devID := "ghost"
			if tc.dev != nil {
				d := *tc.dev
				mustCreateDevice(t, r.db, &d)
				devID = d.ID
			}
			r.addTest(t, queries.SpeedTest{ID: "st", DeviceID: devID, URL: "http://192.0.2.1/x", Enabled: true})
			r.addTest(t, queries.SpeedTest{ID: "off", DeviceID: devID, URL: "http://192.0.2.1/x", Enabled: false})
			before := len(trapping.Commands())

			r.poll()

			got := r.samples(t, "st")
			if len(got) != 1 || got[0].DeviceID != devID || got[0].Mbps != nil || !strings.Contains(got[0].Error, tc.want) {
				t.Fatalf("samples = %+v, want one with error %q", got, tc.want)
			}
			if len(r.published) != 1 || r.published[0].Error != got[0].Error || r.published[0].ID != got[0].ID {
				t.Fatalf("published = %+v", r.published)
			}
			if off := r.samples(t, "off"); len(off) != 0 {
				t.Fatalf("a disabled test ran: %+v", off)
			}
			if sent := len(trapping.Commands()) > before; sent != tc.sent {
				t.Fatalf("sent to the device = %v, want %v", sent, tc.sent)
			}
			if unused.Conns() != 0 {
				t.Fatalf("a device that is not online was contacted (%d connection(s))", unused.Conns())
			}
		})
	}
}

// A paused device's test is skipped without a sample and without a session.
func TestSpeedTestSkipsAPausedDevice(t *testing.T) {
	r := newSpeedRig(t)
	fake := routerostest.NewDevice(t)
	dev := deviceAt("d1", fake, "")
	mustCreateDevice(t, r.db, &dev)
	if err := queries.PauseDevicePolling(r.db, "d1", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	r.addTest(t, queries.SpeedTest{ID: "st", DeviceID: "d1", URL: "http://192.0.2.1/x", Enabled: true})
	r.poll()
	if got := r.samples(t, "st"); len(got) != 0 || len(r.published) != 0 || fake.Conns() != 0 {
		t.Fatalf("paused: samples %+v, published %+v, connections %d", got, r.published, fake.Conns())
	}
}

func withStatus(d queries.Device, status string) *queries.Device {
	d.Status = status
	return &d
}

// speedtest_interval is re-read each cycle: whole seconds between 5 minutes
// and a week, anything unreadable the constructed default.
func TestSpeedTestIntervalSetting(t *testing.T) {
	db := pollerTestDB(t)
	p := newSpeedTestOn(db, ws.NewHub(), 6*time.Hour)
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"", 6 * time.Hour}, {"soon", 6 * time.Hour}, {" 600 ", 10 * time.Minute},
		{"60", 5 * time.Minute}, {"-1", 5 * time.Minute}, {"999999999", 7 * 24 * time.Hour},
	} {
		if err := queries.SetSetting(db, "speedtest_interval", tc.value); err != nil {
			t.Fatal(err)
		}
		if got := p.currentInterval(); got != tc.want {
			t.Errorf("speedtest_interval %q = %v, want %v", tc.value, got, tc.want)
		}
	}
}

// The monolith's ConfigSource lists the enabled tests and says of each device
// what a speed test needs to know: its liveness verdict and the end of its
// pause.
func TestDBConfigListsTheSpeedTestsAndThePauseAndStatus(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "held", Address: "192.0.2.30"})
	mustCreateDevice(t, db, &queries.Device{ID: "quiet", Address: "192.0.2.31", Status: "unknown"})
	until := time.Now().Add(time.Hour).Truncate(time.Second)
	if err := queries.PauseDevicePolling(db, "held", until); err != nil {
		t.Fatal(err)
	}
	for _, test := range []queries.SpeedTest{
		{ID: "a", DeviceID: "quiet", URL: "http://192.0.2.1/a", SrcAddress: "192.0.2.77", Enabled: true},
		{ID: "b", DeviceID: "held", URL: "http://192.0.2.1/b", Enabled: false},
	} {
		if err := queries.CreateSpeedTest(db, &test); err != nil {
			t.Fatal(err)
		}
	}
	cfg := monolithSeams(db, nil, nil, NewCadence(db, nil), time.Now).Config

	tests, err := cfg.SpeedTests()
	want := []edgeproto.SpeedTestSpec{{ID: "a", DeviceID: "quiet", URL: "http://192.0.2.1/a", SrcAddress: "192.0.2.77"}}
	if err != nil || !slices.Equal(tests, want) {
		t.Fatalf("SpeedTests = %+v, %v; want %+v", tests, err, want)
	}
	specs, err := cfg.Devices()
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]edgeproto.DeviceSpec{}
	for _, s := range specs {
		byID[s.ID] = s
	}
	if s := byID["held"]; !s.Paused || !s.PausedUntil.Equal(until) || s.Status != "online" {
		t.Errorf("held = paused %v until %v status %q, want until %v", s.Paused, s.PausedUntil, s.Status, until)
	}
	if s := byID["quiet"]; s.Paused || !s.PausedUntil.IsZero() || s.Status != "unknown" || s.Online {
		t.Errorf("quiet = paused %v until %v status %q online %v", s.Paused, s.PausedUntil, s.Status, s.Online)
	}

	db.Close()
	if tests, err := cfg.SpeedTests(); err == nil {
		t.Errorf("SpeedTests on a closed database = %+v and no error", tests)
	}
}

// When the device list cannot be read nothing is known of the device: the
// test is not run and nothing is reported — not "device no longer exists".
func TestSpeedTestReportsNothingWithoutTheDeviceList(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "d1", Address: "192.0.2.30"})
	if err := queries.CreateSpeedTest(db, &queries.SpeedTest{ID: "st", DeviceID: "d1", URL: "http://192.0.2.1/x", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	seams := monolithSeams(db, nil, nil, NewCadence(db, nil), time.Now)
	rec := &emitRecorder{}
	cfg := &failingConfig{ConfigSource: seams.Config, fail: true}
	NewSpeedTestPoller(Seams{Config: cfg, Dedicated: seams.Dedicated, Sink: rec}, time.Hour, nil).poll(context.Background())
	if len(rec.emits) != 0 {
		t.Fatalf("reported %+v", rec.emits)
	}
}

// One run is one Emit of its own, without a transaction: what was measured,
// about the test, observed when the run ended on the loop's clock.
func TestSpeedTestReportsTheRunToTheSink(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "down", Address: "192.0.2.30", Status: "offline"})
	if err := queries.CreateSpeedTest(db, &queries.SpeedTest{ID: "st", DeviceID: "down", URL: "http://192.0.2.1/x", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	seams := monolithSeams(db, nil, nil, NewCadence(db, nil), time.Now)
	rec := &emitRecorder{}
	clock := &testClock{t: at(12, 0, 0)}
	NewSpeedTestPoller(Seams{Config: seams.Config, Dedicated: seams.Dedicated, Sink: rec}, time.Hour, clock.now).
		poll(context.Background())
	want := edgeproto.Observation{Kind: edgeproto.KindSpeedTestRun, Subject: "st", ObservedAt: at(12, 0, 0).UTC(),
		Body: edgeproto.SpeedTestRun{DeviceID: "down", Error: "device is offline"}}
	if len(rec.emits) != 1 || rec.txs[0] != nil || len(rec.emits[0]) != 1 || !reflect.DeepEqual(rec.emits[0][0], want) {
		t.Fatalf("emits = %+v (txs %v), want one of %+v", rec.emits, rec.txs, want)
	}
}

// The stored-login dial of a device whose row is gone says so, and dials
// nothing.
func TestStoredLoginDialOfAMissingDevice(t *testing.T) {
	link, end, err := storedLoginDial{db: pollerTestDB(t)}.Dedicated(context.Background(), "ghost", time.Second)
	if err == nil || err.Error() != "device no longer exists" || link != nil || end != nil {
		t.Fatalf("Dedicated = %v, %v, %v", link, end != nil, err)
	}
}

// countedDedicated is a DedicatedExec handing out one scripted link, keeping
// the deadline asked for and how often the session was ended.
type countedDedicated struct {
	link    routeros.Runner
	timeout time.Duration
	ended   int
}

func (d *countedDedicated) Dedicated(_ context.Context, _ string, timeout time.Duration) (routeros.Runner, func(), error) {
	d.timeout = timeout
	return d.link, func() { d.ended++ }, nil
}

// A run ends the session it opened, once, whether the fetch worked or not,
// and asks for a session whose commands may run as long as a download takes.
func TestSpeedTestEndsItsSession(t *testing.T) {
	online := &edgeproto.DeviceSpec{ID: "d1", Online: true, Status: "online"}
	test := edgeproto.SpeedTestSpec{ID: "st", DeviceID: "d1", URL: "http://192.0.2.1/x"}
	for name, link := range map[string]*fakeRunner{
		"measured": {byCmd: map[string]fakeReply{"/tool/fetch": rep(finishedFetch()...)}},
		"refused":  {byCmd: map[string]fakeReply{}},
	} {
		exec := &countedDedicated{link: link}
		run, _ := measureSpeed(context.Background(), exec, test, online)
		if exec.ended != 1 || exec.timeout != 120*time.Second {
			t.Errorf("%s: session ended %d times, deadline %v (run %+v)", name, exec.ended, exec.timeout, run)
		}
	}
}

// The stored-login dial's end closes the session: nothing can be sent on the
// link afterwards.
func TestStoredLoginDialEndClosesTheSession(t *testing.T) {
	routeros.SetDialPolicy(nil)
	db := pollerTestDB(t)
	fake := routerostest.NewDevice(t)
	dev := deviceAt("d1", fake, "")
	mustCreateDevice(t, db, &dev)
	link, end, err := storedLoginDial{db: db}.Dedicated(context.Background(), "d1", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := link.Run("/system/identity/print"); err != nil {
		t.Fatalf("on the open session: %v", err)
	}
	end()
	if _, err := link.Run("/system/identity/print"); err == nil {
		t.Fatal("a command still ran after the session was ended")
	}
	if got := fake.Commands(); len(got) != 1 {
		t.Fatalf("commands = %q, want the one before the end", got)
	}
}
