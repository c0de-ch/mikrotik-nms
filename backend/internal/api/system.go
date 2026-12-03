package api

import (
	"net/http"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
)

// handleSystemInfo reports instance-level facts about how this backend runs:
// the polling mode (MIKROTIK_NMS_POLLERS), the subnets it may reach
// (MIKROTIK_NMS_ALLOWED_TARGET_CIDRS) and where its host pings may go
// (MIKROTIK_NMS_PROBE_CIDRS). Authenticated, unlike /health, because the
// allow-lists name internal subnets. And where the edge link stands
// (edge_link, see edgeLink).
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
		"edge_link":            s.edgeLink(),
	})
}

// edgeLink is where the edge link stands, as this database has it: on an
// edge its outbox — how far central has confirmed it and what still waits —,
// on central the streams it has taken, each with how far it is applied and
// how long ago it last moved (age_seconds: what the UI's banner goes by).
// nil for an instance that is neither (or when the tables cannot be read:
// the page it is on must not fail for it).
func (s *Server) edgeLink() map[string]any {
	out := map[string]any{}
	if meta, ok, err := queries.GetOutboxMeta(s.db); err == nil && ok {
		outbox := map[string]any{"edge_id": meta.EdgeID, "epoch": meta.Epoch, "acked_seq": meta.AckedSeq}
		if last, err := queries.OutboxLastSeq(s.db); err == nil {
			outbox["last_seq"] = last
		}
		if n, oldest, err := queries.OutboxPending(s.db); err == nil {
			outbox["pending"] = n
			if !oldest.IsZero() {
				outbox["oldest_pending"] = oldest
			}
		}
		if s.cfg != nil {
			outbox["keeping"] = s.cfg.EdgeOutboxEnabled()
			outbox["central_url"] = s.cfg.CentralURL
		}
		out["outbox"] = outbox
	}
	if streams, err := queries.ListEdgeStreams(s.db); err == nil && len(streams) > 0 {
		list := make([]map[string]any, 0, len(streams))
		for _, st := range streams {
			// age_seconds on this instance's clock: a browser's may differ.
			list = append(list, map[string]any{"edge_id": st.EdgeID, "epoch": st.Epoch, "applied_seq": st.AppliedSeq,
				"updated_at": st.UpdatedAt, "age_seconds": max(int64(time.Since(st.UpdatedAt).Seconds()), 0)})
		}
		out["streams"] = list
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
