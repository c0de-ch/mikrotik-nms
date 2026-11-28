// Package pingstats holds the statistics of one ping burst: the result shape
// every probe source returns — a RouterOS device's /ping (routeros.RunPing)
// and the NMS host's own ICMP prober (internal/icmpprobe) — and the
// arithmetic behind it, so the two cannot drift apart.
//
// It is pure (no I/O) and imports only the standard library's math: the host
// prober moves to the edge binary in M2 and links it, and so does the device
// package.
package pingstats

import "math"

// Result summarizes one burst. RTTs are in milliseconds; the RTT pointers are
// nil when no reply came back, JitterMs also when fewer than two did.
// routeros.PingResult is an alias of it.
type Result struct {
	Sent     int
	Received int
	LossPct  float64
	RTTMinMs *float64
	RTTAvgMs *float64
	RTTMaxMs *float64
	JitterMs *float64
}

// Summarize builds the result of a burst of sent probes from the RTTs of the
// ones answered, in probe order: received is len(rtts), the loss the share
// of probes without a reply (100 % when nothing was sent), min/avg/max over
// the RTTs and the jitter of their sequence (Jitter).
func Summarize(sent int, rtts []float64) Result {
	res := Result{Sent: sent, Received: len(rtts), LossPct: 100}
	if sent > 0 {
		res.LossPct = float64(sent-len(rtts)) * 100 / float64(sent)
	}
	if len(rtts) > 0 {
		minV, maxV, sum := rtts[0], rtts[0], 0.0
		for _, v := range rtts {
			minV = math.Min(minV, v)
			maxV = math.Max(maxV, v)
			sum += v
		}
		avg := sum / float64(len(rtts))
		res.RTTMinMs = &minV
		res.RTTMaxMs = &maxV
		res.RTTAvgMs = &avg
	}
	res.JitterMs = Jitter(rtts)
	return res
}

// Jitter is the mean absolute difference of consecutive RTTs, in the order
// given (probe order); nil with fewer than two.
func Jitter(rtts []float64) *float64 {
	if len(rtts) < 2 {
		return nil
	}
	var diffSum float64
	for i := 1; i < len(rtts); i++ {
		diffSum += math.Abs(rtts[i] - rtts[i-1])
	}
	j := diffSum / float64(len(rtts)-1)
	return &j
}
