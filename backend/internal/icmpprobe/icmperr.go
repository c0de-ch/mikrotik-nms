package icmpprobe

import "fmt"

// classifyICMP sorts an ICMP error a probe drew by its type and code, and
// words it as a traceroute hop's status: "" for a Time Exceeded (the hop is
// a router on the way, as RouterOS shows it), else what stopped the probe.
// kind 0: an error that says nothing about the path (a redirect, a source
// quench) and is ignored.
func classifyICMP(v6 bool, typ, code uint8) (eventKind, string) {
	if v6 {
		switch typ {
		case 3: // Time Exceeded
			return evTimeExceeded, ""
		case 1: // Destination Unreachable
			return evUnreachable, unreachable6(code)
		case 2:
			return evOtherError, "packet too big"
		case 4:
			return evOtherError, "parameter problem"
		}
		return 0, ""
	}
	switch typ {
	case 11: // Time Exceeded
		return evTimeExceeded, ""
	case 3: // Destination Unreachable
		return evUnreachable, unreachable4(code)
	case 12:
		return evOtherError, "parameter problem"
	}
	return 0, ""
}

func unreachable4(code uint8) string {
	switch code {
	case 0:
		return "net unreachable"
	case 1:
		return "host unreachable"
	case 2:
		return "protocol unreachable"
	case 3:
		return "port unreachable"
	case 4:
		return "fragmentation needed"
	case 9:
		return "net prohibited"
	case 10:
		return "host prohibited"
	case 13:
		return "administratively prohibited"
	}
	return fmt.Sprintf("unreachable (type 3 code %d)", code)
}

func unreachable6(code uint8) string {
	switch code {
	case 0:
		return "no route"
	case 1:
		return "administratively prohibited"
	case 2:
		return "beyond scope"
	case 3:
		return "address unreachable"
	case 4:
		return "port unreachable"
	case 5:
		return "source address failed policy"
	case 6:
		return "reject route"
	}
	return fmt.Sprintf("unreachable (type 1 code %d)", code)
}
