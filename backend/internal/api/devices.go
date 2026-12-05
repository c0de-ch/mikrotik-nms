package api

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/poller"
	rosutil "github.com/mikrotik-nms/backend/internal/routeros"
)

type createDeviceRequest struct {
	Address  string `json:"address"`
	Identity string `json:"identity"`
	Username string `json:"username"`
	Password string `json:"password"`
	UseTLS   bool   `json:"use_tls"`
	// PinCertSHA256 is the fingerprint of the device's api-ssl certificate
	// (SHA-256; upper case and colon-separated bytes are accepted). Required
	// with use_tls: nothing is sent to a TLS device before it is known.
	PinCertSHA256 string `json:"pin_cert_sha256"`
	APIPort       int    `json:"api_port"`
	Tags          string `json:"tags"`
	Notes         string `json:"notes"`
}

type updateDeviceRequest struct {
	Address  string `json:"address"`
	Identity string `json:"identity"`
	Username string `json:"username"`
	Password string `json:"password"`
	// UseTLS and PinCertSHA256 are pointers: an edit that does not mention
	// them leaves them as they are (an omitted use_tls must not turn a TLS
	// device into one that is logged in to in the clear). An empty pin
	// clears it.
	UseTLS        *bool   `json:"use_tls"`
	PinCertSHA256 *string `json:"pin_cert_sha256"`
	APIPort       int     `json:"api_port"`
	Tags          string  `json:"tags"`
	Notes         string  `json:"notes"`
}

// pinRequired is the refusal of a TLS device without a fingerprint.
const pinRequired = "the certificate fingerprint (SHA-256) is required for API-TLS: read it on the device " +
	"(/certificate print detail, the certificate set on /ip service api-ssl) and paste it here — " +
	"the NMS does not log in to a TLS device it cannot identify"

func (s *Server) handleListDevices(w http.ResponseWriter, r *http.Request) {
	// Every device carries its role (router, weak-router, switch, ap-cpe,
	// unknown) with the reason, derived from stored facts only.
	roles, devices, err := s.deviceRoles(time.Now())
	if err != nil {
		// The roles need the uplinks, the interface list and the bridge
		// ports as well; the list itself only the devices. A device list
		// without roles is better than no device list.
		log.Printf("api: device roles: %v (listing devices without roles)", err)
		roles = nil
		if devices, err = queries.ListDevices(s.db); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to list devices")
			return
		}
	}
	if devices == nil {
		devices = []queries.Device{}
	}
	for i := range devices {
		attachRole(&devices[i], roles[devices[i].ID])
		devices[i].Protect = poller.Schedule().ProtectView(devices[i].ID)
	}
	writeJSON(w, http.StatusOK, devices)
}

func (s *Server) handleGetDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	device, err := queries.GetDevice(s.db, id)
	if err != nil {
		if err == sql.ErrNoRows {
			writeError(w, http.StatusNotFound, "device not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to get device")
		return
	}
	// The role is a nicety here: a failure to derive it must not hide the
	// device.
	if roles, _, err := s.deviceRoles(time.Now()); err == nil {
		if role, ok := roles[device.ID]; ok {
			attachRole(device, role)
		}
	}
	writeJSON(w, http.StatusOK, withPolling(device))
}

// withPolling attaches how the pollers treat the device right now — class,
// profile, pause and each scheduled read's next run — for the device page.
func withPolling(d *queries.Device) *queries.Device {
	d.Polling = poller.Schedule().Polling(*d, time.Now())
	return d
}

func (s *Server) handleCreateDevice(w http.ResponseWriter, r *http.Request) {
	var req createDeviceRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Address == "" {
		writeError(w, http.StatusBadRequest, "address is required")
		return
	}
	if req.APIPort == 0 {
		req.APIPort = s.cfg.DefaultROSPort
	}
	// No default credentials: a device is added with its own username and
	// password, typed by the admin.
	if req.Username == "" || req.Password == "" {
		writeError(w, http.StatusBadRequest, "username and password are required")
		return
	}
	password := req.Password
	pin, err := rosutil.NormalizePin(req.PinCertSHA256)
	if err != nil {
		writeError(w, http.StatusBadRequest, "pin_cert_sha256: "+err.Error())
		return
	}
	if req.UseTLS && pin == "" {
		writeError(w, http.StatusBadRequest, pinRequired)
		return
	}

	// The login is tried before the device is added — by the instance that
	// reads the devices. Here, on a one-shot connection that goes through
	// the same dial as every other device session; or, on a central whose
	// edge reads them, on the edge, which also seals the password under its
	// key (device_login.go).
	var facts loginFacts
	sealed := ""
	if where, edge, connected := s.deviceActions(); where == ActionsOnEdge {
		got, ok := s.loginOnEdge(w, r, edge, connected, loginTestRequest{Address: req.Address, APIPort: req.APIPort, UseTLS: req.UseTLS,
			Pin: pin, Username: req.Username, Password: password, NeedIdentity: req.Identity == ""})
		if !ok {
			return
		}
		facts, sealed = got.loginFacts, got.PasswordSealed
	} else {
		got, err := tryLogin(rosutil.Target{Address: req.Address, Port: req.APIPort, UseTLS: req.UseTLS, Pin: pin}, req.Username, password, req.Identity == "")
		if err != nil {
			writeLoginFailure(w, req.Address, err)
			return
		}
		facts = got
	}
	if req.Identity == "" {
		req.Identity = facts.Identity
	}

	device := &queries.Device{
		ID:            uuid.NewString(),
		Address:       req.Address,
		Identity:      req.Identity,
		Username:      req.Username,
		PasswordEnc:   password,
		UseTLS:        req.UseTLS,
		PinCertSHA256: pin,
		APIPort:       req.APIPort,
		Tags:          req.Tags,
		Notes:         req.Notes,
		Status:        "online",
	}
	if device.Tags == "" {
		device.Tags = "[]"
	}
	// Pre-fill device info if we got it
	device.Platform, device.Board, device.ROSVersion, device.Architecture = facts.Platform, facts.Board, facts.ROSVersion, facts.Architecture

	store := queries.CreateDevice
	if sealed != "" {
		// The edge sealed the login: it is stored as the edge gave it.
		device.PasswordEnc, store = sealed, queries.CreateDeviceSealed
	}
	if err := store(s.db, device); err != nil {
		if errors.Is(err, queries.ErrSecretStorage) {
			// Never stored in plaintext instead: the device is not added.
			log.Printf("devices: add %s: %v", req.Address, err)
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeError(w, http.StatusConflict, fmt.Sprintf("device with address %s already exists", req.Address))
		return
	}
	s.invalidateTrafficTopo()

	writeJSON(w, http.StatusCreated, device)
}

func (s *Server) handleUpdateDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	existing, err := queries.GetDevice(s.db, id)
	if err != nil {
		if err == sql.ErrNoRows {
			writeError(w, http.StatusNotFound, "device not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to get device")
		return
	}

	var req updateDeviceRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// What the pooled session was dialled with: when any of it changes, the
	// session and the remembered dial parameters must go.
	dialled := func() [5]any {
		return [5]any{existing.Address, existing.APIPort, existing.UseTLS, existing.Username, existing.PinCertSHA256}
	}
	before := dialled()
	was := *existing

	if req.PinCertSHA256 != nil {
		pin, err := rosutil.NormalizePin(*req.PinCertSHA256)
		if err != nil {
			writeError(w, http.StatusBadRequest, "pin_cert_sha256: "+err.Error())
			return
		}
		existing.PinCertSHA256 = pin
	}
	if req.Address != "" {
		existing.Address = req.Address
	}
	if req.Identity != "" {
		existing.Identity = req.Identity
	}
	if req.Username != "" {
		existing.Username = req.Username
	}
	if req.UseTLS != nil {
		existing.UseTLS = *req.UseTLS
	}
	if req.APIPort > 0 {
		existing.APIPort = req.APIPort
	}
	if req.Tags != "" {
		existing.Tags = req.Tags
	}
	if req.Notes != "" {
		existing.Notes = req.Notes
	}

	// The password is stored only when the edit carries a new one; an edit
	// without it leaves the stored (encrypted) value untouched.
	if req.Password != "" {
		store := func() error { return queries.SetDevicePassword(s.db, id, req.Password) }
		if where, edge, connected := s.deviceActions(); where == ActionsOnEdge {
			// The edge logs in with it: the edge seals it (device_login.go).
			got, ok := s.loginOnEdge(w, r, edge, connected, loginTestRequest{Password: req.Password, SealOnly: true})
			if !ok {
				return
			}
			store = func() error { return queries.SetDevicePasswordSealed(s.db, id, got.PasswordSealed) }
		}
		if err := store(); err != nil {
			log.Printf("devices: store credentials of %s: %v", id, err)
			writeError(w, http.StatusInternalServerError, "failed to store the device credentials: "+err.Error())
			return
		}
		existing.PasswordEnc = req.Password
	}
	if err := queries.UpdateDevice(s.db, existing); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update device")
		return
	}
	// A pooled session keeps using — and redialling with — the address,
	// credentials and pin it was opened with. Drop it (and the backoff of
	// its failed dials) so the next poll connects with the new ones.
	if s.pool != nil && (req.Password != "" || before != dialled()) {
		s.pool.Forget(id)
	}
	// How the NMS logs in to a device is the kind of change someone will
	// ask about later: who moved it to another account, port or pin.
	if what := connectionChange(was, *existing, req.Password != ""); what != "" {
		s.audit(r, "device_connection_changed", id, what)
	}
	s.invalidateTrafficTopo()

	writeJSON(w, http.StatusOK, existing)
}

// connectionChange words what an edit changed of how the NMS reaches and
// logs in to a device, for the audit log ("" = nothing): the address, port,
// TLS flag and user name with their old and new values, the pin and the
// password only as "changed" — never a secret, nor a fingerprint someone
// could paste back.
func connectionChange(was, now queries.Device, password bool) string {
	var parts []string
	if was.Address != now.Address {
		parts = append(parts, "address "+was.Address+" → "+now.Address)
	}
	if was.APIPort != now.APIPort {
		parts = append(parts, fmt.Sprintf("port %d → %d", was.APIPort, now.APIPort))
	}
	if was.UseTLS != now.UseTLS {
		parts = append(parts, "TLS "+map[bool]string{true: "on", false: "off"}[now.UseTLS])
	}
	if was.Username != now.Username {
		parts = append(parts, "user "+was.Username+" → "+now.Username)
	}
	switch {
	case was.PinCertSHA256 == now.PinCertSHA256:
	case was.PinCertSHA256 == "":
		parts = append(parts, "certificate pinned")
	case now.PinCertSHA256 == "":
		parts = append(parts, "pin removed")
	default:
		parts = append(parts, "pin changed")
	}
	if password {
		parts = append(parts, "password changed")
	}
	return strings.Join(parts, ", ")
}

func (s *Server) handleDeleteDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := queries.DeleteDevice(s.db, id); err != nil {
		if err == sql.ErrNoRows {
			writeError(w, http.StatusNotFound, "device not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to delete device")
		return
	}
	// The pool must not keep a session (and credentials) for a device that
	// is gone.
	if s.pool != nil {
		s.pool.Forget(id)
	}
	s.invalidateTrafficTopo()
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (s *Server) handleListInterfaces(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ifaces, err := queries.ListInterfacesByDevice(s.db, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list interfaces")
		return
	}
	if ifaces == nil {
		ifaces = []queries.Interface{}
	}
	writeJSON(w, http.StatusOK, ifaces)
}

func (s *Server) handleListNeighbors(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	neighbors, err := queries.ListNeighborsByDevice(s.db, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list neighbors")
		return
	}
	if neighbors == nil {
		neighbors = []queries.Neighbor{}
	}
	writeJSON(w, http.StatusOK, neighbors)
}

// handleDeviceAddresses reads the device's configured IP addresses live
// (pooled client — /ip/address, /ipv6/address and /interface/vlan are fast
// prints), annotated with VLAN ids. The UI builds its per-VLAN source
// pickers (speed test src_address) from this.
func (s *Server) handleDeviceAddresses(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dev, err := queries.GetDevice(s.db, id)
	if err != nil {
		if err == sql.ErrNoRows {
			writeError(w, http.StatusNotFound, "device not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to get device")
		return
	}
	if s.writePollingPaused(w, dev.ID) {
		return
	}
	if writeTLSPinMissing(w, dev) {
		return
	}
	if dev.Status != "online" {
		status := dev.Status
		if status == "unknown" {
			status = "not responding" // match the UI's label for the gray state
		}
		writeError(w, http.StatusConflict, "device is "+status)
		return
	}
	run := s.deviceLink(r.Context(), id)
	if run == nil {
		writeError(w, http.StatusConflict, "no API connection to device yet — try again shortly")
		return
	}
	addrs, err := rosutil.ListAddresses(run)
	if writeSchedRefusal(w, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to read addresses from device: "+err.Error())
		return
	}
	if addrs == nil {
		addrs = []rosutil.DeviceAddress{}
	}
	writeJSON(w, http.StatusOK, addrs)
}
