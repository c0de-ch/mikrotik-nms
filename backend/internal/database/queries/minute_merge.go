package queries

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// Additive minutes (ingest semantics v2, design 5.4). Under v1 a minute row
// is written once, when its minute is final, and a second write replaces the
// first (InsertPortStats1m, UpsertDeviceMinutes: INSERT OR REPLACE). Under v2
// a row may arrive in parts — what was read before a restart and the rest
// after it, two owners' shares around a transfer — and a part that finds its
// minute stored is merged into it, field by field, as edgeproto declares
// (PortMinuteMerges, DeviceMinuteMerges). The statements below are those
// merges in SQL; minute_merge_test.go holds them to edgeproto's
// PortMinute.Merge and DeviceMinute.Merge, part by part and in any order.
//
// Each is one INSERT … ON CONFLICT DO UPDATE per row: a write, so it can come
// first in a DEFERRED transaction, and every expression of the update reads
// the row as stored before it.
//
// A minute holds 60 seconds. A part that would push its minute's covered
// seconds above edgeproto.MaxCoveredSeconds is refused with a *CoverageError
// — and with it the whole call, which is all or none: the caller isolates
// the part (ingest's apply units quarantine it) and stores the others.

// CoverageError is a part of a minute that cannot be merged: with it the
// minute would be covered for more seconds than a minute has (a stepped
// clock, a part sent twice, a part for a minute ingest semantics v1 already
// wrote whole).
type CoverageError struct {
	Table     string // port_stats_1m or device_minutes
	Column    string // the seconds that overflow
	DeviceID  string
	Interface string // "" for a device-minute
	Minute    time.Time
	Seconds   int64 // what the column would add up to
}

func (e *CoverageError) Error() string {
	what := e.DeviceID
	if e.Interface != "" {
		what += " " + e.Interface
	}
	return fmt.Sprintf("%s of %s at %s would be %d s with this part, and a minute holds %d (%s)",
		e.Column, what, e.Minute.UTC().Format("2006-01-02 15:04"), e.Seconds, edgeproto.MinuteSeconds, e.Table)
}

// portMinuteMergeSQL builds the statement of MergePortMinutes.
func portMinuteMergeSQL() string {
	const old, part = "port_stats_1m", "excluded"
	// A stored row without covered seconds predates them (migration 029): it
	// was written once its minute was final, so it stands for the minute.
	covered := func(row string) string {
		return fmt.Sprintf(`COALESCE(%s.covered_s, %d)`, row, edgeproto.MinuteSeconds)
	}
	// A stored row without packet counts was written under v1: its packets
	// are its average rate over its covered seconds.
	packets := func(row, dir string) string {
		return fmt.Sprintf(`COALESCE(%[1]s.%[2]s_packets, %[1]s.%[2]s_pps_avg * %[3]s)`, row, dir, covered(row))
	}
	sum := func(col string) string { return fmt.Sprintf(`%s.%s + %s.%s`, old, col, part, col) }
	// A counter the interface does not carry is NULL: it adds nothing, and
	// two NULLs stay NULL.
	counter := func(col string) string {
		return fmt.Sprintf(`%[3]s = COALESCE(%[1]s.%[3]s + %[2]s.%[3]s, %[1]s.%[3]s, %[2]s.%[3]s)`, old, part, col)
	}
	coveredSum := covered(old) + ` + ` + covered(part)
	// edgeproto.PerSecond: sum / seconds to the nearest whole, over the whole
	// minute when no coverage is recorded.
	seconds := fmt.Sprintf(`(CASE WHEN %[1]s > 0 THEN %[1]s ELSE %[2]d END)`, coveredSum, edgeproto.MinuteSeconds)
	perSecond := func(total string) string {
		return fmt.Sprintf(`((%s) * 2 + %s) / (2 * %s)`, total, seconds, seconds)
	}

	set := []string{
		`rx_bytes = ` + sum("rx_bytes"),
		`tx_bytes = ` + sum("tx_bytes"),
		`rx_packets = ` + packets(old, "rx") + ` + ` + packets(part, "rx"),
		`tx_packets = ` + packets(old, "tx") + ` + ` + packets(part, "tx"),
		`samples = ` + sum("samples"),
		`covered_s = ` + coveredSum,
		counter("rx_drop"), counter("tx_drop"), counter("rx_error"), counter("tx_error"),
		counter("tx_queue_drop"), counter("link_downs"),
		fmt.Sprintf(`rx_bps_max = MAX(%s.rx_bps_max, %s.rx_bps_max)`, old, part),
		fmt.Sprintf(`tx_bps_max = MAX(%s.tx_bps_max, %s.tx_bps_max)`, old, part),
		`rx_bps_avg = ` + perSecond(`(`+sum("rx_bytes")+`) * 8`),
		`tx_bps_avg = ` + perSecond(`(`+sum("tx_bytes")+`) * 8`),
		`rx_pps_avg = ` + perSecond(packets(old, "rx")+` + `+packets(part, "rx")),
		`tx_pps_avg = ` + perSecond(packets(old, "tx")+` + `+packets(part, "tx")),
	}
	return `INSERT INTO port_stats_1m (` + portStatColumns + `, rx_packets, tx_packets)
		 SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		 WHERE EXISTS (SELECT 1 FROM devices WHERE id = ?)
		 ON CONFLICT(device_id, interface_name, bucket) DO UPDATE SET
		    ` + strings.Join(set, ",\n\t\t    ") + `
		 RETURNING covered_s`
}

// MergePortMinutes stores rows as parts of their minutes (ingest semantics
// v2), all or none: in a transaction of its own when db is the database, in
// the caller's otherwise. A part whose port-minute has no row yet becomes
// that row as it is — its sender's averages included. One that finds a row
// is merged into it as edgeproto.PortMinute.Merge says: bytes, packets,
// samples, covered seconds and the drop, error and link-down counts add up,
// the highest interval rate stands, and the averages are worked out anew
// from the sums. So the parts of a minute give the same row in whatever
// order they arrive, and — unlike InsertPortStats1m — a part stored twice
// counts twice: whoever sends it must not send it again once it is stored.
//
// A part that would make its minute covered for more than
// edgeproto.MaxCoveredSeconds fails the call with a *CoverageError. Buckets
// are truncated to the minute; the rows of a device that no longer exists
// are skipped.
func MergePortMinutes(db DBTX, rows []edgeproto.PortMinute) error {
	if len(rows) == 0 {
		return nil
	}
	return inOwnTx(db, func(db DBTX) error {
		stmt, err := db.Prepare(portMinuteMergeSQL())
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, r := range rows {
			minute := r.Minute.UTC().Truncate(time.Minute)
			var covered sql.NullInt64
			err := stmt.QueryRow(
				r.DeviceID, r.Interface, sqlTime(minute),
				r.RxBpsAvg, r.TxBpsAvg, r.RxBpsMax, r.TxBpsMax, r.RxBytes, r.TxBytes,
				r.RxPpsAvg, r.TxPpsAvg, r.Samples,
				r.RxDrop, r.TxDrop, r.RxError, r.TxError, r.TxQueueDrop, r.LinkDowns, r.CoveredSeconds,
				r.RxPackets, r.TxPackets,
				r.DeviceID,
			).Scan(&covered)
			if errors.Is(err, sql.ErrNoRows) {
				continue // the device is gone
			}
			if err != nil {
				return err
			}
			if covered.Int64 > edgeproto.MaxCoveredSeconds {
				return &CoverageError{Table: "port_stats_1m", Column: "covered_s", DeviceID: r.DeviceID,
					Interface: r.Interface, Minute: minute, Seconds: covered.Int64}
			}
		}
		return nil
	})
}

// gapRankSQL is edgeproto.GapRank of the gap reason expr: its place in
// edgeproto.GapReasons, an unknown reason after every known one, none last.
func gapRankSQL(expr string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `CASE COALESCE(%s, '')`, expr)
	for i, r := range edgeproto.GapReasons {
		fmt.Fprintf(&b, ` WHEN '%s' THEN %d`, r, i+1)
	}
	fmt.Fprintf(&b, ` WHEN '' THEN %d ELSE %d END`, edgeproto.GapRankNone, edgeproto.GapRankUnknown)
	return b.String()
}

// deviceMinuteMergeSQL builds the statement of MergeDeviceMinutes.
func deviceMinuteMergeSQL() string {
	const old, part = "device_minutes", "excluded"
	sum := func(col string) string { return fmt.Sprintf(`%[3]s = %[1]s.%[3]s + %[2]s.%[3]s`, old, part, col) }
	highest := func(col string) string {
		return fmt.Sprintf(`%[3]s = MAX(%[1]s.%[3]s, %[2]s.%[3]s)`, old, part, col)
	}
	// NULL is no value: the other's stands.
	optional := func(col, fn string) string {
		return fmt.Sprintf(`%[3]s = COALESCE(%[4]s(%[1]s.%[3]s, %[2]s.%[3]s), %[1]s.%[3]s, %[2]s.%[3]s)`, old, part, col, fn)
	}
	samples := fmt.Sprintf(`%s.cpu_samples + %s.cpu_samples`, old, part)
	// When each uptime was read, a row without a time before every time.
	oldAt := fmt.Sprintf(`COALESCE(%s.uptime_at, -1)`, old)
	partAt := fmt.Sprintf(`COALESCE(%s.uptime_at, -1)`, part)

	set := []string{
		sum("polled_s"), sum("tier0_ok"), sum("reachable_s"),
		highest("paused"), highest("protect_level"), highest("rebooted"),
		// No reason once a part covers the minute; else the first of the two
		// in edgeproto.GapReasons' order (of two that rank alike, the one that
		// sorts first).
		fmt.Sprintf(`gap_reason = CASE
		        WHEN %[1]s.polled_s + %[2]s.polled_s > 0 THEN NULL
		        WHEN %[3]s < %[4]s THEN %[1]s.gap_reason
		        WHEN %[4]s < %[3]s THEN %[2]s.gap_reason
		        ELSE MIN(%[1]s.gap_reason, %[2]s.gap_reason) END`,
			old, part, gapRankSQL(old+".gap_reason"), gapRankSQL(part+".gap_reason")),
		// cpu_sum and cpu_max are NULL while there is no sample.
		fmt.Sprintf(`cpu_sum = CASE WHEN %[3]s > 0 THEN COALESCE(%[1]s.cpu_sum, 0) + COALESCE(%[2]s.cpu_sum, 0) END`, old, part, samples),
		fmt.Sprintf(`cpu_max = CASE WHEN %[3]s > 0 THEN MAX(COALESCE(%[1]s.cpu_max, 0), COALESCE(%[2]s.cpu_max, 0)) END`, old, part, samples),
		`cpu_samples = ` + samples,
		optional("cpu_post", "MAX"),
		optional("free_memory_min", "MIN"),
		// The uptime read later; one never replaced by none; of two read in
		// the same second, the higher.
		fmt.Sprintf(`uptime_s = CASE
		        WHEN %[2]s.uptime_s IS NULL THEN %[1]s.uptime_s
		        WHEN %[1]s.uptime_s IS NULL THEN %[2]s.uptime_s
		        WHEN %[4]s > %[3]s THEN %[2]s.uptime_s
		        WHEN %[3]s > %[4]s THEN %[1]s.uptime_s
		        ELSE MAX(%[1]s.uptime_s, %[2]s.uptime_s) END`, old, part, oldAt, partAt),
		fmt.Sprintf(`uptime_at = CASE
		        WHEN %[2]s.uptime_s IS NULL THEN %[1]s.uptime_at
		        WHEN %[1]s.uptime_s IS NULL THEN %[2]s.uptime_at
		        ELSE NULLIF(MAX(%[3]s, %[4]s), -1) END`, old, part, oldAt, partAt),
		sum("nms_cmds"), sum("nms_wall_ms"), sum("nms_rows"), sum("nms_timeouts"), sum("nms_reconnects"),
	}
	return `INSERT INTO device_minutes (device_id, bucket, polled_s, tier0_ok, reachable_s, paused, protect_level, gap_reason,
		    cpu_sum, cpu_samples, cpu_max, cpu_post, free_memory_min, uptime_s, uptime_at, rebooted,
		    nms_cmds, nms_wall_ms, nms_rows, nms_timeouts, nms_reconnects)
		 SELECT ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		 WHERE EXISTS (SELECT 1 FROM devices WHERE id = ?)
		 ON CONFLICT(device_id, bucket) DO UPDATE SET
		    ` + strings.Join(set, ",\n\t\t    ") + `
		 RETURNING polled_s, reachable_s`
}

// MergeDeviceMinutes stores rows as parts of their device-minutes (ingest
// semantics v2), all or none: in a transaction of its own when db is the
// database, in the caller's otherwise. A part whose device-minute has no row
// yet becomes that row; one that finds a row is merged into it as
// edgeproto.DeviceMinute.Merge says: the seconds, reads, CPU samples and NMS
// self-metrics add up, the highest protect level, CPU sample and post-poll
// sample and the lowest free memory stand, the minute was paused or saw a
// reboot if either part did, the uptime read later stands, and the minute
// is a gap only while no part covers it. As with MergePortMinutes the order
// of the parts does not matter, and a part stored twice counts twice.
//
// An uptime whose part does not say when it was read (UptimeAt zero) was
// read at observedAt; with that zero too it is older than any that says. A
// part that would make its minute polled or reachable for more than
// edgeproto.MaxCoveredSeconds fails the call with a *CoverageError. Buckets
// are truncated to the minute; the rows of a device that no longer exists
// are skipped.
func MergeDeviceMinutes(db DBTX, rows []edgeproto.DeviceMinute, observedAt time.Time) error {
	if len(rows) == 0 {
		return nil
	}
	return inOwnTx(db, func(db DBTX) error {
		stmt, err := db.Prepare(deviceMinuteMergeSQL())
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, r := range rows {
			sampled := r.CPUSamples > 0
			var uptimeAt any
			if r.UptimeSeconds != nil {
				at := r.UptimeAt
				if at.IsZero() {
					at = observedAt
				}
				if !at.IsZero() {
					uptimeAt = at.Unix()
				}
			}
			minute := r.Minute.UTC().Truncate(time.Minute)
			var polled, reachable int64
			err := stmt.QueryRow(
				r.DeviceID, minute.Unix(), r.PolledSeconds, r.Tier0OK, r.ReachableSeconds,
				boolInt(r.Paused), r.ProtectLevel, r.GapReason,
				nullIf(sampled, r.CPUSum), r.CPUSamples, nullIf(sampled, r.CPUMax), r.CPUPost, r.FreeMemoryMin,
				r.UptimeSeconds, uptimeAt, boolInt(r.Rebooted),
				r.NMSCmds, r.NMSWallMs, r.NMSRows, r.NMSTimeouts, r.NMSReconnects,
				r.DeviceID,
			).Scan(&polled, &reachable)
			if errors.Is(err, sql.ErrNoRows) {
				continue // the device is gone
			}
			if err != nil {
				return err
			}
			for _, c := range []struct {
				column  string
				seconds int64
			}{{"polled_s", polled}, {"reachable_s", reachable}} {
				if c.seconds > edgeproto.MaxCoveredSeconds {
					return &CoverageError{Table: "device_minutes", Column: c.column, DeviceID: r.DeviceID,
						Minute: minute, Seconds: c.seconds}
				}
			}
		}
		return nil
	})
}
