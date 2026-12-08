package api

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgehub"
	rosutil "github.com/mikrotik-nms/backend/internal/routeros"
)

// A device's login, where the device is read by another instance. Adding a
// device tries its login first, and a login is stored encrypted under the
// key of the instance that logs in with it. On a central whose edge reads
// the devices both are the edge's: central asks it to try the login and to
// seal the password (a device action, relayed.go), and stores what the edge
// sealed without being able to read it — it holds no key for device logins,
// and needs none. The configuration gives the edge its own ciphertext back.

// loginTestPath is the edge's route for it, relative to /api/v1. It answers
// relayed requests only: a browser has POST /devices, which tries the login
// and adds the device in one.
const loginTestPath = "/devices/login-test"

// loginTestRequest is the body of POST /devices/login-test.
type loginTestRequest struct {
	Address  string `json:"address"`
	APIPort  int    `json:"api_port"`
	UseTLS   bool   `json:"use_tls"`
	Pin      string `json:"pin_cert_sha256"`
	Username string `json:"username"`
	Password string `json:"password"`
	// NeedIdentity: also read the device's identity (the admin named none).
	NeedIdentity bool `json:"need_identity,omitempty"`
	// SealOnly: no login is tried — the password of a device that exists is
	// changed, as an edit always did without trying it.
	SealOnly bool `json:"seal_only,omitempty"`
}

// loginFacts is what a login test learnt of the device.
type loginFacts struct {
	Identity     string `json:"identity,omitempty"`
	Platform     string `json:"platform,omitempty"`
	Board        string `json:"board,omitempty"`
	ROSVersion   string `json:"ros_version,omitempty"`
	Architecture string `json:"architecture,omitempty"`
}

// loginTestResult is the answer of POST /devices/login-test.
type loginTestResult struct {
	loginFacts
	// PasswordSealed is the password encrypted under the key of the
	// instance that will log in with it (queries.SealSecret).
	PasswordSealed string `json:"password_sealed"`
}

// tryLogin opens one session on the device — through the same dial as every
// device session: polling off, or an address outside the allowed subnets,
// is refused before anything is sent, and a TLS device must present the
// pinned certificate before the login is — and reads what it is.
func tryLogin(target rosutil.Target, username, password string, needIdentity bool) (loginFacts, error) {
	client, err := rosutil.DialOnce(target, username, password)
	if err != nil {
		return loginFacts{}, err
	}
	defer client.Close()
	var facts loginFacts
	res, err := rosutil.GetSystemResource(client)
	if err != nil {
		return facts, nil // logged in; the facts come with the first info pass
	}
	facts.Platform, facts.Board, facts.ROSVersion, facts.Architecture = res.Platform, res.Board, res.Version, res.Architecture
	if needIdentity {
		if reply, err := rosutil.RunCommand(client, "/system/identity/print"); err == nil && len(reply.Re) > 0 {
			facts.Identity = reply.Re[0].Map["name"]
		}
	}
	return facts, nil
}

// writeLoginFailure answers for a login that could not be tried or was
// refused: the dial policy's refusal, else 400 naming the address.
func writeLoginFailure(w http.ResponseWriter, address string, err error) {
	if writeDialPolicyError(w, err) {
		return
	}
	writeError(w, http.StatusBadRequest, fmt.Sprintf("cannot connect to %s: %v", address, err))
}

// handleLoginTest — POST /devices/login-test, for central only: it tries
// the login on this instance's network and seals the password under this
// instance's key. 404 for a browser.
func (s *Server) handleLoginTest(w http.ResponseWriter, r *http.Request) {
	if r.Context().Value(relayedUserKey{}) == nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	var req loginTestRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Password == "" {
		writeError(w, http.StatusBadRequest, "a password is required")
		return
	}
	var out loginTestResult
	if !req.SealOnly {
		if req.Address == "" || req.Username == "" {
			writeError(w, http.StatusBadRequest, "address and username are required")
			return
		}
		pin, err := rosutil.NormalizePin(req.Pin)
		if err != nil {
			writeError(w, http.StatusBadRequest, "pin_cert_sha256: "+err.Error())
			return
		}
		if req.UseTLS && pin == "" {
			writeError(w, http.StatusBadRequest, pinRequired)
			return
		}
		port := req.APIPort
		if port == 0 {
			port = s.cfg.DefaultROSPort
		}
		facts, err := tryLogin(rosutil.Target{Address: req.Address, Port: port, UseTLS: req.UseTLS, Pin: pin}, req.Username, req.Password, req.NeedIdentity)
		if err != nil {
			writeLoginFailure(w, req.Address, err)
			return
		}
		out.loginFacts = facts
	}
	sealed, err := queries.SealSecret(req.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "the login cannot be stored: "+err.Error())
		return
	}
	out.PasswordSealed = sealed
	// It carries a login, encrypted: nothing on the way keeps it.
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// loginOnEdge has the edge that reads the devices try a login and seal its
// password, for a request central got. ok is false when it wrote the answer
// itself: the edge is away or did not answer, or the edge's own refusal —
// the login failed, the address is outside the subnets the edge may reach —
// which is passed on as it is.
func (s *Server) loginOnEdge(w http.ResponseWriter, r *http.Request, edge string, connected bool, req loginTestRequest) (loginTestResult, bool) {
	if !connected {
		s.writeEdgeFailure(w, r, edge, edgehub.ErrEdgeAway)
		return loginTestResult{}, false
	}
	body, err := json.Marshal(req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "the login could not be handed to edge "+edge)
		return loginTestResult{}, false
	}
	waitsForEdge(w, 0)
	res, err := s.askEdge(r, http.MethodPost, apiPrefix+loginTestPath, "", "application/json", body, 0)
	if s.writeEdgeFailure(w, r, edge, err) {
		return loginTestResult{}, false
	}
	if res.Status != http.StatusOK {
		writeEdgeAnswer(w, res)
		return loginTestResult{}, false
	}
	var out loginTestResult
	if err := json.Unmarshal(res.Body, &out); err != nil || out.PasswordSealed == "" {
		writeErrorCode(w, http.StatusBadGateway, CodeEdgeTimeout, "edge "+edge+" answered the login test with nothing that can be stored")
		return loginTestResult{}, false
	}
	return out, true
}
