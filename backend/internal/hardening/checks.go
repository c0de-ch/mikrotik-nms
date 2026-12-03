package hardening

// Outcomes of a Check.
const (
	// OutcomeOK: the device answered.
	OutcomeOK = "ok"
	// OutcomeDenied: the device refused it for the account's permissions.
	OutcomeDenied = "denied"
	// OutcomeAbsent: the device has no such command (a package it lacks).
	OutcomeAbsent = "absent"
	// OutcomeFailed: no usable answer — a timeout, another trap.
	OutcomeFailed = "failed"
)

// Check keys.
const (
	CheckRead     = "read"
	CheckLog      = "log"
	CheckSessions = "sessions"
	CheckLive     = "live"
	CheckTest     = "test"
)

// Check is one thing the NMS asks of a device, in the cheapest form that
// shows whether an account may ask it.
type Check struct {
	Key string `json:"key"`
	// What says what the NMS uses it for.
	What    string   `json:"what"`
	Command string   `json:"command"`
	Args    []string `json:"-"`
	// MustBeDenied: the check passes when the device refuses it — the
	// read-only account must not be able to run tests.
	MustBeDenied bool `json:"must_be_denied,omitempty"`
}

// Checks are what a new login is tried on before a device is switched to
// it. RouterOS grants by policy, not by menu, so one print stands for all
// the prints; the rest are the commands that are no plain print. There are
// five at most — inside the six-command burst of the weakest class, so the
// test fits a device's budget in one go.
//
// iface is an interface of the device for the live-view check ("" leaves it
// out), self an address of the device to ping for the test-policy check.
func Checks(account, iface, self string) []Check {
	checks := []Check{
		{Key: CheckRead, What: "every scheduled read: counters, bridges, neighbors, inventory", Command: "/system/resource/print"},
		{Key: CheckLog, What: "the device's log: wifi and bridge events, logins", Command: "/log/print", Args: []string{"=count-only="}},
		{Key: CheckSessions, What: "the open sessions, by which a foreign API login is confirmed", Command: "/user/active/print",
			Args: []string{"=count-only="}},
	}
	if iface != "" {
		checks = append(checks, Check{Key: CheckLive, What: "the live view of a port", Command: "/interface/monitor-traffic",
			Args: []string{"=interface=" + iface, "=once="}})
	}
	if self != "" {
		ping := Check{Key: CheckTest, Command: "/ping", Args: []string{"=address=" + self, "=count=1"}}
		if account == AccountProbe {
			ping.What = "pings, traceroutes and speed tests from this device"
		} else {
			ping.What = "nothing — a read-only account must not be able to run tests"
			ping.MustBeDenied = true
		}
		checks = append(checks, ping)
	}
	return checks
}

// Passed reports whether outcome is what c asks for: an answer — or, for a
// command the device does not have, its absence — and for a check that must
// be denied, the refusal.
func (c Check) Passed(outcome string) bool {
	if c.MustBeDenied {
		return outcome == OutcomeDenied || outcome == OutcomeAbsent
	}
	if c.Key == CheckRead {
		return outcome == OutcomeOK
	}
	return outcome == OutcomeOK || outcome == OutcomeAbsent
}
