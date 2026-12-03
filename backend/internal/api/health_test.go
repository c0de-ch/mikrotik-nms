package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mikrotik-nms/backend/internal/config"
)

// /health needs no login and says what a deploy is confirmed by from
// outside: that the instance is up, whether it polls, and the commit it was
// built from — the one the build names, else the one Go stamped.
func TestHealthReportsTheBuildCommit(t *testing.T) {
	s := &Server{cfg: &config.Config{Pollers: config.PollersOff}}
	health := func() map[string]string {
		t.Helper()
		rec := httptest.NewRecorder()
		s.handleHealth(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		var out map[string]string
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("health = %d %s", rec.Code, rec.Body.String())
		}
		return out
	}
	got := health()
	if got["status"] != "ok" || got["pollers"] != "off" || got["instance_id"] == "" {
		t.Errorf("health = %v", got)
	}
	if _, ok := got["commit"]; !ok {
		t.Errorf("health = %v, want a commit field (empty when the build does not know it)", got)
	}

	old := buildCommit
	buildCommit = "815c466f00000000000000000000000000000000"
	t.Cleanup(func() { buildCommit = old })
	if got := health()["commit"]; got != buildCommit {
		t.Errorf("commit = %q, want the one the build named", got)
	}
}
