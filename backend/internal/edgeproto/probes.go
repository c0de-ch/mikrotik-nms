package edgeproto

import "time"

// ProbeSpec is one enabled ping target as a ConfigSource resolves it for a
// probe pass: where it pings from and what. Resolving is central's part —
// a watch's address comes from the client cache, its probing device from
// what is known of the devices that can reach the client, its presence from
// the bridge tables — so a collect half pings what it is given and checks
// only what it can know itself: whether the probing device is there, paused
// or answering.
type ProbeSpec struct {
	// TargetID is the ping target's id; its samples and traceroutes name it.
	TargetID string
	// Watch: a client watch, whose client's address is resolved for each
	// pass; an internet target, which pings a fixed address, otherwise.
	Watch bool
	// MAC is a watch's client, in upper case: its wifi signal is recorded
	// wherever the watch pings from. "" for an internet target.
	MAC string
	// FromHost: it pings from the NMS host's own prober; from DeviceID
	// otherwise.
	FromHost bool
	// DeviceID is the device it pings from: an internet target's configured
	// device, the one chosen for a watch; "" when it pings from the host or
	// none is configured or could be chosen.
	DeviceID string
	// Address is what is pinged: an internet target's address, the address
	// the client cache has for a watch's client ("" when it has none).
	Address string
	// SrcAddress and SrcInterface are the probing device's source selectors
	// (/ping =src-address= / =interface=), "" when unset.
	SrcAddress   string
	SrcInterface string
	// Unresolved says why there is nothing to ping this pass — the client
	// cache does not know a watch's client or has no address for it, or no
	// device is online to ping it from — and is what the pass's sample
	// records. "" when there is something to ping.
	Unresolved string
	// AwaySince: a watch's client has been away from the network since then,
	// so an unanswered probe of it is "away", not loss. Zero while it is not.
	AwaySince time.Time
	// AddressReused: and another client has been listed at its address
	// since, so the address is not pinged; the pass's sample says the
	// client is away. Address is the client's cached address then.
	AddressReused bool
}

// KindProbePing is the outcome of one probe of a ping target: a burst of
// ICMP echoes from where the target pings from (the NMS host's prober, or
// /ping on the probing device's session), or why it did not run. Every probe
// that is not skipped reports one — also one that could not start (nothing
// to ping, the device gone or not answering, no session) — so the series
// shows why it has a hole; a paused probing device's probe does not run and
// reports nothing. Subject is the target's ID; Body is a ProbePing. Applied
// by ingest.ApplyProbePing (ping_samples, recorded_at the insert's time, as
// before the split), which tells the browsers on connectivity.sample.
const KindProbePing Kind = "probe.ping"

// ProbePing is the body of KindProbePing.
type ProbePing struct {
	// FromHost: the burst ran on the NMS host; on DeviceID otherwise. A
	// sample that could not run keeps where it was to run from.
	FromHost bool
	DeviceID string
	// Address is what was pinged, or was to be.
	Address  string
	Sent     int
	Received int
	LossPct  float64
	// The round-trip times in milliseconds; nil when no echo came back, and
	// JitterMs also with fewer than two.
	RTTMinMs *float64
	RTTAvgMs *float64
	RTTMaxMs *float64
	JitterMs *float64
	// Error says why the burst did not run (Sent 0, no times), or that a
	// watch's client is away (AwaySince set).
	Error string
	// AwaySince marks the sample of a watch whose client was away — its
	// probe went unanswered, or another client has its address: when it was
	// last on the network. Zero for every measurement.
	AwaySince time.Time
}

// KindProbeSignal is a watched client's wifi signal as the latest
// registration read that lists it found it — the wifi tracker's read, which
// costs the watch no command of its own: one per read of the client's
// controller. Subject is the client's MAC in upper case; Body is a
// ProbeSignal; ObservedAt is when that registration read was taken, which is
// the sample's recorded_at. Applied by ingest.ApplyProbeSignal
// (client_signal_samples).
const KindProbeSignal Kind = "probe.signal"

// ProbeSignal is the body of KindProbeSignal.
type ProbeSignal struct {
	// AP is the access point (interface) the client is registered to, SSID
	// and Band what it is registered on.
	AP   string
	SSID string
	Band string
	// SignalDBm is the leading integer of the signal the read printed; nil
	// when it had none.
	SignalDBm *int
	TxRate    string
	RxRate    string
}

// KindTracerouteRun is one traceroute of an internet target, captured while a
// probe of it lost at least traceroute_loss_threshold, from where the target
// pings from (the host's prober, or /tool/traceroute on a session of the
// probing device's own): the final hop table, or why there is none. Subject
// is the target's ID; Body is a TracerouteRun. Applied by
// ingest.ApplyTracerouteRun (traceroute_runs, recorded_at the insert's time,
// as before the split), which tells the browsers on connectivity.traceroute.
const KindTracerouteRun Kind = "traceroute.run"

// TracerouteRun is the body of KindTracerouteRun.
type TracerouteRun struct {
	// FromHost: traced from the NMS host; from DeviceID otherwise.
	FromHost bool
	DeviceID string
	Address  string
	// Hops is the final pass's hop table; empty when the run failed.
	Hops []TracerouteHop
	// Error says why there is no hop table.
	Error string
}
