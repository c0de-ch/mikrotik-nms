package poller

import (
	"log"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// Finding kinds the login watch reports (device_findings).
const (
	FindingParallelAPIPoller = "parallel_api_poller" // an API login from an address that is not ours
	FindingLoginFailure      = "login_failure"
)

const (
	// loginSelfSettingTTL bounds how often the nms_source_addresses setting
	// is re-read (Process runs once per device per cycle).
	loginSelfSettingTTL = time.Minute
	// loginOutboundTTL bounds how often the outbound address towards a device
	// is re-derived from the routing table.
	loginOutboundTTL = 10 * time.Minute
	// loginConfirmEvery bounds the /user/active reads per (device, user,
	// address): a poller that logs in every 30 s is confirmed once an hour,
	// not every cycle.
	loginConfirmEvery = time.Hour
)

// LoginWatch turns the account lines of a device's log into findings. Its
// purpose is one question — is something other than this NMS polling the
// device over the API? — answered from the lines the shared log read already
// delivers, plus at most one /user/active print per device per cycle to
// confirm that an unexpected session is still there.
//
// "Ours" is the union of the nms_source_addresses setting (for deployments
// behind NAT or with several addresses) and the address this host would use
// to reach the device, learned from the routing table without any traffic.
//
// It is part of the network-health collect half: the setting comes from its
// ConfigSource, the /user/active read goes through the device link the log
// read was made on, and its findings are returned to be reported with the
// log read's events (KindDeviceFindingSeen). The outbound address is the
// wiring's to find (routeros.OutboundAddress in the monolith).
type LoginWatch struct {
	config edgeproto.ConfigSource

	mu        sync.Mutex
	selfSet   map[netip.Addr]bool // from the setting
	selfAt    time.Time
	outbound  map[string]outboundAddr      // device address → learned source address
	confirmed map[string]loginConfirmation // device|user|address → last /user/active confirmation

	// outboundFn is the address this host would use towards a device (nil:
	// none is known).
	outboundFn outboundFunc
}

// outboundFunc returns the source address this host would use to reach
// host:port, ok false when it cannot tell (routeros.OutboundAddress in the
// monolith: a UDP "connect" that sends nothing, through the dial policy).
type outboundFunc func(host string, port int) (netip.Addr, bool)

// loginConfirmation is what the last /user/active read said about a foreign
// API login: when it was read, and the severity it gave the finding.
type loginConfirmation struct {
	at       time.Time
	severity string
}

type outboundAddr struct {
	addr netip.Addr
	ok   bool
	at   time.Time
}

// NewLoginWatch returns a watch reading the nms_source_addresses setting from
// config (nil: none) and the outbound address towards a device from outbound
// (nil: none is known).
func NewLoginWatch(config edgeproto.ConfigSource, outbound func(host string, port int) (netip.Addr, bool)) *LoginWatch {
	return &LoginWatch{
		config:     config,
		selfSet:    make(map[netip.Addr]bool),
		outbound:   make(map[string]outboundAddr),
		confirmed:  make(map[string]loginConfirmation),
		outboundFn: outbound,
	}
}

// Process turns the account lines among entries (one device's new log
// lines, from the shared LogReader — which never hands out the buffer it
// found on its first read, so a backend restart does not report every login
// of the past weeks as happening now, while the lines a device logs right
// after a reboot are news like any) into findings to report, in the order
// they were seen. restore puts the confirmations this call made back as they
// were: the caller's Emit of the findings failed, and the next login is to be
// confirmed again rather than keep a severity that was never stored.
func (w *LoginWatch) Process(dev edgeproto.DeviceSpec, run routeros.Runner, entries []routeros.LogEntry, now time.Time) (findings []edgeproto.Observation, restore func()) {
	restore = func() {}
	if len(entries) == 0 {
		return nil, restore
	}
	events := routeros.LoginEventsFrom(entries)
	if len(events) == 0 {
		return nil, restore
	}
	record := func(kind, severity, detail string) {
		findings = append(findings, edgeproto.Observation{
			Kind: edgeproto.KindDeviceFindingSeen, Subject: dev.ID, ObservedAt: now,
			Body: edgeproto.DeviceFindingSeen{Kind: kind, Severity: severity, Detail: detail},
		})
	}

	// Candidates: API logins from addresses that are not ours.
	type candidate struct {
		user, address, via string
	}
	seen := make(map[candidate]bool)
	var candidates []candidate
	for i := range events {
		ev := &events[i]
		switch ev.Action {
		case "failure":
			record(FindingLoginFailure, "info", loginDetail(ev.User, ev.Address, ev.Via))
		case "login":
			if !ev.IsAPI() || ev.Address == "" || w.isSelf(dev.Address, dev.APIPort, ev.Address, now) {
				continue
			}
			c := candidate{ev.User, ev.Address, ev.Via}
			if !seen[c] {
				seen[c] = true
				candidates = append(candidates, c)
			}
		}
	}
	if len(candidates) == 0 {
		return findings, restore
	}
	restore = w.saveConfirmations(dev.ID)

	// Confirm with one /user/active read per device per cycle, and only when
	// some candidate was not confirmed within the hour; the finding is a
	// warning while the session is still open, info when it is not. Between
	// two confirmations a login keeps the severity the last one gave it — a
	// poller confirmed as live must not drop back to info at its next login
	// (the alert on the finding would resolve and fire again every hour).
	var active []routeros.ActiveUser
	confirmed := false
	for _, c := range candidates {
		key := dev.ID + "|" + c.user + "|" + c.address
		w.mu.Lock()
		last, ok := w.confirmed[key]
		w.mu.Unlock()
		severity := "info"
		if ok {
			severity = last.severity
		}
		if !ok || now.Sub(last.at) >= loginConfirmEvery {
			if !confirmed {
				confirmed = true
				if users, err := routeros.GetActiveUsers(run); err == nil {
					active = users
				}
			}
			severity = "info"
			if hasActiveAPISession(active, c.user, c.address) {
				severity = "warn"
			}
			w.mu.Lock()
			w.confirmed[key] = loginConfirmation{at: now, severity: severity}
			w.mu.Unlock()
			log.Printf("login watch: %s: API login by %q from %s via %s (%s)", dev.Name, c.user, c.address, c.via, severity)
		}
		record(FindingParallelAPIPoller, severity, loginDetail(c.user, c.address, c.via))
	}
	return findings, restore
}

// saveConfirmations copies deviceID's confirmations and returns what puts
// the copy back.
func (w *LoginWatch) saveConfirmations(deviceID string) (restore func()) {
	prefix := deviceID + "|"
	w.mu.Lock()
	saved := make(map[string]loginConfirmation)
	for k, v := range w.confirmed {
		if strings.HasPrefix(k, prefix) {
			saved[k] = v
		}
	}
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		for k := range w.confirmed {
			if strings.HasPrefix(k, prefix) {
				delete(w.confirmed, k)
			}
		}
		for k, v := range saved {
			w.confirmed[k] = v
		}
	}
}

func loginDetail(user, address, via string) string {
	if address == "" {
		return "user " + user + " via " + via
	}
	return "user " + user + " from " + address + " via " + via
}

// hasActiveAPISession reports whether /user/active still lists an API
// session for the user from that address.
func hasActiveAPISession(active []routeros.ActiveUser, user, address string) bool {
	want, err := netip.ParseAddr(address)
	if err != nil {
		return false
	}
	want = want.Unmap()
	for _, a := range active {
		if a.Name != user || (a.Via != "api" && a.Via != "api-ssl") {
			continue
		}
		if got, err := netip.ParseAddr(a.Address); err == nil && got.Unmap() == want {
			return true
		}
	}
	return false
}

// isSelf reports whether address is one the NMS's own sessions to the device
// at devAddress:devPort come from.
func (w *LoginWatch) isSelf(devAddress string, devPort int, address string, now time.Time) bool {
	addr, err := netip.ParseAddr(address)
	if err != nil {
		return false
	}
	addr = addr.Unmap()

	w.mu.Lock()
	defer w.mu.Unlock()
	set, ob := w.selfLocked(devAddress, devPort, now)
	return set[addr] || (ob.ok && ob.addr == addr)
}

// selfLocked returns the addresses the NMS's sessions to dev come from: the
// nms_source_addresses setting and the outbound address towards the device
// at devAddress:devPort, both cached. w.mu held.
func (w *LoginWatch) selfLocked(devAddress string, devPort int, now time.Time) (map[netip.Addr]bool, outboundAddr) {
	if now.Sub(w.selfAt) >= loginSelfSettingTTL || now.Before(w.selfAt) {
		w.selfSet = parseSelfAddresses(w.settingValue())
		w.selfAt = now
	}
	ob, ok := w.outbound[devAddress]
	if !ok || now.Sub(ob.at) >= loginOutboundTTL || now.Before(ob.at) {
		ob = outboundAddr{at: now}
		if w.outboundFn != nil {
			ob.addr, ob.ok = w.outboundFn(devAddress, devPort)
		}
		w.outbound[devAddress] = ob
	}
	return w.selfSet, ob
}

// SelfAddresses lists the addresses the NMS's own sessions to the device at
// devAddress:devPort come from — the outbound address towards the device
// first, then the configured ones. Empty when neither is known: a session
// cannot be told apart then.
func (w *LoginWatch) SelfAddresses(devAddress string, devPort int, now time.Time) []netip.Addr {
	w.mu.Lock()
	defer w.mu.Unlock()
	set, ob := w.selfLocked(devAddress, devPort, now)
	var out []netip.Addr
	if ob.ok {
		out = append(out, ob.addr)
	}
	rest := make([]netip.Addr, 0, len(set))
	for a := range set {
		if !ob.ok || a != ob.addr {
			rest = append(rest, a)
		}
	}
	slices.SortFunc(rest, func(a, b netip.Addr) int { return a.Compare(b) })
	return append(out, rest...)
}

func (w *LoginWatch) settingValue() string {
	if w.config == nil {
		return ""
	}
	return w.config.Setting("nms_source_addresses")
}

// parseSelfAddresses parses the CSV setting; junk entries are skipped.
func parseSelfAddresses(csv string) map[netip.Addr]bool {
	out := make(map[netip.Addr]bool)
	for _, a := range ConfiguredSourceAddresses(csv) {
		out[a] = true
	}
	return out
}

// ConfiguredSourceAddresses are the addresses of the nms_source_addresses
// setting's value — the addresses devices see this NMS under, for a
// deployment where that is not the outbound address (NAT, several
// addresses) — in the order given, each once; junk entries are skipped.
func ConfiguredSourceAddresses(csv string) []netip.Addr {
	var out []netip.Addr
	for _, s := range strings.Split(csv, ",") {
		if a, err := netip.ParseAddr(strings.TrimSpace(s)); err == nil && !slices.Contains(out, a.Unmap()) {
			out = append(out, a.Unmap())
		}
	}
	return out
}
