// Package hardening builds the plan that moves a device off the shared admin
// login over the plain API: its own read-only account, API-SSL with a
// certificate the NMS pins, and both admitted from the NMS's address only
// (design 10.3, 10.4, 12.2).
//
// It is pure — no database, no device. Nothing here is applied by the NMS:
// a plan is text for the operator's terminal, run in Safe Mode, and the
// switch to the new login is the operator's click afterwards.
package hardening

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/mikrotik-nms/backend/internal/rosversion"
)

const (
	// AccountPoll is the account of a device nothing is probed from: it may
	// log in through the API and read.
	AccountPoll = "nms-poll"
	// AccountProbe is the account of a probe source — a device that runs
	// speed tests or pings for the NMS: AccountPoll's rights plus test.
	AccountProbe = "nms-probe"
	// Certificate is the name of the certificate API-SSL is given.
	Certificate = "nms-api"
	// PortAPISSL is the API-SSL port.
	PortAPISSL = 8729
	// PasswordPlaceholder stands for the account's password in the commands.
	// The browser generates the password and puts it in its place; the
	// server builds the plan without ever having it.
	PasswordPlaceholder = "<PASSWORD>"
	// RulePlaceholder stands for the number of the input chain's first drop
	// rule, which only the operator can read off the device.
	RulePlaceholder = "<N>"
)

// Plan states.
const (
	// StateTodo: the plan is to be carried out.
	StateTodo = "todo"
	// StateDone: the device is already polled with its own account over
	// API-SSL with a pinned certificate.
	StateDone = "done"
	// StateBlocked: something is missing (Plan.Blockers); the plan has no
	// steps.
	StateBlocked = "blocked"
)

// policies are the policies a RouterOS 7 user group can hold, in the order
// the manual lists them. A group's policy names every one of them, granted
// or denied: what a group leaves out is not for a plan to guess.
var policies = []string{"local", "telnet", "ssh", "ftp", "reboot", "read", "write", "policy", "test",
	"winbox", "password", "web", "sniff", "sensitive", "api", "romon", "rest-api"}

// Policy is the policy list of account's group: the granted ones first, then
// every other one denied. An unknown account gets nothing.
func Policy(account string) string {
	granted := map[string]bool{}
	switch account {
	case AccountPoll:
		granted["api"], granted["read"] = true, true
	case AccountProbe:
		granted["api"], granted["read"], granted["test"] = true, true, true
	}
	var yes, no []string
	for _, p := range policies {
		if granted[p] {
			yes = append(yes, p)
		} else {
			no = append(no, "!"+p)
		}
	}
	return strings.Join(append(yes, no...), ",")
}

// Device is what a plan needs to know of the device.
type Device struct {
	// Identity names the device to the operator and, where it is a plain
	// name, in the certificate.
	Identity string
	// Address is where the NMS reaches the device: the certificate's
	// subject alternative name.
	Address string
	// ROSVersion is the stored RouterOS version ("7.16.2 (stable)").
	ROSVersion string
	// Username, APIPort, UseTLS and Pinned are how the NMS logs in today.
	Username string
	APIPort  int
	UseTLS   bool
	Pinned   bool
	// Probes name what runs from this device and needs the test policy —
	// its speed tests, its device-sourced ping targets. Any makes it a probe
	// source.
	Probes []string
	// WeakCPU: the device is budgeted as class C1.
	WeakCPU bool
}

// Step is one step of a plan.
type Step struct {
	Title string `json:"title"`
	Text  string `json:"text"`
	// Commands are RouterOS commands for the device's terminal; never nil.
	Commands []string `json:"commands"`
	// ReadOnly: the commands only print.
	ReadOnly bool `json:"read_only,omitempty"`
	// Optional: only where the step's text says it applies.
	Optional bool `json:"optional,omitempty"`
}

// Login is how the NMS is to log in once the plan is carried out.
type Login struct {
	Username string `json:"username"`
	Port     int    `json:"port"`
	UseTLS   bool   `json:"use_tls"`
}

// Plan is the hardening plan of one device.
type Plan struct {
	State    string   `json:"state"`
	Blockers []string `json:"blockers"`
	Warnings []string `json:"warnings"`
	// Account is the account the device gets, Policy its group's policies.
	Account string `json:"account"`
	Policy  string `json:"policy"`
	// Sources are the addresses the account and API-SSL admit: the NMS's.
	Sources []string `json:"sources"`
	// PasswordPlaceholder is what stands for the password in the commands.
	PasswordPlaceholder string `json:"password_placeholder"`
	// Prepare is done on the device first: it only adds. Login is what the
	// device is then switched to in the NMS, Tighten what follows once it
	// has run on the new login, Rollback the way back.
	Prepare  []Step `json:"prepare"`
	Login    Login  `json:"login"`
	Tighten  []Step `json:"tighten"`
	Rollback []Step `json:"rollback"`
}

// availableFromSince is the RouterOS version that renamed the /ip service
// allow-list from address to available-from (7.24beta1).
var availableFromSince = rosversion.Version{Nums: []int{7, 24}, Pre: 0, PreN: 1}

// serviceAllowProperty is the name of /ip service's allow-list property on v.
func serviceAllowProperty(v rosversion.Version) string {
	if v.Compare(availableFromSince) >= 0 {
		return "available-from"
	}
	return "address"
}

// plainName reports a string that needs no quoting in a RouterOS command.
func plainName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// hostPrefixes are addrs as host prefixes ("192.0.2.9/32"), comma-separated.
func hostPrefixes(addrs []netip.Addr) string {
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, netip.PrefixFrom(a, a.BitLen()).String())
	}
	return strings.Join(out, ",")
}

// usable reports an address a device can be told to admit: not the
// unspecified, a loopback, a link-local or a multicast address.
func usable(a netip.Addr) bool {
	return a.IsValid() && !a.IsUnspecified() && !a.IsLoopback() && !a.IsLinkLocalUnicast() && !a.IsMulticast()
}

// Build is the plan for dev, with sources the addresses dev sees the NMS
// from. It never fails: what stands in the way is the plan's Blockers.
func Build(dev Device, sources []netip.Addr) Plan {
	account := AccountPoll
	if len(dev.Probes) > 0 {
		account = AccountProbe
	}
	plan := Plan{State: StateTodo, Blockers: []string{}, Warnings: []string{}, Account: account, Policy: Policy(account),
		Sources: []string{}, PasswordPlaceholder: PasswordPlaceholder,
		Prepare: []Step{}, Tighten: []Step{}, Rollback: []Step{},
		Login: Login{Username: account, Port: PortAPISSL, UseTLS: true}}

	// Already there: nothing to carry out, and nothing that could block it.
	tlsDone := dev.UseTLS && dev.Pinned
	if tlsDone && dev.Username == account {
		plan.State = StateDone
		return plan
	}

	seen := map[netip.Addr]bool{}
	var admitted []netip.Addr
	for _, a := range sources {
		a = a.Unmap()
		if seen[a] {
			continue
		}
		seen[a] = true
		if !usable(a) {
			plan.Blockers = append(plan.Blockers, fmt.Sprintf("%s is no address a device can be told to admit the NMS from. "+
				"Set the nms_source_addresses setting to the address the devices see this NMS under.", a))
			continue
		}
		admitted = append(admitted, a)
		plan.Sources = append(plan.Sources, a.String())
	}
	if len(sources) == 0 {
		plan.Blockers = append(plan.Blockers, "The address this device sees the NMS under is not known: polling is off on "+
			"this instance, or the device lies outside the allowed subnets. Set the nms_source_addresses setting.")
	}
	version, ok := rosversion.ParseVersion(dev.ROSVersion)
	switch {
	case !ok:
		plan.Blockers = append(plan.Blockers, "The device's RouterOS version is not known yet: the property names in the "+
			"commands depend on it. Wait for the device's first inventory read.")
	case len(version.Nums) == 0 || version.Nums[0] < 7:
		plan.Blockers = append(plan.Blockers, "The plan is written for RouterOS 7; this device runs "+strings.TrimSpace(dev.ROSVersion)+".")
	}
	if strings.TrimSpace(dev.Address) == "" {
		plan.Blockers = append(plan.Blockers, "The device has no address.")
	}
	if len(plan.Blockers) > 0 {
		plan.State = StateBlocked
		return plan
	}

	if len(dev.Probes) > 0 {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("The NMS runs %s from this device, which needs the test policy: "+
			"its account is %s, not the read-only %s. With test an account can ping, trace, fetch and run bandwidth tests "+
			"from the device. Move them to another device first if this one is to be read-only.",
			strings.Join(dev.Probes, ", "), AccountProbe, AccountPoll))
	}
	if dev.WeakCPU {
		plan.Warnings = append(plan.Warnings, "This device has a weak CPU (class C1). A TLS handshake costs it more than a "+
			"plain login, and how much has not been measured on such a device yet. Do the stronger devices first, and "+
			"watch this one's CPU on its Load tab after the switch.")
	}
	if len(admitted) > 1 {
		plan.Warnings = append(plan.Warnings, "The NMS has several source addresses. RouterOS documents one address or "+
			"prefix for a user's allowed address: check in the last step that the device accepted the list.")
	}

	name := dev.Identity
	if strings.TrimSpace(name) == "" {
		name = dev.Address
	}
	allow := hostPrefixes(admitted)
	prop := serviceAllowProperty(version)
	userFind := "[find name=" + account + "]"
	certFind := "[find name=" + Certificate + "]"

	plan.Prepare = append(plan.Prepare, Step{
		Title: "Open a terminal in Safe Mode",
		Text: "Open a terminal on " + name + " (WinBox → New Terminal, or SSH) with your own admin account and press Ctrl+X: " +
			"the prompt shows <SAFE>. Should a change cut your session off, the device takes back everything done since. " +
			"The prints show the clock (a certificate signed with a wrong date is refused), the API services as they are " +
			"now — keep that output, the way back needs it — and who is logged in.",
		Commands: []string{"/system clock print", `/ip service print detail where name~"api"`, "/user active print"},
		ReadOnly: true,
	})

	rights := "read"
	if account == AccountProbe {
		rights = "read and run tests"
	}
	plan.Prepare = append(plan.Prepare, Step{
		Title: "Create the NMS's own account",
		Text: "A group that may only log in through the API and " + rights + ", and a user in it that can log in from " +
			"the NMS's address only. Never one of the built-in groups: the built-in read group may reboot the device and " +
			"see its secrets. The password is made in your browser; the NMS stores it only when you switch the device over.",
		Commands: []string{
			"/user group add name=" + account + " policy=" + plan.Policy,
			"/user add name=" + account + " group=" + account + " address=" + allow + " password=" + PasswordPlaceholder +
				` comment="MikroTik NMS"`,
		},
	})

	if !tlsDone {
		commonName := dev.Identity
		if !plainName(commonName) {
			commonName = dev.Address
		}
		san := "DNS:" + dev.Address
		if a, err := netip.ParseAddr(dev.Address); err == nil {
			san = "IP:" + a.Unmap().String()
		}
		plan.Prepare = append(plan.Prepare, Step{
			Title: "Create the certificate",
			Text: "A P-256 key is signed in a moment and keeps the TLS handshake cheap on a small CPU — never an RSA-4096 " +
				"key there. The certificate is signed by the device itself: the NMS does not trust it by its name, only by " +
				"its fingerprint. The print should list no " + Certificate + " yet.",
			Commands: []string{
				"/certificate print where name=" + Certificate,
				"/certificate add name=" + Certificate + " common-name=" + commonName + " subject-alt-name=" + san +
					" key-size=prime256v1 days-valid=3650 key-usage=digital-signature,tls-server",
				"/certificate sign " + Certificate,
			},
		})
		plan.Prepare = append(plan.Prepare, Step{
			Title: "Turn API-SSL on, for the NMS only",
			Text: "API-SSL answers with the new certificate, TLS 1.2 only, and only to the NMS's address. On RouterOS " +
				strings.TrimSpace(dev.ROSVersion) + " the list of admitted addresses is the property " + prop + ".",
			Commands: []string{
				"/ip service set api-ssl certificate=" + Certificate + " tls-version=only-1.2 " + prop + "=" + allow +
					" max-sessions=10 disabled=no",
			},
		})
		firewall := Step{
			Title: "Only if the device filters its own input: let the NMS reach port 8729",
			Text: "The print shows the input chain. If it drops what it does not accept and no rule above the drop accepts " +
				"tcp/8729 from the NMS, add the rule before the first drop rule: put that rule's number in place of " +
				RulePlaceholder + ". A device without input rules needs nothing here.",
			Commands: []string{},
			Optional: true,
		}
		for _, family := range []struct {
			menu string
			is4  bool
		}{{"/ip firewall filter", true}, {"/ipv6 firewall filter", false}} {
			var rules []string
			for _, a := range admitted {
				if a.Is4() == family.is4 {
					rules = append(rules, family.menu+" add chain=input protocol=tcp dst-port=8729 src-address="+a.String()+
						" action=accept place-before="+RulePlaceholder+` comment="NMS API-SSL"`)
				}
			}
			if len(rules) > 0 {
				firewall.Commands = append(firewall.Commands, family.menu+" print where chain=input")
				firewall.Commands = append(firewall.Commands, rules...)
			}
		}
		plan.Prepare = append(plan.Prepare, firewall)
		plan.Prepare = append(plan.Prepare, Step{
			Title: "Read the certificate's fingerprint",
			Text: "64 hex characters. Copy them into the NMS: it will accept this certificate on this device and no other, " +
				"and send the password only after it has seen it.",
			Commands: []string{":put [/certificate get " + certFind + " fingerprint]"},
			ReadOnly: true,
		})
	}

	check := Step{
		Title:    "Check, then leave Safe Mode",
		Text:     "The user shows its group and the allowed address",
		Commands: []string{"/user print detail where name=" + account},
		ReadOnly: true,
	}
	if !tlsDone {
		check.Text += ", the service its certificate and the admitted address"
		check.Commands = append(check.Commands, "/ip service print detail where name=api-ssl")
	}
	check.Text += ". Then press Ctrl+X again: only now does the device keep the changes."
	plan.Prepare = append(plan.Prepare, check)

	plan.Tighten = append(plan.Tighten, Step{
		Title: "Close the plain API to everyone but the NMS",
		Text: "Once the device has run on the new login for half an hour without a gap. The plain API stays on, so that " +
			"going back needs nothing on the device; it only stops answering other addresses. In Safe Mode, as before.",
		Commands: []string{"/ip service set api " + prop + "=" + allow},
	})

	back := "the user name and password it had (" + dev.Username + ")"
	if strings.TrimSpace(dev.Username) == "" {
		back = "the user name and password it had"
	}
	how := fmt.Sprintf("port %d, TLS off", dev.APIPort)
	if dev.UseTLS {
		how = fmt.Sprintf("port %d, TLS on", dev.APIPort)
	}
	plan.Rollback = append(plan.Rollback, Step{
		Title:    "In the NMS: back to the old login",
		Text:     "On the device's page, Connection: " + back + ", " + how + ". Nothing on the device has to change for that.",
		Commands: []string{},
	})
	remove := Step{
		Title: "On the device: take back what was added",
		Text: "In Safe Mode. Set the API services back to what the first step's print showed (the commands empty the " +
			"allow-lists; turn API-SSL off again if it was off), then remove the account and its group",
		Commands: []string{"/ip service set api " + prop + `=""`},
	}
	if !tlsDone {
		remove.Text += " and the certificate."
		remove.Commands = append(remove.Commands,
			"/ip service set api-ssl certificate=none "+prop+`=""`,
			"/user remove "+userFind, "/user group remove "+userFind, "/certificate remove "+certFind)
	} else {
		remove.Text += "."
		remove.Commands = append(remove.Commands, "/user remove "+userFind, "/user group remove "+userFind)
	}
	plan.Rollback = append(plan.Rollback, remove)
	return plan
}
