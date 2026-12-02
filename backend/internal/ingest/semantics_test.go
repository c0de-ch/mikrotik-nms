package ingest

import (
	"context"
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
