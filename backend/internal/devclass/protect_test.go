package devclass

import (
	"testing"
	"time"
)

// Every tier but the CPU sample returns in exactly one restore group: a tier
// added later must be given its place, or L1 would never stretch it.
func TestEveryTierHasARestoreGroup(t *testing.T) {
	seen := map[Tier]int{}
	for _, g := range restoreGroups {
		for _, tier := range g {
			seen[tier]++
		}
	}
	for _, tier := range Tiers() {
		want := 1
		if tier == TierCPU {
			want = 0
		}
		if seen[tier] != want {
			t.Errorf("tier %s is in %d restore groups, want %d", tier, seen[tier], want)
		}
	}
}

// Appendix B's L1 column: Tier 0, the bridge, FDB, stacking, neighbor,
// route, ethernet, wifi-registration and log reads ×4; ARP, DHCP leases,
// inventory, audit and the post-poll sample suspended; the CPU sample as
// before. L2: only the CPU sample, every 120 s.
func TestProtectCadence(t *testing.T) {
	l1 := Protect{Level: ProtectShed}
	l2 := Protect{Level: ProtectMinimal}
	for _, tier := range Tiers() {
		iv := 5 * time.Minute
		switch {
		case tier == TierCPU:
			if got := l1.Interval(tier, time.Minute); got != time.Minute || l1.Suspends(tier) {
				t.Errorf("L1 CPU sample: %v (suspended %v), want 60 s", got, l1.Suspends(tier))
			}
			if got := l2.Interval(tier, time.Minute); got != 2*time.Minute || l2.Suspends(tier) {
				t.Errorf("L2 CPU sample: %v (suspended %v), want 120 s", got, l2.Suspends(tier))
			}
		case shedAtL1[tier]:
			if !l1.Suspends(tier) {
				t.Errorf("L1 runs %s, which it sheds", tier)
			}
		default:
			if l1.Suspends(tier) || l1.Interval(tier, iv) != 4*iv {
				t.Errorf("L1 %s: %v (suspended %v), want ×4", tier, l1.Interval(tier, iv), l1.Suspends(tier))
			}
		}
		if tier != TierCPU && !l2.Suspends(tier) {
			t.Errorf("L2 runs %s", tier)
		}
		if (Protect{}).Interval(tier, iv) != iv || (Protect{}).Suspends(tier) || (Protect{}).Protected() {
			t.Errorf("L0 changes %s", tier)
		}
		if l1.Interval(tier, 0) != 0 {
			t.Errorf("L1 puts %s, not in the plan, into it", tier)
		}
	}
	if !l1.Protected() || !l2.Protected() {
		t.Error("L1/L2 not protected")
	}
}

// After L1 the tiers get their cadence back one group at a time: the first
// group at once, each next one ProtectRestoreStep later; until then a tier
// runs stretched, the shed ones included.
func TestProtectRestore(t *testing.T) {
	iv := time.Minute
	p := Protect{Restoring: true, Restored: 1}
	if p.Interval(TierCounters, iv) != iv {
		t.Error("Tier 0, in the first group, not restored")
	}
	if p.Interval(TierBridgePorts, iv) != 4*iv || p.Interval(TierARP, iv) != 4*iv || p.Suspends(TierARP) {
		t.Error("later groups not still stretched, or a shed tier still suspended after L1")
	}
	p.Restored = RestoreGroups()
	for _, tier := range Tiers() {
		if p.Interval(tier, iv) != iv {
			t.Errorf("%s not restored after the last group", tier)
		}
	}
}
