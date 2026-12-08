package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mikrotik-nms/backend/internal/auth"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgehub"
	"github.com/mikrotik-nms/backend/internal/poller"
)

const managedSecret = "managed-test-secret-managed-test-secret"

// managedFixture is the real router over a database with one device, on an
// instance that takes its configuration from central — or decides its own.
type managedFixture struct {
	t     *testing.T
	s     *Server
	h     http.Handler
	token string
}

func newManagedFixture(t *testing.T, edgeConfig string, opts ...Option) *managedFixture {
	t.Helper()
	db := newTestDB(t)
	cfg := &config.Config{JWTSecret: managedSecret, AllowedOrigins: []string{"http://x"},
		EdgeConfig: edgeConfig, CentralURL: "https://central.example"}
	if _, err := db.Exec(`INSERT INTO devices (id, address, identity) VALUES ('sw', '192.0.2.1', 'switch')`); err != nil {
		t.Fatal(err)
	}
	if err := queries.SetSetting(db, "wifi_interval", "30"); err != nil {
		t.Fatal(err)
	}
	if err := queries.CreateUser(db, &queries.User{ID: "u-admin", Username: "admin", PasswordHash: "x", Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	pair, err := auth.GenerateTokenPair(managedSecret, "u-admin", "admin", "admin", 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return &managedFixture{t: t, s: &Server{db: db, cfg: cfg}, token: pair.AccessToken,
		h: NewRouter(db, nil, cfg, nil, nil, nil, nil, nil, nil, nil, nil, poller.Scheduling{}, opts...)}
}

// do sends the request as the admin and returns the status and the answer.
func (f *managedFixture) do(method, path string, body any) (int, map[string]any) {
	f.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			f.t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, "/api/v1"+path, &buf)
	req.Header.Set("Authorization", "Bearer "+f.token)
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// An instance that takes its configuration from central refuses to change
// it itself — central's next snapshot would undo the change within seconds —
// and says where to change it. Everything else it does as before.
func TestAManagedInstanceRefusesToChangeItsConfiguration(t *testing.T) {
	f := newManagedFixture(t, config.EdgeConfigCentral)
	for _, req := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, "/settings", map[string]string{"wifi_interval": "60"}},
		{http.MethodDelete, "/devices/sw", nil},
		{http.MethodPut, "/devices/sw", map[string]any{"address": "192.0.2.99"}},
		{http.MethodPost, "/devices/sw/polling/pause", map[string]any{"minutes": 60}},
		{http.MethodPost, "/connectivity/targets", map[string]any{"kind": "internet", "address": "9.9.9.9"}},
		{http.MethodPost, "/dns", map[string]any{"address": "192.0.2.53"}},
	} {
		status, ans := f.do(req.method, req.path, req.body)
		if status != http.StatusConflict || ans["code"] != CodeManagedByCentral {
			t.Errorf("%s %s: %d %v, want 409 %s", req.method, req.path, status, ans, CodeManagedByCentral)
		}
		if msg, _ := ans["error"].(string); !strings.Contains(msg, "https://central.example") {
			t.Errorf("%s %s: the refusal does not say where to make the change: %q", req.method, req.path, msg)
		}
	}
	// Nothing was changed.
	if v, _ := queries.GetSetting(f.s.db, "wifi_interval"); v != "30" {
		t.Errorf("wifi_interval = %q after the refusals", v)
	}
	if d, err := queries.GetDevice(f.s.db, "sw"); err != nil || d.Address != "192.0.2.1" || d.PollingPausedUntil != nil {
		t.Errorf("the device after the refusals = %+v (%v)", d, err)
	}
	var n int
	if err := f.s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM ping_targets) + (SELECT COUNT(*) FROM dns_servers)`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d rows were created (%v)", n, err)
	}
	// Reading and what is no configuration go on.
	if status, _ := f.do(http.MethodGet, "/settings", nil); status != http.StatusOK {
		t.Errorf("GET /settings: %d", status)
	}
	if status, ans := f.do(http.MethodPost, "/network-health/events/ack-all", nil); status == http.StatusConflict {
		t.Errorf("acknowledging events: %d %v, want it done here", status, ans)
	}

	// An instance that decides its own takes the same change.
	own := newManagedFixture(t, config.EdgeConfigLocal)
	if status, ans := own.do(http.MethodPut, "/settings", map[string]string{"wifi_interval": "60"}); status != http.StatusOK {
		t.Fatalf("PUT /settings on an instance of its own: %d %v", status, ans)
	}
	if v, _ := queries.GetSetting(own.s.db, "wifi_interval"); v != "60" {
		t.Errorf("wifi_interval = %q on an instance of its own, want 60", v)
	}
}

// notConfiguration lists the API's writes that a managed instance still
// takes, each with why it is not central's to decide. Every other route
// that changes something must be behind decidedHere.
var notConfiguration = map[string]string{
	"POST /api/v1/auth/login":         "the session of whoever sits at this instance",
	"POST /api/v1/auth/logout":        "the session",
	"POST /api/v1/auth/refresh":       "the session",
	"POST /api/v1/auth/setup":         "this instance's first user",
	"POST /api/v1/auth/request-reset": "this instance's users",
	"POST /api/v1/auth/perform-reset": "this instance's users",
	"POST /api/v1/users/":             "this instance's users: a login here is not one on central",
	"DELETE /api/v1/users/{id}":       "this instance's users",

	"POST /api/v1/clients/refresh":                      "a read of the devices, asked for now",
	"POST /api/v1/connectivity/targets/{id}/run":        "a probe, asked for now",
	"POST /api/v1/connectivity/targets/{id}/traceroute": "a probe, asked for now",
	"POST /api/v1/connectivity/speedtests/{id}/run":     "a measurement, asked for now",
	"POST /api/v1/devices/{id}/hardening/test":          "a login test: it changes neither the device nor its row",
	"POST /api/v1/devices/login-test":                   "central's test of a new device's login: it stores nothing here",
	"POST /api/v1/devices/{id}/address-move/verify":     "central's check of a move it was asked to approve: it changes nothing here",
	"POST /api/v1/devices/{id}/hygiene/audit":           "an audit pass, asked for now",
	"POST /api/v1/devices/{id}/hygiene/diagnose":        "a diagnose pass, asked for now",
	"POST /api/v1/dns/resolve":                          "a lookup",
	"POST /api/v1/firmware/check":                       "a fetch of the release feed",
	"POST /api/v1/firmware/upgrade":                     "an action on devices with a login typed for it",
	"POST /api/v1/firmware/channel":                     "an action on devices with a login typed for it",
	"POST /api/v1/firmware/routerboard":                 "an action on devices with a login typed for it",
	"POST /api/v1/settings/mail/test":                   "a test of settings, which it does not change",
	"POST /api/v1/settings/opnsense/test":               "a test of settings",
	"POST /api/v1/settings/otel/test":                   "a test of settings",

	"POST /api/v1/devices/address-proposals/{id}/dismiss": "a proposal is this instance's own finding; dismissing it moves no device",
	"POST /api/v1/network-health/events/{id}/ack":         "an acknowledgement of this instance's own events",
	"POST /api/v1/network-health/events/ack-all":          "an acknowledgement",
	"POST /api/v1/admin/purge-history":                    "this instance's own history",

	// Not in central's snapshot (yet): each instance has its own.
	"POST /api/v1/alerts/{id}/ack":                          "alerts are each instance's own until central raises them",
	"POST /api/v1/alerts/silences":                          "alerts",
	"DELETE /api/v1/alerts/silences/{id}":                   "alerts",
	"POST /api/v1/alerts/channels":                          "alerts",
	"PUT /api/v1/alerts/channels/{id}":                      "alerts",
	"DELETE /api/v1/alerts/channels/{id}":                   "alerts",
	"POST /api/v1/alerts/channels/{id}/test":                "alerts",
	"POST /api/v1/flows/exporters":                          "the flow collector's configuration is not in the snapshot: flows are not in the stream yet",
	"PUT /api/v1/flows/exporters/{id}":                      "flows",
	"DELETE /api/v1/flows/exporters/{id}":                   "flows",
	"PUT /api/v1/flows/exporters/{id}/interfaces/{ifIndex}": "flows",
	"DELETE /api/v1/flows/blocked":                          "flows",
	"POST /api/v1/flows/points":                             "flows",
	"PUT /api/v1/flows/points/{id}":                         "flows",
	"DELETE /api/v1/flows/points/{id}":                      "flows",
	"PUT /api/v1/topology/positions":                        "the map's layout is a view, kept where it is looked at",
	"DELETE /api/v1/topology/positions":                     "the map's layout",
	"PUT /api/v1/vlan-labels":                               "labels are a view, kept where they are looked at",
}

// Every route that changes something is either refused on a managed
// instance or listed above with the reason it is not: a new write to the
// device list or the settings cannot be added without that decision.
func TestEveryWriteIsCentralsOrListed(t *testing.T) {
	f := newManagedFixture(t, config.EdgeConfigCentral)
	// refuses reports whether one of a route's middlewares is decidedHere:
	// asked on its own, it answers the refusal instead of going on.
	refuses := func(mws []func(http.Handler) http.Handler) (refused bool) {
		for _, mw := range mws {
			func() {
				defer func() { _ = recover() }() // a middleware that needs the ones before it
				rec := httptest.NewRecorder()
				mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))
				if rec.Code == http.StatusConflict && strings.Contains(rec.Body.String(), CodeManagedByCentral) {
					refused = true
				}
			}()
		}
		return refused
	}
	var guarded []string
	seen := map[string]bool{}
	err := chi.Walk(f.h.(chi.Routes), func(method, route string, _ http.Handler, mws ...func(http.Handler) http.Handler) error {
		if method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions {
			if refuses(mws) {
				t.Errorf("%s %s is refused on a managed instance: reading is never central's alone", method, route)
			}
			return nil
		}
		name := method + " " + route
		seen[name] = true
		why, listed := notConfiguration[name]
		switch refused := refuses(mws); {
		case refused && listed:
			t.Errorf("%s is refused on a managed instance and listed as not configuration (%s): one of the two", name, why)
		case refused:
			guarded = append(guarded, name)
		case !listed:
			t.Errorf("%s changes something and is neither behind decidedHere nor in notConfiguration: "+
				"if it writes devices, settings, ping targets, speed tests or DNS servers, a managed instance must refuse it; "+
				"otherwise list it with the reason", name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name := range notConfiguration {
		if !seen[name] {
			t.Errorf("notConfiguration lists %s, which is no route any more: remove it", name)
		}
	}
	sort.Strings(guarded)
	want := []string{
		"DELETE /api/v1/connectivity/speedtests/{id}",
		"DELETE /api/v1/connectivity/targets/{id}",
		"DELETE /api/v1/devices/{id}",
		"DELETE /api/v1/dns/{id}",
		"POST /api/v1/admin/import/{table}",
		"POST /api/v1/admin/restore",
		"POST /api/v1/connectivity/speedtests",
		"POST /api/v1/connectivity/targets",
		"POST /api/v1/devices",
		"POST /api/v1/devices/address-proposals/{id}/approve",
		"POST /api/v1/devices/{id}/polling/pause",
		"POST /api/v1/devices/{id}/polling/resume",
		"POST /api/v1/dns",
		"PUT /api/v1/connectivity/speedtests/{id}",
		"PUT /api/v1/connectivity/targets/{id}",
		"PUT /api/v1/devices/{id}",
		"PUT /api/v1/devices/{id}/polling",
		"PUT /api/v1/dns/{id}",
		"PUT /api/v1/settings",
	}
	if strings.Join(guarded, "\n") != strings.Join(want, "\n") {
		t.Errorf("refused on a managed instance:\n%s\nwant:\n%s", strings.Join(guarded, "\n"), strings.Join(want, "\n"))
	}
}

// /system says where the configuration is decided: on an edge the revision
// of central's it has, on central whether its edge has the current one.
func TestSystemShowsWhereTheConfigurationIsDecided(t *testing.T) {
	// An instance of its own that never followed central shows nothing.
	own := newManagedFixture(t, config.EdgeConfigLocal)
	if link := systemInfo(t, own.s)["edge_link"]; link != nil {
		t.Errorf("an instance of its own shows %v", link)
	}
	// An edge told to follow central says so before the first snapshot…
	edge := newManagedFixture(t, config.EdgeConfigCentral)
	link, _ := systemInfo(t, edge.s)["edge_link"].(map[string]any)
	if cfg, _ := link["config"].(map[string]any); cfg["from_central"] != true || cfg["revision"] != nil {
		t.Errorf("before the first snapshot: %v", link["config"])
	}
	// … and which revision it has once one is applied.
	snapshot, err := queries.ReadEdgeConfig(edge.s.db)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	if _, err := queries.ApplyEdgeConfig(edge.s.db, snapshot, "rev-1", at); err != nil {
		t.Fatal(err)
	}
	link, _ = systemInfo(t, edge.s)["edge_link"].(map[string]any)
	if cfg, _ := link["config"].(map[string]any); cfg["from_central"] != true || cfg["revision"] != "rev-1" ||
		cfg["applied_at"] != at.UTC().Format(time.RFC3339) {
		t.Errorf("after a snapshot: %v", link["config"])
	}

	// Central: what its edge last had.
	asked := time.Now().Add(-30 * time.Second).Truncate(time.Second)
	central := newManagedFixture(t, config.EdgeConfigLocal, WithEdgeConfigStatus(func() []edgehub.ConfigAsked {
		return []edgehub.ConfigAsked{{Edge: "k1m", Have: "rev-1", Current: "rev-2", InSync: false, AskedAt: asked}}
	}))
	var info map[string]any
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/system", nil)
	req.Header.Set("Authorization", "Bearer "+central.token)
	central.h.ServeHTTP(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("GET /system: %d %s", rec.Code, rec.Body.String())
	}
	link, _ = info["edge_link"].(map[string]any)
	given, _ := link["config_given"].([]any)
	if len(given) != 1 {
		t.Fatalf("config_given = %v, want the one edge", link["config_given"])
	}
	g, _ := given[0].(map[string]any)
	if g["edge_id"] != "k1m" || g["have"] != "rev-1" || g["current"] != "rev-2" || g["in_sync"] != false {
		t.Errorf("config_given = %v", g)
	}
	if age, _ := g["age_seconds"].(float64); age < 30 || age > 40 {
		t.Errorf("age_seconds = %v, want the 30 s since the edge asked", g["age_seconds"])
	}
}
