package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/crypto"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgehub"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/routeros/routerostest"
)

const edgeKey = "the-edge's-own-key"

// newRouter is a device as a fake RouterOS endpoint that answers the reads
// of a login test.
func newRouter(t *testing.T) *routerostest.Device {
	t.Helper()
	fake := routerostest.NewDevice(t)
	fake.SetReply("/system/resource/print", map[string]string{
		"platform": "MikroTik", "board-name": "RB5009UG+S+", "version": "7.16.2 (stable)", "architecture-name": "arm64"})
	fake.SetReply("/system/identity/print", map[string]string{"name": "rtr-attic"})
	return fake
}

// edgeAndCentral is an edge that follows central and reads the devices, and
// a central that hands it its device actions. The edge holds the key the
// device logins are encrypted under; central is given none — the cipher is
// the process's, so the test takes it away whenever central is the one
// that stores (unsealed).
func edgeAndCentral(t *testing.T) (edge, center *relayInstance, link *fakeEdge) {
	t.Helper()
	routeros.SetDialPolicy(nil)
	installCipher(t, edgeKey)
	edge = newRelayInstance(t, &config.Config{Pollers: config.PollersLocal, EdgeConfig: config.EdgeConfigCentral,
		CentralURL: "https://central.example", DefaultROSPort: 8728})
	link = &fakeEdge{takes: true, connected: true}
	link.run = func(ctx context.Context, a edgehub.Action) edgehub.ActionResult {
		// The edge works under its key; central, afterwards, under none.
		installCipher(t, edgeKey)
		res := edge.run(ctx, a)
		unsealed, _ := crypto.New("")
		queries.SetCipher(unsealed)
		return res
	}
	center = newRelayInstance(t, &config.Config{Pollers: config.PollersOff, DefaultROSPort: 8728,
		EdgeTokens: map[string]string{"k1m": strings.Repeat("t", 32)}}, WithEdgeActions(link))
	unsealed, _ := crypto.New("")
	queries.SetCipher(unsealed)
	return edge, center, link
}

// opens is the plaintext of a stored login under the edge's key.
func opens(t *testing.T, stored string) string {
	t.Helper()
	c, err := crypto.New(edgeKey)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := c.Decrypt(stored)
	if err != nil {
		t.Fatalf("the stored login does not open under the edge's key: %v", err)
	}
	return plain
}

func deviceBody(fake *routerostest.Device, extra string) string {
	return fmt.Sprintf(`{"address":%q,"api_port":%d,"username":"nms","password":"router-pass"%s}`, fake.Host, fake.Port, extra)
}

// A device added on central has its login tried by the edge that reads the
// devices, and is stored on central with the password as the edge sealed
// it: central holds no key for device logins, and stores no plaintext.
func TestADeviceIsAddedOnCentralThroughItsEdge(t *testing.T) {
	_, center, link := edgeAndCentral(t)
	fake := newRouter(t)

	rec := center.do("admin", http.MethodPost, "/api/v1/devices", deviceBody(fake, `,"tags":"[\"attic\"]"`))
	var dev struct {
		ID, Identity, Board, Platform, Architecture string
		ROSVersion                                  string `json:"ros_version"`
		Username, Status                            string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dev); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("POST /devices on central = %d %s", rec.Code, rec.Body.String())
	}
	if dev.ID == "" || dev.Identity != "rtr-attic" || dev.Board != "RB5009UG+S+" || dev.ROSVersion != "7.16.2 (stable)" ||
		dev.Platform != "MikroTik" || dev.Architecture != "arm64" || dev.Username != "nms" {
		t.Errorf("the device central stored is %+v, want what the edge read of it", dev)
	}
	if strings.Contains(rec.Body.String(), "router-pass") || strings.Contains(rec.Body.String(), "enc:v1:") {
		t.Errorf("the answer carries the login: %s", rec.Body.String())
	}

	// The edge logged in once, on its own network; central did not dial.
	if fake.Logins() != 1 {
		t.Errorf("the device saw %d logins, want the edge's one", fake.Logins())
	}
	if len(link.got) != 1 || link.got[0].Method != http.MethodPost || link.got[0].Path != "/api/v1/devices/login-test" ||
		link.got[0].Role != "admin" || link.got[0].User != "admin" {
		t.Fatalf("the edge was handed %+v, want one login test in the admin's name", link.got)
	}

	// Stored on central: the edge's ciphertext, which opens under the
	// edge's key to what was typed. Central itself cannot read it.
	raw := storedSecret(t, center.s, dev.ID)
	if !crypto.IsEncrypted(raw) || raw == "router-pass" {
		t.Fatalf("central stored the login as %q, want it sealed", raw)
	}
	if got := opens(t, raw); got != "router-pass" {
		t.Errorf("the stored login opens as %q", got)
	}
	if got, err := queries.GetDevice(center.s.db, dev.ID); err != nil || got.PasswordEnc != crypto.Unreadable {
		t.Errorf("central reads the login as %q (%v), want unreadable: it has no key", got.PasswordEnc, err)
	}

	// With a name given by the admin the device is not asked for its own.
	// (Its own loopback address: a device's address is unique.)
	fake2, err := routerostest.NewDeviceOn(t, "127.0.0.2")
	if err != nil {
		t.Skipf("no second loopback address here: %v", err)
	}
	fake2.SetReply("/system/resource/print", map[string]string{"board-name": "hAP ax3", "version": "7.16.2 (stable)"})
	fake2.SetReply("/system/identity/print", map[string]string{"name": "not-asked-for"})
	rec = center.do("admin", http.MethodPost, "/api/v1/devices", deviceBody(fake2, `,"identity":"named-here"`))
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"identity":"named-here"`) {
		t.Fatalf("a named device = %d %s", rec.Code, rec.Body.String())
	}
	if cmds := fake2.Commands(); slices.Contains(cmds, "/system/identity/print") {
		t.Errorf("a device the admin named was asked for its identity: %v", cmds)
	}
}

// What the edge answers the login test with is the browser's answer: a
// login the device refuses, an address the edge may not reach. Nothing is
// stored on central for it.
func TestADeviceWhoseLoginFailsIsNotAddedOnCentral(t *testing.T) {
	_, center, link := edgeAndCentral(t)
	devices := func() int {
		var n int
		if err := center.s.db.QueryRow(`SELECT COUNT(*) FROM devices`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	fake := newRouter(t)
	fake.RefuseLogins(true)
	rec := center.do("admin", http.MethodPost, "/api/v1/devices", deviceBody(fake, ""))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "cannot connect to "+fake.Host) {
		t.Errorf("a refused login = %d %s, want the edge's 400", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "router-pass") {
		t.Errorf("the answer carries the password: %s", rec.Body.String())
	}

	// What central checks itself is answered before the edge is asked.
	asked := len(link.got)
	for name, body := range map[string]string{
		"no password":       fmt.Sprintf(`{"address":%q,"username":"nms"}`, fake.Host),
		"no address":        `{"username":"nms","password":"x"}`,
		"TLS without a pin": fmt.Sprintf(`{"address":%q,"username":"nms","password":"x","use_tls":true}`, fake.Host),
	} {
		if rec := center.do("admin", http.MethodPost, "/api/v1/devices", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", name, rec.Code, rec.Body.String())
		}
	}
	if len(link.got) != asked {
		t.Errorf("the edge was asked %d times for requests central refuses itself", len(link.got)-asked)
	}

	// The edge is away, or does not answer.
	link.connected = false
	if rec := center.do("admin", http.MethodPost, "/api/v1/devices", deviceBody(newRouter(t), "")); rec.Code != http.StatusServiceUnavailable ||
		!strings.Contains(rec.Body.String(), CodeEdgeAway) {
		t.Errorf("with the edge away = %d %s, want 503 %s", rec.Code, rec.Body.String(), CodeEdgeAway)
	}
	link.connected, link.err = true, edgehub.ErrNoAnswer
	if rec := center.do("admin", http.MethodPost, "/api/v1/devices", deviceBody(newRouter(t), "")); rec.Code != http.StatusGatewayTimeout {
		t.Errorf("with no answer = %d %s, want 504", rec.Code, rec.Body.String())
	}
	// An answer that seals nothing is not stored as a login.
	link.err, link.run = nil, nil
	link.result = edgehub.ActionResult{Status: http.StatusOK, ContentType: "application/json", Body: []byte(`{"board":"RB5009"}`)}
	if rec := center.do("admin", http.MethodPost, "/api/v1/devices", deviceBody(newRouter(t), "")); rec.Code != http.StatusBadGateway {
		t.Errorf("an answer without a sealed login = %d %s, want 502", rec.Code, rec.Body.String())
	}
	// And one that "seals" plaintext is refused by the store.
	link.result.Body = []byte(`{"password_sealed":"router-pass"}`)
	if rec := center.do("admin", http.MethodPost, "/api/v1/devices", deviceBody(newRouter(t), "")); rec.Code != http.StatusInternalServerError {
		t.Errorf("an answer with a plaintext login = %d %s, want 500", rec.Code, rec.Body.String())
	}
	if n := devices(); n != 0 {
		t.Errorf("%d devices on central after only failed attempts", n)
	}
}

// A password changed on central is sealed by the edge too — without a login
// being tried, as an edit never tried one.
func TestADevicePasswordChangedOnCentralIsSealedByItsEdge(t *testing.T) {
	_, center, link := edgeAndCentral(t)
	fake := newRouter(t)
	rec := center.do("admin", http.MethodPost, "/api/v1/devices", deviceBody(fake, ""))
	var dev struct{ ID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &dev); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("POST /devices = %d %s", rec.Code, rec.Body.String())
	}
	before := storedSecret(t, center.s, dev.ID)
	logins := fake.Logins()

	// An edit without a password asks the edge nothing.
	asked := len(link.got)
	if rec := center.do("admin", http.MethodPut, "/api/v1/devices/"+dev.ID, `{"notes":"rack 3"}`); rec.Code != http.StatusOK {
		t.Fatalf("an edit of the notes = %d %s", rec.Code, rec.Body.String())
	}
	if len(link.got) != asked || storedSecret(t, center.s, dev.ID) != before {
		t.Error("an edit without a password asked the edge, or rewrote the login")
	}

	if rec := center.do("admin", http.MethodPut, "/api/v1/devices/"+dev.ID, `{"password":"new-pass"}`); rec.Code != http.StatusOK {
		t.Fatalf("an edit of the password = %d %s", rec.Code, rec.Body.String())
	}
	raw := storedSecret(t, center.s, dev.ID)
	if raw == before || !crypto.IsEncrypted(raw) || opens(t, raw) != "new-pass" {
		t.Errorf("after the edit central stores %q, want the new password sealed by the edge", raw)
	}
	if fake.Logins() != logins {
		t.Errorf("the edit made the edge log in to the device (%d logins more)", fake.Logins()-logins)
	}
	var seal loginTestRequest
	last := link.got[len(link.got)-1]
	if err := json.Unmarshal(last.Body, &seal); err != nil || !seal.SealOnly || seal.Password != "new-pass" || seal.Address != "" {
		t.Errorf("the edge was asked %+v, want to seal only", seal)
	}

	// With the edge away the edit is refused and the stored login stays.
	link.connected = false
	if rec := center.do("admin", http.MethodPut, "/api/v1/devices/"+dev.ID, `{"password":"another"}`); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("an edit with the edge away = %d %s, want 503", rec.Code, rec.Body.String())
	}
	if storedSecret(t, center.s, dev.ID) != raw {
		t.Error("a refused edit changed the stored login")
	}
}

// The login test is central's alone: a browser has no such route; and on
// the edge it needs what a login needs.
func TestTheLoginTestAnswersCentralOnly(t *testing.T) {
	routeros.SetDialPolicy(nil)
	installCipher(t, edgeKey)
	edge := newRelayInstance(t, &config.Config{Pollers: config.PollersLocal, EdgeConfig: config.EdgeConfigCentral,
		CentralURL: "https://central.example", DefaultROSPort: 8728})
	fake := newRouter(t)

	if rec := edge.do("admin", http.MethodPost, "/api/v1/devices/login-test", deviceBody(fake, "")); rec.Code != http.StatusNotFound {
		t.Errorf("a browser's login test = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if fake.Logins() != 0 {
		t.Error("a browser's login test reached the device")
	}

	ask := func(role, body string) edgehub.ActionResult {
		return edge.run(context.Background(), edgehub.Action{Own: true, Method: http.MethodPost, Path: "/api/v1/devices/login-test",
			ContentType: "application/json", Body: []byte(body), User: "kim", Role: role})
	}
	if res := ask("viewer", deviceBody(fake, "")); res.Status != http.StatusForbidden {
		t.Errorf("a viewer's login test = %d, want 403", res.Status)
	}
	// Each names the device's own port: nothing but the missing part is in
	// the way of a login.
	at := fmt.Sprintf(`"address":%q,"api_port":%d`, fake.Host, fake.Port)
	for name, body := range map[string]string{
		"no password": `{` + at + `,"username":"nms"}`,
		"no address":  fmt.Sprintf(`{"api_port":%d,"username":"nms","password":"x"}`, fake.Port),
		"no username": `{` + at + `,"password":"x"}`,
		"TLS, no pin": `{` + at + `,"username":"nms","password":"x","use_tls":true}`,
		"a bad pin":   `{` + at + `,"username":"nms","password":"x","pin_cert_sha256":"zz"}`,
		"not JSON":    `{`,
	} {
		if res := ask("admin", body); res.Status != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", name, res.Status, res.Body)
		}
	}
	if fake.Logins() != 0 {
		t.Errorf("%d logins reached the device for requests that are none", fake.Logins())
	}

	// The test itself: what the device is, and its password sealed.
	res := ask("admin", deviceBody(fake, `,"need_identity":true`))
	var out loginTestResult
	if err := json.Unmarshal(res.Body, &out); err != nil || res.Status != http.StatusOK {
		t.Fatalf("the login test = %d %s", res.Status, res.Body)
	}
	if out.Identity != "rtr-attic" || out.Board != "RB5009UG+S+" || out.ROSVersion != "7.16.2 (stable)" || opens(t, out.PasswordSealed) != "router-pass" {
		t.Errorf("the login test answered %+v", out)
	}
	if fake.Logins() != 1 {
		t.Errorf("%d logins for one test", fake.Logins())
	}
	// Sealing alone dials nothing.
	res = ask("admin", `{"password":"only-sealed","seal_only":true}`)
	out = loginTestResult{}
	if err := json.Unmarshal(res.Body, &out); err != nil || res.Status != http.StatusOK || opens(t, out.PasswordSealed) != "only-sealed" {
		t.Errorf("seal only = %d %s", res.Status, res.Body)
	}
	if fake.Logins() != 1 {
		t.Error("sealing a password logged in to a device")
	}
	// An edge without a key cannot seal: it says so, and gives no plaintext.
	disabled, _ := crypto.New("")
	queries.SetCipher(disabled)
	if res := ask("admin", `{"password":"only-sealed","seal_only":true}`); res.Status != http.StatusInternalServerError || strings.Contains(string(res.Body), "only-sealed") {
		t.Errorf("sealing without a key = %d %s, want 500 and no password", res.Status, res.Body)
	}
}

// Where the devices are read by this instance, or by none it can ask, a
// device is added as it always was.
func TestAddingADeviceWhereNoEdgeIsAsked(t *testing.T) {
	routeros.SetDialPolicy(nil)
	installCipher(t, "this-instance's-key")
	fake := newRouter(t)
	// An instance that reads its devices: it dials itself and encrypts itself.
	edge := &fakeEdge{takes: true, connected: true}
	polling := newRelayInstance(t, &config.Config{Pollers: config.PollersLocal, DefaultROSPort: 8728}, WithEdgeActions(edge))
	rec := polling.do("admin", http.MethodPost, "/api/v1/devices", deviceBody(fake, ""))
	var dev struct{ ID, Identity string }
	if err := json.Unmarshal(rec.Body.Bytes(), &dev); err != nil || rec.Code != http.StatusCreated || dev.Identity != "rtr-attic" {
		t.Fatalf("POST /devices on a polling instance = %d %s", rec.Code, rec.Body.String())
	}
	if len(edge.got) != 0 || fake.Logins() != 1 {
		t.Errorf("a polling instance asked an edge %d times and logged in %d times, want 0 and 1", len(edge.got), fake.Logins())
	}
	if got, _ := queries.GetDevice(polling.s.db, dev.ID); got == nil || got.PasswordEnc != "router-pass" {
		t.Errorf("the login reads back as %+v", got)
	}
	if rec := polling.do("admin", http.MethodPut, "/api/v1/devices/"+dev.ID, `{"password":"new-pass"}`); rec.Code != http.StatusOK || len(edge.got) != 0 {
		t.Errorf("an edit of the password on a polling instance = %d, %d asked of an edge", rec.Code, len(edge.got))
	}
}
