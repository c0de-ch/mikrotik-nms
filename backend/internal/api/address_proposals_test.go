package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mikrotik-nms/backend/internal/auth"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgehub"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/routeros/routerostest"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// proposalFixture: a device polled at 192.0.2.56 on the fake endpoint's port
// and a pending proposal to move it to the fake endpoint's address, served by
// the proposal handlers behind an admin user.
type proposalFixture struct {
	t    *testing.T
	s    *Server
	h    http.Handler
	fake *routerostest.Device
	id   int64
}

func newProposalFixture(t *testing.T) *proposalFixture {
	t.Helper()
	db := newTestDB(t)
	fake := routerostest.NewDevice(t)
	if err := queries.CreateDevice(db, &queries.Device{
		ID: "d1", Identity: "ap1", Address: "192.0.2.56", APIPort: fake.Port,
		Username: "nms", PasswordEnc: "secret", Board: "cAP ax", ROSVersion: "7.16", Status: "offline",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := queries.UpsertAddressProposal(db, "d1", "192.0.2.56", fake.Host, "04:F4:1C:00:00:56", time.Now()); err != nil {
		t.Fatal(err)
	}
	ps, err := queries.ListAddressProposals(db, queries.ProposalPending, 0)
	if err != nil || len(ps) != 1 {
		t.Fatalf("seed proposal: %v %+v", err, ps)
	}
	hub := ws.NewHub()
	go hub.Run()
	s := &Server{db: db, pool: routeros.NewPool(), hub: hub, cfg: &config.Config{Pollers: config.PollersLocal}}
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			u := &auth.ContextUser{ID: "u-admin", Username: "admin", Role: "admin"}
			next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), auth.UserContextKey, u)))
		})
	})
	r.Get("/devices/address-proposals", s.handleListAddressProposals)
	r.Post("/devices/address-proposals/{id}/approve", s.handleApproveAddressProposal)
	r.Post("/devices/address-proposals/{id}/dismiss", s.handleDismissAddressProposal)
	return &proposalFixture{t: t, s: s, h: r, fake: fake, id: ps[0].ID}
}

func (f *proposalFixture) post(action string) (*httptest.ResponseRecorder, queries.AddressProposal) {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/devices/address-proposals/"+strconv.FormatInt(f.id, 10)+"/"+action, nil)
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	var p queries.AddressProposal
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	return rec, p
}

func (f *proposalFixture) address() string {
	f.t.Helper()
	d, err := queries.GetDevice(f.s.db, "d1")
	if err != nil {
		f.t.Fatal(err)
	}
	return d.Address
}

func (f *proposalFixture) auditActions() []string {
	f.t.Helper()
	es, err := queries.ListAuditLog(f.s.db, "d1", 10)
	if err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Action)
	}
	return out
}

// Approving logs in at the proposed address, verifies the device and
// re-points it; the proposal records who approved it and the audit log has it.
func TestApproveAddressProposal_VerifiesAndCommits(t *testing.T) {
	f := newProposalFixture(t)
	f.fake.Reply("/system/resource/print", map[string]string{"board-name": "cAP ax", "version": "7.16"})
	f.fake.Reply("/interface/print", map[string]string{"name": "ether1", "type": "ether", "mac-address": "04:F4:1C:00:00:56"})

	rec, p := f.post("approve")
	if rec.Code != http.StatusOK || p.Status != queries.ProposalApproved || p.DecidedBy != "admin" || p.DecidedAt == nil {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	if got := f.address(); got != f.fake.Host {
		t.Fatalf("address = %s, want %s", got, f.fake.Host)
	}
	if a := f.auditActions(); len(a) != 1 || a[0] != "address_move_approved" {
		t.Fatalf("audit = %v", a)
	}
	// Decided: a second click is a conflict, and no second login happens.
	conns := f.fake.Conns()
	if rec, _ := f.post("approve"); rec.Code != http.StatusConflict {
		t.Fatalf("second approve = %d, want 409", rec.Code)
	}
	if f.fake.Conns() != conns {
		t.Fatal("a decided proposal reached the device again")
	}
}

// A verification that fails (another board answers) is an answer, not an
// error: 200 with status failed, the address untouched.
func TestApproveAddressProposal_FailedVerification(t *testing.T) {
	f := newProposalFixture(t)
	f.fake.Reply("/system/resource/print", map[string]string{"board-name": "CRS326", "version": "7.16"})

	rec, p := f.post("approve")
	if rec.Code != http.StatusOK || p.Status != queries.ProposalFailed || p.Result == "" {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	if got := f.address(); got != "192.0.2.56" {
		t.Fatalf("address changed to %s on a failed verification", got)
	}
	if a := f.auditActions(); len(a) != 1 || a[0] != "address_move_refused" {
		t.Fatalf("audit = %v", a)
	}
}

// The device's address changed since the sighting: no login, the proposal
// is superseded.
func TestApproveAddressProposal_StaleAddress(t *testing.T) {
	f := newProposalFixture(t)
	if _, err := f.s.db.Exec(`UPDATE devices SET address = '192.0.2.99' WHERE id = 'd1'`); err != nil {
		t.Fatal(err)
	}
	rec, _ := f.post("approve")
	if rec.Code != http.StatusConflict {
		t.Fatalf("approve = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if f.fake.Conns() != 0 {
		t.Fatal("a stale proposal reached the device")
	}
	p, _ := queries.GetAddressProposal(f.s.db, f.id)
	if p.Status != queries.ProposalSuperseded {
		t.Fatalf("status = %s, want superseded", p.Status)
	}
}

// failProposalWrites makes every later change of a proposal fail, as a full
// disk would.
func (f *proposalFixture) failProposalWrites() {
	f.t.Helper()
	if _, err := f.s.db.Exec(`CREATE TRIGGER proposals_fail BEFORE UPDATE ON device_address_proposals
		BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`); err != nil {
		f.t.Fatal(err)
	}
}

// A committed move the proposal cannot record is not answered as done, nor
// undone: 500 naming the move, the device re-pointed, the audit log has it,
// and the proposal stays pending (the next topology pass supersedes it).
func TestApproveAddressProposal_OutcomeNotStored(t *testing.T) {
	f := newProposalFixture(t)
	f.fake.Reply("/system/resource/print", map[string]string{"board-name": "cAP ax", "version": "7.16"})
	f.fake.Reply("/interface/print", map[string]string{"name": "ether1", "type": "ether", "mac-address": "04:F4:1C:00:00:56"})
	f.failProposalWrites()

	rec, _ := f.post("approve")
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "the device was moved") {
		t.Fatalf("approve = %d %s, want 500 naming the move", rec.Code, rec.Body.String())
	}
	if got := f.address(); got != f.fake.Host {
		t.Fatalf("address = %s, want the committed %s", got, f.fake.Host)
	}
	if a := f.auditActions(); len(a) != 1 || a[0] != "address_move_approved" {
		t.Fatalf("audit = %v", a)
	}
	if p, _ := queries.GetAddressProposal(f.s.db, f.id); p.Status != queries.ProposalPending {
		t.Fatalf("status = %s, want pending", p.Status)
	}
}

// A stale proposal that cannot be superseded is a 500, not a 409 that says
// it was.
func TestApproveAddressProposal_SupersedeNotStored(t *testing.T) {
	f := newProposalFixture(t)
	if _, err := f.s.db.Exec(`UPDATE devices SET address = '192.0.2.99' WHERE id = 'd1'`); err != nil {
		t.Fatal(err)
	}
	f.failProposalWrites()
	rec, _ := f.post("approve")
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "proposal superseded") {
		t.Fatalf("approve = %d %s, want 500 that does not claim the supersede", rec.Code, rec.Body.String())
	}
	if f.fake.Conns() != 0 {
		t.Fatal("a stale proposal reached the device")
	}
}

// A paused device is not contacted; the proposal stays pending.
func TestApproveAddressProposal_PausedDevice(t *testing.T) {
	f := newProposalFixture(t)
	if err := queries.PauseDevicePolling(f.s.db, "d1", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	rec, _ := f.post("approve")
	if rec.Code != http.StatusConflict {
		t.Fatalf("approve = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if f.fake.Conns() != 0 {
		t.Fatal("a paused device was contacted")
	}
	p, _ := queries.GetAddressProposal(f.s.db, f.id)
	if p.Status != queries.ProposalPending {
		t.Fatalf("status = %s, want pending", p.Status)
	}
}

// Dismissing contacts nothing and closes the proposal; the list then has no
// pending rows, while ?status=all still shows it.
func TestDismissAddressProposal(t *testing.T) {
	f := newProposalFixture(t)
	rec, p := f.post("dismiss")
	if rec.Code != http.StatusOK || p.Status != queries.ProposalDismissed {
		t.Fatalf("dismiss = %d %s", rec.Code, rec.Body.String())
	}
	if f.fake.Conns() != 0 {
		t.Fatal("dismiss contacted the device")
	}
	if a := f.auditActions(); len(a) != 1 || a[0] != "address_move_dismissed" {
		t.Fatalf("audit = %v", a)
	}
	for q, want := range map[string]int{"": 0, "?status=all": 1} {
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/devices/address-proposals"+q, nil))
		var ps []queries.AddressProposal
		if err := json.Unmarshal(rec.Body.Bytes(), &ps); err != nil || len(ps) != want {
			t.Errorf("GET %q = %d %s, want %d rows", q, rec.Code, rec.Body.String(), want)
		}
	}
}

// Through the real router: every user lists, only admins decide, and approve
// — the step that sends a credential to an address learned from MNDP —
// needs a password typed in the last few minutes.
func TestAddressProposalRoutesGates(t *testing.T) {
	f := newSessionFixture(t)
	if err := queries.CreateDevice(f.db, &queries.Device{ID: "d1", Identity: "ap1", Address: "192.0.2.56", APIPort: 8728,
		Username: "nms", PasswordEnc: "secret", Status: "offline"}); err != nil {
		t.Fatal(err)
	}
	if _, err := queries.UpsertAddressProposal(f.db, "d1", "192.0.2.56", "192.0.2.232", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	ps, _ := queries.ListAddressProposals(f.db, queries.ProposalPending, 0)
	base := "/devices/address-proposals/" + strconv.FormatInt(ps[0].ID, 10)

	viewer := seedUser(t, f.db, "viewer", "viewer password 123")
	if _, err := f.db.Exec(`UPDATE users SET role='viewer' WHERE id=?`, viewer.ID); err != nil {
		t.Fatal(err)
	}
	vt, err := auth.GenerateTokenPair(sessSecret, viewer.ID, viewer.Username, "viewer", 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if rec := f.do(http.MethodGet, "/devices/address-proposals", vt.AccessToken, nil); rec.Code != http.StatusOK {
		t.Fatalf("viewer list = %d %s", rec.Code, rec.Body.String())
	}
	for _, a := range []string{"/approve", "/dismiss"} {
		if rec := f.do(http.MethodPost, base+a, vt.AccessToken, nil); rec.Code != http.StatusForbidden {
			t.Errorf("viewer POST %s = %d, want 403", a, rec.Code)
		}
	}

	u, _ := queries.GetUserByUsername(f.db, "admin")
	stale, err := auth.GenerateTokenPair(sessSecret, u.ID, u.Username, u.Role, u.TokenVersion, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	rec := f.do(http.MethodPost, base+"/approve", stale.AccessToken, nil)
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusForbidden || body.Code != auth.CodeReauthRequired {
		t.Fatalf("approve with an hour-old login = %d %s, want 403 reauth_required", rec.Code, rec.Body.String())
	}
	// Dismiss contacts nothing: an older login is enough.
	if rec := f.do(http.MethodPost, base+"/dismiss", stale.AccessToken, nil); rec.Code != http.StatusOK {
		t.Fatalf("admin dismiss = %d %s", rec.Code, rec.Body.String())
	}
}

// moveLink is a central and the edge that reads its devices, each behind its
// real router: the device is in both lists at 192.0.2.56 (the edge has it
// from central), and central holds a pending proposal to move it to the fake
// endpoint's address.
type moveLink struct {
	t            *testing.T
	center, edge *relayInstance
	link         *fakeEdge
	fake         *routerostest.Device
	approve      string
}

func newMoveLink(t *testing.T) *moveLink {
	t.Helper()
	return newMoveLinkFor(t, "d1")
}

// newMoveLinkFor is newMoveLink for a device whose id is id.
func newMoveLinkFor(t *testing.T, id string) *moveLink {
	t.Helper()
	routeros.SetDialPolicy(nil)
	fake := routerostest.NewDevice(t)
	edge := newRelayInstance(t, followingEdge(), func(s *Server) { s.pool = routeros.NewPool() })
	link := &fakeEdge{takes: true, connected: true, run: edge.run}
	center := newRelayInstance(t, central(), WithEdgeActions(link))
	for _, in := range []*relayInstance{center, edge} {
		if err := queries.CreateDevice(in.s.db, &queries.Device{
			ID: id, Identity: "ap1", Address: "192.0.2.56", APIPort: fake.Port,
			Username: "nms", PasswordEnc: "secret", Board: "cAP ax", ROSVersion: "7.16", Status: "offline",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := queries.UpsertAddressProposal(center.s.db, id, "192.0.2.56", fake.Host, "04:F4:1C:00:00:56", time.Now()); err != nil {
		t.Fatal(err)
	}
	ps, err := queries.ListAddressProposals(center.s.db, queries.ProposalPending, 0)
	if err != nil || len(ps) != 1 {
		t.Fatalf("seed proposal: %v %+v", err, ps)
	}
	return &moveLink{t: t, center: center, edge: edge, link: link, fake: fake,
		approve: "/api/v1/devices/address-proposals/" + strconv.FormatInt(ps[0].ID, 10) + "/approve"}
}

// state is what an approval left behind: the proposal on central, and where
// each instance has the device.
func (m *moveLink) state() (proposal queries.AddressProposal, onCentral, onEdge string) {
	m.t.Helper()
	ps, err := queries.ListAddressProposals(m.center.s.db, "", 0)
	if err != nil || len(ps) != 1 {
		m.t.Fatalf("proposals on central: %v %+v", err, ps)
	}
	c, err := queries.GetDevice(m.center.s.db, "d1")
	if err != nil {
		m.t.Fatal(err)
	}
	// "" where the edge does not have the device.
	if e, err := queries.GetDevice(m.edge.s.db, "d1"); err == nil {
		onEdge = e.Address
	}
	return ps[0], c.Address, onEdge
}

// events are the kinds of address events in an instance's network-health
// history, and whether one of them is a refusal.
func addressEvents(t *testing.T, in *relayInstance) (n int, refused bool) {
	t.Helper()
	rows, err := in.s.db.Query(`SELECT message FROM loop_events WHERE event_type = 'ip_address_changed'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var msg string
		if err := rows.Scan(&msg); err != nil {
			t.Fatal(err)
		}
		n++
		refused = refused || strings.HasPrefix(msg, "rejected move")
	}
	return n, refused
}

// A move approved on central is checked by the edge — the login at the new
// address with the stored credential, board, version and MAC — and decided
// on central: the device list is central's, and the edge takes the new
// address from it.
func TestAnAddressMoveApprovedOnCentralIsCheckedByItsEdge(t *testing.T) {
	m := newMoveLink(t)
	m.fake.Reply("/system/resource/print", map[string]string{"board-name": "cAP ax", "version": "7.16"})
	m.fake.Reply("/interface/print", map[string]string{"name": "ether1", "type": "ether", "mac-address": "04:F4:1C:00:00:56"})

	rec := m.center.do("admin", http.MethodPost, m.approve, "")
	var answered queries.AddressProposal
	if err := json.Unmarshal(rec.Body.Bytes(), &answered); err != nil || rec.Code != http.StatusOK || answered.Status != queries.ProposalApproved {
		t.Fatalf("approve on central = %d %s", rec.Code, rec.Body.String())
	}
	p, onCentral, onEdge := m.state()
	if p.Status != queries.ProposalApproved || p.DecidedBy != "admin" || !strings.Contains(p.Result, "verified board=cAP ax") {
		t.Errorf("the proposal on central = %+v", p)
	}
	if onCentral != m.fake.Host {
		t.Errorf("central has the device at %s, want the new address %s", onCentral, m.fake.Host)
	}
	if onEdge != "192.0.2.56" {
		t.Errorf("the edge moved the device itself (to %s): the list is central's, which hands it the new address", onEdge)
	}
	if m.fake.Conns() != 1 || m.fake.Logins() != 1 {
		t.Errorf("the device at the new address saw %d connections and %d logins, want the edge's one", m.fake.Conns(), m.fake.Logins())
	}
	// What the edge was asked: the check of this move, with the time it takes.
	if len(m.link.got) != 1 {
		t.Fatalf("the edge was handed %d actions, want 1", len(m.link.got))
	}
	a := m.link.got[0]
	var asked moveVerifyRequest
	_ = json.Unmarshal(a.Body, &asked)
	if a.Method != http.MethodPost || a.Path != "/api/v1/devices/d1/address-move/verify" || a.Role != "admin" ||
		a.TimeoutSeconds != int(moveVerifyTime/time.Second) ||
		asked != (moveVerifyRequest{OldAddress: "192.0.2.56", NewAddress: m.fake.Host, MAC: "04:F4:1C:00:00:56"}) {
		t.Errorf("the edge was handed %+v with %+v", a, asked)
	}
	// The decision is recorded where it was made.
	if es, _ := queries.ListAuditLog(m.center.s.db, "d1", 10); len(es) != 1 || es[0].Action != "address_move_approved" {
		t.Errorf("central's audit log = %+v", es)
	}
	if n, refused := addressEvents(t, m.center); n != 1 || refused {
		t.Errorf("central's history has %d address events (a refusal: %v), want the one move", n, refused)
	}
	if n, _ := addressEvents(t, m.edge); n != 0 {
		t.Errorf("the edge recorded %d address events: the decision is central's", n)
	}
	if es, _ := queries.ListAuditLog(m.edge.s.db, "d1", 10); len(es) != 0 {
		t.Errorf("the edge's audit log = %+v, want nothing", es)
	}
	// Decided: a second click reaches no device.
	if rec := m.center.do("admin", http.MethodPost, m.approve, ""); rec.Code != http.StatusConflict || m.fake.Conns() != 1 || len(m.link.got) != 1 {
		t.Errorf("a second approval = %d, %d connections, %d actions", rec.Code, m.fake.Conns(), len(m.link.got))
	}
}

// A check the edge fails — another board answers at the new address — is a
// verdict: central records the refusal and the device stays where it is.
func TestAnAddressMoveTheEdgeRefusesIsNotMade(t *testing.T) {
	m := newMoveLink(t)
	m.fake.Reply("/system/resource/print", map[string]string{"board-name": "CRS326", "version": "7.16"})

	rec := m.center.do("admin", http.MethodPost, m.approve, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("approve on central = %d %s", rec.Code, rec.Body.String())
	}
	p, onCentral, onEdge := m.state()
	if p.Status != queries.ProposalFailed || !strings.Contains(p.Result, "identity mismatch") {
		t.Errorf("the proposal on central = %+v, want failed with the edge's reason", p)
	}
	if onCentral != "192.0.2.56" || onEdge != "192.0.2.56" {
		t.Errorf("the device is at %s on central and %s on the edge after a refused move", onCentral, onEdge)
	}
	if es, _ := queries.ListAuditLog(m.center.s.db, "d1", 10); len(es) != 1 || es[0].Action != "address_move_refused" {
		t.Errorf("central's audit log = %+v", es)
	}
	if n, refused := addressEvents(t, m.center); n != 1 || !refused {
		t.Errorf("central's history has %d address events (a refusal: %v), want the refusal", n, refused)
	}
}

// Whatever keeps the edge from giving a verdict is the browser's answer, and
// the proposal stays pending: nothing was decided.
func TestAnAddressMoveWithoutAVerdictStaysPending(t *testing.T) {
	for name, tc := range map[string]struct {
		arrange func(m *moveLink)
		status  int
		says    string
		conns   int
	}{
		"the edge is away":                {func(m *moveLink) { m.link.connected = false }, http.StatusServiceUnavailable, CodeEdgeAway, 0},
		"the edge did not answer in time": {func(m *moveLink) { m.link.err = edgehub.ErrNoAnswer }, http.StatusGatewayTimeout, CodeEdgeTimeout, 0},
		"the device is paused on the edge": {func(m *moveLink) {
			if err := queries.PauseDevicePolling(m.edge.s.db, "d1", time.Now().Add(time.Hour)); err != nil {
				m.t.Fatal(err)
			}
		}, http.StatusConflict, "polling paused", 0},
		"the edge has the device elsewhere": {func(m *moveLink) {
			if _, err := m.edge.s.db.Exec(`UPDATE devices SET address = '192.0.2.99' WHERE id = 'd1'`); err != nil {
				m.t.Fatal(err)
			}
		}, http.StatusConflict, "192.0.2.99", 0},
		"the edge does not have the device": {func(m *moveLink) {
			if err := queries.DeleteDevice(m.edge.s.db, "d1"); err != nil {
				m.t.Fatal(err)
			}
		}, http.StatusNotFound, "device not found", 0},
		"polling is off on the edge": {func(m *moveLink) {
			routeros.SetDialPolicy(&routeros.DialPolicy{Enabled: false})
			m.t.Cleanup(func() { routeros.SetDialPolicy(nil) })
		}, http.StatusServiceUnavailable, "", 0},
		"the edge answers with nothing that decides": {func(m *moveLink) {
			m.link.run, m.link.result = nil, edgehub.ActionResult{Status: http.StatusOK, Body: []byte(`{"verified":false}`)}
		}, http.StatusBadGateway, "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMoveLink(t)
			m.fake.Reply("/system/resource/print", map[string]string{"board-name": "cAP ax", "version": "7.16"})
			tc.arrange(m)
			rec := m.center.do("admin", http.MethodPost, m.approve, "")
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.says) {
				t.Errorf("approve on central = %d %s, want %d saying %q", rec.Code, rec.Body.String(), tc.status, tc.says)
			}
			p, onCentral, _ := m.state()
			if p.Status != queries.ProposalPending || onCentral != "192.0.2.56" {
				t.Errorf("the proposal is %s and the device at %s, want pending and unmoved", p.Status, onCentral)
			}
			if m.fake.Conns() != tc.conns {
				t.Errorf("the device at the new address saw %d connections, want %d", m.fake.Conns(), tc.conns)
			}
			if es, _ := queries.ListAuditLog(m.center.s.db, "d1", 10); len(es) != 0 {
				t.Errorf("central's audit log = %+v, want nothing: nothing was decided", es)
			}
		})
	}
}

// The edge's check answers central only, and only for an admin: a browser
// approves a proposal, on the instance whose device list it is.
func TestTheMoveCheckAnswersCentralOnly(t *testing.T) {
	m := newMoveLink(t)
	m.fake.Reply("/system/resource/print", map[string]string{"board-name": "cAP ax", "version": "7.16"})
	body := `{"old_address":"192.0.2.56","new_address":"` + m.fake.Host + `","mac":""}`

	if rec := m.edge.do("admin", http.MethodPost, "/api/v1/devices/d1/address-move/verify", body); rec.Code != http.StatusNotFound {
		t.Errorf("a browser's request to the edge's check = %d %s, want 404", rec.Code, rec.Body.String())
	}
	res := m.edge.run(context.Background(), edgehub.Action{Own: true, Method: http.MethodPost, Path: "/api/v1/devices/d1/address-move/verify",
		ContentType: "application/json", Body: []byte(body), User: "guest", Role: "viewer"})
	if res.Status != http.StatusForbidden {
		t.Errorf("the check asked in a viewer's name = %d %s, want 403", res.Status, res.Body)
	}
	res = m.edge.run(context.Background(), edgehub.Action{Own: true, Method: http.MethodPost, Path: "/api/v1/devices/d1/address-move/verify",
		ContentType: "application/json", Body: []byte(`{"new_address":"` + m.fake.Host + `"}`), User: "kim", Role: "admin"})
	if res.Status != http.StatusBadRequest {
		t.Errorf("a check that names no old address = %d %s, want 400", res.Status, res.Body)
	}
	if m.fake.Conns() != 0 {
		t.Fatalf("the device was contacted %d times by requests that were refused", m.fake.Conns())
	}
	// Asked by central in an admin's name, it is run — and changes nothing here.
	res = m.edge.run(context.Background(), edgehub.Action{Own: true, Method: http.MethodPost, Path: "/api/v1/devices/d1/address-move/verify",
		ContentType: "application/json", Body: []byte(body), User: "kim", Role: "admin"})
	var verdict moveVerdict
	if err := json.Unmarshal(res.Body, &verdict); err != nil || res.Status != http.StatusOK || !verdict.Verified || verdict.Board != "cAP ax" {
		t.Errorf("the check asked by central = %d %s", res.Status, res.Body)
	}
	if _, _, onEdge := m.state(); onEdge != "192.0.2.56" || m.fake.Conns() != 1 {
		t.Errorf("after the check the edge has the device at %s, %d connections", onEdge, m.fake.Conns())
	}
	// On an instance that decides its own device list, central has no say.
	own := newRelayInstance(t, &config.Config{Pollers: config.PollersLocal})
	if res := own.run(context.Background(), edgehub.Action{Method: http.MethodPost, Path: "/api/v1/devices/d1/address-move/verify",
		Body: []byte(body), User: "kim", Role: "admin"}); res.Status != http.StatusForbidden {
		t.Errorf("an instance of its own ran the check for another: %d %s", res.Status, res.Body)
	}
}
