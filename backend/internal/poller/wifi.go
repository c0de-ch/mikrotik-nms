package poller

import (
	"context"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// clientState tracks the last known state of a wifi client.
type clientState struct {
	AP     string
	SSID   string
	Signal string
	// Controller is the device whose log or registration table last
	// reported the client: its read cadence sizes the absence grace.
	Controller string
	// AbsentSince is when the client was first missing from every current
	// registration read; zero while it is in one.
	AbsentSince  time.Time
	PendingLeave *pendingLeave // deferred leave awaiting registration-table confirmation
}

// regRead is one controller's latest registration-table read, which stands
// for the controller until the next one: controllers are read on their own
// cadences, so a tick sees only some of them fresh.
type regRead struct {
	at       time.Time
	interval time.Duration
	clients  map[string]*wifiSnapshot
}

// pendingLeave holds a log-based disconnect that has not yet been confirmed
// by the absence of the client from the registration table.
type pendingLeave struct {
	AP     string
	SSID   string
	Signal string
	Source string
	Reason string
}

// WifiTracker polls CAPsMAN/WiFi registrations and records history. Each
// controller is read on its own Tier 5c cadence (wifi_interval is the floor),
// its log lines in the same visit.
//
// Sources of truth, in priority order:
//  1. RouterOS wireless log entries (authoritative for join/leave/roam) —
//     the shared per-device log read, parsed by routeros.WirelessLogEventsFrom.
//  2. Registration table snapshots — used to enrich state with signal/rate
//     and to catch clients that the log missed. Every controller's latest
//     read stands until its next one (or until it is 3 reads old).
//  3. Absence from every current registration read for missedPollThreshold
//     of its controller's reads — a safety net only, in case logging is
//     disabled on the controller.
//
// Only devices with a wireless package (CapabilityCache) are read at all: a
// switch has no wireless log lines and no registration table, and asking it
// anyway cost a log dump plus three trapping prints every cycle.
//
// It is a collect half built on the seams: the devices, their cadence and
// pause come from Config; every device read goes through Exec; the client
// positions it resumes from after a start come from State
// (StateSource.WifiClients); and what it saw goes to Sink. Each controller's
// registration read is reported in an Emit of its own right after the read
// (KindWifiRegistrationsSeen: the clients it lists are on the network). The
// tick's history — the joins, roams and leaves (KindWifiEvent) and the
// client cache refreshes (KindWifiClientSeen) — is one Emit at the end of
// the tick: it is judged against the clients of every controller, and the
// client positions, pending leaves, absence marks and log fingerprints it
// moves on advance only once that Emit returned nil. After a failed one they
// are as they were before the tick, so a snapshot join or an absence leave
// is reported again by a later tick; the log lines of that tick are not
// read again (the shared log reader's cursor has moved on), as with the
// network-health loop's.
type WifiTracker struct {
	config edgeproto.ConfigSource
	exec   routeros.DeviceExec
	state  edgeproto.StateSource
	sink   edgeproto.Sink

	interval time.Duration
	clients  map[string]*clientState // mac -> state
	// seenLogs tracks log fingerprints we have already processed, per device.
	// Pruned periodically to bound memory.
	seenLogs       map[string]map[string]time.Time // devID -> fingerprint -> firstSeen
	lastLogPruneAt time.Time

	logs *LogReader       // shared with the network-health poller (UseLogReader)
	caps *CapabilityCache // shared fleet-wide (UseCapabilities)

	// clock schedules the controllers; regs holds each one's latest
	// registration read; now is the loop's clock (a test seam).
	clock *tierClock
	regs  map[string]*regRead
	now   func() time.Time

	// readings is the current registration reads by client MAC, published
	// after every tick for readers outside the tracker (Reading).
	readings atomic.Pointer[map[string]WifiReading]
}

// WifiReading is a wireless client as its controller's registration table
// last listed it.
type WifiReading struct {
	MAC      string
	DeviceID string // the controller whose table listed the client
	AP       string
	SSID     string
	Band     string
	Signal   string
	TxRate   string
	RxRate   string
	At       time.Time // when that table was read
}

// Reading returns the client's row in the freshest current registration
// read. It is how code outside the tracker learns a wireless client's signal
// without asking a device: the tables are read once, here, on each
// controller's own cadence. ok is false when no current read lists the
// client — it is not on wifi, or its controller's read has aged out. Safe
// for concurrent use.
func (wt *WifiTracker) Reading(mac string) (WifiReading, bool) {
	m := wt.readings.Load()
	if m == nil {
		return WifiReading{}, false
	}
	r, ok := (*m)[strings.ToUpper(mac)]
	return r, ok
}

// publishReadings makes the tick's current registration reads visible to
// Reading.
func (wt *WifiTracker) publishReadings(current map[string]*wifiSnapshot) {
	out := make(map[string]WifiReading, len(current))
	for mac, snap := range current {
		rr := wt.regs[snap.devID]
		if rr == nil {
			continue
		}
		out[mac] = WifiReading{
			MAC: mac, DeviceID: snap.devID, AP: snap.ap, SSID: snap.ssid, Band: snap.band,
			Signal: snap.signal, TxRate: snap.txRate, RxRate: snap.rxRate, At: rr.at,
		}
	}
	wt.readings.Store(&out)
}

// UseLogReader shares one log reader with the other pollers, so a device's
// buffer is read once per window for all of them.
func (wt *WifiTracker) UseLogReader(r *LogReader) {
	if r != nil {
		wt.logs = r
	}
}

// UseCapabilities shares one capability cache with the other pollers.
func (wt *WifiTracker) UseCapabilities(c *CapabilityCache) {
	if c != nil {
		wt.caps = c
	}
}

// How many of its controller's registration reads a client may be missing
// from before the safety net declares it "left" (a time: this many of the
// controller's intervals). With log-based detection as the primary source, we
// raise this so absence-based leaves only fire when logging is broken. At a
// 30 s cadence, 10 reads = a 5 minute grace period.
const missedPollThreshold = 10

// How long to keep log fingerprints in memory before pruning. Must be larger
// than the poll interval so a fingerprint stays cached across consecutive
// cycles.
const logFingerprintTTL = 30 * time.Minute

// NewWifiTracker builds the wifi tracker on s, with interval the absence
// grace's read interval of a controller it knows no cadence of; now is the
// loop's clock (nil: time.Now). It reads a log reader and a capability cache
// of its own until UseLogReader and UseCapabilities hand it the shared ones.
func NewWifiTracker(s Seams, interval time.Duration, now func() time.Time) *WifiTracker {
	if interval <= 0 {
		interval = defaultWifiFloor
	}
	if now == nil {
		now = time.Now
	}
	return &WifiTracker{
		config:   s.Config,
		exec:     s.Exec,
		state:    s.State,
		sink:     s.Sink,
		interval: interval,
		clients:  make(map[string]*clientState),
		seenLogs: make(map[string]map[string]time.Time),
		logs:     NewLogReader(),
		caps:     NewCapabilityCache(),
		clock:    newTierClock(Schedule()),
		regs:     make(map[string]*regRead),
		now:      now,
	}
}

func (wt *WifiTracker) Run(ctx context.Context) {
	wt.restore()

	if !sleepCtx(ctx, 15*time.Second) {
		return
	}
	for {
		wt.safePoll(ctx)
		if !sleepCtx(ctx, pollerTick) {
			return
		}
	}
}

func (wt *WifiTracker) safePoll(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("wifi tracker: panic: %v", r)
		}
	}()
	wt.poll(ctx)
}

// wifiObs collects the observations of a tick, in the order they happened.
type wifiObs []edgeproto.Observation

// event adds a join, roam or leave of the client mac seen at at.
func (o *wifiObs) event(mac string, at time.Time, e edgeproto.WifiEvent) {
	*o = append(*o, edgeproto.Observation{Kind: edgeproto.KindWifiEvent, Subject: mac, ObservedAt: at, Body: e})
}

func (wt *WifiTracker) poll(ctx context.Context) {
	devices, err := wt.config.Devices()
	if err != nil {
		return
	}
	now := wt.now()
	wt.clock.retain(specIDs(devices))
	byID := make(map[string]edgeproto.DeviceSpec, len(devices))
	for _, d := range devices {
		byID[d.ID] = d
	}

	// What the tick moves on is put back when its history cannot be stored.
	restore := wt.save()
	var obs wifiObs

	// Phases 1–2, per controller due at now: drain its wireless log (the
	// authoritative source for join / leave / roam) and read its
	// registration tables. Devices without a wireless package are probed
	// once and then skipped — nothing to read there.
	read := make(map[string]bool)
	for _, dev := range devices {
		if ctx.Err() != nil {
			// Stopping: what was read is stored, the rest is not judged.
			wt.store(ctx, obs, restore)
			return
		}
		var iv time.Duration
		if dev.Online {
			iv = dev.RunInterval(devclass.TierWifiRegistrations)
		}
		// A device probed without a wireless package has no registration
		// read: it is visited again only when its probe is due.
		if caps, known := wt.caps.Get(dev.ID); known && !caps.HasWifiRole() && !probeDue(caps, dev.Version, now) {
			iv = 0
		}
		if !wt.clock.due(dev.ID, devclass.TierWifiRegistrations, iv, now) {
			continue
		}
		run := wt.exec.Device(ctx, dev.ID)
		if run == nil {
			wt.clock.retryAt(dev.ID, devclass.TierWifiRegistrations, now.Add(noClientRetry))
			continue
		}
		if wt.readController(ctx, dev, run, now, iv, &obs) {
			read[dev.ID] = true
		}
		wt.clock.ran(dev.ID, devclass.TierWifiRegistrations, iv, wt.now())
	}

	// The registration tables as last read: each controller's latest read
	// while it is within 3 of its intervals — a paused controller's read does
	// not age — the freshest one winning for a client two controllers list.
	current := make(map[string]*wifiSnapshot)
	for id, rr := range wt.regs {
		dev, ok := byID[id]
		if !ok {
			delete(wt.regs, id)
			continue
		}
		if now.Sub(rr.at) > 3*rr.interval && !dev.Frozen() {
			delete(wt.regs, id)
			continue
		}
		for mac, snap := range rr.clients {
			if prev, ok := current[mac]; !ok || wt.regs[prev.devID].at.Before(rr.at) {
				current[mac] = snap
			}
		}
	}
	wt.publishReadings(current)

	// Phase 3: enrich state from the tables read this tick. If a client
	// appears in one that the log never told us about, emit a join from the
	// snapshot — covers controllers where wireless logging is disabled.
	for mac, snap := range current {
		if !read[snap.devID] {
			continue
		}
		prev, exists := wt.clients[mac]
		if !exists {
			obs.event(mac, now, edgeproto.WifiEvent{
				Event: "join", Source: "snapshot", AP: snap.ap, SSID: snap.ssid, Band: snap.band,
				Channel: snap.channel, Signal: snap.signal, TxRate: snap.txRate, RxRate: snap.rxRate,
				ControllerID: snap.devID, LastIP: snap.lastIP,
			})
			wt.clients[mac] = &clientState{
				AP: snap.ap, SSID: snap.ssid, Signal: snap.signal, Controller: snap.devID,
			}
			continue
		}
		// Already known — refresh enrichment fields.
		prev.Signal = snap.signal
		prev.SSID = snap.ssid
		prev.Controller = snap.devID

		// Update mac_lookup with lastIP from registration table if available,
		// reported by the device whose table lists the client (the Clients
		// page's "Reported By"). Not its device_id: that picks the device a
		// client watch pings from (queries.ResolveClientProbe), and a client
		// an access point and its controller both list would move between
		// them with every read; the on-demand refresh sets it.
		if snap.lastIP != "" {
			obs = append(obs, edgeproto.Observation{Kind: edgeproto.KindWifiClientSeen, Subject: mac, ObservedAt: now,
				Body: edgeproto.WifiClientSeen{
					IP:       snap.lastIP,
					Reporter: byID[snap.devID].Name,
					AP:       snap.ap,
					SSID:     snap.ssid,
					Band:     snap.band,
					Channel:  snap.channel,
					Signal:   snap.signal,
					TxRate:   snap.txRate,
					RxRate:   snap.rxRate,
				}})
		}
	}

	// Phase 3.5: resolve deferred leaves (logged this tick by a controller
	// whose tables were read in the same visit). If the client is still in
	// a current registration read, the disconnect was transient — suppress
	// it. Otherwise confirm and emit the leave.
	for mac, state := range wt.clients {
		if state.PendingLeave == nil {
			continue
		}
		if _, seen := current[mac]; seen {
			// Client is still registered — transient disconnect, suppress.
			state.PendingLeave = nil
			continue
		}
		// Client is gone from registration table — confirm the leave.
		obs.event(mac, now, leaveOf(*state.PendingLeave))
		delete(wt.clients, mac)
	}

	// Phase 4: absence safety net. Only fires when a client has been missing
	// from every current registration read for missedPollThreshold of its
	// controller's reads AND the log never recorded a leave for it (which
	// would have removed it from wt.clients already). A paused controller's
	// clients are not absent but unobserved — nothing of a paused device
	// ages, and after a backend restart its last read is not even in memory
	// (only the positions restored from wifi_history are).
	for mac, state := range wt.clients {
		if _, seen := current[mac]; seen {
			state.AbsentSince = time.Time{}
			continue
		}
		if dev, ok := byID[state.Controller]; ok && dev.Frozen() {
			state.AbsentSince = time.Time{}
			continue
		}
		if state.AbsentSince.IsZero() {
			state.AbsentSince = now
			continue
		}
		if now.Sub(state.AbsentSince) >= wt.absenceGrace(state, byID) {
			obs.event(mac, now, edgeproto.WifiEvent{
				Event: "leave", Source: "absence", AP: state.AP, SSID: state.SSID, Signal: state.Signal,
			})
			delete(wt.clients, mac)
		}
	}

	// Phase 5: prune log fingerprint cache.
	if now.Sub(wt.lastLogPruneAt) > 5*time.Minute {
		wt.pruneLogFingerprints(now)
		wt.lastLogPruneAt = now
	}

	wt.store(ctx, obs, restore)
}

// store reports the tick's history in one Emit — even while the loop is
// stopping, what was read is stored — and on failure puts back what the tick
// moved on (restore).
func (wt *WifiTracker) store(ctx context.Context, obs wifiObs, restore func()) {
	if len(obs) == 0 {
		return
	}
	if err := wt.sink.Emit(context.WithoutCancel(ctx), nil, obs...); err != nil {
		restore()
		log.Printf("wifi tracker: store %d client events: %v", len(obs), err)
	}
}

// save copies what a tick moves on — the clients' positions, pending leaves
// and absence marks, the log fingerprints — and returns what puts the copy
// back. A pending leave is never changed in place, only set or cleared, so
// the copy of a client may share it.
func (wt *WifiTracker) save() (restore func()) {
	clients := make(map[string]*clientState, len(wt.clients))
	for mac, c := range wt.clients {
		cp := *c
		clients[mac] = &cp
	}
	seen := make(map[string]map[string]time.Time, len(wt.seenLogs))
	for dev, fps := range wt.seenLogs {
		m := make(map[string]time.Time, len(fps))
		for fp, t := range fps {
			m[fp] = t
		}
		seen[dev] = m
	}
	return func() {
		wt.clients = clients
		wt.seenLogs = seen
	}
}

// leaveOf is the leave a deferred log disconnect confirms.
func leaveOf(p pendingLeave) edgeproto.WifiEvent {
	return edgeproto.WifiEvent{Event: "leave", Source: p.Source, AP: p.AP, SSID: p.SSID, Signal: p.Signal, Reason: p.Reason}
}

// readController drains one controller's wireless log into obs and reads its
// registration tables (only the menus its capability probe found), making
// the read its current one and reporting the clients it lists in an Emit of
// its own (KindWifiRegistrationsSeen). It reports whether a table was read:
// when every menu failed the previous read stands — a failing print is not
// "no clients".
func (wt *WifiTracker) readController(ctx context.Context, dev edgeproto.DeviceSpec, run routeros.Runner, now time.Time, interval time.Duration, obs *wifiObs) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("wifi tracker: panic reading %s: %v", dev.Name, r)
			ok = false
		}
	}()
	caps := wt.caps.Ensure(dev.ID, dev.Version, run, now)
	if !caps.HasWifiRole() {
		delete(wt.regs, dev.ID)
		return false
	}
	window := logReadWindow(dev.Cadence[devclass.TierLogs])
	if entries, err := wt.logs.Entries(logConsumerWifi, dev.ID, run, now, window); err == nil {
		wt.processDeviceLogs(dev.ID, routeros.WirelessLogEventsFrom(entries), now, obs)
	}

	var regs []routeros.WifiRegistration
	answered := false
	for _, menu := range caps.RegistrationMenus() {
		rows, err := routeros.GetRegistrations(run, menu)
		if err != nil {
			// A trap on a menu the probe found: the package or the policy
			// changed since — re-probe soon rather than trap all day.
			wt.caps.NoteReadTrap(dev.ID, menu, err, now)
			continue
		}
		answered = true
		regs = append(regs, rows...)
	}
	if !answered {
		return false
	}
	clients := make(map[string]*wifiSnapshot, len(regs))
	for _, reg := range regs {
		mac := strings.ToUpper(reg.MAC)
		if mac == "" || mac == "00:00:00:00:00:00" {
			continue
		}
		// Skip non-wireless entries — a real wireless registration
		// will have at least an SSID, band, or signal.
		if reg.SSID == "" && reg.Band == "" && reg.Signal == "" {
			continue
		}
		apName := reg.AP
		if apName == "" && reg.Interface != "" {
			apName = reg.Interface
			if idx := strings.Index(apName, "/"); idx > 0 {
				apName = apName[:idx]
			}
		}
		clients[mac] = &wifiSnapshot{
			mac:     mac,
			ap:      apName,
			ssid:    reg.SSID,
			band:    reg.Band,
			channel: reg.Channel,
			signal:  reg.Signal,
			txRate:  reg.TxRate,
			rxRate:  reg.RxRate,
			lastIP:  reg.LastIP,
			devID:   dev.ID,
		}
	}
	wt.regs[dev.ID] = &regRead{at: now, interval: interval, clients: clients}
	// The clients these tables list are on the network now (Presence).
	if len(clients) > 0 {
		macs := make([]string, 0, len(clients))
		for mac := range clients {
			macs = append(macs, mac)
		}
		if err := wt.sink.Emit(context.WithoutCancel(ctx), nil, edgeproto.Observation{
			Kind: edgeproto.KindWifiRegistrationsSeen, Subject: dev.ID, ObservedAt: now,
			Body: edgeproto.WifiRegistrationsSeen{MACs: macs},
		}); err != nil {
			log.Printf("wifi tracker: mark clients of %s seen: %v", dev.Name, err)
		}
	}
	return true
}

// absenceGrace is how long state may be missing from every registration read
// before the safety net declares it left: missedPollThreshold of its
// controller's reads (the tracker's interval when the controller is unknown).
func (wt *WifiTracker) absenceGrace(state *clientState, devices map[string]edgeproto.DeviceSpec) time.Duration {
	iv := wt.interval
	if dev, ok := devices[state.Controller]; ok {
		if v := dev.Cadence[devclass.TierWifiRegistrations]; v > 0 {
			iv = v
		}
	}
	return missedPollThreshold * iv
}

// processDeviceLogs applies a batch of wireless log events from one
// controller, deduping against fingerprints already seen in this process.
// Every line the shared LogReader hands out is new — the buffer it found on
// its first read of the device is handed to nobody, so a backend restart does
// not replay the log into wifi_history — and the fingerprints only guard
// against a line delivered twice.
func (wt *WifiTracker) processDeviceLogs(devID string, events []routeros.WirelessLogEvent, now time.Time, obs *wifiObs) {
	seen := wt.seenLogs[devID]
	if seen == nil {
		seen = make(map[string]time.Time)
		wt.seenLogs[devID] = seen
	}

	for i := range events {
		ev := &events[i]
		fp := ev.Fingerprint()
		if _, already := seen[fp]; already {
			seen[fp] = now
			continue
		}
		seen[fp] = now
		wt.handleLogEvent(ev, devID, now, obs)
	}
}

// handleLogEvent applies one parsed wireless log event to the in-memory
// state and adds the history it makes to obs.
func (wt *WifiTracker) handleLogEvent(ev *routeros.WirelessLogEvent, devID string, now time.Time, obs *wifiObs) {
	switch ev.Event {
	case "connected", "reconnecting":
		prev := wt.clients[ev.MAC]

		// If there is a pending leave to the same AP, this is a transient
		// reconnect — suppress both the leave and the redundant join.
		if prev != nil && prev.PendingLeave != nil && prev.PendingLeave.AP == ev.AP {
			prev.PendingLeave = nil
			prev.Signal = ev.Signal
			prev.SSID = ev.SSID
			return
		}

		// Redundant connect on the AP we already know about. A roaming client
		// can emit many such log lines per second during a single transition;
		// recording each one fills the history with phantom events. Refresh
		// signal but don't write a new row.
		if prev != nil && prev.PendingLeave == nil && prev.AP == ev.AP && prev.AP != "" {
			prev.Signal = ev.Signal
			prev.SSID = ev.SSID
			return
		}

		// If there is a pending leave to a *different* AP, flush it before
		// recording the join on the new AP.
		prevAP := ""
		event := "join"
		if prev != nil {
			if prev.PendingLeave != nil {
				obs.event(ev.MAC, now, leaveOf(*prev.PendingLeave))
				prev.PendingLeave = nil
				prevAP = prev.AP
				event = "roam"
			} else {
				prevAP = prev.AP
				if prev.AP != "" && prev.AP != ev.AP {
					event = "roam"
				}
			}
		}
		wt.clients[ev.MAC] = &clientState{
			AP: ev.AP, SSID: ev.SSID, Signal: ev.Signal, Controller: devID,
		}
		obs.event(ev.MAC, now, edgeproto.WifiEvent{
			Event: event, Source: "log", AP: ev.AP, SSID: ev.SSID, Signal: ev.Signal,
			PrevAP: prevAP, ControllerID: devID,
		})

	case "disconnected":
		ap := ev.AP
		ssid := ev.SSID
		signal := ev.Signal
		prev := wt.clients[ev.MAC]
		if prev != nil {
			if ap == "" {
				ap = prev.AP
			}
			if ssid == "" {
				ssid = prev.SSID
			}
			if signal == "" {
				signal = prev.Signal
			}
		} else {
			prev = &clientState{AP: ap, SSID: ssid, Signal: signal, Controller: devID}
			wt.clients[ev.MAC] = prev
		}
		// Defer the leave — it will be confirmed or suppressed after the
		// registration-table snapshot in the same poll cycle.
		prev.PendingLeave = &pendingLeave{
			AP: ap, SSID: ssid, Signal: signal,
			Source: "log", Reason: ev.Reason,
		}

	case "roamed":
		prev := wt.clients[ev.MAC]
		prevAP := ""
		if prev != nil {
			prevAP = prev.AP
			// Redundant roam to an AP we already think the client is on.
			// RouterOS sometimes emits many such lines for a single physical
			// roam transition (especially under 802.11k/v steering or with
			// chatty CAPsMAN logging). Refresh signal but don't write a row.
			if prev.AP == ev.ToAP && prev.AP != "" {
				prev.Signal = ev.Signal
				prev.SSID = ev.ToSSID
				return
			}
		}
		wt.clients[ev.MAC] = &clientState{
			AP: ev.ToAP, SSID: ev.ToSSID, Signal: ev.Signal, Controller: devID,
		}
		obs.event(ev.MAC, now, edgeproto.WifiEvent{
			Event: "roam", Source: "log", AP: ev.ToAP, SSID: ev.ToSSID, Signal: ev.Signal,
			PrevAP: prevAP, ControllerID: devID,
		})
	}
}

func (wt *WifiTracker) pruneLogFingerprints(now time.Time) {
	cutoff := now.Add(-logFingerprintTTL)
	for devID, seen := range wt.seenLogs {
		for fp, t := range seen {
			if t.Before(cutoff) {
				delete(seen, fp)
			}
		}
		if len(seen) == 0 {
			delete(wt.seenLogs, devID)
		}
	}
}

// restore resumes the client positions State holds (the clients wifi_history
// last placed on an access point), once at the start. When they cannot be
// read the tracker starts without them.
func (wt *WifiTracker) restore() {
	if wt.state == nil {
		return
	}
	clients, err := wt.state.WifiClients()
	if err != nil {
		log.Printf("wifi tracker: failed to restore state: %v", err)
		return
	}
	for _, c := range clients {
		wt.clients[c.MAC] = &clientState{
			AP: c.AP, Controller: c.ControllerID,
		}
	}
	if len(clients) > 0 {
		log.Printf("wifi tracker: restored %d client positions from DB", len(clients))
	}
}

type wifiSnapshot struct {
	mac, ap, ssid, band, channel, signal, txRate, rxRate, lastIP, devID string
}
