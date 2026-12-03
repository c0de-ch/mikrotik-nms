package api

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devsched"
	"github.com/mikrotik-nms/backend/internal/poller"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// deviceLink is the link of an on-demand read of deviceID: s.link, or the
// pooled session when none was wired. nil = no session now.
func (s *Server) deviceLink(ctx context.Context, deviceID string) routeros.Runner {
	if s.link != nil {
		return s.link(ctx, deviceID)
	}
	return routeros.PoolExec{Pool: s.pool}.Device(ctx, deviceID)
}

// slowHold reserves deviceID's slow lane for work of kind: s.slow, or a lane
// that lets everything through when none was wired.
func (s *Server) slowHold(deviceID string, kind devsched.SlowKind) (poller.SlowHold, error) {
	if s.slow != nil {
		return s.slow(deviceID, kind)
	}
	return poller.OpenLane(deviceID, kind)
}

// slowGate is slowHold for the work of one session: it returns the release.
func (s *Server) slowGate(deviceID string, kind devsched.SlowKind) (func(), error) {
	hold, err := s.slowHold(deviceID, kind)
	if err != nil {
		return nil, err
	}
	return hold.Release, nil
}

// writeErrorCode is writeError with a machine-readable code next to the
// message.
func writeErrorCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

// Codes of the 429 an on-demand device read answers when the per-device
// scheduler does not let it through (MIKROTIK_NMS_DEVSCHED=on).
const (
	// CodeDeviceBusy: the device's command budget has no room for it now;
	// Retry-After says when it will.
	CodeDeviceBusy = "device_busy"
	// CodeDeviceProtected: protect mode has backed off from the device.
	CodeDeviceProtected = "device_protected"
)

// writeSchedRefusal maps a read the per-device scheduler refused to 429 —
// device_busy with Retry-After when the device's budget is used up (or the
// read could not have started in time), device_protected while protect mode
// backs off from it — and reports whether err was one. Nothing was sent to
// the device in either case.
func writeSchedRefusal(w http.ResponseWriter, err error) bool {
	var busy *devsched.BusyError
	switch {
	case err == nil:
		return false
	case errors.As(err, &busy):
		seconds := max(1, int(math.Ceil(busy.RetryAfter.Seconds())))
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		msg := "the device's command budget is used up for now — the NMS keeps it from being overloaded; try again shortly"
		if busy.Why != "" {
			// One of the slow lane's limits, not the budget: say which, and
			// when — it can be half an hour.
			msg = "not started: " + busy.Why + " — try again in " + retryIn(seconds)
		}
		writeErrorCode(w, http.StatusTooManyRequests, CodeDeviceBusy, msg)
		return true
	case errors.Is(err, devsched.ErrStale):
		w.Header().Set("Retry-After", "10")
		writeErrorCode(w, http.StatusTooManyRequests, CodeDeviceBusy,
			"the device is busy with the NMS's other reads — try again shortly")
		return true
	case devsched.IsProtected(err):
		writeErrorCode(w, http.StatusTooManyRequests, CodeDeviceProtected,
			"the NMS is backing off from this device (protect mode) — try again once it has recovered")
		return true
	}
	return false
}

// retryIn words a wait of seconds for a person: seconds up to a minute and a
// half, whole minutes (rounded up) beyond.
func retryIn(seconds int) string {
	if seconds < 90 {
		return strconv.Itoa(seconds) + " s"
	}
	return strconv.Itoa((seconds+59)/60) + " min"
}

func decodeJSON(r *http.Request, v interface{}) error {
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}

// writeDialPolicyError maps a refused device dial to its HTTP status — 503
// while polling is off on this instance (MIKROTIK_NMS_POLLERS=off), 403 when
// the target lies outside MIKROTIK_NMS_ALLOWED_TARGET_CIDRS, 409 for a TLS
// device without a pinned certificate fingerprint — and reports
// whether err was one of those. Anything else (nil included) is the caller's
// to handle, so handlers can write `if writeDialPolicyError(w, err) { return }`
// ahead of their usual error path.
func writeDialPolicyError(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, routeros.ErrPollersOff):
		writeError(w, http.StatusServiceUnavailable,
			"polling is off on this instance (MIKROTIK_NMS_POLLERS=off) — devices are not contacted")
		return true
	case errors.Is(err, routeros.ErrTargetNotAllowed):
		writeError(w, http.StatusForbidden, err.Error())
		return true
	case errors.Is(err, routeros.ErrPinMissing):
		// The device is set to API-TLS and nobody has said which
		// certificate is its own: nothing was sent to it.
		writeError(w, http.StatusConflict, err.Error())
		return true
	}
	return false
}

// writeTLSPinMissing refuses an on-demand action on a device that is set to
// API-TLS and has no pinned certificate fingerprint — 409 with what to do —
// and reports whether it did. The dial itself would refuse too
// (routeros.ErrPinMissing); checking up front tells the caller why, instead
// of "no connection yet" or a failed sample minutes later.
func writeTLSPinMissing(w http.ResponseWriter, dev *queries.Device) bool {
	if dev == nil || !dev.UseTLS || dev.PinCertSHA256 != "" {
		return false
	}
	return writeDialPolicyError(w, routeros.ErrPinMissing)
}

// writePollingPaused refuses an on-demand device action while an admin pause
// of the device's polling is in force — 409 "polling paused until <RFC 3339
// time>" — and reports whether it did, so handlers can write
// `if s.writePollingPaused(w, id) { return }` ahead of reaching the device.
// A pause means only the liveness ping reaches the device; run-now actions
// honour it like the scheduled pollers (resume the device to act on it). An
// action on several devices (firmware) is refused when any of them is
// paused, naming that one. Work already running is not interrupted.
func (s *Server) writePollingPaused(w http.ResponseWriter, deviceIDs ...string) bool {
	now := time.Now()
	for _, id := range deviceIDs {
		until, paused := poller.PausedUntil(s.db, id, now)
		if !paused {
			continue
		}
		msg := "polling paused until " + until.Format(time.RFC3339)
		if len(deviceIDs) > 1 {
			name := id
			if d, err := queries.GetDevice(s.db, id); err == nil {
				name = deviceDisplayName(*d)
			}
			msg = name + ": " + msg
		}
		writeError(w, http.StatusConflict, msg)
		return true
	}
	return false
}

// cadenceSource is the schedule staleness rules are judged by: the poller
// manager's when wired, else one built from the database and config (tests,
// tools) — the same class cadences and floors, without the manager's floor
// cache.
func (s *Server) cadenceSource() poller.CadenceSource {
	if s.cadence != nil {
		return s.cadence
	}
	return poller.NewCadence(s.db, s.cfg)
}

// pollersMode is the instance's MIKROTIK_NMS_POLLERS value ("local" or
// "off"); a Server built without a config (tests) reports off.
func (s *Server) pollersMode() string {
	if s.cfg == nil {
		return config.PollersOff
	}
	return s.cfg.PollersMode()
}
