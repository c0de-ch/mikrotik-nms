package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mikrotik-nms/backend/internal/auth"
	"github.com/mikrotik-nms/backend/internal/edgehub"
)

// Device actions across the edge link. A request that only the instance
// that reads the devices can answer — a ping now, a traceroute, a speed
// test, a device's addresses — is answered there, whichever instance the
// browser asked:
//
//   - a route registered with Server.onEdge is such an action;
//   - on a central whose edge runs its device actions (the edge takes its
//     configuration from it and asks for work: edgehub's ActionEdge), the
//     onEdge middleware hands the request to the edge and gives the browser
//     the edge's answer, instead of running the handler here, where polling
//     is off;
//   - on the edge, ServeRelayed runs such a request through this same
//     router — every middleware and the handler, as for a browser's — with
//     the user central vouches for in place of a token.
//
// Everywhere else — an instance that reads its own devices, a central whose
// edge decides for itself — onEdge does nothing and the handler runs here.

// Codes of the answers a central gives for an action its edge could not
// answer.
const (
	// CodeEdgeAway: the edge that reads the devices is not connected.
	CodeEdgeAway = "edge_away"
	// CodeEdgeTimeout: it did not answer in time.
	CodeEdgeTimeout = "edge_timeout"
	// CodeNotRelayed: an edge's refusal of a relayed request that is no
	// device action.
	CodeNotRelayed = "not_relayed"
)

// EdgeActions is central's side of the relay (edgehub.Handler).
type EdgeActions interface {
	ActionEdge() (edge string, takes, connected bool)
	Do(ctx context.Context, a edgehub.Action) (edgehub.ActionResult, error)
}

// WithEdgeActions has the device actions of this instance run on the edge
// that takes them (see above). Wired on a central only.
func WithEdgeActions(actions EdgeActions) Option {
	return func(s *Server) { s.edgeActions = actions }
}

// WithRelayedEntry hands the caller the entry an edge runs central's device
// actions through (Server.ServeRelayed), once the router is built.
func WithRelayedEntry(take func(run func(ctx context.Context, a edgehub.Action) edgehub.ActionResult)) Option {
	return func(s *Server) { s.relayedEntry = take }
}

// relayedUserKey carries the user of a relayed request. Only ServeRelayed
// sets it, in process: nothing a client sends can.
type relayedUserKey struct{}

// requireAuth is the authenticated routes' gate: the token of a browser's
// request (auth.RequireAuth), or — for a request ServeRelayed built — the
// user central vouches for.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	browser := auth.RequireAuth(s.cfg.JWTSecret, s.userSession)(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, ok := r.Context().Value(relayedUserKey{}).(*auth.ContextUser); ok && u != nil {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.UserContextKey, u)))
			return
		}
		browser.ServeHTTP(w, r)
	})
}

// action registers a device action: a route that, on a central whose edge
// runs its actions, is answered by the edge (onEdge), and that an edge runs
// for its central (ServeRelayed). pattern is relative to /api/v1.
func (s *Server) action(r chi.Router, method, pattern string, h http.HandlerFunc) {
	s.actionWithin(r, method, pattern, 0, h)
}

// actionWithin registers a device action that may take longer than a
// request is given otherwise — a network scan: within is the time it may
// take wherever it runs. Here the answer is given that long (the server's
// write timeout would cut it off); across the link central waits that long
// for the edge, and the edge runs it no longer.
func (s *Server) actionWithin(r chi.Router, method, pattern string, within time.Duration, h http.HandlerFunc) {
	if s.actions == nil {
		s.actions = map[string]bool{}
	}
	s.actions[method+" "+apiPrefix+pattern] = true
	r.With(s.onEdge(within)).Method(method, pattern, h)
}

// relayedOnly registers a device action that only central asks for, from
// its own handlers (askEdge) — the check of an address move, the login test
// of a new device: an edge runs it for its central (ServeRelayed), and a
// browser's request for it is answered 404 on every instance and handed to
// no edge. Through the relay (action) a browser on central could otherwise
// have the edge run it: such a route trusts central to have done what its
// own handler does before asking — a fresh password, a pending proposal,
// the audit entry. pattern is relative to /api/v1.
//
// storedLogin marks one that logs in with a device's stored login — the
// check of a move: an edge runs it only for central's own question
// (edgehub.Action.Own), so that a central of a release that relayed a
// browser's request for it is refused, not obeyed. The login test needs no
// mark: it logs in only with what was typed for it, and an edge runs it for
// any central — also one rolled back to a release without the mark, which
// could otherwise add no device anywhere.
func (s *Server) relayedOnly(r chi.Router, method, pattern string, storedLogin bool, h http.HandlerFunc) {
	if s.actions == nil {
		s.actions = map[string]bool{}
	}
	if s.onlyRelayed == nil {
		s.onlyRelayed = map[string]bool{}
	}
	if s.ownOnly == nil {
		s.ownOnly = map[string]bool{}
	}
	route := method + " " + apiPrefix + pattern
	s.actions[route], s.onlyRelayed[route] = true, true
	if storedLogin {
		s.ownOnly[route] = true
	}
	r.With(refuseUnrelayed).Method(method, pattern, h)
}

// refuseUnrelayed answers 404 to a request that ServeRelayed did not build:
// a browser's.
func refuseUnrelayed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(relayedUserKey{}) == nil {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Where a device action asked of this instance runs.
const (
	// ActionsHere: this instance reads the devices itself.
	ActionsHere = "here"
	// ActionsOnEdge: on the edge that takes its configuration from here.
	ActionsOnEdge = "edge"
	// ActionsNone: nowhere — polling is off and no edge takes actions.
	ActionsNone = "none"
)

// deviceActions says where a device action asked of this instance runs,
// and on which edge when it is one's.
func (s *Server) deviceActions() (where, edge string, connected bool) {
	if s.pollersMode() == "local" {
		return ActionsHere, "", true
	}
	if s.edgeActions != nil {
		if edge, takes, connected := s.edgeActions.ActionEdge(); takes {
			return ActionsOnEdge, edge, connected
		}
	}
	return ActionsNone, "", false
}

// apiPrefix is where the browsers' API is mounted.
const apiPrefix = "/api/v1"

// onEdge hands a device action to the edge that runs them for this
// instance, and answers with what the edge answered. It does nothing — the
// handler runs here — where this instance reads its devices itself, where
// no edge takes actions from it, and for a request that was relayed here.
// within is the time an action that says so may take (0: a request's usual
// time), wherever it runs.
func (s *Server) onEdge(within time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		here := func(w http.ResponseWriter, r *http.Request) {
			if within > 0 {
				answersWithin(w, within)
			}
			next.ServeHTTP(w, r)
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if s.edgeActions == nil || s.pollersMode() == "local" || r.Context().Value(relayedUserKey{}) != nil {
				here(w, r)
				return
			}
			edge, takes, connected := s.edgeActions.ActionEdge()
			if !takes {
				here(w, r)
				return
			}
			// The path is handed over decoded: one whose escapes decode to a
			// "?" or "#" is no device action's (their parameters are ids),
			// and an edge of a release before this one would cut it there
			// and route the rest to another route.
			if strings.ContainsAny(r.URL.Path, "?#") {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			if !connected {
				s.writeEdgeFailure(w, r, edge, edgehub.ErrEdgeAway)
				return
			}
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, edgehub.MaxActionBody))
			if err != nil {
				writeError(w, http.StatusRequestEntityTooLarge, "the request is too large to hand to the edge")
				return
			}
			waitsForEdge(w, within)
			res, err := s.relayToEdge(r, within, body)
			if errors.Is(err, edgehub.ErrNoActionEdge) {
				// It stopped taking actions between the look and the hand-over.
				here(w, r)
				return
			}
			if s.writeEdgeFailure(w, r, edge, err) {
				return
			}
			writeEdgeAnswer(w, res)
		})
	}
}

// answersWithin gives a request's answer the time its handler may take:
// longer than the server gives one otherwise.
func answersWithin(w http.ResponseWriter, within time.Duration) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(within + 10*time.Second))
}

// waitsForEdge gives a browser's request the time the edge's answer may
// take — within, or what an action is given when it names none: longer than
// a request is given here otherwise.
func waitsForEdge(w http.ResponseWriter, within time.Duration) {
	answersWithin(w, max(within, edgehub.ActionAnswerTime))
}

// askEdge asks the edge that runs this instance's device actions a question
// of this instance's own — one of its handlers needs the answer: the check
// of an address move, the login test of a new device, how the client refresh
// stands — in the name of r's user, and returns the edge's answer. within is
// how long the action may take (0: what an action is given,
// edgehub.ActionAnswerTime).
func (s *Server) askEdge(r *http.Request, method, path, query, contentType string, body []byte, within time.Duration) (edgehub.ActionResult, error) {
	return s.handEdge(r, method, path, query, contentType, body, within, true)
}

// relayToEdge hands the edge a browser's request for a device action
// (onEdge), as the browser sent it.
func (s *Server) relayToEdge(r *http.Request, within time.Duration, body []byte) (edgehub.ActionResult, error) {
	return s.handEdge(r, r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Content-Type"), body, within, false)
}

// handEdge hands the edge an action in the name of r's user; own says
// whether it is this instance's own question (edgehub.Action.Own).
func (s *Server) handEdge(r *http.Request, method, path, query, contentType string, body []byte, within time.Duration, own bool) (edgehub.ActionResult, error) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		return edgehub.ActionResult{}, errNoUser
	}
	return s.edgeActions.Do(r.Context(), edgehub.Action{
		Method: method, Path: path, Query: query, ContentType: contentType, Body: body,
		User: user.Username, Role: user.Role, AuthTime: user.AuthTime,
		TimeoutSeconds: int(within / time.Second), Own: own,
	})
}

// errNoUser: an action is handed over in somebody's name.
var errNoUser = errors.New("no user")

// writeEdgeFailure answers the browser for an action the edge did not
// answer: away, too slow, too many waiting. It reports whether it wrote
// (false: err is nil, and the edge's answer is to be passed on).
func (s *Server) writeEdgeFailure(w http.ResponseWriter, r *http.Request, edge string, err error) bool {
	away := "edge " + edge + ", which reads the devices, is not connected to this instance: try again once it is"
	switch {
	case err == nil:
		return false
	case errors.Is(err, errNoUser):
		writeError(w, http.StatusUnauthorized, "unauthorized")
	case errors.Is(err, edgehub.ErrEdgeAway), errors.Is(err, edgehub.ErrNoActionEdge):
		w.Header().Set("Retry-After", "15")
		writeErrorCode(w, http.StatusServiceUnavailable, CodeEdgeAway, away)
	case errors.Is(err, edgehub.ErrNoAnswer):
		writeErrorCode(w, http.StatusGatewayTimeout, CodeEdgeTimeout,
			"edge "+edge+", which reads the devices, did not answer in time: it may still finish what was asked")
	case errors.Is(err, edgehub.ErrActionsBusy):
		w.Header().Set("Retry-After", "5")
		writeErrorCode(w, http.StatusServiceUnavailable, CodeEdgeAway, "too many device actions are waiting for edge "+edge)
	case errors.Is(err, edgehub.ErrActionTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "the request is too large to hand to the edge")
	default:
		// The browser went away, or the action could not be handed over.
		if r.Context().Err() == nil {
			writeError(w, http.StatusInternalServerError, "the action could not be handed to edge "+edge)
		}
	}
	return true
}

// writeEdgeAnswer gives the browser the edge's answer to an action.
func writeEdgeAnswer(w http.ResponseWriter, res edgehub.ActionResult) {
	if res.ContentType != "" {
		w.Header().Set("Content-Type", res.ContentType)
	}
	if res.RetryAfter != "" {
		w.Header().Set("Retry-After", res.RetryAfter)
	}
	status := res.Status
	if status < 100 || status > 599 {
		status = http.StatusBadGateway
	}
	w.WriteHeader(status)
	_, _ = w.Write(res.Body)
}

// maxRelayedAnswer bounds the answer of a relayed action that is kept.
const maxRelayedAnswer = 8 << 20

// ServeRelayed runs a device action central handed this edge: the request
// goes through this instance's own router as a browser's would — the role
// check, the pause and scheduler checks, the handler — with the user
// central names in place of a token. It runs only what is registered as a
// device action (Server.action), only on an instance that takes its
// configuration from central, and only for a role this API knows: anything
// else is answered with a refusal and not run.
func (s *Server) ServeRelayed(ctx context.Context, a edgehub.Action) edgehub.ActionResult {
	refuse := func(status int, code, msg string) edgehub.ActionResult {
		return edgehub.ActionResult{ID: a.ID, Status: status, ContentType: "application/json",
			Body: []byte(`{"error":` + strconv.Quote(msg) + `,"code":` + strconv.Quote(code) + `}`)}
	}
	if s.cfg == nil || !s.cfg.ConfigFromCentral() || s.mux == nil {
		return refuse(http.StatusForbidden, CodeNotRelayed, "this instance decides for itself: it runs no actions for another")
	}
	if a.Role != "admin" && a.Role != "viewer" {
		return refuse(http.StatusForbidden, CodeNotRelayed, "the action names no role this instance knows")
	}
	rctx := chi.NewRouteContext()
	if !s.mux.Match(rctx, a.Method, a.Path) || !s.actions[a.Method+" "+rctx.RoutePattern()] {
		return refuse(http.StatusNotFound, CodeNotRelayed, "this instance runs no such action for central: "+a.Method+" "+a.Path)
	}
	// A route only central asks for that logs in with a stored login runs
	// only for central's own question — never for a browser's request a
	// central passed on (one of a release that did): it trusts central to
	// have checked what its own handler checks first.
	if s.ownOnly[a.Method+" "+rctx.RoutePattern()] && !a.Own {
		return refuse(http.StatusNotFound, CodeNotRelayed,
			"this instance runs "+a.Method+" "+a.Path+" only when central asks it itself, and this central did not say so: "+
				"it may run a release from before the mark, which is to be upgraded")
	}
	user := &auth.ContextUser{Username: a.User + " (via central)", Role: a.Role, AuthTime: a.AuthTime}
	// The request is routed from the top: a routing context the caller's
	// context may carry (another router's) is not this request's.
	ctx = context.WithValue(ctx, chi.RouteCtxKey, (*chi.Context)(nil))
	req, err := http.NewRequestWithContext(context.WithValue(ctx, relayedUserKey{}, user), a.Method, "/", bytes.NewReader(a.Body))
	if err != nil {
		return refuse(http.StatusBadRequest, CodeNotRelayed, "the action is no request")
	}
	// Its URL is built from its parts, not parsed: the path routed is the
	// path checked above, as it is. Parsed, a "?" or "#" in it — a browser's
	// %3F or %23, which central decodes — would end the path there and route
	// the request to another route than the device action it was checked as.
	req.URL = &url.URL{Path: a.Path, RawQuery: a.Query}
	if a.ContentType != "" {
		req.Header.Set("Content-Type", a.ContentType)
	}
	rec := &relayedAnswer{header: http.Header{}}
	s.mux.ServeHTTP(rec, req)
	if rec.status == 0 {
		rec.status = http.StatusOK
	}
	if rec.overflow {
		return refuse(http.StatusBadGateway, CodeNotRelayed, "the answer is too large to give central")
	}
	return edgehub.ActionResult{ID: a.ID, Status: rec.status, ContentType: rec.header.Get("Content-Type"),
		RetryAfter: rec.header.Get("Retry-After"), Body: rec.body.Bytes()}
}

// relayedAnswer keeps what a handler answers a relayed request with.
type relayedAnswer struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	overflow bool
}

func (a *relayedAnswer) Header() http.Header { return a.header }

func (a *relayedAnswer) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
}

func (a *relayedAnswer) Write(p []byte) (int, error) {
	if a.status == 0 {
		a.status = http.StatusOK
	}
	if a.body.Len()+len(p) > maxRelayedAnswer {
		a.overflow = true
		return len(p), nil
	}
	return a.body.Write(p)
}
