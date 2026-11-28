package poller

import (
	"context"
	"errors"
	"log"
	"net/netip"
	"sync"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/icmpprobe"
	"github.com/mikrotik-nms/backend/internal/routeros"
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

// HostPingSample runs one burst from the host to address, for t. The sample
// is never nil unless ctx was cancelled (shutdown, a client gone): the
// statistics, or — sent 0 — the error that kept the burst from running:
// polling off, outside MIKROTIK_NMS_PROBE_CIDRS, not permitted (with the
// fix), an unresolvable name, no route. No device is used, whatever the
// error. err is the prober's, for the API's mapping.
func HostPingSample(ctx context.Context, p HostProber, t queries.PingTarget, address string, count int) (*queries.PingSample, error) {
	s := &queries.PingSample{TargetID: t.ID, Address: address, ProbeFrom: queries.ProbeFromHost}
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

// HostTracerouteRun traces the path to t.Address from the host: the same
// vantage point as its pings. The run is nil only when ctx was cancelled;
// an error is stored in the run, with no hops.
func HostTracerouteRun(ctx context.Context, p HostProber, t queries.PingTarget) (*queries.TracerouteRun, error) {
	run := &queries.TracerouteRun{TargetID: t.ID, Address: t.Address, ProbeFrom: queries.ProbeFromHost}
	if p == nil {
		run.Error = ErrNoHostProber.Error()
		return run, ErrNoHostProber
	}
	res, err := p.Traceroute(ctx, icmpprobe.TraceRequest{Target: t.Address})
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, ctx.Err()
	}
	if err != nil {
		run.Error = err.Error()
		return run, err
	}
	// The host's rows, as the table and the API carry a device's.
	run.Hops = make([]routeros.TracerouteHop, 0, len(res.Hops))
	for _, h := range res.Hops {
		run.Hops = append(run.Hops, routeros.TracerouteHop{
			Hop: h.Hop, Address: h.Address, LossPct: h.LossPct, Sent: h.Sent,
			LastMs: h.LastMs, AvgMs: h.AvgMs, BestMs: h.BestMs, WorstMs: h.WorstMs, Status: h.Status,
		})
	}
	return run, nil
}

// hostTask resolves a host-sourced target to what is pinged: an internet
// target's address as configured; a watch's from the client cache — no
// device is chosen — cached back into the target for the UI. A watch
// without a known address records its error sample instead.
func (cp *ConnectivityPoller) hostTask(t queries.PingTarget) (probeTask, bool) {
	if t.Kind != "client" {
		return probeTask{target: t, address: t.Address}, true
	}
	addr, _, reason := queries.ResolveClientAddress(cp.db, &t)
	if addr != "" && addr != t.Address {
		_ = queries.UpdatePingTargetAddress(cp.db, t.ID, addr)
	}
	if reason != "" {
		cp.recordError(t, "", addr, reason)
		return probeTask{}, false
	}
	return probeTask{target: t, address: addr}, true
}

// probeFromHost pings the cycle's host-sourced targets, hostConcurrency at a
// time, and stores each sample. A lossy internet target gets a host
// traceroute (maybeAutoTraceroute: the same cooldown and cap as a device's).
func (cp *ConnectivityPoller) probeFromHost(ctx context.Context, tasks []probeTask, count int, lossThreshold float64) {
	work := make(chan probeTask)
	var wg sync.WaitGroup
	for range min(hostConcurrency, len(tasks)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range work {
				cp.probeOneFromHost(ctx, task, count, lossThreshold)
			}
		}()
	}
feed:
	for _, task := range tasks {
		select {
		case work <- task:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
}

// probeOneFromHost is one host-sourced target's burst. A panic is this
// target's: it is logged, and the worker goes on with the next.
func (cp *ConnectivityPoller) probeOneFromHost(ctx context.Context, task probeTask, count int, lossThreshold float64) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("connectivity: panic probing target %s from the host: %v", task.target.ID, r)
		}
	}()
	s, _ := HostPingSample(ctx, cp.host, task.target, task.address, count)
	if s == nil {
		return
	}
	task.absence.Mark(s)
	cp.persistAndPublish(s)
	if task.target.Kind != "client" && s.Error == "" && lossThreshold > 0 && s.LossPct >= lossThreshold {
		cp.maybeAutoTraceroute(ctx, task.target, queries.Device{})
	}
}
