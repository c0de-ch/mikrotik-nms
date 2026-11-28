package poller

import (
	"context"
	"log"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// TopologyPoller reads, per device, what the network map is built from: the
// neighbor table (/ip/neighbor, Tier 3d) and the active default routes
// (/ip/route, Tier 3e), each on the device's own cadence with TopologyFloor
// as the floor. It reports each read to the sink in an Emit of its own: a
// device's neighbors as one KindNeighborSeen per row, its egress as one
// KindUplinksSeen; ingest writes neighbors and device_uplinks.
//
// It is the collect half of the topology loop, built on the seams: the
// devices come from Config, every device read goes through Exec, and nothing
// is written but through Sink. The interface types and running tunnels come
// from the port-stats collector's latest interface reads (in memory) — no
// interface print of its own. The central topology pass, which reads these
// rows, is not its own: the manager's topology loop triggers it after a
// tick's reads (Manager.pollTopology).
type TopologyPoller struct {
	config edgeproto.ConfigSource
	exec   routeros.DeviceExec
	sink   edgeproto.Sink
	ifaces InterfaceSnapshots

	// clock schedules the reads per device, now is the loop's time and stagger
	// spaces the devices one tick reads (NewTopologyPoller: a second). Test
	// seams, all three.
	clock   *tierClock
	now     func() time.Time
	stagger time.Duration
}

// NewTopologyPoller builds the topology reads on s. ifaces serves the latest
// interface reads (nil: there are none, and the apply half uses the stored
// interface list), now is the loop's clock (nil: time.Now).
func NewTopologyPoller(s Seams, ifaces InterfaceSnapshots, now func() time.Time) *TopologyPoller {
	if now == nil {
		now = time.Now
	}
	return &TopologyPoller{
		config: s.Config, exec: s.Exec, sink: s.Sink, ifaces: ifaces,
		clock:   newTierClock(Schedule()),
		now:     now,
		stagger: time.Second,
	}
}

// poll is one tick: the neighbor and default-route reads of every online
// device for which they are due. It reports false when it stopped before the
// end — the device list could not be read, or ctx is done — and what follows
// a tick's reads is not to run then.
func (p *TopologyPoller) poll(ctx context.Context) bool {
	devices, err := p.config.Devices()
	if err != nil {
		log.Printf("poller topology: list devices: %v", err)
		return false
	}
	p.clock.retain(specIDs(devices))

	now := p.now()
	polled := 0
	for _, dev := range devices {
		if ctx.Err() != nil {
			return false
		}
		var nIv, rIv time.Duration
		if dev.Online {
			nIv = dev.RunInterval(devclass.TierNeighbors)
			rIv = dev.RunInterval(devclass.TierRoutes)
		}
		nDue := p.clock.due(dev.ID, devclass.TierNeighbors, nIv, now)
		rDue := p.clock.due(dev.ID, devclass.TierRoutes, rIv, now)
		if !nDue && !rDue {
			continue
		}

		run := p.exec.Device(ctx, dev.ID)
		if run == nil {
			retry := now.Add(noClientRetry)
			if nDue {
				p.clock.retryAt(dev.ID, devclass.TierNeighbors, retry)
			}
			if rDue {
				p.clock.retryAt(dev.ID, devclass.TierRoutes, retry)
			}
			continue
		}
		if polled > 0 {
			time.Sleep(p.stagger) // stagger between devices
		}
		polled++
		if nDue {
			p.readNeighbors(ctx, dev, run)
			p.clock.ran(dev.ID, devclass.TierNeighbors, nIv, p.now())
		}
		if rDue {
			p.readUplinks(ctx, dev, run)
			p.clock.ran(dev.ID, devclass.TierRoutes, rIv, p.now())
		}
	}
	return true
}

// readNeighbors reports the device's neighbor table (Tier 3d): every row with
// a MAC address, in the reply's order, in one Emit — the read is stored whole
// or not at all. A failed read reports nothing.
func (p *TopologyPoller) readNeighbors(ctx context.Context, dev edgeproto.DeviceSpec, run routeros.Runner) {
	neighbors, err := routeros.ReadNeighbors(run)
	if err != nil {
		log.Printf("poller topology: get neighbors for %s: %v", dev.Name, err)
		return
	}
	at := p.now()
	obs := make([]edgeproto.Observation, 0, len(neighbors))
	for _, n := range neighbors {
		if n.NeighborMAC == "" {
			continue
		}
		obs = append(obs, edgeproto.Observation{
			Kind:       edgeproto.KindNeighborSeen,
			Subject:    dev.ID,
			ObservedAt: at,
			Body: edgeproto.NeighborSeen{
				LocalInterface:  n.LocalInterface,
				Address:         n.NeighborAddress,
				MAC:             n.NeighborMAC,
				Identity:        n.NeighborIdentity,
				Platform:        n.NeighborPlatform,
				Board:           n.NeighborBoard,
				Version:         n.NeighborVersion,
				RemoteInterface: n.NeighborInterface,
				DiscoveredBy:    n.DiscoveredBy,
			},
		})
	}
	// What was read is stored even while the loop is stopping.
	if err := p.sink.Emit(context.WithoutCancel(ctx), nil, obs...); err != nil {
		log.Printf("poller topology: store %d neighbors of %s: %v", len(obs), dev.Name, err)
	}
}

// readUplinks reports the device's egress (Tier 3e): its active IPv4 default
// routes, one /ip/route query, with the interfaces of the port-stats
// collector's latest interface read (at most a few counter intervals old), or
// none when it has none — no interface print of its own.
func (p *TopologyPoller) readUplinks(ctx context.Context, dev edgeproto.DeviceSpec, run routeros.Runner) {
	routes, err := routeros.GetDefaultRoutes(run)
	if err != nil {
		// Keep the previous rows: a transient API failure must not flap the
		// map's egress edges. Rows age out via the builder's freshness window
		// once the device is genuinely unreachable.
		log.Printf("poller topology: default routes for %s: %v", dev.Name, err)
		return
	}
	at := p.now()
	var egress edgeproto.UplinksSeen
	for _, r := range routes {
		egress.Routes = append(egress.Routes, edgeproto.DefaultRoute{Gateway: r.Gateway, Interface: r.Interface})
	}
	if p.ifaces != nil {
		if rows, _, ok := p.ifaces.DeviceSnapshot(dev.ID); ok {
			egress.InterfacesKnown = true
			for _, i := range rows {
				egress.Interfaces = append(egress.Interfaces, edgeproto.DeviceInterface{
					Name: i.Name, Type: i.Type, Running: i.Running, Disabled: i.Disabled,
				})
			}
		}
	}
	err = p.sink.Emit(context.WithoutCancel(ctx), nil, edgeproto.Observation{
		Kind: edgeproto.KindUplinksSeen, Subject: dev.ID, ObservedAt: at, Body: egress,
	})
	if err != nil {
		log.Printf("poller topology: store uplinks for %s: %v", dev.Name, err)
	}
}
