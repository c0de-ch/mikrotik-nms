package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/devsched"
	"github.com/mikrotik-nms/backend/internal/poller"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/routeros/routerostest"
)

// laneHold is a reservation of a test's slow lane.
type laneHold struct {
	session, release func()
}

func (h laneHold) Session() {
	if h.session != nil {
		h.session()
	}
}

func (h laneHold) Release() {
	if h.release != nil {
		h.release()
	}
}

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
	var body struct{ Error string }
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if !strings.Contains(body.Error, "command budget is used up") {
		t.Errorf("a refusal for the budget says %q", body.Error)
	}
	// A limit of the slow lane is named, with a wait a person can read: not
	// "the budget", and not "shortly" for half an hour.
	for _, c := range []struct {
		after time.Duration
		want  string
	}{
		{29*time.Minute + 18*time.Second, "not started: a speed test ran on this device less than 30 minutes ago — try again in 30 min"},
		{10 * time.Second, "not started: a speed test ran on this device less than 30 minutes ago — try again in 10 s"},
		{90 * time.Second, "not started: a speed test ran on this device less than 30 minutes ago — try again in 2 min"},
	} {
		rec = httptest.NewRecorder()
		writeSchedRefusal(rec, &devsched.BusyError{RetryAfter: c.after, Why: "a speed test ran on this device less than 30 minutes ago"})
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusTooManyRequests || body.Error != c.want {
			t.Errorf("a slow-lane refusal for %v = %d %q, want %q", c.after, rec.Code, body.Error, c.want)
		}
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
	s.slow = func(id string, kind devsched.SlowKind) (poller.SlowHold, error) {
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
	s.slow = func(string, devsched.SlowKind) (poller.SlowHold, error) {
		return laneHold{release: func() { close(released) }}, nil
	}
	if rec := doJSON(t, h, http.MethodPost, "/connectivity/targets/isp/traceroute", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("traceroute with the lane open = %d %s", rec.Code, rec.Body.String())
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the traceroute's slow-lane session was never released")
	}
}

// recordedLane is a slow lane that records what is asked of it and refuses
// the devices in refuse.
type recordedLane struct {
	mu       sync.Mutex
	asked    []string // "<device> <kind>"
	held     map[string]bool
	releases int
	refuse   map[string]error
}

func (l *recordedLane) lane(deviceID string, kind devsched.SlowKind) (poller.SlowHold, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = append(l.asked, deviceID+" "+string(kind))
	if err := l.refuse[deviceID]; err != nil {
		return nil, err
	}
	if l.held == nil {
		l.held = map[string]bool{}
	}
	l.held[deviceID] = true
	return laneHold{release: func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.held[deviceID] = false
		l.releases++
	}}, nil
}

func (l *recordedLane) state(deviceID string) (held bool, asked []string, releases int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held[deviceID], append([]string(nil), l.asked...), l.releases
}

// A channel or RouterBOARD change reserves its device's slow lane for its
// session: held while the device is told, given back afterwards — also when
// the login is refused — and a device the lane refuses is not dialled but
// named in the errors, while the others are changed.
func TestFirmwareActionsReserveTheSlowLane(t *testing.T) {
	s, r := firmwareTestServer(t)
	free, busy := routerostest.NewDevice(t), routerostest.NewDevice(t)
	protected, err := routerostest.NewDeviceOn(t, "127.0.0.2")
	if err != nil {
		t.Skipf("no second loopback address here: %v", err)
	}
	free.SetReply("/system/package/update/print", map[string]string{"channel": "long-term", "installed-version": "7.12.1"})
	for _, d := range []queries.Device{
		{ID: "a", Identity: "sw-a", Address: free.Host, APIPort: free.Port},
		{ID: "b", Identity: "sw-b", Address: "localhost", APIPort: busy.Port},
		{ID: "c", Identity: "sw-c", Address: protected.Host, APIPort: protected.Port},
	} {
		d.Username, d.Status = "nms", "online"
		if err := queries.CreateDevice(s.db, &d); err != nil {
			t.Fatal(err)
		}
	}
	lane := &recordedLane{refuse: map[string]error{
		"b": &devsched.BusyError{DeviceID: "b", RetryAfter: 10 * time.Second},
		"c": &devsched.ProtectedError{DeviceID: "c", Level: devclass.ProtectShed},
	}}
	s.slow = lane.lane
	heldAtSet := false
	free.OnCommand("/system/package/update/set", func() { heldAtSet, _, _ = lane.state("a") })

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/firmware/channel",
		strings.NewReader(`{"device_ids":["b","c","a"],"channel":"long-term","username":"admin","password":"typed"}`)))
	var resp struct {
		Changed int      `json:"changed"`
		Errors  []string `json:"errors"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if rec.Code != http.StatusOK || resp.Changed != 1 || len(resp.Errors) != 2 {
		t.Fatalf("channel = %d %s, want one device changed and two refused", rec.Code, rec.Body.String())
	}
	if !strings.Contains(resp.Errors[0], "sw-b: not started: a speed test, a traceroute or another firmware action is running on sw-b") ||
		!strings.Contains(resp.Errors[1], "sw-c: not started: the NMS is backing off from sw-c (protect mode)") {
		t.Errorf("errors = %q", resp.Errors)
	}
	if busy.Conns() != 0 || protected.Conns() != 0 {
		t.Errorf("refused devices were dialled: %d and %d connections", busy.Conns(), protected.Conns())
	}
	held, asked, releases := lane.state("a")
	if want := []string{"b firmware", "c firmware", "a firmware"}; !slices.Equal(asked, want) {
		t.Errorf("the lane was asked for %q, want %q", asked, want)
	}
	if !heldAtSet || held || releases != 1 {
		t.Errorf("the lane of the changed device: held while it was told %v, held afterwards %v, %d releases; want true, false, 1",
			heldAtSet, held, releases)
	}

	// A refused login gives the lane back too.
	free.RefuseLogins(true)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/firmware/routerboard",
		strings.NewReader(`{"device_ids":["a"],"username":"admin","password":"wrong"}`)))
	if held, _, releases := lane.state("a"); held || releases != 2 {
		t.Errorf("after a refused login: held %v, %d releases; want the lane given back", held, releases)
	}
}

// An upgrade job is handed the server's slow lane: each of its devices is
// reserved before the job's first session to it.
func TestUpgradeJobIsHandedTheSlowLane(t *testing.T) {
	old := routeros.UpdateCheckPoll
	routeros.UpdateCheckPoll = time.Millisecond
	t.Cleanup(func() { routeros.UpdateCheckPoll = old })
	s, r := firmwareTestServer(t)
	go s.hub.Run()
	fake := routerostest.NewDevice(t)
	fake.SetReply("/system/package/update/print", map[string]string{
		"channel": "stable", "installed-version": "7.16.2", "latest-version": "7.17", "status": "New version is available",
	})
	if err := queries.CreateDevice(s.db, &queries.Device{ID: "d", Identity: "d1", Address: fake.Host, APIPort: fake.Port, Username: "nms", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	lane := &recordedLane{}
	s.slow = lane.lane
	heldAtCheck := make(chan bool, 1)
	fake.OnCommand("/system/package/update/check-for-updates", func() {
		held, _, _ := lane.state("d")
		select {
		case heldAtCheck <- held:
		default:
		}
	})

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/firmware/upgrade",
		strings.NewReader(`{"device_ids":["d"],"reboot":false,"username":"admin","password":"typed"}`)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upgrade = %d %s", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var status string
		_ = s.db.QueryRow(`SELECT status FROM upgrade_jobs`).Scan(&status)
		if status == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the job did not finish (status %q)", status)
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case held := <-heldAtCheck:
		if !held {
			t.Error("the device was told to check for updates without its slow lane reserved")
		}
	default:
		t.Fatal("the job never reached the device")
	}
	if held, asked, releases := lane.state("d"); held || releases != 1 || !slices.Equal(asked, []string{"d firmware"}) {
		t.Errorf("after the job: held %v, asked %q, %d releases; want one reservation given back", held, asked, releases)
	}
}

// An approval whose verification the per-device scheduler does not let
// through is answered 429 and decides nothing: the proposal stays pending,
// the address is untouched, nothing is audited — and it can be approved again.
func TestApproveAddressProposal_SchedulerRefusalDecidesNothing(t *testing.T) {
	f := newProposalFixture(t)
	f.fake.Reply("/system/resource/print", map[string]string{"board-name": "cAP ax", "version": "7.16"})
	f.fake.Reply("/interface/print", map[string]string{"name": "ether1", "type": "ether", "mac-address": "04:F4:1C:00:00:56"})
	sched := devsched.New(func(string) devclass.Class { return devclass.C1 }, nil)
	f.s.turn = func(ctx context.Context, id string, run routeros.Runner) routeros.Runner {
		return sched.Turn(ctx, id, devsched.Interactive, run)
	}
	// The device's six commands are used up but for one: the first read
	// runs, the MAC read is refused.
	spent := sched.Turn(context.Background(), "d1", devsched.Interactive, noReply{})
	for i := 0; i < 5; i++ {
		if _, err := spent.Run("/system/identity/print"); err != nil {
			t.Fatal(err)
		}
	}
	rec, _ := f.post("approve")
	var body struct{ Code string }
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusTooManyRequests || body.Code != CodeDeviceBusy || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("approve beyond the budget = %d %s, want 429 device_busy with Retry-After", rec.Code, rec.Body.String())
	}
	if got := f.address(); got != "192.0.2.56" {
		t.Fatalf("address changed to %s on a refused read", got)
	}
	if a := f.auditActions(); len(a) != 0 {
		t.Fatalf("audit = %v, want nothing", a)
	}
	ps, err := queries.ListAddressProposals(f.s.db, queries.ProposalPending, 0)
	if err != nil || len(ps) != 1 {
		t.Fatalf("pending proposals = %+v (%v), want it still pending", ps, err)
	}
	if got, want := f.fake.Commands(), []string{"/system/resource/print"}; !slices.Equal(got, want) {
		t.Errorf("the device got %q, want %q: the refused read was sent, or the first was not", got, want)
	}

	// With the budget back the same proposal is approved.
	f.s.turn = nil
	if rec, p := f.post("approve"); rec.Code != http.StatusOK || p.Status != queries.ProposalApproved {
		t.Fatalf("approve again = %d %s", rec.Code, rec.Body.String())
	}
}

// An approval is carried through when the request that asked for it has
// ended: the scheduler's turn is not the request's.
func TestApproveAddressProposal_OutlivesItsRequest(t *testing.T) {
	f := newProposalFixture(t)
	f.fake.Reply("/system/resource/print", map[string]string{"board-name": "cAP ax", "version": "7.16"})
	f.fake.Reply("/interface/print", map[string]string{"name": "ether1", "type": "ether", "mac-address": "04:F4:1C:00:00:56"})
	sched := devsched.New(func(string) devclass.Class { return devclass.C1 }, nil)
	f.s.turn = func(ctx context.Context, id string, run routeros.Runner) routeros.Runner {
		return sched.Turn(ctx, id, devsched.Interactive, run)
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/devices/address-proposals/"+strconv.FormatInt(f.id, 10)+"/approve", nil).WithContext(gone)
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || f.address() != f.fake.Host {
		t.Fatalf("approve by a request that is gone = %d %s, address %s; want the move committed", rec.Code, rec.Body.String(), f.address())
	}
}

// noReply answers every command with an empty reply.
type noReply struct{}

func (noReply) Run(string, ...string) (*routeros.Reply, error) { return &routeros.Reply{}, nil }
