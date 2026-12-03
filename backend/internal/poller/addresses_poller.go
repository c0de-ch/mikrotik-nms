package poller

import (
	"context"
	"log"
	"time"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// The address reads' cadence: the first pass a minute after the start, then
// a quarter of an hour after each pass ended — what the flow collector's
// address plan read on before the reads became a collect half.
const (
	addressFirstDelay = 60 * time.Second
	addressInterval   = 15 * time.Minute
	// addressWindowReads is how many address reads a device's stored rows
	// stay current for (AddressAge).
	addressWindowReads = 3
)

// AddressPoller reads, per device, the IP addresses configured on it
// (routeros.ListAddresses: the VLAN, IPv4 and IPv6 address prints) and
// reports each device's read to the sink in an Emit of its own, as one
// KindAddressesSeen; ingest writes device_addresses. The central job
// flow-plan builds the flow address plan from those rows, on whatever
// instance — it needs no device.
//
// It is a collect half built on the seams: the devices come from Config,
// every device read goes through Exec, and nothing is written but through
// Sink. It runs only where the flow collector listens: the plan classifies
// what the collector receives, and an instance without flows is not to cost
// its devices these reads. A paused device is not read and neither is a
// protected one; their stored rows do not age meanwhile (AddressAge).
//
// After a pass that stored something it has the plan built at once (plan:
// the central job's trigger), as the plan was built right after its reads
// before the split — the job's own timer may fall into the middle of a pass,
// and after a first start that plan holds only the devices read so far.
type AddressPoller struct {
	config edgeproto.ConfigSource
	exec   routeros.DeviceExec
	sink   edgeproto.Sink
	now    func() time.Time
	plan   planTrigger
}

// planTrigger runs the central flow-plan job at now (Scheduler.Trigger in
// the monolith) and returns nothing.
type planTrigger func(now time.Time)

// NewAddressPoller builds the address reads on s; Run starts them. plan has
// the flow address plan built after a pass (nil: the job's timer alone), now
// is the loop's clock (nil: time.Now).
func NewAddressPoller(s Seams, plan planTrigger, now func() time.Time) *AddressPoller {
	if now == nil {
		now = time.Now
	}
	return &AddressPoller{config: s.Config, exec: s.Exec, sink: s.Sink, now: now, plan: plan}
}

// Run reads the addresses of every device once per addressInterval until ctx
// is done.
func (p *AddressPoller) Run(ctx context.Context) {
	if !sleepCtx(ctx, addressFirstDelay) {
		return
	}
	for {
		p.safePass(ctx)
		if !sleepCtx(ctx, addressInterval) {
			return
		}
	}
}

// safePass is one pass and, when it stored a device's addresses, the plan's
// build right after it.
func (p *AddressPoller) safePass(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("poller addresses: panic: %v", r)
		}
	}()
	if p.poll(ctx) > 0 && p.plan != nil && ctx.Err() == nil {
		p.plan(p.now())
	}
}

// poll is one pass: every online device that is neither paused nor protected
// is read, one after the other, and what it answered is reported at once. It
// returns how many devices' addresses were stored.
func (p *AddressPoller) poll(ctx context.Context) (stored int) {
	devices, err := p.config.Devices()
	if err != nil {
		log.Printf("poller addresses: list devices: %v", err)
		return 0
	}
	for _, dev := range devices {
		if ctx.Err() != nil {
			return stored
		}
		switch {
		case dev.Paused:
			pauseLog.skipUntil("address reads", dev.ID, dev.Name, dev.PausedUntil)
			continue
		case dev.Protect.Protected():
			pauseLog.skipProtected("address reads", dev.ID, dev.Name, dev.Protect)
			continue
		case !dev.Online:
			continue
		}
		run := p.exec.Device(ctx, dev.ID)
		if run == nil {
			continue // no session now: the next pass asks again
		}
		if p.read(ctx, dev, run) {
			stored++
		}
	}
	return stored
}

// read reports dev's addresses as one read found them, and whether they were
// stored. A read without an answer reports nothing, and neither does one
// that lists no address — a device the NMS reaches has one, so that is a read
// gone wrong, and it must not empty the device's rows.
func (p *AddressPoller) read(ctx context.Context, dev edgeproto.DeviceSpec, run routeros.Runner) bool {
	list, err := routeros.ListAddresses(run)
	if err != nil {
		log.Printf("poller addresses: addresses of %s: %v", dev.Name, err)
		return false
	}
	if len(list) == 0 {
		return false
	}
	seen := edgeproto.AddressesSeen{Addresses: make([]edgeproto.DeviceAddress, 0, len(list))}
	for _, a := range list {
		seen.Addresses = append(seen.Addresses, edgeproto.DeviceAddress{
			Address: a.Address, Interface: a.Interface, VlanID: a.VlanID, Family: a.Family,
		})
	}
	// What was read is stored even while the loop is stopping.
	if err := p.sink.Emit(context.WithoutCancel(ctx), nil, edgeproto.Observation{
		Kind: edgeproto.KindAddressesSeen, Subject: dev.ID, ObservedAt: p.now().UTC(), Body: seen,
	}); err != nil {
		log.Printf("poller addresses: store addresses of %s: %v", dev.Name, err)
		return false
	}
	return true
}
