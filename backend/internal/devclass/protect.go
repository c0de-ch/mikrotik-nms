package devclass

import "time"

// Protect mode (design 4.5, Appendix B's "L1 (protect)" column): how a
// device's cadence changes while the NMS backs off from it. The levels are
// judged by the per-device scheduler (internal/devsched); this file is what
// they mean for the schedule, so every loop and every staleness rule applies
// them the same way.

// ProtectLevel is how far the NMS has backed off from a device.
type ProtectLevel int

const (
	// ProtectNone (L0): the device's own cadence.
	ProtectNone ProtectLevel = iota
	// ProtectShed (L1): the stretched tiers run at ProtectStretch × their
	// interval, the shed ones not at all; the CPU sample goes on.
	ProtectShed
	// ProtectMinimal (L2): nothing but liveness and the CPU sample, every
	// ProtectMinimalCPU.
	ProtectMinimal
)

func (l ProtectLevel) String() string {
	switch l {
	case ProtectNone:
		return "L0"
	case ProtectShed:
		return "L1"
	case ProtectMinimal:
		return "L2"
	}
	return "unknown"
}

const (
	// ProtectStretch is the L1 multiplier of the stretched tiers.
	ProtectStretch = 4
	// ProtectMinimalCPU is the CPU sample's interval at L2.
	ProtectMinimalCPU = 120 * time.Second
	// ProtectRestoreStep is how long each group of tiers stays stretched
	// after the device left L1, before the next group gets its own cadence
	// back: a device just out of trouble is not handed the whole plan at
	// once.
	ProtectRestoreStep = 5 * time.Minute
)

// shedAtL1 are the tiers L1 does not run (Appendix B: ARP, DHCP leases, the
// inventory read, the audit and the post-poll CPU sample are "suspended").
var shedAtL1 = map[Tier]bool{
	TierARP: true, TierDHCPLeases: true, TierInventory: true, TierAudit: true, TierCPUPost: true,
}

// restoreGroups are the tiers in the order they get their cadence back after
// L1, one group every ProtectRestoreStep: the Appendix B tier numbers 0, 2,
// 3, 4, 5, 6, 7. Until its group's turn a tier runs stretched — the tiers L1
// shed come back stretched first, so no row goes unread while the device
// returns to its plan.
var restoreGroups = [][]Tier{
	{TierCounters, TierCPUPost},
	{TierBridgePorts, TierLogs},
	{TierBridgeVLAN, TierBridgeHosts, TierRelations, TierNeighbors, TierRoutes},
	{TierEthernet},
	{TierARP, TierDHCPLeases, TierWifiRegistrations},
	{TierInventory},
	{TierAudit},
}

// RestoreGroups is how many groups a device's tiers return to their cadence
// in after L1.
func RestoreGroups() int { return len(restoreGroups) }

// restoreGroup is the group tier returns in (-1: the CPU sample, which L1
// never touches).
func restoreGroup(tier Tier) int {
	for i, g := range restoreGroups {
		for _, t := range g {
			if t == tier {
				return i
			}
		}
	}
	return -1
}

// Protect is a device's protect state as its schedule applies it.
type Protect struct {
	Level ProtectLevel
	// Since is when the device entered Level (zero at L0).
	Since time.Time
	// Reason says why the device entered its level ("" at L0).
	Reason string
	// Restoring: the device left L1 and is not yet back on its whole plan;
	// Restored is then how many restore groups have their cadence back (the
	// rest still run stretched). Both are zero otherwise.
	Restoring bool
	Restored  int
}

// Protected reports L1 or L2: the device's rows do not age while it is.
func (p Protect) Protected() bool { return p.Level > ProtectNone }

// Stretched reports whether tier runs at ProtectStretch × its interval: at L1
// (and L2, where only the CPU sample runs at all), and after L1 until its
// restore group's turn. The CPU sample is never stretched.
func (p Protect) Stretched(tier Tier) bool {
	g := restoreGroup(tier)
	if g < 0 {
		return false
	}
	if p.Level > ProtectNone {
		return true
	}
	return p.Restoring && g >= p.Restored
}

// Suspends reports whether p takes tier out of the device's plan: at L1 the
// shed tiers, at L2 every tier but the CPU sample.
func (p Protect) Suspends(tier Tier) bool {
	switch p.Level {
	case ProtectShed:
		return shedAtL1[tier]
	case ProtectMinimal:
		return tier != TierCPU
	}
	return false
}

// Interval is tier's interval under p, iv being the device's own: stretched
// ×ProtectStretch, the CPU sample at ProtectMinimalCPU at L2 (never faster
// than iv). It is the cadence the device's rows are written at, so the
// staleness rules use it as they use iv; whether the tier runs at all is
// Suspends'. 0 (not in the plan) stays 0.
func (p Protect) Interval(tier Tier, iv time.Duration) time.Duration {
	if iv <= 0 {
		return iv
	}
	if tier == TierCPU {
		if p.Level == ProtectMinimal {
			return max(iv, ProtectMinimalCPU)
		}
		return iv
	}
	if p.Stretched(tier) {
		return ProtectStretch * iv
	}
	return iv
}
