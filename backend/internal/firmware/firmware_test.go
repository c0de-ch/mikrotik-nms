package firmware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseNewest(t *testing.T) {
	v, built, err := ParseNewest("7.16.2 1732700000\n")
	if err != nil || v != "7.16.2" || built.Unix() != 1732700000 {
		t.Errorf("got %q %v %v", v, built, err)
	}
	if v, built, err := ParseNewest("7.17rc3"); err != nil || v != "7.17rc3" || !built.IsZero() {
		t.Errorf("version only: %q %v %v", v, built, err)
	}
	for _, bad := range []string{"", "   ", "<html>", "7.16 abc", "7.16 1 2", "7.16 -5"} {
		if _, _, err := ParseNewest(bad); err == nil {
			t.Errorf("ParseNewest(%q) accepted", bad)
		}
	}
}

func TestFeedFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/routeros/NEWESTa7.stable":
			_, _ = w.Write([]byte("7.16.2 1732700000"))
		case "/routeros/NEWESTa7.testing":
			_, _ = w.Write([]byte(strings.Repeat("7", 1000)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	f := Feed{BaseURL: srv.URL + "/routeros/"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rel, err := f.Fetch(ctx, "stable")
	if err != nil || rel.Version != "7.16.2" || rel.Channel != "stable" {
		t.Fatalf("stable: %+v %v", rel, err)
	}
	if _, err := f.Fetch(ctx, "long-term"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("404 not reported: %v", err)
	}
	if _, err := f.Fetch(ctx, "testing"); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("oversized body accepted: %v", err)
	}
	if _, err := f.Fetch(ctx, "../etc"); err == nil {
		t.Error("an unknown channel must never be put in the URL")
	}
}
