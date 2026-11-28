//go:build linux && (amd64 || arm64)

package icmpprobe

import (
	"encoding/hex"
	"net/netip"
	"testing"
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
