package icmpprobe

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// ErrNotPermitted matches (errors.Is) every *NotPermittedError.
var ErrNotPermitted = errors.New("ping sockets are not permitted for this process")

// ErrUnsupported matches every *UnsupportedError: no ICMP ping sockets here
// (not Linux, or a kernel without the family).
var ErrUnsupported = errors.New("ICMP ping sockets are not supported on this host")

// ErrNotUnicast refuses a target that is not one host: unspecified,
// multicast, broadcast, or an IPv6 link-local address (it needs a zone).
var ErrNotUnicast = errors.New("not a unicast address")

// pingRangeFile is where the kernel shows net.ipv4.ping_group_range.
const pingRangeFile = "/proc/sys/net/ipv4/ping_group_range"

// sysctlDropIn is the file deploy/lxc/install.sh writes the range to.
const sysctlDropIn = "/etc/sysctl.d/60-mikrotik-nms-ping.conf"

// The readers the not-permitted text is built from; tests replace them.
var (
	readPingGroupRange = func() string {
		b, err := os.ReadFile(pingRangeFile)
		if err != nil {
			return ""
		}
		return strings.Join(strings.Fields(string(b)), " ")
	}
	processGroups = func() (egid int, groups []int) {
		groups, _ = os.Getgroups()
		return os.Getegid(), groups
	}
)

// NotPermittedError is a socket() the kernel refused: EACCES when the
// process's groups are outside net.ipv4.ping_group_range (or an LSM such
// as AppArmor or SELinux says no), EPERM when a seccomp or security profile
// does. Its text is what a sample records and the page shows: what is wrong
// and how to fix it.
type NotPermittedError struct {
	Errno  syscall.Errno
	GID    int    // the effective group id
	Groups []int  // the supplementary groups
	Range  string // the range as the kernel shows it, "LOW HIGH"; "" unreadable
}

// newNotPermitted builds the error of a refused socket() from what the
// process can see of its permissions now.
func newNotPermitted(errno syscall.Errno) *NotPermittedError {
	gid, groups := processGroups()
	return &NotPermittedError{Errno: errno, GID: gid, Groups: groups, Range: readPingGroupRange()}
}

// Is lets errors.Is(err, ErrNotPermitted) match.
func (e *NotPermittedError) Is(target error) bool { return target == ErrNotPermitted }

// Unwrap exposes the errno (errors.Is(err, syscall.EACCES)).
func (e *NotPermittedError) Unwrap() error { return e.Errno }

const (
	notPermittedLead = "the NMS host may not open ICMP ping sockets: "
	orFromADevice    = " Or set the target to ping from a device."
)

func (e *NotPermittedError) Error() string {
	if e.Errno == syscall.EPERM {
		return notPermittedLead + "socket(SOCK_DGRAM, IPPROTO_ICMP) is refused (operation not permitted) — " +
			"a seccomp or security profile blocks it for this process." + orFromADevice
	}
	low, high, ok := parsePingRange(e.Range)
	unmapped := ok && low == 65534 && high == 65534
	if ok && !unmapped && low <= high {
		for _, g := range append([]int{e.GID}, e.Groups...) {
			if low <= g && g <= high {
				// The range lets the process in: something else refused.
				return notPermittedLead + fmt.Sprintf("net.ipv4.ping_group_range (%q) allows group %d, yet socket() was "+
					"refused (permission denied) — a security profile (AppArmor, SELinux) blocks ICMP sockets for this process.",
					e.Range, g) + orFromADevice
			}
		}
	}
	want := PingRangeFor(e.GID, e.Range)
	var why string
	switch {
	case !ok:
		why = fmt.Sprintf("net.ipv4.ping_group_range cannot be read, and this process's group %d may not open them", e.GID)
	case unmapped:
		why = fmt.Sprintf("net.ipv4.ping_group_range reads \"65534 65534\" (how a container shows a range it cannot map, "+
			"such as the kernel's default \"1 0\", which allows no group) and does not include this process's group %d", e.GID)
	case low > high:
		why = fmt.Sprintf("net.ipv4.ping_group_range is %q, which allows no group", e.Range)
	default:
		why = fmt.Sprintf("net.ipv4.ping_group_range is %q and does not include this process's group %d", e.Range, e.GID)
	}
	return notPermittedLead + why + fmt.Sprintf(" — set it to %q (deploy/lxc/install.sh writes %s; in a container set "+
		"the sysctl on the service or pod); no restart needed.", want, sysctlDropIn) + orFromADevice
}

// parsePingRange reads "LOW HIGH".
func parsePingRange(s string) (low, high int, ok bool) {
	f := strings.Fields(s)
	if len(f) != 2 {
		return 0, 0, false
	}
	l, err1 := strconv.Atoi(f[0])
	h, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return l, h, true
}

// PingRangeFor is the range that lets gid open ping sockets, by the rule the
// installer follows (deploy/lxc/ping-sockets.sh): "GID GID" when the range is
// unreadable, allows no group ("1 0") or reads "65534 65534" (a container's
// unmapped view of it); otherwise the range widened just enough to include
// gid, so no group loses access. A range that covers gid is returned as it
// is.
func PingRangeFor(gid int, current string) string {
	low, high, ok := parsePingRange(current)
	if !ok || low > high || (low == 65534 && high == 65534 && gid != 65534) {
		return fmt.Sprintf("%d %d", gid, gid)
	}
	return fmt.Sprintf("%d %d", min(low, gid), max(high, gid))
}

// UnsupportedError: this host has no ICMP ping sockets of a family.
type UnsupportedError struct {
	Family string // "IPv4" or "IPv6"
	Err    error
}

func (e *UnsupportedError) Error() string {
	return fmt.Sprintf("%s ping sockets are not supported on this host (%v)", e.Family, e.Err)
}

// Is lets errors.Is(err, ErrUnsupported) match.
func (e *UnsupportedError) Is(target error) bool { return target == ErrUnsupported }

func (e *UnsupportedError) Unwrap() error { return e.Err }

// ResolveError: a target's host name did not resolve to an address.
type ResolveError struct {
	Target string
	Err    error
}

func (e *ResolveError) Error() string { return fmt.Sprintf("resolve %s: %v", e.Target, e.Err) }

func (e *ResolveError) Unwrap() error { return e.Err }

// SendError: not one echo request of a burst or a traceroute could be sent
// (no route, a firewall's refusal): the probe did not run.
type SendError struct {
	Addr netip.Addr
	Err  error
}

func (e *SendError) Error() string {
	return fmt.Sprintf("no echo request could be sent to %s: %v", e.Addr, e.Err)
}

func (e *SendError) Unwrap() error { return e.Err }

func familyOf(a netip.Addr) string {
	if a.Is6() {
		return "IPv6"
	}
	return "IPv4"
}
