package icmpprobe

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"time"

	"github.com/mikrotik-nms/backend/internal/pingstats"
)

// The timing of a burst and a traceroute: what routeros.RunPing and
// routeros.Traceroute ask a device for.
const (
	// PingInterval spaces the echo requests of a burst (RunPing's
	// =interval=0.2).
	PingInterval = 200 * time.Millisecond
	// ReplyTimeout is how long a reply may take to count: RouterOS /ping's
	// own wait (RunPing passes none). A later one is late, and its probe
	// lost.
	ReplyTimeout = time.Second
	// MaxCount bounds a burst, as RunPing clamps its count to 1..10.
	MaxCount = 10
	// TraceMaxHops is the TTLs a traceroute tries (routeros.Traceroute's
	// =max-hops=20); TraceHopsLimit bounds what a request may ask for.
	TraceMaxHops   = 20
	TraceHopsLimit = 30
	// TraceProbeTimeout is how long a hop has to answer (RouterOS
	// /tool/traceroute's default timeout).
	TraceProbeTimeout = time.Second
	// traceSpacing staggers a traceroute's probes, one per TTL: each router
	// on the path is asked once per run, under any ICMP rate limit.
	traceSpacing = 50 * time.Millisecond
	// payloadLen is the size of the per-probe nonce, the echo's data.
	payloadLen = 16
	// tailLimit bounds the events read once the wait is over: what the
	// socket still holds then is read — an event is timed by when the kernel
	// took it in, so a reply a busy process reads late can still be on
	// time — but no endless stream of them.
	tailLimit = 128
)

// eventKind is what the socket gave back.
type eventKind uint8

const (
	evReply        eventKind = iota + 1 // an echo reply (the normal queue)
	evTimeExceeded                      // a router's Time Exceeded (the error queue)
	evUnreachable                       // a Destination Unreachable (the error queue)
	evOtherError                        // a Parameter Problem, Packet Too Big… (the error queue)
)

// event is one reply or ICMP error read from a socket.
type event struct {
	kind eventKind
	// seq is the reply's sequence number, or the quoted probe's.
	seq uint16
	// payload is the reply's data, or the quoted probe's data (a router may
	// quote less than all of it, or nothing).
	payload []byte
	// from is the replier, or the router that sent the error
	// (SO_EE_OFFENDER).
	from netip.Addr
	// at is when the kernel took it in (the socket's receive timestamp, on
	// the monotonic clock time.Now reads), else when the socket handed it
	// over.
	at                 time.Time
	icmpType, icmpCode uint8
	// status is the hop status of an error (hopStatus): "" for a Time
	// Exceeded.
	status string
}

var (
	// errTimeout: Recv's deadline passed with nothing queued.
	errTimeout = errors.New("icmpprobe: receive deadline passed")
	// errClosed: the socket was closed (a cancelled probe).
	errClosed = errors.New("icmpprobe: socket closed")
)

// conn is one ping socket as the engines use it: the Linux socket, or a
// test's fake.
type conn interface {
	// Send transmits one echo request with seq and payload; ttl 0 keeps the
	// socket's default. It returns the time taken just before the send.
	Send(seq uint16, payload []byte, ttl int) (time.Time, error)
	// Recv returns the next event; errTimeout once deadline has passed with
	// nothing queued, errClosed after Close.
	Recv(deadline time.Time) (event, error)
	Close() error
}

type clock interface{ Now() time.Time }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// pingSpec is one burst.
type pingSpec struct {
	addr  netip.Addr
	count int
	// base is the first probe's sequence number (random per burst; it wraps
	// at 16 bits) and nonce every probe's data: a reply counts only when it
	// carries both, so neither a late reply to an earlier burst nor another
	// program's ping with the same ident is taken for an answer.
	base  uint16
	nonce []byte
}

// pingOutcome is a burst's result and the replies that did not count.
type pingOutcome struct {
	result pingstats.Result
	// duplicates: a second reply to a probe; late: a reply after
	// ReplyTimeout; stray: a reply to no probe of this burst.
	duplicates, late, stray int
}

// runPing sends a burst on c and waits for its replies: count echo requests
// PingInterval apart, each answered when its reply comes back within
// ReplyTimeout. It returns as soon as every probe sent is answered, at the
// latest ReplyTimeout after the last send: (count−1)·200 ms + 1 s — having
// read what the socket holds by then (up to tailLimit events): a reply is
// timed by when the kernel took it in, so one a busy process reads late
// still counts.
//
// A probe that could not be sent counts as sent and lost, as ping does; when
// none could be sent the burst did not run (*SendError). A cancelled ctx
// returns ctx.Err() — the caller closes c on cancel, which ends a wait in
// Recv. One goroutine, no locks.
func runPing(ctx context.Context, c conn, clk clock, spec pingSpec) (pingOutcome, error) {
	n := spec.count
	sentAt := make([]time.Time, n)
	sentOK := make([]bool, n)
	got := make([]bool, n)
	rtt := make([]float64, n)
	var out pingOutcome
	var firstErr error
	sent, sentOKs, answered := 0, 0, 0
	tail := 0 // events read after the wait was over
	next := clk.Now()
	var lastSent time.Time
	for {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		now := clk.Now()
		if sent < n && !now.Before(next) {
			at, err := c.Send(spec.base+uint16(sent), spec.nonce, 0)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
			} else {
				sentAt[sent], sentOK[sent] = at, true
				sentOKs++
			}
			sent++
			next = next.Add(PingInterval)
			lastSent = clk.Now()
			continue
		}
		if sent == n && answered == sentOKs {
			break
		}
		deadline := lastSent.Add(ReplyTimeout)
		if sent < n {
			deadline = next
		}
		if sent == n && !now.Before(deadline) {
			if tail == tailLimit {
				break
			}
			tail++
		}
		ev, err := c.Recv(deadline)
		if err != nil {
			if errors.Is(err, errTimeout) {
				if sent == n {
					break // the wait is over, and nothing is left to read
				}
				continue
			}
			if cerr := ctx.Err(); cerr != nil {
				return out, cerr
			}
			return out, err
		}
		if ev.kind != evReply {
			continue
		}
		i := int(ev.seq - spec.base) // 16-bit arithmetic: the base may wrap
		switch {
		case i >= n || !sentOK[i] || !bytes.Equal(ev.payload, spec.nonce):
			out.stray++
		case got[i]:
			out.duplicates++
		default:
			d := ev.at.Sub(sentAt[i])
			if d < 0 || d > ReplyTimeout {
				out.late++
				continue
			}
			got[i], rtt[i] = true, millis(d)
			answered++
		}
	}
	if sentOKs == 0 {
		return out, &SendError{Addr: spec.addr, Err: firstErr}
	}
	rtts := make([]float64, 0, answered)
	for i := range got {
		if got[i] {
			rtts = append(rtts, rtt[i])
		}
	}
	out.result = pingstats.Summarize(n, rtts)
	return out, nil
}

func millis(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// Hop is one row of a host traceroute — the nine fields, and json tags, of
// routeros.TracerouteHop, which the poller copies it into: the hop table of
// traceroute_runs and the API.
type Hop struct {
	Hop     int      `json:"hop"`
	Address string   `json:"address"`
	LossPct float64  `json:"loss_pct"`
	Sent    int      `json:"sent"`
	LastMs  *float64 `json:"last_ms"`
	AvgMs   *float64 `json:"avg_ms"`
	BestMs  *float64 `json:"best_ms"`
	WorstMs *float64 `json:"worst_ms"`
	Status  string   `json:"status"`
}

// HopOf builds a row from the RTTs answered at that hop: last is the last of
// them, avg/best/worst over them, the loss from sent (100 % when none was).
func HopOf(hop int, address string, sent int, rtts []float64, status string) Hop {
	r := pingstats.Summarize(sent, rtts)
	h := Hop{
		Hop: hop, Address: address, Sent: sent, LossPct: r.LossPct,
		AvgMs: r.RTTAvgMs, BestMs: r.RTTMinMs, WorstMs: r.RTTMaxMs, Status: status,
	}
	if len(rtts) > 0 {
		last := rtts[len(rtts)-1]
		h.LastMs = &last
	}
	return h
}

// traceSpec is one traceroute.
type traceSpec struct {
	addr    netip.Addr
	maxHops int
	base    uint16 // the TTL-1 probe's sequence number; TTL k is base+k-1
	nonce   []byte
}

// traceProbe is the probe of one TTL.
type traceProbe struct {
	sent     bool
	at       time.Time
	answered bool
	from     netip.Addr
	rtt      float64
	status   string
}

// runTrace sends one echo request per TTL, traceSpacing apart, on a socket
// that reads ICMP errors (IP_RECVERR), and builds the hop table: hop k is the
// router whose Time Exceeded quotes probe k, or the destination when its
// echo reply answers probe k. Sending stops once the destination has
// answered or a hop sent an error that ends the path (unreachable,
// prohibited…); the run ends when every hop up to that one is answered, at
// the latest TraceProbeTimeout after the last send (what the socket holds
// then still read, as in runPing). The rows are hops
// 1..destination (or the hop that ended the path), else one per probe sent;
// an unanswered hop is "timeout", as on RouterOS. The first answer to a
// probe counts, a late one (after TraceProbeTimeout) does not. When no probe
// could be sent the run did not happen (*SendError).
func runTrace(ctx context.Context, c conn, clk clock, spec traceSpec) ([]Hop, error) {
	n := spec.maxHops
	probes := make([]traceProbe, n)
	var firstErr error
	sent, sentOKs := 0, 0
	tail := 0              // events read after the wait was over
	dest, terminal := 0, 0 // hop numbers, 0 = not known
	limit := func() int {
		switch {
		case dest > 0 && terminal > 0:
			return min(dest, terminal)
		case dest > 0:
			return dest
		}
		return terminal
	}
	next := clk.Now()
	var lastSent time.Time
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		now := clk.Now()
		last := limit()
		sending := last == 0 && sent < n
		if sending && !now.Before(next) {
			at, err := c.Send(spec.base+uint16(sent), spec.nonce, sent+1)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
			} else {
				probes[sent].sent, probes[sent].at = true, at
				sentOKs++
			}
			sent++
			next = next.Add(traceSpacing)
			lastSent = clk.Now()
			continue
		}
		if last > 0 && allAnswered(probes[:last]) {
			break
		}
		if !sending && sentOKs == 0 {
			break
		}
		deadline := lastSent.Add(TraceProbeTimeout)
		if sending {
			deadline = next
		}
		if !sending && !now.Before(deadline) {
			if tail == tailLimit {
				break
			}
			tail++
		}
		ev, err := c.Recv(deadline)
		if err != nil {
			if errors.Is(err, errTimeout) {
				if !sending {
					break // the wait is over, and nothing is left to read
				}
				continue
			}
			if cerr := ctx.Err(); cerr != nil {
				return nil, cerr
			}
			return nil, err
		}
		i := int(ev.seq - spec.base)
		if i >= sent || !probes[i].sent || probes[i].answered || !quotes(ev, spec.nonce) {
			continue // a stray, a duplicate, or another run's
		}
		p := &probes[i]
		d := ev.at.Sub(p.at)
		if d < 0 || d > TraceProbeTimeout {
			continue // late: the hop stays a timeout
		}
		hop := i + 1
		switch ev.kind {
		case evReply:
			p.status = ""
			if dest == 0 || hop < dest {
				dest = hop
			}
		case evTimeExceeded:
			p.status = ""
		case evUnreachable, evOtherError:
			p.status = ev.status
			if terminal == 0 || hop < terminal {
				terminal = hop
			}
		default:
			continue
		}
		p.answered, p.from, p.rtt = true, ev.from, millis(d)
	}
	if sentOKs == 0 {
		return nil, &SendError{Addr: spec.addr, Err: firstErr}
	}
	rows := limit()
	if rows == 0 {
		rows = sent
	}
	hops := make([]Hop, 0, rows)
	for i := 0; i < rows; i++ {
		p := probes[i]
		sentN := 0
		if p.sent {
			sentN = 1
		}
		if !p.answered {
			hops = append(hops, HopOf(i+1, "", sentN, nil, "timeout"))
			continue
		}
		addr := ""
		if p.from.IsValid() {
			addr = p.from.String()
		}
		hops = append(hops, HopOf(i+1, addr, sentN, []float64{p.rtt}, p.status))
	}
	return hops, nil
}

func allAnswered(ps []traceProbe) bool {
	for _, p := range ps {
		if !p.answered {
			return false
		}
	}
	return true
}

// quotes reports whether ev belongs to a probe carrying nonce: a reply
// carries all of it; an ICMP error quotes the probe, of which RFC 792 only
// guarantees the first 8 bytes (the ICMP header) — so as much of the nonce
// as is quoted must match, and a quote without data is taken by its
// sequence number alone.
func quotes(ev event, nonce []byte) bool {
	if ev.kind == evReply {
		return bytes.Equal(ev.payload, nonce)
	}
	if len(ev.payload) >= len(nonce) {
		return bytes.Equal(ev.payload[:len(nonce)], nonce)
	}
	return bytes.Equal(ev.payload, nonce[:len(ev.payload)])
}
