package edgehub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Device actions: what a browser asks of central that only the instance
// that reads the devices can do — a ping now, a traceroute, a speed test,
// a device's addresses. Central hands such a request to its edge, which
// runs it through its own API, and gives the browser the edge's answer.
//
// The edge dials out for this as for everything else: it asks for work and
// central holds the question open (a long poll), so an action starts as
// soon as it is asked for.
//
//	GET /api/edge/v1/actions?wait=25
//	Authorization: Bearer <the edge's token>
//
//	200 {"actions":[{"id":"…","method":"POST","path":"/api/v1/…","body":"<base64>",
//	     "user":"…","role":"admin","timeout_s":20}, …]}
//	204                                nothing was asked within wait seconds
//	409 {"error":"…"}                  several edges: central cannot say whose devices are whose
//
//	POST /api/edge/v1/actions/result
//	{"id":"…","status":200,"content_type":"application/json","body":"<base64>"}
//
//	204                                the answer is on its way to the browser
//	404                                nobody waits for it (any more)
//
// An edge asks only when it takes its configuration from central
// (MIKROTIK_NMS_EDGE_CONFIG=central there): whoever decides which devices
// an edge reads may also have it act on them, and nobody else. So an edge
// that has asked is the sign that central runs its device actions there.
// Nothing is stored: an action whose central restarts, or whose edge is
// away, fails, and the browser's user asks again.
//
// One edge only, as for the configuration: until devices are assigned to
// edges central cannot say which edge is to act on a device.

const (
	// ActionsPath is where an edge asks for the actions it is to run.
	ActionsPath = "/api/edge/v1/actions"
	// ActionResultPath is where it posts an action's answer.
	ActionResultPath = "/api/edge/v1/actions/result"
)

// Action is one request central hands its edge: a request of the browsers'
// API, with who asked for it as central knows them.
type Action struct {
	ID          string `json:"id"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	Query       string `json:"query,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Body        []byte `json:"body,omitempty"`
	// User and Role are the logged-in user's on central, which has checked
	// them; AuthTime is when they last typed their password (zero: unknown).
	User     string    `json:"user"`
	Role     string    `json:"role"`
	AuthTime time.Time `json:"auth_time,omitzero"`
	// TimeoutSeconds is how long central waits for the answer.
	TimeoutSeconds int `json:"timeout_s"`
	// Own is set when central asks this itself, from one of its own
	// handlers (the check of an address move it approves, the login test of
	// a device it adds, how the client refresh stands), not on behalf of a
	// browser's request. An edge runs the check of a move — a login with a
	// device's stored login — only when it is set (api: relayedOnly with
	// storedLogin), so a central of a release that relayed a browser's
	// request for it is refused, not obeyed. Absent from an older central's
	// actions.
	Own bool `json:"own,omitempty"`
}

// ActionResult is the edge's answer to an action: its API's answer.
type ActionResult struct {
	ID          string `json:"id"`
	Status      int    `json:"status"`
	ContentType string `json:"content_type,omitempty"`
	RetryAfter  string `json:"retry_after,omitempty"`
	Body        []byte `json:"body,omitempty"`
}

// Limits and times of the actions.
const (
	// actionWaitMax is the longest an edge's question is held open.
	actionWaitMax = 25 * time.Second
	// actionAwayAfter: an edge that has not asked for this long — a held
	// question, the reconnect after it and a failed try — is away.
	actionAwayAfter = 45 * time.Second
	// ActionAnswerTime is how long central waits for an action's answer
	// unless the action says otherwise: what a browser's request to the
	// edge's own API is given, and a little for the way.
	ActionAnswerTime = 20 * time.Second
	// actionWayBack is how much longer than an action's time central waits
	// for its answer. The edge ends an action at its time and answers then:
	// without the margin that answer and central's giving up fall on the
	// same instant, and which of the two the browser got was chance.
	actionWayBack = 3 * time.Second
	// MaxActionBody bounds an action's body, maxActionResult its answer.
	MaxActionBody   = 1 << 20
	maxActionResult = 8 << 20
	// actionsPerPoll bounds how many actions one answer hands out, and
	// actionsWaiting how many may wait for an edge to take them.
	actionsPerPoll = 16
	actionsWaiting = 64
)

var (
	// ErrNoActionEdge: no edge runs device actions for this instance — none
	// has asked for any since the start, or more than one is configured.
	ErrNoActionEdge = errors.New("no edge runs device actions for this instance")
	// ErrEdgeAway: the edge that runs them has stopped asking.
	ErrEdgeAway = errors.New("the edge that reads the devices is not connected")
	// ErrNoAnswer: the edge did not answer the action in time.
	ErrNoAnswer = errors.New("the edge that reads the devices did not answer in time")
	// ErrActionsBusy: too many actions wait for the edge already.
	ErrActionsBusy = errors.New("too many device actions are waiting for the edge")
	// ErrActionTooLarge: the action's body is above MaxActionBody.
	ErrActionTooLarge = errors.New("the action's body is too large to hand to the edge")
)

// pendingAction is an action central waits for the answer of.
type pendingAction struct {
	action Action
	edge   string
	done   chan ActionResult // buffered: the answer never blocks its sender
}

// actionDesk is where actions wait for the edge and answers for their
// askers. In memory: see above.
type actionDesk struct {
	mu sync.Mutex
	// asked is when each edge last asked for actions — its question came
	// in, or one that was held ended.
	asked map[string]time.Time
	// holding counts the questions of each edge that are held open now.
	holding map[string]int
	waiting map[string][]*pendingAction // not yet handed to the edge
	taken   map[string]*pendingAction   // handed out, by action id
	// wake tells an edge's held questions that an action waits.
	wake map[string]chan struct{}
	// stopped is closed when this instance stops (Handler.Stop): no
	// question is held any longer.
	stopped chan struct{}
	stop    sync.Once
}

func (d *actionDesk) init() {
	if d.asked == nil {
		d.asked = map[string]time.Time{}
		d.holding = map[string]int{}
		d.waiting = map[string][]*pendingAction{}
		d.taken = map[string]*pendingAction{}
		d.wake = map[string]chan struct{}{}
		d.stopped = make(chan struct{})
	}
}

// Stop ends every held question of an edge at once, and holds none from now
// on: this instance is shutting down, and a question held open would keep
// its server from finishing until the question's time is up. The edge asks
// again, and finds whatever starts next.
func (h *Handler) Stop() {
	d := &h.actions
	d.mu.Lock()
	d.init()
	d.mu.Unlock()
	d.stop.Do(func() { close(d.stopped) })
}

// wakeOf is edge's wake channel (d.mu held).
func (d *actionDesk) wakeOf(edge string) chan struct{} {
	ch, ok := d.wake[edge]
	if !ok {
		ch = make(chan struct{}, 1)
		d.wake[edge] = ch
	}
	return ch
}

// ActionEdge names the edge that runs device actions for this instance.
// takes is false while none does: more than one edge is configured, or the
// one edge has not asked for actions since the start (it decides its own
// configuration, or is an older release). connected says whether it is
// asking now.
func (h *Handler) ActionEdge() (edge string, takes, connected bool) {
	if len(h.tokens) != 1 {
		return "", false, false
	}
	for id := range h.tokens {
		edge = id
	}
	d := &h.actions
	d.mu.Lock()
	defer d.mu.Unlock()
	d.init()
	at, ok := d.asked[edge]
	if !ok {
		return edge, false, false
	}
	return edge, true, d.holding[edge] > 0 || h.now().Sub(at) <= actionAwayAfter
}

// Do hands the action to the edge and waits for its answer: until ctx is
// done, or for the action's TimeoutSeconds (ActionAnswerTime when 0).
func (h *Handler) Do(ctx context.Context, a Action) (ActionResult, error) {
	edge, takes, connected := h.ActionEdge()
	switch {
	case !takes:
		return ActionResult{}, ErrNoActionEdge
	case !connected:
		return ActionResult{}, ErrEdgeAway
	}
	if len(a.Body) > MaxActionBody {
		return ActionResult{}, ErrActionTooLarge
	}
	id, err := newActionID()
	if err != nil {
		return ActionResult{}, err
	}
	a.ID = id
	wait := ActionAnswerTime
	if a.TimeoutSeconds > 0 {
		wait = time.Duration(a.TimeoutSeconds) * time.Second
	}
	a.TimeoutSeconds = int(wait / time.Second)
	p := &pendingAction{action: a, edge: edge, done: make(chan ActionResult, 1)}

	d := &h.actions
	d.mu.Lock()
	if len(d.waiting[edge]) >= actionsWaiting {
		d.mu.Unlock()
		return ActionResult{}, ErrActionsBusy
	}
	d.waiting[edge] = append(d.waiting[edge], p)
	wake := d.wakeOf(edge)
	d.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default: // a wake-up is pending already
	}

	// The edge is told wait; its answer may take the way back on top.
	timer := time.NewTimer(wait + actionWayBack)
	defer timer.Stop()
	select {
	case res := <-p.done:
		return res, nil
	case <-ctx.Done():
		h.forgetAction(p)
		return ActionResult{}, ctx.Err()
	case <-timer.C:
		h.forgetAction(p)
		return ActionResult{}, ErrNoAnswer
	}
}

// forgetAction drops an action nobody waits for any more: an answer that
// still comes is told so.
func (h *Handler) forgetAction(p *pendingAction) {
	d := &h.actions
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.taken, p.action.ID)
	q := d.waiting[p.edge]
	for i, other := range q {
		if other == p {
			d.waiting[p.edge] = append(q[:i:i], q[i+1:]...)
			break
		}
	}
}

func newActionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// takeActions hands out what waits for edge, at most actionsPerPoll.
func (d *actionDesk) takeActions(edge string) []Action {
	q := d.waiting[edge]
	n := min(len(q), actionsPerPoll)
	if n == 0 {
		return nil
	}
	out := make([]Action, 0, n)
	for _, p := range q[:n] {
		d.taken[p.action.ID] = p
		out = append(out, p.action)
	}
	d.waiting[edge] = append([]*pendingAction(nil), q[n:]...)
	return out
}

// actionsAsked serves an edge's question for work.
func (h *Handler) actionsAsked(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		answer(w, http.StatusMethodNotAllowed, Answer{Error: "actions are asked for"})
		return
	}
	edge := h.edgeOf(r)
	if edge == "" {
		answer(w, http.StatusUnauthorized, Answer{Error: "no edge has this token"})
		return
	}
	if len(h.tokens) > 1 {
		answer(w, http.StatusConflict, Answer{Error: "central takes records from more than one edge and cannot say yet " +
			"which devices are which edge's: it hands its device actions to none"})
		return
	}
	wait := actionWaitMax
	if s, err := strconv.Atoi(r.URL.Query().Get("wait")); err == nil && s >= 0 && time.Duration(s)*time.Second < wait {
		wait = time.Duration(s) * time.Second
	}
	// The question is held longer than a browser's request is given.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(wait + 15*time.Second))
	_ = rc.SetWriteDeadline(time.Now().Add(wait + 15*time.Second))

	d := &h.actions
	d.mu.Lock()
	d.init()
	d.asked[edge] = h.now()
	d.holding[edge]++
	wake := d.wakeOf(edge)
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.holding[edge]--
		d.asked[edge] = h.now()
		d.mu.Unlock()
	}()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		d.mu.Lock()
		actions := d.takeActions(edge)
		more := len(d.waiting[edge]) > 0
		d.mu.Unlock()
		if more {
			// Another held question of this edge takes the rest.
			select {
			case wake <- struct{}{}:
			default:
			}
		}
		if len(actions) > 0 {
			w.Header().Set("Content-Type", "application/json")
			// It may carry what a user typed: nothing on the way keeps it.
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(struct {
				Actions []Action `json:"actions"`
			}{actions})
			return
		}
		select {
		case <-wake:
		case <-timer.C:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-d.stopped:
			answer(w, http.StatusServiceUnavailable, Answer{Error: "central is stopping: ask again"})
			return
		case <-r.Context().Done():
			return
		}
	}
}

// actionAnswered takes an edge's answer to an action and gives it to who
// waits for it.
func (h *Handler) actionAnswered(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		answer(w, http.StatusMethodNotAllowed, Answer{Error: "an action's answer is posted"})
		return
	}
	edge := h.edgeOf(r)
	if edge == "" {
		answer(w, http.StatusUnauthorized, Answer{Error: "no edge has this token"})
		return
	}
	// The body is the answer in base64, and a little around it.
	raw, err := io.ReadAll(io.LimitReader(http.MaxBytesReader(w, r.Body, 2*maxActionResult), 2*maxActionResult))
	if err != nil {
		answer(w, http.StatusRequestEntityTooLarge, Answer{Error: "the answer is too large"})
		return
	}
	var res ActionResult
	if err := json.Unmarshal(raw, &res); err != nil || res.ID == "" {
		answer(w, http.StatusBadRequest, Answer{Error: "the body is no answer to an action"})
		return
	}
	if len(res.Body) > maxActionResult {
		answer(w, http.StatusRequestEntityTooLarge, Answer{Error: "the answer is too large"})
		return
	}
	d := &h.actions
	d.mu.Lock()
	d.init()
	p, ok := d.taken[res.ID]
	// An action is answered by the edge it was handed to, once.
	if ok && p.edge == edge {
		delete(d.taken, res.ID)
	}
	d.mu.Unlock()
	if !ok || p.edge != edge {
		answer(w, http.StatusNotFound, Answer{Error: "nobody waits for this answer"})
		return
	}
	p.done <- res
	w.WriteHeader(http.StatusNoContent)
}
