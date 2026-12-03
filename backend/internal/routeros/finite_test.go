package routeros

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

// A device may print anything where a number belongs. "nan" and "inf" parse
// as numbers, and are none that can be stored, charted or sent on — JSON
// cannot write them, so one in a ping sample would keep the sample out of
// the edge's outbox. They are read as if nothing had been printed.
func TestParseFinite(t *testing.T) {
	for in, want := range map[string]float64{"0": 0, " 12.5 ": 12.5, "-3": -3, "1e3": 1000} {
		if got, ok := parseFinite(in); !ok || got != want {
			t.Errorf("parseFinite(%q) = %v, %v; want %v", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "nan", "NaN", "inf", "+Inf", "-inf", "Infinity", "1e999", "ten", "0x"} {
		if got, ok := parseFinite(in); ok {
			t.Errorf("parseFinite(%q) = %v, want it refused", in, got)
		}
	}
}

func finite(t *testing.T, what string, v float64) {
	t.Helper()
	if math.IsNaN(v) || math.IsInf(v, 0) {
		t.Errorf("%s = %v", what, v)
	}
}

func TestNoResultHoldsANumberJSONCannotWrite(t *testing.T) {
	for _, junk := range []string{"nan", "NaN", "inf", "-Inf", "+Infinity"} {
		// A ping whose loss the device prints as no number: computed from
		// what was sent and received instead.
		ping := summarizePing([]map[string]string{
			{"seq": "0", "time": "10ms", "sent": "4", "received": "3", "packet-loss": junk, "min-rtt": "10ms", "avg-rtt": "10ms", "max-rtt": "10ms"},
		}, 4)
		if ping.LossPct != 25 {
			t.Errorf("packet-loss=%s: loss = %v, want the 25 %% that 3 of 4 gives", junk, ping.LossPct)
		}
		if _, err := json.Marshal(ping); err != nil {
			t.Errorf("packet-loss=%s: the result cannot be written: %v", junk, err)
		}

		// A traceroute hop: no loss figure, no times.
		hops := summarizeTraceroute([]map[string]string{
			{".section": "0", "address": "192.0.2.1", "sent": "3", "loss": junk, "status": "", "last": junk, "avg": junk, "best": junk, "worst": junk},
		})
		if len(hops) != 1 {
			t.Fatalf("loss=%s: %d hops", junk, len(hops))
		}
		finite(t, "hop loss", hops[0].LossPct)
		if hops[0].LastMs != nil || hops[0].AvgMs != nil || hops[0].BestMs != nil || hops[0].WorstMs != nil {
			t.Errorf("times printed as %s were taken for times: %+v", junk, hops[0])
		}
		if _, err := json.Marshal(hops); err != nil {
			t.Errorf("loss=%s: the hops cannot be written: %v", junk, err)
		}

		// A download whose size is no number is one without a size: an error,
		// not a throughput.
		speed, err := summarizeFetch([]map[string]string{{"status": "finished", "downloaded": junk, "total": "1000", "duration": "8s"}}, 9*time.Second)
		if err == nil || speed.Mbps != nil || speed.Bytes != 0 {
			t.Errorf("downloaded=%s: %+v, %v; want no figure and an error", junk, speed, err)
		}
	}
	// Nor is a negative size one.
	if speed, err := summarizeFetch([]map[string]string{{"status": "finished", "downloaded": "-5", "total": "1000", "duration": "8s"}}, 9*time.Second); err == nil || speed.Mbps != nil {
		t.Errorf("downloaded=-5: %+v, %v; want no figure and an error", speed, err)
	}
}
