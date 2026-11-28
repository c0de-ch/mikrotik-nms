// Package icmpprobe is the NMS host's own ICMP prober: the pings and
// traceroutes of the connectivity page's plain internet targets and client
// watches, sent from this host instead of from a RouterOS device's CPU.
//
// It uses unprivileged ICMP "ping" sockets — Linux SOCK_DGRAM sockets of
// IPPROTO_ICMP / IPPROTO_ICMPV6 (golang.org/x/net/icmp) — never a raw socket,
// and needs no CAP_NET_RAW. The kernel lets a process open them when one of
// its groups is in net.ipv4.ping_group_range (one range for both families;
// the default "1 0" allows nobody). When it may not, a probe fails with a
// *NotPermittedError that names the fix; nothing falls back to a device.
//
// A burst is what routeros.RunPing asks a device for: count echo requests
// 200 ms apart, each answered within a second, reported as a
// pingstats.Result. A traceroute sends one echo request per TTL on a socket
// with IP_RECVERR / IPV6_RECVERR and reads each router's Time Exceeded from
// the socket's error queue (MSG_ERRQUEUE, SO_EE_OFFENDER). Replies and
// errors are timed by the kernel's receive timestamps (SO_TIMESTAMPNS), as
// a device times its own pings: a busy NMS that reads its socket late adds
// nothing to an RTT.
//
// The fence is its own (SetPolicy), not the device fence: with polling off
// nothing is sent and no name is resolved; a target must resolve into
// MIKROTIK_NMS_PROBE_CIDRS. Without a policy only loopback can be reached,
// so a test can never ping the network by accident.
//
// The package moves to the edge binary in M2: it imports neither
// internal/routeros nor the database — only the standard library,
// golang.org/x/net/{icmp,ipv4,ipv6}, golang.org/x/sys/unix and
// internal/pingstats (internal/fences holds it to that).
package icmpprobe
