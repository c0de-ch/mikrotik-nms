package queries

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/edgeproto/edgeprototest"
)

func optional(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

// storedPortMinute reads a port_stats_1m row back as the record it stands
// for, every column as stored.
func storedPortMinute(t *testing.T, db *sql.DB, device, iface string, minute time.Time) edgeproto.PortMinute {
	t.Helper()
	m := edgeproto.PortMinute{DeviceID: device, Interface: iface, Minute: minute}
	var rxDrop, txDrop, rxErr, txErr, queue, downs, covered, rxPkts, txPkts sql.NullInt64
	err := db.QueryRow(`SELECT rx_bps_avg, tx_bps_avg, rx_bps_max, tx_bps_max, rx_bytes, tx_bytes, rx_pps_avg, tx_pps_avg, samples,
		        rx_drop, tx_drop, rx_error, tx_error, tx_queue_drop, link_downs, covered_s, rx_packets, tx_packets
		 FROM port_stats_1m WHERE device_id = ? AND interface_name = ? AND bucket = ?`, device, iface, sqlTime(minute)).
		Scan(&m.RxBpsAvg, &m.TxBpsAvg, &m.RxBpsMax, &m.TxBpsMax, &m.RxBytes, &m.TxBytes, &m.RxPpsAvg, &m.TxPpsAvg, &m.Samples,
			&rxDrop, &txDrop, &rxErr, &txErr, &queue, &downs, &covered, &rxPkts, &txPkts)
	if err != nil {
		t.Fatalf("read port minute %s/%s: %v", device, iface, err)
	}
	if !covered.Valid || !rxPkts.Valid || !txPkts.Valid {
		t.Fatalf("port minute %s/%s: covered_s %v, rx_packets %v, tx_packets %v — a merged row holds all three",
			device, iface, covered, rxPkts, txPkts)
	}
	m.RxDrop, m.TxDrop, m.RxError, m.TxError = optional(rxDrop), optional(txDrop), optional(rxErr), optional(txErr)
	m.TxQueueDrop, m.LinkDowns = optional(queue), optional(downs)
	m.CoveredSeconds, m.RxPackets, m.TxPackets = covered.Int64, rxPkts.Int64, txPkts.Int64
	return m
}

// storedDeviceMinute reads a device_minutes row back as the record it stands
// for, every column as stored (no cap on the seconds).
func storedDeviceMinute(t *testing.T, db *sql.DB, device string, minute time.Time) edgeproto.DeviceMinute {
	t.Helper()
	m := edgeproto.DeviceMinute{DeviceID: device, Minute: minute}
	var gap sql.NullString
	var cpuSum, cpuMax, cpuPost, freeMin, uptime, uptimeAt sql.NullInt64
	err := db.QueryRow(`SELECT polled_s, tier0_ok, reachable_s, paused, protect_level, gap_reason,
		        cpu_sum, cpu_samples, cpu_max, cpu_post, free_memory_min, uptime_s, uptime_at, rebooted,
		        nms_cmds, nms_wall_ms, nms_rows, nms_timeouts, nms_reconnects
		 FROM device_minutes WHERE device_id = ? AND bucket = ?`, device, minute.Unix()).
		Scan(&m.PolledSeconds, &m.Tier0OK, &m.ReachableSeconds, &m.Paused, &m.ProtectLevel, &gap,
			&cpuSum, &m.CPUSamples, &cpuMax, &cpuPost, &freeMin, &uptime, &uptimeAt, &m.Rebooted,
			&m.NMSCmds, &m.NMSWallMs, &m.NMSRows, &m.NMSTimeouts, &m.NMSReconnects)
	if err != nil {
		t.Fatalf("read device minute %s: %v", device, err)
	}
	if (m.CPUSamples > 0) != cpuSum.Valid || (m.CPUSamples > 0) != cpuMax.Valid {
		t.Fatalf("device minute %s: %d samples with cpu_sum %v and cpu_max %v — both are NULL exactly while there is no sample",
			device, m.CPUSamples, cpuSum, cpuMax)
	}
	if uptimeAt.Valid && !uptime.Valid {
		t.Fatalf("device minute %s: uptime_at %d without an uptime", device, uptimeAt.Int64)
	}
	m.GapReason = gap.String
	m.CPUSum, m.CPUMax = cpuSum.Int64, cpuMax.Int64
	m.CPUPost, m.FreeMemoryMin, m.UptimeSeconds = optional(cpuPost), optional(freeMin), optional(uptime)
	if uptimeAt.Valid {
		m.UptimeAt = time.Unix(uptimeAt.Int64, 0).UTC()
	}
	return m
}

func clearMinutes(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, table := range []string{"port_stats_1m", "device_minutes"} {
		if _, err := db.Exec(`DELETE FROM ` + table); err != nil {
			t.Fatal(err)
		}
	}
}

// The statement that merges a port-minute part into its stored row gives
// what edgeproto.PortMinute.Merge says — part by part, in any order, and when
// the parts of a minute come in one batch.
func TestMergePortMinutesIsTheDeclaredMerge(t *testing.T) {
	db := testDB(t)
	seedPortStatsDevice(t, db, "1")
	rng := rand.New(rand.NewSource(11))
	for round := 0; round < 60; round++ {
		parts := edgeprototest.PortMinuteParts(rng, "1", "ether1", 1+rng.Intn(edgeprototest.MaxParts))
		want := edgeprototest.MergedPort(parts)
		for order := 0; order < 3; order++ {
			clearMinutes(t, db)
			rng.Shuffle(len(parts), func(i, j int) { parts[i], parts[j] = parts[j], parts[i] })
			if order == 0 {
				// The parts of a minute in one batch.
				if err := MergePortMinutes(db, parts); err != nil {
					t.Fatalf("MergePortMinutes: %v", err)
				}
			} else {
				for _, p := range parts {
					if err := MergePortMinutes(db, []edgeproto.PortMinute{p}); err != nil {
						t.Fatalf("MergePortMinutes: %v", err)
					}
				}
			}
			if n := countRows(t, db, "port_stats_1m"); n != 1 {
				t.Fatalf("round %d: %d rows for one port-minute", round, n)
			}
			if got := storedPortMinute(t, db, "1", "ether1", edgeprototest.Minute); !reflect.DeepEqual(got, want) {
				t.Fatalf("round %d, %d parts: the stored row is\n %+v, the declared merge\n %+v", round, len(parts), got, want)
			}
		}
	}
}

// The same for a device-minute.
func TestMergeDeviceMinutesIsTheDeclaredMerge(t *testing.T) {
	db := testDB(t)
	seedPortStatsDevice(t, db, "1")
	rng := rand.New(rand.NewSource(13))
	for round := 0; round < 80; round++ {
		parts := edgeprototest.DeviceMinuteParts(rng, "1", 1+rng.Intn(edgeprototest.MaxParts))
		want := edgeprototest.MergedDevice(parts)
		for order := 0; order < 3; order++ {
			clearMinutes(t, db)
			rng.Shuffle(len(parts), func(i, j int) { parts[i], parts[j] = parts[j], parts[i] })
			if order == 0 {
				if err := MergeDeviceMinutes(db, parts, time.Time{}); err != nil {
					t.Fatalf("MergeDeviceMinutes: %v", err)
				}
			} else {
				for _, p := range parts {
					if err := MergeDeviceMinutes(db, []edgeproto.DeviceMinute{p}, time.Time{}); err != nil {
						t.Fatalf("MergeDeviceMinutes: %v", err)
					}
				}
			}
			if n := countRows(t, db, "device_minutes"); n != 1 {
				t.Fatalf("round %d: %d rows for one device-minute", round, n)
			}
			if got := storedDeviceMinute(t, db, "1", edgeprototest.Minute); !edgeprototest.SameDeviceMinute(got, want) {
				t.Fatalf("round %d, %d parts: the stored row is\n %+v, the declared merge\n %+v", round, len(parts), got, want)
			}
		}
	}
}

// A minute cut in two by a restart: the part read before it and the rest
// after it are one row with the minute's bytes, its 60 covered seconds and
// the rate over the whole minute — where INSERT OR REPLACE would keep only
// the second part.
func TestMergePortMinutesTwoHalvesOfAMinute(t *testing.T) {
	db := testDB(t)
	seedPortStatsDevice(t, db, "1")
	seedPortStatsDevice(t, db, "2")
	m := minute(10, 7)
	one := int64(1)
	before := edgeproto.PortMinute{DeviceID: "1", Interface: "sfp-sfpplus1", Minute: m.Add(20 * time.Second),
		RxBytes: 30_000_000, TxBytes: 3_000_000, RxPackets: 24_000, TxPackets: 9_000, CoveredSeconds: 20,
		RxBpsAvg: 12_000_000, TxBpsAvg: 1_200_000, RxPpsAvg: 1200, TxPpsAvg: 450,
		RxBpsMax: 14_000_000, TxBpsMax: 1_500_000, Samples: 1, LinkDowns: &one}
	after := edgeproto.PortMinute{DeviceID: "1", Interface: "sfp-sfpplus1", Minute: m,
		RxBytes: 15_000_000, TxBytes: 6_000_000, RxPackets: 12_000, TxPackets: 18_000, CoveredSeconds: 40,
		RxBpsAvg: 3_000_000, TxBpsAvg: 1_200_000, RxPpsAvg: 300, TxPpsAvg: 450,
		RxBpsMax: 4_000_000, TxBpsMax: 1_300_000, Samples: 2, TxDrop: &one}
	// Another port's and another device's minute, and a device that is gone.
	other := edgeproto.PortMinute{DeviceID: "1", Interface: "ether2", Minute: m, RxBytes: 600, CoveredSeconds: 60, RxBpsAvg: 80, Samples: 1}
	other2 := edgeproto.PortMinute{DeviceID: "2", Interface: "sfp-sfpplus1", Minute: m, RxBytes: 1200, CoveredSeconds: 60, RxBpsAvg: 160, Samples: 1}
	gone := edgeproto.PortMinute{DeviceID: "gone", Interface: "ether1", Minute: m, RxBytes: 1, CoveredSeconds: 60}

	if err := MergePortMinutes(db, []edgeproto.PortMinute{before, other, gone}); err != nil {
		t.Fatal(err)
	}
	// A part that stands alone is stored as its sender counted it.
	alone := before
	alone.Minute = m
	if got := storedPortMinute(t, db, "1", "sfp-sfpplus1", m); !reflect.DeepEqual(got, alone) {
		t.Fatalf("the first part alone is\n %+v, want it as sent:\n %+v", got, alone)
	}
	if err := MergePortMinutes(db, []edgeproto.PortMinute{after, other2}); err != nil {
		t.Fatal(err)
	}
	want := edgeproto.PortMinute{DeviceID: "1", Interface: "sfp-sfpplus1", Minute: m,
		RxBytes: 45_000_000, TxBytes: 9_000_000, RxPackets: 36_000, TxPackets: 27_000, CoveredSeconds: 60,
		RxBpsAvg: 6_000_000, TxBpsAvg: 1_200_000, RxPpsAvg: 600, TxPpsAvg: 450,
		RxBpsMax: 14_000_000, TxBpsMax: 1_500_000, Samples: 3, LinkDowns: &one, TxDrop: &one}
	if got := storedPortMinute(t, db, "1", "sfp-sfpplus1", m); !reflect.DeepEqual(got, want) {
		t.Errorf("the merged minute is\n %+v, want\n %+v", got, want)
	}
	// The neighbours are untouched, the vanished device's row skipped.
	if got := storedPortMinute(t, db, "1", "ether2", m); !reflect.DeepEqual(got, other) {
		t.Errorf("another port's minute changed: %+v", got)
	}
	if got := storedPortMinute(t, db, "2", "sfp-sfpplus1", m); !reflect.DeepEqual(got, other2) {
		t.Errorf("another device's minute changed: %+v", got)
	}
	if n := countRows(t, db, "port_stats_1m"); n != 3 {
		t.Errorf("%d rows, want 3 (the row of a device that is gone is skipped)", n)
	}
}

// A row ingest semantics v1 wrote holds no packet counts, and one from before
// migration 029 no covered seconds: a part merged into it takes the row's
// packets from its rate, and a row without covered seconds as the whole
// minute it was written for.
func TestMergePortMinutesIntoARowWrittenUnderV1(t *testing.T) {
	db := testDB(t)
	seedPortStatsDevice(t, db, "1")
	m := minute(10, 7)
	if err := InsertPortStats1m(db, []PortStatRow{
		{DeviceID: "1", InterfaceName: "ether1", Bucket: m, RxBytes: 3_000_000, TxBytes: 300, RxBpsAvg: 800_000, TxBpsAvg: 80,
			RxPpsAvg: 100, TxPpsAvg: 2, RxBpsMax: 900_000, TxBpsMax: 90, Samples: 2, CoveredS: n64(30)},
		{DeviceID: "1", InterfaceName: "ether2", Bucket: m, RxBytes: 6_000_000, RxBpsAvg: 800_000, RxPpsAvg: 100, RxBpsMax: 900_000, Samples: 4},
	}); err != nil {
		t.Fatal(err)
	}
	part := func(iface string) edgeproto.PortMinute {
		return edgeproto.PortMinute{DeviceID: "1", Interface: iface, Minute: m, RxBytes: 1_500_000, TxBytes: 600,
			RxPackets: 1500, TxPackets: 30, CoveredSeconds: 30, RxBpsAvg: 400_000, TxBpsAvg: 160, RxPpsAvg: 50, TxPpsAvg: 1,
			RxBpsMax: 500_000, TxBpsMax: 200, Samples: 2}
	}
	if err := MergePortMinutes(db, []edgeproto.PortMinute{part("ether1")}); err != nil {
		t.Fatal(err)
	}
	// ether1: 100 pps over its 30 s = 3000 packets, plus the part's 1500, over 60 s.
	want := edgeproto.PortMinute{DeviceID: "1", Interface: "ether1", Minute: m, RxBytes: 4_500_000, TxBytes: 900,
		RxPackets: 4500, TxPackets: 90, CoveredSeconds: 60, RxBpsAvg: 600_000, TxBpsAvg: 120, RxPpsAvg: 75, TxPpsAvg: 2,
		RxBpsMax: 900_000, TxBpsMax: 200, Samples: 4}
	if got := storedPortMinute(t, db, "1", "ether1", m); !reflect.DeepEqual(got, want) {
		t.Errorf("merged into a v1 row:\n %+v, want\n %+v", got, want)
	}
	// ether2: no covered seconds = the whole minute it was written for, so
	// nothing more fits into it — the part is refused, and the row stays.
	var over *CoverageError
	err := MergePortMinutes(db, []edgeproto.PortMinute{part("ether2")})
	if !errors.As(err, &over) || over.Seconds != 90 || over.Interface != "ether2" || over.Column != "covered_s" {
		t.Fatalf("a part merged into a whole v1 minute: %v, want a CoverageError of 90 s on ether2", err)
	}
	series, err := GetPortStatsSeries(db, PortStats1m, "1", "ether2", m, m.Add(time.Minute))
	if err != nil || len(series) != 1 || series[0].RxBytes != 6_000_000 || series[0].CoveredS.Valid {
		t.Errorf("after the refused part ether2 reads %+v (err %v), want the v1 row as it was", series, err)
	}

	// Two more seconds than a minute are let through (parts are rounded to
	// whole seconds); every reader counts 60 at most.
	two := edgeproto.PortMinute{DeviceID: "1", Interface: "ether1", Minute: m, CoveredSeconds: 2}
	if err := MergePortMinutes(db, []edgeproto.PortMinute{two}); err != nil {
		t.Fatalf("62 s of coverage: %v, want it accepted", err)
	}
	if got := storedPortMinute(t, db, "1", "ether1", m); got.CoveredSeconds != 62 {
		t.Fatalf("stored covered_s = %d, want the sum 62", got.CoveredSeconds)
	}
	series, err = GetPortStatsSeries(db, PortStats1m, "1", "ether1", m, m.Add(time.Minute))
	if err != nil || len(series) != 1 || series[0].CoveredS != n64(60) {
		t.Errorf("the series reads covered_s %+v (err %v), want it capped at the minute's 60", series, err)
	}
	egress, err := ListPortEgressMinutes(db, m, m.Add(time.Minute))
	if err != nil || len(egress) != 2 || egress[0].CoveredS != n64(60) {
		t.Errorf("the egress rule's minutes read covered_s %+v (err %v), want ether1's 62 capped at 60", egress, err)
	}
	// One more second does not fit, and a refused call stores nothing of it.
	one := edgeproto.PortMinute{DeviceID: "1", Interface: "ether1", Minute: m, RxBytes: 77, CoveredSeconds: 1}
	fresh := edgeproto.PortMinute{DeviceID: "1", Interface: "ether9", Minute: m, RxBytes: 5, CoveredSeconds: 60}
	if err := MergePortMinutes(db, []edgeproto.PortMinute{fresh, one}); !errors.As(err, &over) || over.Seconds != 63 {
		t.Fatalf("63 s of coverage: %v, want a CoverageError", err)
	}
	if got := storedPortMinute(t, db, "1", "ether1", m); got.CoveredSeconds != 62 || got.RxBytes != 4_500_000 {
		t.Errorf("after a refused part ether1 holds %d s and %d bytes, want it unchanged", got.CoveredSeconds, got.RxBytes)
	}
	if n := countRows(t, db, "port_stats_1m"); n != 2 {
		t.Errorf("%d rows after a refused call, want 2: the row before the refused one was stored", n)
	}
}

// A device-minute cut in two by a restart.
func TestMergeDeviceMinutesTwoHalvesOfAMinute(t *testing.T) {
	db := testDB(t)
	seedPortStatsDevice(t, db, "1")
	seedPortStatsDevice(t, db, "2")
	m := minute(10, 7)
	v := func(n int64) *int64 { return &n }
	before := edgeproto.DeviceMinute{DeviceID: "1", Minute: m.Add(5 * time.Second), PolledSeconds: 20, Tier0OK: 1, ReachableSeconds: 22,
		CPUSum: 40, CPUSamples: 1, CPUMax: 40, CPUPost: v(55), FreeMemoryMin: v(9_000_000), UptimeSeconds: v(86_400),
		UptimeAt: m.Add(12 * time.Second), NMSCmds: 4, NMSWallMs: 300, NMSRows: 120, NMSTimeouts: 1}
	// After the restart: no baseline yet, so no coverage of its own — and no
	// CPU sample, the device's slot of the minute had passed.
	after := edgeproto.DeviceMinute{DeviceID: "1", Minute: m, ReachableSeconds: 30, Tier0OK: 1, GapReason: GapNoBaseline,
		ProtectLevel: 1, NMSCmds: 9, NMSWallMs: 700, NMSRows: 400, NMSReconnects: 1}
	other := edgeproto.DeviceMinute{DeviceID: "2", Minute: m, GapReason: GapUnreachable}
	gone := edgeproto.DeviceMinute{DeviceID: "gone", Minute: m, PolledSeconds: 60}

	observed := m.Add(90 * time.Second)
	if err := MergeDeviceMinutes(db, []edgeproto.DeviceMinute{before, other, gone}, observed); err != nil {
		t.Fatal(err)
	}
	if err := MergeDeviceMinutes(db, []edgeproto.DeviceMinute{after}, observed.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	want := edgeproto.DeviceMinute{DeviceID: "1", Minute: m, PolledSeconds: 20, Tier0OK: 2, ReachableSeconds: 52,
		ProtectLevel: 1, CPUSum: 40, CPUSamples: 1, CPUMax: 40, CPUPost: v(55), FreeMemoryMin: v(9_000_000),
		UptimeSeconds: v(86_400), UptimeAt: m.Add(12 * time.Second),
		NMSCmds: 13, NMSWallMs: 1000, NMSRows: 520, NMSTimeouts: 1, NMSReconnects: 1}
	if got := storedDeviceMinute(t, db, "1", m); !edgeprototest.SameDeviceMinute(got, want) {
		t.Errorf("the merged minute is\n %+v, want\n %+v", got, want)
	}
	if got := storedDeviceMinute(t, db, "2", m); !edgeprototest.SameDeviceMinute(got, other) {
		t.Errorf("another device's minute changed: %+v", got)
	}
	if n := countRows(t, db, "device_minutes"); n != 2 {
		t.Errorf("%d rows, want 2 (the row of a device that is gone is skipped)", n)
	}

	// Two seconds more than a minute are let through (parts are rounded to
	// whole seconds); every reader counts 60 s at most.
	if err := MergeDeviceMinutes(db, []edgeproto.DeviceMinute{
		{DeviceID: "1", Minute: m, PolledSeconds: 42, ReachableSeconds: 10},
	}, observed); err != nil {
		t.Fatal(err)
	}
	if got := storedDeviceMinute(t, db, "1", m); got.PolledSeconds != 62 || got.ReachableSeconds != 62 {
		t.Fatalf("stored polled_s %d and reachable_s %d, want the sums 62 and 62", got.PolledSeconds, got.ReachableSeconds)
	}
	// A part that overlaps further — a stepped clock, a part sent twice — is
	// refused whole, whichever of the two overflows.
	for _, part := range []edgeproto.DeviceMinute{
		{DeviceID: "1", Minute: m, PolledSeconds: 1, NMSCmds: 50},
		{DeviceID: "1", Minute: m, ReachableSeconds: 1, NMSCmds: 50},
	} {
		var over *CoverageError
		if err := MergeDeviceMinutes(db, []edgeproto.DeviceMinute{part}, observed); !errors.As(err, &over) || over.Seconds != 63 {
			t.Fatalf("a part making the minute 63 s: %v, want a CoverageError", err)
		}
	}
	if got := storedDeviceMinute(t, db, "1", m); got.PolledSeconds != 62 || got.NMSCmds != 13 {
		t.Fatalf("after the refused parts: polled_s %d, nms_cmds %d — want the row unchanged", got.PolledSeconds, got.NMSCmds)
	}
	listed, err := ListDeviceMinutes(db, "1", m, m.Add(time.Minute))
	if err != nil || len(listed) != 1 || listed[0].PolledS != 60 || listed[0].ReachableS != 60 {
		t.Errorf("ListDeviceMinutes reads %+v (err %v), want polled and reachable seconds capped at 60", listed, err)
	}
	cov, err := GetDeviceCoverage(db, DeviceMinutes, "1", m, m.Add(time.Minute))
	if err != nil || cov.Secs[m.Unix()] != 60 {
		t.Errorf("GetDeviceCoverage reads %v (err %v), want 60", cov.Secs, err)
	}
	fleet, err := GetFleetCoverage(db, DeviceMinutes, m, m.Add(time.Minute))
	if err != nil || fleet["1"].Secs != 60 {
		t.Errorf("GetFleetCoverage reads %+v (err %v), want 60", fleet["1"], err)
	}
	hour := m.Truncate(time.Hour)
	if err := RollupDeviceHours(db, hour, hour.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	hours, err := ListDeviceHours(db, "1", hour, hour.Add(time.Hour))
	if err != nil || len(hours) != 1 || hours[0].CoveredS != 60 {
		t.Errorf("the hourly rollup covers %+v (err %v), want 60 s", hours, err)
	}
	// The port rollup's covered seconds are the device's, capped alike.
	if err := MergePortMinutes(db, []edgeproto.PortMinute{{DeviceID: "1", Interface: "ether1", Minute: m, RxBytes: 900, CoveredSeconds: 60}}); err != nil {
		t.Fatal(err)
	}
	if err := RollupPortStats1h(db, hour, hour.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	portHours, err := GetPortStatsSeries(db, PortStats1h, "1", "ether1", hour, hour.Add(time.Hour))
	if err != nil || len(portHours) != 1 || portHours[0].CoveredS != n64(60) {
		t.Errorf("the port's hourly rollup covers %+v (err %v), want 60 s", portHours, err)
	}
}

// When an uptime was read: the part's own time, else the observation's; a
// row ingest semantics v1 wrote has none, and any uptime with a time is
// newer than it.
func TestMergeDeviceMinutesUptimeTimes(t *testing.T) {
	db := testDB(t)
	seedPortStatsDevice(t, db, "1")
	m := minute(10, 7)
	v := func(n int64) *int64 { return &n }
	observed := m.Add(70 * time.Second)

	// No UptimeAt: read at the observation's time.
	if err := MergeDeviceMinutes(db, []edgeproto.DeviceMinute{{DeviceID: "1", Minute: m, PolledSeconds: 30, UptimeSeconds: v(500)}}, observed); err != nil {
		t.Fatal(err)
	}
	if got := storedDeviceMinute(t, db, "1", m); !got.UptimeAt.Equal(observed) {
		t.Errorf("uptime_at = %v, want the observation's %v", got.UptimeAt, observed)
	}
	// A part read earlier does not replace it, though it arrives later.
	if err := MergeDeviceMinutes(db, []edgeproto.DeviceMinute{{DeviceID: "1", Minute: m, UptimeSeconds: v(470), UptimeAt: m.Add(10 * time.Second)}}, observed.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := storedDeviceMinute(t, db, "1", m); *got.UptimeSeconds != 500 || !got.UptimeAt.Equal(observed) {
		t.Errorf("uptime %d read at %v, want the later read's 500 at %v", *got.UptimeSeconds, got.UptimeAt, observed)
	}
	// No uptime: no time either.
	next := m.Add(time.Minute)
	if err := MergeDeviceMinutes(db, []edgeproto.DeviceMinute{{DeviceID: "1", Minute: next, PolledSeconds: 60}}, observed); err != nil {
		t.Fatal(err)
	}
	if got := storedDeviceMinute(t, db, "1", next); got.UptimeSeconds != nil || !got.UptimeAt.IsZero() {
		t.Errorf("a part without an uptime stored uptime %v at %v", got.UptimeSeconds, got.UptimeAt)
	}

	// A v1 row: an uptime without a time.
	v1 := m.Add(2 * time.Minute)
	if err := UpsertDeviceMinutes(db, []DeviceMinute{{DeviceID: "1", Bucket: v1, PolledS: 30, UptimeS: n64(9000), CPUPost: n64(20)}}); err != nil {
		t.Fatal(err)
	}
	if err := MergeDeviceMinutes(db, []edgeproto.DeviceMinute{{DeviceID: "1", Minute: v1, PolledSeconds: 30, CPUPost: v(12)}}, observed); err != nil {
		t.Fatal(err)
	}
	if got := storedDeviceMinute(t, db, "1", v1); *got.UptimeSeconds != 9000 || !got.UptimeAt.IsZero() || *got.CPUPost != 20 || got.PolledSeconds != 60 {
		t.Errorf("a part without an uptime merged into a v1 row: %+v, want its uptime 9000 kept (no time), post-poll 20, 60 s", got)
	}
	if err := MergeDeviceMinutes(db, []edgeproto.DeviceMinute{{DeviceID: "1", Minute: v1, UptimeSeconds: v(7), UptimeAt: v1.Add(time.Second)}}, observed); err != nil {
		t.Fatal(err)
	}
	if got := storedDeviceMinute(t, db, "1", v1); *got.UptimeSeconds != 7 || !got.UptimeAt.Equal(v1.Add(time.Second)) {
		t.Errorf("an uptime with a read time merged into a v1 row: %d at %v, want 7 at %v", *got.UptimeSeconds, got.UptimeAt, v1.Add(time.Second))
	}
}

// What ingest semantics v1 writes is untouched by the columns the merge
// added: they stay NULL.
func TestV1MinuteWritersLeaveTheMergeColumnsNull(t *testing.T) {
	db := testDB(t)
	seedPortStatsDevice(t, db, "1")
	m := minute(10, 7)
	if err := InsertPortStats1m(db, []PortStatRow{{DeviceID: "1", InterfaceName: "ether1", Bucket: m, RxBytes: 1, Samples: 1, CoveredS: n64(60)}}); err != nil {
		t.Fatal(err)
	}
	if err := UpsertDeviceMinutes(db, []DeviceMinute{{DeviceID: "1", Bucket: m, PolledS: 60, UptimeS: n64(9)}}); err != nil {
		t.Fatal(err)
	}
	var rx, tx, at sql.NullInt64
	if err := db.QueryRow(`SELECT rx_packets, tx_packets FROM port_stats_1m`).Scan(&rx, &tx); err != nil || rx.Valid || tx.Valid {
		t.Errorf("a v1 port minute has packets %v / %v (err %v), want NULL", rx, tx, err)
	}
	if err := db.QueryRow(`SELECT uptime_at FROM device_minutes`).Scan(&at); err != nil || at.Valid {
		t.Errorf("a v1 device minute has uptime_at %v (err %v), want NULL", at, err)
	}
}

// Both run in the caller's transaction, and whole or not at all on their own.
func TestMinuteMergesRunInTheCallersTransaction(t *testing.T) {
	db := testDB(t)
	seedPortStatsDevice(t, db, "1")
	m := minute(10, 7)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := MergePortMinutes(tx, []edgeproto.PortMinute{{DeviceID: "1", Interface: "ether1", Minute: m, RxBytes: 5, CoveredSeconds: 60}}); err != nil {
		t.Fatal(err)
	}
	if err := MergeDeviceMinutes(tx, []edgeproto.DeviceMinute{{DeviceID: "1", Minute: m, PolledSeconds: 60}}, m); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if p, d := countRows(t, db, "port_stats_1m"), countRows(t, db, "device_minutes"); p != 0 || d != 0 {
		t.Fatalf("a rolled-back caller's transaction left %d port and %d device minutes", p, d)
	}
}

// The quarantine keeps its newest records when it is trimmed.
func TestTrimQuarantined(t *testing.T) {
	db := testDB(t)
	for i := 0; i < 7; i++ {
		if err := InsertQuarantined(db, Quarantined{At: minute(10, i), Kind: "probe.ping", Subject: fmt.Sprint(i), Reason: "data_error: x"}); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := TrimQuarantined(db, 10); err != nil || n != 0 {
		t.Fatalf("trimming 7 records to 10 removed %d (err %v), want none", n, err)
	}
	if n, err := TrimQuarantined(db, 3); err != nil || n != 4 {
		t.Fatalf("trimming 7 records to 3 removed %d (err %v), want 4", n, err)
	}
	left, err := ListQuarantined(db, 10)
	if err != nil || len(left) != 3 || left[0].Subject != "6" || left[2].Subject != "4" {
		t.Errorf("after the trim: %+v (err %v), want the newest three", left, err)
	}
}
