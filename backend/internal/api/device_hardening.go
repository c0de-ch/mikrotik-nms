package api

import (
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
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
