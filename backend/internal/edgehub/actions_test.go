package edgehub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const k1mToken = "k1m-token-0123456789abcdef0123456789"

// testClock is a clock a test moves while handlers read it.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// actionHub is a central that takes edge k1m's records, on a clock the test
// moves, behind a real HTTP server.
func actionHub(t *testing.T) (*Handler, *httptest.Server, *testClock) {
	t.Helper()
	clock := &testClock{now: time.Date(2026, 12, 4, 22, 0, 0, 0, time.UTC)}
	h := NewOn(nil, map[string]string{"k1m": k1mToken}, clock.Now)
	srv := httptest.NewServer(h.Before(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "the browsers' router", http.StatusTeapot)
	})))
	t.Cleanup(srv.Close)
	return h, srv, clock
}

// askE is an edge's question for work: the status and the actions handed
// out.
func askE(srv *httptest.Server, token string, wait int) (int, []Action, error) {
	req, _ := http.NewRequest(http.MethodGet, srv.URL+ActionsPath+"?wait="+itoa(wait), nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	var got struct {
		Actions []Action `json:"actions"`
	}
	_ = json.NewDecoder(res.Body).Decode(&got)
	return res.StatusCode, got.Actions, nil
}

// ask is askE on the test's own goroutine.
func ask(t *testing.T, srv *httptest.Server, token string, wait int) (int, []Action) {
	t.Helper()
	status, actions, err := askE(srv, token, wait)
	if err != nil {
		t.Fatal(err)
	}
	return status, actions
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// answerAction posts an edge's answer.
func answerAction(t *testing.T, srv *httptest.Server, token string, res ActionResult) int {
	t.Helper()
	raw, _ := json.Marshal(res)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+ActionResultPath, bytes.NewReader(raw))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	out, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	out.Body.Close()
	return out.StatusCode
}

// An action central hands its edge reaches the edge's held question at
// once, and the edge's answer the one who asked.
func TestAnActionGoesToTheEdgeAndItsAnswerBack(t *testing.T) {
	h, srv, _ := actionHub(t)

	// Nobody has asked yet: no edge runs actions for this instance.
	if edge, takes, connected := h.ActionEdge(); edge != "k1m" || takes || connected {
		t.Fatalf("before the edge asked: %q, takes %v, connected %v", edge, takes, connected)
	}
	if _, err := h.Do(context.Background(), Action{Method: "GET", Path: "/api/v1/x"}); !errors.Is(err, ErrNoActionEdge) {
		t.Fatalf("Do before the edge asked = %v, want ErrNoActionEdge", err)
	}

	// The edge holds a question open.
	type handed struct {
		status  int
		actions []Action
	}
	held := make(chan handed, 1)
	go func() {
		status, actions, _ := askE(srv, k1mToken, 20)
		held <- handed{status, actions}
	}()
	waitFor(t, "the edge's question to be held", func() bool { _, takes, connected := h.ActionEdge(); return takes && connected })

	at := time.Date(2026, 12, 4, 21, 55, 0, 0, time.UTC)
	done := make(chan struct{})
	var res ActionResult
	var doErr error
	go func() {
		defer close(done)
		res, doErr = h.Do(context.Background(), Action{Method: "POST", Path: "/api/v1/connectivity/targets/isp/run", Query: "a=b",
			ContentType: "application/json", Body: []byte(`{"count":3}`), User: "kim", Role: "admin", AuthTime: at})
	}()

	got := <-held
	if got.status != http.StatusOK || len(got.actions) != 1 {
		t.Fatalf("the held question was answered %d with %d actions, want 200 with one", got.status, len(got.actions))
	}
	a := got.actions[0]
	if a.ID == "" || a.Method != "POST" || a.Path != "/api/v1/connectivity/targets/isp/run" || a.Query != "a=b" ||
		a.ContentType != "application/json" || string(a.Body) != `{"count":3}` || a.User != "kim" || a.Role != "admin" ||
		!a.AuthTime.Equal(at) || a.TimeoutSeconds != int(ActionAnswerTime/time.Second) {
		t.Errorf("the edge was handed %+v", a)
	}

	// Its answer goes to who asked; a second one for the same action to nobody.
	answer := ActionResult{ID: a.ID, Status: 409, ContentType: "application/json", RetryAfter: "30", Body: []byte(`{"error":"paused"}`)}
	if code := answerAction(t, srv, k1mToken, answer); code != http.StatusNoContent {
		t.Fatalf("the answer was taken with %d, want 204", code)
	}
	<-done
	if doErr != nil || res.Status != 409 || res.ContentType != "application/json" || res.RetryAfter != "30" || string(res.Body) != `{"error":"paused"}` {
		t.Errorf("Do returned %+v, %v", res, doErr)
	}
	if code := answerAction(t, srv, k1mToken, answer); code != http.StatusNotFound {
		t.Errorf("a second answer was taken with %d, want 404", code)
	}

	// Nothing waits: a question that is not to be held is answered with
	// nothing at once, and what was handed out is not handed out again.
	began := time.Now()
	if status, actions := ask(t, srv, k1mToken, 0); status != http.StatusNoContent || len(actions) != 0 {
		t.Errorf("a question with nothing waiting = %d with %d actions, want 204", status, len(actions))
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("a question with wait=0 was held for %v", took)
	}
	// One that is to be held a second is held about that long.
	began = time.Now()
	if status, _ := ask(t, srv, k1mToken, 1); status != http.StatusNoContent {
		t.Errorf("a question held a second = %d, want 204", status)
	}
	if took := time.Since(began); took < 900*time.Millisecond || took > 5*time.Second {
		t.Errorf("a question with wait=1 was held for %v", took)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 400 {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// An edge that stopped asking is away: an action is refused at once rather
// than left waiting for nobody.
func TestAnEdgeThatStoppedAskingIsAway(t *testing.T) {
	h, srv, now := actionHub(t)
	if status, _ := ask(t, srv, k1mToken, 0); status != http.StatusNoContent {
		t.Fatalf("ask = %d", status)
	}
	if _, takes, connected := h.ActionEdge(); !takes || !connected {
		t.Fatalf("right after a question: takes %v, connected %v", takes, connected)
	}
	now.Add(actionAwayAfter)
	if _, _, connected := h.ActionEdge(); !connected {
		t.Errorf("exactly %v after its last question the edge is away already", actionAwayAfter)
	}
	now.Add(time.Second)
	if _, takes, connected := h.ActionEdge(); !takes || connected {
		t.Errorf("past %v: takes %v, connected %v; want it to take actions and be away", actionAwayAfter, takes, connected)
	}
	if _, err := h.Do(context.Background(), Action{Method: "GET", Path: "/api/v1/x"}); !errors.Is(err, ErrEdgeAway) {
		t.Errorf("Do for an edge that is away = %v, want ErrEdgeAway", err)
	}
}

// The edge ends an action at its time and answers then: that answer, on
// its way when the time is up on central, is the one the asker gets — not
// "no answer".
func TestAnAnswerGivenWhenTheTimeIsUpStillCounts(t *testing.T) {
	h, srv, _ := actionHub(t)
	ask(t, srv, k1mToken, 0)

	type outcome struct {
		res ActionResult
		err error
	}
	done := make(chan outcome, 1)
	asked := time.Now()
	go func() {
		res, err := h.Do(context.Background(), Action{Method: "GET", Path: "/api/v1/long", TimeoutSeconds: 1})
		done <- outcome{res, err}
	}()
	var a Action
	waitFor(t, "the action to be handed out", func() bool {
		_, actions := ask(t, srv, k1mToken, 0)
		if len(actions) == 1 {
			a = actions[0]
		}
		return a.ID != ""
	})
	// The edge answers a moment after the action's second is over.
	time.Sleep(time.Until(asked.Add(time.Second + 200*time.Millisecond)))
	if code := answerAction(t, srv, k1mToken, ActionResult{ID: a.ID, Status: http.StatusGatewayTimeout, Body: []byte("ended at its time")}); code != http.StatusNoContent {
		t.Fatalf("the edge's answer was taken with %d, want 204", code)
	}
	got := <-done
	if got.err != nil || got.res.Status != http.StatusGatewayTimeout || string(got.res.Body) != "ended at its time" {
		t.Errorf("Do = %+v, %v; want the edge's answer", got.res, got.err)
	}
}

// An action nobody answers in time ends with ErrNoAnswer, and an answer
// that comes after it — or after the asker left — goes nowhere.
func TestAnActionThatIsNotAnswered(t *testing.T) {
	h, srv, _ := actionHub(t)
	ask(t, srv, k1mToken, 0)

	done := make(chan error, 1)
	asked := time.Now()
	go func() {
		_, err := h.Do(context.Background(), Action{Method: "GET", Path: "/api/v1/slow", TimeoutSeconds: 1})
		done <- err
	}()
	var a Action
	waitFor(t, "the action to be handed out", func() bool {
		_, actions := ask(t, srv, k1mToken, 0)
		if len(actions) == 1 {
			a = actions[0]
		}
		return a.ID != ""
	})
	if a.TimeoutSeconds != 1 {
		t.Errorf("the edge was told it has %d s, want 1", a.TimeoutSeconds)
	}
	if err := <-done; !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("Do = %v, want ErrNoAnswer", err)
	}
	// Central waited the action's time and the way back of its answer.
	if waited := time.Since(asked); waited < time.Second+actionWayBack || waited > time.Second+actionWayBack+2*time.Second {
		t.Errorf("central gave up after %v, want the action's second and %v for the way back", waited.Round(100*time.Millisecond), actionWayBack)
	}
	if code := answerAction(t, srv, k1mToken, ActionResult{ID: a.ID, Status: 200}); code != http.StatusNotFound {
		t.Errorf("an answer after the asker gave up was taken with %d, want 404", code)
	}

	// The asker leaves before the edge takes the action: it is not handed out.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_, err := h.Do(ctx, Action{Method: "GET", Path: "/api/v1/left"})
		done <- err
	}()
	waitFor(t, "the action to wait", func() bool {
		h.actions.mu.Lock()
		defer h.actions.mu.Unlock()
		return len(h.actions.waiting["k1m"]) == 1
	})
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Do after the asker left = %v", err)
	}
	if status, actions := ask(t, srv, k1mToken, 0); status != http.StatusNoContent || len(actions) != 0 {
		t.Errorf("an action whose asker left was handed out: %d, %+v", status, actions)
	}
}

// Only the edge's token asks and answers; several edges are handed nothing;
// the methods are the endpoints' own; and the queue is bounded.
func TestActionEndpointsRefuse(t *testing.T) {
	h, srv, _ := actionHub(t)
	if status, _ := ask(t, srv, "", 0); status != http.StatusUnauthorized {
		t.Errorf("a question without a token = %d, want 401", status)
	}
	if status, _ := ask(t, srv, "not-the-token", 0); status != http.StatusUnauthorized {
		t.Errorf("a question with another token = %d, want 401", status)
	}
	if code := answerAction(t, srv, "", ActionResult{ID: "x", Status: 200}); code != http.StatusUnauthorized {
		t.Errorf("an answer without a token = %d, want 401", code)
	}
	// A question that was refused is no sign that an edge takes actions.
	if _, takes, _ := h.ActionEdge(); takes {
		t.Error("a refused question made the edge take actions")
	}

	for _, c := range []struct {
		method, path string
	}{{http.MethodPost, ActionsPath}, {http.MethodGet, ActionResultPath}} {
		req, _ := http.NewRequest(c.method, srv.URL+c.path, nil)
		req.Header.Set("Authorization", "Bearer "+k1mToken)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405", c.method, c.path, res.StatusCode)
		}
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+ActionResultPath, strings.NewReader("not json"))
	req.Header.Set("Authorization", "Bearer "+k1mToken)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("an answer that is none = %d, want 400", res.StatusCode)
	}
	if code := answerAction(t, srv, k1mToken, ActionResult{ID: "never-handed-out", Status: 200}); code != http.StatusNotFound {
		t.Errorf("an answer to an action that was never handed out = %d, want 404", code)
	}

	// The edge asks; then more actions wait than the queue holds.
	ask(t, srv, k1mToken, 0)
	if _, err := h.Do(context.Background(), Action{Method: "POST", Path: "/api/v1/x", Body: make([]byte, MaxActionBody+1)}); !errors.Is(err, ErrActionTooLarge) {
		t.Errorf("an action with a body above the bound = %v, want ErrActionTooLarge", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for range actionsWaiting {
		go func() { _, _ = h.Do(ctx, Action{Method: "GET", Path: "/api/v1/x"}) }()
	}
	waitFor(t, "the queue to fill", func() bool {
		h.actions.mu.Lock()
		defer h.actions.mu.Unlock()
		return len(h.actions.waiting["k1m"]) == actionsWaiting
	})
	if _, err := h.Do(context.Background(), Action{Method: "GET", Path: "/api/v1/x"}); !errors.Is(err, ErrActionsBusy) {
		t.Errorf("one action more than the queue holds = %v, want ErrActionsBusy", err)
	}
	// One question hands out at most actionsPerPoll of them.
	if _, actions := ask(t, srv, k1mToken, 0); len(actions) != actionsPerPoll {
		t.Errorf("one question was handed %d actions, want %d", len(actions), actionsPerPoll)
	}

	// With more than one edge central cannot say whose devices are whose.
	two := NewOn(nil, map[string]string{"k1m": k1mToken, "site2": "site2-token-0123456789abcdef0123456789"}, time.Now)
	srv2 := httptest.NewServer(two)
	defer srv2.Close()
	if status, _ := ask(t, srv2, k1mToken, 0); status != http.StatusConflict {
		t.Errorf("a question to a central with two edges = %d, want 409", status)
	}
	if edge, takes, _ := two.ActionEdge(); edge != "" || takes {
		t.Errorf("a central with two edges names %q as its action edge", edge)
	}
	if _, err := two.Do(context.Background(), Action{Method: "GET", Path: "/api/v1/x"}); !errors.Is(err, ErrNoActionEdge) {
		t.Errorf("Do on a central with two edges = %v", err)
	}
}

// An answer is taken only from the edge the action was handed to.
func TestAnAnswerFromAnotherEdgeIsNotTaken(t *testing.T) {
	h := NewOn(nil, map[string]string{"k1m": k1mToken, "site2": "site2-token-0123456789abcdef0123456789"}, time.Now)
	srv := httptest.NewServer(h)
	defer srv.Close()
	p := &pendingAction{action: Action{ID: "a1"}, edge: "k1m", done: make(chan ActionResult, 1)}
	h.actions.mu.Lock()
	h.actions.init()
	h.actions.taken["a1"] = p
	h.actions.mu.Unlock()
	if code := answerAction(t, srv, "site2-token-0123456789abcdef0123456789", ActionResult{ID: "a1", Status: 200}); code != http.StatusNotFound {
		t.Errorf("another edge's answer was taken with %d, want 404", code)
	}
	select {
	case res := <-p.done:
		t.Errorf("another edge's answer reached the asker: %+v", res)
	default:
	}
	if code := answerAction(t, srv, k1mToken, ActionResult{ID: "a1", Status: 204}); code != http.StatusNoContent {
		t.Errorf("the edge's own answer was taken with %d, want 204", code)
	}
	if res := <-p.done; res.Status != 204 {
		t.Errorf("the asker got %+v", res)
	}
}

// The edge's paths are the handler's; everything else is the browsers'.
func TestBeforeServesTheActionPaths(t *testing.T) {
	_, srv, _ := actionHub(t)
	for path, want := range map[string]int{ActionsPath: http.StatusUnauthorized, ActionResultPath: http.StatusMethodNotAllowed,
		"/api/v1/devices": http.StatusTeapot, ActionsPath + "/other": http.StatusTeapot} {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("GET %s = %d, want %d", path, res.StatusCode, want)
		}
	}
}

// A held question does not keep a stopping central waiting: Stop ends it at
// once, and later ones are not held either — the edge asks again and finds
// whatever starts next.
func TestStopEndsTheHeldQuestions(t *testing.T) {
	h, srv, _ := actionHub(t)
	held := make(chan int, 1)
	go func() {
		status, _, _ := askE(srv, k1mToken, 20)
		held <- status
	}()
	waitFor(t, "the edge's question to be held", func() bool { _, takes, connected := h.ActionEdge(); return takes && connected })
	began := time.Now()
	h.Stop()
	select {
	case status := <-held:
		if status != http.StatusServiceUnavailable {
			t.Errorf("the held question ended with %d, want 503", status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop left the question held")
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("the held question ended %v after Stop", took)
	}
	began = time.Now()
	if status, _ := ask(t, srv, k1mToken, 20); status != http.StatusServiceUnavailable {
		t.Errorf("a question after Stop = %d, want 503", status)
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("a question after Stop was held for %v", took)
	}
	h.Stop() // twice is once
}
