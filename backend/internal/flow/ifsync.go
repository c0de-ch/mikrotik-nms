package flow

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"runtime/debug"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// ifsync / maintenance cadence (§8.10).
const (
	ifsyncFirstDelay  = 20 * time.Second // the pool dials devices first
	ifsyncInterval    = 5 * time.Minute
	ifsyncOnDemandGap = time.Minute // an unknown ifIndex triggers at most one sync per minute
)

// PointsInterval is how often the native points' names and facing are
// recomputed (ReconcileNativePoints): the period of the central job that
// does it.
const PointsInterval = 30 * time.Second

var errNoClient = errors.New("no pooled connection")

// IfaceSource serves a managed device's latest scheduled interface reads
// from memory — the port-stats collector's Tier 0 snapshot and the VLAN rows
// of its stacking read (Tier 3c) — so the ifIndex sync needs no print of its
// own.
type IfaceSource interface {
	DeviceSnapshot(deviceID string) (rows []routeros.InterfaceSnapshot, at time.Time, ok bool)
	DeviceVLANs(deviceID string) (vlans []routeros.VLANInfo, at time.Time, ok bool)
}

// UseIfaceSource makes the ifIndex sync take interface names and VLAN rows
// from src; the device's interface or VLAN table is printed only while src
// has no read of it (cold start, a device the collector cannot read). Call
// before Run.
func (c *Collector) UseIfaceSource(src IfaceSource) {
	if c != nil {
		c.ifaceSrc = src
	}
}

// UseUplinkAge judges the device_uplinks rows the address plan and the native
// points' facing read by age (poller.UplinkAge: three of the device's route
// reads, frozen while it is paused); nil = queries.DefaultUplinkWindow. Call
// before Run.
func (c *Collector) UseUplinkAge(age queries.UplinkAge) {
	if c != nil {
		c.uplinkAge = age
	}
}

// linkRunner runs on deviceID's link, looked up at the first command: a sync
// the collector's reads fully serve never touches the device.
type linkRunner struct {
	link     func(ctx context.Context, deviceID string) routeros.Runner
	deviceID string
}

func (r linkRunner) Run(command string, args ...string) (*routeros.Reply, error) {
	if r.link == nil {
		return nil, errNoClient
	}
	run := r.link(context.Background(), r.deviceID)
	if run == nil {
		return nil, errNoClient
	}
	return run.Run(command, args...)
}

// exporterIfaces returns deviceID's interface rows: src's snapshot when it
// holds one, else one Tier 0 print on run.
func exporterIfaces(src IfaceSource, run routeros.Runner, deviceID string) ([]routeros.InterfaceStats, error) {
	if src != nil {
		if rows, _, ok := src.DeviceSnapshot(deviceID); ok {
			stats := make([]routeros.InterfaceStats, len(rows))
			for i, r := range rows {
				stats[i] = r.InterfaceStats
			}
			return stats, nil
		}
	}
	return routeros.GetInterfaceStats(run)
}

// exporterVLANs returns deviceID's /interface/vlan rows: src's latest stacking
// read when it holds one, else one print on run.
func exporterVLANs(src IfaceSource, run routeros.Runner, deviceID string) ([]routeros.VLANInfo, error) {
	if src != nil {
		if vlans, _, ok := src.DeviceVLANs(deviceID); ok {
			return vlans, nil
		}
	}
	return routeros.GetVLANInfo(run)
}

// syncExporterIfaces maps a RouterOS exporter's ifIndexes to names: the hex
// .id of /interface/print is the flow-export ifIndex, and /interface/vlan adds
// vlan-id and parent — both taken from src's reads when it has them, printed
// on the device's link only before (the device is then not touched
// at all once src has read it). Manual names survive. A failed VLAN read
// fails the sync rather than storing the names without their VLAN ids. A
// device whose polling is paused is not synced (its datagrams are still
// decoded with the names it had).
func syncExporterIfaces(db *sql.DB, link func(ctx context.Context, deviceID string) routeros.Runner, src IfaceSource, exp queries.FlowExporter) error {
	if exp.DeviceID == "" {
		return errNoClient
	}
	if dev, err := queries.GetDevice(db, exp.DeviceID); err == nil && dev.PollingPaused(time.Now()) {
		return errNoClient
	}
	run := linkRunner{link: link, deviceID: exp.DeviceID}
	stats, err := exporterIfaces(src, run, exp.DeviceID)
	if err != nil {
		return err
	}
	list, err := exporterVLANs(src, run, exp.DeviceID)
	if err != nil {
		return err
	}
	vlans := make(map[string]routeros.VLANInfo, len(list))
	for _, v := range list {
		vlans[v.Name] = v
	}
	return queries.UpsertDeviceFlowIfaces(db, exp.ID, ifacesFromStats(stats, vlans))
}

// ifacesFromStats converts /interface/print rows (and the VLAN table) into
// flow interface rows; rows whose .id is not a valid ifIndex are skipped.
func ifacesFromStats(stats []routeros.InterfaceStats, vlans map[string]routeros.VLANInfo) []queries.FlowIface {
	out := make([]queries.FlowIface, 0, len(stats))
	for _, s := range stats {
		idx, ok := routeros.IfIndexFromID(s.ID)
		if !ok || s.Name == "" {
			continue
		}
		f := queries.FlowIface{IfIndex: idx, Name: s.Name, Type: s.Type}
		if v, ok := vlans[s.Name]; ok {
			f.VLANID, f.Parent = v.VLANID, v.Parent
		}
		out = append(out, f)
	}
	return out
}

// ifsyncAll syncs every enabled RouterOS exporter with a device.
func (c *Collector) ifsyncAll() {
	exps, err := queries.ListFlowExporters(c.db)
	if err != nil {
		log.Printf("flow ifsync: list exporters: %v", err)
		return
	}
	for _, e := range exps {
		if e.DeviceID == "" || !e.Enabled {
			continue
		}
		if err := syncExporterIfaces(c.db, c.deviceLink(), c.ifaceSrc, e); err != nil && !errors.Is(err, errNoClient) {
			log.Printf("flow ifsync: %s: %v", e.Name, err)
		}
	}
}

// ifsyncOne syncs one exporter on demand (an unknown ifIndex appeared).
func (c *Collector) ifsyncOne(id int64) {
	e, err := queries.GetFlowExporter(c.db, id)
	if err != nil || e == nil || e.DeviceID == "" {
		return
	}
	if err := syncExporterIfaces(c.db, c.deviceLink(), c.ifaceSrc, *e); err != nil && !errors.Is(err, errNoClient) {
		log.Printf("flow ifsync: %s: %v", e.Name, err)
	}
}

// safeMaint runs one maintenance step, recovering a panic.
func safeMaint(what string, f func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("flow collector: panic in %s: %v\n%s", what, r, debug.Stack())
		}
	}()
	f()
}

// pointsAfterSync recomputes the native points after an interface sync —
// names appear with it: through the points job when there is one
// (UsePointsJob), itself otherwise.
func (c *Collector) pointsAfterSync() {
	if c.reconcilePoints != nil {
		c.reconcilePoints(c.now())
		return
	}
	ReconcileNativePoints(c.db, c.uplinkAge, c.now())
}

// maintLoop runs the pool- and DB-heavy side jobs off the worker: ifsync
// every 5 min (and on demand), the address plan every 15 min (first after
// 60 s; again after 60 s while uplink rows are stale) and the native-point
// facing reconcile every 30 s.
func (c *Collector) maintLoop(ctx context.Context) {
	ifsyncT := time.NewTimer(ifsyncFirstDelay)
	planT := time.NewTimer(planFirstDelay)
	defer ifsyncT.Stop()
	defer planT.Stop()
	lastOnDemand := map[int64]time.Time{}
	planRetries := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ifsyncT.C:
			safeMaint("ifsync", func() {
				c.ifsyncAll()
				c.pointsAfterSync()
			})
			ifsyncT.Reset(ifsyncInterval)
		case id := <-c.ifsyncReq:
			now := c.now()
			if now.Sub(lastOnDemand[id]) < ifsyncOnDemandGap {
				continue
			}
			lastOnDemand[id] = now
			safeMaint("ifsync", func() {
				c.ifsyncOne(id)
				c.pointsAfterSync()
			})
		case <-planT.C:
			retry := false
			safeMaint("plan", func() { retry = refreshPlan(c.db, c.deviceLink(), c.uplinkAge, c.now()) })
			if retry && planRetries < planMaxRetries {
				planRetries++
				planT.Reset(planRetry)
			} else {
				planRetries = 0
				planT.Reset(planInterval)
			}
		case id := <-c.exportCheckReq:
			// The confirmation read of the flow_export_on_switch alert:
			// the one device read the guardrails add (see checkExport).
			safeMaint("export check", func() { c.checkExport(id, c.now()) })
		}
	}
}
