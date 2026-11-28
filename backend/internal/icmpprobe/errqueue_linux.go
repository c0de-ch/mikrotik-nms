//go:build linux

package icmpprobe

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net/netip"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/sys/unix"
)

// sockExtendedErrLen is the size of struct sock_extended_err, the
// IP_RECVERR / IPV6_RECVERR control message's data ahead of the offender's
// address (SO_EE_OFFENDER): u32 ee_errno, u8 ee_origin, u8 ee_type, u8
// ee_code, u8 ee_pad, u32 ee_info, u32 ee_data, in host byte order.
const sockExtendedErrLen = 16

// parseErrQueue turns one MSG_ERRQUEUE datagram into an event: payload is
// the probe the error quotes, from its ICMP header (type, code, checksum,
// identifier, sequence number, data); oob holds the control message with
// the error's origin, type and code and the router that sent it. ok is
// false for anything else: another origin (a local error), a type that says
// nothing about the path, a short quote or a truncated message.
func parseErrQueue(payload, oob []byte, v6 bool) (event, bool) {
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return event{}, false
	}
	level, typ, origin := int32(unix.SOL_IP), int32(unix.IP_RECVERR), uint8(unix.SO_EE_ORIGIN_ICMP)
	echo := uint8(8)
	if v6 {
		level, typ, origin = unix.SOL_IPV6, unix.IPV6_RECVERR, unix.SO_EE_ORIGIN_ICMP6
		echo = 128
	}
	for _, m := range msgs {
		if m.Header.Level != level || m.Header.Type != typ {
			continue
		}
		d := m.Data
		if len(d) < sockExtendedErrLen || d[4] != origin {
			return event{}, false
		}
		kind, status := classifyICMP(v6, d[5], d[6])
		if kind == 0 {
			return event{}, false
		}
		from, ok := offender(d[sockExtendedErrLen:])
		if !ok || len(payload) < 8 || payload[0] != echo {
			return event{}, false
		}
		return event{
			kind: kind, seq: binary.BigEndian.Uint16(payload[6:8]), payload: bytes.Clone(payload[8:]),
			from: from, icmpType: d[5], icmpCode: d[6], status: status,
		}, true
	}
	return event{}, false
}

// offender reads the struct sockaddr_in / sockaddr_in6 that follows the
// extended error: the router that sent the ICMP error.
func offender(sa []byte) (netip.Addr, bool) {
	if len(sa) < 2 {
		return netip.Addr{}, false
	}
	switch binary.NativeEndian.Uint16(sa[0:2]) {
	case unix.AF_INET:
		if len(sa) >= 8 {
			return netip.AddrFrom4([4]byte(sa[4:8])), true
		}
	case unix.AF_INET6:
		if len(sa) >= 24 {
			return netip.AddrFrom16([16]byte(sa[8:24])).Unmap(), true
		}
	}
	return netip.Addr{}, false
}

// parseReply turns a datagram of the normal queue into an event: an echo
// reply, its data copied out of the read buffer.
func parseReply(b []byte, from unix.Sockaddr, v6 bool) (event, bool) {
	proto := 1 // ICMP
	var want icmp.Type = ipv4.ICMPTypeEchoReply
	if v6 {
		proto, want = 58, ipv6.ICMPTypeEchoReply
	}
	m, err := icmp.ParseMessage(proto, b)
	if err != nil || m.Type != want {
		return event{}, false
	}
	echo, ok := m.Body.(*icmp.Echo)
	if !ok {
		return event{}, false
	}
	ev := event{kind: evReply, seq: uint16(echo.Seq), payload: bytes.Clone(echo.Data), icmpCode: uint8(m.Code)}
	switch sa := from.(type) {
	case *unix.SockaddrInet4:
		ev.from = netip.AddrFrom4(sa.Addr)
		ev.icmpType = 0
	case *unix.SockaddrInet6:
		ev.from = netip.AddrFrom16(sa.Addr).Unmap()
		ev.icmpType = 129
	}
	return ev, true
}

// isICMPErrno reports an errno an ICMP error turns into on the socket (the
// kernel's icmp_err_convert, icmpv6_err_convert and ping_err): with the
// error queue on, the socket's pending error fails the next send or normal
// read once with one of these.
func isICMPErrno(err error) bool {
	var en unix.Errno
	if !errors.As(err, &en) {
		return false
	}
	switch en {
	case unix.EHOSTUNREACH, unix.ENETUNREACH, unix.EHOSTDOWN, unix.ENONET, unix.ECONNREFUSED,
		unix.ENOPROTOOPT, unix.EPROTO, unix.EOPNOTSUPP, unix.EACCES, unix.EMSGSIZE, unix.EREMOTEIO:
		return true
	}
	return false
}
