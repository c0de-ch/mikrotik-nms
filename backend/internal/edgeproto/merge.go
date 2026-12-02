package edgeproto

import "time"

// Merge is how one field of a minute record combines when two parts of the
// same minute meet (design 5.4): what was read before a restart and the rest
// after it, or two owners' shares around a transfer. Under ingest semantics
// v2 a part that finds its minute already stored is merged into it — never
// the later one replacing the earlier, as under v1 — and every field of a
// minute record declares its merge here (PortMinuteMerges,
// DeviceMinuteMerges; a field without one fails TestEveryMinuteFieldHasAMerge).
//
// Every merge is commutative and associative, so the parts of a minute give
// the same row in whatever order they arrive — an edge's backlog, a retry
// after another edge's share. PortMinute.Merge and DeviceMinute.Merge are the
// rule; the statements that merge into a stored row
// (queries.MergePortMinutes, MergeDeviceMinutes) are tested against them.
type Merge int

const (
	// MergeKey: the field names the minute; both parts hold the same.
	MergeKey Merge = iota + 1
	// MergeSum: counts and covered seconds add up. A nil counter is one the
	// interface does not carry: it adds nothing, and two of them stay nil.
	MergeSum
	// MergeMax: the higher stands; nil is no value.
	MergeMax
	// MergeMin: the lower stands; nil is no value.
	MergeMin
	// MergeOr: true in either part.
	MergeOr
	// MergeDerived: worked out from the merged sums, not from the parts'
	// own values: an average is sum / covered seconds.
	MergeDerived
	// MergeLast: the value read later stands, by the time the record carries
	// for it; nil is no value and never replaces one.
	MergeLast
	// MergeGap: the reason a minute is not covered — none once any part
	// covers it, else the first of the parts' reasons in GapReasons' order.
	MergeGap
)

// String names m as the declarations read.
func (m Merge) String() string {
	switch m {
	case MergeKey:
		return "key"
	case MergeSum:
		return "sum"
	case MergeMax:
		return "max"
	case MergeMin:
		return "min"
	case MergeOr:
		return "or"
	case MergeDerived:
		return "derived"
	case MergeLast:
		return "last"
	case MergeGap:
		return "gap"
	}
	return "none"
}

// PortMinuteMerges declares the merge of every field of a PortMinute.
var PortMinuteMerges = map[string]Merge{
	"DeviceID": MergeKey, "Interface": MergeKey, "Minute": MergeKey,
	"RxBytes": MergeSum, "TxBytes": MergeSum,
	"RxPackets": MergeSum, "TxPackets": MergeSum,
	"Samples":        MergeSum,
	"CoveredSeconds": MergeSum,
	"RxDrop":         MergeSum, "TxDrop": MergeSum, "RxError": MergeSum, "TxError": MergeSum,
	"TxQueueDrop": MergeSum, "LinkDowns": MergeSum,
	"RxBpsMax": MergeMax, "TxBpsMax": MergeMax,
	// bytes*8 / covered seconds and packets / covered seconds.
	"RxBpsAvg": MergeDerived, "TxBpsAvg": MergeDerived,
	"RxPpsAvg": MergeDerived, "TxPpsAvg": MergeDerived,
}

// DeviceMinuteMerges declares the merge of every field of a DeviceMinute.
var DeviceMinuteMerges = map[string]Merge{
	"DeviceID": MergeKey, "Minute": MergeKey,
	"PolledSeconds": MergeSum, "Tier0OK": MergeSum, "ReachableSeconds": MergeSum,
	"Paused":       MergeOr,
	"ProtectLevel": MergeMax,
	"GapReason":    MergeGap,
	"CPUSum":       MergeSum, "CPUSamples": MergeSum,
	"CPUMax": MergeMax,
	// The collect half keeps the highest post-poll sample of a minute
	// (LoadRecorder.AddPostSample), so two parts keep the higher too: the
	// merged minute is the one a single process would have recorded.
	"CPUPost":       MergeMax,
	"FreeMemoryMin": MergeMin,
	// The last uptime read in the minute, by UptimeAt.
	"UptimeSeconds": MergeLast, "UptimeAt": MergeLast,
	"Rebooted": MergeOr,
	"NMSCmds":  MergeSum, "NMSWallMs": MergeSum, "NMSRows": MergeSum,
	"NMSTimeouts": MergeSum, "NMSReconnects": MergeSum,
}

// MinuteSeconds is the length of a minute: the most a minute's covered
// seconds can truly be. A reader caps the stored sum at it (two parts that
// overlap, a stepped clock), and a merged minute without any recorded
// coverage is averaged over it.
const MinuteSeconds = 60

// MaxCoveredSeconds is the most covered seconds a minute may add up to
// (design 5.4): a part that would push its minute above it was counted on a
// clock that stepped, or was sent twice, and is kept out whole — quarantined,
// its counts with it — instead of doubling the minute. The 2 s over a minute
// are for parts rounded to whole seconds and for steps too small to notice.
const MaxCoveredSeconds = MinuteSeconds + 2

// Why a device-minute has no counter coverage (DeviceMinute.GapReason,
// device_minutes.gap_reason). The first that applies wins, in GapReasons'
// order.
const (
	// GapPaused: an admin pause was in force.
	GapPaused = "paused"
	// GapProtected: protect mode had backed off to L2 — nothing but the
	// liveness check and the CPU sample ran (design 4.5).
	GapProtected = "protected"
	// GapUnreachable: the liveness check did not see the device up at any
	// time in the minute.
	GapUnreachable = "unreachable"
	// GapReadFailed: the counter read was sent and failed or timed out.
	GapReadFailed = "read_failed"
	// GapNoSession: the device answered liveness, but the counter read could
	// not start — no API session (a refused login, the redial cooldown).
	GapNoSession = "no_session"
	// GapNoBaseline: a counter read succeeded, but no earlier read pairs with
	// it into an interval (the first read after a start, a pause, an outage).
	GapNoBaseline = "no_baseline"
	// GapNotPolled: nothing was read in the minute and none of the above
	// explains it (the collector had not reached the device yet).
	GapNotPolled = "not_polled"
)

// GapReasons are the gap reasons, the one that wins first: what a collect
// half picks by for one process's minute, and a merge for two parts'.
var GapReasons = []string{
	GapPaused, GapProtected, GapUnreachable, GapReadFailed, GapNoSession, GapNoBaseline, GapNotPolled,
}

// Ranks of the reasons GapReasons does not list: one this build does not
// know (a newer edge's) comes after every known one, no reason at all last.
const (
	GapRankUnknown = 1000
	GapRankNone    = 2000
)

// GapRank is reason's place in GapReasons, from 1: the lower wins.
func GapRank(reason string) int {
	if reason == "" {
		return GapRankNone
	}
	for i, r := range GapReasons {
		if r == reason {
			return i + 1
		}
	}
	return GapRankUnknown
}

// firstGap is the reason of a minute neither part covers: the one that
// ranks first; of two that rank alike (two unknown ones), the one that
// sorts first.
func firstGap(a, b string) string {
	ra, rb := GapRank(a), GapRank(b)
	switch {
	case ra < rb:
		return a
	case rb < ra:
		return b
	}
	return min(a, b)
}

// PerSecond is sum over seconds, rounded to the nearest whole (half up): the
// average rate of a merged minute. Without recorded coverage (seconds <= 0)
// it is the average over the whole minute.
func PerSecond(sum, seconds int64) int64 {
	if seconds <= 0 {
		seconds = MinuteSeconds
	}
	return (sum*2 + seconds) / (2 * seconds)
}

// Merge is m and o — two parts of the same port-minute — as one: counts and
// covered seconds summed, the maxima kept, and the averages worked out anew
// from the sums (bits or packets over the covered seconds), so they do not
// depend on the order the parts arrived in. A part's own averages count only
// while it stands alone.
func (m PortMinute) Merge(o PortMinute) PortMinute {
	out := m
	out.RxBytes += o.RxBytes
	out.TxBytes += o.TxBytes
	out.RxPackets += o.RxPackets
	out.TxPackets += o.TxPackets
	out.Samples += o.Samples
	out.CoveredSeconds += o.CoveredSeconds
	out.RxDrop = sumCounter(m.RxDrop, o.RxDrop)
	out.TxDrop = sumCounter(m.TxDrop, o.TxDrop)
	out.RxError = sumCounter(m.RxError, o.RxError)
	out.TxError = sumCounter(m.TxError, o.TxError)
	out.TxQueueDrop = sumCounter(m.TxQueueDrop, o.TxQueueDrop)
	out.LinkDowns = sumCounter(m.LinkDowns, o.LinkDowns)
	out.RxBpsMax = max(m.RxBpsMax, o.RxBpsMax)
	out.TxBpsMax = max(m.TxBpsMax, o.TxBpsMax)
	out.RxBpsAvg = PerSecond(out.RxBytes*8, out.CoveredSeconds)
	out.TxBpsAvg = PerSecond(out.TxBytes*8, out.CoveredSeconds)
	out.RxPpsAvg = PerSecond(out.RxPackets, out.CoveredSeconds)
	out.TxPpsAvg = PerSecond(out.TxPackets, out.CoveredSeconds)
	return out
}

// Merge is m and o — two parts of the same device-minute — as one: the
// seconds, reads, CPU samples and NMS self-metrics summed, the highest
// protect level, CPU sample and post-poll sample, the lowest free memory, the
// uptime read last, paused or rebooted if either part was, and no gap reason
// once either part covers the minute (else the first of the two in
// GapReasons' order).
func (m DeviceMinute) Merge(o DeviceMinute) DeviceMinute {
	out := m
	out.PolledSeconds += o.PolledSeconds
	out.Tier0OK += o.Tier0OK
	out.ReachableSeconds += o.ReachableSeconds
	out.Paused = m.Paused || o.Paused
	out.ProtectLevel = max(m.ProtectLevel, o.ProtectLevel)
	if out.PolledSeconds > 0 {
		out.GapReason = ""
	} else {
		out.GapReason = firstGap(m.GapReason, o.GapReason)
	}
	out.CPUSum += o.CPUSum
	out.CPUSamples += o.CPUSamples
	out.CPUMax = max(m.CPUMax, o.CPUMax)
	out.CPUPost = pick(m.CPUPost, o.CPUPost, func(a, b int64) int64 { return max(a, b) })
	out.FreeMemoryMin = pick(m.FreeMemoryMin, o.FreeMemoryMin, func(a, b int64) int64 { return min(a, b) })
	out.UptimeSeconds, out.UptimeAt = lastUptime(m, o)
	out.Rebooted = m.Rebooted || o.Rebooted
	out.NMSCmds += o.NMSCmds
	out.NMSWallMs += o.NMSWallMs
	out.NMSRows += o.NMSRows
	out.NMSTimeouts += o.NMSTimeouts
	out.NMSReconnects += o.NMSReconnects
	return out
}

// lastUptime is the uptime of the part that read it later, and when. The
// times are compared by the second, as they are stored; a part without an
// uptime never replaces one, and of two read in the same second the higher
// stands (so the order of the parts does not matter).
func lastUptime(a, b DeviceMinute) (*int64, time.Time) {
	switch {
	case b.UptimeSeconds == nil:
		return a.UptimeSeconds, a.UptimeAt
	case a.UptimeSeconds == nil:
		return b.UptimeSeconds, b.UptimeAt
	}
	ua, ub := unixOrNone(a.UptimeAt), unixOrNone(b.UptimeAt)
	switch {
	case ub > ua:
		return b.UptimeSeconds, b.UptimeAt
	case ua > ub:
		return a.UptimeSeconds, a.UptimeAt
	}
	v := max(*a.UptimeSeconds, *b.UptimeSeconds)
	return &v, a.UptimeAt
}

// unixOrNone is t in unix seconds; a zero t — no time recorded — is before
// every time.
func unixOrNone(t time.Time) int64 {
	if t.IsZero() {
		return -1
	}
	return t.Unix()
}

// sumCounter adds two counters an interface may not carry: nil adds
// nothing, two nils stay nil.
func sumCounter(a, b *int64) *int64 {
	return pick(a, b, func(x, y int64) int64 { return x + y })
}

// pick combines two optional values: the one that is there, both through f,
// nil when neither is.
func pick(a, b *int64, f func(a, b int64) int64) *int64 {
	switch {
	case a == nil && b == nil:
		return nil
	case a == nil:
		v := *b
		return &v
	case b == nil:
		v := *a
		return &v
	}
	v := f(*a, *b)
	return &v
}
