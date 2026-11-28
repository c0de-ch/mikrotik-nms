//go:build linux

package icmpprobe

import (
	"bytes"
	"context"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A traceroute through real routers — what the fakes cannot show: that a
// probe leaves with the TTL it asks for (IP_TTL, IPV6_UNICAST_HOPS), that a
// router's Time Exceeded or Destination Unreachable comes back on the error
// queue (IP_RECVERR, IPV6_RECVERR, MSG_ERRQUEUE) with the router's address,
// and that the kernel's receive timestamp times it. The lab is two routers
// between the prober and a destination, each a network namespace with veth
// links, inside a user namespace of the test's own — no privileges, and
// nothing leaves the machine:
//
//	h  192.0.2.1      | r1 192.0.2.254, 198.51.100.1   | r2 198.51.100.254, 203.0.113.1 | d  203.0.113.10
//	   2001:db8:1::1  |    2001:db8:1::fe, 2001:db8:2::1 |    2001:db8:2::fe, 2001:db8:3::1 |    2001:db8:3::10
//
// r2 refuses 203.0.113.192/26 and 2001:db8:3:0:8000::/65 (prohibit routes).
//
// It needs iproute2's ip and a kernel that lets the test own a user
// namespace with network namespaces in it (or root, which needs only the
// network namespaces); elsewhere it skips. Ubuntu's AppArmor
// (kernel.apparmor_restrict_unprivileged_userns=1) takes the capabilities
// of an unprivileged user namespace away unless the program runs under a
// profile that allows them, as the go snap's does; without one it skips
// there too — run it as root or in a rootless container
// (docs/DEVELOPMENT.md).

// netnsLabEnv marks the copy of the test binary that runs inside the lab's
// user and network namespace.
const netnsLabEnv = "ICMPPROBE_NETNS_LAB"

func TestNetnsTraceroute(t *testing.T) {
	if os.Getenv(netnsLabEnv) == "1" {
		netnsLab(t)
		return
	}
	if testing.Short() {
		t.Skip("-short: no network-namespace lab")
	}
	if _, err := exec.LookPath("ip"); err != nil {
		t.Skipf("no ip (iproute2) to build the lab with: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// A user namespace of the lab's own, in which the test is root. Root
	// that may not make one — in a rootless container, say — keeps its own
	// and takes a network namespace alone.
	attrs := []*syscall.SysProcAttr{{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Geteuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getegid(), Size: 1}},
		Pdeathsig:   syscall.SIGKILL,
	}}
	if os.Geteuid() == 0 {
		attrs = append(attrs, &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNET, Pdeathsig: syscall.SIGKILL})
	}
	var out bytes.Buffer
	var cmd *exec.Cmd
	var err error
	for _, attr := range attrs {
		out.Reset()
		cmd = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestNetnsTraceroute$", "-test.v", "-test.count=1", "-test.timeout=100s")
		cmd.Env = append(os.Environ(), netnsLabEnv+"=1")
		cmd.SysProcAttr = attr
		cmd.Stdout, cmd.Stderr = &out, &out
		if err = cmd.Start(); err == nil {
			break
		}
	}
	if err != nil {
		t.Skipf("no user and network namespace for the lab here: %v", err)
	}
	err = cmd.Wait()
	text := out.String()
	switch {
	case err != nil:
		t.Fatalf("the lab failed (%v):\n%s", err, text)
	case strings.Contains(text, "--- SKIP: TestNetnsTraceroute ("): // the lab, not one of its subtests
		t.Skipf("the lab skipped:\n%s", text)
	case !strings.Contains(text, "--- PASS: TestNetnsTraceroute ("):
		t.Fatalf("the lab did not report a result:\n%s", text)
	}
	t.Logf("the lab:\n%s", text)
}

// netnsNode is one machine of the lab: a network namespace and the OS
// thread that lives in it. Its commands run on that thread, so the files it
// opens (/proc/sys/net) and the programs it starts are its namespace's. The
// thread is never unlocked: when its goroutine ends, the runtime ends the
// thread, and the namespace with it. A node without a thread (cmds nil) is
// the test's own namespace, h.
type netnsNode struct {
	name string
	path string // its namespace, for ip's netns argument
	cmds chan func()
}

func newNetnsNode(t *testing.T, name string) *netnsNode {
	t.Helper()
	n := &netnsNode{name: name, cmds: make(chan func())}
	ready := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // for good: see netnsNode
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			ready <- err
			return
		}
		n.path = fmt.Sprintf("/proc/%d/task/%d/ns/net", os.Getpid(), unix.Gettid())
		ready <- nil
		for f := range n.cmds {
			f()
		}
	}()
	if err := <-ready; err != nil {
		t.Fatalf("%s: a network namespace: %v", name, err)
	}
	t.Cleanup(func() { close(n.cmds) })
	return n
}

func (n *netnsNode) do(t *testing.T, f func() error) {
	t.Helper()
	var err error
	if n.cmds == nil {
		err = f()
	} else {
		done := make(chan error)
		n.cmds <- func() { done <- f() }
		err = <-done
	}
	if err != nil {
		t.Fatalf("%s: %v", n.name, err)
	}
}

func (n *netnsNode) ip(t *testing.T, args ...string) {
	t.Helper()
	n.do(t, func() error {
		if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("ip %s: %v: %s", strings.Join(args, " "), err, bytes.TrimSpace(out))
		}
		return nil
	})
}

func (n *netnsNode) sysctl(t *testing.T, key, value string) {
	t.Helper()
	n.do(t, func() error {
		return os.WriteFile("/proc/sys/"+strings.ReplaceAll(key, ".", "/"), []byte(value), 0)
	})
}

// netnsLab runs as root of the lab's user namespace (uid and gid 0) in a
// network namespace of its own, h: it builds the routers and traces
// through them.
func netnsLab(t *testing.T) {
	if err := os.WriteFile(pingRangeFile, []byte("0 0"), 0); err != nil {
		t.Skipf("no administrator rights in the test's own namespaces (an LSM may take them away, "+
			"as Ubuntu's AppArmor does with kernel.apparmor_restrict_unprivileged_userns=1): %v", err)
	}
	_, err := os.Stat("/proc/net/if_inet6")
	v6 := err == nil
	h := &netnsNode{name: "h"}
	r1, r2, d := newNetnsNode(t, "r1"), newNetnsNode(t, "r2"), newNetnsNode(t, "d")
	if v6 {
		// No duplicate address detection: every address, link-local ones
		// too, is usable as soon as its link is up.
		for _, n := range []*netnsNode{h, r1, r2, d} {
			n.sysctl(t, "net.ipv6.conf.all.accept_dad", "0")
			n.sysctl(t, "net.ipv6.conf.default.accept_dad", "0")
		}
	}

	h.ip(t, "link", "add", "name", "h0", "type", "veth", "peer", "name", "r1a", "netns", r1.path)
	r1.ip(t, "link", "add", "name", "r1b", "type", "veth", "peer", "name", "r2a", "netns", r2.path)
	r2.ip(t, "link", "add", "name", "r2b", "type", "veth", "peer", "name", "d0", "netns", d.path)
	for _, i := range []struct {
		node          *netnsNode
		dev, ip4, ip6 string
	}{
		{h, "h0", "192.0.2.1/24", "2001:db8:1::1/64"},
		{r1, "r1a", "192.0.2.254/24", "2001:db8:1::fe/64"},
		{r1, "r1b", "198.51.100.1/24", "2001:db8:2::1/64"},
		{r2, "r2a", "198.51.100.254/24", "2001:db8:2::fe/64"},
		{r2, "r2b", "203.0.113.1/24", "2001:db8:3::1/64"},
		{d, "d0", "203.0.113.10/24", "2001:db8:3::10/64"},
	} {
		i.node.ip(t, "addr", "add", i.ip4, "dev", i.dev)
		if v6 {
			i.node.ip(t, "-6", "addr", "add", i.ip6, "dev", i.dev, "nodad")
		}
		i.node.ip(t, "link", "set", i.dev, "up")
	}
	routes := []struct {
		node  *netnsNode
		route []string
	}{
		{h, []string{"default", "via", "192.0.2.254"}},
		{r1, []string{"203.0.113.0/24", "via", "198.51.100.254"}},
		{r2, []string{"192.0.2.0/24", "via", "198.51.100.1"}},
		{r2, []string{"prohibit", "203.0.113.192/26"}},
		{d, []string{"default", "via", "203.0.113.1"}},
	}
	if v6 {
		routes = append(routes, []struct {
			node  *netnsNode
			route []string
		}{
			{h, []string{"-6", "default", "via", "2001:db8:1::fe"}},
			{r1, []string{"-6", "2001:db8:3::/64", "via", "2001:db8:2::fe"}},
			{r2, []string{"-6", "2001:db8:1::/64", "via", "2001:db8:2::1"}},
			{r2, []string{"-6", "prohibit", "2001:db8:3:0:8000::/65"}},
			{d, []string{"-6", "default", "via", "2001:db8:3::1"}},
		}...)
	}
	for _, r := range routes {
		args := []string{"route", "add"}
		if r.route[0] == "-6" {
			args = []string{"-6", "route", "add"}
			r.route = r.route[1:]
		}
		r.node.ip(t, append(args, r.route...)...)
	}
	for _, n := range []*netnsNode{h, r1, r2, d} {
		n.ip(t, "link", "set", "lo", "up")
	}
	for _, n := range []*netnsNode{r1, r2, d} {
		if n != d {
			n.sysctl(t, "net.ipv4.ip_forward", "1")
			if v6 {
				n.sysctl(t, "net.ipv6.conf.all.forwarding", "1")
			}
		}
		// No ICMP rate limit: the runs below ask each router more than
		// once a second.
		n.sysctl(t, "net.ipv4.icmp_ratelimit", "0")
		if v6 {
			n.sysctl(t, "net.ipv6.icmp.ratelimit", "0")
		}
	}

	withPolicy(t, &Policy{Enabled: true, Allowed: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("2001:db8::/32")}})
	ctx := context.Background()
	p := New(Config{})
	// The first packets of a family wait for neighbour discovery (an IPv6
	// one can wait for a retransmission, a second): one answered ping per
	// family first, so the hops below are timed on a path that is up.
	for _, target := range []string{"203.0.113.10", "2001:db8:3::10"} {
		if strings.Contains(target, ":") && !v6 {
			continue
		}
		for deadline := time.Now().Add(10 * time.Second); ; {
			res, err := p.Ping(ctx, PingRequest{Target: target, Count: 1})
			if err == nil && res.Received == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the lab's path to %s never came up: %+v %v", target, res, err)
			}
		}
	}
	// A reader 300 ms late (a busy process) times its hops by the kernel's
	// stamps just the same. maxRTT is far below that lag and far above a
	// veth path's fraction of a millisecond: room for a loaded machine.
	late := New(Config{})
	readLate(late, 300*time.Millisecond)
	const maxRTT = 100.0 // ms

	for _, c := range []struct {
		target string
		hops   []string
		status string // the last hop's
		late   bool
	}{
		{"203.0.113.10", []string{"192.0.2.254", "198.51.100.254", "203.0.113.10"}, "", true},
		{"203.0.113.200", []string{"192.0.2.254", "198.51.100.254"}, "administratively prohibited", false},
		{"2001:db8:3::10", []string{"2001:db8:1::fe", "2001:db8:2::fe", "2001:db8:3::10"}, "", true},
		{"2001:db8:3:0:8000::1", []string{"2001:db8:1::fe", "2001:db8:2::fe"}, "administratively prohibited", false},
	} {
		t.Run(c.target, func(t *testing.T) {
			if strings.Contains(c.target, ":") && !v6 {
				t.Skip("no IPv6 in this kernel")
			}
			probers := map[string]*Prober{"read at once": p}
			if c.late {
				probers["read 300 ms late"] = late
			}
			for name, pr := range probers {
				tr, err := pr.Traceroute(ctx, TraceRequest{Target: c.target})
				if err != nil {
					t.Fatalf("%s: Traceroute(%s): %v", name, c.target, err)
				}
				if len(tr.Hops) != len(c.hops) {
					t.Fatalf("%s: Traceroute(%s) = %d hops %+v, want %v", name, c.target, len(tr.Hops), tr.Hops, c.hops)
				}
				var line []string
				for i, h := range tr.Hops {
					status := ""
					if i == len(tr.Hops)-1 {
						status = c.status
					}
					if h.Hop != i+1 || h.Address != c.hops[i] || h.Status != status || h.Sent != 1 || h.LastMs == nil || *h.LastMs > maxRTT {
						t.Errorf("%s: %s hop %d = %+v (%v ms), want %s %q answered within %v ms", name, c.target, i+1, h, show(h.LastMs), c.hops[i], status, maxRTT)
						continue
					}
					line = append(line, strings.TrimSpace(fmt.Sprintf("%s %.3f ms %s", h.Address, *h.LastMs, h.Status)))
				}
				t.Logf("traceroute %s, %s: %s", c.target, name, strings.Join(line, " | "))
			}
			if c.status != "" {
				return
			}
			for name, pr := range probers {
				res, err := pr.Ping(ctx, PingRequest{Target: c.target, Count: 3})
				if err != nil {
					t.Fatalf("%s: Ping(%s): %v", name, c.target, err)
				}
				if res.Received != 3 || res.RTTMaxMs == nil || *res.RTTMaxMs > maxRTT {
					t.Errorf("%s: Ping(%s) = %+v (max %v ms), want 3 of 3 within %v ms", name, c.target, res, show(res.RTTMaxMs), maxRTT)
				}
			}
		})
	}
}
