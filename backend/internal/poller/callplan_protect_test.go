package poller

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
)

// What the scheduled loops send a device protect mode backs off from (design
// 4.5, Appendix B's L1 column; design 13: "L1, L2 and pause held 60 min"),
// over the same simulated hour and fleet as the golden call plans: the C1
// switch at L1 and the C3 router at L2 from minute 1 on — after the start-up
// read that opens each device's session, since a start is always at L0 — and
// the other devices on their own plan.
func TestCallPlanUnderProtectMode(t *testing.T) {
	if testing.Short() {
		t.Skip("simulates an hour of the whole fleet")
	}
	h := newCallPlan(t)
	from := callPlanStart.Add(time.Minute)
	useProtect(h.m.cadence, func(id string) devclass.Protect {
		if h.clock.now().Before(from) {
			return devclass.Protect{}
		}
		switch id {
		case "sw48":
			return devclass.Protect{Level: devclass.ProtectShed, Since: from, Reason: "test"}
		case "rtr":
			return devclass.Protect{Level: devclass.ProtectMinimal, Since: from, Reason: "test"}
		}
		return devclass.Protect{}
	})
	h.run(h.hour)

	// A read already under way when the level changed finishes its turn.
	const grace = time.Minute
	calls := map[string][]planCall{}
	for _, d := range h.devices {
		for _, c := range d.calls() {
			if c.at >= time.Minute+grace {
				calls[d.id] = append(calls[d.id], c)
			}
		}
	}
	isCPUSample := func(c planCall) bool {
		return c.command == "/system/resource/print" && strings.Contains(c.key, "[3 fields]")
	}

	// L2: nothing but the CPU sample, every 120 s.
	var samples []time.Duration
	for _, c := range calls["rtr"] {
		if !isCPUSample(c) {
			t.Errorf("rtr at L2 was sent %s at +%v", c.key, c.at)
			continue
		}
		samples = append(samples, c.at)
	}
	if len(samples) < 25 || len(samples) > 30 {
		t.Errorf("rtr at L2: %d CPU samples in 58 min, want one every 2 min", len(samples))
	}
	for i := 1; i < len(samples); i++ {
		if gap := samples[i] - samples[i-1]; gap < 110*time.Second {
			t.Errorf("rtr at L2: CPU samples %v apart at +%v, want 120 s", gap, samples[i])
		}
	}

	// L1: the shed tiers not at all, Tier 0 every 4 min, the CPU sample as
	// before.
	shed := []string{"/ip/arp/print", "/ip/dhcp-server/lease/print", "/system/routerboard/print", "/system/package/update/print"}
	var tier0, cpu []time.Duration
	for _, c := range calls["sw48"] {
		for _, s := range shed {
			if c.command == s {
				t.Errorf("sw48 at L1 was sent %s at +%v, a tier L1 suspends", c.key, c.at)
			}
		}
		if c.command == "/system/resource/print" && !isCPUSample(c) && !strings.Contains(c.key, "[1 field]") {
			t.Errorf("sw48 at L1 was sent the inventory read %s at +%v", c.key, c.at)
		}
		if c.command == "/system/resource/print" && strings.Contains(c.key, "[1 field]") {
			t.Errorf("sw48 at L1 was sent the post-poll sample at +%v", c.at)
		}
		switch {
		case c.command == "/interface/print":
			tier0 = append(tier0, c.at)
		case isCPUSample(c):
			cpu = append(cpu, c.at)
		}
	}
	for i := 1; i < len(tier0); i++ {
		if gap := tier0[i] - tier0[i-1]; gap < 4*time.Minute-10*time.Second {
			t.Errorf("sw48 at L1: Tier 0 reads %v apart at +%v, want every 4 min (×4 of 60 s)", gap, tier0[i])
		}
	}
	if len(tier0) < 12 || len(tier0) > 16 {
		t.Errorf("sw48 at L1: %d Tier 0 reads in 58 min, want one every 4 min", len(tier0))
	}
	if len(cpu) < 55 {
		t.Errorf("sw48 at L1: %d CPU samples in 58 min, want one a minute as before", len(cpu))
	}
	if total := len(calls["sw48"]); total > 120 {
		t.Errorf("sw48 at L1: %d commands in 58 min — protect mode did not shed its load", total)
	}

	golden0 := fleetHourOf(t)
	t.Logf("minutes 2–60: sw48 at L1 sent %d commands (%d at L0 in the golden hour), rtr at L2 %d (%d at L0)",
		len(calls["sw48"]), len(between(golden0.calls["sw48"], time.Minute+grace, h.hour)),
		len(calls["rtr"]), len(between(golden0.calls["rtr"], time.Minute+grace, h.hour)))

	// Everybody else keeps the plan the golden files hold (the golden hour
	// runs a minute longer, for the hourly reads: compare the same window).
	golden := fleetHourOf(t)
	for _, id := range []string{"sw24", "ap-ax", "ap-ac"} {
		got, want := commandCounts(calls[id]), commandCounts(between(golden.calls[id], time.Minute+grace, h.hour))
		if got != want {
			t.Errorf("%s, not protected, was sent another plan than its golden one:\n got %s\nwant %s", id, got, want)
		}
	}
}

// between is the calls sent in [from, to).
func between(calls []planCall, from, to time.Duration) []planCall {
	var out []planCall
	for _, c := range calls {
		if c.at >= from && c.at < to {
			out = append(out, c)
		}
	}
	return out
}

// commandCounts renders how often each command was sent, sorted.
func commandCounts(calls []planCall) string {
	n := map[string]int{}
	for _, c := range calls {
		n[c.key]++
	}
	keys := make([]string, 0, len(n))
	for k := range n {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s ×%d; ", k, n[k])
	}
	return b.String()
}
