package poller

import (
	"context"
	"log"
	"runtime/debug"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// infoStartupDelay is how long the info loop waits after start-up: the
// liveness pass runs first.
const infoStartupDelay = 8 * time.Second

// classProbeRetry is how soon a device that is online but has never been
// classified gets its resource print again after an attempt that did not
// classify it (no connection, a failing print), instead of an hour later.
const classProbeRetry = 5 * time.Minute

// InfoPoller is the info pass (Tier 6): per device, every inventory interval
// (an hour; info_interval as the floor), one proplisted /system/resource/print
// — load, memory, uptime, the static details and the CPU class facts — and
// the read-only firmware prints (ReadFirmware). Offline devices are not
// skipped: this is the read that opens a device's pooled session, which
// every other loop then uses. A device that is online but was never
// classified is due again every classProbeRetry, and a paused device not at
// all.
//
// It is a collect half built on the seams: the devices come from Config,
// the session is opened through Connect, and what it read is reported to
// Sink — the resource read as one KindDeviceInfoSeen (with the class the
// probe stores, judged here through the hysteresis of classGate), the
// firmware read as one KindFirmwareSeen, each in an Emit of its own as the
// two were stored apart before the split. Status stays the liveness check's:
// a pass that cannot reach the device writes nothing.
type InfoPoller struct {
	config  edgeproto.ConfigSource
	connect routeros.DeviceConnect
	sink    edgeproto.Sink
	// closeSession ends a device's session after its resource read failed
	// (unless the session was only busy) or a panic in its pass.
	closeSession sessionCloser

	// clock schedules Tier 6 per device; classes holds the class probe's
	// pending changes.
	clock   *tierClock
	classes *classGate
	now     func() time.Time

	// busy: a pass of the device is running (the loop and the liveness
	// check's enrichment of a new device must not run two at once).
	// dialled is the DialRev each device's session was last asked for with.
	mu      sync.Mutex
	busy    map[string]bool
	dialled map[string]string
}

// NewInfoPoller builds the info pass on s. closeSession ends a device's
// session (nil: nothing does), now is the loop's clock (nil: time.Now).
func NewInfoPoller(s Seams, closeSession func(deviceID string), now func() time.Time) *InfoPoller {
	if now == nil {
		now = time.Now
	}
	return &InfoPoller{
		config: s.Config, connect: s.Connect, sink: s.Sink, closeSession: closeSession,
		clock:   newTierClock(Schedule()),
		classes: newClassGate(),
		now:     now,
		busy:    make(map[string]bool),
		dialled: make(map[string]string),
	}
}

// Run drives the loop until ctx is done: every device is due right after
// start-up, so the cached details are fresh on boot, then on its Tier 6
// cadence.
func (p *InfoPoller) Run(ctx context.Context) {
	if !sleepCtx(ctx, infoStartupDelay) {
		return
	}
	for {
		p.tick(ctx, p.now())
		if !sleepCtx(ctx, pollerTick) {
			return
		}
	}
}

// tick runs the pass of every device whose Tier 6 is due at now.
func (p *InfoPoller) tick(ctx context.Context, now time.Time) {
	devices, err := p.config.Devices()
	if err != nil {
		log.Printf("poller: info refresh list devices: %v", err)
		return
	}
	keep := specIDs(devices)
	p.clock.retain(keep)
	p.classes.forget(keep)
	p.forgetDialled(keep)
	for _, dev := range devices {
		if ctx.Err() != nil {
			return
		}
		iv := dev.RunInterval(devclass.TierInventory)
		due := p.clock.due(dev.ID, devclass.TierInventory, iv, now)
		if !due && iv > 0 && dev.Class == "" && dev.Online {
			due = now.Sub(p.clock.lastEnd(dev.ID, devclass.TierInventory)) >= classProbeRetry
		}
		if !due && iv > 0 && p.redial(dev) {
			// Its connection was edited: the session it had is gone, and
			// only this pass opens the new one.
			due = true
		}
		if due {
			p.safeRefresh(ctx, dev)
		}
	}
}

// safeRefresh is refresh, a panic in it logged and the device's session
// closed.
func (p *InfoPoller) safeRefresh(ctx context.Context, dev edgeproto.DeviceSpec) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("poller: panic refreshing info for %s (%s): %v\n%s", dev.Name, dev.ID, r, debug.Stack())
			if p.closeSession != nil {
				p.closeSession(dev.ID)
			}
		}
	}()
	p.refresh(ctx, dev)
}

// Enrich runs dev's pass now: the liveness check has just reached a device
// whose details the info pass never stored (a fresh add).
func (p *InfoPoller) Enrich(ctx context.Context, dev edgeproto.DeviceSpec) {
	p.refresh(ctx, dev)
}

// claim marks a pass of deviceID as running; false when one already is.
func (p *InfoPoller) claim(deviceID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy[deviceID] {
		return false
	}
	p.busy[deviceID] = true
	return true
}

func (p *InfoPoller) release(deviceID string) {
	p.mu.Lock()
	delete(p.busy, deviceID)
	p.mu.Unlock()
}

// redial reports a device whose session was last asked for with another
// connection than it has now (DeviceSpec.DialRev). A device no pass has
// connected to yet is not one: its first pass is due anyway.
func (p *InfoPoller) redial(dev edgeproto.DeviceSpec) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	last, ok := p.dialled[dev.ID]
	return ok && last != dev.DialRev
}

func (p *InfoPoller) noteDialled(dev edgeproto.DeviceSpec) {
	p.mu.Lock()
	p.dialled[dev.ID] = dev.DialRev
	p.mu.Unlock()
}

// forgetDialled drops the devices that are no longer listed.
func (p *InfoPoller) forgetDialled(keep map[string]bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id := range p.dialled {
		if !keep[id] {
			delete(p.dialled, id)
		}
	}
}

// refresh is one pass of dev. The attempt counts as the device's Tier 6 run
// whatever came of it.
func (p *InfoPoller) refresh(ctx context.Context, dev edgeproto.DeviceSpec) {
	if !p.claim(dev.ID) {
		return
	}
	defer p.release(dev.ID)
	defer func() {
		p.clock.ran(dev.ID, devclass.TierInventory, dev.RunInterval(devclass.TierInventory), p.now())
	}()

	// Whatever comes of it, the session was asked for with the device's
	// connection as it is now: from here the pool redials it by itself.
	p.noteDialled(dev)
	run, err := p.connect.Connect(ctx, dev.ID)
	if err != nil {
		return
	}
	res, err := routeros.ReadSystemResource(run)
	if err != nil {
		// A session that is merely busy with another poller's command is
		// left alone: closing it would end that command too.
		if !routeros.IsSessionBusy(err) && p.closeSession != nil {
			p.closeSession(dev.ID)
		}
		return
	}
	at := p.now()
	class, restore := p.classes.probe(dev, res.Fields, at)
	// What was read is stored even while the loop is stopping.
	err = p.sink.Emit(context.WithoutCancel(ctx), nil, edgeproto.Observation{
		Kind: edgeproto.KindDeviceInfoSeen, Subject: dev.ID, ObservedAt: at,
		Body: edgeproto.DeviceInfoSeen{
			CPULoad: res.CPULoad, MemoryFree: res.MemoryFree, MemoryTotal: res.MemoryTotal, Uptime: res.Uptime,
			Platform: res.Platform, Board: res.Board, Version: res.Version, Architecture: res.Architecture,
			Class: class,
		},
	})
	switch {
	case err != nil:
		restore()
		log.Printf("poller: store info of %s: %v", dev.Name, err)
	case class != nil && class.Class != class.Previous:
		log.Printf("poller: %s is class %s (was %s): %s", dev.Name, class.Class, class.Previous, class.Facts.Describe())
	}

	// The firmware facts ride on the same pass: channel + installed version
	// and the RouterBOARD firmware, read-only. Availability is compared with
	// the release feed where they are stored, never asked of the device.
	pkg, rb, err := ReadFirmware(run)
	if err != nil {
		log.Printf("poller: firmware read %s: %v", dev.Name, err)
		return
	}
	if obs, ok := firmwareObservation(dev.ID, pkg, rb, p.now()); ok {
		if err := p.sink.Emit(context.WithoutCancel(ctx), nil, obs); err != nil {
			log.Printf("firmware: store %s: %v", dev.ID, err)
		}
	}
}

// firmwareObservation is a firmware read of deviceID made at as the sink
// takes it; false when there is nothing to store (no installed version).
func firmwareObservation(deviceID string, pkg *routeros.FirmwareInfo, rb *routeros.RouterboardInfo,
	at time.Time) (edgeproto.Observation, bool) {
	if pkg == nil || pkg.InstalledVersion == "" {
		return edgeproto.Observation{}, false
	}
	f := edgeproto.FirmwareSeen{Channel: pkg.Channel, InstalledVersion: pkg.InstalledVersion}
	if rb != nil {
		f.Routerboard, f.RouterboardCurrent, f.RouterboardUpgrade = true, rb.CurrentFirmware, rb.UpgradeFirmware
	}
	return edgeproto.Observation{Kind: edgeproto.KindFirmwareSeen, Subject: deviceID, ObservedAt: at, Body: f}, true
}
