package edgehub

import (
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// Configuration: the other direction of the link. Central is where an admin
// edits the devices, their logins, the settings, the ping targets, the speed
// tests and the DNS servers; an edge that takes its configuration from
// central (MIKROTIK_NMS_EDGE_CONFIG=central there) asks for it every few
// seconds and brings its own tables to it.
//
//	GET /api/edge/v1/config?have=<revision>
//	Authorization: Bearer <the edge's token>
//
//	200 {"revision":"…","config":{…}}   the whole of it (edgeproto.ConfigAnswer)
//	304                                 the edge has this revision
//	409 {"error":"…"}                   central cannot say whose it is (below)
//	428 {"error":"…"}                   central holds nothing yet: the edge keeps its own
//
// It is always the whole configuration, a few dozen kilobytes: the edge
// compares it with what it has. Device logins travel as central stores them,
// encrypted at rest; central does not decrypt them to send them.
//
// One edge only: until devices are assigned to edges (the ownership tenure
// of M2's later steps), central has no way to say which devices are which
// edge's — two edges given the same list would both read every device. So
// with more than one edge configured it gives its configuration to none.

// ConfigPath is where an edge asks for its configuration.
const ConfigPath = "/api/edge/v1/config"

// ConfigAsked is what central knows of an edge's configuration: the last
// revision the edge said it has, and when it last asked.
type ConfigAsked struct {
	Edge string `json:"edge_id"`
	// Have is the revision the edge had applied when it last asked ("" =
	// none yet); Current the one central would give it now.
	Have    string    `json:"have"`
	Current string    `json:"current"`
	InSync  bool      `json:"in_sync"`
	AskedAt time.Time `json:"asked_at"`
}

// configLog remembers each edge's last question (in memory: it is gone with
// a restart, and back within seconds).
type configLog struct {
	mu    sync.Mutex
	asked map[string]ConfigAsked
}

func (l *configLog) note(a ConfigAsked) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.asked == nil {
		l.asked = map[string]ConfigAsked{}
	}
	l.asked[a.Edge] = a
}

// ConfigAsked lists what each edge that asks for its configuration last had,
// by edge. Empty while none has asked since the start.
func (h *Handler) ConfigAsked() []ConfigAsked {
	h.config.mu.Lock()
	defer h.config.mu.Unlock()
	out := make([]ConfigAsked, 0, len(h.config.asked))
	for _, a := range h.config.asked {
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b ConfigAsked) int { return strings.Compare(a.Edge, b.Edge) })
	return out
}

func (h *Handler) configuration(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		answer(w, http.StatusNotFound, Answer{Error: "this instance gives no configuration"})
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		answer(w, http.StatusMethodNotAllowed, Answer{Error: "the configuration is read"})
		return
	}
	edge := h.edgeOf(r)
	if edge == "" {
		answer(w, http.StatusUnauthorized, Answer{Error: "no edge has this token"})
		return
	}
	if len(h.tokens) > 1 {
		answer(w, http.StatusConflict, Answer{Error: "central takes records from more than one edge and cannot say yet " +
			"which devices are which edge's: it gives its configuration to none"})
		return
	}
	// A central that holds nothing has no word to give: an edge that took
	// its empty list would stop reading every device.
	switch empty, err := h.awaitsCopy(edge); {
	case err != nil:
		log.Printf("edgehub: is there a configuration to give edge %s: %v", edge, err)
		answer(w, http.StatusInternalServerError, Answer{Error: "the configuration could not be read; ask again"})
		return
	case empty:
		answer(w, http.StatusPreconditionRequired, Answer{Error: "central holds no devices: it starts from a copy of the " +
			"edge's database before it decides anything"})
		return
	}
	cfg, err := queries.ReadEdgeConfig(h.db)
	var revision string
	if err == nil {
		revision, err = cfg.Revision()
	}
	if err != nil {
		log.Printf("edgehub: the configuration for edge %s: %v", edge, err)
		answer(w, http.StatusInternalServerError, Answer{Error: "the configuration could not be read; ask again"})
		return
	}
	have := r.URL.Query().Get("have")
	if len(have) > 64 {
		have = ""
	}
	h.config.note(ConfigAsked{Edge: edge, Have: have, Current: revision, InSync: have == revision, AskedAt: h.now().UTC()})
	if have == revision {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	// It carries logins (encrypted): nothing on the way keeps it.
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(edgeproto.ConfigAnswer{Revision: revision, Config: cfg})
}
