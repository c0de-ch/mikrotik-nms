package alerts

import (
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
)

// protectMinutes stores one device-minute per level, ending at the newest
// final minute before now, each with a CPU sample and the NMS's commands.
func protectMinutes(t *testing.T, r nmsProtectMode, device string, now time.Time, levels ...int64) {
	t.Helper()
	last := now.Truncate(time.Minute).Add(-2 * time.Minute)
	var rows []queries.DeviceMinute
	for i, l := range levels {
		rows = append(rows, queries.DeviceMinute{DeviceID: device, Bucket: last.Add(-time.Duration(len(levels)-1-i) * time.Minute),
			PolledS: 60, ProtectLevel: l, CPUSum: 88, CPUSamples: 1, CPUMax: 92, NMSCmds: 2, NMSWallMs: 300})
	}
	if err := queries.UpsertDeviceMinutes(r.db, rows); err != nil {
		t.Fatal(err)
	}
}

func protectObs(t *testing.T, r nmsProtectMode, now time.Time) map[string]Observation {
	t.Helper()
	obs, err := r.Evaluate(now)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]Observation{}
	for _, o := range obs {
		out[o.DeviceID] = o
	}
	return out
}

// Protected for 10 minutes: a warning with the evidence. A minute at L2:
// critical at once. Not protected across a measured window: nothing (the
// alert resolves). A window that is not all known: hold.
func TestNMSProtectModeRule(t *testing.T) {
	db := testDB(t)
	for _, id := range []string{"l1", "short", "l2", "down", "calm", "gap", "stale"} {
		addDevice(t, db, id, devclass.C1, 64<<20)
	}
	r := nmsProtectMode{db}
	now := time.Now()
	ten := func(l int64) []int64 {
		out := make([]int64, 10)
		for i := range out {
			out[i] = l
		}
		return out
	}
	protectMinutes(t, r, "l1", now, ten(1)...)
	protectMinutes(t, r, "short", now, 0, 0, 0, 0, 0, 1, 1, 1, 1, 1)
	protectMinutes(t, r, "l2", now, 0, 0, 0, 0, 0, 0, 0, 0, 1, 2)
	protectMinutes(t, r, "down", now, 1, 1, 2, 2, 2, 2, 1, 1, 1, 1) // stepped back down from L2
	protectMinutes(t, r, "calm", now, ten(0)...)
	protectMinutes(t, r, "gap", now, 1, 1, 1, 1, 1, 1, 1, 1, 1)   // nine minutes: the tenth is unknown
	protectMinutes(t, r, "stale", now.Add(-time.Hour), ten(1)...) // nothing recorded lately
	got := protectObs(t, r, now)

	if o := got["l1"]; o.Severity != SeverityWarning || o.Hold || o.Facts["level"] != "L1" || o.Facts["cpu_avg"] != 88.0 ||
		o.Facts["nms_cmds_per_min"] != 2.0 || !strings.Contains(o.Summary, "protect mode") {
		t.Errorf("10 minutes at L1: %+v", o)
	}
	if o, ok := got["short"]; !ok || !o.Hold {
		t.Errorf("5 minutes at L1 in a window of 10: %+v, want hold (neither firing nor clear)", o)
	}
	if o := got["l2"]; o.Severity != SeverityCritical || o.Facts["level"] != "L2" {
		t.Errorf("a minute at L2: %+v, want critical at once", o)
	}
	if o := got["down"]; o.Severity != SeverityWarning || o.Facts["level"] != "L1" {
		t.Errorf("10 protected minutes, back at L1 from L2: %+v, want the warning (L2 minutes are protected too)", o)
	}
	if o, ok := got["calm"]; ok {
		t.Errorf("never protected: %+v, want nothing", o)
	}
	if o := got["gap"]; !o.Hold {
		t.Errorf("an unknown minute in the window: %+v, want hold", o)
	}
	if o := got["stale"]; !o.Hold {
		t.Errorf("nothing recorded lately: %+v, want hold", o)
	}
	found := false
	for _, rule := range DefaultRules(db) {
		found = found || rule.Name() == RuleNMSProtectMode
	}
	if !found || !strings.HasSuffix(RunbookURL(RuleNMSProtectMode), "RUNBOOKS.md#nms_protect_mode") {
		t.Error("nms_protect_mode is not among the default rules, or its runbook anchor is wrong")
	}
}
