package hardening

import (
	"encoding/json"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func addrs(ss ...string) []netip.Addr {
	out := make([]netip.Addr, 0, len(ss))
	for _, s := range ss {
		out = append(out, netip.MustParseAddr(s))
	}
	return out
}

func accessPoint() Device {
	return Device{Identity: "wlan-ap02", Address: "192.0.2.34", ROSVersion: "7.16.2 (stable)", Username: "admin", APIPort: 8728}
}

func commands(steps []Step) []string {
	var out []string
	for _, s := range steps {
		out = append(out, s.Commands...)
	}
	return out
}

// A group names every policy RouterOS has, granted or denied — nms-poll may
// log in through the API and read, nms-probe may also test, and neither may
// ever change, reboot, or see a secret.
func TestPolicyNamesEveryPolicy(t *testing.T) {
	for account, granted := range map[string][]string{
		AccountPoll:  {"api", "read"},
		AccountProbe: {"api", "read", "test"},
		"someone":    nil,
	} {
		items := strings.Split(Policy(account), ",")
		if len(items) != len(policies) {
			t.Errorf("%s: %d policy items, want one for each of RouterOS's %d", account, len(items), len(policies))
		}
		var got []string
		named := map[string]bool{}
		for _, item := range items {
			name := strings.TrimPrefix(item, "!")
			if named[name] || !slices.Contains(policies, name) {
				t.Errorf("%s: policy item %q is named twice or is none of RouterOS's", account, item)
			}
			named[name] = true
			if name == item {
				got = append(got, name)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, granted) {
			t.Errorf("%s is granted %q, want %q", account, got, granted)
		}
	}
}

// The plan of an ordinary device, command for command: what an operator is
// asked to type is the part that must not change unnoticed.
func TestPlanCommands(t *testing.T) {
	plan := Build(accessPoint(), addrs("192.0.2.222"))
	if plan.State != StateTodo || len(plan.Blockers) != 0 || len(plan.Warnings) != 0 {
		t.Fatalf("plan = %s, blockers %q, warnings %q", plan.State, plan.Blockers, plan.Warnings)
	}
	if plan.Account != AccountPoll || plan.Login != (Login{Username: "nms-poll", Port: 8729, UseTLS: true}) ||
		!slices.Equal(plan.Sources, []string{"192.0.2.222"}) {
		t.Fatalf("account %q, login %+v, sources %q", plan.Account, plan.Login, plan.Sources)
	}
	wantPrepare := []string{
		"/system clock print",
		`/ip service print detail where name~"api"`,
		"/user active print",
		"/user group add name=nms-poll policy=read,api,!local,!telnet,!ssh,!ftp,!reboot,!write,!policy,!test,!winbox,!password,!web,!sniff,!sensitive,!romon,!rest-api",
		`/user add name=nms-poll group=nms-poll address=192.0.2.222/32 password=<PASSWORD> comment="MikroTik NMS"`,
		"/certificate print where name=nms-api",
		"/certificate add name=nms-api common-name=wlan-ap02 subject-alt-name=IP:192.0.2.34 key-size=prime256v1 days-valid=3650 key-usage=digital-signature,tls-server",
		"/certificate sign nms-api",
		"/ip service set api-ssl certificate=nms-api tls-version=only-1.2 address=192.0.2.222/32 max-sessions=10 disabled=no",
		"/ip firewall filter print where chain=input",
		`/ip firewall filter add chain=input protocol=tcp dst-port=8729 src-address=192.0.2.222 action=accept place-before=<N> comment="NMS API-SSL"`,
		":put [/certificate get [find name=nms-api] fingerprint]",
		"/user print detail where name=nms-poll",
		"/ip service print detail where name=api-ssl",
	}
	if got := commands(plan.Prepare); !slices.Equal(got, wantPrepare) {
		t.Errorf("prepare:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantPrepare, "\n"))
	}
	if got, want := commands(plan.Tighten), []string{"/ip service set api address=192.0.2.222/32"}; !slices.Equal(got, want) {
		t.Errorf("tighten = %q, want %q", got, want)
	}
	wantBack := []string{
		`/ip service set api address=""`,
		`/ip service set api-ssl certificate=none address=""`,
		"/user remove [find name=nms-poll]",
		"/user group remove [find name=nms-poll]",
		"/certificate remove [find name=nms-api]",
	}
	if got := commands(plan.Rollback); !slices.Equal(got, wantBack) {
		t.Errorf("rollback:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantBack, "\n"))
	}
	if !strings.Contains(plan.Rollback[0].Text, "(admin)") || !strings.Contains(plan.Rollback[0].Text, "port 8728, TLS off") {
		t.Errorf("the way back in the NMS does not name the old login: %q", plan.Rollback[0].Text)
	}
}

// RouterOS 7.24 renamed the services' allow-list to available-from; a plan
// uses the name the device's version prints.
func TestServiceAllowListFollowsTheVersion(t *testing.T) {
	for version, prop := range map[string]string{
		"7.16.2 (stable)": "address", "7.20.8 (long-term)": "address", "7.23.9": "address",
		"7.24beta1": "available-from", "7.24rc2": "available-from", "7.24": "available-from",
		"7.24.5 (stable)": "available-from", "7.25.2 (stable)": "available-from", "8.0": "available-from",
	} {
		dev := accessPoint()
		dev.ROSVersion = version
		plan := Build(dev, addrs("192.0.2.222"))
		for _, c := range append(append(commands(plan.Prepare), commands(plan.Tighten)...), commands(plan.Rollback)...) {
			if !strings.HasPrefix(c, "/ip service set ") {
				continue
			}
			other := map[string]string{"address": " available-from=", "available-from": " address="}[prop]
			if !strings.Contains(c, " "+prop+"=") || strings.Contains(c, other) {
				t.Errorf("RouterOS %s: %q, want the allow-list as %s", version, c, prop)
			}
		}
	}
}

// A device the NMS probes from gets the account with the test policy, and
// the plan says what it is for; one nothing is probed from stays read-only.
func TestProbeSourceGetsTheProbeAccount(t *testing.T) {
	dev := accessPoint()
	dev.Probes = []string{`speed test "fibre"`, `ping target "ISP path"`}
	plan := Build(dev, addrs("192.0.2.222"))
	if plan.Account != AccountProbe || plan.Login.Username != AccountProbe {
		t.Fatalf("account %q, login %+v", plan.Account, plan.Login)
	}
	all := strings.Join(commands(plan.Prepare), "\n")
	if !strings.Contains(all, "/user group add name=nms-probe policy=read,test,api,!local") ||
		!strings.Contains(all, "/user add name=nms-probe group=nms-probe ") || strings.Contains(all, "nms-poll") {
		t.Errorf("prepare:\n%s", all)
	}
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], `speed test "fibre", ping target "ISP path"`) ||
		!strings.Contains(plan.Warnings[0], "test policy") {
		t.Errorf("warnings = %q", plan.Warnings)
	}
	if strings.Contains(strings.Join(commands(Build(accessPoint(), addrs("192.0.2.222")).Prepare), "\n"), "nms-probe") {
		t.Error("a device nothing is probed from was given the probe account")
	}
}

func TestWarnings(t *testing.T) {
	dev := accessPoint()
	dev.WeakCPU = true
	plan := Build(dev, addrs("192.0.2.222", "192.0.2.223", "192.0.2.222"))
	if len(plan.Warnings) != 2 || !strings.Contains(plan.Warnings[0], "weak CPU") || !strings.Contains(plan.Warnings[1], "several source addresses") {
		t.Fatalf("warnings = %q", plan.Warnings)
	}
	if !slices.Equal(plan.Sources, []string{"192.0.2.222", "192.0.2.223"}) {
		t.Errorf("sources = %q, want each once", plan.Sources)
	}
	if all := strings.Join(commands(plan.Prepare), "\n"); !strings.Contains(all, " address=192.0.2.222/32,192.0.2.223/32 ") {
		t.Errorf("prepare:\n%s", all)
	}
}

// What stands in the way is said, and such a plan has nothing to type: no
// account restricted to an address the NMS does not come from, no property
// name guessed for an unknown version.
func TestBlockedPlansHaveNoSteps(t *testing.T) {
	for name, c := range map[string]struct {
		change  func(*Device)
		sources []netip.Addr
		want    string
	}{
		"no source":       {nil, nil, "is not known"},
		"loopback source": {nil, addrs("127.0.0.1"), "127.0.0.1 is no address"},
		"unspecified":     {nil, addrs("0.0.0.0"), "0.0.0.0 is no address"},
		"link-local":      {nil, addrs("fe80::1"), "fe80::1 is no address"},
		"one bad of two":  {nil, addrs("192.0.2.222", "127.0.0.1"), "127.0.0.1 is no address"},
		"unknown version": {func(d *Device) { d.ROSVersion = "" }, addrs("192.0.2.222"), "version is not known"},
		"RouterOS 6":      {func(d *Device) { d.ROSVersion = "6.49.10 (long-term)" }, addrs("192.0.2.222"), "written for RouterOS 7"},
		"no address":      {func(d *Device) { d.Address = " " }, addrs("192.0.2.222"), "has no address"},
	} {
		dev := accessPoint()
		if c.change != nil {
			c.change(&dev)
		}
		plan := Build(dev, c.sources)
		if plan.State != StateBlocked || len(plan.Blockers) != 1 || !strings.Contains(plan.Blockers[0], c.want) {
			t.Errorf("%s: state %s, blockers %q; want one naming %q", name, plan.State, plan.Blockers, c.want)
		}
		if n := len(plan.Prepare) + len(plan.Tighten) + len(plan.Rollback); n != 0 {
			t.Errorf("%s: a blocked plan has %d steps", name, n)
		}
	}
}

// A device already polled with its own account over pinned TLS is done; one
// with pinned TLS but the shared login only gets the account — its
// certificate and service are left as they are, the pin would no longer match.
func TestDevicesPartWayThere(t *testing.T) {
	done := accessPoint()
	done.Username, done.UseTLS, done.Pinned, done.APIPort = AccountPoll, true, true, 8729
	if plan := Build(done, nil); plan.State != StateDone || len(plan.Prepare) != 0 || len(plan.Blockers) != 0 {
		t.Errorf("a device on its own account over pinned TLS: %s with %d steps, blockers %q", plan.State, len(plan.Prepare), plan.Blockers)
	}
	// It became a probe source: the read-only account is no longer the one.
	done.Probes = []string{`speed test "fibre"`}
	if plan := Build(done, addrs("192.0.2.222")); plan.State != StateTodo || plan.Account != AccountProbe {
		t.Errorf("a probe source on nms-poll: %s, account %q", plan.State, plan.Account)
	}

	shared := accessPoint()
	shared.UseTLS, shared.Pinned, shared.APIPort = true, true, 8729
	plan := Build(shared, addrs("192.0.2.222"))
	all := strings.Join(append(commands(plan.Prepare), commands(plan.Rollback)...), "\n")
	if plan.State != StateTodo || strings.Contains(all, "/certificate") || strings.Contains(all, "api-ssl") ||
		!strings.Contains(all, "/user add name=nms-poll ") {
		t.Errorf("pinned TLS with the shared login: %s\n%s", plan.State, all)
	}
	if !strings.Contains(plan.Rollback[0].Text, "port 8729, TLS on") {
		t.Errorf("the way back: %q", plan.Rollback[0].Text)
	}
	// TLS without a pin is not TLS the NMS can use: the whole plan.
	unpinned := accessPoint()
	unpinned.UseTLS = true
	if all := strings.Join(commands(Build(unpinned, addrs("192.0.2.222")).Prepare), "\n"); !strings.Contains(all, "/certificate sign") {
		t.Errorf("TLS without a pin:\n%s", all)
	}
}

// Addresses and names as they come: IPv6 sources get their own firewall
// menu and a /128, a device reached by name a DNS alternative name, and an
// identity that would need quoting is not put into a command.
func TestAddressFamiliesAndNames(t *testing.T) {
	dev := accessPoint()
	dev.Identity, dev.Address = `core "A"; /system reset`, "sw1.example.net"
	plan := Build(dev, addrs("2001:db8::222", "::ffff:192.0.2.222"))
	all := strings.Join(commands(plan.Prepare), "\n")
	for _, want := range []string{
		" address=2001:db8::222/128,192.0.2.222/32 ",
		"common-name=sw1.example.net subject-alt-name=DNS:sw1.example.net ",
		"/ipv6 firewall filter print where chain=input",
		"/ipv6 firewall filter add chain=input protocol=tcp dst-port=8729 src-address=2001:db8::222 action=accept",
		"/ip firewall filter add chain=input protocol=tcp dst-port=8729 src-address=192.0.2.222 action=accept",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("prepare lacks %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "reset") || strings.Contains(all, `"A"`) {
		t.Errorf("the identity reached a command:\n%s", all)
	}
}

// Rules every plan keeps, whatever the device: a find names its one object,
// nothing but the two API services is set, the account is tied to an
// address, the password is the placeholder and appears once, and every list
// is a list in JSON.
func TestEveryPlanFollowsTheRules(t *testing.T) {
	devices := map[string]Device{"access point": accessPoint()}
	probe := accessPoint()
	probe.Probes = []string{`speed test "x"`}
	devices["probe source"] = probe
	newer := accessPoint()
	newer.ROSVersion, newer.WeakCPU = "7.25.2 (stable)", true
	devices["7.25 weak"] = newer
	shared := accessPoint()
	shared.UseTLS, shared.Pinned = true, true
	devices["pinned TLS"] = shared

	for name, dev := range devices {
		plan := Build(dev, addrs("192.0.2.222"))
		var passwords int
		for _, step := range slices.Concat(plan.Prepare, plan.Tighten, plan.Rollback) {
			if step.Title == "" || step.Text == "" || step.Commands == nil {
				t.Errorf("%s: step %q lacks a title, a text or its command list", name, step.Title)
			}
			for _, c := range step.Commands {
				passwords += strings.Count(c, PasswordPlaceholder)
				if strings.Contains(c, "[find") && !strings.Contains(c, "[find name=") {
					t.Errorf("%s: %q finds more than the one object it names", name, c)
				}
				if strings.HasPrefix(c, "/ip service set ") && !strings.HasPrefix(c, "/ip service set api ") && !strings.HasPrefix(c, "/ip service set api-ssl ") {
					t.Errorf("%s: %q sets a service that is not the API's", name, c)
				}
				if strings.HasPrefix(c, "/user add ") && !strings.Contains(c, " address=192.0.2.222/32 ") {
					t.Errorf("%s: %q adds an account that can log in from anywhere", name, c)
				}
				if strings.Contains(c, "password=") && !strings.Contains(c, "password="+PasswordPlaceholder) {
					t.Errorf("%s: %q carries a password", name, c)
				}
				printing := strings.Contains(c, " print") || strings.HasPrefix(c, ":put ")
				if step.ReadOnly && !printing {
					t.Errorf("%s: read-only step %q changes the device: %q", name, step.Title, c)
				}
			}
		}
		if passwords != 1 {
			t.Errorf("%s: the password stands in %d places, want 1", name, passwords)
		}
		raw, err := json.Marshal(plan)
		if err != nil || strings.Contains(string(raw), "null") {
			t.Errorf("%s: JSON %s (%v), want no null", name, raw, err)
		}
	}
}

// The login test asks five things at most — a device's burst — and what a
// read-only account must be refused is checked as a refusal.
func TestChecks(t *testing.T) {
	keys := func(cs []Check) []string {
		var out []string
		for _, c := range cs {
			out = append(out, c.Key)
		}
		return out
	}
	poll := Checks(AccountPoll, "ether1", "192.0.2.34")
	if got, want := keys(poll), []string{CheckRead, CheckLog, CheckSessions, CheckLive, CheckTest}; !slices.Equal(got, want) {
		t.Fatalf("checks = %q, want %q", got, want)
	}
	if len(poll) > 5 {
		t.Errorf("%d checks: more than fit the weakest class's burst with one command to spare", len(poll))
	}
	for _, c := range poll {
		if c.What == "" || c.Command == "" {
			t.Errorf("check %+v lacks its purpose or its command", c)
		}
	}
	live, test := poll[3], poll[4]
	if !slices.Equal(live.Args, []string{"=interface=ether1", "=once="}) || !slices.Equal(test.Args, []string{"=address=192.0.2.34", "=count=1"}) {
		t.Errorf("live %q, test %q", live.Args, test.Args)
	}
	// nms-poll must not be able to test; nms-probe must.
	if !test.MustBeDenied || !test.Passed(OutcomeDenied) || test.Passed(OutcomeOK) || test.Passed(OutcomeFailed) {
		t.Errorf("the read-only account's test check: %+v", test)
	}
	probe := Checks(AccountProbe, "ether1", "192.0.2.34")[4]
	if probe.MustBeDenied || !probe.Passed(OutcomeOK) || probe.Passed(OutcomeDenied) {
		t.Errorf("the probe account's test check: %+v", probe)
	}
	// The print every read stands on must be answered; a command the device
	// lacks is no failure elsewhere; a refusal or no answer always is.
	read, log := poll[0], poll[1]
	if !read.Passed(OutcomeOK) || read.Passed(OutcomeAbsent) || read.Passed(OutcomeDenied) {
		t.Errorf("the read check passes on the wrong outcomes")
	}
	if !log.Passed(OutcomeOK) || !log.Passed(OutcomeAbsent) || log.Passed(OutcomeDenied) || log.Passed(OutcomeFailed) {
		t.Errorf("the log check passes on the wrong outcomes")
	}
	// Without an interface or an address the checks that need them are left out.
	if got, want := keys(Checks(AccountPoll, "", "")), []string{CheckRead, CheckLog, CheckSessions}; !slices.Equal(got, want) {
		t.Errorf("checks without an interface and an address = %q, want %q", got, want)
	}
}
