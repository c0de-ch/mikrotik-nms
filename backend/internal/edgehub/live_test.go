package edgehub

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// liveKept is a LiveSink that keeps what it was handed.
type liveKept struct {
	calls int
	edge  string
	live  edgeproto.LivePorts
}

func (k *liveKept) PutPorts(edge string, live edgeproto.LivePorts) {
	k.calls++
	k.edge, k.live = edge, live
}

func putLive(h http.Handler, method, token string, body []byte, gz bool) int {
	req := httptest.NewRequest(method, LivePortsPath, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if gz {
		req.Header.Set("Content-Encoding", "gzip")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code
}

// An edge's live port snapshot is handed on as it was sent — plain or gzip —
// under the edge its token names. Nothing of it is stored.
func TestALiveSnapshotIsHandedOn(t *testing.T) {
	at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	live := edgeproto.LivePorts{
		Snapshot: edgeproto.PortSnapshot{TS: &at, IntervalSeconds: 15, Ready: true,
			Ports: []edgeproto.PortRate{{DeviceID: "sw", Iface: "ether1", Type: "ether", Running: true, RxBps: 1200, TxBps: 300}}},
		ReadAt: map[string]time.Time{"sw": at.Add(-2 * time.Second)},
		SentAt: at.Add(time.Second),
	}
	for _, gz := range []bool{false, true} {
		kept := &liveKept{}
		h := NewOn(&received{}, tokens, time.Now).UseLive(kept)
		body := jsonOf(t, live)
		if gz {
			body = gzipped(body)
		}
		if status := putLive(h, http.MethodPut, tokenSite2, body, gz); status != http.StatusNoContent {
			t.Fatalf("gzip %v: %d, want 204", gz, status)
		}
		got := kept.live
		if kept.calls != 1 || kept.edge != "site2" || len(got.Snapshot.Ports) != 1 || got.Snapshot.Ports[0].RxBps != 1200 ||
			!got.Snapshot.TS.Equal(at) || !got.ReadAt["sw"].Equal(at.Add(-2*time.Second)) || !got.SentAt.Equal(at.Add(time.Second)) {
			t.Errorf("gzip %v: the sink got %d calls, edge %q, %+v", gz, kept.calls, kept.edge, got)
		}
	}
}

// Only an edge central knows puts live data, only by PUT, and only where
// live data is taken at all.
func TestLiveDataIsTakenFromEdgesOnly(t *testing.T) {
	origBody := bodyLimit
	t.Cleanup(func() { bodyLimit = origBody })
	kept := &liveKept{}
	h := NewOn(&received{}, tokens, time.Now).UseLive(kept)
	body := jsonOf(t, edgeproto.LivePorts{})
	for name, c := range map[string]struct {
		method, token string
		body          []byte
		want          int
	}{
		"no token":               {http.MethodPut, "", body, http.StatusUnauthorized},
		"a token no edge has":    {http.MethodPut, "some-other-token-0123456789abcdefghij", body, http.StatusUnauthorized},
		"a post":                 {http.MethodPost, tokenK1M, body, http.StatusMethodNotAllowed},
		"a body that is no JSON": {http.MethodPut, tokenK1M, []byte("rates"), http.StatusBadRequest},
	} {
		if status := putLive(h, c.method, c.token, c.body, false); status != c.want {
			t.Errorf("%s: %d, want %d", name, status, c.want)
		}
	}
	bodyLimit = len(body) - 1
	if status := putLive(h, http.MethodPut, tokenK1M, body, false); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a body above the limit: %d, want 413", status)
	}
	bodyLimit = origBody
	if kept.calls != 0 {
		t.Fatalf("a refused request reached the sink %d times", kept.calls)
	}
	// An instance that reads devices itself takes none: there is no such
	// endpoint, which the edge reads as "not here".
	none := NewOn(&received{}, tokens, time.Now)
	if status := putLive(none, http.MethodPut, tokenK1M, body, false); status != http.StatusNotFound {
		t.Errorf("an instance that takes no live data: %d, want 404", status)
	}
	// In front of the router the path is the handler's.
	seen := 0
	front := h.Before(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { seen++ }))
	if status := putLive(front, http.MethodPut, tokenK1M, body, false); status != http.StatusNoContent || seen != 0 || kept.calls != 1 {
		t.Errorf("through the front handler: %d, the router saw %d requests, the sink %d", status, seen, kept.calls)
	}
}
