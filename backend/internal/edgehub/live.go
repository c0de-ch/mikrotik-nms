package edgehub

import (
	"encoding/json"
	"net/http"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// Live data: what an edge has that is never stored — the port rates of the
// moment, which the map's link rates, the port grid and the top talkers are
// served from. An instance that reads the devices has them in its
// collector's memory; central is sent the latest and keeps it in its own.
//
//	PUT /api/edge/v1/live/ports     edgeproto.LivePorts (gzip allowed)
//	    204                         kept in place of what the edge sent before
//
// Nothing is queued and nothing is acknowledged beyond the status: a
// snapshot that does not arrive is replaced by the next.

// LivePortsPath is where an edge puts its live port snapshot.
const LivePortsPath = "/api/edge/v1/live/ports"

// LiveSink takes what an edge sends live (poller.RemotePorts).
type LiveSink interface {
	PutPorts(edge string, live edgeproto.LivePorts)
}

// UseLive hands the live snapshots edges send to sink.
func (h *Handler) UseLive(sink LiveSink) *Handler {
	h.live = sink
	return h
}

func (h *Handler) livePorts(w http.ResponseWriter, r *http.Request) {
	if h.live == nil {
		answer(w, http.StatusNotFound, Answer{Error: "this instance takes no live data"})
		return
	}
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", http.MethodPut)
		answer(w, http.StatusMethodNotAllowed, Answer{Error: "a live snapshot is put"})
		return
	}
	edge := h.edgeOf(r)
	if edge == "" {
		answer(w, http.StatusUnauthorized, Answer{Error: "no edge has this token"})
		return
	}
	raw, status, err := readBody(w, r)
	if err != nil {
		answer(w, status, Answer{Error: err.Error()})
		return
	}
	var live edgeproto.LivePorts
	if err := json.Unmarshal(raw, &live); err != nil {
		answer(w, http.StatusBadRequest, Answer{Error: "the body is no live snapshot"})
		return
	}
	h.live.PutPorts(edge, live)
	w.WriteHeader(http.StatusNoContent)
}
