package icmpprobe

import (
	"context"
	"errors"
	"math"
	"net/netip"
	"sort"
	"sync"
	"testing"
	"time"
)

// virtualClock is the time a fake socket runs on: nothing waits, a wait
// moves the clock.
type virtualClock struct{ t time.Time }

func (c *virtualClock) Now() time.Time { return c.t }

var t0 = time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)

// sentProbe is one Send a fake socket saw.
type sentProbe struct {
	seq uint16
	ttl int
	at  time.Time
	err error
}

// fakeConn is a ping socket on a virtual clock. Send stamps the clock and
// asks respond what comes back, and when; Recv hands those events over in
// time order, moving the clock to each, or moves it to the deadline and
// times out. sendErr fails the n-th Send (counting from 0).
type fakeConn struct {
	clk     *virtualClock
	respond func(seq uint16, payload []byte, ttl int, at time.Time) []event
	sendErr func(n int) error
	// beforeRecv runs at the start of every Recv (a test's cancel).
	beforeRecv func()
	// readLag: the reader gets to each event this long after the kernel
	// took it in (an event's at), a process whose CPU is busy elsewhere; the
	// clock moves there.
	readLag time.Duration

	mu     sync.Mutex
	queue  []event
	sends  []sentProbe
	closed bool
}

func (c *fakeConn) Send(seq uint16, payload []byte, ttl int) (time.Time, error) {
	at := c.clk.Now()
	var err error
	if c.sendErr != nil {
		err = c.sendErr(len(c.sends))
	}
	c.mu.Lock()
	c.sends = append(c.sends, sentProbe{seq: seq, ttl: ttl, at: at, err: err})
	c.mu.Unlock()
	if err == nil && c.respond != nil {
		for _, ev := range c.respond(seq, payload, ttl, at) {
			c.push(ev)
		}
	}
	return at, err
}

func (c *fakeConn) push(ev event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queue = append(c.queue, ev)
	sort.SliceStable(c.queue, func(i, j int) bool { return c.queue[i].at.Before(c.queue[j].at) })
}

func (c *fakeConn) Recv(deadline time.Time) (event, error) {
	if c.beforeRecv != nil {
		c.beforeRecv()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return event{}, errClosed
	}
	if len(c.queue) > 0 && !c.queue[0].at.After(deadline) {
		ev := c.queue[0]
		c.queue = c.queue[1:]
		if read := ev.at.Add(c.readLag); read.After(c.clk.t) {
			c.clk.t = read
		}
		return ev, nil
	}
	if deadline.After(c.clk.t) {
		c.clk.t = deadline
	}
	return event{}, errTimeout
}

func (c *fakeConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

func (c *fakeConn) sent() []sentProbe {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]sentProbe(nil), c.sends...)
}

var (
	testAddr  = netip.MustParseAddr("198.51.100.53")
	testNonce = []byte("0123456789abcdef")
)

func ms(v float64) time.Duration { return time.Duration(v * float64(time.Millisecond)) }

// reply answers a probe after rtt with the payload it carried.
func reply(seq uint16, payload []byte, at time.Time, rtt time.Duration) event {
	return event{kind: evReply, seq: seq, payload: append([]byte(nil), payload...), from: testAddr, at: at.Add(rtt)}
}

// answerAll answers every probe after the RTT the table gives its index
// (base-relative); a missing entry is a lost probe.
func answerAll(base uint16, rtts map[int]time.Duration) func(uint16, []byte, int, time.Time) []event {
	return func(seq uint16, payload []byte, _ int, at time.Time) []event {
		rtt, ok := rtts[int(seq-base)]
		if !ok {
			return nil
		}
		return []event{reply(seq, payload, at, rtt)}
	}
}

func burst(t *testing.T, c *fakeConn, count int, base uint16) (pingOutcome, error) {
	t.Helper()
	return runPing(context.Background(), c, c.clk, pingSpec{addr: testAddr, count: count, base: base, nonce: testNonce})
}

func near(got *float64, want float64) bool { return got != nil && math.Abs(*got-want) < 1e-6 }

func TestBurstStatistics(t *testing.T) {
	clk := &virtualClock{t: t0}
	c := &fakeConn{clk: clk, respond: answerAll(100, map[int]time.Duration{0: ms(10), 1: ms(12), 2: ms(14), 3: ms(10), 4: ms(14)})}
	out, err := burst(t, c, 5, 100)
	if err != nil {
		t.Fatal(err)
	}
	r := out.result
	if r.Sent != 5 || r.Received != 5 || r.LossPct != 0 || !near(r.RTTMinMs, 10) || !near(r.RTTMaxMs, 14) || !near(r.RTTAvgMs, 12) || !near(r.JitterMs, 3) {
		t.Errorf("result = %+v min %v avg %v max %v jitter %v", r, show(r.RTTMinMs), show(r.RTTAvgMs), show(r.RTTMaxMs), show(r.JitterMs))
	}
	// Sends at 0, 200, … 800 ms, each with the next sequence number.
	for i, s := range c.sent() {
		if want := t0.Add(time.Duration(i) * PingInterval); !s.at.Equal(want) || s.seq != uint16(100+i) || s.ttl != 0 {
			t.Errorf("send %d: seq %d ttl %d at +%v, want seq %d ttl 0 at +%v", i, s.seq, s.ttl, s.at.Sub(t0), 100+i, want.Sub(t0))
		}
	}
	// Every probe answered: the burst ends with the last reply, not a second later.
	if got, want := clk.t.Sub(t0), 4*PingInterval+ms(14); got != want {
		t.Errorf("the burst ended at +%v, want +%v (the last reply)", got, want)
	}
}

func show(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// The jitter of a burst is taken in probe order, as RouterOS reports a
// burst: a reply that overtakes another does not reorder the probes.
func TestOutOfOrderRepliesKeepProbeOrder(t *testing.T) {
	clk := &virtualClock{t: t0}
	// Probe 1 (sent at 200 ms) is answered at 500 ms, after probe 2's reply
	// (400 + 20 ms): reply order 0, 2, 1, 3, 4.
	c := &fakeConn{clk: clk, respond: answerAll(7, map[int]time.Duration{0: ms(10), 1: ms(300), 2: ms(20), 3: ms(30), 4: ms(40)})}
	out, err := burst(t, c, 5, 7)
	if err != nil {
		t.Fatal(err)
	}
	// Probe order 10, 300, 20, 30, 40: (290 + 280 + 10 + 10) / 4. (Reply
	// order would give (10 + 280 + 270 + 10) / 4 = 142.5.)
	if !near(out.result.JitterMs, 147.5) || out.result.Received != 5 {
		t.Errorf("jitter %v received %d, want 147.5 over 5 replies", show(out.result.JitterMs), out.result.Received)
	}
}

func TestDuplicateLateAndStrayRepliesDoNotCount(t *testing.T) {
	clk := &virtualClock{t: t0}
	other := []byte("another program!")
	c := &fakeConn{clk: clk, respond: func(seq uint16, payload []byte, _ int, at time.Time) []event {
		switch seq - 40 {
		case 0: // answered twice
			return []event{reply(seq, payload, at, ms(5)), reply(seq, payload, at, ms(6))}
		case 1: // answered after the timeout: lost
			return []event{reply(seq, payload, at, ms(1200))}
		case 2: // a reply with our sequence number but someone else's data, then ours
			return []event{reply(seq, other, at, ms(3)), reply(seq, payload, at, ms(7))}
		case 3: // a reply to a probe this burst never sent, then ours
			return []event{reply(seq+100, payload, at, ms(2)), reply(seq, payload, at, ms(9))}
		}
		return []event{reply(seq, payload, at, ms(11))}
	}}
	out, err := burst(t, c, 5, 40)
	if err != nil {
		t.Fatal(err)
	}
	if out.duplicates != 1 || out.late != 1 || out.stray != 2 {
		t.Errorf("duplicates/late/stray = %d/%d/%d, want 1/1/2", out.duplicates, out.late, out.stray)
	}
	r := out.result
	if r.Sent != 5 || r.Received != 4 || r.LossPct != 20 || !near(r.RTTMinMs, 5) || !near(r.RTTMaxMs, 11) {
		t.Errorf("result = %+v (min %v max %v), want 4 of 5, 20 %% loss, 5..11 ms", r, show(r.RTTMinMs), show(r.RTTMaxMs))
	}
	// The probe of the late reply had its second, and no more: the burst
	// waited for it until a second after the last send.
	if got, want := clk.t.Sub(t0), 4*PingInterval+ReplyTimeout; got != want {
		t.Errorf("the burst ended at +%v, want +%v", got, want)
	}
}

func TestNoReplyIsLossNotAnError(t *testing.T) {
	clk := &virtualClock{t: t0}
	c := &fakeConn{clk: clk}
	out, err := burst(t, c, 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	r := out.result
	if r.Sent != 5 || r.Received != 0 || r.LossPct != 100 || r.RTTMinMs != nil || r.RTTAvgMs != nil || r.RTTMaxMs != nil || r.JitterMs != nil {
		t.Errorf("result = %+v, want 5 sent, none back, no RTTs", r)
	}
	// The longest a burst takes: (count−1)·200 ms + 1 s.
	if got, want := clk.t.Sub(t0), 4*PingInterval+ReplyTimeout; got != want {
		t.Errorf("the burst took %v, want %v", got, want)
	}
}

func TestSendFailures(t *testing.T) {
	noRoute := errors.New("sendto: network is unreachable")

	// Not one echo request went out: the burst did not run.
	c := &fakeConn{clk: &virtualClock{t: t0}, sendErr: func(int) error { return noRoute }}
	_, err := burst(t, c, 3, 0)
	var se *SendError
	if !errors.As(err, &se) || !errors.Is(err, noRoute) || se.Addr != testAddr {
		t.Fatalf("every send failing: err = %v, want a *SendError for %s wrapping the send's", err, testAddr)
	}

	// One of five failed: it counts as sent and lost, like ping's.
	c = &fakeConn{clk: &virtualClock{t: t0}, sendErr: func(n int) error {
		if n == 2 {
			return noRoute
		}
		return nil
	}, respond: answerAll(0, map[int]time.Duration{0: ms(4), 1: ms(4), 2: ms(4), 3: ms(4), 4: ms(4)})}
	out, err := burst(t, c, 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.result.Sent != 5 || out.result.Received != 4 || out.result.LossPct != 20 {
		t.Errorf("one failed send: %+v, want 5 sent, 4 back", out.result)
	}
}

// The sequence numbers are 16 bits: a burst whose base is near the top
// wraps and still matches its replies.
func TestSequenceNumbersWrap(t *testing.T) {
	c := &fakeConn{clk: &virtualClock{t: t0}, respond: answerAll(65534, map[int]time.Duration{0: ms(1), 1: ms(1), 2: ms(1), 3: ms(1)})}
	out, err := burst(t, c, 4, 65534)
	if err != nil {
		t.Fatal(err)
	}
	if out.result.Received != 4 || out.stray != 0 {
		t.Errorf("received %d, stray %d; want 4 and 0", out.result.Received, out.stray)
	}
	if got := []uint16{c.sent()[0].seq, c.sent()[1].seq, c.sent()[2].seq, c.sent()[3].seq}; got[2] != 0 || got[3] != 1 {
		t.Errorf("sequence numbers %v, want 65534 65535 0 1", got)
	}
}

func TestCancelledBurstReturnsTheContextsError(t *testing.T) {
	clk := &virtualClock{t: t0}
	ctx, cancel := context.WithCancel(context.Background())
	c := &fakeConn{clk: clk}
	// Cancelled while waiting after the second probe (sent at 200 ms).
	c.beforeRecv = func() {
		if clk.t.Sub(t0) >= 200*time.Millisecond {
			cancel()
			c.Close() // what the prober's AfterFunc does
		}
	}
	_, err := runPing(ctx, c, clk, pingSpec{addr: testAddr, count: 10, base: 0, nonce: testNonce})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if n := len(c.sent()); n != 2 {
		t.Errorf("%d probes sent, want 2: nothing after the cancel", n)
	}
	if got := clk.t.Sub(t0); got != 200*time.Millisecond {
		t.Errorf("the burst ran on to +%v after the cancel at +200ms", got)
	}
}

// A reply counts by when it came in, not by when the NMS got round to
// reading it: a reader 1.5 s late (its CPU busy elsewhere) still sees every
// reply in time, at its own RTT — also the replies still queued when the
// reply window closed.
func TestRepliesReadLateStillCount(t *testing.T) {
	clk := &virtualClock{t: t0}
	c := &fakeConn{clk: clk, readLag: 1500 * time.Millisecond,
		respond: answerAll(0, map[int]time.Duration{0: ms(10), 1: ms(12), 2: ms(14)})}
	out, err := burst(t, c, 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	r := out.result
	if r.Received != 3 || out.late != 0 || !near(r.RTTMinMs, 10) || !near(r.RTTMaxMs, 14) {
		t.Errorf("result = %+v (min %v max %v), %d late; want 3 of 3 at 10..14 ms", r, show(r.RTTMinMs), show(r.RTTMaxMs), out.late)
	}
}

// After the window closes, what is queued is still read — but not an
// endless stream: a flood of replies ends the burst all the same.
func TestAFloodAfterTheWindowEndsTheBurst(t *testing.T) {
	clk := &virtualClock{t: t0}
	c := &fakeConn{clk: clk, readLag: 2 * time.Second, respond: func(seq uint16, payload []byte, _ int, at time.Time) []event {
		flood := make([]event, 10*tailLimit)
		for i := range flood {
			flood[i] = reply(seq+1, payload, at, ms(1)) // to no probe of the burst
		}
		return flood
	}}
	out, err := burst(t, c, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.stray > tailLimit+1 || out.result.Received != 0 {
		t.Errorf("%d strays read, received %d: want the burst to stop reading after %d", out.stray, out.result.Received, tailLimit)
	}
}

// hopRouter is a router on the scripted path of a trace: TTL hop expires at
// it, or the destination answers.
func traceTo(path map[int]func(seq uint16, payload []byte, at time.Time) []event) func(uint16, []byte, int, time.Time) []event {
	return func(seq uint16, payload []byte, ttl int, at time.Time) []event {
		if f := path[ttl]; f != nil {
			return f(seq, payload, at)
		}
		return nil
	}
}

func timeExceeded(from string, rtt time.Duration) func(uint16, []byte, time.Time) []event {
	return func(seq uint16, payload []byte, at time.Time) []event {
		return []event{{kind: evTimeExceeded, seq: seq, payload: append([]byte(nil), payload...), from: netip.MustParseAddr(from), at: at.Add(rtt), icmpType: 11}}
	}
}

func destination(rtt time.Duration) func(uint16, []byte, time.Time) []event {
	return func(seq uint16, payload []byte, at time.Time) []event { return []event{reply(seq, payload, at, rtt)} }
}

func trace(t *testing.T, c *fakeConn, maxHops int) ([]Hop, error) {
	t.Helper()
	return runTrace(context.Background(), c, c.clk, traceSpec{addr: testAddr, maxHops: maxHops, base: 300, nonce: testNonce})
}

type hopWant struct {
	addr   string
	status string
	sent   int
	rttMs  float64 // 0: no RTT
}

func checkHops(t *testing.T, got []Hop, want []hopWant) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d hops, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		h := got[i]
		ok := h.Hop == i+1 && h.Address == w.addr && h.Status == w.status && h.Sent == w.sent
		if w.rttMs == 0 {
			ok = ok && h.LastMs == nil && h.AvgMs == nil && h.BestMs == nil && h.WorstMs == nil && h.LossPct == 100
		} else {
			ok = ok && near(h.LastMs, w.rttMs) && near(h.AvgMs, w.rttMs) && near(h.BestMs, w.rttMs) && near(h.WorstMs, w.rttMs) && h.LossPct == 0
		}
		if !ok {
			t.Errorf("hop %d = %+v (last %v), want %+v", i+1, h, show(h.LastMs), w)
		}
	}
}

func TestTraceroute(t *testing.T) {
	clk := &virtualClock{t: t0}
	c := &fakeConn{clk: clk, respond: traceTo(map[int]func(uint16, []byte, time.Time) []event{
		1: timeExceeded("192.0.2.1", ms(5)),
		// 2: a router that never answers.
		3: timeExceeded("203.0.113.9", ms(15)),
		4: destination(ms(20)),
		5: destination(ms(21)),
	})}
	hops, err := trace(t, c, TraceMaxHops)
	if err != nil {
		t.Fatal(err)
	}
	checkHops(t, hops, []hopWant{
		{"192.0.2.1", "", 1, 5},
		{"", "timeout", 1, 0},
		{"203.0.113.9", "", 1, 15},
		{testAddr.String(), "", 1, 20},
	})
	// TTLs 1..4 at 0, 50, 100, 150 ms; the destination's reply (170 ms)
	// came before TTL 5 was due.
	sends := c.sent()
	if len(sends) != 4 {
		t.Fatalf("%d probes sent, want 4: sending stops once the destination answered", len(sends))
	}
	for i, s := range sends {
		if s.ttl != i+1 || s.seq != uint16(300+i) || !s.at.Equal(t0.Add(time.Duration(i)*traceSpacing)) {
			t.Errorf("probe %d: ttl %d seq %d at +%v", i, s.ttl, s.seq, s.at.Sub(t0))
		}
	}
	// Hop 2 had its second to answer.
	if got, want := clk.t.Sub(t0), 3*traceSpacing+TraceProbeTimeout; got != want {
		t.Errorf("the trace ended at +%v, want +%v", got, want)
	}
}

func TestTracerouteStopsAtAProhibitedHop(t *testing.T) {
	c := &fakeConn{clk: &virtualClock{t: t0}, respond: traceTo(map[int]func(uint16, []byte, time.Time) []event{
		1: timeExceeded("192.0.2.1", ms(2)),
		2: timeExceeded("192.0.2.2", ms(4)),
		3: func(seq uint16, payload []byte, at time.Time) []event {
			kind, status := classifyICMP(false, 3, 13)
			return []event{{kind: kind, seq: seq, payload: payload[:8], from: netip.MustParseAddr("192.0.2.3"), at: at.Add(ms(6)), status: status}}
		},
	})}
	hops, err := trace(t, c, TraceMaxHops)
	if err != nil {
		t.Fatal(err)
	}
	checkHops(t, hops, []hopWant{
		{"192.0.2.1", "", 1, 2},
		{"192.0.2.2", "", 1, 4},
		{"192.0.2.3", "administratively prohibited", 1, 6},
	})
	if n := len(c.sent()); n != 3 {
		t.Errorf("%d probes sent, want 3: the path ends at the prohibited hop", n)
	}
}

func TestTracerouteWithoutAnAnswer(t *testing.T) {
	clk := &virtualClock{t: t0}
	c := &fakeConn{clk: clk}
	hops, err := trace(t, c, TraceMaxHops)
	if err != nil {
		t.Fatal(err)
	}
	want := make([]hopWant, TraceMaxHops)
	for i := range want {
		want[i] = hopWant{"", "timeout", 1, 0}
	}
	checkHops(t, hops, want)
	if got, wantEnd := clk.t.Sub(t0), (TraceMaxHops-1)*traceSpacing+TraceProbeTimeout; got != wantEnd {
		t.Errorf("the trace took %v, want %v", got, wantEnd)
	}
}

func TestTracerouteDuplicateLateAndForeignAnswers(t *testing.T) {
	c := &fakeConn{clk: &virtualClock{t: t0}, respond: traceTo(map[int]func(uint16, []byte, time.Time) []event{
		// Two routers claim hop 1: the first answer counts.
		1: func(seq uint16, payload []byte, at time.Time) []event {
			return append(timeExceeded("192.0.2.1", ms(3))(seq, payload, at), timeExceeded("192.0.2.99", ms(4))(seq, payload, at)...)
		},
		// Hop 2 answers too late (1.05 s, read before the run ends at
		// 1.15 s): it stays a timeout.
		2: timeExceeded("192.0.2.2", ms(1050)),
		// Hop 3 quotes another run's probe first (wrong nonce), then ours
		// with the data cut short (8 bytes quoted: by sequence number alone).
		3: func(seq uint16, payload []byte, at time.Time) []event {
			foreign := timeExceeded("192.0.2.66", ms(1))(seq, []byte("ffffffffffffffff"), at)
			ours := timeExceeded("192.0.2.3", ms(7))(seq, nil, at)
			return append(foreign, ours...)
		},
		4: destination(ms(9)),
	})}
	hops, err := trace(t, c, TraceMaxHops)
	if err != nil {
		t.Fatal(err)
	}
	checkHops(t, hops, []hopWant{
		{"192.0.2.1", "", 1, 3},
		{"", "timeout", 1, 0},
		{"192.0.2.3", "", 1, 7},
		{testAddr.String(), "", 1, 9},
	})
}

func TestTracerouteSendFailures(t *testing.T) {
	noRoute := errors.New("sendto: no route to host")
	// TTL 2's probe never went out (every resend failed): its row says so.
	c := &fakeConn{clk: &virtualClock{t: t0}, sendErr: func(n int) error {
		if n == 1 {
			return noRoute
		}
		return nil
	}, respond: traceTo(map[int]func(uint16, []byte, time.Time) []event{
		1: timeExceeded("192.0.2.1", ms(2)),
		3: destination(ms(6)),
	})}
	hops, err := trace(t, c, TraceMaxHops)
	if err != nil {
		t.Fatal(err)
	}
	checkHops(t, hops, []hopWant{
		{"192.0.2.1", "", 1, 2},
		{"", "timeout", 0, 0},
		{testAddr.String(), "", 1, 6},
	})

	// Nothing went out at all: no hop table, an error.
	c = &fakeConn{clk: &virtualClock{t: t0}, sendErr: func(int) error { return noRoute }}
	hops, err = trace(t, c, 5)
	var se *SendError
	if !errors.As(err, &se) || hops != nil {
		t.Errorf("no probe sent: hops %v err %v, want no rows and a *SendError", hops, err)
	}
}

// A traceroute read late keeps its hops: every answer queued in time counts,
// at its own RTT, the destination's too.
func TestTraceAnswersReadLateStillCount(t *testing.T) {
	c := &fakeConn{clk: &virtualClock{t: t0}, readLag: 1500 * time.Millisecond,
		respond: func(seq uint16, payload []byte, ttl int, at time.Time) []event {
			switch ttl {
			case 1:
				return timeExceeded("192.0.2.1", ms(5))(seq, payload, at)
			case 2:
				return timeExceeded("198.51.100.1", ms(10))(seq, payload, at)
			}
			return destination(ms(15))(seq, payload, at)
		}}
	hops, err := trace(t, c, TraceMaxHops)
	if err != nil {
		t.Fatal(err)
	}
	checkHops(t, hops, []hopWant{
		{"192.0.2.1", "", 1, 5},
		{"198.51.100.1", "", 1, 10},
		{testAddr.String(), "", 1, 15},
	})
}

func TestHopOf(t *testing.T) {
	h := HopOf(3, "192.0.2.3", 3, []float64{4, 8}, "")
	if h.Hop != 3 || h.Address != "192.0.2.3" || h.Sent != 3 || math.Abs(h.LossPct-100.0/3) > 1e-9 ||
		!near(h.LastMs, 8) || !near(h.AvgMs, 6) || !near(h.BestMs, 4) || !near(h.WorstMs, 8) {
		t.Errorf("HopOf = %+v", h)
	}
	if h := HopOf(1, "", 0, nil, "timeout"); h.LossPct != 100 || h.LastMs != nil || h.Status != "timeout" {
		t.Errorf("an unsent hop = %+v", h)
	}
}

func TestClassifyICMP(t *testing.T) {
	for _, c := range []struct {
		v6         bool
		typ, code  uint8
		wantKind   eventKind
		wantStatus string
	}{
		{false, 11, 0, evTimeExceeded, ""},
		{false, 3, 1, evUnreachable, "host unreachable"},
		{false, 3, 13, evUnreachable, "administratively prohibited"},
		{false, 3, 7, evUnreachable, "unreachable (type 3 code 7)"},
		{false, 12, 0, evOtherError, "parameter problem"},
		{false, 5, 1, 0, ""}, // a redirect says nothing about the path
		{true, 3, 0, evTimeExceeded, ""},
		{true, 1, 1, evUnreachable, "administratively prohibited"},
		{true, 1, 3, evUnreachable, "address unreachable"},
		{true, 2, 0, evOtherError, "packet too big"},
		{true, 4, 0, evOtherError, "parameter problem"},
		{true, 137, 0, 0, ""},
	} {
		kind, status := classifyICMP(c.v6, c.typ, c.code)
		if kind != c.wantKind || status != c.wantStatus {
			t.Errorf("classifyICMP(v6=%v, %d, %d) = %d %q, want %d %q", c.v6, c.typ, c.code, kind, status, c.wantKind, c.wantStatus)
		}
	}
}
