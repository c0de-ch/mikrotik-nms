package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgehub"
	"github.com/mikrotik-nms/backend/internal/poller"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// edgeRefresh is an edge that answers how its client refresh stands with
// status, and records what it was asked.
func edgeRefresh(status *poller.ClientRefreshStatus) *fakeEdge {
	edge := &fakeEdge{takes: true, connected: true}
	edge.run = func(ctx context.Context, a edgehub.Action) edgehub.ActionResult {
		if a.Method != http.MethodGet || a.Path != "/api/v1/clients/refresh" {
			return edgehub.ActionResult{Status: http.StatusAccepted, ContentType: "application/json", Body: []byte(`{"refresh":{"running":true,"available":true}}`)}
		}
		// The list's question has an end of its own: it does not wait as
		// long as an action may.
		if at, ok := ctx.Deadline(); !ok || time.Until(at) > clientRefreshAskTime {
			return edgehub.ActionResult{Status: http.StatusInternalServerError, Body: []byte(`{"error":"asked without the list's own deadline"}`)}
		}
		body, _ := json.Marshal(map[string]any{"refresh": clientRefreshView{ClientRefreshStatus: *status, Available: true}})
		return edgehub.ActionResult{Status: http.StatusOK, ContentType: "application/json", Body: body}
	}
	return edge
}

func listClients(t *testing.T, in *relayInstance, role string) clientListBody {
	t.Helper()
	rec := in.do(role, http.MethodGet, "/api/v1/clients", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /clients = %d %s", rec.Code, rec.Body.String())
	}
	var body clientListBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return body
}

// On a central whose edge runs its device actions, the client list — which
// is central's own, from its database — shows how the refresh stands on the
// edge, asked in the name of whoever reads the list; and a refresh asked
// for there is the edge's to run.
func TestACentralShowsItsEdgesClientRefresh(t *testing.T) {
	next := time.Now().Add(4 * time.Minute).UTC().Truncate(time.Second)
	status := &poller.ClientRefreshStatus{Running: true, MinIntervalSeconds: 300, NextAllowedAt: &next, Clients: 7, DevicesRead: 3}
	edge := edgeRefresh(status)
	in := newRelayInstance(t, central(), WithEdgeActions(edge))
	if err := queries.UpsertMACLookup(in.s.db, &queries.MACLookup{MACAddress: "02:00:00:00:00:0A", IPAddress: "192.0.2.10", Source: "arp"}, queries.Stamp{}); err != nil {
		t.Fatal(err)
	}

	body := listClients(t, in, "viewer")
	if body.Total != 1 {
		t.Errorf("the list has %d clients, want central's own cache (1)", body.Total)
	}
	rf := body.Refresh
	if !rf.Available || !rf.Running || rf.MinIntervalSeconds != 300 || rf.NextAllowedAt == nil || !rf.NextAllowedAt.Equal(next) ||
		rf.Clients != 7 || rf.DevicesRead != 3 {
		t.Errorf("the list's refresh = %+v, want the edge's", rf)
	}
	if len(edge.got) != 1 {
		t.Fatalf("the edge was asked %d times, want once", len(edge.got))
	}
	if a := edge.got[0]; a.Method != http.MethodGet || a.Path != "/api/v1/clients/refresh" || a.User != "viewer" || a.Role != "viewer" ||
		a.TimeoutSeconds != int(clientRefreshAskTime/time.Second) {
		t.Errorf("the edge was asked %+v", a)
	}

	// Asking for a refresh is the edge's to answer.
	edge.got = nil
	rec := in.do("viewer", http.MethodPost, "/api/v1/clients/refresh", "")
	if rec.Code != http.StatusAccepted || len(edge.got) != 1 || edge.got[0].Method != http.MethodPost || edge.got[0].Path != "/api/v1/clients/refresh" {
		t.Errorf("POST /clients/refresh = %d, handed over as %+v; want the edge's 202", rec.Code, edge.got)
	}
}

// An edge that cannot say how its refresh stands has none to offer: the
// list is served all the same, without the control.
func TestACentralOffersNoRefreshItsEdgeCannotAnswerFor(t *testing.T) {
	answers := func(status int, body string) func(context.Context, edgehub.Action) edgehub.ActionResult {
		return func(context.Context, edgehub.Action) edgehub.ActionResult {
			return edgehub.ActionResult{Status: status, ContentType: "application/json", Body: []byte(body)}
		}
	}
	for name, edge := range map[string]*fakeEdge{
		"the edge is away":            {takes: true, connected: false},
		"it does not answer in time":  {takes: true, connected: true, err: edgehub.ErrNoAnswer},
		"it knows no such question":   {takes: true, connected: true, run: answers(http.StatusNotFound, `{"error":"no such action","code":"not_relayed"}`)},
		"its answer is no state":      {takes: true, connected: true, run: answers(http.StatusOK, `{"clients":[]}`)},
		"it fails":                    {takes: true, connected: true, run: answers(http.StatusInternalServerError, `{"refresh":{"available":true,"running":true,"min_interval_seconds":300}}`)},
		"its answer cannot be read":   {takes: true, connected: true, run: answers(http.StatusOK, `<html>`)},
		"its refresh is switched off": {takes: true, connected: true, run: answers(http.StatusOK, `{"refresh":{"available":false,"min_interval_seconds":300}}`)},
	} {
		in := newRelayInstance(t, central(), WithEdgeActions(edge))
		rf := listClients(t, in, "admin").Refresh
		if rf.Available || rf.Running || rf.MinIntervalSeconds != 300 {
			t.Errorf("%s: the list's refresh = %+v, want none on offer", name, rf)
		}
		if name == "the edge is away" && len(edge.got) != 0 {
			t.Errorf("%s: it was asked all the same", name)
		}
	}
	// A central no edge takes actions from shows its own state: none.
	edge := &fakeEdge{takes: false}
	in := newRelayInstance(t, central(), WithEdgeActions(edge))
	if rf := listClients(t, in, "admin").Refresh; rf.Available || len(edge.got) != 0 {
		t.Errorf("no edge takes actions: refresh = %+v, the edge was asked %d times", rf, len(edge.got))
	}
}

// A refresh the edge has finished is over on central once what it found is
// there: until the edge's stream is applied up to where the refresh's
// records end, the list still shows it as running — for a minute at most.
func TestACentralShowsARefreshAsRunningUntilItsRecordsArrive(t *testing.T) {
	now := time.Now().UTC()
	started, finished := now.Add(-20*time.Second), now.Add(-5*time.Second)
	status := &poller.ClientRefreshStatus{MinIntervalSeconds: 300, StartedAt: &started, FinishedAt: &finished, Clients: 7, DevicesRead: 3,
		Stream: &poller.ClientRefreshStream{Epoch: "e1", Seq: 40}}
	edge := edgeRefresh(status)
	in := newRelayInstance(t, central(), WithEdgeActions(edge))
	applied := func(edgeID, epoch string, seq int64) {
		t.Helper()
		if _, err := queries.OpenStream(in.s.db, edgeID, epoch, now); err != nil {
			t.Fatal(err)
		}
		if err := queries.SetStreamApplied(in.s.db, edgeID, epoch, seq, now); err != nil {
			t.Fatal(err)
		}
	}
	running := func(why string, want bool) {
		t.Helper()
		rf := listClients(t, in, "viewer").Refresh
		if rf.Running != want || (rf.FinishedAt == nil) != want || rf.Clients != 7 || !rf.Available {
			t.Errorf("%s: refresh = %+v (finished %v), want running %v", why, rf, rf.FinishedAt, want)
		}
	}

	running("central has not heard of the stream", true)
	// Another edge's stream, and an older run of this edge's numbers, say
	// nothing of this refresh.
	applied("other", "e1", 99)
	applied("k1m", "e0", 99)
	running("other streams are further", true)
	applied("k1m", "e1", 39)
	running("one record short", true)
	applied("k1m", "e1", 40)
	running("the refresh's records are applied", false)

	// A refresh that still runs on the edge is running, whatever the stream.
	status.Running, status.FinishedAt = true, nil
	running("it runs on the edge", true)
	status.Running, status.FinishedAt = false, &finished

	// An edge that keeps no outbox names no point: its state is shown as it is.
	status.Stream = &poller.ClientRefreshStream{Epoch: "e1", Seq: 41}
	running("a later refresh, not yet here", true)
	status.Stream = nil
	running("no point named", false)
}

// A stream that stands still is not a refresh that runs: central holds a
// finished refresh as running for a minute at most after it ended, as the
// edge measures it — a duration, so whatever the edge's clock (which stamped
// FinishedAt) says; an old refresh is never held, also when central sees it
// for the first time.
func TestCentralHoldsAFinishedRefreshAMinuteAfterItEnded(t *testing.T) {
	s := &Server{db: newTestDB(t)}
	now := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)
	for name, finished := range map[string]time.Time{
		"the edge's clock agrees":       now.Add(-5 * time.Second),
		"the edge's clock is behind 1h": now.Add(-time.Hour),
		"the edge's clock is ahead 1h":  now.Add(time.Hour),
	} {
		for _, step := range []struct {
			ago  time.Duration
			want bool
		}{{0, true}, {5 * time.Second, true}, {59 * time.Second, true}, {61 * time.Second, false}, {time.Hour, false}} {
			s.refreshHold = refreshHold{} // each as if central saw the point now for the first time
			end, ago := finished, step.ago.Milliseconds()
			view := clientRefreshView{Available: true, ClientRefreshStatus: poller.ClientRefreshStatus{FinishedAt: &end, FinishedAgoMs: &ago,
				Stream: &poller.ClientRefreshStream{Epoch: "e9", Seq: 5}}}
			s.untilArrived(&view, "k1m", now)
			if held := view.Running && view.FinishedAt == nil; held != step.want {
				t.Errorf("%s, ended %v ago: held %v, want %v", name, step.ago, held, step.want)
			}
		}
	}
}

// An edge of a release that does not say how long ago its refresh ended:
// central holds it for a minute at most from when it first saw the point its
// records end at — on its own clock, whatever the edge's clock says.
func TestCentralHoldsAFinishedRefreshAMinuteOnItsOwnClock(t *testing.T) {
	s := &Server{db: newTestDB(t)}
	t0 := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)
	for name, finished := range map[string]time.Time{
		"the edge's clock agrees":       t0.Add(-5 * time.Second),
		"the edge's clock is behind 1h": t0.Add(-time.Hour),
		"the edge's clock is ahead 1h":  t0.Add(time.Hour),
	} {
		s.refreshHold = refreshHold{}
		held := func(at time.Time) bool {
			end := finished
			view := clientRefreshView{Available: true, ClientRefreshStatus: poller.ClientRefreshStatus{FinishedAt: &end,
				Stream: &poller.ClientRefreshStream{Epoch: "e9", Seq: 5}}}
			s.untilArrived(&view, "k1m", at)
			return view.Running && view.FinishedAt == nil
		}
		for _, step := range []struct {
			after time.Duration
			want  bool
		}{{0, true}, {30 * time.Second, true}, {59 * time.Second, true}, {61 * time.Second, false}, {10 * time.Minute, false}} {
			if got := held(t0.Add(step.after)); got != step.want {
				t.Errorf("%s: %v after central first saw the point: held %v, want %v", name, step.after, got, step.want)
			}
		}
	}
	// Another point is another refresh: its minute starts when it is seen.
	s.refreshHold = refreshHold{}
	if since := s.refreshHold.since("e9/5", t0); !since.Equal(t0) {
		t.Errorf("first sight at %v, want %v", since, t0)
	}
	if since := s.refreshHold.since("e9/6", t0.Add(5*time.Minute)); !since.Equal(t0.Add(5 * time.Minute)) {
		t.Errorf("a new point's first sight = %v, want when it was seen", since)
	}
}

// The instance that reads the devices answers for its own refresh — to its
// own browsers and, on an edge, to central: how it stands, and a start.
func TestAnEdgeAnswersCentralForItsClientRefresh(t *testing.T) {
	routeros.SetDialPolicy(nil)
	t.Cleanup(func() { routeros.SetDialPolicy(nil) })
	started := time.Now().UTC().Truncate(time.Second)
	refresher := &fakeClientRefresher{status: poller.ClientRefreshStatus{Running: true, StartedAt: &started, MinIntervalSeconds: 300,
		Stream: &poller.ClientRefreshStream{Epoch: "e1", Seq: 12}}}
	in := newRelayInstance(t, followingEdge(), func(s *Server) { s.clients = refresher })

	decode := func(body []byte) clientRefreshView {
		t.Helper()
		var answer struct {
			Refresh clientRefreshView `json:"refresh"`
		}
		if err := json.Unmarshal(body, &answer); err != nil {
			t.Fatalf("decode %q: %v", body, err)
		}
		return answer.Refresh
	}
	check := func(who string, code int, rf clientRefreshView) {
		t.Helper()
		if code != http.StatusOK || !rf.Available || !rf.Running || rf.StartedAt == nil || !rf.StartedAt.Equal(started) ||
			rf.Stream == nil || *rf.Stream != (poller.ClientRefreshStream{Epoch: "e1", Seq: 12}) {
			t.Errorf("%s: GET /clients/refresh = %d %+v (stream %+v), want this instance's refresh", who, code, rf, rf.Stream)
		}
	}
	var rec *httptest.ResponseRecorder = in.do("viewer", http.MethodGet, "/api/v1/clients/refresh", "")
	check("a browser", rec.Code, decode(rec.Body.Bytes()))

	res := in.run(context.Background(), edgehub.Action{ID: "a1", Method: http.MethodGet, Path: "/api/v1/clients/refresh", User: "kim", Role: "viewer"})
	check("central", res.Status, decode(res.Body))
	if refresher.starts != 0 {
		t.Fatalf("asking how the refresh stands started %d", refresher.starts)
	}

	res = in.run(context.Background(), edgehub.Action{ID: "a2", Method: http.MethodPost, Path: "/api/v1/clients/refresh", User: "kim", Role: "viewer"})
	if res.Status != http.StatusAccepted || refresher.starts != 1 || !decode(res.Body).Running {
		t.Errorf("central's POST /clients/refresh = %d %s (starts %d), want this instance's refresh started", res.Status, res.Body, refresher.starts)
	}
}

// The list a browser reads when central says the refresh is over is the
// refreshed one. The refresh's records may arrive while central asks the
// edge how it stands — the stream applies a record's row and the stream's
// point in one transaction — so the cache is read after that question: an
// answer that says "done" carries what the refresh found.
func TestACentralsFinishedRefreshComesWithItsRows(t *testing.T) {
	now := time.Now().UTC()
	started, finished := now.Add(-10*time.Second), now.Add(-2*time.Second)
	edge := &fakeEdge{takes: true, connected: true}
	in := newRelayInstance(t, central(), WithEdgeActions(edge))
	if _, err := queries.OpenStream(in.s.db, "k1m", "e1", now); err != nil {
		t.Fatal(err)
	}
	edge.run = func(context.Context, edgehub.Action) edgehub.ActionResult {
		// While central asks, the refresh's record arrives.
		tx, err := in.s.db.Begin()
		if err != nil {
			t.Error(err)
			return edgehub.ActionResult{Status: http.StatusInternalServerError}
		}
		defer func() { _ = tx.Rollback() }()
		if err := queries.UpsertMACLookup(tx, &queries.MACLookup{MACAddress: "02:00:00:00:00:0B", IPAddress: "192.0.2.11", Source: "arp"}, queries.Stamp{}); err != nil {
			t.Error(err)
		}
		if err := queries.SetStreamApplied(tx, "k1m", "e1", 40, now); err != nil {
			t.Error(err)
		}
		if err := tx.Commit(); err != nil {
			t.Error(err)
		}
		body, _ := json.Marshal(map[string]any{"refresh": clientRefreshView{Available: true, ClientRefreshStatus: poller.ClientRefreshStatus{
			MinIntervalSeconds: 300, StartedAt: &started, FinishedAt: &finished, Clients: 1, DevicesRead: 1,
			Stream: &poller.ClientRefreshStream{Epoch: "e1", Seq: 40}}}})
		return edgehub.ActionResult{Status: http.StatusOK, ContentType: "application/json", Body: body}
	}

	body := listClients(t, in, "viewer")
	if body.Refresh.Running || body.Refresh.FinishedAt == nil {
		t.Fatalf("the list's refresh = %+v, want it over: its record has arrived", body.Refresh)
	}
	if body.Total != 1 {
		t.Errorf("the list says the refresh is over and has %d clients, want the refreshed one", body.Total)
	}
}
