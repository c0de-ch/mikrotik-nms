package api

import (
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devsched"
	"github.com/mikrotik-nms/backend/internal/macvendor"
	"github.com/mikrotik-nms/backend/internal/poller"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

type networkClient struct {
	MAC        string `json:"mac_address"`
	IP         string `json:"ip_address"`
	HostName   string `json:"host_name"`
	DNSName    string `json:"dns_name"`
	Interface  string `json:"interface"`
	Source     string `json:"source"`    // "arp", "dhcp", "wifi"
	DeviceID   string `json:"device_id"` // which managed device reported this
	DeviceName string `json:"device_name"`
	// Freshness: Active is false once the cache entry hasn't been refreshed
	// within the inactivity window (a reservation on a now-disabled DHCP
	// server, say) or no bridge table or registration has listed the client
	// for clientGoneAfter. LastSeen is the last refresh, for a client gone
	// that way when it was last listed (RFC3339).
	Active   bool   `json:"active"`
	LastSeen string `json:"last_seen,omitempty"`
	// Wifi-specific fields
	AP        string `json:"ap,omitempty"`
	SSID      string `json:"ssid,omitempty"`
	Band      string `json:"band,omitempty"`
	Channel   string `json:"channel,omitempty"`
	Frequency string `json:"frequency,omitempty"`
	Signal    string `json:"signal,omitempty"`
	TxRate    string `json:"tx_rate,omitempty"`
	RxRate    string `json:"rx_rate,omitempty"`
	Uptime    string `json:"uptime,omitempty"`
	// Vendor / Randomized are derived from the MAC's OUI (fallback identity when
	// there's no DHCP/DNS hostname).
	Vendor     string `json:"vendor,omitempty"`
	Randomized bool   `json:"randomized,omitempty"`
}

// handleDebugWifiRaw returns raw fields from the wifi registration table for debugging.
func (s *Server) handleDebugWifiRaw(w http.ResponseWriter, r *http.Request) {
	deviceID := r.URL.Query().Get("device_id")
	if deviceID == "" {
		writeError(w, http.StatusBadRequest, "device_id required")
		return
	}
	if s.writePollingPaused(w, deviceID) {
		return
	}
	run := s.deviceLink(r.Context(), deviceID)
	if run == nil {
		writeError(w, http.StatusNotFound, "device not connected")
		return
	}

	results := make(map[string]interface{})

	// Try all three sources
	var refused error
	for _, cmd := range []string{
		"/interface/wifi/registration-table/print",
		"/caps-man/registration-table/print",
		"/interface/wireless/registration-table/print",
	} {
		func() {
			defer func() { recover() }()
			raw, err := routeros.RawCommand(run, cmd)
			if err != nil {
				if devsched.IsBusy(err) || devsched.IsProtected(err) || errors.Is(err, devsched.ErrStale) {
					refused = err
				}
				results[cmd] = map[string]string{"error": err.Error()}
				return
			}
			results[cmd] = raw
		}()
		if refused != nil {
			break // the device's budget or protect mode refused: the rest would be too
		}
	}
	if writeSchedRefusal(w, refused) {
		return
	}

	writeJSON(w, http.StatusOK, results)
}

// clientRefresher is the part of *poller.ClientRefresher the handlers use;
// tests substitute a fake. nil = not wired: the cache is served, a refresh
// is not available.
type clientRefresher interface {
	Status() poller.ClientRefreshStatus
	Start() (poller.ClientRefreshStatus, error)
}

// clientRefreshView is the refresh state as the client list and the refresh
// endpoint report it.
type clientRefreshView struct {
	poller.ClientRefreshStatus
	// Available is false on an instance that cannot refresh at all (polling
	// off): the UI then shows the cache without a Refresh control.
	Available bool `json:"available"`
}

func (s *Server) clientRefreshView() clientRefreshView {
	if s.clients == nil {
		return clientRefreshView{ClientRefreshStatus: poller.ClientRefreshStatus{
			MinIntervalSeconds: int(poller.ClientRefreshMinInterval / time.Second),
		}}
	}
	return clientRefreshView{ClientRefreshStatus: s.clients.Status(), Available: routeros.PollingAllowed() == nil}
}

// handleRefreshClients starts the on-demand refresh of the client cache —
// the one way a page view can make the fleet read its ARP, lease and
// registration tables ahead of schedule. It answers at once: 202 with the
// refresh state (the list endpoint reports when it is done), 409 while one
// is running, 429 with Retry-After inside the minimum interval, 503 on an
// instance that polls nothing.
func (s *Server) handleRefreshClients(w http.ResponseWriter, r *http.Request) {
	if s.clients == nil {
		writeError(w, http.StatusServiceUnavailable, "client refresh is not available on this instance")
		return
	}
	st, err := s.clients.Start()
	view := clientRefreshView{ClientRefreshStatus: st, Available: true}
	switch {
	case err == nil:
		writeJSON(w, http.StatusAccepted, map[string]any{"refresh": view})
	case errors.Is(err, poller.ErrClientRefreshRunning):
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "refresh": view})
	case errors.Is(err, poller.ErrClientRefreshTooSoon):
		if st.NextAllowedAt != nil {
			if wait := int(time.Until(*st.NextAllowedAt).Seconds()) + 1; wait > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(wait))
			}
		}
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": err.Error(), "refresh": view})
	case writeDialPolicyError(w, err):
	default:
		writeError(w, http.StatusInternalServerError, "failed to start the client refresh")
	}
}

// clientGoneAfter is how long a client must have gone unlisted by every
// bridge table and wifi registration before the list calls an away client
// (poller.Presence) inactive. Far longer than a watch waits: the list cannot
// ask the client, and a quiet host can go unlisted for hours.
const clientGoneAfter = 24 * time.Hour

// handleListClients serves the client list from the cache (mac_lookup) the
// scheduled pollers keep — no device is contacted — with the age of its
// newest entry and the state of the on-demand refresh. It answers both
// GET /clients and GET /clients/cached: /clients used to scan the whole
// fleet on every call, so its scan fields (limited, timed_out) are still
// present for a browser tab running the previous frontend.
func (s *Server) handleListClients(w http.ResponseWriter, r *http.Request) {
	entries, err := queries.GetAllMACLookupsSlice(s.db)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load cached clients")
		return
	}

	now := time.Now()
	cs := s.cadenceSource()
	threshold := poller.ClientInactiveAfter(s.db, cs, now)
	// Without the judgement (a failed read) the list goes by the cache's age
	// alone.
	presence, err := poller.LoadPresence(s.db, cs, now)
	if err != nil {
		log.Printf("clients: presence: %v", err)
	}
	active := 0
	var newest time.Time
	clients := make([]networkClient, 0, len(entries))
	for _, e := range entries {
		isActive := now.Sub(e.UpdatedAt) < threshold
		lastSeen := e.UpdatedAt
		// An ARP entry or lease of a client that left keeps refreshing its
		// row: such a client was last seen when it was last on the network.
		if since, away := presence.Away(&e); away && now.Sub(since) > clientGoneAfter {
			isActive, lastSeen = false, since
		}
		if isActive {
			active++
		}
		if e.UpdatedAt.After(newest) {
			newest = e.UpdatedAt
		}
		nc := networkClient{
			MAC:        e.MACAddress,
			IP:         e.IPAddress,
			HostName:   e.HostName,
			DNSName:    e.DNSName,
			Interface:  e.InterfaceName,
			Source:     e.Source,
			DeviceID:   e.DeviceID,
			DeviceName: e.DeviceName,
			AP:         e.AP,
			SSID:       e.SSID,
			Band:       e.Band,
			Channel:    e.Channel,
			Frequency:  e.Frequency,
			Signal:     e.Signal,
			TxRate:     e.TxRate,
			RxRate:     e.RxRate,
			Uptime:     e.Uptime,
			Active:     isActive,
			LastSeen:   lastSeen.UTC().Format(time.RFC3339),
		}
		nc.Vendor, nc.Randomized = macvendor.Describe(e.MACAddress)
		clients = append(clients, nc)
	}

	resp := map[string]interface{}{
		"clients":   clients,
		"total":     len(clients),
		"active":    active,
		"cached":    true,
		"limited":   false,
		"timed_out": false,
		"refresh":   s.clientRefreshView(),
	}
	// The cache is as old as its newest entry: every scheduled read and
	// every refresh re-stamps the clients it saw.
	if !newest.IsZero() {
		resp["updated_at"] = newest.UTC().Format(time.RFC3339)
		resp["age_seconds"] = max(0, int(now.Sub(newest).Seconds()))
	}
	writeJSON(w, http.StatusOK, resp)
}
