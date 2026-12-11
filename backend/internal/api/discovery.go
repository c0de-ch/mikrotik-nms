package api

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// The network scans are device actions (relayed.go): they look at the
// network the devices are on, which only the instance that reads the devices
// is on — asked on a central whose edge runs its actions, they run there.
// Both take longer than a request is given otherwise, so each names its time.
const (
	// mndpScanMax is the longest an MNDP scan listens.
	mndpScanMax = 30 * time.Second
	// deepScanMax bounds the deep scan's subnet sweep.
	deepScanMax = 60 * time.Second
	// mndpScanTime and deepScanTime are what the two requests may take: the
	// scan, and a little for what is around it.
	mndpScanTime = mndpScanMax + 5*time.Second
	deepScanTime = deepScanMax + 5*time.Second
)

// CodeScanRunning: a scan of the kind asked for is running on the instance
// that scans; Retry-After says how long it may still take.
const CodeScanRunning = "scan_running"

// scanSlot lets one scan of its kind run at a time on this instance. A scan
// cannot be called back once it runs, and on an edge it holds one of the few
// slots in which the edge runs its central's device actions for all of its
// time — also when central has stopped waiting for it. So a second scan is
// refused at once instead of waiting: otherwise anyone allowed to scan could
// tie up every action the edge runs, admins' included.
type scanSlot struct {
	mu    sync.Mutex
	busy  bool
	until time.Time // when the running scan is to have ended
}

// take reserves the slot for a scan that ends by until. When a scan runs
// already it reports how long that one may still take (a second at least).
func (sl *scanSlot) take(now, until time.Time) (wait time.Duration, ok bool) {
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if sl.busy {
		return max(sl.until.Sub(now), time.Second), false
	}
	sl.busy, sl.until = true, until
	return 0, true
}

// release frees the slot once its scan has ended, however it ended.
func (sl *scanSlot) release() {
	sl.mu.Lock()
	sl.busy = false
	sl.mu.Unlock()
}

// writeScanRunning answers a scan refused because one of its kind runs.
func writeScanRunning(w http.ResponseWriter, what string, wait time.Duration) {
	secs := int(math.Ceil(wait.Seconds()))
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeErrorCode(w, http.StatusTooManyRequests, CodeScanRunning,
		what+" is running on the instance that reads the devices: try again in "+strconv.Itoa(secs)+" s")
}

func (s *Server) handleDiscoverDevices(w http.ResponseWriter, r *http.Request) {
	durationSec := 10
	if v := r.URL.Query().Get("duration"); v != "" {
		if d, err := strconv.Atoi(v); err == nil && d >= 1 && d <= int(mndpScanMax/time.Second) {
			durationSec = d
		}
	}
	duration := time.Duration(durationSec) * time.Second

	now := time.Now()
	if wait, ok := s.mndpScan.take(now, now.Add(duration)); !ok {
		writeScanRunning(w, "An MNDP scan", wait)
		return
	}
	defer s.mndpScan.release()
	scan := s.scanMNDP
	if scan == nil {
		scan = routeros.ScanMNDP
	}
	devices, err := scan(duration)
	if err != nil {
		if writeDialPolicyError(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "discovery failed: "+err.Error())
		return
	}
	if devices == nil {
		devices = []routeros.DiscoveredDevice{}
	}

	writeJSON(w, http.StatusOK, devices)
}

// DeepDiscoveredDevice is a single result of the deep scan: a device found
// either as an unmanaged neighbor of a managed device, via a subnet port-scan,
// or both.
type DeepDiscoveredDevice struct {
	Address   string `json:"address"`
	MAC       string `json:"mac"`
	Identity  string `json:"identity"`
	Platform  string `json:"platform"`
	Board     string `json:"board"`
	Version   string `json:"version"`
	Source    string `json:"source"` // "neighbor" | "port-scan" | "both"
	OpenPorts []int  `json:"open_ports"`
	SeenFrom  string `json:"seen_from"` // identity of the managed device that saw it as neighbor
}

// deepScanPorts are the RouterOS API + WinBox ports probed by the subnet sweep.
var deepScanPorts = []int{8728, 8729, 8291}

// handleDeepScan performs deep device discovery. It merges two sources:
//   - unmanaged neighbors (devices seen via /ip/neighbor by a managed device
//     but not themselves managed)
//   - an optional subnet port-scan of the supplied cidr
//
// Results are deduplicated by address; a device present in both sources is
// reported with Source "both", keeping the richer neighbor metadata plus the
// scanned open ports.
func (s *Server) handleDeepScan(w http.ResponseWriter, r *http.Request) {
	// A sweep, one at a time (scanSlot); the database part alone is not a
	// scan.
	cidr := r.URL.Query().Get("cidr")
	if cidr != "" {
		now := time.Now()
		if wait, ok := s.sweepScan.take(now, now.Add(deepScanMax)); !ok {
			writeScanRunning(w, "A subnet sweep", wait)
			return
		}
		defer s.sweepScan.release()
	}
	ctx, cancel := context.WithTimeout(r.Context(), deepScanMax)
	defer cancel()

	merged := make(map[string]*DeepDiscoveredDevice)

	// 1. Unmanaged neighbors from the DB.
	neighbors, err := queries.ListUnmanagedNeighbors(s.db)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load unmanaged neighbors: "+err.Error())
		return
	}
	for _, n := range neighbors {
		merged[n.NeighborAddress] = &DeepDiscoveredDevice{
			Address:  n.NeighborAddress,
			MAC:      n.NeighborMAC,
			Identity: n.NeighborIdentity,
			Platform: n.NeighborPlatform,
			Board:    n.NeighborBoard,
			Version:  n.NeighborVersion,
			Source:   "neighbor",
			SeenFrom: n.SeenFromIdentity,
		}
	}

	// 2. Optional subnet port-scan.
	if cidr != "" {
		sweep := s.scanSubnet
		if sweep == nil {
			sweep = routeros.ScanSubnet
		}
		scanned, err := sweep(ctx, cidr, deepScanPorts, 800*time.Millisecond, 64)
		if err != nil {
			if writeDialPolicyError(w, err) {
				return
			}
			writeError(w, http.StatusBadRequest, "subnet scan failed: "+err.Error())
			return
		}
		for _, res := range scanned {
			if existing, ok := merged[res.Address]; ok {
				existing.Source = "both"
				existing.OpenPorts = res.OpenPorts
			} else {
				merged[res.Address] = &DeepDiscoveredDevice{
					Address:   res.Address,
					Source:    "port-scan",
					OpenPorts: res.OpenPorts,
				}
			}
		}
	}

	out := make([]DeepDiscoveredDevice, 0, len(merged))
	for _, d := range merged {
		out = append(out, *d)
	}

	writeJSON(w, http.StatusOK, out)
}
