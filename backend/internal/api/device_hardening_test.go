package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/auth"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/devsched"
	"github.com/mikrotik-nms/backend/internal/hardening"
	"github.com/mikrotik-nms/backend/internal/poller"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/routeros/routerostest"
)

type hardeningView struct {
	DeviceID string `json:"device_id"`
	Identity string `json:"identity"`
	Current  struct {
		Username string `json:"username"`
		Port     int    `json:"port"`
		UseTLS   bool   `json:"use_tls"`
		Pinned   bool   `json:"pinned"`
	} `json:"current"`
	Plan hardening.Plan `json:"plan"`
}

// outboundIs makes the NMS's sessions leave from addr ("" = unknown) for the
// test.
func outboundIs(t *testing.T, addr string) {
	t.Helper()
	old := outboundAddress
	outboundAddress = func(string, int) (netip.Addr, bool) {
		if addr == "" {
			return netip.Addr{}, false
		}
		return netip.MustParseAddr(addr), true
	}
	t.Cleanup(func() { outboundAddress = old })
}

func hardeningOf(t *testing.T, s *Server, id string) (int, hardeningView) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/devices/"+id+"/hardening", nil)
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	s.handleDeviceHardening(rec, req)
	var view hardeningView
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
			t.Fatalf("hardening view: %v in %s", err, rec.Body.String())
		}
	}
	return rec.Code, view
}

func planText(p hardening.Plan) string {
	var b strings.Builder
	for _, steps := range [][]hardening.Step{p.Prepare, p.Tighten, p.Rollback} {
		for _, s := range steps {
			b.WriteString(strings.Join(s.Commands, "\n") + "\n")
		}
	}
	return b.String()
}

// The plan of a device is built from its row and the address its sessions
// come from — and costs the device nothing: no connection is opened.
func TestDeviceHardeningPlan(t *testing.T) {
	db := newTestDB(t)
	fake := routerostest.NewDevice(t)
	s := &Server{db: db, pool: routeros.NewPool(), cfg: &config.Config{Pollers: config.PollersLocal}}
	if err := queries.CreateDevice(db, &queries.Device{ID: "d", Identity: "wlan-ap02", Address: fake.Host, APIPort: fake.Port,
		Username: "admin", PasswordEnc: "secret", ROSVersion: "7.25.2 (stable)", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	outboundIs(t, "192.0.2.222")

	code, view := hardeningOf(t, s, "d")
	if code != http.StatusOK || view.Plan.State != hardening.StateTodo || view.Plan.Account != hardening.AccountPoll {
		t.Fatalf("plan = %d %+v", code, view.Plan)
	}
	if view.DeviceID != "d" || view.Identity != "wlan-ap02" || view.Current.Username != "admin" || view.Current.Port != fake.Port ||
		view.Current.UseTLS || view.Current.Pinned {
		t.Errorf("view = %+v", view)
	}
	text := planText(view.Plan)
	for _, want := range []string{
		"/user add name=nms-poll group=nms-poll address=192.0.2.222/32 password=<PASSWORD> ",
		"common-name=wlan-ap02 subject-alt-name=IP:" + fake.Host + " ",
		"/ip service set api-ssl certificate=nms-api tls-version=only-1.2 available-from=192.0.2.222/32 ",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("plan lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "secret") {
		t.Error("the stored password reached the plan")
	}
	if fake.Conns() != 0 {
		t.Errorf("building the plan opened %d connections to the device", fake.Conns())
	}
	if code, _ := hardeningOf(t, s, "missing"); code != http.StatusNotFound {
		t.Errorf("unknown device: %d", code)
	}

	// The setting names the address the devices see where it is not the one
	// this host sends from.
	if err := queries.SetSetting(db, "nms_source_addresses", " 198.51.100.7, junk ,198.51.100.7"); err != nil {
		t.Fatal(err)
	}
	if _, view := hardeningOf(t, s, "d"); len(view.Plan.Sources) != 1 || view.Plan.Sources[0] != "198.51.100.7" ||
		strings.Contains(planText(view.Plan), "192.0.2.222") {
		t.Errorf("with nms_source_addresses set: sources %q", view.Plan.Sources)
	}

	// Neither known: the plan says so and offers nothing to type.
	if err := queries.SetSetting(db, "nms_source_addresses", ""); err != nil {
		t.Fatal(err)
	}
	outboundIs(t, "")
	if _, view := hardeningOf(t, s, "d"); view.Plan.State != hardening.StateBlocked || len(view.Plan.Blockers) != 1 || len(view.Plan.Prepare) != 0 {
		t.Errorf("no source address: %+v", view.Plan)
	}
}

// A device already on its own account over pinned TLS has nothing left to do.
func TestDeviceHardeningDone(t *testing.T) {
	db := newTestDB(t)
	s := &Server{db: db, pool: routeros.NewPool(), cfg: &config.Config{Pollers: config.PollersLocal}}
	if err := queries.CreateDevice(db, &queries.Device{ID: "d", Identity: "wlan-ap02", Address: "192.0.2.34", APIPort: 8729,
		Username: hardening.AccountPoll, UseTLS: true, PinCertSHA256: strings.Repeat("ab", 32), ROSVersion: "7.25.2", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	outboundIs(t, "192.0.2.222")
	code, view := hardeningOf(t, s, "d")
	if code != http.StatusOK || view.Plan.State != hardening.StateDone || !view.Current.Pinned || !view.Current.UseTLS ||
		len(view.Plan.Prepare) != 0 {
		t.Fatalf("a device on nms-poll over pinned TLS: %d %+v", code, view)
	}
}

// What the NMS runs from a device decides its account: an enabled speed test
// or a ping target that pings from it makes it a probe source; a disabled
// one, one on another device and a target pinged from the host do not.
func TestDeviceHardeningProbeSources(t *testing.T) {
	db := newTestDB(t)
	s := &Server{db: db, pool: routeros.NewPool(), cfg: &config.Config{Pollers: config.PollersLocal}}
	for _, d := range []queries.Device{
		{ID: "rtr", Identity: "router", Address: "192.0.2.1"},
		{ID: "sw", Identity: "switch", Address: "192.0.2.2"},
	} {
		d.APIPort, d.Username, d.ROSVersion, d.Status = 8728, "admin", "7.16.2", "online"
		if err := queries.CreateDevice(db, &d); err != nil {
			t.Fatal(err)
		}
		// Probed as strong: an unprobed device is budgeted as the weakest
		// class, and warned about as one.
		if _, err := db.Exec(`UPDATE devices SET device_class = 'C3' WHERE id = ?`, d.ID); err != nil {
			t.Fatal(err)
		}
	}
	outboundIs(t, "192.0.2.222")
	account := func(id string) (string, []string) {
		t.Helper()
		_, view := hardeningOf(t, s, id)
		return view.Plan.Account, view.Plan.Warnings
	}
	if got, _ := account("rtr"); got != hardening.AccountPoll {
		t.Fatalf("nothing probed from it: account %q", got)
	}
	// A device never probed is budgeted as class C1: the plan warns of its CPU.
	if _, err := db.Exec(`UPDATE devices SET device_class = '' WHERE id = 'sw'`); err != nil {
		t.Fatal(err)
	}
	if _, warnings := account("sw"); len(warnings) != 1 || !strings.Contains(warnings[0], "weak CPU") {
		t.Errorf("an unprobed device: warnings %q", warnings)
	}
	if _, err := db.Exec(`UPDATE devices SET device_class = 'C3' WHERE id = 'sw'`); err != nil {
		t.Fatal(err)
	}

	// What does not count.
	if err := queries.CreateSpeedTest(db, &queries.SpeedTest{ID: "off", DeviceID: "rtr", URL: "http://198.51.100.9/10MB.bin", Enabled: false}); err != nil {
		t.Fatal(err)
	}
	if err := queries.CreateSpeedTest(db, &queries.SpeedTest{ID: "other", DeviceID: "sw", URL: "http://198.51.100.9/10MB.bin", Label: "on the switch", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := queries.CreatePingTarget(db, &queries.PingTarget{ID: "host", Kind: "internet", Address: "203.0.113.53",
		DeviceID: "rtr", ProbeFrom: queries.ProbeFromHost, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if got, warnings := account("rtr"); got != hardening.AccountPoll || len(warnings) != 0 {
		t.Errorf("a disabled test, another device's and a host ping: account %q, warnings %q", got, warnings)
	}
	if got, _ := account("sw"); got != hardening.AccountProbe {
		t.Errorf("the device with the enabled speed test: account %q", got)
	}

	// What does.
	if err := queries.CreateSpeedTest(db, &queries.SpeedTest{ID: "on", DeviceID: "rtr", URL: "http://speed.example.net/100MB.bin", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := queries.CreatePingTarget(db, &queries.PingTarget{ID: "isp", Kind: "internet", Address: "203.0.113.53", Label: "ISP path",
		DeviceID: "rtr", SrcInterface: "ether1", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	got, warnings := account("rtr")
	if got != hardening.AccountProbe || len(warnings) != 1 ||
		!strings.Contains(warnings[0], `speed test "speed.example.net", ping target "ISP path"`) {
		t.Errorf("a probe source: account %q, warnings %q", got, warnings)
	}
}

// The plan is an admin's: it is the recipe for a device's logins.
func TestDeviceHardeningIsAdminOnly(t *testing.T) {
	db := newTestDB(t)
	cfg := &config.Config{JWTSecret: strings.Repeat("s", 40)}
	h := NewRouter(db, nil, cfg, nil, nil, nil, nil, nil, nil, nil, nil, poller.Scheduling{})
	if err := queries.CreateDevice(db, &queries.Device{ID: "dev1", Address: "192.0.2.9", Identity: "sw", Username: "u", PasswordEnc: "p",
		APIPort: 8728, Status: "online", Tags: "[]", ROSVersion: "7.16.2"}); err != nil {
		t.Fatal(err)
	}
	for role, want := range map[string]int{"viewer": http.StatusForbidden, "admin": http.StatusOK} {
		u := &queries.User{ID: "id-" + role, Username: role, PasswordHash: "x", Role: role}
		if err := queries.CreateUser(db, u); err != nil {
			t.Fatal(err)
		}
		pair, err := auth.GenerateTokenPair(cfg.JWTSecret, u.ID, u.Username, u.Role, 0, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/devices/dev1/hardening", nil)
		req.Header.Set("Authorization", "Bearer "+pair.AccessToken)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%s GET the hardening plan: %d, want %d", role, rec.Code, want)
		}
	}
}

// loginTestFixture: a device stored on the plain API whose API-SSL side is a
// TLS fake — as a device is after its hardening plan was carried out and
// before it is switched over.
type loginTestFixture struct {
	t    *testing.T
	s    *Server
	fake *routerostest.Device
}

func newLoginTestFixture(t *testing.T) *loginTestFixture {
	t.Helper()
	db := newTestDB(t)
	fake := routerostest.NewTLSDevice(t)
	fake.SetReply("/system/resource/print", map[string]string{"board-name": "cAP ax", "version": "7.25.2 (stable)"})
	fake.SetCount("/log/print", 120)
	fake.SetCount("/user/active/print", 1)
	fake.SetReply("/interface/monitor-traffic", map[string]string{"name": "ether1", "rx-bits-per-second": "1000"})
	// The read-only account: a test command is refused.
	fake.SetTrap("/ping", "not enough permissions (9)")
	s := &Server{db: db, pool: routeros.NewPool(), cfg: &config.Config{Pollers: config.PollersLocal}}
	if err := queries.CreateDevice(db, &queries.Device{ID: "d", Identity: "wlan-ap02", Address: fake.Host, APIPort: 8728,
		Username: "admin", PasswordEnc: "stored-secret", Board: "cAP ax", ROSVersion: "7.25.2 (stable)", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	if err := queries.UpsertInterface(db, &queries.Interface{ID: "d:ether1", DeviceID: "d", Name: "ether1", Type: "ether", Running: true}); err != nil {
		t.Fatal(err)
	}
	return &loginTestFixture{t: t, s: s, fake: fake}
}

func (f *loginTestFixture) test(body string) (int, loginTest, *httptest.ResponseRecorder) {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/devices/d/hardening/test", strings.NewReader(body))
	req.SetPathValue("id", "d")
	rec := httptest.NewRecorder()
	f.s.handleTestHardenedLogin(rec, req)
	var out loginTest
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			f.t.Fatalf("login test: %v in %s", err, rec.Body.String())
		}
	}
	return rec.Code, out, rec
}

func (f *loginTestFixture) body(pin string) string {
	return `{"username":"nms-poll","password":"typed-secret","port":` + strconv.Itoa(f.fake.Port) + `,"pin_cert_sha256":"` + pin + `"}`
}

// The login a plan ends in is tried before the device is switched: one
// pinned API-SSL session, the handful of checks on it, and nothing changed —
// the device's row is as it was, the typed password is nowhere.
func TestHardenedLoginTestPasses(t *testing.T) {
	f := newLoginTestFixture(t)
	code, out, rec := f.test(f.body(f.fake.Fingerprint()))
	if code != http.StatusOK || !out.OK || out.Stage != stageChecks {
		t.Fatalf("login test = %d %s", code, rec.Body.String())
	}
	want := []string{"/system/resource/print", "/log/print", "/user/active/print", "/interface/monitor-traffic", "/ping"}
	if got := f.fake.Commands(); !slices.Equal(got, want) {
		t.Errorf("the device was asked %q, want %q", got, want)
	}
	if len(out.Checks) != 5 {
		t.Fatalf("checks = %+v", out.Checks)
	}
	for _, c := range out.Checks {
		if !c.Passed {
			t.Errorf("check %s: outcome %q (%s), want passed", c.Key, c.Outcome, c.Detail)
		}
	}
	if last := out.Checks[4]; last.Key != hardening.CheckTest || last.Outcome != hardening.OutcomeDenied || last.Detail != "" {
		t.Errorf("the test-policy check of a read-only account: %+v, want refused and passed", last)
	}
	if strings.Contains(rec.Body.String(), "typed-secret") {
		t.Error("the typed password is in the answer")
	}
	d, err := queries.GetDevice(f.s.db, "d")
	if err != nil || d.Username != "admin" || d.UseTLS || d.PinCertSHA256 != "" || d.APIPort != 8728 {
		t.Errorf("the test changed the device's row: %+v (%v)", d, err)
	}
	if f.s.pool.Get("d") != nil {
		t.Error("the test used the pool")
	}
	es, _ := queries.ListAuditLog(f.s.db, "d", 10)
	if len(es) != 1 || es[0].Action != "hardening_login_tested" || es[0].Detail != "passed" {
		t.Errorf("audit = %+v", es)
	}
}

// What can be wrong is told apart: another certificate (no login is sent),
// a refused login, no session at all — and a login that works but may not do
// what the NMS needs, or may do more than it should.
func TestHardenedLoginTestFailures(t *testing.T) {
	f := newLoginTestFixture(t)
	// As main installs it: a pin mismatch on a device's own session records
	// the finding behind the tls_pin_mismatch alert.
	t.Cleanup(poller.InstallRouterOSHooks(f.s.db))

	// Another certificate than the pasted fingerprint's.
	code, out, rec := f.test(f.body(strings.Repeat("ab", 32)))
	if code != http.StatusOK || out.OK || out.Stage != stageCertificate || f.fake.Logins() != 0 {
		t.Fatalf("another certificate = %d %s after %d logins; want it named and no login sent", code, rec.Body.String(), f.fake.Logins())
	}
	if strings.Contains(rec.Body.String(), f.fake.Fingerprint()) {
		t.Error("the answer hands out the certificate's fingerprint: it must come from the device's own print")
	}
	var findings int
	_ = f.s.db.QueryRow(`SELECT COUNT(*) FROM device_findings`).Scan(&findings)
	if findings != 0 {
		t.Errorf("a mistyped fingerprint in a test recorded %d device findings", findings)
	}

	// A refused login.
	f.fake.RefuseLogins(true)
	if _, out, rec := f.test(f.body(f.fake.Fingerprint())); out.OK || out.Stage != stageLogin {
		t.Errorf("a refused login = %s", rec.Body.String())
	}
	f.fake.RefuseLogins(false)

	// Nothing listens on the port.
	if _, out, rec := f.test(`{"username":"nms-poll","password":"p","port":1,"pin_cert_sha256":"` + f.fake.Fingerprint() + `"}`); out.OK || out.Stage != stageConnect {
		t.Errorf("no session = %s", rec.Body.String())
	}

	// The login works, the log is refused: not good enough.
	f.fake.SetTrap("/log/print", "not enough permissions (9)")
	_, out, rec = f.test(f.body(f.fake.Fingerprint()))
	if out.OK || out.Stage != stageChecks || len(out.Checks) != 5 || out.Checks[1].Passed || out.Checks[1].Outcome != hardening.OutcomeDenied ||
		!out.Checks[0].Passed {
		t.Errorf("a refused log read = %s", rec.Body.String())
	}
	f.fake.ClearTrap("/log/print")

	// The read-only account can run tests: its group is not the plan's.
	f.fake.ClearTrap("/ping")
	f.fake.SetReply("/ping", map[string]string{"seq": "0", "time": "1ms", "sent": "1", "received": "1"})
	_, out, rec = f.test(f.body(f.fake.Fingerprint()))
	if out.OK || out.Checks[4].Passed || !strings.Contains(out.Checks[4].Detail, "can run tests") {
		t.Errorf("a read-only account that can ping = %s", rec.Body.String())
	}

	// Another board answers at the address.
	f.fake.SetTrap("/ping", "not enough permissions (9)")
	f.fake.SetReply("/system/resource/print", map[string]string{"board-name": "CRS326", "version": "7.25.2 (stable)"})
	_, out, rec = f.test(f.body(f.fake.Fingerprint()))
	if out.OK || out.Checks[0].Passed || !strings.Contains(out.Checks[0].Detail, "CRS326") {
		t.Errorf("another board = %s", rec.Body.String())
	}
}

// A probe source's account must be able to test, and what the request lacks
// is said before anything is dialled.
func TestHardenedLoginTestProbeAccountAndInput(t *testing.T) {
	f := newLoginTestFixture(t)
	if err := queries.CreateSpeedTest(f.s.db, &queries.SpeedTest{ID: "st", DeviceID: "d", URL: "http://198.51.100.9/10MB.bin", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	// The fake still refuses /ping: for a probe account that fails the test.
	_, out, rec := f.test(f.body(f.fake.Fingerprint()))
	if out.OK || out.Checks[4].Passed || out.Checks[4].MustBeDenied {
		t.Errorf("a probe account without the test policy = %s", rec.Body.String())
	}
	f.fake.ClearTrap("/ping")
	f.fake.SetReply("/ping", map[string]string{"seq": "0", "time": "1ms", "sent": "1", "received": "1"})
	if _, out, rec := f.test(f.body(f.fake.Fingerprint())); !out.OK {
		t.Errorf("a probe account that can test = %s", rec.Body.String())
	}

	conns := f.fake.Conns()
	for name, body := range map[string]string{
		"no password": `{"username":"nms-poll","pin_cert_sha256":"` + f.fake.Fingerprint() + `"}`,
		"no pin":      `{"username":"nms-poll","password":"p"}`,
		"a bad pin":   `{"username":"nms-poll","password":"p","pin_cert_sha256":"zz"}`,
		"a bad port":  `{"username":"nms-poll","password":"p","port":70000,"pin_cert_sha256":"` + f.fake.Fingerprint() + `"}`,
	} {
		if code, _, rec := f.test(body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, code, rec.Body.String())
		}
	}
	// A paused device is left alone.
	until := time.Now().Add(time.Hour)
	if err := queries.PauseDevicePolling(f.s.db, "d", until); err != nil {
		t.Fatal(err)
	}
	if code, _, rec := f.test(f.body(f.fake.Fingerprint())); code != http.StatusConflict {
		t.Errorf("a paused device: %d %s, want 409", code, rec.Body.String())
	}
	if f.fake.Conns() != conns {
		t.Errorf("requests that were turned down opened %d connections", f.fake.Conns()-conns)
	}
}

// The checks are interactive work of the device: beyond its budget the test
// is answered 429, and the checks it did not get to are not sent.
func TestHardenedLoginTestMeetsTheDevicesBudget(t *testing.T) {
	f := newLoginTestFixture(t)
	sched := devsched.New(func(string) devclass.Class { return devclass.C1 }, nil) // burst: 6 commands
	f.s.turn = func(ctx context.Context, id string, run routeros.Runner) routeros.Runner {
		return sched.Turn(ctx, id, devsched.Interactive, run)
	}
	spent := sched.Turn(context.Background(), "d", devsched.Interactive, noReply{})
	for i := 0; i < 4; i++ {
		if _, err := spent.Run("/system/identity/print"); err != nil {
			t.Fatal(err)
		}
	}
	code, _, rec := f.test(f.body(f.fake.Fingerprint()))
	if code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("a test beyond the budget = %d %s, want 429 with Retry-After", code, rec.Body.String())
	}
	if got := len(f.fake.Commands()); got != 2 {
		t.Errorf("the device got %d commands, want the 2 its budget had room for", got)
	}
	// With the whole burst free the five checks fit in one go.
	fresh := devsched.New(func(string) devclass.Class { return devclass.C1 }, nil)
	f.s.turn = func(ctx context.Context, id string, run routeros.Runner) routeros.Runner {
		return fresh.Turn(ctx, id, devsched.Interactive, run)
	}
	if code, out, rec := f.test(f.body(f.fake.Fingerprint())); code != http.StatusOK || !out.OK {
		t.Errorf("a test with the burst free = %d %s", code, rec.Body.String())
	}
}

// A change of how the NMS logs in to a device is in the audit log with who
// made it: what changed, old and new — the pin and the password only as
// "changed", never their values. An edit of anything else leaves no entry.
func TestConnectionChangesAreAudited(t *testing.T) {
	db := newTestDB(t)
	s := &Server{db: db, pool: routeros.NewPool(), cfg: &config.Config{Pollers: config.PollersLocal}}
	if err := queries.CreateDevice(db, &queries.Device{ID: "d", Identity: "wlan-ap02", Address: "192.0.2.34", APIPort: 8728,
		Username: "admin", PasswordEnc: "old-secret", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	put := func(body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/devices/d", strings.NewReader(body))
		req.SetPathValue("id", "d")
		rec := httptest.NewRecorder()
		s.handleUpdateDevice(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT %s = %d %s", body, rec.Code, rec.Body.String())
		}
	}
	entries := func() []string {
		t.Helper()
		es, err := queries.ListAuditLog(db, "d", 10)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range es {
			out = append(out, e.Action+": "+e.Detail)
		}
		return out
	}

	put(`{"notes":"rack 3","identity":"wlan-ap02b"}`)
	if got := entries(); len(got) != 0 {
		t.Fatalf("an edit of the notes and the name was audited: %q", got)
	}
	// The wizard's switch.
	pin := strings.Repeat("ab", 32)
	put(`{"username":"nms-poll","password":"new-typed-secret","use_tls":true,"pin_cert_sha256":"` + pin + `","api_port":8729}`)
	got := entries()
	want := "device_connection_changed: port 8728 → 8729, TLS on, user admin → nms-poll, certificate pinned, password changed"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("audit = %q, want %q", got, want)
	}
	if strings.Contains(got[0], "secret") || strings.Contains(got[0], pin) {
		t.Errorf("the audit entry carries a secret or the pin: %q", got[0])
	}
	// Each kind of change is worded.
	put(`{"address":"192.0.2.35","pin_cert_sha256":"` + strings.Repeat("cd", 32) + `"}`)
	put(`{"use_tls":false,"pin_cert_sha256":"","api_port":8728}`)
	got = entries()
	if len(got) != 3 || !slices.Contains(got, "device_connection_changed: address 192.0.2.34 → 192.0.2.35, pin changed") ||
		!slices.Contains(got, "device_connection_changed: port 8729 → 8728, TLS off, pin removed") {
		t.Errorf("audit = %q", got)
	}
}
