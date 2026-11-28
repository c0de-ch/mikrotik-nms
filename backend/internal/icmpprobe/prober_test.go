package icmpprobe

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// withGroups makes the not-permitted text see this range and these groups.
func withGroups(t *testing.T, rng string, egid int, groups ...int) {
	t.Helper()
	prevRange, prevGroups := readPingGroupRange, processGroups
	readPingGroupRange = func() string { return rng }
	processGroups = func() (int, []int) { return egid, groups }
	t.Cleanup(func() { readPingGroupRange, processGroups = prevRange, prevGroups })
}

// The text of a refused socket() says what is wrong and what to set — and
// never proposes a range that would lock a group out, nor blames the range
// when the range lets the process in.
func TestNotPermittedText(t *testing.T) {
	for _, c := range []struct {
		name      string
		errno     syscall.Errno
		rng       string
		egid      int
		groups    []int
		want, not []string
	}{
		{"disabled default", syscall.EACCES, "1 0", 998, nil,
			[]string{`"1 0"`, "allows no group", `set it to "998 998"`, "40-mikrotik-nms-ping.conf", "no restart needed", "ping from a device"}, nil},
		{"an unprivileged container's view", syscall.EACCES, "65534 65534", 998, nil,
			[]string{`"65534 65534"`, "container", `set it to "998 998"`}, nil},
		{"a range beside the group", syscall.EACCES, "100 200", 998, nil,
			[]string{`"100 200"`, "does not include this process's group 998", `set it to "100 998"`}, []string{`"998 998"`}},
		{"a range above the group", syscall.EACCES, "1000 2000", 998, nil,
			[]string{`set it to "998 2000"`}, nil},
		{"unreadable", syscall.EACCES, "", 998, nil,
			[]string{"cannot be read", `set it to "998 998"`}, nil},
		{"the range allows the group", syscall.EACCES, "0 2147483647", 998, nil,
			[]string{`("0 2147483647") allows group 998`, "AppArmor, SELinux"}, []string{"set it to"}},
		{"the range allows a supplementary group", syscall.EACCES, "1000 2000", 998, []int{4, 1500},
			[]string{"allows group 1500", "security profile"}, []string{"set it to"}},
		{"seccomp", syscall.EPERM, "0 2147483647", 998, nil,
			[]string{"operation not permitted", "seccomp", "ping from a device"}, []string{"ping_group_range"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			withGroups(t, c.rng, c.egid, c.groups...)
			err := newNotPermitted(c.errno)
			if !errors.Is(err, ErrNotPermitted) || !errors.Is(err, c.errno) {
				t.Errorf("%v: not ErrNotPermitted / %v", err, c.errno)
			}
			text := err.Error()
			for _, w := range c.want {
				if !strings.Contains(text, w) {
					t.Errorf("text lacks %q:\n%s", w, text)
				}
			}
			for _, w := range c.not {
				if strings.Contains(text, w) {
					t.Errorf("text has %q:\n%s", w, text)
				}
			}
		})
	}
}

func TestPingRangeFor(t *testing.T) {
	for _, c := range []struct {
		gid       int
		cur, want string
	}{
		{998, "1 0", "998 998"},
		{998, "65534 65534", "998 998"},
		{998, "", "998 998"},
		{998, "x y", "998 998"},
		{998, "100 200", "100 998"},
		{998, "1000 2000", "998 2000"},
		{998, "0 2147483647", "0 2147483647"},
		{65534, "65534 65534", "65534 65534"},
	} {
		if got := PingRangeFor(c.gid, c.cur); got != c.want {
			t.Errorf("PingRangeFor(%d, %q) = %q, want %q", c.gid, c.cur, got, c.want)
		}
	}
}

// A refused socket is the probe's error — nothing falls back — and the
// prober's state says so with the same text; a kernel without IPv6 leaves
// the host able to ping.
func TestStateFollowsTheSockets(t *testing.T) {
	withPolicy(t, &Policy{Enabled: true, Allowed: everything()})
	withGroups(t, "65534 65534", 998)
	p := New(Config{})
	var v4err, v6err error
	p.open = func(dst netip.Addr, _ bool) (conn, error) {
		err := v4err
		if dst.Is6() {
			err = v6err
		}
		if err != nil {
			return nil, err
		}
		return newBlockingConn(), nil
	}

	v4err, v6err = newNotPermitted(syscall.EACCES), newNotPermitted(syscall.EACCES)
	_, err := p.Ping(context.Background(), PingRequest{Target: "198.51.100.1", Count: 3})
	if !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("Ping = %v, want the not-permitted error", err)
	}
	st := p.State()
	if st.Status != StatusNotPermitted || st.IPv4 != StatusNotPermitted || st.Detail != v4err.Error() || st.GID != 998 ||
		st.Range != "65534 65534" || strings.Join(st.Allowed, ",") != "0.0.0.0/0,::/0" {
		t.Errorf("State() = %+v", st)
	}

	// Fixed (the drop-in applied): the next self-check, a minute on, sees it.
	v4err = nil
	v6err = &UnsupportedError{Family: "IPv6", Err: syscall.EAFNOSUPPORT}
	p.mu.Lock()
	p.v4.at, p.v6.at = p.v4.at.Add(-2*stateCheckAge), p.v6.at.Add(-2*stateCheckAge)
	p.mu.Unlock()
	st = p.State()
	if st.Status != StatusOK || st.IPv4 != StatusOK || st.IPv6 != StatusUnsupported || !strings.Contains(st.Detail, "IPv6") {
		t.Errorf("State() after the fix = %+v, want ok with IPv6 unsupported", st)
	}

	// A seccomp profile: EPERM.
	v4err = newNotPermitted(syscall.EPERM)
	p.mu.Lock()
	p.v4.at = p.v4.at.Add(-2 * stateCheckAge)
	p.mu.Unlock()
	if st := p.State(); st.Status != StatusNotPermitted || !strings.Contains(st.Detail, "seccomp") {
		t.Errorf("State() under seccomp = %+v", st)
	}
}

// blockingConn waits in Recv until it is closed: a socket whose replies
// never come.
type blockingConn struct {
	once   sync.Once
	closed chan struct{}
	sends  atomic.Int32
}

func newBlockingConn() *blockingConn { return &blockingConn{closed: make(chan struct{})} }

func (c *blockingConn) Send(uint16, []byte, int) (time.Time, error) {
	c.sends.Add(1)
	return time.Now(), nil
}

func (c *blockingConn) Recv(time.Time) (event, error) {
	<-c.closed
	return event{}, errClosed
}

func (c *blockingConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

// A cancelled probe closes its socket at once and returns the context's
// error; a full prober makes the next probe wait, and that wait ends with
// its context too.
func TestCancellationAndMaxInFlight(t *testing.T) {
	withPolicy(t, &Policy{Enabled: true, Allowed: everything()})
	p := New(Config{MaxInFlight: 2})
	var mu sync.Mutex
	var conns []*blockingConn
	p.open = func(netip.Addr, bool) (conn, error) {
		c := newBlockingConn()
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		return c, nil
	}
	opened := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(conns)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errs := make(chan error, 2)
	go func() { _, err := p.Ping(ctx, PingRequest{Target: "198.51.100.1", Count: 10}); errs <- err }()
	go func() { _, err := p.Traceroute(ctx, TraceRequest{Target: "198.51.100.2"}); errs <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for opened() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the two probes never opened their sockets")
		}
		time.Sleep(time.Millisecond)
	}

	// Both slots are taken: a third probe waits, and gives up with its ctx.
	third, cancelThird := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelThird()
	if _, err := p.Ping(third, PingRequest{Target: "198.51.100.3", Count: 1}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a third probe over MaxInFlight 2: %v, want its context's deadline", err)
	}
	if n := opened(); n != 2 {
		t.Errorf("%d sockets opened, want 2: the third probe must not open one", n)
	}

	start := time.Now()
	cancel()
	for range 2 {
		select {
		case err := <-errs:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("a cancelled probe returned %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a cancelled probe did not return")
		}
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("the cancelled probes took %v to return: they waited out their deadlines", took)
	}
	for i, c := range conns {
		select {
		case <-c.closed:
		default:
			t.Errorf("socket %d was not closed", i)
		}
	}
	// The slots are free again.
	if _, err := p.Check(context.Background(), "198.51.100.4"); err != nil {
		t.Fatal(err)
	}
	if len(p.sem) != 0 {
		t.Errorf("%d slots still taken after every probe returned", len(p.sem))
	}
}
