package edgehub

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

var onlyK1M = map[string]string{"k1m": tokenK1M}

// askConfig asks h for the configuration as the edge with token would.
func askConfig(h http.Handler, method, token, have string) (int, edgeproto.ConfigAnswer, string) {
	target := ConfigPath
	if have != "" {
		target += "?have=" + have
	}
	req := httptest.NewRequest(method, target, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var ans edgeproto.ConfigAnswer
	_ = json.Unmarshal(w.Body.Bytes(), &ans)
	return w.Code, ans, w.Body.String()
}

// central is a database with a device — its stored login as a database holds
// it, encrypted — a setting and a ping target.
func central(t *testing.T) *sql.DB {
	t.Helper()
	db := dbtest.Open(t)
	if _, err := db.Exec(`INSERT INTO devices (id, address, username, password_enc) VALUES ('sw', '192.0.2.1', 'nms-poll', 'enc:v1:c3RvcmVk')`); err != nil {
		t.Fatal(err)
	}
	if err := queries.SetSetting(db, "wifi_interval", "30"); err != nil {
		t.Fatal(err)
	}
	if err := queries.CreatePingTarget(db, &queries.PingTarget{ID: "isp", Kind: "internet", Address: "198.51.100.1", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	return db
}

// Central gives its edge the whole configuration, tells it by a revision
// whether it has it already, and remembers what the edge said it has.
func TestCentralGivesItsEdgeTheConfiguration(t *testing.T) {
	db := central(t)
	at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	h := New(db, nil, onlyK1M)
	h.now = func() time.Time { return at }

	status, ans, body := askConfig(h, http.MethodGet, tokenK1M, "")
	if status != http.StatusOK || ans.Revision == "" {
		t.Fatalf("the first question: %d %s", status, body)
	}
	cfg := ans.Config
	if len(cfg.Devices) != 1 || cfg.Devices[0].ID != "sw" || cfg.Devices[0].Address != "192.0.2.1" || cfg.Devices[0].Username != "nms-poll" ||
		cfg.Settings["wifi_interval"] != "30" || len(cfg.PingTargets) != 1 || cfg.PingTargets[0].Address != "198.51.100.1" {
		t.Errorf("the configuration = %+v", cfg)
	}
	// The login travels as it is stored: central does not open it.
	if cfg.Devices[0].Secret != "enc:v1:c3RvcmVk" {
		t.Errorf("the device's secret is sent as %q, want the stored value", cfg.Devices[0].Secret)
	}
	if asked := h.ConfigAsked(); len(asked) != 1 || asked[0].Edge != "k1m" || asked[0].Have != "" || asked[0].InSync ||
		asked[0].Current != ans.Revision || !asked[0].AskedAt.Equal(at) {
		t.Errorf("what central knows of the edge = %+v", asked)
	}

	// The edge has it: nothing is sent.
	status, _, body = askConfig(h, http.MethodGet, tokenK1M, ans.Revision)
	if status != http.StatusNotModified || body != "" {
		t.Errorf("asking with the current revision: %d %q, want 304 and no body", status, body)
	}
	if asked := h.ConfigAsked(); len(asked) != 1 || !asked[0].InSync || asked[0].Have != ans.Revision {
		t.Errorf("what central knows of the edge = %+v, want it in step", asked)
	}

	// An edit is another revision, and the whole of it again.
	if err := queries.PauseDevicePolling(db, "sw", at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	status, next, _ := askConfig(h, http.MethodGet, tokenK1M, ans.Revision)
	if status != http.StatusOK || next.Revision == ans.Revision || next.Config.Devices[0].PausedUntil == nil ||
		!next.Config.Devices[0].PausedUntil.Equal(at.Add(time.Hour)) || next.Config.Settings["wifi_interval"] != "30" {
		t.Errorf("after an edit: %d %+v", status, next)
	}
	if asked := h.ConfigAsked(); asked[0].InSync || asked[0].Current != next.Revision {
		t.Errorf("what central knows of the edge = %+v, want it behind", asked)
	}
}

// Only the edge central knows is given the configuration, only when there
// is one to give, and only while central can say whose it is.
func TestTheConfigurationIsGivenToCentralsOneEdgeOnly(t *testing.T) {
	db := central(t)
	h := New(db, nil, onlyK1M)
	if status, _, _ := askConfig(h, http.MethodGet, "", ""); status != http.StatusUnauthorized {
		t.Errorf("without a token: %d, want 401", status)
	}
	if status, _, _ := askConfig(h, http.MethodGet, tokenSite2, ""); status != http.StatusUnauthorized {
		t.Errorf("with a token central does not know: %d, want 401", status)
	}
	if status, _, _ := askConfig(h, http.MethodPost, tokenK1M, ""); status != http.StatusMethodNotAllowed {
		t.Errorf("a POST: %d, want 405", status)
	}
	if len(h.ConfigAsked()) != 0 {
		t.Errorf("a refused question was remembered: %+v", h.ConfigAsked())
	}

	// Two edges given the same device list would both read every device.
	both := New(db, nil, tokens)
	for _, token := range []string{tokenK1M, tokenSite2} {
		status, _, body := askConfig(both, http.MethodGet, token, "")
		if status != http.StatusConflict || strings.Contains(body, "192.0.2.1") {
			t.Errorf("with two edges configured: %d %s, want 409 and no configuration", status, body)
		}
	}

	// A central that holds nothing gives none: an edge that took its empty
	// device list would stop reading every device.
	empty := New(dbtest.Open(t), nil, onlyK1M)
	if status, _, body := askConfig(empty, http.MethodGet, tokenK1M, ""); status != http.StatusPreconditionRequired || strings.Contains(body, "revision") {
		t.Errorf("an empty central: %d %s, want 428", status, body)
	}
	// One whose devices were all removed, while it has the edge's stream,
	// says so: no devices is its word then.
	if _, err := db.Exec(`DELETE FROM devices`); err != nil {
		t.Fatal(err)
	}
	if _, err := queries.OpenStream(db, "k1m", "epoch-1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if status, ans, body := askConfig(h, http.MethodGet, tokenK1M, ""); status != http.StatusOK || ans.Revision == "" || len(ans.Config.Devices) != 0 {
		t.Errorf("a central whose devices were removed: %d %s, want its empty list", status, body)
	}

	// A handler without a database (a test's receiver) gives none.
	if status, _, _ := askConfig(NewOn(&received{}, onlyK1M, time.Now), http.MethodGet, tokenK1M, ""); status != http.StatusNotFound {
		t.Errorf("a handler without a database: %d, want 404", status)
	}

	// In front of the browsers' router the path is the handler's.
	reached := false
	front := New(central(t), nil, onlyK1M).Before(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	if status, ans, _ := askConfig(front, http.MethodGet, tokenK1M, ""); status != http.StatusOK || ans.Revision == "" || reached {
		t.Errorf("through the front handler: %d, the router reached: %v", status, reached)
	}
}
