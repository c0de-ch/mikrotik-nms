//go:build linux

package icmpprobe

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/sys/unix"
)

// The ping socket: SOCK_DGRAM of IPPROTO_ICMP (IPPROTO_ICMPV6), the kind an
// unprivileged process may open when its group is in
// net.ipv4.ping_group_range. The kernel sets the echo's identifier to the
// socket's (and the ICMPv6 checksum), delivers only the echo replies that
// carry it, and — with IP_RECVERR / IPV6_RECVERR on — queues the ICMP errors
// a probe drew on the socket's error queue, with the router that sent them.
// This file is the only one that opens it (internal/fences).

const (
	// sendRetries: with the error queue on, an ICMP error the socket has
	// not been read for yet fails the next sendto once (the socket's pending
	// error), and that echo request is not sent; it is sent again.
	sendRetries = 3
	// maxDrain bounds the datagrams one wake-up reads from each queue.
	maxDrain = 64
	// pollEvery is the fallback's period when the netpoller cannot wait on
	// the socket.
	pollEvery = 5 * time.Millisecond
)

// openPingSocket opens a ping socket of dst's family; recvErr turns its
// error queue on (traceroutes). A burst needs no error queue: without it an
// unconnected ping socket never sees an ICMP error, and an unreachable host
// is plain loss, as on RouterOS.
func openPingSocket(dst netip.Addr, recvErr bool) (conn, error) {
	v6 := dst.Is6()
	network, laddr := "udp4", "0.0.0.0"
	if v6 {
		network, laddr = "udp6", "::"
	}
	pc, err := icmp.ListenPacket(network, laddr)
	if err != nil {
		return nil, classifyOpen(err, v6)
	}
	var inner net.PacketConn
	if v6 {
		inner = pc.IPv6PacketConn().PacketConn
	} else {
		inner = pc.IPv4PacketConn().PacketConn
	}
	uc, ok := inner.(*net.UDPConn)
	if !ok {
		pc.Close()
		return nil, fmt.Errorf("icmpprobe: a ping socket is a %T, not a *net.UDPConn", inner)
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		pc.Close()
		return nil, err
	}
	c := &sockConn{pc: pc, uc: uc, raw: raw, dst: dst, v6: v6, recvErr: recvErr,
		buf: make([]byte, 1500), oob: make([]byte, 512)}
	c.write = uc.WriteToUDPAddrPort
	if recvErr {
		level, opt := unix.SOL_IP, unix.IP_RECVERR
		if v6 {
			level, opt = unix.SOL_IPV6, unix.IPV6_RECVERR
		}
		if err := c.setInt(level, opt, 1); err != nil {
			pc.Close()
			return nil, fmt.Errorf("icmpprobe: turn the error queue on: %w", err)
		}
	}
	return c, nil
}

// classifyOpen names a refused socket(): EACCES and EPERM are permissions
// (*NotPermittedError), a missing family is ErrUnsupported.
func classifyOpen(err error, v6 bool) error {
	family := "IPv4"
	if v6 {
		family = "IPv6"
	}
	switch {
	case errors.Is(err, syscall.EACCES):
		return newNotPermitted(syscall.EACCES)
	case errors.Is(err, syscall.EPERM):
		return newNotPermitted(syscall.EPERM)
	case errors.Is(err, syscall.EAFNOSUPPORT), errors.Is(err, syscall.EPROTONOSUPPORT), errors.Is(err, syscall.ESOCKTNOSUPPORT):
		return &UnsupportedError{Family: family, Err: err}
	}
	return err
}

// sockConn is a ping socket as the engines use it. Only the engine's
// goroutine calls Send and Recv; Close may come from another (a cancelled
// context).
type sockConn struct {
	pc      *icmp.PacketConn
	uc      *net.UDPConn
	raw     syscall.RawConn
	dst     netip.Addr
	v6      bool
	recvErr bool
	ttl     int // the TTL set on the socket; 0 = its default
	buf     []byte
	oob     []byte
	pending []event
	// polling: the netpoller refused to wait on this socket once; Recv
	// polls it by hand from then on.
	polling bool
	// write sends one datagram (a seam for the resend's tests).
	write     func(b []byte, addr netip.AddrPort) (int, error)
	closeOnce sync.Once
	closeErr  error
}

func (c *sockConn) setInt(level, opt, v int) error {
	var serr error
	if err := c.raw.Control(func(fd uintptr) { serr = unix.SetsockoptInt(int(fd), level, opt, v) }); err != nil {
		return err
	}
	return serr
}

// Send transmits one echo request. The identifier is the kernel's to set; a
// ttl > 0 is set on the socket first (IP_TTL, IPV6_UNICAST_HOPS). With the
// error queue on, a send that fails for a pending ICMP error is retried: it
// did not go out.
func (c *sockConn) Send(seq uint16, payload []byte, ttl int) (time.Time, error) {
	if ttl > 0 && ttl != c.ttl {
		level, opt := unix.IPPROTO_IP, unix.IP_TTL
		if c.v6 {
			level, opt = unix.IPPROTO_IPV6, unix.IPV6_UNICAST_HOPS
		}
		if err := c.setInt(level, opt, ttl); err != nil {
			return time.Time{}, fmt.Errorf("set the TTL to %d: %w", ttl, err)
		}
		c.ttl = ttl
	}
	var typ icmp.Type = ipv4.ICMPTypeEcho
	if c.v6 {
		typ = ipv6.ICMPTypeEchoRequest
	}
	b, err := (&icmp.Message{Type: typ, Code: 0, Body: &icmp.Echo{ID: 0, Seq: int(seq), Data: payload}}).Marshal(nil)
	if err != nil {
		return time.Time{}, err
	}
	dst := netip.AddrPortFrom(c.dst, 0)
	for attempt := 0; ; attempt++ {
		at := time.Now()
		_, err := c.write(b, dst)
		if err == nil || !c.recvErr || attempt >= sendRetries || !isICMPErrno(err) {
			return at, err
		}
	}
}

// Recv returns the next reply or ICMP error, waiting in the netpoller until
// deadline. Each wake-up empties both queues, as the poller is
// edge-triggered.
func (c *sockConn) Recv(deadline time.Time) (event, error) {
	for {
		if len(c.pending) > 0 {
			ev := c.pending[0]
			c.pending = c.pending[1:]
			return ev, nil
		}
		if !time.Now().Before(deadline) || c.polling {
			// A RawConn.Read whose deadline has passed returns before it
			// looks at the socket: the last look is a Control.
			if err := c.raw.Control(func(fd uintptr) { c.drain(int(fd)) }); err != nil {
				return event{}, closedOr(err)
			}
			if len(c.pending) > 0 {
				continue
			}
			left := time.Until(deadline)
			if left <= 0 {
				return event{}, errTimeout
			}
			time.Sleep(min(left, pollEvery))
			continue
		}
		if err := c.uc.SetReadDeadline(deadline); err != nil {
			return event{}, closedOr(err)
		}
		err := c.raw.Read(func(fd uintptr) bool {
			c.drain(int(fd))
			return len(c.pending) > 0
		})
		switch {
		case err == nil, errors.Is(err, os.ErrDeadlineExceeded):
		case errors.Is(err, net.ErrClosed):
			return event{}, errClosed
		default:
			// The poller would not wait on the socket (Go reports a socket
			// with only an error condition as not pollable): look at it by
			// hand from here on.
			log.Printf("icmpprobe: waiting on a ping socket failed (%v): polling it every %s", err, pollEvery)
			c.polling = true
		}
	}
}

func closedOr(err error) error {
	if errors.Is(err, net.ErrClosed) {
		return errClosed
	}
	return err
}

// drain reads every queued error and reply without blocking: the error
// queue first (an entry there also fails the next normal read once — the
// socket's pending error — which is skipped), then the normal queue.
func (c *sockConn) drain(fd int) {
	if c.recvErr {
		for range maxDrain {
			n, oobn, _, _, err := unix.Recvmsg(fd, c.buf, c.oob, unix.MSG_ERRQUEUE|unix.MSG_DONTWAIT)
			if err != nil {
				break
			}
			if ev, ok := parseErrQueue(c.buf[:n], c.oob[:oobn], c.v6); ok {
				ev.at = time.Now()
				c.pending = append(c.pending, ev)
			}
		}
	}
	for range maxDrain {
		n, from, err := unix.Recvfrom(fd, c.buf, unix.MSG_DONTWAIT)
		if err != nil {
			if c.recvErr && isICMPErrno(err) {
				continue
			}
			break
		}
		if ev, ok := parseReply(c.buf[:n], from, c.v6); ok {
			ev.at = time.Now()
			c.pending = append(c.pending, ev)
		}
	}
}

// Close closes the socket; a Recv waiting on it returns errClosed. Safe to
// call more than once, from any goroutine.
func (c *sockConn) Close() error {
	c.closeOnce.Do(func() { c.closeErr = c.pc.Close() })
	return c.closeErr
}
