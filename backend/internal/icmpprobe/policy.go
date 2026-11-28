package icmpprobe

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync/atomic"
)

// Policy is the process-wide fence on host pings. main installs it next to
// the device fence (routeros.SetDialPolicy), from MIKROTIK_NMS_POLLERS and
// MIKROTIK_NMS_PROBE_CIDRS, before anything can ping.
type Policy struct {
	// Enabled is false while polling is off (MIKROTIK_NMS_POLLERS=off): no
	// echo request is sent and no name is resolved, whatever Allowed says.
	Enabled bool
	// Allowed are the prefixes a target may resolve into
	// (MIKROTIK_NMS_PROBE_CIDRS). Empty refuses every target: fail closed.
	Allowed []netip.Prefix
}

var policy atomic.Pointer[Policy]

// SetPolicy installs the policy every later probe consults. A process that
// never installs one reaches loopback only (loopbackOnly): a test that
// builds a real prober cannot send ICMP off the host by accident.
func SetPolicy(p *Policy) { policy.Store(p) }

// loopbackOnly is what a process without a policy may ping.
var loopbackOnly = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}

// ErrOff is returned by every probe while polling is off.
var ErrOff = errors.New("host pings are off on this instance (MIKROTIK_NMS_POLLERS=off)")

// ErrTargetNotAllowed matches (errors.Is) every *TargetNotAllowedError.
var ErrTargetNotAllowed = errors.New("target is outside MIKROTIK_NMS_PROBE_CIDRS")

// TargetNotAllowedError names the target the allow-list refused.
type TargetNotAllowedError struct {
	Target  string     // the target as configured (an address or a host name)
	Addr    netip.Addr // the address it resolved to
	Allowed []netip.Prefix
	// NoPolicy: no policy is installed, so only loopback is allowed.
	NoPolicy bool
}

func (e *TargetNotAllowedError) Error() string {
	target := e.Target
	if e.Addr.IsValid() && e.Addr.String() != strings.TrimSpace(e.Target) {
		target = fmt.Sprintf("%s (%s)", e.Target, e.Addr)
	}
	if e.NoPolicy {
		return fmt.Sprintf("target %s is not loopback, and no probe policy is installed: "+
			"without one host pings reach 127.0.0.0/8 and ::1 only", target)
	}
	return fmt.Sprintf("target %s is outside MIKROTIK_NMS_PROBE_CIDRS (%s)", target, describePrefixes(e.Allowed))
}

// Is lets errors.Is(err, ErrTargetNotAllowed) match.
func (e *TargetNotAllowedError) Is(target error) bool { return target == ErrTargetNotAllowed }

func describePrefixes(ps []netip.Prefix) string {
	if len(ps) == 0 {
		return "no prefixes are allowed"
	}
	return "allowed: " + strings.Join(prefixStrings(ps), ", ")
}

func prefixStrings(ps []netip.Prefix) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.String())
	}
	return out
}

// Enabled reports whether this process may send host pings at all: nil, or
// ErrOff.
func Enabled() error {
	if p := policy.Load(); p != nil && !p.Enabled {
		return ErrOff
	}
	return nil
}

// allowed is the allow-list in force, and whether it is the no-policy
// default.
func allowed() (prefixes []netip.Prefix, noPolicy bool) {
	if p := policy.Load(); p != nil {
		return p.Allowed, false
	}
	return loopbackOnly, true
}

// CheckAddr decides whether a, the address target resolved to, may be
// pinged: nil, ErrOff or a *TargetNotAllowedError. A mapped IPv4 address is
// checked as IPv4, a zone is ignored.
func CheckAddr(target string, a netip.Addr) error {
	if err := Enabled(); err != nil {
		return err
	}
	prefixes, noPolicy := allowed()
	a = a.Unmap().WithZone("")
	for _, p := range prefixes {
		if p.Contains(a) {
			return nil
		}
	}
	return &TargetNotAllowedError{Target: target, Addr: a, Allowed: prefixes, NoPolicy: noPolicy}
}
