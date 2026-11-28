package pingstats

import (
	"math"
	"testing"
)

func f(v float64) *float64 { return &v }

func same(got, want *float64) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return math.Abs(*got-*want) <= 1e-9
}

func show(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// Summarize is the statistics of a burst from its answered RTTs in probe
// order — the cases routeros.summarizePing's row-counting path has always
// been tested with, and the host prober's edge cases.
func TestSummarize(t *testing.T) {
	for _, tc := range []struct {
		name string
		sent int
		rtts []float64
		want Result
	}{
		{"one timeout between two replies", 3, []float64{5, 7},
			Result{Sent: 3, Received: 2, LossPct: 100.0 / 3.0, RTTMinMs: f(5), RTTAvgMs: f(6), RTTMaxMs: f(7), JitterMs: f(2)}},
		{"every probe answered", 2, []float64{11, 13},
			Result{Sent: 2, Received: 2, LossPct: 0, RTTMinMs: f(11), RTTAvgMs: f(12), RTTMaxMs: f(13), JitterMs: f(2)}},
		{"one reply has no jitter", 1, []float64{8.123},
			Result{Sent: 1, Received: 1, LossPct: 0, RTTMinMs: f(8.123), RTTAvgMs: f(8.123), RTTMaxMs: f(8.123)}},
		{"no reply", 5, nil, Result{Sent: 5, Received: 0, LossPct: 100}},
		{"nothing sent", 0, nil, Result{Sent: 0, Received: 0, LossPct: 100}},
		// Jitter follows the probe order, not the size order: 10 → 30 → 20.
		{"probe order", 3, []float64{10, 30, 20},
			Result{Sent: 3, Received: 3, LossPct: 0, RTTMinMs: f(10), RTTAvgMs: f(20), RTTMaxMs: f(30), JitterMs: f(15)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Summarize(tc.sent, tc.rtts)
			if got.Sent != tc.want.Sent || got.Received != tc.want.Received || math.Abs(got.LossPct-tc.want.LossPct) > 1e-9 {
				t.Errorf("sent/received/loss = %d/%d/%v, want %d/%d/%v", got.Sent, got.Received, got.LossPct,
					tc.want.Sent, tc.want.Received, tc.want.LossPct)
			}
			for _, c := range []struct {
				name      string
				got, want *float64
			}{
				{"RTTMinMs", got.RTTMinMs, tc.want.RTTMinMs},
				{"RTTAvgMs", got.RTTAvgMs, tc.want.RTTAvgMs},
				{"RTTMaxMs", got.RTTMaxMs, tc.want.RTTMaxMs},
				{"JitterMs", got.JitterMs, tc.want.JitterMs},
			} {
				if !same(c.got, c.want) {
					t.Errorf("%s = %v, want %v", c.name, show(c.got), show(c.want))
				}
			}
		})
	}
}

func TestJitter(t *testing.T) {
	if Jitter(nil) != nil || Jitter([]float64{3}) != nil {
		t.Error("jitter of fewer than two RTTs must be nil")
	}
	if got := Jitter([]float64{10, 12, 14}); !same(got, f(2)) {
		t.Errorf("Jitter(10, 12, 14) = %v, want 2", show(got))
	}
	if got := Jitter([]float64{10, 20}); !same(got, f(10)) {
		t.Errorf("Jitter(10, 20) = %v, want 10", show(got))
	}
}
