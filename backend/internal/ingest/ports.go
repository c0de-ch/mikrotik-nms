package ingest

import (
	"database/sql"
	"fmt"
	"log"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// ApplyInterfacesSeen applies a device's interface inventory changes
// (edgeproto.KindInterfacesSeen; queries.SyncInterfaces): every row in
// Upserts is inserted or updated (last_updated stamped at), then, when
// Keep is not empty, the device's rows of any other name are deleted.
func ApplyInterfacesSeen(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) error {
	s, ok := o.Body.(edgeproto.InterfacesSeen)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.InterfacesSeen", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" {
		return fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	upserts := make([]queries.Interface, 0, len(s.Upserts))
	for _, i := range s.Upserts {
		mtu := i.MTU
		upserts = append(upserts, queries.Interface{
			ID: o.Subject + ":" + i.Name, DeviceID: o.Subject, Name: i.Name, Type: i.Type,
			MACAddress: i.MAC, MTU: &mtu, Running: i.Running, Disabled: i.Disabled, Comment: i.Comment,
		})
	}
	pruned, err := queries.SyncInterfaces(tx, o.Subject, upserts, s.Keep, at)
	if err != nil {
		return fmt.Errorf("ingest: interfaces of %s: %w", o.Subject, err)
	}
	if pruned > 0 {
		log.Printf("ingest: pruned %d stale interfaces of %s", pruned, o.Subject)
	}
	return nil
}

// ApplyPortMinutesSeen stores the port counters of the minutes a flush made
// final (edgeproto.KindPortMinutesSeen), the rows of a device that is gone
// skipped. Under ingest semantics v1 (at is the database's clock) a minute
// already stored is replaced (queries.InsertPortStats1m: INSERT OR REPLACE).
// Under v2 the rows are parts of their minutes: one that finds its minute
// stored is merged into it, field by field as edgeproto.PortMinuteMerges
// declares (queries.MergePortMinutes) — so a part must reach this function
// once: applied twice, it counts twice.
func ApplyPortMinutesSeen(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) error {
	s, ok := o.Body.(edgeproto.PortMinutesSeen)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.PortMinutesSeen", o.Kind, o.Subject, o.Body)
	}
	if at.Observed() {
		if err := queries.MergePortMinutes(tx, s.Rows); err != nil {
			return fmt.Errorf("ingest: %d port minutes: %w", len(s.Rows), err)
		}
		return nil
	}
	rows := make([]queries.PortStatRow, 0, len(s.Rows))
	for _, m := range s.Rows {
		rows = append(rows, PortStatRow(m))
	}
	if err := queries.InsertPortStats1m(tx, rows); err != nil {
		return fmt.Errorf("ingest: %d port minutes: %w", len(rows), err)
	}
	return nil
}

// PortStatRow is m as port_stats_1m stores it.
func PortStatRow(m edgeproto.PortMinute) queries.PortStatRow {
	return queries.PortStatRow{
		DeviceID: m.DeviceID, InterfaceName: m.Interface, Bucket: m.Minute,
		RxBpsAvg: m.RxBpsAvg, TxBpsAvg: m.TxBpsAvg, RxBpsMax: m.RxBpsMax, TxBpsMax: m.TxBpsMax,
		RxBytes: m.RxBytes, TxBytes: m.TxBytes, RxPpsAvg: m.RxPpsAvg, TxPpsAvg: m.TxPpsAvg,
		Samples: m.Samples,
		RxDrop:  nullInt(m.RxDrop), TxDrop: nullInt(m.TxDrop), RxError: nullInt(m.RxError), TxError: nullInt(m.TxError),
		TxQueueDrop: nullInt(m.TxQueueDrop), LinkDowns: nullInt(m.LinkDowns),
		CoveredS: sql.NullInt64{Int64: m.CoveredSeconds, Valid: true},
	}
}

// ApplyDeviceMinutesSeen stores the device-minutes a flush made final
// (edgeproto.KindDeviceMinutesSeen), the rows of a device that is gone
// skipped. Under ingest semantics v1 a minute already stored is replaced
// (queries.UpsertDeviceMinutes); under v2 the rows are parts of their
// minutes, merged into what is stored as edgeproto.DeviceMinuteMerges
// declares (queries.MergeDeviceMinutes) — an uptime whose row does not say
// when it was read counts as read at the observation's time.
func ApplyDeviceMinutesSeen(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) error {
	s, ok := o.Body.(edgeproto.DeviceMinutesSeen)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.DeviceMinutesSeen", o.Kind, o.Subject, o.Body)
	}
	if at.Observed() {
		if err := queries.MergeDeviceMinutes(tx, s.Rows, at.Time()); err != nil {
			return fmt.Errorf("ingest: %d device-minutes: %w", len(s.Rows), err)
		}
		return nil
	}
	rows := make([]queries.DeviceMinute, 0, len(s.Rows))
	for _, m := range s.Rows {
		rows = append(rows, DeviceMinuteRow(m))
	}
	if err := queries.UpsertDeviceMinutes(tx, rows); err != nil {
		return fmt.Errorf("ingest: %d device-minutes: %w", len(rows), err)
	}
	return nil
}

// DeviceMinuteRow is m as device_minutes stores it.
func DeviceMinuteRow(m edgeproto.DeviceMinute) queries.DeviceMinute {
	return queries.DeviceMinute{
		DeviceID: m.DeviceID, Bucket: m.Minute,
		PolledS: m.PolledSeconds, Tier0OK: m.Tier0OK, ReachableS: m.ReachableSeconds,
		Paused: m.Paused, ProtectLevel: m.ProtectLevel, GapReason: m.GapReason,
		CPUSum: m.CPUSum, CPUSamples: m.CPUSamples, CPUMax: m.CPUMax,
		CPUPost: nullInt(m.CPUPost), FreeMemoryMin: nullInt(m.FreeMemoryMin), UptimeS: nullInt(m.UptimeSeconds),
		Rebooted: m.Rebooted,
		NMSCmds:  m.NMSCmds, NMSWallMs: m.NMSWallMs, NMSRows: m.NMSRows,
		NMSTimeouts: m.NMSTimeouts, NMSReconnects: m.NMSReconnects,
	}
}

// nullInt is v as a nullable column: NULL for nil.
func nullInt(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}
