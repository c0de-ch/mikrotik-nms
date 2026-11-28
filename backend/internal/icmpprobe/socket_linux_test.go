//go:build linux

package icmpprobe

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"os"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// stubbedSocket is a sockConn whose datagrams go to write.
func stubbedSocket(recvErr bool, write func(b []byte, addr netip.AddrPort) (int, error)) *sockConn {
	return &sockConn{dst: netip.MustParseAddr("198.51.100.53"), recvErr: recvErr, write: write}
}

// With the error queue on, an ICMP error not yet read fails the next send
// once and that echo request does not go out (verified on the kernel); it is
// sent again, at most three more times. Without the error queue such an
// error cannot be pending, and a failed send is the probe's.
func TestSendRetriesAPendingICMPError(t *testing.T) {
	pending := &os.SyscallError{Syscall: "sendto", Err: unix.EHOSTUNREACH}

	writes := 0
	c := stubbedSocket(true, func(b []byte, addr netip.AddrPort) (int, error) {
		writes++
		if b[0] != 8 || addr.Addr() != netip.MustParseAddr("198.51.100.53") {
			t.Errorf("wrote %x to %s, want an echo request to the target", b, addr)
		}
		if writes == 1 {
			return 0, pending
		}
		return len(b), nil
	})
	if _, err := c.Send(7, testNonce, 0); err != nil || writes != 2 {
		t.Errorf("a pending error, then a send: err %v after %d writes, want sent on the second", err, writes)
	}

	writes = 0
	c = stubbedSocket(false, func(b []byte, _ netip.AddrPort) (int, error) { writes++; return 0, pending })
	if _, err := c.Send(7, testNonce, 0); !errors.Is(err, unix.EHOSTUNREACH) || writes != 1 {
		t.Errorf("without the error queue: err %v after %d writes, want the error after one", err, writes)
	}

	writes = 0
	c = stubbedSocket(true, func(b []byte, _ netip.AddrPort) (int, error) { writes++; return 0, pending })
	if _, err := c.Send(7, testNonce, 0); !errors.Is(err, unix.EHOSTUNREACH) || writes != 1+sendRetries {
		t.Errorf("failing every time: err %v after %d writes, want the error after %d", err, writes, 1+sendRetries)
	}

	// An error no ICMP error turns into is not retried.
	writes = 0
	c = stubbedSocket(true, func(b []byte, _ netip.AddrPort) (int, error) {
		writes++
		return 0, &os.SyscallError{Syscall: "sendto", Err: unix.ENOBUFS}
	})
	if _, err := c.Send(7, testNonce, 0); err == nil || writes != 1 {
		t.Errorf("ENOBUFS: err %v after %d writes, want the error after one", err, writes)
	}
}

func TestClassifyOpen(t *testing.T) {
	withGroups(t, "1 0", 998)
	open := func(errno syscall.Errno) error { return os.NewSyscallError("socket", errno) }

	err := classifyOpen(open(syscall.EACCES), false)
	var np *NotPermittedError
	if !errors.As(err, &np) || np.Errno != syscall.EACCES || np.GID != 998 || np.Range != "1 0" {
		t.Errorf("EACCES = %#v, want a *NotPermittedError with the range and the group", err)
	}
	if err := classifyOpen(open(syscall.EPERM), false); !errors.As(err, &np) || np.Errno != syscall.EPERM {
		t.Errorf("EPERM = %v", err)
	}
	err = classifyOpen(open(syscall.EAFNOSUPPORT), true)
	var ue *UnsupportedError
	if !errors.As(err, &ue) || ue.Family != "IPv6" || !errors.Is(err, ErrUnsupported) {
		t.Errorf("EAFNOSUPPORT = %v, want IPv6 unsupported", err)
	}
	other := open(syscall.EMFILE)
	if err := classifyOpen(other, false); err != other {
		t.Errorf("EMFILE = %v, want it unchanged", err)
	}
}

// The options a probe depends on, as the kernel reads them back on a real
// socket: the error queue on a traceroute's sockets only, receive
// timestamps on all of them, and the TTL each probe asks for (0 keeps the
// last one set). Loopback only: the echo requests go to 127.0.0.1 and ::1.
func TestPingSocketOptions(t *testing.T) {
	withPolicy(t, nil)
	for _, target := range []string{"127.0.0.1", "::1"} {
		t.Run(target, func(t *testing.T) {
			dst := netip.MustParseAddr(target)
			errLevel, errOpt, ttlLevel, ttlOpt := unix.SOL_IP, unix.IP_RECVERR, unix.IPPROTO_IP, unix.IP_TTL
			if dst.Is6() {
				errLevel, errOpt, ttlLevel, ttlOpt = unix.SOL_IPV6, unix.IPV6_RECVERR, unix.IPPROTO_IPV6, unix.IPV6_UNICAST_HOPS
			}
			for _, recvErr := range []bool{false, true} {
				cn, err := openPingSocket(dst, recvErr)
				skipUnlessPingable(t, err, target)
				if err != nil {
					t.Fatalf("openPingSocket(%s, %v): %v", target, recvErr, err)
				}
				c := cn.(*sockConn)
				get := func(level, opt int) int {
					t.Helper()
					var v int
					var gerr error
					if err := c.raw.Control(func(fd uintptr) { v, gerr = unix.GetsockoptInt(int(fd), level, opt) }); err != nil || gerr != nil {
						t.Fatalf("getsockopt(%d, %d): %v %v", level, opt, err, gerr)
					}
					return v
				}
				if got, want := get(errLevel, errOpt) != 0, recvErr; got != want {
					t.Errorf("recvErr %v: the socket's error queue is on: %v", recvErr, got)
				}
				if get(unix.SOL_SOCKET, unix.SO_TIMESTAMPNS_NEW) != 1 && get(unix.SOL_SOCKET, unix.SO_TIMESTAMPNS_OLD) != 1 {
					t.Errorf("recvErr %v: no receive timestamps (SO_TIMESTAMPNS) on the socket", recvErr)
				}
				for i, ttl := range []int{5, 9, 0} {
					if _, err := c.Send(uint16(i), testNonce, ttl); err != nil {
						t.Fatalf("Send(ttl %d): %v", ttl, err)
					}
					want := ttl
					if ttl == 0 {
						want = 9
					}
					if got := get(ttlLevel, ttlOpt); got != want {
						t.Errorf("recvErr %v: after Send(ttl %d) the socket's TTL is %d, want %d", recvErr, ttl, got, want)
					}
				}
				c.Close()
			}
		})
	}
}

// stamp is the SCM_TIMESTAMPNS control message of a datagram the kernel
// took in at, as SO_TIMESTAMPNS_NEW lays it out.
func stamp(at time.Time) []byte {
	d := make([]byte, 16)
	binary.NativeEndian.PutUint64(d[0:8], uint64(at.Unix()))
	binary.NativeEndian.PutUint64(d[8:16], uint64(at.Nanosecond()))
	return cmsg(unix.SOL_SOCKET, unix.SO_TIMESTAMPNS_NEW, d)
}

// queued is one datagram a scripted socket hands drain, or the error its
// read fails with.
type queued struct {
	payload, oob []byte
	from         unix.Sockaddr
	err          error
}

// scriptedRecv reads from two scripted queues, the error queue when flags
// ask for it; an empty queue is EAGAIN. calls records every read's flags.
func scriptedRecv(errq, normal []queued, calls *[]int) func(int, []byte, []byte, int) (int, int, int, unix.Sockaddr, error) {
	return func(_ int, p, oob []byte, flags int) (int, int, int, unix.Sockaddr, error) {
		*calls = append(*calls, flags)
		q := &normal
		if flags&unix.MSG_ERRQUEUE != 0 {
			q = &errq
		}
		if len(*q) == 0 {
			return 0, 0, 0, nil, unix.EAGAIN
		}
		d := (*q)[0]
		*q = (*q)[1:]
		if d.err != nil {
			return 0, 0, 0, nil, d.err
		}
		return copy(p, d.payload), copy(oob, d.oob), 0, d.from, nil
	}
}

// drain empties the error queue (MSG_ERRQUEUE) before the normal one when
// the socket has it on, reads past the one normal read a pending ICMP error
// fails, and times each event by its receive timestamp. A socket without
// the error queue never asks for it.
func TestDrainReadsBothQueues(t *testing.T) {
	router := netip.MustParseAddr("192.0.2.1")
	teAt, replyAt := time.Now().Add(-30*time.Millisecond), time.Now().Add(-10*time.Millisecond)
	echoReply := []byte{0, 0, 0, 0, 0x12, 0x34, 0x01, 0x2d} // seq 301
	echoReply = append(echoReply, testNonce...)
	errq := []queued{{payload: quoted(8, 300, string(testNonce)),
		oob: append(stamp(teAt), cmsg(unix.SOL_IP, unix.IP_RECVERR, extErr(unix.SO_EE_ORIGIN_ICMP, 11, 0, router))...)}}
	normal := []queued{{err: unix.EHOSTUNREACH}, {payload: echoReply, oob: stamp(replyAt), from: &unix.SockaddrInet4{Addr: [4]byte{198, 51, 100, 53}}}}

	var calls []int
	c := &sockConn{recvErr: true, opened: time.Now().Add(-time.Second), buf: make([]byte, 1500), oob: make([]byte, 512),
		recv: scriptedRecv(errq, normal, &calls)}
	c.drain(-1)
	if len(c.pending) != 2 {
		t.Fatalf("drain queued %d events, want 2 (the time exceeded, the reply): %+v", len(c.pending), c.pending)
	}
	te, rep := c.pending[0], c.pending[1]
	if te.kind != evTimeExceeded || te.seq != 300 || te.from != router || !te.at.Round(0).Equal(teAt.Round(0)) {
		t.Errorf("first event = %+v, want the time exceeded for seq 300 from %s at its stamp %v", te, router, teAt)
	}
	if rep.kind != evReply || rep.seq != 301 || rep.from != testAddr || !rep.at.Round(0).Equal(replyAt.Round(0)) {
		t.Errorf("second event = %+v, want the reply for seq 301 at its stamp %v", rep, replyAt)
	}
	errFlags, normalFlags := unix.MSG_ERRQUEUE|unix.MSG_DONTWAIT, unix.MSG_DONTWAIT
	if want := []int{errFlags, errFlags, normalFlags, normalFlags, normalFlags}; !equalInts(calls, want) {
		t.Errorf("reads with flags %v, want %v: the error queue until empty, then the normal queue", calls, want)
	}

	// No error queue: never asked for.
	calls = nil
	c = &sockConn{opened: time.Now().Add(-time.Second), buf: make([]byte, 1500), oob: make([]byte, 512),
		recv: scriptedRecv([]queued{{payload: quoted(8, 300, "")}}, []queued{{payload: echoReply, from: &unix.SockaddrInet4{}}}, &calls)}
	c.drain(-1)
	if len(c.pending) != 1 || c.pending[0].kind != evReply {
		t.Errorf("without the error queue: %+v, want the reply alone", c.pending)
	}
	for _, f := range calls {
		if f&unix.MSG_ERRQUEUE != 0 {
			t.Errorf("a socket without the error queue read it (flags %#x)", f)
		}
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestKernelStamp(t *testing.T) {
	at := time.Date(2026, 11, 28, 12, 0, 0, 123456789, time.UTC)
	old64 := make([]byte, 16)
	binary.NativeEndian.PutUint64(old64[0:8], uint64(at.Unix()))
	binary.NativeEndian.PutUint64(old64[8:16], uint64(at.Nanosecond()))
	old32 := make([]byte, 8)
	binary.NativeEndian.PutUint32(old32[0:4], uint32(at.Unix()))
	binary.NativeEndian.PutUint32(old32[4:8], uint32(at.Nanosecond()))
	recvErr := cmsg(unix.SOL_IP, unix.IP_RECVERR, extErr(unix.SO_EE_ORIGIN_ICMP, 11, 0, netip.MustParseAddr("192.0.2.1")))
	for _, c := range []struct {
		name string
		oob  []byte
		want time.Time
	}{
		{"SO_TIMESTAMPNS_NEW", stamp(at), at},
		{"SO_TIMESTAMPNS_OLD, 64-bit", cmsg(unix.SOL_SOCKET, unix.SO_TIMESTAMPNS_OLD, old64), at},
		{"SO_TIMESTAMPNS_OLD, 32-bit", cmsg(unix.SOL_SOCKET, unix.SO_TIMESTAMPNS_OLD, old32), at},
		{"after the error queue's message", append(append([]byte(nil), recvErr...), stamp(at)...), at},
		{"a NEW stamp cut short", cmsg(unix.SOL_SOCKET, unix.SO_TIMESTAMPNS_NEW, old32), time.Time{}},
		{"no stamp", recvErr, time.Time{}},
		{"no control messages", nil, time.Time{}},
		{"truncated", stamp(at)[:12], time.Time{}},
	} {
		if got := kernelStamp(c.oob); !got.Equal(c.want) {
			t.Errorf("%s: kernelStamp = %v, want %v", c.name, got, c.want)
		}
	}
}

// receivedAt moves the kernel's wall-clock stamp onto the monotonic clock
// the engines time by — by the datagram's wait in the socket — and keeps the
// read time where the stamp cannot be right.
func TestReceivedAt(t *testing.T) {
	read := time.Now()
	opened := read.Add(-time.Second)
	at := receivedAt(read, read.Round(0).Add(-5*time.Millisecond), opened)
	if d := read.Sub(at); d != 5*time.Millisecond {
		t.Errorf("a datagram stamped 5 ms before the read: received %v before it", d)
	}
	if at.Round(0) == at {
		t.Error("the receive time lost its monotonic reading")
	}
	for _, c := range []struct {
		name  string
		stamp time.Time
	}{
		{"no stamp", time.Time{}},
		{"stamped after the read (the wall clock stepped back)", read.Round(0).Add(time.Millisecond)},
		{"stamped before the socket existed (the wall clock stepped on)", read.Round(0).Add(-2 * time.Second)},
	} {
		if got := receivedAt(read, c.stamp, opened); got != read {
			t.Errorf("%s: %v, want the read time %v", c.name, got, read)
		}
	}
}
