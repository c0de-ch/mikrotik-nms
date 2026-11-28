//go:build linux

package icmpprobe

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// cmsg builds one control message as the kernel lays it out on this
// machine: a cmsghdr, then data, padded to CMSG_SPACE.
func cmsg(level, typ int32, data []byte) []byte {
	b := make([]byte, unix.CmsgSpace(len(data)))
	h := (*unix.Cmsghdr)(unsafe.Pointer(&b[0]))
	h.Level, h.Type = level, typ
	h.SetLen(unix.CmsgLen(len(data)))
	copy(b[unix.CmsgLen(0):], data)
	return b
}

// extErr is a struct sock_extended_err and the offender's address after it.
func extErr(origin, typ, code uint8, from netip.Addr) []byte {
	d := make([]byte, sockExtendedErrLen)
	binary.NativeEndian.PutUint32(d[0:4], uint32(unix.EHOSTUNREACH))
	d[4], d[5], d[6] = origin, typ, code
	if !from.IsValid() {
		return d
	}
	if from.Is4() {
		sa := make([]byte, 16)
		binary.NativeEndian.PutUint16(sa[0:2], unix.AF_INET)
		a := from.As4()
		copy(sa[4:8], a[:])
		return append(d, sa...)
	}
	sa := make([]byte, 28)
	binary.NativeEndian.PutUint16(sa[0:2], unix.AF_INET6)
	a := from.As16()
	copy(sa[8:24], a[:])
	return append(d, sa...)
}

// quoted is the echo request an ICMP error quotes: its ICMP header and
// data.
func quoted(typ uint8, seq uint16, data string) []byte {
	b := []byte{typ, 0, 0, 0, 0x12, 0x34, 0, 0}
	binary.BigEndian.PutUint16(b[6:8], seq)
	return append(b, data...)
}

func TestParseErrQueue(t *testing.T) {
	router4, router6 := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1")
	for _, c := range []struct {
		name       string
		v6         bool
		payload    []byte
		oob        []byte
		ok         bool
		kind       eventKind
		from       netip.Addr
		status     string
		seq        uint16
		payloadLen int
	}{
		{"v4 time exceeded", false, quoted(8, 300, "0123456789abcdef"),
			cmsg(unix.SOL_IP, unix.IP_RECVERR, extErr(unix.SO_EE_ORIGIN_ICMP, 11, 0, router4)), true, evTimeExceeded, router4, "", 300, 16},
		{"v4 administratively prohibited", false, quoted(8, 301, "01234567"),
			cmsg(unix.SOL_IP, unix.IP_RECVERR, extErr(unix.SO_EE_ORIGIN_ICMP, 3, 13, router4)), true, evUnreachable, router4, "administratively prohibited", 301, 8},
		{"v6 time exceeded, no data quoted", true, quoted(128, 302, ""),
			cmsg(unix.SOL_IPV6, unix.IPV6_RECVERR, extErr(unix.SO_EE_ORIGIN_ICMP6, 3, 0, router6)), true, evTimeExceeded, router6, "", 302, 0},
		{"v6 administratively prohibited", true, quoted(128, 303, "0123"),
			cmsg(unix.SOL_IPV6, unix.IPV6_RECVERR, extErr(unix.SO_EE_ORIGIN_ICMP6, 1, 1, router6)), true, evUnreachable, router6, "administratively prohibited", 303, 4},
		{"v6 packet too big", true, quoted(128, 304, ""),
			cmsg(unix.SOL_IPV6, unix.IPV6_RECVERR, extErr(unix.SO_EE_ORIGIN_ICMP6, 2, 0, router6)), true, evOtherError, router6, "packet too big", 304, 0},
		{"a local error is not the path's", false, quoted(8, 305, ""),
			cmsg(unix.SOL_IP, unix.IP_RECVERR, extErr(unix.SO_EE_ORIGIN_LOCAL, 0, 0, netip.Addr{})), false, 0, netip.Addr{}, "", 0, 0},
		{"a v4 error read as v6", true, quoted(8, 306, ""),
			cmsg(unix.SOL_IP, unix.IP_RECVERR, extErr(unix.SO_EE_ORIGIN_ICMP, 11, 0, router4)), false, 0, netip.Addr{}, "", 0, 0},
		{"a quote shorter than an ICMP header", false, []byte{8, 0, 0, 0},
			cmsg(unix.SOL_IP, unix.IP_RECVERR, extErr(unix.SO_EE_ORIGIN_ICMP, 11, 0, router4)), false, 0, netip.Addr{}, "", 0, 0},
		{"a quote of something other than our echo request", false, quoted(0, 307, ""),
			cmsg(unix.SOL_IP, unix.IP_RECVERR, extErr(unix.SO_EE_ORIGIN_ICMP, 11, 0, router4)), false, 0, netip.Addr{}, "", 0, 0},
		{"a redirect", false, quoted(8, 308, ""),
			cmsg(unix.SOL_IP, unix.IP_RECVERR, extErr(unix.SO_EE_ORIGIN_ICMP, 5, 1, router4)), false, 0, netip.Addr{}, "", 0, 0},
		{"no offender address", false, quoted(8, 309, ""),
			cmsg(unix.SOL_IP, unix.IP_RECVERR, extErr(unix.SO_EE_ORIGIN_ICMP, 11, 0, netip.Addr{})), false, 0, netip.Addr{}, "", 0, 0},
		{"a truncated control message", false, quoted(8, 310, ""),
			cmsg(unix.SOL_IP, unix.IP_RECVERR, extErr(unix.SO_EE_ORIGIN_ICMP, 11, 0, router4))[:20], false, 0, netip.Addr{}, "", 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			ev, ok := parseErrQueue(c.payload, c.oob, c.v6)
			if ok != c.ok {
				t.Fatalf("ok = %v, want %v (%+v)", ok, c.ok, ev)
			}
			if !ok {
				return
			}
			if ev.kind != c.kind || ev.from != c.from || ev.status != c.status || ev.seq != c.seq || len(ev.payload) != c.payloadLen {
				t.Errorf("event = %+v, want kind %d from %s status %q seq %d, %d bytes quoted", ev, c.kind, c.from, c.status, c.seq, c.payloadLen)
			}
		})
	}
}

func TestParseReply(t *testing.T) {
	v4 := []byte{0, 0, 0, 0, 0xf9, 0x1b, 0x01, 0x2c, 'h', 'i'} // echo reply, id 63771, seq 300
	ev, ok := parseReply(v4, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}, false)
	if !ok || ev.kind != evReply || ev.seq != 300 || string(ev.payload) != "hi" || ev.from != netip.MustParseAddr("127.0.0.1") {
		t.Errorf("v4 reply = %+v %v", ev, ok)
	}
	v6 := []byte{129, 0, 0, 0, 0xf9, 0x1c, 0x01, 0x2d, 'h', 'o'}
	ev, ok = parseReply(v6, &unix.SockaddrInet6{Addr: netip.IPv6Loopback().As16()}, true)
	if !ok || ev.kind != evReply || ev.seq != 301 || string(ev.payload) != "ho" || ev.from != netip.IPv6Loopback() {
		t.Errorf("v6 reply = %+v %v", ev, ok)
	}
	// An echo request (a ping socket never gets one, but) is not a reply.
	if _, ok := parseReply([]byte{8, 0, 0, 0, 0, 1, 0, 1}, &unix.SockaddrInet4{}, false); ok {
		t.Error("an echo request was taken for a reply")
	}
	// The data is copied out of the read buffer, which the next read reuses.
	buf := append([]byte(nil), v4...)
	ev, _ = parseReply(buf, &unix.SockaddrInet4{}, false)
	buf[8] = 'X'
	if string(ev.payload) != "hi" {
		t.Errorf("the reply's data changed with the read buffer: %q", ev.payload)
	}
}

func TestICMPErrnos(t *testing.T) {
	for _, en := range []unix.Errno{unix.EHOSTUNREACH, unix.ENETUNREACH, unix.EACCES, unix.EMSGSIZE} {
		if !isICMPErrno(&netOpError{en}) {
			t.Errorf("%v is an ICMP error's errno", en)
		}
	}
	for _, en := range []unix.Errno{unix.EAGAIN, unix.EBADF, unix.ENOBUFS} {
		if isICMPErrno(&netOpError{en}) {
			t.Errorf("%v is not", en)
		}
	}
}

// netOpError wraps an errno the way the net package's errors do.
type netOpError struct{ err error }

func (e *netOpError) Error() string { return "sendto: " + e.err.Error() }
func (e *netOpError) Unwrap() error { return e.err }
