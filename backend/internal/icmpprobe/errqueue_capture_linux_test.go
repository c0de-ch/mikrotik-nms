//go:build linux && (amd64 || arm64)

package icmpprobe

import (
	"encoding/hex"
	"net/netip"
	"testing"
	"time"
)

// What the kernel hands a ping socket with IP_RECVERR / IPV6_RECVERR for a
// TTL-1 probe (seq 0x1234, data "0123456789abcdef"): the MSG_ERRQUEUE
// payload and control bytes, captured on a 64-bit little-endian Linux 7.0
// host, the router's address rewritten to a documentation address.
func TestParseErrQueueKernelBytes(t *testing.T) {
	for _, c := range []struct {
		name, payload, oob string
		v6                 bool
		from               string
		icmpType           uint8
	}{
		{"IPv4 time exceeded", "0800df15d77e123430313233343536373839616263646566",
			"3000000000000000000000000b00000071000000020b0000000000000000000002000000c00002010000000000000000",
			false, "192.0.2.1", 11},
		{"IPv6 time exceeded", "8000b0ccc8ee123430313233343536373839616263646566",
			"3c000000000000002900000019000000710000000303000000000000000000000a0000000000000020010db80000000000000000000000010000000000000000",
			true, "2001:db8::1", 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			payload, err := hex.DecodeString(c.payload)
			if err != nil {
				t.Fatal(err)
			}
			oob, err := hex.DecodeString(c.oob)
			if err != nil {
				t.Fatal(err)
			}
			ev, ok := parseErrQueue(payload, oob, c.v6)
			if !ok {
				t.Fatal("the kernel's bytes did not parse")
			}
			if ev.kind != evTimeExceeded || ev.seq != 0x1234 || ev.from != netip.MustParseAddr(c.from) ||
				ev.icmpType != c.icmpType || ev.icmpCode != 0 || ev.status != "" || string(ev.payload) != "0123456789abcdef" {
				t.Errorf("event = %+v (payload %q), want a time exceeded from %s for seq 0x1234", ev, ev.payload, c.from)
			}
		})
	}
}

// The same with the socket's receive timestamps on (SO_TIMESTAMPNS_NEW):
// the kernel puts its SCM_TIMESTAMPNS message before the extended error.
// Captured in TestNetnsTraceroute's lab (documentation addresses
// throughout): the Time Exceeded of r1 for a TTL-1 probe and r2's refusal
// (a prohibit route) of a TTL-2 one, seq 0x1234, data "0123456789abcdef".
func TestParseErrQueueKernelBytesWithTimestamps(t *testing.T) {
	for _, c := range []struct {
		name, payload, oob string
		v6                 bool
		kind               eventKind
		from, status       string
		stamp              time.Time
	}{
		{"IPv4 time exceeded", "0800c9a5ecee123430313233343536373839616263646566",
			"20000000000000000100000040000000ea120b6b00000000a95ca627000000003000000000000000000000000b00000071000000020b0000000000000000000002000000c00002fe0000000000000000",
			false, evTimeExceeded, "192.0.2.254", "", time.Unix(1795887850, 665214121)},
		{"IPv6 time exceeded", "8000f5caecef123430313233343536373839616263646566",
			"20000000000000000100000040000000eb120b6b00000000b239b02c000000003c000000000000002900000019000000710000000303000000000000000000000a0000000000000020010db80001000000000000000000fe0000000000000000",
			true, evTimeExceeded, "2001:db8:1::fe", "", time.Unix(1795887851, 749746610)},
		{"IPv4 administratively prohibited", "0800c9a3ecf0123430313233343536373839616263646566",
			"20000000000000000100000040000000eb120b6b00000000e7d2092e000000003000000000000000000000000b0000007100000002030d00000000000000000002000000c63364fe0000000000000000",
			false, evUnreachable, "198.51.100.254", "administratively prohibited", time.Unix(1795887851, 772395751)},
		{"IPv6 administratively prohibited", "800075d7ecf1123430313233343536373839616263646566",
			"20000000000000000100000040000000eb120b6b000000000ae31331000000003c0000000000000029000000190000000d0000000301010000000000000000000a0000000000000020010db80002000000000000000000fe0000000000000000",
			true, evUnreachable, "2001:db8:2::fe", "administratively prohibited", time.Unix(1795887851, 823386890)},
	} {
		t.Run(c.name, func(t *testing.T) {
			payload, err := hex.DecodeString(c.payload)
			if err != nil {
				t.Fatal(err)
			}
			oob, err := hex.DecodeString(c.oob)
			if err != nil {
				t.Fatal(err)
			}
			ev, ok := parseErrQueue(payload, oob, c.v6)
			if !ok {
				t.Fatal("the kernel's bytes did not parse")
			}
			if ev.kind != c.kind || ev.seq != 0x1234 || ev.from != netip.MustParseAddr(c.from) || ev.status != c.status ||
				string(ev.payload) != "0123456789abcdef" {
				t.Errorf("event = %+v (payload %q), want kind %d from %s status %q for seq 0x1234", ev, ev.payload, c.kind, c.from, c.status)
			}
			if got := kernelStamp(oob); !got.Equal(c.stamp) {
				t.Errorf("kernelStamp = %v, want %v", got, c.stamp)
			}
		})
	}
}
