package edgeproto

import (
	"reflect"
	"testing"
	"time"
)

var mergeMinute = time.Date(2026, 1, 5, 10, 7, 0, 0, time.UTC)

func ip(v int64) *int64 { return &v }

// Every field of a minute record says how it merges: a new field without a
// declaration would silently keep the first part's value.
func TestEveryMinuteFieldHasAMerge(t *testing.T) {
	for _, c := range []struct {
		record any
		merges map[string]Merge
		name   string
	}{
		{PortMinute{}, PortMinuteMerges, "PortMinuteMerges"},
		{DeviceMinute{}, DeviceMinuteMerges, "DeviceMinuteMerges"},
	} {
		typ := reflect.TypeOf(c.record)
		fields := map[string]bool{}
		for i := 0; i < typ.NumField(); i++ {
			name := typ.Field(i).Name
			fields[name] = true
			if c.merges[name] == 0 {
				t.Errorf("%s.%s has no merge: declare it in %s and handle it in Merge", typ.Name(), name, c.name)
			}
		}
		for name := range c.merges {
			if !fields[name] {
				t.Errorf("%s declares a merge for %s, which %s does not have", c.name, name, typ.Name())
			}
		}
	}
}

// mergeOf merges two records of the same type through their Merge method.
func mergeOf(a, b reflect.Value) reflect.Value {
	return a.MethodByName("Merge").Call([]reflect.Value{b})[0]
}

// Merge does to each field what its declaration says. The derived, last and
// gap fields have tests of their own below.
func TestMinuteFieldsMergeAsDeclared(t *testing.T) {
	for _, c := range []struct {
		record any
		merges map[string]Merge
	}{
		{PortMinute{}, PortMinuteMerges},
		{DeviceMinute{}, DeviceMinuteMerges},
	} {
		typ := reflect.TypeOf(c.record)
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			merge := c.merges[f.Name]
			// with returns the zero record with the field set to v (nil: left
			// out — for a pointer, no value).
			with := func(v any) reflect.Value {
				r := reflect.New(typ).Elem()
				if v != nil {
					r.Field(i).Set(reflect.ValueOf(v))
				}
				return r
			}
			// check merges a and b both ways round and compares the field.
			check := func(a, b, want any) {
				t.Helper()
				for _, pair := range [][2]any{{a, b}, {b, a}} {
					got := mergeOf(with(pair[0]), with(pair[1])).Field(i).Interface()
					if !reflect.DeepEqual(got, want) && !(want == nil && reflect.ValueOf(got).IsNil()) {
						t.Errorf("%s.%s (%s): %v merged with %v = %v, want %v", typ.Name(), f.Name, merge,
							show(pair[0]), show(pair[1]), show(got), show(want))
					}
				}
			}
			pointer := f.Type.Kind() == reflect.Pointer
			switch merge {
			case MergeKey:
				switch f.Type {
				case reflect.TypeOf(""):
					check("sw48", "sw48", "sw48")
				case reflect.TypeOf(time.Time{}):
					check(mergeMinute, mergeMinute, mergeMinute)
				default:
					t.Errorf("%s.%s: a key of type %s this test does not know", typ.Name(), f.Name, f.Type)
				}
			case MergeSum:
				if pointer {
					check(ip(3), ip(4), ip(7))
					check(nil, ip(4), ip(4))
					check(nil, nil, nil)
				} else {
					check(int64(3), int64(4), int64(7))
				}
			case MergeMax:
				if pointer {
					check(ip(3), ip(9), ip(9))
					check(nil, ip(4), ip(4))
					check(nil, nil, nil)
				} else {
					check(int64(3), int64(9), int64(9))
				}
			case MergeMin:
				if pointer {
					check(ip(3), ip(9), ip(3))
					check(nil, ip(4), ip(4))
					check(nil, nil, nil)
				} else {
					check(int64(3), int64(9), int64(3))
				}
			case MergeOr:
				check(true, false, true)
				check(false, false, false)
			case MergeDerived, MergeLast, MergeGap:
			default:
				t.Errorf("%s.%s: merge %d is not one this test knows", typ.Name(), f.Name, merge)
			}
		}
	}
}

func show(v any) any {
	if p, ok := v.(*int64); ok {
		if p == nil {
			return "nil"
		}
		return *p
	}
	return v
}

// The averages of a merged port-minute come from its sums: 37.5 MB in 30 s
// and 75 MB in another 30 s are 15 Mbit/s over the minute, whatever each part
// called its own average.
func TestPortMinuteMergeDerivesTheAverages(t *testing.T) {
	a := PortMinute{DeviceID: "rtr", Interface: "ether1", Minute: mergeMinute,
		RxBytes: 37_500_000, TxBytes: 600, RxPackets: 30_000, TxPackets: 20, CoveredSeconds: 30,
		RxBpsAvg: 10_000_000, TxBpsAvg: 160, RxPpsAvg: 1000, TxPpsAvg: 1, RxBpsMax: 12_000_000, TxBpsMax: 300, Samples: 2}
	b := PortMinute{DeviceID: "rtr", Interface: "ether1", Minute: mergeMinute,
		RxBytes: 75_000_000, TxBytes: 300, RxPackets: 60_000, TxPackets: 9, CoveredSeconds: 30,
		RxBpsAvg: 20_000_000, TxBpsAvg: 80, RxPpsAvg: 2000, TxPpsAvg: 0, RxBpsMax: 21_000_000, TxBpsMax: 200, Samples: 2}
	want := PortMinute{DeviceID: "rtr", Interface: "ether1", Minute: mergeMinute,
		RxBytes: 112_500_000, TxBytes: 900, RxPackets: 90_000, TxPackets: 29, CoveredSeconds: 60,
		RxBpsAvg: 15_000_000, TxBpsAvg: 120, RxPpsAvg: 1500, TxPpsAvg: 0, RxBpsMax: 21_000_000, TxBpsMax: 300, Samples: 4}
	if got := a.Merge(b); !reflect.DeepEqual(got, want) {
		t.Errorf("a.Merge(b) =\n %+v, want\n %+v", got, want)
	}
	if got := b.Merge(a); !reflect.DeepEqual(got, want) {
		t.Errorf("b.Merge(a) =\n %+v, want\n %+v", got, want)
	}
}

func TestPerSecond(t *testing.T) {
	for _, c := range []struct{ sum, seconds, want int64 }{
		{120, 60, 2},
		{89, 60, 1},   // 1.48
		{90, 60, 2},   // 1.5 rounds up
		{29, 60, 0},   // 0.48
		{30, 60, 1},   // 0.5
		{100, 7, 14},  // 14.29
		{600, 0, 10},  // no coverage recorded: over the whole minute
		{600, -5, 10}, // nonsense is no coverage
		{0, 30, 0},
	} {
		if got := PerSecond(c.sum, c.seconds); got != c.want {
			t.Errorf("PerSecond(%d, %d) = %d, want %d", c.sum, c.seconds, got, c.want)
		}
	}
}

// The uptime of a merged device-minute is the one read last; a part that
// read none does not erase one.
func TestDeviceMinuteMergeKeepsTheLastUptime(t *testing.T) {
	at := func(s int) time.Time { return mergeMinute.Add(time.Duration(s) * time.Second) }
	part := func(uptime *int64, when time.Time) DeviceMinute {
		return DeviceMinute{DeviceID: "rtr", Minute: mergeMinute, UptimeSeconds: uptime, UptimeAt: when}
	}
	for _, c := range []struct {
		name       string
		a, b       DeviceMinute
		wantUptime *int64
		wantAt     time.Time
	}{
		{"the later read stands", part(ip(500), at(10)), part(ip(540), at(50)), ip(540), at(50)},
		{"also when it is lower: the device rebooted", part(ip(86400), at(10)), part(ip(12), at(50)), ip(12), at(50)},
		{"a part without an uptime keeps the other's", part(ip(500), at(10)), part(nil, time.Time{}), ip(500), at(10)},
		{"none in either", part(nil, time.Time{}), part(nil, time.Time{}), nil, time.Time{}},
		{"a row without a read time is older than any", part(ip(900), time.Time{}), part(ip(100), at(1)), ip(100), at(1)},
		{"the same second: the higher", part(ip(500), at(10)), part(ip(501), at(10)), ip(501), at(10)},
	} {
		for _, pair := range [][2]DeviceMinute{{c.a, c.b}, {c.b, c.a}} {
			got := pair[0].Merge(pair[1])
			if !reflect.DeepEqual(got.UptimeSeconds, c.wantUptime) || !got.UptimeAt.Equal(c.wantAt) {
				t.Errorf("%s: uptime %v read at %v, want %v at %v", c.name, show(got.UptimeSeconds), got.UptimeAt,
					show(c.wantUptime), c.wantAt)
			}
		}
	}
}

// A merged device-minute is a gap only when no part covers it, and then for
// the reason that ranks first — the order a collect half picks by.
func TestDeviceMinuteMergeGapReason(t *testing.T) {
	part := func(polled int64, reason string) DeviceMinute {
		return DeviceMinute{DeviceID: "rtr", Minute: mergeMinute, PolledSeconds: polled, GapReason: reason}
	}
	for _, c := range []struct {
		name string
		a, b DeviceMinute
		want string
	}{
		{"covered by one part", part(20, ""), part(0, GapNoBaseline), ""},
		{"covered by both", part(20, ""), part(25, ""), ""},
		{"unreachable before the restart, not yet polled after it", part(0, GapUnreachable), part(0, GapNotPolled), GapUnreachable},
		{"paused outranks everything", part(0, GapNoSession), part(0, GapPaused), GapPaused},
		{"protected outranks unreachable", part(0, GapUnreachable), part(0, GapProtected), GapProtected},
		{"the same reason", part(0, GapReadFailed), part(0, GapReadFailed), GapReadFailed},
		{"a reason this build does not know loses to a known one", part(0, "edge_restarting"), part(0, GapNotPolled), GapNotPolled},
		{"two unknown ones: the one that sorts first", part(0, "zz"), part(0, "aa"), "aa"},
		{"no reason loses to any", part(0, ""), part(0, "aa"), "aa"},
	} {
		for _, pair := range [][2]DeviceMinute{{c.a, c.b}, {c.b, c.a}} {
			if got := pair[0].Merge(pair[1]).GapReason; got != c.want {
				t.Errorf("%s: gap reason %q, want %q", c.name, got, c.want)
			}
		}
	}
	for i, r := range GapReasons {
		if GapRank(r) != i+1 {
			t.Errorf("GapRank(%q) = %d, want %d", r, GapRank(r), i+1)
		}
	}
	// The order is the one a collect half names one process's minute by
	// (poller.deviceMinuteRow): a merged minute must read as the same minute
	// seen whole would.
	want := []string{"paused", "protected", "unreachable", "read_failed", "no_session", "no_baseline", "not_polled"}
	if !reflect.DeepEqual(GapReasons, want) {
		t.Errorf("GapReasons = %q, want %q", GapReasons, want)
	}
}
