// Package edgeprototest makes minute records for tests: random parts of one
// minute, and the record their merge must give — what the tests of the pure
// merges (edgeproto) and of the statements that merge into a stored row
// (database/queries, ingest) both go by.
package edgeprototest

import (
	"math/rand"
	"reflect"
	"time"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// Minute is the minute the random parts belong to.
var Minute = time.Date(2026, 1, 5, 10, 7, 0, 0, time.UTC)

func counter(rng *rand.Rand) *int64 {
	if rng.Intn(3) == 0 {
		return nil
	}
	v := rng.Int63n(50)
	return &v
}

// MaxParts is the most parts of one minute to ask for: each covers 12 s at
// most, so five of them stay within the minute (a minute covered for more
// than edgeproto.MaxCoveredSeconds is refused at ingest).
const MaxParts = 5

// PortMinuteParts returns n random parts of one port-minute of device and
// iface: each with its own counts, covered seconds and averages (a part's
// averages are its sender's — over the seconds its byte counters were
// usable, which the covered seconds may exceed).
func PortMinuteParts(rng *rand.Rand, device, iface string, n int) []edgeproto.PortMinute {
	parts := make([]edgeproto.PortMinute, n)
	for i := range parts {
		covered := rng.Int63n(13) // 0: a sliver rounded away
		p := edgeproto.PortMinute{
			DeviceID: device, Interface: iface, Minute: Minute,
			RxBytes: rng.Int63n(2_000_000_000), TxBytes: rng.Int63n(5_000),
			RxPackets: rng.Int63n(1_500_000), TxPackets: rng.Int63n(40),
			Samples:        rng.Int63n(4),
			CoveredSeconds: covered,
			RxBpsMax:       rng.Int63n(900_000_000), TxBpsMax: rng.Int63n(9_000),
			RxDrop: counter(rng), TxDrop: counter(rng), RxError: counter(rng), TxError: counter(rng),
			TxQueueDrop: counter(rng), LinkDowns: counter(rng),
		}
		usable := max(covered-rng.Int63n(3), 1)
		p.RxBpsAvg, p.TxBpsAvg = p.RxBytes*8/usable, p.TxBytes*8/usable
		p.RxPpsAvg, p.TxPpsAvg = p.RxPackets/usable, p.TxPackets/usable
		parts[i] = p
	}
	return parts
}

// gapReasons are what a random uncovered part may give as its reason: the
// known ones and two this build does not know.
var gapReasons = append([]string{"edge_restarting", "clock_step"}, edgeproto.GapReasons...)

// DeviceMinuteParts returns n random parts of one device-minute of device:
// covered or a gap with a reason, with or without CPU samples, a post-poll
// sample, a free-memory reading and an uptime (read at a random second of
// the minute — two parts may share one).
func DeviceMinuteParts(rng *rand.Rand, device string, n int) []edgeproto.DeviceMinute {
	parts := make([]edgeproto.DeviceMinute, n)
	for i := range parts {
		p := edgeproto.DeviceMinute{
			DeviceID: device, Minute: Minute,
			ReachableSeconds: rng.Int63n(13),
			Paused:           rng.Intn(6) == 0,
			ProtectLevel:     int64(rng.Intn(3)),
			Rebooted:         rng.Intn(8) == 0,
			NMSCmds:          rng.Int63n(12), NMSWallMs: rng.Int63n(900), NMSRows: rng.Int63n(400),
			NMSTimeouts: rng.Int63n(2), NMSReconnects: rng.Int63n(2),
		}
		if rng.Intn(3) > 0 {
			p.PolledSeconds, p.Tier0OK = 1+rng.Int63n(12), 1+rng.Int63n(3)
		} else {
			p.GapReason = gapReasons[rng.Intn(len(gapReasons))]
		}
		if samples := rng.Int63n(3); samples > 0 {
			p.CPUSamples = samples
			p.CPUMax = rng.Int63n(101)
			p.CPUSum = p.CPUMax + (samples-1)*rng.Int63n(p.CPUMax+1)
		}
		if rng.Intn(3) == 0 {
			v := rng.Int63n(101)
			p.CPUPost = &v
		}
		if rng.Intn(2) == 0 {
			v := 4_000_000 + rng.Int63n(900_000_000)
			p.FreeMemoryMin = &v
		}
		if rng.Intn(3) > 0 {
			v := rng.Int63n(5_000_000)
			p.UptimeSeconds = &v
			p.UptimeAt = Minute.Add(time.Duration(rng.Intn(8)) * 7 * time.Second)
		}
		parts[i] = p
	}
	return parts
}

// MergedPort is parts merged into one record, first to last.
func MergedPort(parts []edgeproto.PortMinute) edgeproto.PortMinute {
	out := parts[0]
	for _, p := range parts[1:] {
		out = out.Merge(p)
	}
	return out
}

// MergedDevice is parts merged into one record, first to last.
func MergedDevice(parts []edgeproto.DeviceMinute) edgeproto.DeviceMinute {
	out := parts[0]
	for _, p := range parts[1:] {
		out = out.Merge(p)
	}
	return out
}

// SameDeviceMinute compares two device-minutes with the uptime's read time
// by the second, as the merge compares it and the database stores it.
func SameDeviceMinute(a, b edgeproto.DeviceMinute) bool {
	if a.UptimeAt.IsZero() != b.UptimeAt.IsZero() || a.UptimeAt.Unix() != b.UptimeAt.Unix() {
		return false
	}
	a.UptimeAt, b.UptimeAt = time.Time{}, time.Time{}
	return reflect.DeepEqual(a, b)
}
