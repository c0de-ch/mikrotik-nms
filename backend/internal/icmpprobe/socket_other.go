//go:build !linux

package icmpprobe

import (
	"fmt"
	"net/netip"
	"runtime"
)

// openPingSocket: unprivileged ICMP ping sockets are a Linux feature here;
// elsewhere every host ping reports that it is not supported.
func openPingSocket(dst netip.Addr, _ bool) (conn, error) {
	return nil, &UnsupportedError{Family: familyOf(dst), Err: fmt.Errorf("host pings need Linux, this is %s", runtime.GOOS)}
}
