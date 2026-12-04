package alerts

import (
	"database/sql"
	"fmt"
	"sort"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
)

// CurrentWithin is how old the newest record of an edge may be for
// central's picture of that edge to count as current. An edge reports the
// reachability of every device each half minute, so a stream that is alive
// and keeping up is never this far behind; one that is — the edge is silent,
// or central is working through what the edge kept while central was away —
// shows the past.
const CurrentWithin = 2 * time.Minute

// FedBy is the gate of a central that judges its rules from what the named
// edges send it: the picture is current while the records of every one of
// them that has sent anything reach to within CurrentWithin of now
// (edge_streams.observed_through, the newest of the edge's streams). An edge
// that has never sent is not waited for — nothing of it is stored to judge —
// but with no edge sending at all there is nothing current to judge either.
func FedBy(db *sql.DB, edges []string) Gate {
	names := append([]string(nil), edges...)
	sort.Strings(names)
	return func(now time.Time) (bool, string) {
		streams, err := queries.ListEdgeStreams(db)
		if err != nil {
			return false, "the edges' streams cannot be read"
		}
		heard := make(map[string]bool)
		through := make(map[string]time.Time)
		for _, s := range streams {
			heard[s.EdgeID] = true
			if s.ObservedThrough.After(through[s.EdgeID]) {
				through[s.EdgeID] = s.ObservedThrough
			}
		}
		sending := false
		for _, edge := range names {
			if !heard[edge] {
				continue
			}
			sending = true
			at := through[edge]
			if at.IsZero() {
				return false, fmt.Sprintf("edge %s has sent nothing since this release was started", edge)
			}
			if behind := now.Sub(at); behind > CurrentWithin {
				return false, fmt.Sprintf("the records of edge %s end %s ago", edge, roughly(behind))
			}
		}
		if !sending {
			return false, "no edge has sent anything yet"
		}
		return true, ""
	}
}

// roughly is a duration as an operator reads it: 3 min, 2 h 5 min, 3 d 4 h.
func roughly(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%d d %d h", int(d.Hours())/24, int(d.Hours())%24)
	}
}
