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

// stamp is the SCM_TIMESTAMPNS control message of a datagram the kernel
// took in at, as SO_TIMESTAMPNS_NEW lays it out.
func stamp(at time.Time) []byte {
	d := make([]byte, 16)
	binary.NativeEndian.PutUint64(d[0:8], uint64(at.Unix()))
	binary.NativeEndian.PutUint64(d[8:16], uint64(at.Nanosecond()))
	return cmsg(unix.SOL_SOCKET, unix.SO_TIMESTAMPNS_NEW, d)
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
