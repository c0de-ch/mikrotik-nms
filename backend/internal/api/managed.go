package api

import "net/http"

// CodeManagedByCentral is the code of the 409 an instance that takes its
// configuration from central (MIKROTIK_NMS_EDGE_CONFIG=central) answers a
// change of that configuration with.
const CodeManagedByCentral = "managed_by_central"

// decidedHere lets a change of this instance's configuration — the devices
// and how they are reached, logged in to and polled, the settings, the ping
// targets, the speed tests, the DNS servers — through only where that
// configuration is this instance's own. An instance that takes it from
// central would lose the change within seconds, when central's next snapshot
// puts its own word back: it says so instead of taking it.
//
// What is not configuration stays: reading, run-now probes, audits,
// firmware actions, acknowledging events, purging history.
func (s *Server) decidedHere(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg != nil && s.cfg.ConfigFromCentral() {
			writeErrorCode(w, http.StatusConflict, CodeManagedByCentral,
				"this instance takes its devices and settings from central ("+s.cfg.CentralURL+"): change them there")
			return
		}
		next.ServeHTTP(w, r)
	})
}
