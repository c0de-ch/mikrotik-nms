package icmpprobe

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/pingstats"
)

// Config tunes a Prober; the zero value is production's.
type Config struct {
	// MaxInFlight bounds the bursts and traceroutes in flight process-wide —
	// the scheduled ones and the API's run-nows alike; default 8.
	MaxInFlight int
	// Lookup resolves a target's host name; default the system resolver
	// (net.DefaultResolver.LookupNetIP), the lookup the device fence does
	// for a device's host name.
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
}

const (
	defaultMaxInFlight = 8
	// resolveTimeout bounds a target's name lookup.
	resolveTimeout = 5 * time.Second
)

// Prober sends the host's pings and traceroutes. It is safe for concurrent
// use; New opens nothing — every burst and traceroute opens a ping socket of
// its own and closes it before it returns.
type Prober struct {
	sem    chan struct{}
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)

	// Test seams: the socket, the clock the engines time by, and the source
	// of the per-probe sequence numbers and nonces.
	open   func(dst netip.Addr, recvErr bool) (conn, error)
	clk    clock
	random func(b []byte)

	// mu guards the per-family state State reports.
	mu sync.Mutex
	v4 familyState
	v6 familyState
}

// New returns a prober. No socket is opened until one is used.
func New(cfg Config) *Prober {
	n := cfg.MaxInFlight
	if n <= 0 {
		n = defaultMaxInFlight
	}
	lookup := cfg.Lookup
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	return &Prober{
		sem:    make(chan struct{}, n),
		lookup: lookup,
		open:   openPingSocket,
		clk:    realClock{},
		random: func(b []byte) { _, _ = rand.Read(b) },
	}
}

// PingRequest is one burst.
type PingRequest struct {
	// Target is an IP literal or a host name, as the target is configured.
	Target string
	// Count is the echo requests to send, clamped to 1..MaxCount.
	Count int
}

// PingResult is a burst's statistics, and the replies that did not count
// (for logs and tests).
type PingResult struct {
	// Address is what was pinged: the target, or its name's address.
	Address netip.Addr
	pingstats.Result
	Duplicates, Late, Stray int
}

// TraceRequest is one traceroute.
type TraceRequest struct {
	Target string
	// MaxHops is the TTLs to try: 0 is TraceMaxHops, at most TraceHopsLimit.
	MaxHops int
}

// TraceResult is a traceroute's hop table.
type TraceResult struct {
	Address netip.Addr
	Hops    []Hop
}

// Check resolves target and applies the policy without sending anything:
// the address a probe of target would go to, or ErrOff (before any lookup),
// a *ResolveError, ErrNotUnicast or a *TargetNotAllowedError.
func (p *Prober) Check(ctx context.Context, target string) (netip.Addr, error) {
	if err := Enabled(); err != nil {
		return netip.Addr{}, err
	}
	addr, err := p.resolve(ctx, target)
	if err != nil {
		return netip.Addr{}, err
	}
	if err := unicast(target, addr); err != nil {
		return netip.Addr{}, err
	}
	if err := CheckAddr(target, addr); err != nil {
		return netip.Addr{}, err
	}
	return addr.Unmap(), nil
}

// resolve turns a target into one address: an IP literal is itself (a
// mapped IPv4 address unmapped); a host name is looked up and its first IPv4
// address taken, else its first IPv6 one — a RouterOS device pings a name's
// A record too, and a host without an IPv6 route is common. The address
// checked is the address pinged: there is no second lookup.
func (p *Prober) resolve(ctx context.Context, target string) (netip.Addr, error) {
	h := strings.TrimSpace(target)
	if h == "" {
		return netip.Addr{}, &ResolveError{Target: target, Err: errors.New("no address given")}
	}
	if a, err := netip.ParseAddr(h); err == nil {
		return a.Unmap(), nil
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	addrs, err := p.lookup(ctx, h)
	if err != nil {
		return netip.Addr{}, &ResolveError{Target: target, Err: err}
	}
	var v6 netip.Addr
	for _, a := range addrs {
		a = a.Unmap()
		if a.Is4() {
			return a, nil
		}
		if !v6.IsValid() && a.Is6() {
			v6 = a
		}
	}
	if v6.IsValid() {
		return v6, nil
	}
	return netip.Addr{}, &ResolveError{Target: target, Err: errors.New("no address")}
}

// unicast refuses what is not one host: the unspecified address, multicast,
// the IPv4 broadcast address, and IPv6 link-local addresses (they need a
// zone, which a target never carries).
func unicast(target string, a netip.Addr) error {
	a = a.Unmap()
	switch {
	case !a.IsValid(), a.IsUnspecified(), a.IsMulticast(),
		a == netip.AddrFrom4([4]byte{255, 255, 255, 255}),
		a.Is6() && (a.IsLinkLocalUnicast() || a.Zone() != ""):
		return fmt.Errorf("%w: %s (%s)", ErrNotUnicast, target, a)
	}
	return nil
}

// acquire takes one of the MaxInFlight slots, or gives up with ctx.
func (p *Prober) acquire(ctx context.Context) (func(), error) {
	select {
	case p.sem <- struct{}{}:
		return func() { <-p.sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ids returns a random first sequence number and a random nonce for one
// burst or traceroute.
func (p *Prober) ids() (uint16, []byte) {
	b := make([]byte, 2+payloadLen)
	p.random(b)
	return binary.BigEndian.Uint16(b[:2]), b[2:]
}

// Ping sends one burst to req.Target and returns its statistics. An error
// means the burst did not run: ErrOff, a refused or unresolvable target, a
// *NotPermittedError (no ping socket for this process), a *SendError (no
// echo request could be sent), or ctx's error when it was cancelled — then
// the socket is closed at once.
func (p *Prober) Ping(ctx context.Context, req PingRequest) (PingResult, error) {
	addr, err := p.Check(ctx, req.Target)
	if err != nil {
		return PingResult{}, err
	}
	res := PingResult{Address: addr}
	release, err := p.acquire(ctx)
	if err != nil {
		return res, err
	}
	defer release()
	c, err := p.open(addr, false)
	p.noteOpen(addr, err)
	if err != nil {
		return res, err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	base, nonce := p.ids()
	out, err := runPing(ctx, c, p.clk, pingSpec{addr: addr, count: min(max(req.Count, 1), MaxCount), base: base, nonce: nonce})
	if err != nil {
		return res, err
	}
	res.Result, res.Duplicates, res.Late, res.Stray = out.result, out.duplicates, out.late, out.stray
	return res, nil
}

// Traceroute traces the path to req.Target from this host. Its errors are
// Ping's.
func (p *Prober) Traceroute(ctx context.Context, req TraceRequest) (TraceResult, error) {
	addr, err := p.Check(ctx, req.Target)
	if err != nil {
		return TraceResult{}, err
	}
	res := TraceResult{Address: addr}
	release, err := p.acquire(ctx)
	if err != nil {
		return res, err
	}
	defer release()
	c, err := p.open(addr, true)
	p.noteOpen(addr, err)
	if err != nil {
		return res, err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	hops := req.MaxHops
	if hops <= 0 {
		hops = TraceMaxHops
	}
	base, nonce := p.ids()
	rows, err := runTrace(ctx, c, p.clk, traceSpec{addr: addr, maxHops: min(hops, TraceHopsLimit), base: base, nonce: nonce})
	if err != nil {
		return res, err
	}
	res.Hops = rows
	return res, nil
}
