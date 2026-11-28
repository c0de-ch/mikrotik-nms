//go:build linux

package icmpprobe

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// The real thing, on loopback only: a burst and a traceroute of 127.0.0.1
// and ::1 over the kernel's ping sockets. No policy is installed, so the
// prober could not reach anything else. Where this process may not open
// ping sockets (net.ipv4.ping_group_range) the test skips; where the host
// has no IPv6, the IPv6 half does.

// skipUnlessPingable skips the test for a host that cannot run it.
func skipUnlessPingable(t *testing.T, err error, target string) {
	t.Helper()
	switch {
	case errors.Is(err, ErrNotPermitted):
		t.Skipf("ping sockets are not permitted here: %v", err)
	case target == "::1" && (errors.Is(err, ErrUnsupported) || errors.Is(err, syscall.EADDRNOTAVAIL) ||
		errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EAFNOSUPPORT)):
		t.Skipf("no IPv6 loopback here: %v", err)
	}
}

func TestLoopbackPingAndTraceroute(t *testing.T) {
	withPolicy(t, nil) // loopback only
	p := New(Config{})
	ctx := context.Background()
	for _, target := range []string{"127.0.0.1", "::1"} {
		t.Run(target, func(t *testing.T) {
			res, err := p.Ping(ctx, PingRequest{Target: target, Count: 3})
			skipUnlessPingable(t, err, target)
			if err != nil {
				t.Fatalf("Ping(%s): %v", target, err)
			}
			if res.Sent != 3 || res.Received != 3 || res.LossPct != 0 || res.RTTAvgMs == nil || *res.RTTAvgMs <= 0 ||
				res.Address.String() != target || res.Stray != 0 || res.Duplicates != 0 {
				t.Errorf("Ping(%s) = %+v (avg %v)", target, res, show(res.RTTAvgMs))
			}
			// The destination answers the TTL-1 probe: one hop, the target.
			tr, err := p.Traceroute(ctx, TraceRequest{Target: target})
			if err != nil {
				t.Fatalf("Traceroute(%s): %v", target, err)
			}
			if len(tr.Hops) != 1 || tr.Hops[0].Address != target || tr.Hops[0].Status != "" || tr.Hops[0].Sent != 1 || tr.Hops[0].LastMs == nil {
				t.Errorf("Traceroute(%s) = %+v, want one hop: the target", target, tr.Hops)
			}
			if st := p.State(); st.Status != StatusOK {
				t.Errorf("State() = %+v after pinging, want ok", st)
			}
		})
	}
}

// lateReader is a ping socket whose reader gets to it late: the NMS's
// goroutines keep the CPU busy, and the one reading the socket waits its
// turn.
type lateReader struct {
	conn
	lag time.Duration
}

func (r *lateReader) Recv(deadline time.Time) (event, error) {
	time.Sleep(r.lag)
	return r.conn.Recv(deadline)
}

// readLate makes p's sockets real ones read lag late.
func readLate(p *Prober, lag time.Duration) {
	open := p.open
	p.open = func(dst netip.Addr, recvErr bool) (conn, error) {
		c, err := open(dst, recvErr)
		if err != nil {
			return nil, err
		}
		return &lateReader{conn: c, lag: lag}, nil
	}
}

// A reply is timed when the kernel took it in (SO_TIMESTAMPNS), not when
// the process read it: a reader 1.1 s late reports loopback's RTT, not its
// own wait — and does not count the reply lost for coming after the second
// a reply has.
func TestLoopbackLateReaderKeepsTheRTT(t *testing.T) {
	withPolicy(t, nil)
	for _, target := range []string{"127.0.0.1", "::1"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			p := New(Config{})
			readLate(p, 1100*time.Millisecond)
			res, err := p.Ping(context.Background(), PingRequest{Target: target, Count: 1})
			skipUnlessPingable(t, err, target)
			if err != nil {
				t.Fatalf("Ping(%s): %v", target, err)
			}
			if res.Received != 1 || res.Late != 0 || res.RTTMaxMs == nil || *res.RTTMaxMs > 100 {
				t.Errorf("Ping(%s) read 1.1 s late = %+v (rtt %v ms): want the reply, at loopback's RTT", target, res, show(res.RTTMaxMs))
			}
		})
	}
}

func openFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("no /proc/self/fd: %v", err)
	}
	return len(entries)
}

// Every burst closes its socket and leaves no goroutine behind.
func TestLoopbackBurstsLeakNothing(t *testing.T) {
	withPolicy(t, nil)
	p := New(Config{})
	ctx := context.Background()
	_, err := p.Ping(ctx, PingRequest{Target: "127.0.0.1", Count: 1}) // warms the netpoller up
	skipUnlessPingable(t, err, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	fds, goroutines := openFDs(t), runtime.NumGoroutine()
	for range 10 {
		if _, err := p.Ping(ctx, PingRequest{Target: "127.0.0.1", Count: 2}); err != nil {
			t.Fatal(err)
		}
	}
	// A cancelled one too.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.Ping(cctx, PingRequest{Target: "127.0.0.1", Count: 5}); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled burst returned %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for openFDs(t) > fds || runtime.NumGoroutine() > goroutines {
		if time.Now().After(deadline) {
			t.Fatalf("after 11 bursts: %d open files (was %d), %d goroutines (was %d)", openFDs(t), fds, runtime.NumGoroutine(), goroutines)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
