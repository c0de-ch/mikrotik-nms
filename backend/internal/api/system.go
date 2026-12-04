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
	where, _, _ := s.deviceActions()
	writeJSON(w, http.StatusOK, map[string]any{
		"instance_id":          instanceID,
		"pollers":              s.pollersMode(),
		"allowed_target_cidrs": cidrs,
		"probe_cidrs":          probe,
		"edge_link":            s.edgeLink(),
		// Where a device action asked here runs: "here", on the "edge" that
		// reads the devices for this instance, or "none".
		"device_actions": where,
	})
}

// edgeLink is where the edge link stands, as this database has it: on an
// edge its outbox — how far central has confirmed it and what still waits —
// and, where it takes its configuration from central, which revision it has
// (config: from_central, revision, applied_at); on central the streams it
// has taken, each with how far it is applied, how long ago it last moved
// (age_seconds: what the UI's banner goes by) and how recent the records
// are it has brought (observed_through, behind_seconds: what the alert rules
// wait for), and what the edge that takes
// its configuration from it last had (config_given: have, current, in_sync,
// age_seconds since it asked), and the edge that runs the device actions
// asked on central (actions: edge_id, connected).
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
			entry := map[string]any{"edge_id": st.EdgeID, "epoch": st.Epoch, "applied_seq": st.AppliedSeq,
				"updated_at": st.UpdatedAt, "age_seconds": max(int64(time.Since(st.UpdatedAt).Seconds()), 0)}
			// How recent the picture is: when the newest record applied
			// was read on the edge. Absent until a record says.
			if !st.ObservedThrough.IsZero() {
				entry["observed_through"] = st.ObservedThrough
				entry["behind_seconds"] = max(int64(time.Since(st.ObservedThrough).Seconds()), 0)
			}
			list = append(list, entry)
		}
		out["streams"] = list
	}
	// Where this instance's configuration is decided, once it has followed
	// central: the revision of central's it was last brought to.
	if revision, at, ok, err := queries.EdgeConfigState(s.db); err == nil && ok {
		out["config"] = map[string]any{"revision": revision, "applied_at": at,
			"from_central": s.cfg != nil && s.cfg.ConfigFromCentral()}
	} else if s.cfg != nil && s.cfg.ConfigFromCentral() {
		out["config"] = map[string]any{"from_central": true}
	}
	// On central: whether the edge that takes its configuration from here
	// has the current one, and when it last asked.
	if s.edgeConfigAsked != nil {
		if asked := s.edgeConfigAsked(); len(asked) > 0 {
			list := make([]map[string]any, 0, len(asked))
			for _, a := range asked {
				list = append(list, map[string]any{"edge_id": a.Edge, "have": a.Have, "current": a.Current, "in_sync": a.InSync,
					"asked_at": a.AskedAt, "age_seconds": max(int64(time.Since(a.AskedAt).Seconds()), 0)})
			}
			out["config_given"] = list
		}
	}
	// On central: the edge that runs the device actions asked here, and
	// whether it is asking for them now.
	if where, edge, connected := s.deviceActions(); where == ActionsOnEdge {
		out["actions"] = map[string]any{"edge_id": edge, "connected": connected}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
