package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/auth"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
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
