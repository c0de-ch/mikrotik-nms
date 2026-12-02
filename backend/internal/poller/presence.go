package poller

import (
	"database/sql"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
)

// Client presence. ARP entries and DHCP leases outlive a client that left —
// RouterOS keeps them for days — and every read of one refreshes the
// client's cache row, so the row's age says nothing about whether the client
// is there. A bridge table or a wifi registration lists only what is there,
// but not all of it: a switch forgets a MAC after minutes of silence, and a
// host that is quiet towards the network (a VM that talks to its neighbours
// on the same hypervisor, a sleeping sensor) can go unlisted for hours.
//
// So a client those once listed, and have not for longer than the inactive
// time, is away — a reason to read silence as absence, never proof that it
// is gone. A watch still pings it: an answer counts, silence is "away" rather
// than loss, and only an address another client has since been listed at is
// left alone. The Clients page, which asks the client nothing, waits far
// longer before it calls the client inactive.

// defaultClientInactiveAfter is the least time a cached client may go
// without being re-seen before it is reported inactive, when the admin
// hasn't configured client_inactive_after_seconds: far below the cache
// retention, so a device that left (or a reservation on a disabled DHCP
// server) drops off the active list promptly instead of lingering for days.
const defaultClientInactiveAfter = 30 * time.Minute

// clientReadMargin is added to two reads of the slowest ARP reader: a read
// that runs a little late (jitter, a busy device) must not flip its clients
// to inactive.
const clientReadMargin = 10 * time.Minute

// ClientInactiveAfter is how long a cached client may go unseen before it is
// reported inactive: the client_inactive_after_seconds setting, else two
// reads of the fleet's slowest ARP reader plus a margin (weak devices are
// read every 30 minutes, so a fixed half hour would make their clients
// flicker), never under defaultClientInactiveAfter. cs nil = the fleet-wide
// schedule.
func ClientInactiveAfter(db *sql.DB, cs CadenceSource, now time.Time) time.Duration {
	if v, err := queries.GetSetting(db, "client_inactive_after_seconds"); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	if cs == nil {
		cs = newFleetCadence(db)
	}
	// The longest ARP cadence among the devices being polled right now.
	devices, err := queries.ListDevices(db)
	if err != nil {
		return defaultClientInactiveAfter
	}
	var slowest time.Duration
	for _, d := range devices {
		if d.Status != "online" || frozen(cs, d, now) { // not read as its cadence says
			continue
		}
		slowest = max(slowest, cs.Interval(d, devclass.TierARP, now))
	}
	return max(defaultClientInactiveAfter, 2*slowest+clientReadMargin)
}

// Presence judges, as of one moment, which cached clients have left the
// network.
type Presence struct {
	now     time.Time
	cs      CadenceSource
	after   time.Duration
	devices map[string]queries.Device
	dumps   map[string]time.Time // each device's newest bridge table dump
}

// LoadPresence reads what the judgement needs (database only). cs nil = the
// fleet-wide schedule.
func LoadPresence(db *sql.DB, cs CadenceSource, now time.Time) (*Presence, error) {
	if cs == nil {
		cs = newFleetCadence(db)
	}
	devices, err := queries.ListDevices(db)
	if err != nil {
		return nil, err
	}
	dumps, err := queries.LatestPortHostsDumps(db)
	if err != nil {
		return nil, err
	}
	p := &Presence{now: now, cs: cs, after: ClientInactiveAfter(db, cs, now),
		devices: make(map[string]queries.Device, len(devices)), dumps: dumps}
	for _, d := range devices {
		p.devices[d.ID] = d
	}
	return p, nil
}

// Away reports whether m's client has left the network, and when it was last
// on it. Absence is only concluded from what can show it:
//
//   - a client no bridge table or wifi registration ever listed (behind a
//     routed link, say) is never away — there is nothing to miss it from;
//   - the device that listed it last must still be read — online, not
//     paused, its bridge table current. A switch that is down says nothing
//     about who is behind it;
//   - and that table must have been dumped later than the last sighting by
//     more than the inactive time (never less than the window a dump's rows
//     stay current), without anything having listed the client since.
//
// A nil Presence judges nothing.
func (p *Presence) Away(m *queries.MACLookup) (since time.Time, away bool) {
	if p == nil || m == nil || m.L2SeenAt.IsZero() {
		return time.Time{}, false
	}
	dev, ok := p.devices[m.L2SeenBy]
	if !ok || dev.Status != "online" || frozen(p.cs, dev, p.now) {
		return time.Time{}, false
	}
	window := portHostsWindow(p.cs, dev, p.now)
	dump, ok := p.dumps[dev.ID]
	if !ok || p.now.Sub(dump) > window || dump.Sub(m.L2SeenAt) <= max(p.after, window) {
		return time.Time{}, false
	}
	return m.L2SeenAt, true
}

// Absence is what a watch goes by while its client is away.
type Absence struct {
	Since time.Time // when the client was last on the network; zero = it is not away
	// Reused: another client has been listed at the address since, so it is
	// not this client's to ping.
	Reused  bool
	Address string // the client's cached address
}

// WatchAbsence judges a watch's client, cached as m.
func (p *Presence) WatchAbsence(db *sql.DB, m *queries.MACLookup) Absence {
	since, away := p.Away(m)
	if !away {
		return Absence{}
	}
	reused := false
	if m.IPAddress != "" {
		var err error
		if reused, err = queries.AddressListedSince(db, m.IPAddress, m.MACAddress, since); err != nil {
			log.Printf("presence: who has the address: %v", err)
		}
	}
	return Absence{Since: since, Reused: reused, Address: m.IPAddress}
}

// Away reports whether the client is away.
func (a Absence) Away() bool { return !a.Since.IsZero() }

// Mark turns the sample of an away client's unanswered probe into an away
// sample: the client is not there, which is not packet loss. A probe that was
// answered, or could not run, is left as it is, and so is every sample of a
// client that is not away. The API's run-now marks its sample with it; the
// connectivity loop applies the same rule to its observation (markAway).
func (a Absence) Mark(s *queries.PingSample) {
	if !a.Away() || s.Error != "" || s.Received > 0 {
		return
	}
	s.Sent, s.LossPct = 0, 0
	s.RTTMinMs, s.RTTAvgMs, s.RTTMaxMs, s.JitterMs = nil, nil, nil, nil
	since := a.Since
	s.Error, s.AwaySince = ClientAwayError, &since
}

// ClientAwayError is the error of a watch's sample taken while its client was
// away (its AwaySince says since when).
const ClientAwayError = "client is not on the network"
