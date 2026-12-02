package poller

import (
	"database/sql"
	"strconv"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
)

// The database side of the port-stats collector, which itself reads through
// its ConfigSource: the interval settings as the API and the retention read
// them, and which FDB rows are current.

// settingIntClamped reads an integer app_setting, clamped to lo..hi. A missing
// or non-numeric value yields def.
func settingIntClamped(db *sql.DB, key string, def, lo, hi int) int {
	if db == nil {
		return def
	}
	v, err := queries.GetSetting(db, key)
	if err != nil {
		return def
	}
	return intClamped(v, def, lo, hi)
}

// intClamped is the integer v, clamped to lo..hi; def when v is no integer.
func intClamped(v string, def, lo, hi int) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return min(max(n, lo), hi)
}

// PortStatsInterval is the counter poll period: port_stats_interval seconds
// (default 15, clamp 5..300). Re-read every call.
func PortStatsInterval(db *sql.DB) time.Duration {
	return time.Duration(settingIntClamped(db, "port_stats_interval", 15, 5, 300)) * time.Second
}

// portStatsIntervalOf is PortStatsInterval of the stored value v.
func portStatsIntervalOf(v string) time.Duration {
	return time.Duration(intClamped(v, 15, 5, 300)) * time.Second
}

// PortHostsInterval is the FDB dump period: port_hosts_interval seconds
// (default 300, clamp 60..3600). Re-read every call.
func PortHostsInterval(db *sql.DB) time.Duration {
	return time.Duration(settingIntClamped(db, "port_hosts_interval", 300, 60, 3600)) * time.Second
}

// minPortHostsWindow is the shortest a device's FDB rows stay current.
const minPortHostsWindow = 15 * time.Minute

// portHostsWindow is how long dev's FDB rows count as current: three of its
// dump intervals (its class cadence floored by port_hosts_interval), at least
// 15 min.
func portHostsWindow(cs CadenceSource, dev queries.Device, now time.Time) time.Duration {
	return max(3*cs.Interval(dev, devclass.TierBridgeHosts, now), minPortHostsWindow)
}

// portHostsCutoffs is, per device, the oldest last_seen of an FDB row that is
// current at now: now minus the device's window — or, while the device is
// paused or protected, its newest dump minus the window, so the rows do not
// age meanwhile. Devices without a known dump time are cut at now − window.
func portHostsCutoffs(cs CadenceSource, devices []queries.Device, newest map[string]time.Time, now time.Time) map[string]time.Time {
	cut := make(map[string]time.Time, len(devices))
	for _, d := range devices {
		anchor := now
		if last, ok := newest[d.ID]; ok && frozen(cs, d, now) {
			anchor = last
		}
		cut[d.ID] = anchor.Add(-portHostsWindow(cs, d, now))
	}
	return cut
}

// earliest is the oldest of cutoffs (now when there are none).
func earliest(cutoffs map[string]time.Time, now time.Time) time.Time {
	oldest := now
	for _, t := range cutoffs {
		if t.Before(oldest) {
			oldest = t
		}
	}
	return oldest
}

// FreshPortHosts returns the port_hosts rows current at now, judged per
// device: seen within three of the device's own dump intervals (at least
// 15 min), and for a paused device within that window of its newest dump —
// a fleet-wide window would call a weak switch's rows (dumped every 15 min)
// stale between dumps and age a paused device's rows away. Rows of devices
// no longer managed are dropped. cs nil = the fleet-wide schedule.
func FreshPortHosts(db *sql.DB, cs CadenceSource, now time.Time) ([]queries.PortHost, error) {
	if cs == nil {
		cs = newFleetCadence(db)
	}
	devices, err := queries.ListDevices(db)
	if err != nil {
		return nil, err
	}
	newest, err := queries.LatestPortHostsDumps(db)
	if err != nil {
		return nil, err
	}
	cut := portHostsCutoffs(cs, devices, newest, now)
	rows, err := queries.ListPortHosts(db, earliest(cut, now), "")
	if err != nil {
		return nil, err
	}
	out := rows[:0]
	for _, h := range rows {
		if c, ok := cut[h.DeviceID]; ok && !h.LastSeen.Before(c) {
			out = append(out, h)
		}
	}
	return out, nil
}
