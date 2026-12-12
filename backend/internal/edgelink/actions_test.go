package edgelink

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/edgehub"
)

// actionLink is a central that hands out device actions, behind a real HTTP
// server, and an edge's uplink that runs them with run.
func actionLink(t *testing.T, run ActionRunner) (*edgehub.Handler, *Uplink, context.CancelFunc) {
	t.Helper()
	hub := edgehub.NewOn(nil, map[string]string{"k1m": token}, time.Now)
	srv := httptest.NewServer(hub)
	t.Cleanup(srv.Close)
	up := New(dbtest.Open(t), srv.URL, "k1m", token).UseActions(run)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		up.RunActions(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("RunActions did not end with its context")
		}
	})
	// The edge asks: from then on central hands it actions.
	for range 400 {
		if _, takes, connected := hub.ActionEdge(); takes && connected {
			return hub, up, cancel
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the edge never asked central for actions")
	return nil, nil, nil
}

// An action central is asked for is run on the edge, with what central
// passed, and the edge's answer is central's.
func TestTheEdgeRunsWhatCentralHandsIt(t *testing.T) {
	var mu sync.Mutex
	var ran []Action
	hub, _, _ := actionLink(t, func(ctx context.Context, a Action) ActionResult {
		mu.Lock()
		ran = append(ran, a)
		mu.Unlock()
		if _, ok := ctx.Deadline(); !ok {
			t.Error("the action ran without a deadline")
		}
		return ActionResult{Status: 201, ContentType: "application/json", RetryAfter: "7", Body: []byte(`{"ran":"` + a.Path + `"}`)}
	})
	at := time.Date(2026, 12, 4, 21, 0, 0, 0, time.UTC)
	res, err := hub.Do(context.Background(), edgehub.Action{Method: "POST", Path: "/api/v1/connectivity/targets/isp/run", Query: "x=1",
		ContentType: "application/json", Body: []byte(`{"count":3}`), User: "kim", Role: "admin", AuthTime: at})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != 201 || res.ContentType != "application/json" || res.RetryAfter != "7" ||
		string(res.Body) != `{"ran":"/api/v1/connectivity/targets/isp/run"}` {
		t.Errorf("central was answered %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ran) != 1 {
		t.Fatalf("the edge ran %d actions, want 1", len(ran))
	}
	a := ran[0]
	if a.ID == "" || a.Method != "POST" || a.Path != "/api/v1/connectivity/targets/isp/run" || a.Query != "x=1" ||
		a.ContentType != "application/json" || string(a.Body) != `{"count":3}` || a.User != "kim" || a.Role != "admin" || !a.AuthTime.Equal(at) || a.Own {
		t.Errorf("the edge was handed %+v", a)
	}
}

// Central's mark of its own question survives the way to the edge — its JSON
// and the edge's — and an action without it, as an older central sends, is
// unmarked on the edge.
func TestTheMarkOfCentralsOwnQuestionTravels(t *testing.T) {
	var mu sync.Mutex
	var ran []Action
	hub, _, _ := actionLink(t, func(_ context.Context, a Action) ActionResult {
		mu.Lock()
		ran = append(ran, a)
		mu.Unlock()
		return ActionResult{Status: 200}
	})
	for _, own := range []bool{true, false} {
		if _, err := hub.Do(context.Background(), edgehub.Action{Method: "POST", Path: "/api/v1/devices/d1/address-move/verify",
			User: "kim", Role: "admin", Own: own}); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ran) != 2 || !ran[0].Own || ran[1].Own {
		t.Errorf("the edge was handed %+v, want the first marked and the second not", ran)
	}
	// What an older central writes: no "own" at all.
	var older struct {
		Actions []Action `json:"actions"`
	}
	if err := json.Unmarshal([]byte(`{"actions":[{"id":"a1","method":"POST","path":"/api/v1/devices/login-test","user":"kim","role":"admin","timeout_s":20}]}`), &older); err != nil {
		t.Fatal(err)
	}
	if len(older.Actions) != 1 || older.Actions[0].Own {
		t.Errorf("an older central's action decodes as %+v, want it unmarked", older.Actions)
	}
	// The edge hands its API the action as an edgehub.Action (main.go):
	// the two types must stay convertible, the mark included.
	if converted := edgehub.Action(Action{Own: true}); !converted.Own {
		t.Error("the mark is lost converting an edgelink.Action to an edgehub.Action")
	}
}

// Actions run side by side: a slow one does not hold the next.
func TestActionsRunSideBySide(t *testing.T) {
	release := make(chan struct{})
	hub, _, _ := actionLink(t, func(ctx context.Context, a Action) ActionResult {
		if a.Path == "/slow" {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return ActionResult{Status: 200, Body: []byte(a.Path)}
	})
	slow := make(chan edgehub.ActionResult, 1)
	go func() {
		res, _ := hub.Do(context.Background(), edgehub.Action{Method: "GET", Path: "/slow"})
		slow <- res
	}()
	// The quick one is answered while the slow one still runs.
	for range 3 {
		res, err := hub.Do(context.Background(), edgehub.Action{Method: "GET", Path: "/quick", TimeoutSeconds: 5})
		if err != nil || string(res.Body) != "/quick" {
			t.Fatalf("a quick action beside a slow one: %+v, %v", res, err)
		}
	}
	select {
	case res := <-slow:
		t.Fatalf("the slow action ended by itself: %+v", res)
	default:
	}
	close(release)
	if res := <-slow; string(res.Body) != "/slow" {
		t.Errorf("the slow action was answered %+v", res)
	}
}

// An action that panics is answered as a failure, and the next one runs;
// one that outlives its time has its context ended.
func TestAnActionThatFails(t *testing.T) {
	ended := make(chan error, 1)
	hub, _, _ := actionLink(t, func(ctx context.Context, a Action) ActionResult {
		switch a.Path {
		case "/panic":
			panic("boom")
		case "/long":
			<-ctx.Done()
			ended <- ctx.Err()
			return ActionResult{Status: 504}
		}
		return ActionResult{Status: 200}
	})
	res, err := hub.Do(context.Background(), edgehub.Action{Method: "GET", Path: "/panic"})
	if err != nil || res.Status != http.StatusInternalServerError {
		t.Fatalf("a panicking action: %+v, %v; want a 500 answer", res, err)
	}
	if res, err := hub.Do(context.Background(), edgehub.Action{Method: "GET", Path: "/next"}); err != nil || res.Status != 200 {
		t.Fatalf("the action after a panic: %+v, %v", res, err)
	}
	// Central gives it a second; the edge ends it then, and what it answers
	// at that moment is the answer central gets.
	res, err = hub.Do(context.Background(), edgehub.Action{Method: "GET", Path: "/long", TimeoutSeconds: 1})
	if err != nil || res.Status != http.StatusGatewayTimeout {
		t.Fatalf("an action that takes too long = %+v, %v; want the edge's answer once it ended it", res, err)
	}
	select {
	case err := <-ended:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the action's context ended with %v, want its deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the action's context was not ended at its time")
	}
}

// An action that names its time — a network scan — is run that long on the
// edge, not the time an action is given otherwise; and no action for longer
// than the edge allows, whatever central says.
func TestAnActionIsRunForTheTimeItNames(t *testing.T) {
	hub, _, _ := actionLink(t, func(ctx context.Context, a Action) ActionResult {
		left := time.Duration(0)
		if at, ok := ctx.Deadline(); ok {
			left = time.Until(at)
		}
		return ActionResult{Status: 200, Body: []byte(left.Round(time.Second).String())}
	})
	for _, tc := range []struct {
		seconds int
		lo, hi  time.Duration
	}{
		{0, actionTime - 2*time.Second, actionTime},
		{65, 63 * time.Second, 65 * time.Second},
		{3600, actionTimeMax - 2*time.Second, actionTimeMax},
	} {
		res, err := hub.Do(context.Background(), edgehub.Action{Method: "GET", Path: "/scan", TimeoutSeconds: tc.seconds})
		if err != nil {
			t.Fatal(err)
		}
		left, err := time.ParseDuration(string(res.Body))
		if err != nil || left < tc.lo || left > tc.hi {
			t.Errorf("an action that names %d s was given %q on the edge (%v), want %v to %v", tc.seconds, res.Body, err, tc.lo, tc.hi)
		}
	}
}

// waits runs RunActions against a central that answers every question with
// status, and returns the pauses it took before the test ended it.
func waits(t *testing.T, url string, status int) []time.Duration {
	t.Helper()
	asked := 0
	if url == "" {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked++
			w.WriteHeader(status)
		}))
		t.Cleanup(srv.Close)
		url = srv.URL
	}
	up := New(dbtest.Open(t), url, "k1m", token).UseActions(func(context.Context, Action) ActionResult { return ActionResult{} })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var pauses []time.Duration
	up.sleep = func(_ context.Context, d time.Duration) bool {
		pauses = append(pauses, d)
		if len(pauses) == 3 {
			cancel()
			return false
		}
		return true
	}
	done := make(chan struct{})
	go func() { defer close(done); up.RunActions(ctx) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RunActions did not end")
	}
	return pauses
}

// A central that hands out none is asked again a minute later; one that
// cannot be reached, sooner and then more slowly.
func TestAskingAgain(t *testing.T) {
	for name, status := range map[string]int{
		"an older release": http.StatusNotFound, "a refused token": http.StatusUnauthorized, "several edges": http.StatusConflict,
	} {
		if got := waits(t, "", status); len(got) != 3 || got[0] != actionsNotGiven || got[1] != actionsNotGiven {
			t.Errorf("%s: asked again after %v, want %v each time", name, got, actionsNotGiven)
		}
	}
	if got := waits(t, "", http.StatusBadGateway); len(got) != 3 || got[0] != retryFirst || got[1] != 2*retryFirst || got[2] != 4*retryFirst {
		t.Errorf("a central that answers 502: asked again after %v, want %v doubling", got, retryFirst)
	}
}

// Without a runner nothing is asked; and actions are not taken over plain
// http from another host — whoever answered would have this instance act
// on its devices.
func TestActionsAreNotTakenFromJustAnybody(t *testing.T) {
	asked := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked = true }))
	defer srv.Close()
	New(dbtest.Open(t), srv.URL, "k1m", token).RunActions(context.Background()) // no runner: returns
	if asked {
		t.Error("an uplink without a runner asked for actions")
	}
	ran := false
	up := New(dbtest.Open(t), "http://central.example", "k1m", token).UseActions(func(context.Context, Action) ActionResult {
		ran = true
		return ActionResult{}
	})
	done := make(chan struct{})
	go func() { defer close(done); up.RunActions(context.Background()) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunActions over plain http to another host did not return")
	}
	if ran {
		t.Error("an action was run for a central reached over plain http")
	}
}
