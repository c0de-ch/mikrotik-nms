package poller

import (
	"context"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/alerts"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/hygiene/hygienetest"
)

// The flow-export CPU watch (G6) is central's: the flow collector's accept
// hook queues, the flow-export-watch job writes and ends the watches. Neither
// costs a device a command.

func TestFlowExportWatchStartsWhenAnExporterIsAccepted(t *testing.T) {
	h := newAuditHarness(t)
	h.add("r", hygienetest.Load(t, "ap_clean"))
	h.add("fresh", hygienetest.Load(t, "ap_clean"))
	now := h.clock.now()
	// A day of minutes at 10 % for one of them; the other was added today.
	var minutes []queries.DeviceMinute
	for m := now.Add(-23 * time.Hour).Truncate(time.Minute); m.Before(now); m = m.Add(time.Minute) {
		minutes = append(minutes, queries.DeviceMinute{DeviceID: "r", Bucket: m, PolledS: 60, CPUSum: 10, CPUSamples: 1, CPUMax: 10})
	}
	for i := 0; i < 5; i++ {
		minutes = append(minutes, queries.DeviceMinute{DeviceID: "fresh", Bucket: now.Add(-time.Duration(i+1) * time.Minute).Truncate(time.Minute),
			PolledS: 60, CPUSum: 50, CPUSamples: 1, CPUMax: 50})
	}
	if err := queries.UpsertDeviceMinutes(h.db, minutes); err != nil {
		t.Fatal(err)
	}
	devR, _ := queries.GetDevice(h.db, "r")
	devFresh, _ := queries.GetDevice(h.db, "fresh")

	w := NewFlowExportWatcher(h.db, 2055)
	w.NoteExporterAccepted(queries.FlowExporter{ID: 7, Address: devR.Address, DeviceID: "r"}, now)
	w.NoteExporterAccepted(queries.FlowExporter{ID: 8, Address: devFresh.Address}, now) // added by address
	w.NoteExporterAccepted(queries.FlowExporter{ID: 9, Address: "198.51.100.77"}, now)  // not a managed device
	if n := countRows(t, h.db, `SELECT COUNT(*) FROM flow_export_watches`); n != 0 {
		t.Fatalf("the hook wrote %d rows itself: it must only queue", n)
	}
	if err := w.run(context.Background(), now); err != nil {
		t.Fatal(err)
	}

	watches, err := queries.ListFlowExportWatches(h.db)
	if err != nil || len(watches) != 2 {
		t.Fatalf("watches = %+v, %v", watches, err)
	}
	byDev := map[string]queries.FlowExportWatch{}
	for _, wt := range watches {
		byDev[wt.DeviceID] = wt
	}
	if wt := byDev["r"]; wt.ExporterID != 7 || !wt.AcceptedAt.Equal(now) || wt.Baseline == nil || *wt.Baseline != 10 || wt.CollectorPort != 2055 {
		t.Errorf("watch of r = %+v", wt)
	}
	// Five minutes of history are no baseline.
	if wt := byDev["fresh"]; wt.ExporterID != 8 || wt.Baseline != nil {
		t.Errorf("watch of fresh = %+v", wt)
	}
	// The watch itself costs the device nothing.
	if h.count("r")+h.count("fresh") != 0 {
		t.Fatal("starting a watch sent commands")
	}
}

// A watch has nothing left to say once its half hour is over and no
// flow_export_cpu_high alert is open for the device — it never fired, or it
// has resolved. Its row goes then. While the watch runs, and while its alert
// is still open, it stays.
func TestFlowExportWatchRowEndsWithTheWatch(t *testing.T) {
	h := newAuditHarness(t)
	now := h.clock.now()
	for id, accepted := range map[string]time.Time{
		"running":  now.Add(-10 * time.Minute),
		"over":     now.Add(-2 * time.Hour),
		"alerting": now.Add(-2 * time.Hour),
	} {
		h.add(id, hygienetest.Load(t, "ap_clean"))
		if err := queries.StartFlowExportWatch(h.db, &queries.FlowExportWatch{DeviceID: id, ExporterID: 1, Address: "192.0.2.9", AcceptedAt: accepted}); err != nil {
			t.Fatal(err)
		}
	}
	w := NewFlowExportWatcher(h.db, 2055)
	step := func(d time.Duration) {
		t.Helper()
		h.clock.set(h.clock.now().Add(d))
		if err := w.run(context.Background(), h.clock.now()); err != nil {
			t.Fatal(err)
		}
	}
	alertID := openAlert(t, h.db, alerts.RuleFlowExportCPUHigh, "alerting", alerts.SeverityWarning, true, now.Add(-100*time.Minute))
	watched := func() map[string]bool {
		t.Helper()
		ws, err := queries.ListFlowExportWatches(h.db)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, wt := range ws {
			out[wt.DeviceID] = true
		}
		return out
	}

	step(time.Minute)
	if got := watched(); got["over"] || !got["running"] || !got["alerting"] {
		t.Fatalf("watches = %v, want the one that is over gone, the running one and the one whose alert is open kept", got)
	}
	// The alert resolves: its watch is over too.
	if err := queries.ResolveAlert(h.db, alertID, h.clock.now()); err != nil {
		t.Fatal(err)
	}
	step(time.Minute)
	if got := watched(); got["alerting"] || !got["running"] {
		t.Fatalf("after the alert resolved: watches = %v, want only the running one", got)
	}
}
