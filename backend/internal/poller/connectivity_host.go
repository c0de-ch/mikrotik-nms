package poller

import (
	"context"
	"errors"
	"log"
	"net/netip"
	"sync"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/icmpprobe"
)

// HostProber is the NMS host's own ICMP prober as the connectivity poller
// and the API use it: an *icmpprobe.Prober, or the call-plan harness's fake.
// The plain internet targets and the client watches ping from it — a
// target's EffectiveProbeFrom is "host" — instead of from a RouterOS
// device's CPU.
type HostProber interface {
	Check(ctx context.Context, target string) (netip.Addr, error)
	Ping(ctx context.Context, req icmpprobe.PingRequest) (icmpprobe.PingResult, error)
	Traceroute(ctx context.Context, req icmpprobe.TraceRequest) (icmpprobe.TraceResult, error)
	State() icmpprobe.State
}

// newHostProber is the prober NewManager builds: it opens nothing until it
// is used, and its fence is icmpprobe's policy, which main installs.
func newHostProber() HostProber { return icmpprobe.New(icmpprobe.Config{}) }

// hostConcurrency bounds the host-sourced targets of one cycle probed at
// once; they run beside the device groups.
const hostConcurrency = 4

// ErrNoHostProber is the error of a host-sourced probe on a poller or a
// server that has no prober (tests that wire none).
var ErrNoHostProber = errors.New("host pings are not available on this instance")

// UseHostProber names the prober the host-sourced targets ping from.
// Without one they record ErrNoHostProber. Call before Run.
func (cp *ConnectivityPoller) UseHostProber(p HostProber) {
	cp.host = p
}

// pingFromHost runs one burst from the host to address. The sample is never
// nil unless ctx was cancelled (shutdown, a client gone): the statistics,
// or — sent 0 — the error that kept the burst from running: polling off,
// outside MIKROTIK_NMS_PROBE_CIDRS, not permitted (with the fix), an
// unresolvable name, no route. No device is used, whatever the error. err is
// the prober's, for the API's mapping. The scheduled loop and the API's
// run-now (HostPingSample) ping through it alike.
func pingFromHost(ctx context.Context, p HostProber, address string, count int) (*edgeproto.ProbePing, error) {
	s := &edgeproto.ProbePing{FromHost: true, Address: address}
	if p == nil {
		s.Error = ErrNoHostProber.Error()
		return s, ErrNoHostProber
	}
	res, err := p.Ping(ctx, icmpprobe.PingRequest{Target: address, Count: count})
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, ctx.Err()
	}
	if err != nil {
		s.Error = err.Error()
		return s, err
	}
	s.Sent, s.Received, s.LossPct = res.Sent, res.Received, res.LossPct
	s.RTTMinMs, s.RTTAvgMs, s.RTTMaxMs, s.JitterMs = res.RTTMinMs, res.RTTAvgMs, res.RTTMaxMs, res.JitterMs
	return s, nil
}

// traceFromHost traces the path to address from the host: the same vantage
// point as its pings. The run is nil only when ctx was cancelled; an error
// is stored in the run, with no hops. The scheduled loop and the API's
// run-now (HostTracerouteRun) trace through it alike.
func traceFromHost(ctx context.Context, p HostProber, address string) (*edgeproto.TracerouteRun, error) {
	run := &edgeproto.TracerouteRun{FromHost: true, Address: address}
	if p == nil {
		run.Error = ErrNoHostProber.Error()
		return run, ErrNoHostProber
	}
	res, err := p.Traceroute(ctx, icmpprobe.TraceRequest{Target: address})
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, ctx.Err()
	}
	if err != nil {
		run.Error = err.Error()
		return run, err
	}
	// The host's rows, as the table and the API carry a device's.
	run.Hops = make([]edgeproto.TracerouteHop, 0, len(res.Hops))
	for _, h := range res.Hops {
		run.Hops = append(run.Hops, edgeproto.TracerouteHop{
			Hop: h.Hop, Address: h.Address, LossPct: h.LossPct, Sent: h.Sent,
			LastMs: h.LastMs, AvgMs: h.AvgMs, BestMs: h.BestMs, WorstMs: h.WorstMs, Status: h.Status,
		})
	}
	return run, nil
}

// probeFromHost pings the cycle's host-sourced probes, hostConcurrency at a
// time, and reports each sample. A lossy internet target gets a host
// traceroute (maybeAutoTraceroute: the same cooldown and cap as a device's).
func (cp *ConnectivityPoller) probeFromHost(ctx context.Context, probes []edgeproto.ProbeSpec, count int, lossThreshold float64) {
	work := make(chan edgeproto.ProbeSpec)
	var wg sync.WaitGroup
	for range min(hostConcurrency, len(probes)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range work {
				cp.probeOneFromHost(ctx, p, count, lossThreshold)
			}
		}()
	}
feed:
	for _, p := range probes {
		select {
		case work <- p:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
}

// probeOneFromHost is one host-sourced probe's burst. A panic is this
// probe's: it is logged, and the worker goes on with the next.
func (cp *ConnectivityPoller) probeOneFromHost(ctx context.Context, p edgeproto.ProbeSpec, count int, lossThreshold float64) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("connectivity: panic probing target %s from the host: %v", p.TargetID, r)
		}
	}()
	s, _ := pingFromHost(ctx, cp.host, p.Address, count)
	if s == nil {
		return
	}
	markAway(s, p.AwaySince)
	cp.report(ctx, p, *s)
	if !p.Watch && s.Error == "" && lossThreshold > 0 && s.LossPct >= lossThreshold {
		cp.maybeAutoTraceroute(ctx, p)
	}
}
