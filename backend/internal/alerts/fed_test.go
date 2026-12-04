package alerts

import (
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
)

// stream puts a stream of edge into db whose records reach through (the
// zero time: none has said).
func stream(t *testing.T, db *sql.DB, edge, epoch string, through time.Time) {
	t.Helper()
	if _, err := queries.OpenStream(db, edge, epoch, time.Unix(1_767_700_000, 0)); err != nil {
		t.Fatal(err)
	}
	if err := queries.SetStreamObserved(db, edge, epoch, through); err != nil {
		t.Fatal(err)
	}
}

// A central's picture is current while the records of every edge that sends
// reach to within two minutes of now. What it waits for is said in words.
func TestFedByWaitsForCurrentRecords(t *testing.T) {
	now := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)

	t.Run("no edge has sent", func(t *testing.T) {
		db := testDB(t)
		if ok, why := FedBy(db, []string{"k1m"})(now); ok || why != "no edge has sent anything yet" {
			t.Errorf("current %v, %q; want to wait for the first record", ok, why)
		}
		// A stream of an edge this instance is not fed by counts for nothing.
		stream(t, db, "retired", "e1", now)
		if ok, why := FedBy(db, []string{"k1m"})(now); ok || why != "no edge has sent anything yet" {
			t.Errorf("with another edge's stream: current %v, %q", ok, why)
		}
	})

	t.Run("keeping up, silent, catching up", func(t *testing.T) {
		db := testDB(t)
		gate := FedBy(db, []string{"k1m"})
		stream(t, db, "k1m", "e1", now.Add(-20*time.Second))
		if ok, why := gate(now); !ok || why != "" {
			t.Fatalf("records 20 s old: current %v, %q; want current", ok, why)
		}
		// Exactly at the bound it still is; past it it is not.
		if ok, _ := gate(now.Add(-20 * time.Second).Add(CurrentWithin)); !ok {
			t.Errorf("records exactly %v old are not current", CurrentWithin)
		}
		ok, why := gate(now.Add(-20 * time.Second).Add(CurrentWithin + time.Second))
		if ok || why != "the records of edge k1m end 2 min ago" {
			t.Errorf("records just past %v old: current %v, %q", CurrentWithin, ok, why)
		}
		if ok, why := gate(now.Add(3 * time.Hour)); ok || why != "the records of edge k1m end 3 h 0 min ago" {
			t.Errorf("three hours on: current %v, %q", ok, why)
		}
	})

	t.Run("the newest of an edge's streams counts", func(t *testing.T) {
		db := testDB(t)
		stream(t, db, "k1m", "old-epoch", now.Add(-30*24*time.Hour))
		stream(t, db, "k1m", "new-epoch", now.Add(-10*time.Second))
		if ok, why := FedBy(db, []string{"k1m"})(now); !ok {
			t.Errorf("an old epoch beside the current one: not current (%s)", why)
		}
	})

	t.Run("a stream the release before opened", func(t *testing.T) {
		db := testDB(t)
		stream(t, db, "k1m", "e1", time.Time{})
		ok, why := FedBy(db, []string{"k1m"})(now)
		if ok || !strings.Contains(why, "edge k1m has sent nothing since") {
			t.Errorf("a stream nothing was said of: current %v, %q", ok, why)
		}
	})

	t.Run("several edges", func(t *testing.T) {
		db := testDB(t)
		gate := FedBy(db, []string{"site2", "k1m", "never-seen"})
		stream(t, db, "k1m", "e1", now.Add(-10*time.Second))
		// One edge sends and is current; one has never sent: nothing of it
		// is stored, so it is not waited for.
		if ok, why := gate(now); !ok {
			t.Fatalf("one edge current, one never seen: not current (%s)", why)
		}
		// A second one that fell behind holds the judging.
		stream(t, db, "site2", "e1", now.Add(-10*time.Minute))
		if ok, why := gate(now); ok || why != "the records of edge site2 end 10 min ago" {
			t.Errorf("one edge behind: current %v, %q", ok, why)
		}
	})

	t.Run("streams that cannot be read", func(t *testing.T) {
		db := testDB(t)
		_ = db.Close()
		if ok, why := FedBy(db, []string{"k1m"})(now); ok || why == "" {
			t.Errorf("a database that cannot be read: current %v, %q", ok, why)
		}
	})
}

func TestRoughly(t *testing.T) {
	for d, want := range map[time.Duration]string{
		130 * time.Second:               "2 min",
		59*time.Minute + 59*time.Second: "59 min",
		time.Hour:                       "1 h 0 min",
		2*time.Hour + 5*time.Minute:     "2 h 5 min",
		24 * time.Hour:                  "1 d 0 h",
		3*24*time.Hour + 4*time.Hour:    "3 d 4 h",
	} {
		if got := roughly(d); got != want {
			t.Errorf("roughly(%v) = %q, want %q", d, got, want)
		}
	}
}

// While the gate says the picture is not current a tick changes nothing:
// no alert opens, none resolves, nothing is sent. Once it is current again
// the rules are judged on what is stored then.
func TestEngineJudgesOnlyWhileThePictureIsCurrent(t *testing.T) {
	down := &fakeRule{name: "rule_a", obs: []Observation{{Key: "r1", DeviceID: "r1", Severity: SeverityCritical, Summary: "r1 is down"}}}
	e, d, now := newTestEngine(t, down)
	current, why := true, ""
	e.UseGate(func(time.Time) (bool, string) { return current, why })

	mustTick(t, e)
	if open := openAlerts(t, e); len(open) != 1 {
		t.Fatalf("with a current picture: %d open alerts, want 1", len(open))
	}
	if got := d.take(); !slices.Equal(got, []string{"firing rule_a/r1"}) {
		t.Fatalf("sent %q, want the firing alert", got)
	}
	if st := e.Status(*now); !st.Running || !st.Judging || st.Waiting != "" || !st.Notifies || !slices.Equal(st.Rules, []string{"rule_a"}) {
		t.Errorf("status with a current picture = %+v", st)
	}

	// The picture stops. The rule no longer sees r1 down — it reads rows
	// that are no longer refreshed — and sees r2 down instead: neither is
	// believed.
	current, why = false, "the records of edge k1m end 14 min ago"
	down.obs = []Observation{{Key: "r2", DeviceID: "r2", Severity: SeverityCritical, Summary: "r2 is down"}}
	*now = now.Add(5 * time.Hour) // past the re-notification time too
	mustTick(t, e)
	open := openAlerts(t, e)
	if len(open) != 1 || open[0].Key != "r1" || open[0].State != queries.AlertFiring {
		t.Fatalf("while the picture is not current the open alerts are %+v, want r1 as it was", open)
	}
	if got := d.take(); len(got) != 0 {
		t.Errorf("while the picture is not current %q was sent", got)
	}
	if st := e.Status(*now); st.Judging || st.Waiting != why || !st.Running {
		t.Errorf("status while waiting = %+v, want not judging, waiting %q", st, why)
	}

	// Current again: r1 resolves, r2 opens, both are told.
	current, why = true, ""
	*now = now.Add(time.Minute)
	mustTick(t, e)
	open = openAlerts(t, e)
	if len(open) != 1 || open[0].Key != "r2" {
		t.Fatalf("with the picture current again the open alerts are %+v, want r2 alone", open)
	}
	if got := d.take(); !sameSet(got, []string{"resolved rule_a/r1", "firing rule_a/r2"}) {
		t.Errorf("sent %q, want r1 resolved and r2 firing", got)
	}
	if st := e.Status(*now); !st.Judging || st.Waiting != "" {
		t.Errorf("status once current again = %+v", st)
	}
}

// A gate that gives no reason still stops the tick.
func TestEngineWaitsWithoutAReason(t *testing.T) {
	down := &fakeRule{name: "rule_a", obs: []Observation{{Key: "r1", DeviceID: "r1", Severity: SeverityCritical, Summary: "r1 is down"}}}
	e, _, _ := newTestEngine(t, down)
	e.UseGate(func(time.Time) (bool, string) { return false, "" })
	mustTick(t, e)
	if open := openAlerts(t, e); len(open) != 0 {
		t.Errorf("%d alerts opened behind a closed gate", len(open))
	}
}

// An engine without a notifier records and says so; one without a gate
// always judges.
func TestEngineStatusWithoutNotifierOrGate(t *testing.T) {
	e := NewEngine(testDB(t), nil, &fakeRule{name: "rule_a"}, &fakeRule{name: "rule_b"})
	st := e.Status(time.Now())
	if !st.Running || !st.Judging || st.Notifies || !slices.Equal(st.Rules, []string{"rule_a", "rule_b"}) {
		t.Errorf("status = %+v, want running, judging, not notifying, both rules", st)
	}
}

// The rules a fed central judges are the default ones but those that read
// what only the instance that reads the devices holds; every rule is one or
// the other, and the edge-only list names rules that exist.
func TestFedRulesLeaveOutWhatOnlyTheEdgeHolds(t *testing.T) {
	db := testDB(t)
	var fed []string
	for _, r := range FedRules(db) {
		fed = append(fed, r.Name())
	}
	edgeOnly := EdgeOnlyRules()
	if want := []string{RuleTLSPinMismatch, RuleFlowExportOnSwitch, RuleFlowExportCPUHigh}; !slices.Equal(edgeOnly, want) {
		t.Errorf("edge-only rules = %q, want %q (in RuleNames' order)", edgeOnly, want)
	}
	if len(edgeOnly) != len(edgeOnlyRules) {
		t.Errorf("edgeOnlyRules names %d rules, of which %d exist: %v", len(edgeOnlyRules), len(edgeOnly), edgeOnlyRules)
	}
	for name, why := range edgeOnlyRules {
		if strings.TrimSpace(why) == "" {
			t.Errorf("edge-only rule %s gives no reason", name)
		}
		if slices.Contains(fed, name) {
			t.Errorf("rule %s is edge-only and judged on a fed central", name)
		}
	}
	all := RuleNames()
	if len(fed)+len(edgeOnly) != len(all) {
		t.Errorf("%d fed + %d edge-only rules, want the %d of RuleNames", len(fed), len(edgeOnly), len(all))
	}
	for _, name := range all {
		if !slices.Contains(fed, name) && !slices.Contains(edgeOnly, name) {
			t.Errorf("rule %s is neither judged on a fed central nor listed as edge-only", name)
		}
	}
	for _, want := range []string{RuleDeviceUnreachable, RuleParallelAPIPoller, RuleCPUHigh, RuleMemLow, RulePortEgressDrops, RuleAuditCritical, RuleNMSProtectMode} {
		if !slices.Contains(fed, want) {
			t.Errorf("rule %s is not judged on a fed central", want)
		}
	}
}
