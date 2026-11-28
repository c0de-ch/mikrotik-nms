package icmpprobe

import (
	"errors"
	"log"
	"net/netip"
	"time"
)

// Status is whether the host can ping.
type Status string

const (
	// StatusOK: ping sockets open (for one family at least; see State).
	StatusOK Status = "ok"
	// StatusNotPermitted: the kernel refuses this process ping sockets
	// (net.ipv4.ping_group_range, or a security profile).
	StatusNotPermitted Status = "not_permitted"
	// StatusUnsupported: no ping sockets here (not Linux, or no such family).
	StatusUnsupported Status = "unsupported"
	// StatusError: opening one failed for another reason (Detail says).
	StatusError Status = "error"
	// StatusOff: polling is off on this instance, nothing is pinged.
	StatusOff Status = "off"
)

// stateCheckAge is how long a family's state stands before State opens a
// socket of it again to see.
const stateCheckAge = time.Minute

// State is what GET /connectivity/prober shows.
type State struct {
	// Status is the host's: not_permitted when either family is, else ok
	// when either is — a kernel without IPv6 does not make the host unable
	// to ping — else the IPv4 family's.
	Status Status `json:"status"`
	IPv4   Status `json:"ipv4"`
	IPv6   Status `json:"ipv6"`
	// Detail says what is wrong and how to fix it; "" when all is well.
	Detail string `json:"detail"`
	// GID and Range: the process's group and net.ipv4.ping_group_range as
	// the kernel shows it, for the page.
	GID   int    `json:"gid"`
	Range string `json:"ping_group_range"`
	// Allowed is the probe allow-list in force (MIKROTIK_NMS_PROBE_CIDRS).
	Allowed []string `json:"probe_cidrs"`
	// CheckedAt is when the older of the two families was last seen.
	CheckedAt time.Time `json:"checked_at"`
}

// familyState is what the last socket open of a family said.
type familyState struct {
	status Status
	err    error
	at     time.Time
}

// statusOf sorts a socket open's outcome.
func statusOf(err error) Status {
	switch {
	case err == nil:
		return StatusOK
	case errors.Is(err, ErrNotPermitted):
		return StatusNotPermitted
	case errors.Is(err, ErrUnsupported):
		return StatusUnsupported
	}
	return StatusError
}

// noteOpen records what opening a socket for dst's family said. An error
// that says nothing about the host's permissions (it is neither "not
// permitted" nor "unsupported": too many open files, say) is left to the
// self-check. A change is logged once.
func (p *Prober) noteOpen(dst netip.Addr, err error) {
	status := statusOf(err)
	if status == StatusError {
		return
	}
	p.setFamily(dst.Is6(), status, err)
}

func (p *Prober) setFamily(v6 bool, status Status, err error) {
	p.mu.Lock()
	f := &p.v4
	if v6 {
		f = &p.v6
	}
	prev := f.status
	f.status, f.err, f.at = status, err, time.Now()
	p.mu.Unlock()
	if status == prev || (prev == "" && status == StatusOK) {
		return
	}
	family := "IPv4"
	if v6 {
		family = "IPv6"
	}
	if status == StatusOK {
		log.Printf("host pings: %s ping sockets work again", family)
		return
	}
	log.Printf("host pings (%s): %v", family, err)
}

// selfCheck opens and closes one ping socket of each family whose state is
// older than stateCheckAge. Nothing is sent.
func (p *Prober) selfCheck() {
	for _, dst := range []netip.Addr{netip.AddrFrom4([4]byte{127, 0, 0, 1}), netip.IPv6Loopback()} {
		p.mu.Lock()
		f := p.v4
		if dst.Is6() {
			f = p.v6
		}
		p.mu.Unlock()
		if !f.at.IsZero() && time.Since(f.at) < stateCheckAge {
			continue
		}
		c, err := p.open(dst, false)
		if err == nil {
			c.Close()
		}
		p.setFamily(dst.Is6(), statusOf(err), err)
	}
}

// State reports whether this host can ping now: off while polling is off
// (no socket is opened then), else what the last socket of each family
// said — checked again, by opening and closing one, when that is older than
// a minute.
func (p *Prober) State() State {
	prefixes, _ := allowed()
	gid, _ := processGroups()
	st := State{GID: gid, Range: readPingGroupRange(), Allowed: prefixStrings(prefixes)}
	if err := Enabled(); err != nil {
		st.Status, st.IPv4, st.IPv6, st.Detail = StatusOff, StatusOff, StatusOff, err.Error()
		return st
	}
	p.selfCheck()
	p.mu.Lock()
	v4, v6 := p.v4, p.v6
	p.mu.Unlock()
	st.IPv4, st.IPv6 = v4.status, v6.status
	st.CheckedAt = v4.at
	if v6.at.Before(st.CheckedAt) {
		st.CheckedAt = v6.at
	}
	st.Status, st.Detail = overall(v4, v6)
	return st
}

// overall is the host's status from its two families', and the detail to
// show with it.
func overall(v4, v6 familyState) (Status, string) {
	text := func(f familyState) string {
		if f.err == nil {
			return ""
		}
		return f.err.Error()
	}
	switch {
	case v4.status == StatusNotPermitted:
		return StatusNotPermitted, text(v4)
	case v6.status == StatusNotPermitted:
		return StatusNotPermitted, text(v6)
	case v4.status == StatusOK && v6.status == StatusOK:
		return StatusOK, ""
	case v4.status == StatusOK:
		return StatusOK, "IPv6 targets cannot be pinged from this host: " + text(v6)
	case v6.status == StatusOK:
		return StatusOK, "IPv4 targets cannot be pinged from this host: " + text(v4)
	case v4.status == StatusError:
		return StatusError, text(v4)
	case v6.status == StatusError:
		return StatusError, text(v6)
	}
	return StatusUnsupported, text(v4)
}
