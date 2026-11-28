package poller

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/icmpprobe"
	"github.com/mikrotik-nms/backend/internal/pingstats"
)

// planHostProber is the NMS host's ICMP prober in the call-plan hour, wired
// where Manager.Start wires the real one (UseHostProber). It opens no socket
// — no ICMP in the golden runs — and answers every burst with the same RTTs:
// what the hour records is that the host-sourced targets were pinged, when,
// and how often, not a network's timing. It records each burst on the
// simulated clock.
type planHostProber struct {
	now func() time.Time

	mu     sync.Mutex
	pings  []planHostPing
	traces []string
}

// planHostPing is one burst the prober was asked for.
type planHostPing struct {
	at     time.Time
	target string
	count  int
}

// planHostRTTs are the fake's answers, in probe order (milliseconds: a
// host next to its targets).
var planHostRTTs = []float64{0.42, 0.38, 0.45, 0.40, 0.41, 0.39, 0.44, 0.43, 0.37, 0.46}

func (p *planHostProber) Check(_ context.Context, target string) (netip.Addr, error) {
	return netip.ParseAddr(target)
}

func (p *planHostProber) Ping(ctx context.Context, req icmpprobe.PingRequest) (icmpprobe.PingResult, error) {
	addr, err := p.Check(ctx, req.Target)
	if err != nil {
		return icmpprobe.PingResult{}, err
	}
	count := min(max(req.Count, 1), len(planHostRTTs))
	p.mu.Lock()
	p.pings = append(p.pings, planHostPing{at: p.now(), target: req.Target, count: count})
	p.mu.Unlock()
	return icmpprobe.PingResult{Address: addr, Result: pingstats.Summarize(count, planHostRTTs[:count])}, nil
}

// Traceroute: every probe of the hour is answered, so none is expected
// (checkOutcome fails on one).
func (p *planHostProber) Traceroute(_ context.Context, req icmpprobe.TraceRequest) (icmpprobe.TraceResult, error) {
	p.mu.Lock()
	p.traces = append(p.traces, req.Target)
	p.mu.Unlock()
	return icmpprobe.TraceResult{}, errors.New("call plan: no host traceroute is expected in the hour")
}

func (p *planHostProber) State() icmpprobe.State {
	return icmpprobe.State{Status: icmpprobe.StatusOK, IPv4: icmpprobe.StatusOK, IPv6: icmpprobe.StatusOK}
}

// bursts counts the bursts per target, and the counts they asked for.
func (p *planHostProber) bursts() (perTarget map[string]int, counts map[int]int, traces int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	perTarget, counts = map[string]int{}, map[int]int{}
	for _, b := range p.pings {
		perTarget[b.target]++
		counts[b.count]++
	}
	return perTarget, counts, len(p.traces)
}
