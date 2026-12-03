package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/devsched"
	"github.com/mikrotik-nms/backend/internal/hardening"
	"github.com/mikrotik-nms/backend/internal/poller"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// outboundAddress is routeros.OutboundAddress, a variable for tests.
var outboundAddress = routeros.OutboundAddress

// nmsSources are the addresses dev sees this NMS under, which a hardening
// plan restricts the device's account and API-SSL to: the
// nms_source_addresses setting where it is set (a deployment behind NAT, or
// with several addresses), else the address this host's sessions to the
// device leave from. Empty when neither is known — polling off, or the
// device outside the allowed subnets.
func (s *Server) nmsSources(dev *queries.Device) []netip.Addr {
	if v, err := queries.GetSetting(s.db, "nms_source_addresses"); err == nil {
		if set := poller.ConfiguredSourceAddresses(v); len(set) > 0 {
			return set
		}
	}
	if a, ok := outboundAddress(dev.Address, dev.APIPort); ok {
		return []netip.Addr{a}
	}
	return nil
}

// probesFrom names what the NMS runs from the device that needs RouterOS's
// test policy: its enabled speed tests and the enabled ping targets that
// ping from it.
func (s *Server) probesFrom(deviceID string) ([]string, error) {
	var out []string
	tests, err := queries.ListSpeedTests(s.db)
	if err != nil {
		return nil, err
	}
	for _, t := range tests {
		if t.DeviceID != deviceID || !t.Enabled {
			continue
		}
		name := t.Label
		if name == "" {
			name = t.URL
			if u, err := url.Parse(t.URL); err == nil && u.Host != "" {
				name = u.Host
			}
		}
		out = append(out, fmt.Sprintf("speed test %q", name))
	}
	targets, err := queries.ListPingTargets(s.db)
	if err != nil {
		return nil, err
	}
	for i := range targets {
		t := &targets[i]
		if t.DeviceID != deviceID || !t.Enabled || t.EffectiveProbeFrom() != queries.ProbeFromDevice {
			continue
		}
		name := t.Label
		if name == "" {
			name = t.Address
		}
		out = append(out, fmt.Sprintf("ping target %q", name))
	}
	return out, nil
}

// handleDeviceHardening — GET /devices/{id}/hardening (admin). The plan that
// moves the device to its own read-only account over API-SSL with a pinned
// certificate: the commands for the operator's terminal and the login the
// device is then switched to. Nothing is sent to the device and nothing is
// changed; the password in the commands is a placeholder the browser fills.
func (s *Server) handleDeviceHardening(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.loadDevice(w, r.PathValue("id"))
	if !ok {
		return
	}
	probes, err := s.probesFrom(dev.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list the device's probes")
		return
	}
	plan := hardening.Build(hardening.Device{
		Identity:   deviceDisplayName(*dev),
		Address:    dev.Address,
		ROSVersion: dev.ROSVersion,
		Username:   dev.Username,
		APIPort:    dev.APIPort,
		UseTLS:     dev.UseTLS,
		Pinned:     strings.TrimSpace(dev.PinCertSHA256) != "",
		Probes:     probes,
		WeakCPU:    dev.EffectiveClass().Budgeted() == devclass.C1,
	}, s.nmsSources(dev))
	writeJSON(w, http.StatusOK, map[string]any{
		"device_id": dev.ID,
		"identity":  deviceDisplayName(*dev),
		"current": map[string]any{
			"username": dev.Username,
			"port":     dev.APIPort,
			"use_tls":  dev.UseTLS,
			"pinned":   strings.TrimSpace(dev.PinCertSHA256) != "",
		},
		"plan": plan,
	})
}

// loginTestCheck is one check of a login test with what came of it.
type loginTestCheck struct {
	hardening.Check
	Outcome string `json:"outcome"`
	Passed  bool   `json:"passed"`
	Detail  string `json:"detail,omitempty"`
}

// loginTest is the answer of POST /devices/{id}/hardening/test.
type loginTest struct {
	// OK: the session opened and every check passed — the device can be
	// switched to this login.
	OK bool `json:"ok"`
	// Stage is how far the test got: "connect", "certificate", "login" or
	// "checks".
	Stage   string           `json:"stage"`
	Message string           `json:"message"`
	Checks  []loginTestCheck `json:"checks"`
}

// Stages of a login test.
const (
	stageConnect     = "connect"
	stageCertificate = "certificate"
	stageLogin       = "login"
	stageChecks      = "checks"
)

// checkOutcome sorts a check's error into an outcome and what to tell.
func checkOutcome(err error) (outcome, detail string) {
	switch {
	case err == nil:
		return hardening.OutcomeOK, ""
	case routeros.IsPermissionDenied(err):
		return hardening.OutcomeDenied, "the device refused it: the account's group lacks the policy"
	case routeros.IsNoSuchCommand(err):
		return hardening.OutcomeAbsent, "the device has no such command"
	}
	return hardening.OutcomeFailed, err.Error()
}

// liveCheckInterface picks the interface the live-view check samples: a
// running ethernet port of the device's stored interfaces, else any running
// one; "" when none is stored.
func (s *Server) liveCheckInterface(deviceID string) string {
	ifaces, err := queries.ListInterfacesByDevice(s.db, deviceID)
	if err != nil {
		return ""
	}
	var any string
	for _, i := range ifaces {
		if !i.Running || i.Disabled {
			continue
		}
		if i.Type == "ether" {
			return i.Name
		}
		if any == "" {
			any = i.Name
		}
	}
	return any
}

// handleTestHardenedLogin — POST /devices/{id}/hardening/test (admin). Tries
// the login a hardening plan ends in before the device is switched to it:
// one API-SSL session to the device with the typed account and the pasted
// fingerprint, on which the few things the NMS asks of a device are asked
// once (hardening.Checks, interactive work of the device). It changes
// nothing — not the device, not its row — and stores nothing of what was
// typed. 200 with what came of it; 429 when the device's budget has no room
// for the checks now.
func (s *Server) handleTestHardenedLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username      string `json:"username"`
		Password      string `json:"password"`
		Port          int    `json:"port"`
		PinCertSHA256 string `json:"pin_cert_sha256"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	creds, ok := jobCredentials(w, req.Username, req.Password)
	if !ok {
		return
	}
	req.Password = ""
	defer creds.Zero()
	pin, err := routeros.NormalizePin(req.PinCertSHA256)
	if err != nil || pin == "" {
		writeError(w, http.StatusBadRequest, "pin_cert_sha256: the fingerprint the device printed for its certificate is required")
		return
	}
	if req.Port == 0 {
		req.Port = hardening.PortAPISSL
	}
	if req.Port < 1 || req.Port > 65535 {
		writeError(w, http.StatusBadRequest, "port must be between 1 and 65535")
		return
	}
	dev, ok := s.loadDevice(w, r.PathValue("id"))
	if !ok {
		return
	}
	if writeDialPolicyError(w, routeros.PollingAllowed()) {
		return
	}
	if s.writePollingPaused(w, dev.ID) {
		return
	}
	probes, err := s.probesFrom(dev.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list the device's probes")
		return
	}
	account := hardening.AccountPoll
	if len(probes) > 0 {
		account = hardening.AccountProbe
	}

	// The session is not the device's stored one: a certificate that is not
	// the pasted one is told to the operator here, not raised as the
	// device's pin alert.
	target := poller.DialTarget(*dev)
	target.DeviceID, target.Port, target.UseTLS, target.Pin = "", req.Port, true, pin
	result := loginTest{Stage: stageConnect, Checks: []loginTestCheck{}}
	finish := func(outcome string) {
		s.audit(r, "hardening_login_tested", dev.ID, outcome)
		writeJSON(w, http.StatusOK, result)
	}
	client, err := routeros.DialOnceWith(target, creds)
	switch {
	case err == nil:
	case writeDialPolicyError(w, err):
		return
	case errors.Is(err, routeros.ErrPinMismatch):
		result.Stage = stageCertificate
		result.Message = "The device presented another certificate than the one with this fingerprint, and no login was sent. " +
			"Compare the fingerprint with what the device printed for " + hardening.Certificate + "."
		finish("failed: another certificate")
		return
	case routeros.IsLoginRefused(err):
		result.Stage = stageLogin
		result.Message = "The device refused the login: the password differs, the account's allowed address does not admit " +
			"this NMS, or its group lacks the api policy."
		finish("failed: login refused")
		return
	default:
		result.Message = fmt.Sprintf("No API-SSL session on port %d (%v): the service is off, admits another address, or a "+
			"firewall is in the way.", req.Port, err)
		finish("failed: no session")
		return
	}
	defer client.Close()

	run := routeros.Runner(routeros.OnceRunner{Client: client})
	if s.turn != nil {
		run = s.turn(r.Context(), dev.ID, run)
	}
	result.Stage, result.OK = stageChecks, true
	for _, check := range hardening.Checks(account, s.liveCheckInterface(dev.ID), dev.Address) {
		var err error
		if check.Key == hardening.CheckRead {
			// The print every read stands on also says who answers.
			var res *routeros.SystemResource
			if res, err = routeros.ReadSystemResource(run); err == nil && dev.Board != "" && res.Board != dev.Board {
				err = fmt.Errorf("a %s answers at this address, the device is stored as a %s", res.Board, dev.Board)
			}
		} else {
			_, err = run.Run(check.Command, check.Args...)
		}
		if devsched.IsRefusal(err) || (err != nil && r.Context().Err() != nil) {
			if !writeSchedRefusal(w, err) {
				writeError(w, http.StatusServiceUnavailable, "the test was cut short")
			}
			return
		}
		outcome, detail := checkOutcome(err)
		passed := check.Passed(outcome)
		if check.MustBeDenied {
			switch outcome {
			case hardening.OutcomeOK:
				detail = "the device ran it: this account can run tests, so its group is not the read-only one of the plan"
			case hardening.OutcomeDenied, hardening.OutcomeAbsent:
				detail = "" // refused, as it must be
			}
		}
		result.Checks = append(result.Checks, loginTestCheck{Check: check, Outcome: outcome, Passed: passed, Detail: detail})
		result.OK = result.OK && passed
	}
	if result.OK {
		result.Message = "The login works and the device answered every check: it can be switched to this login."
		finish("passed")
		return
	}
	result.Message = "The login works, but not everything the NMS asks of this device: see the checks."
	finish("failed: checks")
}
