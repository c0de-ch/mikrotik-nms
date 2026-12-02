package poller

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
)

// staleReads is how many of its own reads a row may miss before it is
// pruned as gone from the device.
const staleReads = 3

// minStaleRowAge is the shortest a row outlives its device's last report: the
// fleet-wide window the prunes used before per-device cadences. Three reads
// of a C3 router are only minutes, and a device that reboots or drops off for
// a few minutes — the moment an operator opens the network-health page or the
// VLAN matrix to look into it — must not vanish from them.
const minStaleRowAge = 30 * time.Minute

// staleAge is how old a row read every interval may get before the prune
// takes it as gone from the device.
func staleAge(interval time.Duration) time.Duration {
	return max(staleReads*interval, minStaleRowAge)
}

// pausedSeenKeep bounds how long the end of a pause is remembered: longer
// than any stale window.
const pausedSeenKeep = 24 * time.Hour

// healthPrune is the central job that drops the network-health rows of
// bridges, ports, VLANs and interfaces a device stopped reporting
// (centraljobs.JobNetworkHealthPrune): rows older than 3× that device's
// cadence for them, at least 30 min (staleAge), so a weak switch read every
// 15 min is not pruned on a router's clock. A paused device's rows are never
// pruned, and once its pause ends each tier gets a whole stale window to be
// read again before its rows count as gone: the rows are as old as the
// pause, and a first read that fails (no pooled connection yet, a session
// lost during the pause) must not wipe the device off the page.
//
// It reads and deletes only the database. The network-health loop triggers
// it once per floor interval, right after its visits; it is registered only
// on an instance that polls — with nothing reading the devices, every row
// would age past its window and the page of a copied database would empty.
type healthPrune struct {
	db      *sql.DB
	cadence CadenceSource
	// floor is the network-health floor interval at now: the port monitor
	// scans each device every max(floor, its counter cadence).
	floor func(now time.Time) time.Duration

	mu sync.Mutex
	// pausedSeen is when the job last found each device paused: after the
	// pause the device's rows are as old as the pause, and they get a stale
	// window from there to be read again.
	pausedSeen map[string]time.Time
}

func newHealthPrune(db *sql.DB, cadence CadenceSource, floor func(now time.Time) time.Duration) *healthPrune {
	return &healthPrune{db: db, cadence: cadence, floor: floor, pausedSeen: make(map[string]time.Time)}
}

// run is one pass at now. A device list that cannot be read is the job's
// error; a prune that fails is logged and the others go on.
func (p *healthPrune) run(_ context.Context, now time.Time) error {
	devices, err := queries.ListDevices(p.db)
	if err != nil {
		return fmt.Errorf("list devices: %w", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	active := make(map[string]bool, len(devices))
	for _, dev := range devices {
		active[dev.ID] = true
	}
	for id := range p.pausedSeen {
		if !active[id] {
			delete(p.pausedSeen, id)
		}
	}

	for _, dev := range devices {
		if frozen(p.cadence, dev, now) { // paused or protected: nothing ages
			p.pausedSeen[dev.ID] = now
			continue
		}
		resumed, wasPaused := p.pausedSeen[dev.ID]
		if wasPaused && now.Sub(resumed) > pausedSeenKeep {
			delete(p.pausedSeen, dev.ID)
			wasPaused = false
		}
		// prune reports whether rows read every iv may be pruned now.
		prune := func(iv time.Duration) bool {
			return iv > 0 && !(wasPaused && now.Sub(resumed) <= staleAge(iv))
		}
		if iv := p.cadence.Interval(dev, devclass.TierBridgePorts, now); prune(iv) {
			if err := queries.DeleteStaleBridgeRows(p.db, dev.ID, now.Add(-staleAge(iv))); err != nil {
				log.Printf("network health: stale bridge cleanup: %v", err)
			}
		}
		if iv := p.cadence.Interval(dev, devclass.TierBridgeVLAN, now); prune(iv) {
			if err := queries.DeleteStaleBridgeVLANs(p.db, dev.ID, now.Add(-staleAge(iv))); err != nil {
				log.Printf("network health: stale bridge vlan cleanup: %v", err)
			}
		}
		if iv := max(p.floor(now), p.cadence.Interval(dev, devclass.TierCounters, now)); prune(iv) {
			if err := queries.DeleteStaleInterfaceStates(p.db, dev.ID, now.Add(-staleAge(iv))); err != nil {
				log.Printf("network health: stale interface cleanup: %v", err)
			}
		}
	}
	return nil
}
