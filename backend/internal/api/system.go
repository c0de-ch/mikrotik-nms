package api

import "net/http"

// handleSystemInfo reports instance-level facts about how this backend runs:
// the polling mode (MIKROTIK_NMS_POLLERS), the subnets it may reach
// (MIKROTIK_NMS_ALLOWED_TARGET_CIDRS) and where its host pings may go
// (MIKROTIK_NMS_PROBE_CIDRS). Authenticated, unlike /health, because the
// allow-lists name internal subnets.
func (s *Server) handleSystemInfo(w http.ResponseWriter, r *http.Request) {
	cidrs, probe := []string{}, []string{}
	if s.cfg != nil {
		cidrs, probe = s.cfg.AllowedTargetCIDRStrings(), s.cfg.ProbeCIDRStrings()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"instance_id":          instanceID,
		"pollers":              s.pollersMode(),
		"allowed_target_cidrs": cidrs,
		"probe_cidrs":          probe,
	})
}
