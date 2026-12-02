package ingest

import (
	"fmt"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// PingSample is a probe of target as ping_samples stores it and the API and
// browsers are given it. RecordedAt is left to the insert (its time, as
// before the split).
func PingSample(targetID string, p edgeproto.ProbePing) *queries.PingSample {
	s := &queries.PingSample{
		TargetID: targetID, DeviceID: p.DeviceID, Address: p.Address,
		Sent: p.Sent, Received: p.Received, LossPct: p.LossPct,
		RTTMinMs: p.RTTMinMs, RTTAvgMs: p.RTTAvgMs, RTTMaxMs: p.RTTMaxMs, JitterMs: p.JitterMs,
		Error: p.Error, ProbeFrom: queries.ProbeFromDevice,
	}
	if p.FromHost {
		s.ProbeFrom = queries.ProbeFromHost
	}
	if !p.AwaySince.IsZero() {
		since := p.AwaySince
		s.AwaySince = &since
	}
	return s
}

// ApplyProbePing stores a probe of a ping target as a sample
// (edgeproto.KindProbePing; queries.InsertPingSample), recorded_at the time
// of the insert (v1) or of the probe (v2). Its notice gives the browsers the
// stored sample, id included, on connectivity.sample. A target that is gone
// cannot be stored against (its samples reference it), which fails the apply.
func ApplyProbePing(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) ([]Notice, error) {
	p, ok := o.Body.(edgeproto.ProbePing)
	if !ok {
		return nil, fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.ProbePing", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" {
		return nil, fmt.Errorf("ingest: %s without a target", o.Kind)
	}
	sample := PingSample(o.Subject, p)
	sample.RecordedAt = at.Time() // v1: zero, the time of the insert
	if err := queries.InsertPingSample(tx, sample); err != nil {
		return nil, fmt.Errorf("ingest: ping sample of target %s: %w", o.Subject, err)
	}
	return []Notice{{Topic: "connectivity.sample", Data: sample}}, nil
}

// ApplyProbeSignal stores a watched client's signal
// (edgeproto.KindProbeSignal; queries.InsertClientSignalSample), recorded_at
// the time of the registration read it came from. The browsers are told
// nothing: the client's timeline reads it when asked.
func ApplyProbeSignal(tx queries.DBTX, o edgeproto.Observation) error {
	sig, ok := o.Body.(edgeproto.ProbeSignal)
	if !ok {
		return fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.ProbeSignal", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" {
		return fmt.Errorf("ingest: %s without a client", o.Kind)
	}
	err := queries.InsertClientSignalSample(tx, &queries.ClientSignalSample{
		MACAddress: o.Subject, APName: sig.AP, SSID: sig.SSID, Band: sig.Band, SignalDBm: sig.SignalDBm,
		TxRate: sig.TxRate, RxRate: sig.RxRate, RecordedAt: o.ObservedAt.UTC(),
	})
	if err != nil {
		return fmt.Errorf("ingest: signal sample of %s: %w", o.Subject, err)
	}
	return nil
}

// TracerouteRun is a traceroute of target as traceroute_runs stores it and
// the API and browsers are given it. RecordedAt is left to the insert (its
// time, as before the split).
func TracerouteRun(targetID string, r edgeproto.TracerouteRun) *queries.TracerouteRun {
	run := &queries.TracerouteRun{TargetID: targetID, Address: r.Address, Hops: r.Hops, Error: r.Error,
		ProbeFrom: queries.ProbeFromDevice, DeviceID: r.DeviceID}
	if r.FromHost {
		run.ProbeFrom = queries.ProbeFromHost
	}
	return run
}

// ApplyTracerouteRun stores a traceroute of a ping target
// (edgeproto.KindTracerouteRun; queries.InsertTracerouteRun), recorded_at the
// time of the insert (v1) or of the trace (v2). Its notice gives the browsers
// the stored run, id included, on connectivity.traceroute. A target that is
// gone fails the apply, as for its samples.
func ApplyTracerouteRun(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) ([]Notice, error) {
	r, ok := o.Body.(edgeproto.TracerouteRun)
	if !ok {
		return nil, fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.TracerouteRun", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" {
		return nil, fmt.Errorf("ingest: %s without a target", o.Kind)
	}
	run := TracerouteRun(o.Subject, r)
	run.RecordedAt = at.Time() // v1: zero, the time of the insert
	if err := queries.InsertTracerouteRun(tx, run); err != nil {
		return nil, fmt.Errorf("ingest: traceroute of target %s: %w", o.Subject, err)
	}
	return []Notice{{Topic: "connectivity.traceroute", Data: run}}, nil
}
