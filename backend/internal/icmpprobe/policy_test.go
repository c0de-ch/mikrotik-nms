package icmpprobe

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

// withPolicy installs p for one test and puts the previous policy back.
// Tests that install a policy never run in parallel.
func withPolicy(t *testing.T, p *Policy) {
	t.Helper()
	prev := policy.Load()
	SetPolicy(p)
	t.Cleanup(func() { SetPolicy(prev) })
}

func everything() []netip.Prefix {
	return []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")}
}

// probeOf is a prober whose socket and name lookups are the test's: every
// open is counted and fails unless open says otherwise.
func probeOf(t *testing.T, lookup map[string][]netip.Addr) (p *Prober, opens *int, lookups *int) {
	t.Helper()
	opens, lookups = new(int), new(int)
	p = New(Config{Lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
		*lookups++
		addrs, ok := lookup[host]
		if !ok {
			return nil, errors.New("no such host")
		}
		return addrs, nil
	}})
	p.open = func(netip.Addr, bool) (conn, error) {
		*opens++
		return nil, errors.New("test: no socket")
	}
	return p, opens, lookups
}

// With polling off nothing happens: no name is looked up and no socket is
// opened, for a burst, a traceroute or a check alike.
func TestPolicyOffSendsNothing(t *testing.T) {
	withPolicy(t, &Policy{Enabled: false, Allowed: everything()})
	p, opens, lookups := probeOf(t, map[string][]netip.Addr{"dns.example": {netip.MustParseAddr("192.0.2.53")}})
	ctx := context.Background()
	if _, err := p.Check(ctx, "dns.example"); !errors.Is(err, ErrOff) {
		t.Errorf("Check: %v, want ErrOff", err)
	}
	if _, err := p.Ping(ctx, PingRequest{Target: "192.0.2.1", Count: 3}); !errors.Is(err, ErrOff) {
		t.Errorf("Ping: %v, want ErrOff", err)
	}
	if _, err := p.Traceroute(ctx, TraceRequest{Target: "dns.example"}); !errors.Is(err, ErrOff) {
		t.Errorf("Traceroute: %v, want ErrOff", err)
	}
	if *opens != 0 || *lookups != 0 {
		t.Errorf("polling off: %d sockets opened, %d names looked up; want none", *opens, *lookups)
	}
	if st := p.State(); st.Status != StatusOff || st.IPv4 != StatusOff || !strings.Contains(st.Detail, "MIKROTIK_NMS_POLLERS=off") || *opens != 0 {
		t.Errorf("State() = %+v after %d opens, want off with no socket opened", st, *opens)
	}
}

// Targets are checked after resolution against the probe allow-list, not
// the device fence: a refusal names the target, its address and the
// variable.
func TestPolicyAllowList(t *testing.T) {
	withPolicy(t, &Policy{Enabled: true, Allowed: []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("2001:db8::/32")}})
	p, opens, _ := probeOf(t, map[string][]netip.Addr{
		"in.example":   {netip.MustParseAddr("198.51.100.53")},
		"out.example":  {netip.MustParseAddr("203.0.113.7")},
		"both.example": {netip.MustParseAddr("2001:db8::53"), netip.MustParseAddr("198.51.100.54")},
		"v6.example":   {netip.MustParseAddr("2001:db8::54")},
	})
	ctx := context.Background()
	for target, want := range map[string]string{
		"198.51.100.9":        "198.51.100.9",
		"in.example":          "198.51.100.53",
		"both.example":        "198.51.100.54", // IPv4 first, wherever it stands
		"v6.example":          "2001:db8::54",
		"::ffff:198.51.100.7": "198.51.100.7", // a mapped literal is IPv4
	} {
		a, err := p.Check(ctx, target)
		if err != nil || a.String() != want {
			t.Errorf("Check(%s) = %v, %v; want %s", target, a, err, want)
		}
	}
	for _, target := range []string{"203.0.113.1", "out.example"} {
		_, err := p.Check(ctx, target)
		var tna *TargetNotAllowedError
		if !errors.As(err, &tna) || !errors.Is(err, ErrTargetNotAllowed) || !strings.Contains(err.Error(), "MIKROTIK_NMS_PROBE_CIDRS") ||
			!strings.Contains(err.Error(), "203.0.113.") || !strings.Contains(err.Error(), "198.51.100.0/24") {
			t.Errorf("Check(%s) = %v, want a refusal naming the address and MIKROTIK_NMS_PROBE_CIDRS", target, err)
		}
	}
	if _, err := p.Ping(ctx, PingRequest{Target: "out.example", Count: 1}); !errors.Is(err, ErrTargetNotAllowed) || *opens != 0 {
		t.Errorf("Ping of a refused target: %v after %d opens, want a refusal and no socket", err, *opens)
	}

	// An empty list refuses everything (fail closed).
	withPolicy(t, &Policy{Enabled: true})
	if _, err := p.Check(ctx, "198.51.100.9"); !errors.Is(err, ErrTargetNotAllowed) || !strings.Contains(err.Error(), "no prefixes are allowed") {
		t.Errorf("an empty allow-list: %v", err)
	}
}

func TestNamesAndAddressesThatCannotBePinged(t *testing.T) {
	withPolicy(t, &Policy{Enabled: true, Allowed: everything()})
	p, _, _ := probeOf(t, map[string][]netip.Addr{"empty.example": nil})
	ctx := context.Background()
	for _, target := range []string{"nxdomain.example", "empty.example", "  "} {
		_, err := p.Check(ctx, target)
		var re *ResolveError
		if !errors.As(err, &re) {
			t.Errorf("Check(%q) = %v, want a *ResolveError", target, err)
		}
	}
	for _, target := range []string{"0.0.0.0", "::", "224.0.0.1", "ff02::1", "255.255.255.255", "fe80::1", "fe80::1%eth0"} {
		if _, err := p.Check(ctx, target); !errors.Is(err, ErrNotUnicast) {
			t.Errorf("Check(%s) = %v, want ErrNotUnicast", target, err)
		}
	}
}

// Without a policy — a test that builds a real prober — only loopback can be
// pinged: nothing leaves the host by accident.
func TestNoPolicyReachesLoopbackOnly(t *testing.T) {
	withPolicy(t, nil)
	p, _, _ := probeOf(t, nil)
	ctx := context.Background()
	for _, target := range []string{"127.0.0.1", "127.3.2.1", "::1"} {
		if _, err := p.Check(ctx, target); err != nil {
			t.Errorf("Check(%s) without a policy = %v, want allowed", target, err)
		}
	}
	_, err := p.Check(ctx, "192.0.2.1")
	var tna *TargetNotAllowedError
	if !errors.As(err, &tna) || !tna.NoPolicy || !strings.Contains(err.Error(), "no probe policy is installed") {
		t.Errorf("Check(192.0.2.1) without a policy = %v, want a loopback-only refusal", err)
	}
}
