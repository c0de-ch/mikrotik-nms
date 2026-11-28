//go:build linux

package icmpprobe

import (
	"errors"
	"net/netip"
	"os"
	"syscall"
	"testing"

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
