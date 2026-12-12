package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mikrotik-nms/backend/internal/auth"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgehub"
	"github.com/mikrotik-nms/backend/internal/icmpprobe"
	"github.com/mikrotik-nms/backend/internal/poller"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

const relaySecret = "relay-test-secret-relay-test-secret"

// fakeEdge is central's view of its edge: what ActionEdge says, and what Do
// answers (or the edge's own entry, when run is set).
type fakeEdge struct {
	takes, connected bool
	result           edgehub.ActionResult
	err              error
	run              func(ctx context.Context, a edgehub.Action) edgehub.ActionResult
	got              []edgehub.Action
}

func (f *fakeEdge) ActionEdge() (string, bool, bool) { return "k1m", f.takes, f.connected }

func (f *fakeEdge) Do(ctx context.Context, a edgehub.Action) (edgehub.ActionResult, error) {
	f.got = append(f.got, a)
	if f.err != nil {
		return edgehub.ActionResult{}, f.err
	}
	if f.run != nil {
		return f.run(ctx, a), nil
	}
	return f.result, nil
}

// relayInstance is an instance behind its real router, with an admin and a
// viewer who can log in to it.
type relayInstance struct {
	t      *testing.T
	s      *Server
	h      http.Handler
	run    func(ctx context.Context, a edgehub.Action) edgehub.ActionResult
	tokens map[string]string
}

func newRelayInstance(t *testing.T, cfg *config.Config, opts ...Option) *relayInstance {
	t.Helper()
	db := newTestDB(t)
	cfg.JWTSecret, cfg.AllowedOrigins = relaySecret, []string{"http://x"}
	in := &relayInstance{t: t, tokens: map[string]string{}}
	opts = append(opts, WithRelayedEntry(func(run func(context.Context, edgehub.Action) edgehub.ActionResult) { in.run = run }),
		func(s *Server) { in.s = s })
	in.h = NewRouter(db, nil, cfg, nil, nil, nil, nil, nil, nil, nil, nil, poller.Scheduling{}, opts...)
	for _, role := range []string{"admin", "viewer"} {
		if err := queries.CreateUser(db, &queries.User{ID: "u-" + role, Username: role, PasswordHash: "x", Role: role}); err != nil {
			t.Fatal(err)
		}
		pair, err := auth.GenerateTokenPair(relaySecret, "u-"+role, role, role, 0, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		in.tokens[role] = pair.AccessToken
	}
	return in
}

func (in *relayInstance) do(role, method, path, body string) *httptest.ResponseRecorder {
	in.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if role != "" {
		req.Header.Set("Authorization", "Bearer "+in.tokens[role])
	}
	rec := httptest.NewRecorder()
	in.h.ServeHTTP(rec, req)
	return rec
}

func central() *config.Config {
	return &config.Config{Pollers: config.PollersOff, EdgeTokens: map[string]string{"k1m": strings.Repeat("t", 32)}}
}

func followingEdge() *config.Config {
	return &config.Config{Pollers: config.PollersOff, EdgeConfig: config.EdgeConfigCentral, CentralURL: "https://central.example"}
}

// The device actions are these routes and no others: adding one is a
// decision, because an edge runs it for whoever its central says asked.
func TestTheDeviceActionsAreTheseRoutes(t *testing.T) {
	in := newRelayInstance(t, central())
	var got []string
	for route := range in.s.actions {
		got = append(got, route)
	}
	sort.Strings(got)
	want := []string{
		"GET /api/v1/clients/refresh",
		"GET /api/v1/connectivity/prober",
		"GET /api/v1/debug/wifi",
		"GET /api/v1/devices/{id}/addresses",
		"GET /api/v1/discovery",
		"GET /api/v1/discovery/deep",
		"POST /api/v1/clients/refresh",
		"POST /api/v1/connectivity/speedtests/{id}/run",
		"POST /api/v1/connectivity/targets/{id}/run",
		"POST /api/v1/connectivity/targets/{id}/traceroute",
		"POST /api/v1/devices/login-test",
		"POST /api/v1/devices/{id}/address-move/verify",
		"POST /api/v1/devices/{id}/hardening/test",
		"POST /api/v1/devices/{id}/hygiene/audit",
		"POST /api/v1/devices/{id}/hygiene/diagnose",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the device actions are\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	// Each is a route of the router, under that method.
	for _, route := range got {
		method, pattern, _ := strings.Cut(route, " ")
		found := false
		_ = chi.Walk(in.s.mux, func(m, p string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			found = found || (m == method && p == pattern)
			return nil
		})
		if !found {
			t.Errorf("%s is registered as a device action and is no route", route)
		}
	}
}

// On a central whose edge runs its device actions, such a request is handed
// to the edge and the browser is given the edge's answer.
func TestACentralHandsADeviceActionToItsEdge(t *testing.T) {
	edge := &fakeEdge{takes: true, connected: true,
		result: edgehub.ActionResult{Status: http.StatusConflict, ContentType: "application/json", RetryAfter: "30", Body: []byte(`{"error":"polling paused until later"}`)}}
	in := newRelayInstance(t, central(), WithEdgeActions(edge))

	rec := in.do("admin", http.MethodPost, "/api/v1/connectivity/targets/isp/run?x=1", `{"count":3}`)
	if rec.Code != http.StatusConflict || rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Retry-After") != "30" ||
		rec.Body.String() != `{"error":"polling paused until later"}` {
		t.Errorf("the browser got %d %v %q, want the edge's answer", rec.Code, rec.Header(), rec.Body.String())
	}
	if len(edge.got) != 1 {
		t.Fatalf("the edge was handed %d actions, want 1", len(edge.got))
	}
	a := edge.got[0]
	if a.Method != "POST" || a.Path != "/api/v1/connectivity/targets/isp/run" || a.Query != "x=1" || a.ContentType != "application/json" ||
		string(a.Body) != `{"count":3}` || a.User != "admin" || a.Role != "admin" || a.AuthTime.IsZero() {
		t.Errorf("the edge was handed %+v", a)
	}

	// Who may not ask here is not passed on: no token, or not the role.
	edge.got = nil
	if rec := in.do("", http.MethodPost, "/api/v1/connectivity/targets/isp/run", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a token = %d, want 401", rec.Code)
	}
	if rec := in.do("viewer", http.MethodPost, "/api/v1/connectivity/targets/isp/run", ""); rec.Code != http.StatusForbidden {
		t.Errorf("a viewer on an admin's action = %d, want 403", rec.Code)
	}
	if len(edge.got) != 0 {
		t.Errorf("the edge was handed %d actions nobody was allowed to ask for", len(edge.got))
	}
	// A viewer's action is passed on as a viewer's.
	if rec := in.do("viewer", http.MethodGet, "/api/v1/devices/r1/addresses", ""); rec.Code != http.StatusConflict {
		t.Errorf("a viewer's read = %d", rec.Code)
	}
	if len(edge.got) != 1 || edge.got[0].Role != "viewer" || edge.got[0].User != "viewer" || edge.got[0].Method != "GET" {
		t.Errorf("a viewer's read was handed over as %+v", edge.got)
	}
	// What is no device action is answered here.
	edge.got = nil
	if rec := in.do("admin", http.MethodGet, "/api/v1/devices", ""); rec.Code != http.StatusOK {
		t.Errorf("GET /devices = %d", rec.Code)
	}
	if len(edge.got) != 0 {
		t.Error("a request that is no device action was handed to the edge")
	}
	// A body above the bound is not handed over.
	if rec := in.do("admin", http.MethodPost, "/api/v1/connectivity/targets/isp/run", strings.Repeat("x", edgehub.MaxActionBody+1)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a body above the bound = %d, want 413", rec.Code)
	}
}

// What the browser is told when the edge cannot answer.
func TestACentralSaysWhenItsEdgeCannotAnswer(t *testing.T) {
	edge := &fakeEdge{takes: true, connected: false}
	in := newRelayInstance(t, central(), WithEdgeActions(edge))
	code := func(rec *httptest.ResponseRecorder) string {
		var body struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return body.Code
	}

	rec := in.do("admin", http.MethodPost, "/api/v1/connectivity/targets/isp/run", "")
	if rec.Code != http.StatusServiceUnavailable || code(rec) != CodeEdgeAway || rec.Header().Get("Retry-After") == "" ||
		!strings.Contains(rec.Body.String(), "edge k1m") {
		t.Errorf("an edge that is away = %d %s, want 503 %s naming it", rec.Code, rec.Body.String(), CodeEdgeAway)
	}
	if len(edge.got) != 0 {
		t.Error("an action was handed to an edge that is away")
	}

	edge.connected = true
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"it went away meanwhile": {edgehub.ErrEdgeAway, http.StatusServiceUnavailable, CodeEdgeAway},
		"it did not answer":      {edgehub.ErrNoAnswer, http.StatusGatewayTimeout, CodeEdgeTimeout},
		"too many are waiting":   {edgehub.ErrActionsBusy, http.StatusServiceUnavailable, CodeEdgeAway},
		"it could not be handed": {errors.New("boom"), http.StatusInternalServerError, ""},
	} {
		edge.err = tc.err
		rec := in.do("admin", http.MethodPost, "/api/v1/connectivity/targets/isp/run", "")
		if rec.Code != tc.status || code(rec) != tc.code {
			t.Errorf("%s: %d %s, want %d %q", name, rec.Code, rec.Body.String(), tc.status, tc.code)
		}
		if strings.Contains(rec.Body.String(), "boom") {
			t.Errorf("%s: the answer shows the failure: %s", name, rec.Body.String())
		}
	}
	// An answer with a status that is none is not passed on as it is.
	edge.err, edge.result = nil, edgehub.ActionResult{Status: 0}
	if rec := in.do("admin", http.MethodPost, "/api/v1/connectivity/targets/isp/run", ""); rec.Code != http.StatusBadGateway {
		t.Errorf("an answer without a status = %d, want 502", rec.Code)
	}
}

// Where no edge runs the actions, the handler runs here as it always did:
// on an instance that reads its devices, on a central whose edge decides
// for itself, and where nothing is wired.
func TestADeviceActionRunsHereWhereNoEdgeTakesIt(t *testing.T) {
	prober := func(in *relayInstance) string {
		rec := in.do("viewer", http.MethodGet, "/api/v1/connectivity/prober", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /connectivity/prober = %d %s", rec.Code, rec.Body.String())
		}
		var st struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &st)
		return st.Status
	}
	// A central whose edge has not asked for actions.
	idle := &fakeEdge{takes: false}
	if got := prober(newRelayInstance(t, central(), WithEdgeActions(idle))); got != "off" || len(idle.got) != 0 {
		t.Errorf("no edge takes actions: answered %q here, %d handed over; want this instance's own answer", got, len(idle.got))
	}
	// The edge went from asking to not taking between the look and the hand-over.
	gone := &fakeEdge{takes: true, connected: true, err: edgehub.ErrNoActionEdge}
	if got := prober(newRelayInstance(t, central(), WithEdgeActions(gone))); got != "off" {
		t.Errorf("an edge that takes none after all: answered %q, want this instance's own answer", got)
	}
	// An instance that reads its devices itself, whatever is wired.
	busy := &fakeEdge{takes: true, connected: true, result: edgehub.ActionResult{Status: 200, Body: []byte(`{"status":"from the edge"}`)}}
	polling := newRelayInstance(t, &config.Config{Pollers: config.PollersLocal}, WithEdgeActions(busy))
	if got := prober(polling); got == "from the edge" || len(busy.got) != 0 {
		t.Errorf("an instance that polls handed its action to an edge (%q)", got)
	}
	// Nothing wired.
	if got := prober(newRelayInstance(t, central())); got != "off" {
		t.Errorf("nothing wired: %q", got)
	}
}

// An edge that follows central runs a device action central hands it,
// through its own router, as the user central names.
func TestAnEdgeRunsADeviceActionForCentral(t *testing.T) {
	in := newRelayInstance(t, followingEdge())
	res := in.run(context.Background(), edgehub.Action{ID: "a1", Method: "GET", Path: "/api/v1/connectivity/prober", User: "kim", Role: "viewer"})
	if res.ID != "a1" || res.Status != http.StatusOK || !strings.HasPrefix(res.ContentType, "application/json") || !strings.Contains(string(res.Body), `"status"`) {
		t.Fatalf("the edge answered %+v", res)
	}
	// The role central names is the one the routes check.
	if res := in.run(context.Background(), edgehub.Action{Method: "POST", Path: "/api/v1/devices/r1/hygiene/audit", User: "guest", Role: "viewer"}); res.Status != http.StatusForbidden {
		t.Errorf("an admin's action asked by a viewer = %d %s, want 403", res.Status, res.Body)
	}
	if res := in.run(context.Background(), edgehub.Action{Method: "POST", Path: "/api/v1/devices/r1/hygiene/audit", User: "kim", Role: "admin"}); res.Status == http.StatusForbidden || res.Status == http.StatusUnauthorized {
		t.Errorf("an admin's action asked by an admin = %d %s", res.Status, res.Body)
	}
	// The query travels.
	if res := in.run(context.Background(), edgehub.Action{Method: "GET", Path: "/api/v1/connectivity/prober", Query: "x=1&y=2", User: "kim", Role: "viewer"}); res.Status != http.StatusOK {
		t.Errorf("an action with a query = %d", res.Status)
	}
	// A role this API does not know runs nothing.
	for _, role := range []string{"", "root", "Admin"} {
		if res := in.run(context.Background(), edgehub.Action{Method: "GET", Path: "/api/v1/connectivity/prober", User: "x", Role: role}); res.Status != http.StatusForbidden {
			t.Errorf("role %q = %d, want 403", role, res.Status)
		}
	}
}

// An edge runs device actions for central and nothing else: every other
// route of its API — the users, the settings, the logins — is refused, and
// not run.
func TestAnEdgeRunsNothingElseForCentral(t *testing.T) {
	in := newRelayInstance(t, followingEdge())
	type route struct{ method, pattern string }
	var routes []route
	_ = chi.Walk(in.s.mux, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes = append(routes, route{method, pattern})
		return nil
	})
	if len(routes) < 100 {
		t.Fatalf("the walk found only %d routes", len(routes))
	}
	refused := 0
	for _, r := range routes {
		if in.s.actions[r.method+" "+r.pattern] {
			continue
		}
		path := strings.NewReplacer("{id}", "x", "{jobId}", "x", "{table}", "users", "{type}", "devices", "{mac}", "02:00:00:00:00:01",
			"{deviceId}", "x", "{iface}", "ether1", "/*", "/x").Replace(r.pattern)
		res := in.run(context.Background(), edgehub.Action{Method: r.method, Path: path, User: "kim", Role: "admin",
			ContentType: "application/json", Body: []byte(`{"username":"planted","password":"planted-Passw0rd","role":"admin"}`)})
		if res.Status != http.StatusNotFound || !strings.Contains(string(res.Body), CodeNotRelayed) {
			t.Errorf("%s %s was run for central: %d %s", r.method, r.pattern, res.Status, res.Body)
		}
		refused++
	}
	if refused < 100 {
		t.Errorf("only %d routes were tried", refused)
	}
	// Nothing was changed by any of them.
	if _, err := queries.GetUserByUsername(in.s.db, "planted"); err == nil {
		t.Error("a relayed request created a user")
	}
	if n, _ := queries.CountUsers(in.s.db); n != 2 {
		t.Errorf("%d users after the refused requests, want the 2 there were", n)
	}
	// A path that is no route at all.
	if res := in.run(context.Background(), edgehub.Action{Method: "GET", Path: "/etc/passwd", User: "kim", Role: "admin"}); res.Status != http.StatusNotFound {
		t.Errorf("a path that is no route = %d", res.Status)
	}
	// A device action under another method.
	if res := in.run(context.Background(), edgehub.Action{Method: "DELETE", Path: "/api/v1/devices/x/addresses", User: "kim", Role: "admin"}); res.Status != http.StatusNotFound {
		t.Errorf("a device action's path under DELETE = %d", res.Status)
	}
}

// Only an instance that takes its configuration from central runs actions
// for it; and nothing a client sends makes a request a relayed one.
func TestOnlyAFollowingEdgeRunsActions(t *testing.T) {
	for name, cfg := range map[string]*config.Config{
		"an instance that decides for itself": {Pollers: config.PollersLocal},
		"a central":                           central(),
	} {
		in := newRelayInstance(t, cfg)
		res := in.run(context.Background(), edgehub.Action{Method: "GET", Path: "/api/v1/connectivity/prober", User: "kim", Role: "admin"})
		if res.Status != http.StatusForbidden || !strings.Contains(string(res.Body), CodeNotRelayed) {
			t.Errorf("%s ran an action for another: %d %s", name, res.Status, res.Body)
		}
	}
	in := newRelayInstance(t, followingEdge())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/connectivity/prober", nil)
	req.Header.Set("X-Relayed-User", "kim")
	req.Header.Set("X-Relayed-Role", "admin")
	rec := httptest.NewRecorder()
	in.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("a request without a token on a following edge = %d, want 401", rec.Code)
	}
}

// End to end through both routers: asked on central, run on the edge.
func TestAnActionAskedOnCentralRunsOnTheEdge(t *testing.T) {
	edge := newRelayInstance(t, followingEdge())
	link := &fakeEdge{takes: true, connected: true, run: edge.run}
	center := newRelayInstance(t, central(), WithEdgeActions(link))

	rec := center.do("viewer", http.MethodGet, "/api/v1/connectivity/prober", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status"`) {
		t.Fatalf("asked on central: %d %s", rec.Code, rec.Body.String())
	}
	// An admin's action by a viewer is stopped on central already.
	if rec := center.do("viewer", http.MethodPost, "/api/v1/devices/r1/hygiene/audit", ""); rec.Code != http.StatusForbidden || len(link.got) != 1 {
		t.Errorf("a viewer's audit: %d, %d actions handed over in all", rec.Code, len(link.got))
	}
	// An unknown target is the edge's 404, passed on.
	if rec := center.do("admin", http.MethodPost, "/api/v1/connectivity/targets/no-such-target/run", ""); rec.Code != http.StatusNotFound ||
		!strings.Contains(rec.Body.String(), "ping target not found") {
		t.Errorf("an unknown target: %d %s, want the edge's 404", rec.Code, rec.Body.String())
	}
}

// /system and the device's hygiene say where a device action asked here
// runs, so that the UI offers one exactly where it can be run; and a pass
// running on the edge shows as running on central from what was stored.
func TestWhereDeviceActionsRun(t *testing.T) {
	system := func(in *relayInstance) (string, map[string]any) {
		rec := in.do("viewer", http.MethodGet, "/api/v1/system", "")
		var body struct {
			DeviceActions string         `json:"device_actions"`
			EdgeLink      map[string]any `json:"edge_link"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("GET /system = %d %s", rec.Code, rec.Body.String())
		}
		actions, _ := body.EdgeLink["actions"].(map[string]any)
		return body.DeviceActions, actions
	}
	if where, actions := system(newRelayInstance(t, &config.Config{Pollers: config.PollersLocal})); where != ActionsHere || actions != nil {
		t.Errorf("an instance that polls: %q, %v", where, actions)
	}
	if where, actions := system(newRelayInstance(t, central(), WithEdgeActions(&fakeEdge{}))); where != ActionsNone || actions != nil {
		t.Errorf("a central whose edge takes no actions: %q, %v", where, actions)
	}
	if where, _ := system(newRelayInstance(t, central())); where != ActionsNone {
		t.Errorf("a central with nothing wired: %q", where)
	}
	edge := &fakeEdge{takes: true, connected: true}
	in := newRelayInstance(t, central(), WithEdgeActions(edge))
	if where, actions := system(in); where != ActionsOnEdge || actions["edge_id"] != "k1m" || actions["connected"] != true {
		t.Errorf("a central whose edge runs its actions: %q, %v", where, actions)
	}
	edge.connected = false
	if where, actions := system(in); where != ActionsOnEdge || actions["connected"] != false {
		t.Errorf("the same while the edge is away: %q, %v", where, actions)
	}

	// The device's hygiene.
	if err := queries.CreateDevice(in.s.db, &queries.Device{ID: "r1", Identity: "r1", Address: "192.0.2.1", Username: "u", APIPort: 8728, Status: "online", Tags: "[]"}); err != nil {
		t.Fatal(err)
	}
	hygiene := func() (actions, running string) {
		rec := in.do("viewer", http.MethodGet, "/api/v1/devices/r1/hygiene", "")
		var body struct {
			Actions string `json:"actions"`
			Running string `json:"running"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("GET hygiene = %d %s", rec.Code, rec.Body.String())
		}
		return body.Actions, body.Running
	}
	if actions, running := hygiene(); actions != ActionsOnEdge || running != "" {
		t.Errorf("hygiene: actions %q, running %q; want the edge and nothing running", actions, running)
	}
	// The edge's start of a pass has arrived; its end has not.
	if _, err := queries.InsertAuditRun(in.s.db, &queries.AuditRun{DeviceID: "r1", Kind: queries.AuditKindAudit, Reason: "requested",
		RequestedBy: "kim", StartedAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, running := hygiene(); running != queries.AuditKindAudit {
		t.Errorf("a pass stored as started a minute ago shows as running %q, want audit", running)
	}
	// One that has ended is not running, however recent.
	if _, err := in.s.db.Exec(`UPDATE device_audit_runs SET status = ?`, queries.AuditComplete); err != nil {
		t.Fatal(err)
	}
	if _, running := hygiene(); running != "" {
		t.Errorf("a pass that ended a minute ago shows as running %q", running)
	}
	if _, err := in.s.db.Exec(`UPDATE device_audit_runs SET status = ?`, queries.AuditRunning); err != nil {
		t.Fatal(err)
	}
	// One that never ended is not running for ever.
	if _, err := in.s.db.Exec(`UPDATE device_audit_runs SET started_at = ?`, time.Now().Add(-runningPassFor-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, running := hygiene(); running != "" {
		t.Errorf("a pass stored as started long ago still shows as running %q", running)
	}
}

// What the edge's handler is given is what central passed: the method's own
// route, the query, the body and its type, and the user. A route that
// shares a device action's path under another method is not run.
func TestARelayedRequestIsTheOneThatWasAsked(t *testing.T) {
	s := &Server{cfg: followingEdge()}
	var got struct {
		method, query, body, contentType, user, role string
	}
	deleted := false
	r := chi.NewRouter()
	r.Route(apiPrefix, func(r chi.Router) {
		r.Use(s.requireAuth)
		s.action(r, http.MethodPost, "/things/{id}/poke", func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			u := auth.UserFromContext(r.Context())
			got.method, got.query, got.body, got.contentType = r.Method, r.URL.RawQuery, string(raw), r.Header.Get("Content-Type")
			got.user, got.role = u.Username, u.Role
			w.Header().Set("Retry-After", "9")
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte("poked " + r.PathValue("id")))
		})
		r.Delete("/things/{id}/poke", func(w http.ResponseWriter, r *http.Request) { deleted = true })
	})
	s.mux = r

	res := s.ServeRelayed(context.Background(), edgehub.Action{ID: "a7", Method: http.MethodPost, Path: "/api/v1/things/42/poke",
		Query: "hard=1&by=central", ContentType: "application/json", Body: []byte(`{"n":3}`), User: "kim", Role: "viewer"})
	if res.ID != "a7" || res.Status != http.StatusAccepted || res.ContentType != "text/plain" || res.RetryAfter != "9" || string(res.Body) != "poked 42" {
		t.Errorf("the answer is %+v (%q)", res, res.Body)
	}
	if got.method != http.MethodPost || got.query != "hard=1&by=central" || got.body != `{"n":3}` || got.contentType != "application/json" ||
		got.user != "kim (via central)" || got.role != "viewer" {
		t.Errorf("the handler was given %+v", got)
	}
	// The same path under a method that is no device action.
	res = s.ServeRelayed(context.Background(), edgehub.Action{Method: http.MethodDelete, Path: "/api/v1/things/42/poke", User: "kim", Role: "admin"})
	if res.Status != http.StatusNotFound || !strings.Contains(string(res.Body), CodeNotRelayed) || deleted {
		t.Errorf("a route that shares a device action's path under DELETE: %d %s (run: %v)", res.Status, res.Body, deleted)
	}
	// An answer above the bound is not passed on in part.
	r2 := chi.NewRouter()
	big := &Server{cfg: followingEdge()}
	r2.Route(apiPrefix, func(r chi.Router) {
		r.Use(big.requireAuth)
		big.action(r, http.MethodGet, "/big", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(make([]byte, maxRelayedAnswer))
			_, _ = w.Write([]byte("x"))
		})
	})
	big.mux = r2
	if res := big.ServeRelayed(context.Background(), edgehub.Action{Method: http.MethodGet, Path: "/api/v1/big", User: "kim", Role: "admin"}); res.Status != http.StatusBadGateway || len(res.Body) > 1024 {
		t.Errorf("an answer above the bound: %d with %d bytes, want 502 and no part of it", res.Status, len(res.Body))
	}
}

// A ping asked on central runs on the edge, from the edge's host, and its
// sample is stored there through ingest: in the edge's database and in its
// outbox, from which central will have it.
func TestAPingAskedOnCentralIsMeasuredAndKeptOnTheEdge(t *testing.T) {
	probe := &apiHostProber{state: icmpprobe.State{Status: icmpprobe.StatusOK, IPv4: icmpprobe.StatusOK, IPv6: icmpprobe.StatusUnsupported, Allowed: []string{"0.0.0.0/0"}}}
	edge := newRelayInstance(t, &config.Config{Pollers: config.PollersLocal, EdgeConfig: config.EdgeConfigCentral, CentralURL: "https://central.example",
		EdgeOutbox: config.EdgeOutboxOn, EdgeID: "k1m"}, func(s *Server) { s.hostProbe = probe })
	if _, err := queries.EnsureOutbox(edge.s.db, "k1m", func() string { return "epoch-1" }); err != nil {
		t.Fatal(err)
	}
	if err := queries.CreatePingTarget(edge.s.db, &queries.PingTarget{ID: "isp", Kind: "internet", Address: "198.51.100.53", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	link := &fakeEdge{takes: true, connected: true, run: edge.run}
	center := newRelayInstance(t, central(), WithEdgeActions(link))

	rec := center.do("admin", http.MethodPost, "/api/v1/connectivity/targets/isp/run", "")
	var sample struct {
		ID        int64  `json:"id"`
		TargetID  string `json:"target_id"`
		ProbeFrom string `json:"probe_from"`
		Sent      int    `json:"sent"`
		Received  int    `json:"received"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sample); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("asked on central: %d %s", rec.Code, rec.Body.String())
	}
	if sample.ID == 0 || sample.TargetID != "isp" || sample.ProbeFrom != "host" || sample.Sent != 5 || sample.Received != 5 {
		t.Errorf("central answered with %+v, want the edge's stored sample", sample)
	}
	if len(probe.pings) != 1 || probe.pings[0].Target != "198.51.100.53" {
		t.Errorf("the edge's host was asked to ping %+v", probe.pings)
	}
	var stored, kept int
	if err := edge.s.db.QueryRow(`SELECT COUNT(*) FROM ping_samples WHERE target_id = 'isp'`).Scan(&stored); err != nil || stored != 1 {
		t.Errorf("%d samples on the edge (%v), want 1", stored, err)
	}
	if err := edge.s.db.QueryRow(`SELECT COUNT(*) FROM edge_outbox`).Scan(&kept); err != nil || kept != 1 {
		t.Errorf("%d records in the edge's outbox (%v), want the sample's", kept, err)
	}
	// Central measured and stored nothing itself.
	if err := center.s.db.QueryRow(`SELECT COUNT(*) FROM ping_samples`).Scan(&stored); err != nil || stored != 0 {
		t.Errorf("%d samples on central before the stream brings it (%v), want 0", stored, err)
	}
}

// A network scan asked on central runs on the edge — the instance that is
// on the devices' network — and is given the time a scan takes: central
// waits that long for the edge, not the few seconds of another action.
func TestANetworkScanAskedOnCentralRunsOnTheEdge(t *testing.T) {
	// Polling is off for the test: no scan leaves this machine, and the
	// edge's refusal is what shows the scan was its to run.
	routeros.SetDialPolicy(&routeros.DialPolicy{Enabled: false})
	t.Cleanup(func() { routeros.SetDialPolicy(nil) })
	edge := newRelayInstance(t, followingEdge())
	if err := queries.CreateDevice(edge.s.db, &queries.Device{ID: "sw", Identity: "switch", Address: "192.0.2.1", Username: "u", APIPort: 8728, Status: "online", Tags: "[]"}); err != nil {
		t.Fatal(err)
	}
	if err := queries.UpsertNeighbor(edge.s.db, &queries.Neighbor{ID: "n1", DeviceID: "sw", LocalInterface: "ether2", NeighborAddress: "192.0.2.77",
		NeighborMAC: "02:00:00:00:00:77", NeighborIdentity: "new-ap", NeighborBoard: "cAP ax", DiscoveredBy: "mndp"}, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	link := &fakeEdge{takes: true, connected: true, run: edge.run}
	center := newRelayInstance(t, central(), WithEdgeActions(link))

	// The deep scan: what the edge's database and the edge's sweep find.
	rec := center.do("admin", http.MethodGet, "/api/v1/discovery/deep", "")
	var found []DeepDiscoveredDevice
	if err := json.Unmarshal(rec.Body.Bytes(), &found); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("the deep scan asked on central: %d %s", rec.Code, rec.Body.String())
	}
	if len(found) != 1 || found[0].Address != "192.0.2.77" || found[0].Identity != "new-ap" || found[0].SeenFrom != "switch" {
		t.Errorf("central answered %+v, want the edge's unmanaged neighbor", found)
	}
	if len(link.got) != 1 || link.got[0].Path != "/api/v1/discovery/deep" || link.got[0].TimeoutSeconds != int(deepScanTime/time.Second) {
		t.Fatalf("the edge was handed %+v, want the deep scan with %v to answer", link.got, deepScanTime)
	}
	// It is an admin's: a viewer is stopped on central.
	if rec := center.do("viewer", http.MethodGet, "/api/v1/discovery/deep", ""); rec.Code != http.StatusForbidden || len(link.got) != 1 {
		t.Errorf("a viewer's deep scan: %d, %d actions handed over in all", rec.Code, len(link.got))
	}

	// The MNDP scan: the edge's answer — here its refusal — with the query
	// and the scan's time. An admin's too: a viewer is stopped on central.
	link.got = nil
	if rec := center.do("viewer", http.MethodGet, "/api/v1/discovery?duration=1", ""); rec.Code != http.StatusForbidden || len(link.got) != 0 {
		t.Errorf("a viewer's MNDP scan: %d, %d actions handed over", rec.Code, len(link.got))
	}
	rec = center.do("admin", http.MethodGet, "/api/v1/discovery?duration=1", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("the MNDP scan asked on central: %d %s, want the edge's 503", rec.Code, rec.Body.String())
	}
	if len(link.got) != 1 || link.got[0].Path != "/api/v1/discovery" || link.got[0].Query != "duration=1" || link.got[0].Role != "admin" ||
		link.got[0].Own || link.got[0].TimeoutSeconds != int(mndpScanTime/time.Second) {
		t.Errorf("the edge was handed %+v, want the MNDP scan with %v to answer", link.got, mndpScanTime)
	}

	// The raw wifi read is the edge's too, in an action's usual time.
	link.got = nil
	rec = center.do("viewer", http.MethodGet, "/api/v1/debug/wifi?device_id=sw", "")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "device not connected") {
		t.Errorf("the raw wifi read asked on central: %d %s, want the edge's answer", rec.Code, rec.Body.String())
	}
	if len(link.got) != 1 || link.got[0].Query != "device_id=sw" || link.got[0].TimeoutSeconds != 0 {
		t.Errorf("the edge was handed %+v", link.got)
	}
}

// deadlineRecorder is a response that notes the write deadline it is given.
type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (d *deadlineRecorder) SetWriteDeadline(t time.Time) error { d.deadline = t; return nil }

// A scan may take longer than the server gives a request's answer: where it
// runs — here, or on the edge with central waiting — the answer is given the
// scan's time. An action that names no time is given no more than any
// request here, and an action's usual time when it waits for the edge.
func TestAScanIsGivenItsTimeWhereItRuns(t *testing.T) {
	// No scan leaves this machine: the deep scan is asked without a subnet,
	// and the MNDP scan only where the (fake) edge answers it.
	routeros.SetDialPolicy(&routeros.DialPolicy{Enabled: false})
	t.Cleanup(func() { routeros.SetDialPolicy(nil) })
	ask := func(in *relayInstance, role, path string) time.Duration {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+in.tokens[role])
		rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		asked := time.Now()
		in.h.ServeHTTP(rec, req)
		if rec.Code >= 500 {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
		}
		if rec.deadline.IsZero() {
			return 0
		}
		return rec.deadline.Sub(asked)
	}
	// An instance that reads its devices: the scan runs here.
	polling := newRelayInstance(t, &config.Config{Pollers: config.PollersLocal})
	if got := ask(polling, "admin", "/api/v1/discovery/deep"); got < deepScanTime {
		t.Errorf("the deep scan's answer is given %v here, want at least the %v it may take", got, deepScanTime)
	}
	if got := ask(polling, "viewer", "/api/v1/connectivity/prober"); got != 0 {
		t.Errorf("an action that names no time is given %v here, want the server's usual", got)
	}
	// A central whose edge runs it: the browser's request waits as long.
	link := &fakeEdge{takes: true, connected: true, result: edgehub.ActionResult{Status: http.StatusOK, Body: []byte("[]")}}
	center := newRelayInstance(t, central(), WithEdgeActions(link))
	if got := ask(center, "admin", "/api/v1/discovery/deep"); got < deepScanTime {
		t.Errorf("the deep scan's answer is given %v on central, want at least the %v the edge may take", got, deepScanTime)
	}
	if got := ask(center, "admin", "/api/v1/discovery"); got < mndpScanTime {
		t.Errorf("the MNDP scan's answer is given %v on central, want at least %v", got, mndpScanTime)
	}
	if got := ask(center, "viewer", "/api/v1/connectivity/prober"); got < edgehub.ActionAnswerTime || got >= mndpScanTime {
		t.Errorf("an action that names no time is given %v on central, want an action's usual %v", got, edgehub.ActionAnswerTime)
	}
}
