package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mikrotik-nms/backend/internal/auth"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgehub"
)

// The routes only central asks for — the edge's check of an address move and
// its login test of a new device — are reached through central's own
// handlers alone (askEdge). A browser's request for one is answered 404 on
// central and handed to no edge: relayed, it would have the edge log in with
// a device's stored login at an address the browser names, with no fresh
// password, no pending proposal and nothing in the audit log.
func TestABrowserCannotHaveCentralRelayARouteOnlyCentralAsksFor(t *testing.T) {
	m := newMoveLink(t)
	m.fake.Reply("/system/resource/print", map[string]string{"board-name": "cAP ax", "version": "7.16"})
	m.fake.Reply("/interface/print", map[string]string{"name": "ether1", "type": "ether", "mac-address": "04:F4:1C:00:00:56"})

	verify := `{"old_address":"192.0.2.56","new_address":"` + m.fake.Host + `","mac":""}`
	login := fmt.Sprintf(`{"address":%q,"api_port":%d,"username":"nms","password":"typed-Passw0rd"}`, m.fake.Host, m.fake.Port)
	for path, body := range map[string]string{
		"/api/v1/devices/d1/address-move/verify": verify,
		"/api/v1/devices/login-test":             login,
	} {
		if rec := m.center.do("admin", http.MethodPost, path, body); rec.Code != http.StatusNotFound {
			t.Errorf("an admin's request to central for POST %s = %d %s, want 404", path, rec.Code, rec.Body.String())
		}
	}
	if len(m.link.got) != 0 {
		t.Errorf("central handed the edge %d of a browser's requests for routes only central asks for: %+v", len(m.link.got), m.link.got)
	}
	if m.fake.Conns() != 0 {
		t.Errorf("the device at the address the browser named saw %d connections", m.fake.Conns())
	}

	// Central's own approval still has the edge check the move.
	if rec := m.center.do("admin", http.MethodPost, m.approve, ""); rec.Code != http.StatusOK {
		t.Fatalf("an approval on central = %d %s", rec.Code, rec.Body.String())
	}
	if len(m.link.got) != 1 || m.link.got[0].Path != "/api/v1/devices/d1/address-move/verify" || m.fake.Logins() != 1 {
		t.Errorf("the approval handed the edge %+v; the device saw %d logins, want the check's one", m.link.got, m.fake.Logins())
	}
}

// The routes only central asks for are these, each a device action an edge
// runs for its central, and each answers a browser 404 wherever it is asked:
// on central, on an edge, on an instance that reads its own devices.
func TestTheRoutesOnlyCentralAsksForAreThese(t *testing.T) {
	want := []string{
		"POST /api/v1/devices/login-test",
		"POST /api/v1/devices/{id}/address-move/verify",
	}
	// Of them, an edge runs only the move check only for central's own
	// question: it logs in with a device's stored login.
	wantOwnOnly := []string{"POST /api/v1/devices/{id}/address-move/verify"}
	edge := &fakeEdge{takes: true, connected: true}
	for name, cfg := range map[string]*config.Config{
		"central":                            central(),
		"an edge":                            followingEdge(),
		"an instance that reads its devices": {Pollers: config.PollersLocal},
	} {
		in := newRelayInstance(t, cfg, WithEdgeActions(edge))
		var got []string
		for route := range in.s.onlyRelayed {
			got = append(got, route)
		}
		sort.Strings(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: the routes only central asks for are\n  %s\nwant\n  %s", name, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}
		var ownOnly []string
		for route := range in.s.ownOnly {
			ownOnly = append(ownOnly, route)
		}
		if !slices.Equal(ownOnly, wantOwnOnly) {
			t.Errorf("%s: the routes an edge runs only for central's own question are %v, want %v", name, ownOnly, wantOwnOnly)
		}
		for _, route := range want {
			if !in.s.actions[route] {
				t.Errorf("%s: %s is no device action: no edge would run it for its central", name, route)
			}
			method, pattern, _ := strings.Cut(route, " ")
			path := strings.Replace(pattern, "{id}", "d1", 1)
			if rec := in.do("admin", method, path, `{"old_address":"192.0.2.56","new_address":"192.0.2.57"}`); rec.Code != http.StatusNotFound {
				t.Errorf("%s: a browser's %s %s = %d %s, want 404", name, method, path, rec.Code, rec.Body.String())
			}
		}
	}
	if len(edge.got) != 0 {
		t.Errorf("a browser's request was handed to the edge: %+v", edge.got)
	}
}

// relayedOnly's own guard, whatever its handler checks: a request that
// ServeRelayed did not build never reaches the handler, and is never handed
// to an edge — also where an edge takes this instance's actions.
func TestARouteOnlyCentralAsksForRunsOnlyWhatWasRelayed(t *testing.T) {
	edge := &fakeEdge{takes: true, connected: true}
	s := &Server{cfg: central(), edgeActions: edge}
	ran := 0
	r := chi.NewRouter()
	s.relayedOnly(r, http.MethodPost, "/only-central", false, func(w http.ResponseWriter, _ *http.Request) {
		ran++ // checks nothing itself
		w.WriteHeader(http.StatusNoContent)
	})
	browser := httptest.NewRecorder()
	r.ServeHTTP(browser, httptest.NewRequest(http.MethodPost, "/only-central", nil))
	if browser.Code != http.StatusNotFound || ran != 0 || len(edge.got) != 0 {
		t.Errorf("a browser's request = %d, handler ran %d times, handed to the edge %d times; want 404, 0, 0", browser.Code, ran, len(edge.got))
	}
	relayed := httptest.NewRecorder()
	ctx := context.WithValue(context.Background(), relayedUserKey{}, &auth.ContextUser{Username: "kim (via central)", Role: "admin"})
	r.ServeHTTP(relayed, httptest.NewRequest(http.MethodPost, "/only-central", nil).WithContext(ctx))
	if relayed.Code != http.StatusNoContent || ran != 1 || len(edge.got) != 0 {
		t.Errorf("a relayed request = %d, handler ran %d times, handed to the edge %d times; want 204, 1, 0", relayed.Code, ran, len(edge.got))
	}
	if !s.actions["POST /api/v1/only-central"] || !s.onlyRelayed["POST /api/v1/only-central"] {
		t.Errorf("the route is not registered as a device action only central asks for: actions %v, only relayed %v", s.actions, s.onlyRelayed)
	}
}

// What an edge runs for its central is the device action its check matched,
// whatever the path holds: a "?" or "#" in it — a browser's %3F or %23,
// which central decodes before it hands the path over — stays part of the
// path, instead of cutting it into a path and a query or fragment that
// would route the request to another route than the one checked: one that
// is no device action.
func TestAnEdgeRunsTheActionItMatchedWhateverThePathHolds(t *testing.T) {
	in := newRelayInstance(t, followingEdge())
	if err := queries.CreateDevice(in.s.db, &queries.Device{ID: "d1", Identity: "sw-planted", Address: "192.0.2.5",
		Username: "u", PasswordEnc: "p", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/devices/d1?/addresses", "/api/v1/devices/d1#/addresses"} {
		res := in.run(context.Background(), edgehub.Action{ID: "a", Method: http.MethodGet, Path: path, User: "kim", Role: "admin"})
		if strings.Contains(string(res.Body), "sw-planted") {
			t.Errorf("GET %s ran GET /devices/{id} for central, which is no device action: %d %s", path, res.Status, res.Body)
		}
	}
	// The action itself, asked as it should be, still runs: the device's
	// addresses (refused here only because the device is not connected).
	res := in.run(context.Background(), edgehub.Action{ID: "b", Method: http.MethodGet, Path: "/api/v1/devices/d1/addresses",
		Query: "x=1", User: "kim", Role: "admin"})
	if strings.Contains(string(res.Body), CodeNotRelayed) {
		t.Errorf("GET /devices/d1/addresses was refused as no device action: %d %s", res.Status, res.Body)
	}
}

// An edge checks a move — a login with a device's stored login — only when
// central asks it itself: an action without that mark, what a central of a
// release that relayed a browser's request for it would send, is refused and
// reaches no device. The login test, which logs in only with what was typed
// for it, runs for any central: one rolled back to a release without the
// mark can still add a device. Central marks its own questions, and only
// those: the check of a move it approves carries the mark, a browser's
// device action does not.
func TestAnEdgeChecksAMoveOnlyForCentralsOwnQuestion(t *testing.T) {
	installCipher(t, edgeKey)
	m := newMoveLink(t)
	m.fake.Reply("/system/resource/print", map[string]string{"board-name": "cAP ax", "version": "7.16"})
	m.fake.Reply("/interface/print", map[string]string{"name": "ether1", "type": "ether", "mac-address": "04:F4:1C:00:00:56"})

	// A browser's request, as an older central relays it.
	res := m.edge.run(context.Background(), edgehub.Action{Method: http.MethodPost, Path: "/api/v1/devices/d1/address-move/verify",
		ContentType: "application/json", Body: []byte(`{"old_address":"192.0.2.56","new_address":"` + m.fake.Host + `","mac":""}`),
		User: "admin", Role: "admin"})
	if res.Status != http.StatusNotFound || !strings.Contains(string(res.Body), CodeNotRelayed) || m.fake.Conns() != 0 {
		t.Errorf("an unmarked check of a move = %d %s with %d connections, want 404 %s and none", res.Status, res.Body, m.fake.Conns(), CodeNotRelayed)
	}
	// An older central's own login test of a new device runs.
	res = m.edge.run(context.Background(), edgehub.Action{Method: http.MethodPost, Path: "/api/v1/devices/login-test",
		ContentType: "application/json", Body: []byte(fmt.Sprintf(`{"address":%q,"api_port":%d,"username":"nms","password":"typed-Passw0rd"}`, m.fake.Host, m.fake.Port)),
		User: "admin", Role: "admin"})
	if res.Status != http.StatusOK || m.fake.Logins() != 1 {
		t.Errorf("an unmarked login test = %d %s with %d logins, want it run", res.Status, res.Body, m.fake.Logins())
	}

	// Central's own approval is marked, and checked.
	if rec := m.center.do("admin", http.MethodPost, m.approve, ""); rec.Code != http.StatusOK {
		t.Fatalf("an approval on central = %d %s", rec.Code, rec.Body.String())
	}
	if len(m.link.got) != 1 || !m.link.got[0].Own || m.fake.Logins() != 2 {
		t.Errorf("the approval handed the edge %+v; the device saw %d logins in all, want the login test's and the check's", m.link.got, m.fake.Logins())
	}
	// A browser's device action is not.
	m.link.got = nil
	_ = m.center.do("admin", http.MethodGet, "/api/v1/devices/d1/addresses", "")
	if len(m.link.got) != 1 || m.link.got[0].Own {
		t.Errorf("a browser's device action was handed over as %+v, want it unmarked", m.link.got)
	}
}

// A path whose escapes decode to a "?" or "#" is no device action's, and
// central does not hand it to an edge: one of a release before the URL
// change cuts it there and routes the rest to another route — the login
// test, say.
func TestCentralRelaysNoPathThatDecodesToAQueryOrFragment(t *testing.T) {
	edge := &fakeEdge{takes: true, connected: true, result: edgehub.ActionResult{Status: http.StatusOK, Body: []byte("{}")}}
	in := newRelayInstance(t, central(), WithEdgeActions(edge))
	for _, path := range []string{
		"/api/v1/devices/login-test%3F/hygiene/audit",
		"/api/v1/devices/login-test%23/hygiene/audit",
		"/api/v1/devices/d1%3F/addresses",
	} {
		method := http.MethodPost
		if strings.HasSuffix(path, "/addresses") {
			method = http.MethodGet
		}
		if rec := in.do("admin", method, path, `{"address":"192.0.2.9","username":"u","password":"p"}`); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d %s, want 404", method, path, rec.Code, rec.Body.String())
		}
	}
	if len(edge.got) != 0 {
		t.Errorf("central handed the edge %+v", edge.got)
	}
	// An ordinary device action is still handed over.
	if rec := in.do("admin", http.MethodGet, "/api/v1/devices/d1/addresses", ""); rec.Code != http.StatusOK || len(edge.got) != 1 {
		t.Errorf("an ordinary device action = %d with %d handed over, want the edge's 200", rec.Code, len(edge.got))
	}
}

// A device whose id an escape would change — an import can bring one — is
// approved across the link as any other: central hands the edge the id as it
// is, and the edge routes the path literally.
func TestAMoveOfADeviceWithAnOddIdIsCheckedByItsEdge(t *testing.T) {
	for _, id := range []string{"d 1", "dé1", "d+1"} {
		m := newMoveLinkFor(t, id)
		m.fake.Reply("/system/resource/print", map[string]string{"board-name": "cAP ax", "version": "7.16"})
		m.fake.Reply("/interface/print", map[string]string{"name": "ether1", "type": "ether", "mac-address": "04:F4:1C:00:00:56"})
		rec := m.center.do("admin", http.MethodPost, m.approve, "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"approved"`) || m.fake.Logins() != 1 {
			t.Errorf("device %q: approval = %d %s with %d logins at the new address, want approved after one", id, rec.Code, rec.Body.String(), m.fake.Logins())
		}
	}
}
