package ingest

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// Ingest semantics v2 (MIKROTIK_NMS_INGEST_SEMANTICS=v2) stamps every row an
// observation writes with the observation's time — when the device was read,
// not when the row was written. The fleet's hour shows it for every table
// the loops write in it (poller.TestDBStateV2); these are the writes the
// hour has none of, and what v2 asks of an observation.

// readAt is long before any test runs: a row stamped with the wall clock
// cannot pass for it.
var readAt = time.Date(2025, 6, 1, 10, 0, 0, 0, time.UTC)

// v2Sink is a sink under v2 on a database with the devices sw and more,
// and the ping target isp; text reads one value of a query as text.
func v2Sink(t *testing.T, more ...string) (sink *Sink, text func(query string) string) {
	t.Helper()
	db := dbtest.Open(t)
	addDevices(t, db, append([]string{"sw"}, more...)...)
	pingTarget(t, db, "isp")
	sink = NewSink(db, nil)
	sink.UseSemantics(V2)
	text = func(query string) string {
		t.Helper()
		var s string
		if err := db.QueryRow(query).Scan(&s); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return s
	}
	return sink, text
}

func observedAt(kind edgeproto.Kind, subject string, body any) edgeproto.Observation {
	return edgeproto.Observation{Kind: kind, Subject: subject, ObservedAt: readAt, Body: body}
}

func TestV2StampsTheRowsWithTheRead(t *testing.T) {
	sink, text := v2Sink(t)
	facts := devclass.ResourceFacts{Architecture: "arm64", CPUCount: 4, CPUFrequencyMHz: 1200, BoardName: "CRS326"}
	err := sink.Emit(context.Background(), nil,
		observedAt(edgeproto.KindLoopEvent, "sw", edgeproto.LoopEvent{Type: "port_link_down", Severity: "warn", Interface: "ether3"}),
		observedAt(edgeproto.KindTracerouteRun, "isp", edgeproto.TracerouteRun{Address: "198.51.100.1", Error: "no route"}),
		observedAt(edgeproto.KindProbePing, "isp", edgeproto.ProbePing{FromHost: true, Address: "198.51.100.1", Sent: 5}),
		observedAt(edgeproto.KindDeviceFindingSeen, "sw", edgeproto.DeviceFindingSeen{Kind: "parallel_api_poller",
			Severity: "warn", Detail: "198.51.100.7"}),
		observedAt(edgeproto.KindDeviceInfoSeen, "sw", edgeproto.DeviceInfoSeen{CPULoad: 9, MemoryFree: 1 << 20,
			MemoryTotal: 1 << 30, Uptime: "3d", Platform: "MikroTik", Board: "CRS326", Version: "7.20", Architecture: "arm64",
			Class: &edgeproto.ClassProbe{Class: devclass.C3, Previous: devclass.C0Unknown, Facts: facts, ProbedAt: readAt}}),
	)
	if err != nil {
		t.Fatal(err)
	}
	// Stored as before — CURRENT_TIMESTAMP's text where SQL stamped the
	// row, a Go time's where Go did — with the read's time in it.
	for _, col := range []string{
		"recorded_at FROM loop_events",
		"recorded_at FROM traceroute_runs",
		"recorded_at FROM ping_samples",
		"first_seen FROM device_findings",
		"last_seen FROM device_findings",
		"at FROM audit_log WHERE action = 'device_class_probed'",
		"last_seen FROM devices WHERE id = 'sw'",
		"updated_at FROM devices WHERE id = 'sw'",
	} {
		if got := text("SELECT CAST(" + strings.Replace(col, " FROM", " AS TEXT) FROM", 1)); !strings.HasPrefix(got, "2025-06-01 10:00:00") {
			t.Errorf("%s = %q, want the read's time 2025-06-01 10:00:00", col, got)
		}
	}
}

// The liveness judge's grace period counts back from the check, not from
// the time its row is written: a backlog applied late judges as it was read.
func TestV2JudgesLivenessAtTheCheck(t *testing.T) {
	sink, text := v2Sink(t, "recent", "stale")
	db := sink.db
	for id, ago := range map[string]time.Duration{"recent": 90 * time.Second, "stale": 200 * time.Second} {
		if _, err := db.Exec(`UPDATE devices SET last_seen = ? WHERE id = ?`, readAt.Add(-ago).Format("2006-01-02 15:04:05"), id); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"recent", "stale"} {
		if err := sink.Emit(context.Background(), nil, observedAt(edgeproto.KindLivenessChecked, id,
			edgeproto.LivenessChecked{Error: "no answer", OfflineAfter: 2 * time.Minute})); err != nil {
			t.Fatal(err)
		}
	}
	if got := text(`SELECT status FROM devices WHERE id = 'recent'`); got != "unknown" {
		t.Errorf("seen 90 s before a check with a 120 s grace period: %s, want unknown (not responding)", got)
	}
	if got := text(`SELECT status FROM devices WHERE id = 'stale'`); got != "offline" {
		t.Errorf("seen 200 s before a check with a 120 s grace period: %s, want offline", got)
	}
}

// v2 stamps with the read's time, so an observation without one is refused
// — and nothing of its Emit is written.
func TestV2RefusesAnObservationWithoutItsTime(t *testing.T) {
	sink, text := v2Sink(t)
	err := sink.Emit(context.Background(), nil,
		observedAt(edgeproto.KindLoopEvent, "sw", edgeproto.LoopEvent{Type: "port_link_down", Severity: "warn"}),
		edgeproto.Observation{Kind: edgeproto.KindLoopEvent, Subject: "sw", Body: edgeproto.LoopEvent{Type: "tcn_storm", Severity: "warn"}},
	)
	if err == nil || !strings.Contains(err.Error(), "observed_at") {
		t.Fatalf("Emit = %v, want a refusal naming observed_at", err)
	}
	if n := text(`SELECT COUNT(*) FROM loop_events`); n != "0" {
		t.Fatalf("%s loop events stored: a refused Emit wrote", n)
	}
}

// v1, the code default, keeps the rows as before: the write's own time.
func TestV1StampsTheWrite(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	if err := NewSink(db, nil).Emit(context.Background(), nil,
		observedAt(edgeproto.KindLoopEvent, "sw", edgeproto.LoopEvent{Type: "port_link_down", Severity: "warn"})); err != nil {
		t.Fatal(err)
	}
	var at time.Time
	if err := db.QueryRow(`SELECT recorded_at FROM loop_events`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	if time.Since(at) > time.Minute || at.Before(readAt.Add(time.Hour)) {
		t.Fatalf("recorded_at = %v under v1, want the time of the write", at)
	}
}

// A flush's rows for one minute, sent in two halves: what a sender counted
// before a restart, and the rest after it.
func minuteHalves() (port, dev [2]edgeproto.Observation) {
	m := readAt.Truncate(time.Minute)
	at := [2]time.Time{m.Add(25 * time.Second), m.Add(70 * time.Second)}
	ports := [2]edgeproto.PortMinute{
		{DeviceID: "sw", Interface: "ether1", Minute: m, RxBytes: 3_000_000, TxBytes: 150, RxPackets: 2500, TxPackets: 3,
			CoveredSeconds: 20, RxBpsAvg: 1_200_000, TxBpsAvg: 60, RxPpsAvg: 125, RxBpsMax: 1_300_000, TxBpsMax: 70, Samples: 1},
		{DeviceID: "sw", Interface: "ether1", Minute: m, RxBytes: 1_500_000, TxBytes: 450, RxPackets: 1100, TxPackets: 9,
			CoveredSeconds: 40, RxBpsAvg: 300_000, TxBpsAvg: 90, RxPpsAvg: 28, RxBpsMax: 400_000, TxBpsMax: 200, Samples: 2},
	}
	devs := [2]edgeproto.DeviceMinute{
		{DeviceID: "sw", Minute: m, PolledSeconds: 20, Tier0OK: 1, ReachableSeconds: 25, CPUSum: 30, CPUSamples: 1, CPUMax: 30,
			UptimeSeconds: i64(4000), UptimeAt: m.Add(10 * time.Second), NMSCmds: 3},
		{DeviceID: "sw", Minute: m, PolledSeconds: 40, Tier0OK: 2, ReachableSeconds: 35, FreeMemoryMin: i64(7_000_000), NMSCmds: 5},
	}
	for i := range at {
		port[i] = edgeproto.Observation{Kind: edgeproto.KindPortMinutesSeen, ObservedAt: at[i],
			Body: edgeproto.PortMinutesSeen{Rows: []edgeproto.PortMinute{ports[i]}}}
		dev[i] = edgeproto.Observation{Kind: edgeproto.KindDeviceMinutesSeen, ObservedAt: at[i],
			Body: edgeproto.DeviceMinutesSeen{Rows: []edgeproto.DeviceMinute{devs[i]}}}
	}
	return port, dev
}

const (
	portMinuteQuery = `SELECT rx_bytes, tx_bytes, COALESCE(rx_packets, -1), COALESCE(tx_packets, -1), covered_s,
		rx_bps_avg, tx_bps_avg, rx_pps_avg, rx_bps_max, tx_bps_max, samples FROM port_stats_1m`
	deviceMinuteQuery = `SELECT polled_s, tier0_ok, reachable_s, COALESCE(cpu_sum, -1), cpu_samples, COALESCE(free_memory_min, -1),
		COALESCE(uptime_s, -1), COALESCE(uptime_at, -1), nms_cmds FROM device_minutes`
)

// Under v2 the two halves of a minute are one minute: the counts and covered
// seconds of both, the rates over the whole — in either order of arrival.
func TestV2MergesThePartsOfAMinute(t *testing.T) {
	port, dev := minuteHalves()
	uptimeAt := readAt.Truncate(time.Minute).Add(10 * time.Second).Unix()
	wantPort := []string{"4500000|600|3600|12|60|600000|80|60|1300000|200|3"}
	wantDev := []string{"60|3|60|30|1|7000000|4000|" + strconv.FormatInt(uptimeAt, 10) + "|8"}
	for _, order := range [][2]int{{0, 1}, {1, 0}} {
		sink, _ := v2Sink(t)
		for _, i := range order {
			if err := sink.Emit(context.Background(), nil, port[i], dev[i]); err != nil {
				t.Fatal(err)
			}
		}
		if got := tableRows(t, sink.db, portMinuteQuery); !slices.Equal(got, wantPort) {
			t.Errorf("halves %v: port_stats_1m =\n %q, want\n %q", order, got, wantPort)
		}
		if got := tableRows(t, sink.db, deviceMinuteQuery); !slices.Equal(got, wantDev) {
			t.Errorf("halves %v: device_minutes =\n %q, want\n %q", order, got, wantDev)
		}
	}
}

// Under v1, the code default, the second write of a minute replaces the
// first, as it always did — and the columns the merge goes by stay empty.
func TestV1ReplacesAMinute(t *testing.T) {
	port, dev := minuteHalves()
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	sink := NewSink(db, nil)
	for i := range port {
		if err := sink.Emit(context.Background(), nil, port[i], dev[i]); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := tableRows(t, db, portMinuteQuery), []string{"1500000|450|-1|-1|40|300000|90|28|400000|200|2"}; !slices.Equal(got, want) {
		t.Errorf("port_stats_1m =\n %q, want the second write alone:\n %q", got, want)
	}
	if got, want := tableRows(t, db, deviceMinuteQuery), []string{"40|2|35|-1|0|7000000|-1|-1|5"}; !slices.Equal(got, want) {
		t.Errorf("device_minutes =\n %q, want the second write alone:\n %q", got, want)
	}
}

// A part that fails takes its whole Emit back: nothing of a flush is merged
// twice when its sender tries again.
func TestV2AFailedEmitMergesNothing(t *testing.T) {
	port, dev := minuteHalves()
	sink, _ := v2Sink(t)
	if err := sink.Emit(context.Background(), nil, port[0], dev[0]); err != nil {
		t.Fatal(err)
	}
	bad := edgeproto.Observation{Kind: edgeproto.KindDeviceMinutesSeen, ObservedAt: readAt, Body: "not minutes"}
	if err := sink.Emit(context.Background(), nil, port[1], dev[1], bad); err == nil {
		t.Fatal("an Emit with a body of the wrong type succeeded")
	}
	if got, want := tableRows(t, sink.db, portMinuteQuery), []string{"3000000|150|2500|3|20|1200000|60|125|1300000|70|1"}; !slices.Equal(got, want) {
		t.Errorf("after a failed Emit port_stats_1m =\n %q, want the first part alone:\n %q", got, want)
	}
	if err := sink.Emit(context.Background(), nil, port[1], dev[1]); err != nil {
		t.Fatal(err)
	}
	if got, want := tableRows(t, sink.db, portMinuteQuery), []string{"4500000|600|3600|12|60|600000|80|60|1300000|200|3"}; !slices.Equal(got, want) {
		t.Errorf("after the retry port_stats_1m =\n %q, want each part once:\n %q", got, want)
	}
}
