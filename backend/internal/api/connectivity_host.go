package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/icmpprobe"
	"github.com/mikrotik-nms/backend/internal/poller"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// errSourceNeedsDevice refuses a host-sourced target that names a source
// address or interface.
const errSourceNeedsDevice = "a target with a source address or interface pings from a RouterOS device: the NMS host " +
	"cannot send from a VLAN or a chosen source address — clear them to ping from the host"

// writeProbePolicyError maps a host probe the prober's fence refused to its
// HTTP status — 503 while polling is off (the device fence's answer, word
// for word), 403 for a target outside MIKROTIK_NMS_PROBE_CIDRS — and
// reports whether err was one of those. Anything else (an error sample:
// not permitted, unresolvable, no route) is the caller's.
func writeProbePolicyError(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, icmpprobe.ErrOff):
		return writeDialPolicyError(w, routeros.ErrPollersOff)
	case errors.Is(err, icmpprobe.ErrTargetNotAllowed):
		writeError(w, http.StatusForbidden, err.Error())
		return true
	}
	return false
}

// probeFromReason says where a target pings from, and why, for the page.
// deviceName is the stored device's name ("" when there is none or it is
// gone).
func probeFromReason(t queries.PingTarget, deviceName string) string {
	if t.EffectiveProbeFrom() == queries.ProbeFromHost {
		if t.Kind == "client" {
			return "pinged from the NMS host; the client's address is looked up each cycle"
		}
		return "pinged from the NMS host"
	}
	name := deviceName
	switch {
	case name == "" && t.DeviceID != "":
		name = "device " + t.DeviceID + " (no longer known)"
	case name == "":
		name = "no device"
	}
	switch {
	case t.HasProbeSource():
		return "pinged from " + name + ": a source address or interface needs a RouterOS device"
	case t.Kind == "client" && t.DeviceID == "":
		return "pinged from the device nearest the client, picked each cycle"
	}
	return "pinged from " + name + ", set to ping from a device"
}

// handleProberState is GET /connectivity/prober: whether the NMS host can
// ping (ok / not_permitted / unsupported / error / off), with the fix when
// it cannot. Every logged-in user may read it, like the targets.
func (s *Server) handleProberState(w http.ResponseWriter, r *http.Request) {
	if s.hostProbe == nil {
		writeJSON(w, http.StatusOK, icmpprobe.State{
			Status: icmpprobe.StatusOff, IPv4: icmpprobe.StatusOff, IPv6: icmpprobe.StatusOff,
			Detail: poller.ErrNoHostProber.Error(), Allowed: []string{},
		})
		return
	}
	writeJSON(w, http.StatusOK, s.hostProbe.State())
}

// runHostPing is run-now for a host-sourced target: one burst from the NMS
// host, stored and published like a scheduled one. A watch's address comes
// from the client cache (409 when it has none, as for a device-sourced
// watch); the device the target is stored with is not used, paused or not.
// Polling off answers 503 and an address outside MIKROTIK_NMS_PROBE_CIDRS
// 403, storing nothing; every other outcome — a host that may not ping, a
// name that does not resolve, no route — is the sample's error, answered
// 200 like a device's trap.
func (s *Server) runHostPing(w http.ResponseWriter, r *http.Request, t *queries.PingTarget, absence poller.Absence) {
	address := t.Address
	if t.Kind == "client" {
		addr, _, reason := queries.ResolveClientAddress(s.db, t)
		if addr != "" && addr != t.Address {
			if err := queries.UpdatePingTargetAddress(s.db, t.ID, addr); err != nil {
				log.Printf("api: cache the address of watch %s: %v", t.ID, err)
			}
		}
		if reason != "" {
			writeError(w, http.StatusConflict, "cannot probe client: "+reason)
			return
		}
		address = addr
	}
	if s.hostProbe == nil {
		writeError(w, http.StatusServiceUnavailable, poller.ErrNoHostProber.Error())
		return
	}
	// One lookup of a name, inside the burst: the policy is checked on the
	// address it resolved to.
	sample, err := poller.HostPingSample(r.Context(), s.hostProbe, *t, address, s.connectivityPingCount())
	if writeProbePolicyError(w, err) || sample == nil {
		return // refused, or the client went away
	}
	absence.Mark(sample)
	// Stored as a scheduled probe's sample is (poller.StorePingSample).
	stored, err := poller.StorePingSample(s.db, s.hub, s.cfg, sample, time.Now())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save ping sample")
		return
	}
	writeJSON(w, http.StatusOK, stored)
}

// runHostTraceroute is run-now traceroute for a host-sourced target: a host
// traceroute, the vantage point of its pings, under the same run guard and
// API run-slot cap as a device's. The fence is checked before the 202; the
// rest of the outcome is the stored run's.
func (s *Server) runHostTraceroute(w http.ResponseWriter, r *http.Request, t *queries.PingTarget) {
	if s.hostProbe == nil {
		writeError(w, http.StatusServiceUnavailable, poller.ErrNoHostProber.Error())
		return
	}
	if _, err := s.hostProbe.Check(r.Context(), t.Address); writeProbePolicyError(w, err) {
		return
	}
	key := "traceroute:" + t.ID
	if !poller.TryBeginRun(key) {
		writeError(w, http.StatusConflict, "a run for this test/target is already in progress")
		return
	}
	if !poller.TryAcquireAPIRunSlot() {
		poller.EndRun(key)
		writeError(w, http.StatusConflict, "too many runs in flight — try again shortly")
		return
	}
	target := *t
	go func() {
		defer poller.EndRun(key)
		defer poller.ReleaseAPIRunSlot()
		defer func() {
			if r := recover(); r != nil {
				log.Printf("api: panic in host traceroute for target %s: %v", target.ID, r)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), tracerouteRunTimeout)
		defer cancel()
		run, _ := poller.HostTracerouteRun(ctx, s.hostProbe, target)
		if run == nil {
			return
		}
		// Stored as an auto-captured traceroute is (poller.StoreTracerouteRun).
		if _, err := poller.StoreTracerouteRun(s.db, s.hub, s.cfg, run, time.Now()); err != nil {
			log.Printf("api: store traceroute run for target %s: %v", target.ID, err)
		}
	}()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "started"})
}
