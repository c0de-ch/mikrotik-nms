package poller

import (
	"context"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// defaultConnectivityInterval is the probe-cycle period when the admin hasn't
// configured connectivity_interval.
const defaultConnectivityInterval = 30 * time.Second

// defaultConnectivityPingCount is the pings-per-probe burst size when the admin
// hasn't configured connectivity_ping_count. Clamped to 1..10 so a burst
// (count × 1s interval) stays well under the /ping command's deadline.
const defaultConnectivityPingCount = 5

// ConnectivityPoller runs periodic ICMP probes against the configured
// ping_targets — from the NMS host's own prober for a target whose
// EffectiveProbeFrom is "host" (the plain internet targets and the client
// watches), FROM RouterOS devices (/ping over the API) for the rest — and
// reports each probe's outcome, so the loss/RTT/jitter series are stored and
// each sample is told to the browsers on connectivity.sample.
//
// It is a collect half built on the seams: the targets come from Config
// already resolved (Config.Probes: a watch's address, probing device and
// presence are central's to judge), a device's /ping runs on its link from
// Exec and a traceroute on a session of its own from Dedicated, and each
// outcome is reported to Sink — a KindProbePing per probe, a KindTracerouteRun
// per traceroute, a KindProbeSignal per new signal reading of a watched
// client — whose apply half stores it and tells the browsers.
//
// Per cycle:
//  1. Take the resolved probes and group the device-sourced ones by probing
//     device; a host-sourced one needs no device.
//  2. Run the groups concurrently — the per-client mutex in
//     routeros.RunCommand serializes same-device commands anyway, so probes
//     within a group run sequentially — and the host's beside them
//     (probeFromHost).
//  3. Record the watched clients' wifi signal from the wifi tracker's reads.
//
// A probe that cannot run still reports a sample (sent=0, error set) so the
// time series shows "no data" gaps honestly. A probe whose probing device's
// polling is paused is skipped without a sample: paused minutes are gaps
// with no rows, and the device gets nothing but liveness pings.
type ConnectivityPoller struct {
	config    edgeproto.ConfigSource
	exec      routeros.DeviceExec
	dedicated routeros.DedicatedExec
	sink      edgeproto.Sink
	// closeSession ends a device's session after a panic while probing from
	// it.
	closeSession sessionCloser
	interval     time.Duration
	now          func() time.Time

	// Auto-traceroute state: per-target cooldown so a sustained dropoff doesn't
	// re-trace every cycle, plus a small global semaphore so a flood of lossy
	// targets can't spawn unbounded dedicated-session goroutines.
	traceMu      sync.Mutex
	traceLastRun map[string]time.Time
	traceSem     chan struct{}

	// wifi is where a watched client's signal comes from (UseWifiReadings);
	// signalAt is the registration read each watched MAC's last stored sample
	// was taken from. Both belong to the poll goroutine.
	wifi     WifiReadings
	signalAt map[string]time.Time

	// host is the NMS host's prober (UseHostProber).
	host HostProber
}

// WifiReadings is the wifi tracker as the connectivity poller sees it: the
// latest registration read that lists a client (WifiTracker.Reading).
type WifiReadings interface {
	Reading(mac string) (WifiReading, bool)
}

// UseWifiReadings names the source of the watched clients' signal samples.
// Without one no signal is recorded. Call before Run.
func (cp *ConnectivityPoller) UseWifiReadings(src WifiReadings) {
	cp.wifi = src
}

// autoTracerouteCooldown is the minimum spacing between auto-captured
// traceroutes for one target.
const autoTracerouteCooldown = 10 * time.Minute

// tracerouteTimeout bounds one /tool/traceroute run (20 hops × count=1 against
// an unresponsive path stays under this).
const tracerouteTimeout = 45 * time.Second

// NewConnectivityPoller builds the loop on s; Run starts it. interval is the
// cycle period while connectivity_interval is unset; closeSession ends a
// device's session after a panic while probing from it (nil: none is
// ended); now is the loop's clock (nil: time.Now).
func NewConnectivityPoller(s Seams, interval time.Duration, closeSession sessionCloser, now func() time.Time) *ConnectivityPoller {
	if now == nil {
		now = time.Now
	}
	return &ConnectivityPoller{
		config:       s.Config,
		exec:         s.Exec,
		dedicated:    s.Dedicated,
		sink:         s.Sink,
		closeSession: closeSession,
		interval:     interval,
		now:          now,
		traceLastRun: make(map[string]time.Time),
		traceSem:     make(chan struct{}, 2),
		signalAt:     make(map[string]time.Time),
	}
}

// currentInterval reads the runtime-tunable connectivity_interval (seconds),
// falling back to the constructed interval. Re-read each cycle so a Settings
// change applies without a backend restart. Values are bounded to a day: a
// huge pasted number would overflow the Duration multiply into a negative
// timer, turning the loop into a device-flooding hot loop.
func (cp *ConnectivityPoller) currentInterval() time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(cp.config.Setting("connectivity_interval"))); err == nil && n > 0 && n <= 86400 {
		return time.Duration(n) * time.Second
	}
	return cp.interval
}

// pingCount reads the runtime-tunable connectivity_ping_count, clamped to
// 1..10, falling back to the package default.
func (cp *ConnectivityPoller) pingCount() int {
	count := defaultConnectivityPingCount
	if n, err := strconv.Atoi(strings.TrimSpace(cp.config.Setting("connectivity_ping_count"))); err == nil {
		count = n
	}
	return min(max(count, 1), 10)
}

// tracerouteLossThreshold reads the runtime-tunable traceroute_loss_threshold
// (percent). A returned 0 means auto-capture is DISABLED — unset,
// unparseable or out-of-range (outside 0..100) values all disable it rather
// than guessing.
func (cp *ConnectivityPoller) tracerouteLossThreshold() float64 {
	n, err := strconv.ParseFloat(strings.TrimSpace(cp.config.Setting("traceroute_loss_threshold")), 64)
	if err != nil || n <= 0 || n > 100 {
		return 0
	}
	return n
}

func (cp *ConnectivityPoller) Run(ctx context.Context) {
	// Run shortly after startup (short delay for device connections to establish)
	select {
	case <-ctx.Done():
		return
	case <-time.After(15 * time.Second):
	}
	cp.safePoll(ctx)

	for {
		timer := time.NewTimer(cp.currentInterval())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			cp.safePoll(ctx)
		}
	}
}

func (cp *ConnectivityPoller) safePoll(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("connectivity: panic: %v", r)
		}
	}()
	start := cp.now()
	cp.poll(ctx)
	// The next timer only starts after poll() returns, so an overlong cycle
	// silently stretches the effective sampling interval. Make that visible.
	if elapsed, want := cp.now().Sub(start), cp.currentInterval(); elapsed > want {
		log.Printf("connectivity: poll cycle took %s, longer than the %s interval — samples will be spaced further apart (reduce targets per device or the ping count)", elapsed.Round(time.Second), want)
	}
}

func (cp *ConnectivityPoller) poll(ctx context.Context) {
	probes, err := cp.config.Probes()
	if err != nil {
		log.Printf("connectivity: list targets: %v", err)
		return
	}
	if len(probes) == 0 {
		return // nothing watched — keep the idle cycle free of any device traffic
	}
	specs, err := cp.config.Devices()
	if err != nil {
		log.Printf("connectivity: list devices: %v", err)
		return
	}
	devices := make(map[string]*edgeproto.DeviceSpec, len(specs))
	for i := range specs {
		devices[specs[i].ID] = &specs[i]
	}

	// Group the device-sourced probes by probing device; a host-sourced one
	// needs no device.
	groups := make(map[string][]edgeproto.ProbeSpec)
	var hostProbes []edgeproto.ProbeSpec
	watched := make(map[string]bool)
	for _, p := range probes {
		select {
		case <-ctx.Done():
			return
		default:
		}
		// Every watch's signal is recorded, wherever it pings from.
		if p.Watch && p.MAC != "" {
			watched[p.MAC] = true
		}
		switch {
		case p.AddressReused:
			// A watch of an away client still pings, unless the address it
			// left behind is another client's by now.
			cp.report(ctx, p, edgeproto.ProbePing{FromHost: p.FromHost, Address: p.Address,
				Error: ClientAwayError, AwaySince: p.AwaySince})
		case p.Unresolved != "":
			cp.report(ctx, p, notRun(p, p.Unresolved))
		case p.FromHost:
			hostProbes = append(hostProbes, p)
		default:
			reason, paused := probingDevice(p, devices)
			switch {
			case paused:
			case reason != "":
				cp.report(ctx, p, notRun(p, reason))
			default:
				groups[p.DeviceID] = append(groups[p.DeviceID], p)
			}
		}
	}

	count := cp.pingCount()
	lossThreshold := cp.tracerouteLossThreshold()

	// Probe each device's group concurrently; within a group sequentially (the
	// per-client mutex serializes same-device API commands anyway).
	var wg sync.WaitGroup
	for devID, group := range groups {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					log.Printf("connectivity: panic probing via device %s: %v", devID, r)
					if cp.closeSession != nil {
						cp.closeSession(devID)
					}
				}
			}()
			cp.probeFromDevice(ctx, devID, group, count, lossThreshold)
		}()
	}
	// The host's probes, beside the devices'.
	if len(hostProbes) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					log.Printf("connectivity: panic probing from the host: %v", r)
				}
			}()
			cp.probeFromHost(ctx, hostProbes, count, lossThreshold)
		}()
	}
	wg.Wait()

	// Signal phase: the watched clients' wifi signal, from the wifi tracker.
	cp.collectSignals(ctx, watched)
}

// probingDevice judges the device a device-sourced probe is to run on: the
// reason the probe cannot run, or paused when the device's polling is paused
// or protect mode backs off from it — it refuses device pings at L1 and L2
// (the probe is skipped without a sample, which is logged once per pause or
// episode).
func probingDevice(p edgeproto.ProbeSpec, devices map[string]*edgeproto.DeviceSpec) (reason string, paused bool) {
	if p.DeviceID == "" {
		return "no probing device configured", false
	}
	dev := devices[p.DeviceID]
	switch {
	case dev == nil:
		return "probing device no longer exists", false
	case dev.Paused:
		pauseLog.skipUntil("connectivity probes", dev.ID, dev.Name, dev.PausedUntil)
		return "", true
	case dev.Protect.Protected():
		pauseLog.skipProtected("connectivity probes", dev.ID, dev.Name, dev.Protect)
		return "", true
	case !dev.Online:
		return "probing device is " + dev.Status, false
	}
	return "", false
}

// probeFromDevice runs a device's probes one after the other on its link
// from Exec, and reports each.
func (cp *ConnectivityPoller) probeFromDevice(ctx context.Context, deviceID string, probes []edgeproto.ProbeSpec, count int, lossThreshold float64) {
	link := cp.exec.Device(ctx, deviceID)
	if link == nil {
		for _, p := range probes {
			cp.report(ctx, p, notRun(p, "no API connection to probing device"))
		}
		return
	}
	for _, p := range probes {
		select {
		case <-ctx.Done():
			return
		default:
		}
		res, err := routeros.RunPing(link, routeros.PingOptions{
			Address:    p.Address,
			Count:      count,
			SrcAddress: p.SrcAddress,
			Interface:  p.SrcInterface,
		})
		if err != nil {
			cp.report(ctx, p, notRun(p, err.Error()))
			continue
		}
		body := edgeproto.ProbePing{
			DeviceID: deviceID, Address: p.Address, Sent: res.Sent, Received: res.Received, LossPct: res.LossPct,
			RTTMinMs: res.RTTMinMs, RTTAvgMs: res.RTTAvgMs, RTTMaxMs: res.RTTMaxMs, JitterMs: res.JitterMs,
		}
		markAway(&body, p.AwaySince)
		cp.report(ctx, p, body)
		// Auto-capture the path during a dropoff: an internet target whose
		// probe RAN (no error) but lost >= threshold gets an async
		// traceroute, so the lossy route is recorded while it's happening.
		if !p.Watch && lossThreshold > 0 && res.LossPct >= lossThreshold {
			cp.maybeAutoTraceroute(ctx, p)
		}
	}
}

// notRun is the sample of a probe that could not run: sent=0, no RTTs, and
// why, from where it was to run.
func notRun(p edgeproto.ProbeSpec, reason string) edgeproto.ProbePing {
	return edgeproto.ProbePing{FromHost: p.FromHost, DeviceID: p.DeviceID, Address: p.Address, Error: reason}
}

// markAway turns the sample of an away client's unanswered probe into an
// away sample: the client is not there, which is not packet loss. A probe
// that was answered, or could not run, is left as it is, and so is every
// sample of a client that is not away (since zero). The rule is
// Absence.Mark's, which the API's run-now applies to its sample.
func markAway(b *edgeproto.ProbePing, since time.Time) {
	if since.IsZero() || b.Error != "" || b.Received > 0 {
		return
	}
	b.Sent, b.LossPct = 0, 0
	b.RTTMinMs, b.RTTAvgMs, b.RTTMaxMs, b.JitterMs = nil, nil, nil, nil
	b.Error, b.AwaySince = ClientAwayError, since
}

// report hands a probe's sample to Sink. What was measured is stored even
// while the loop is stopping.
func (cp *ConnectivityPoller) report(ctx context.Context, p edgeproto.ProbeSpec, body edgeproto.ProbePing) {
	err := cp.sink.Emit(context.WithoutCancel(ctx), nil, edgeproto.Observation{
		Kind: edgeproto.KindProbePing, Subject: p.TargetID, ObservedAt: cp.now().UTC(), Body: body,
	})
	if err != nil {
		log.Printf("connectivity: store sample for target %s: %v", p.TargetID, err)
	}
}

// maybeAutoTraceroute fires an async traceroute for a lossy internet target.
// Per-target cooldown (autoTracerouteCooldown) plus the global traceSem bound
// (cap 2) keep a flood of lossy targets from spawning unbounded goroutines —
// when the bound is hit the capture is simply skipped (the cooldown is only
// recorded for runs that actually start, so the next cycle retries). The
// shared TryBeginRun guard additionally keeps it from overlapping an API
// run-now traceroute for the same target.
//
// The trace runs where the target pings from: a host-sourced target's from
// the host (traceFromHost), a device-sourced one's on a session of its own
// from Dedicated (traceFromDevice) — a 20-hop run against an unresponsive
// path takes up to ~45s, and on the pooled session every other poller's
// command would wait behind it, past its own deadline.
func (cp *ConnectivityPoller) maybeAutoTraceroute(ctx context.Context, p edgeproto.ProbeSpec) {
	cp.traceMu.Lock()
	if last, ok := cp.traceLastRun[p.TargetID]; ok && cp.now().Sub(last) < autoTracerouteCooldown {
		cp.traceMu.Unlock()
		return
	}
	select {
	case cp.traceSem <- struct{}{}:
	default:
		cp.traceMu.Unlock()
		return // too many traceroutes already in flight
	}
	// Shared run guard with the API's run-now endpoint: if a manual traceroute
	// for this target is mid-flight, skip WITHOUT recording the cooldown so the
	// next cycle retries.
	if !TryBeginRun("traceroute:" + p.TargetID) {
		<-cp.traceSem
		cp.traceMu.Unlock()
		return
	}
	cp.traceLastRun[p.TargetID] = cp.now()
	cp.traceMu.Unlock()

	go func() {
		defer EndRun("traceroute:" + p.TargetID)
		defer func() { <-cp.traceSem }()
		defer func() {
			if r := recover(); r != nil {
				log.Printf("connectivity: panic in auto-traceroute for target %s: %v", p.TargetID, r)
			}
		}()

		var run edgeproto.TracerouteRun
		if p.FromHost {
			tctx, cancel := context.WithTimeout(ctx, tracerouteTimeout)
			traced, _ := traceFromHost(tctx, cp.host, p.Address)
			cancel()
			if traced == nil {
				return // shutting down
			}
			run = *traced
		} else {
			var refused error
			if run, refused = traceFromDevice(ctx, cp.dedicated, p); refused != nil {
				// The slow lane said no (its limits, protect mode): nothing
				// was traced, and nothing is kept.
				log.Printf("connectivity: auto-traceroute for target %s not run: %v", p.TargetID, refused)
				return
			}
		}
		err := cp.sink.Emit(context.WithoutCancel(ctx), nil, edgeproto.Observation{
			Kind: edgeproto.KindTracerouteRun, Subject: p.TargetID, ObservedAt: cp.now().UTC(), Body: run,
		})
		if err != nil {
			log.Printf("connectivity: store traceroute run for target %s: %v", p.TargetID, err)
		}
	}()
}

// traceFromDevice traces the path to p's address from its probing device,
// on a session of its own (exec), from p's source address and interface: the
// final hop table, or — no hops — why there is none (no session, a trap, a
// timeout). refused is non-nil when the slow lane did not let the session
// open: nothing was traced.
func traceFromDevice(ctx context.Context, exec routeros.DedicatedExec, p edgeproto.ProbeSpec) (run edgeproto.TracerouteRun, refused error) {
	run = edgeproto.TracerouteRun{DeviceID: p.DeviceID, Address: p.Address}
	link, end, err := exec.Dedicated(ctx, p.DeviceID, tracerouteTimeout)
	if slowRefusal(err) {
		return run, err
	}
	if err != nil {
		run.Error = err.Error()
		return run, nil
	}
	defer end()
	hops, err := routeros.Traceroute(link, p.Address, p.SrcAddress, p.SrcInterface)
	if err != nil {
		run.Error = err.Error()
		return run, nil
	}
	run.Hops = hops
	return run, nil
}

// collectSignals reports a ProbeSignal for each watched MAC from the wifi
// tracker's registration reads. It sends no command: the tables are read
// once, by the tracker, on each controller's own cadence and only on devices
// with a wireless package — this loop used to print them on every online
// device every cycle, three trapping prints on a switch.
//
// One sample per registration read, stamped with the time of that read: a
// client on a C1 access point gets a point every 5 minutes, one whose
// controller is paused or unreachable gets none until it is read again. A
// sample that could not be stored is reported again on the next cycle while
// it is still the latest read.
func (cp *ConnectivityPoller) collectSignals(ctx context.Context, watched map[string]bool) {
	for mac := range cp.signalAt {
		if !watched[mac] {
			delete(cp.signalAt, mac)
		}
	}
	if cp.wifi == nil {
		return
	}
	for mac := range watched {
		r, ok := cp.wifi.Reading(mac)
		if !ok || !r.At.After(cp.signalAt[mac]) {
			continue
		}
		err := cp.sink.Emit(context.WithoutCancel(ctx), nil, edgeproto.Observation{
			Kind: edgeproto.KindProbeSignal, Subject: mac, ObservedAt: r.At,
			Body: edgeproto.ProbeSignal{AP: r.AP, SSID: r.SSID, Band: r.Band, SignalDBm: parseSignalDBm(r.Signal),
				TxRate: r.TxRate, RxRate: r.RxRate},
		})
		if err != nil {
			log.Printf("connectivity: store signal sample for %s: %v", mac, err)
			continue
		}
		cp.signalAt[mac] = r.At
	}
}

// parseSignalDBm extracts the leading integer dBm from a registration-table
// signal string, which may look like "-62 dBm", "-65@HT20-...", or just "-58".
// Returns nil when no leading integer is present.
func parseSignalDBm(s string) *int {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	i := 0
	if s[0] == '-' || s[0] == '+' {
		i = 1
	}
	j := i
	for j < len(s) && s[j] >= '0' && s[j] <= '9' {
		j++
	}
	if j == i {
		return nil
	}
	v, err := strconv.Atoi(s[:j])
	if err != nil {
		return nil
	}
	return &v
}
