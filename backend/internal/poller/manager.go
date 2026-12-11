package poller

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/alerts"
	"github.com/mikrotik-nms/backend/internal/centraljobs"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/devsched"
	"github.com/mikrotik-nms/backend/internal/flow"
	"github.com/mikrotik-nms/backend/internal/resolver"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/topology"
	"github.com/mikrotik-nms/backend/internal/ws"
)

type Manager struct {
	db         *sql.DB
	pool       *routeros.Pool
	hub        *ws.Hub
	cfg        *config.Config
	cancel     context.CancelFunc
	lastVacuum time.Time
	// floors caches the fleet floors (settings, or the environment) for the
	// loops that ask outside a CadenceSource: the map rebuild and the
	// network-health maintenance.
	floors *floors

	// portStats is built in NewManager (not Start) because main reads it via
	// PortStats() right after launching Start asynchronously.
	portStats *PortStatsCollector
	// remotePorts, on an instance that reads no devices, is the live port
	// rates its edges send (nil on one that reads them itself).
	remotePorts *RemotePorts
	// alerts is this instance's alert engine (newAlertEngine), built in
	// NewManager because the API asks what it does; nil where none runs.
	alerts *alerts.Engine

	// flows is the NetFlow/IPFIX/sFlow collector (disabled unless
	// MIKROTIK_NMS_FLOW_LISTEN is set), built in NewManager for the same
	// reason as portStats.
	flows *flow.Collector

	// cadence is the per-class schedule every loop shares (NewCadence).
	cadence CadenceSource
	// seams are the Config, Exec and Sink of the loops split into their
	// collect half (monolithSeams: the database, the pool, ingest and the
	// hub its Sink publishes on).
	seams Seams
	// sched is the per-device scheduler (nil unless MIKROTIK_NMS_DEVSCHED=on)
	// every loop's reads go through, each at its priority (seamsAt).
	sched *devsched.Scheduler
	// schedDevs is what the scheduler knows of each device (its budget
	// class, total memory and name); nil without it.
	schedDevs *schedDevices
	// caps is the one capability probe per device the pollers share, and
	// clients the on-demand client refresh; both are built in NewManager
	// because main hands the refresh to the API right after it.
	caps    *CapabilityCache
	clients *ClientRefresher
	// firmware fetches MikroTik's release feed and keeps the firmware
	// comparison current; the info refresh records each device's read in it.
	firmware *FirmwareChecker
	// load turns the routeros observer, the liveness results and the CPU
	// samples into device_minutes rows; cpu is the Tier 1 / 1c sampler that
	// feeds it. Both only do anything once Start runs with polling on.
	load *LoadRecorder
	cpu  *CPUSampler
	// audit runs the hygiene audit (Tier 7), the diagnose pass and the
	// passes an admin asks for. Built in NewManager because main hands it to
	// the API; its loop only runs with polling on.
	audit *Auditor
	// flowWatch turns the flow collector's "exporter accepted" into the CPU
	// watch of its device (G6); the central job flow-export-watch runs it,
	// on an instance that polls.
	flowWatch *FlowExportWatcher
	// hostProbe is the NMS host's ICMP prober, which the plain internet
	// targets and the client watches ping from (the connectivity loop, the
	// API's run-nows). Built in NewManager because main hands it to the API;
	// its fence is icmpprobe's policy (nothing is sent with polling off).
	hostProbe HostProber
	// info is the info pass (Tier 6), the collect half on the seams: the
	// resource print with the class probe, and the firmware facts.
	info *InfoPoller
	// liveness is the liveness check, the collect half on the seams: a TCP
	// connect per device every health interval; it owns device status.
	liveness *LivenessPoller
	// topoReads is the topology loop's per-device reads, the collect half on
	// the seams: the neighbors (Tier 3d) and the default routes (Tier 3e).
	topoReads *TopologyPoller
	// hostReads is the port-stats collector's hosts loop, the collect half on
	// the seams: the bridge FDB dumps (Tier 3b) and the interface stacking
	// (Tier 3c).
	hostReads *HostsPoller
	// lastBuild is when the topology loop last rebuilt the link graph.
	lastBuild time.Time
	// jobs runs what needs no device or UDP I/O — the hourly rollup
	// (rollup), retention, the topology pass — on every instance, polling or
	// not (wireCentralJobs); lastGraph is the node and edge count the
	// topology pass last logged.
	jobs      *centraljobs.Scheduler
	rollup    *centraljobs.PortRollup
	lastGraph [2]int
	// flowRollup is the hourly rollup into flow_1h, a central job too: this
	// instance's flow collector drives it where it listens, the clock
	// elsewhere.
	flowRollup *centraljobs.FlowRollup
	// flowPlan builds the flow address plan from the stored device
	// addresses: the central job flow-plan.
	flowPlan *flow.Planner
	// healthPrune is the network-health prune job, registered only with
	// polling on (wireCentralJobs).
	healthPrune *healthPrune
	// tickDevices is the device list of the topology tick that is
	// triggering the topology pass, which judges the gateway attachment on
	// it as it did when it ran inline at the end of the tick. Set and read
	// only on the topology loop's goroutine, for the length of that Trigger;
	// nil: the pass lists the devices itself (the scheduler's timed runs,
	// polling off).
	tickDevices *[]queries.Device
	// now is the clock of the per-device loops (a test seam, optional).
	now func() time.Time
}

// clock is the loops' time.
func (m *Manager) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// floorOf is the fleet floor of tier: from the cache NewManager builds, or
// read directly by a Manager that was put together without it (tests).
func (m *Manager) floorOf(tier devclass.Tier, now time.Time) time.Duration {
	if m.floors != nil {
		return m.floors.of(tier, now)
	}
	return settingFloors(m.db, m.cfg)[tier]
}

func NewManager(db *sql.DB, pool *routeros.Pool, hub *ws.Hub, cfg *config.Config) *Manager {
	flowCfg := flow.Config{Listen: cfg.FlowListen, CaptureDir: cfg.FlowCaptureDir}
	if !cfg.PollersEnabled() {
		// Polling off means no UDP I/O either: the collector stays disabled
		// even when a listen address is configured.
		flowCfg.Listen = nil
	}
	// Once per database: bring the settings that used to do nothing to
	// what has been in force, before any loop reads them.
	AdoptIntervalSettings(db, cfg)
	m := &Manager{
		db:      db,
		pool:    pool,
		hub:     hub,
		cfg:     cfg,
		flows:   flow.New(db, pool, hub, flowCfg),
		cadence: NewCadence(db, cfg),
		floors:  newFloors(db, cfg),
		caps:    NewCapabilityCache(),
	}
	// The seams of the loops split into collect and apply halves: their
	// cadence and pause are this schedule's, judged on the loops' clock.
	m.seams = monolithSeams(db, pool, hub, m.cadence, m.clock)
	// MIKROTIK_NMS_INGEST_SEMANTICS: what the rows are stamped with.
	m.useIngestSemantics()
	// Every device the NMS has is owned by its own pollers until it is handed
	// to an edge: devices an older binary added get their first tenure now,
	// so the fence can be turned on at any start.
	if n, err := queries.EnsureLocalTenures(db, time.Now()); err != nil {
		log.Printf("poller: device tenures: %v", err)
	} else if n > 0 {
		log.Printf("poller: %d device(s) without a tenure are now owned by this process's pollers", n)
	}
	if cfg.TenureEnforced() {
		m.useTenure()
	}
	// MIKROTIK_NMS_EDGE_OUTBOX: what the loops report is kept for central.
	if cfg.EdgeOutboxEnabled() {
		m.useOutbox()
	}
	// With MIKROTIK_NMS_DEVSCHED=on every scheduled read goes through the
	// per-device scheduler, each loop at its priority (seamsAt), within the
	// budget of the device's class.
	if cfg.DevschedEnabled() {
		m.schedDevs = &schedDevices{config: m.seams.Config, now: time.Now}
		m.sched = devsched.New(m.schedDevs.Of, nil)
		// Protect mode: every loop's cadence and every staleness rule
		// follow the scheduler's protect state, and the device page shows
		// it.
		useProtect(m.cadence, m.sched.Protect)
		Schedule().UseProtect(m.sched.Protect)
	}
	// The one interface read, built on the seams: its devices, cadence and
	// pause from Config, its rows to the Sink, its port snapshot handed to
	// the Sink live (published on traffic.ports). A panic in a device's
	// reads closes its pooled session.
	m.portStats = NewPortStatsCollector(m.seamsAt(devsched.Counters), closePooledSession(pool), m.clock)
	// The topology loop's reads: the interface types and running tunnels come
	// from the port-stats snapshot below, the loop's clock is the manager's.
	m.topoReads = NewTopologyPoller(m.seamsAt(devsched.L2State), m.portStats, m.clock)
	// The info pass opens each device's pooled session; a failed resource
	// read or a panic in a pass closes it.
	m.info = NewInfoPoller(m.seamsAt(devsched.Inventory), closePooledSession(pool), m.clock)
	// The hosts reads are the port-stats collector's: their commands count as
	// its own, the stacking menus they print follow its interface snapshot,
	// and it keeps their VLAN rows for the flow ifIndex sync. A panic in a
	// read closes the device's pooled session.
	m.hostReads = NewHostsPoller(hostsSeams(m.seamsAt(devsched.L2State), m.portStats), m.portStats, m.portStats, closePooledSession(pool), m.clock)
	// What a refresh finds is stored as the loops' reads are, and kept for
	// central where they are.
	m.clients = NewClientRefresher(db, pool, resolver.New(db), m.caps, m.cadence).UseConfig(cfg)
	// The refresh pulls the scheduled client reads forward: with the
	// scheduler on, at their priority and within the device's budget.
	m.clients.UseDeviceLink(m.Link(devsched.L2State))
	m.firmware = NewFirmwareChecker(db, hub).UseConfig(cfg)
	// The port-stats collector's Tier 0 read is the one interface print:
	// the flow ifIndex sync (here), the port monitor and the uplink pass
	// (Start, topology) read its snapshot instead of printing again; its
	// stacking read (Tier 3c) also serves the sync's VLAN rows.
	m.flows.UseIfaceSource(m.portStats)
	// The collector's device reads (the export confirmation, the ifIndex
	// sync) go through the scheduler with it on.
	m.flows.UseDeviceLink(m.Link(devsched.L2State))
	// The flow plan and point facing judge egress rows as the map does.
	m.flows.UseUplinkAge(UplinkAge(m.cadence))
	// Device load: the recorder turns the collector's Tier 0 coverage of
	// every flush into the device-minutes the flush emits; the sampler adds
	// the CPU.
	m.load = NewLoadRecorder(db)
	m.load.SetLivenessSpan(3 * cfg.HealthInterval)
	m.portStats.UseDeviceMinutes(m.load)
	// The jobs that need no device: built here so the harness and the tests
	// step the very scheduler Start runs.
	m.flowWatch = NewFlowExportWatcher(db, flow.ListenPort(flowCfg.Listen))
	m.flows.UseAcceptHook(m.flowWatch.NoteExporterAccepted)
	m.wireCentralJobs()
	if !cfg.PollersEnabled() {
		// No collector of its own runs here: the live rates are what an edge
		// sends, the hourly rollup's watermark this instance's.
		m.remotePorts = NewRemotePorts(db, hub, m.clock, m.portStats.RolledThrough)
	}
	m.alerts = m.newAlertEngine()
	// The CPU samples, built on the seams: they go into the recorder above,
	// the post-poll one follows the collector's counter reads, and a panic in
	// a sample closes the device's pooled session.
	samples := SampleRecorder(m.load)
	if m.sched != nil {
		// The samples are protect mode's CPU and memory signals, and its
		// level changes go into the device-minutes.
		samples = protectSamples{SampleRecorder: m.load, sched: m.sched, devices: m.schedDevs}
		m.sched.OnTransition(protectTransitions(m.load, m.schedDevs))
	}
	m.cpu = NewCPUSampler(m.seamsAt(devsched.Heartbeat), samples, m.portStats, closePooledSession(pool), m.clock)
	// The liveness check: its results go into the recorder too, a device
	// that answers again ends the pool's backoff, and one never read is
	// enriched by the info pass at once.
	m.liveness = NewLivenessPoller(m.seams, cfg.HealthInterval, m.load, m.info, resetPoolBackoff(pool),
		closePooledSession(pool), m.clock)
	// The hygiene audit and the diagnose pass, built on the seams: they read
	// the device's CPU samples, interface snapshot and capabilities from the
	// collectors above, and tell the NMS's own sessions by the address this
	// host reaches each device from.
	m.audit = NewAuditor(m.seamsAt(devsched.Inventory), m.load.CPUOf, m.portStats.DeviceIfaces, m.portStats.DeviceRates, m.caps,
		NewLoginWatch(m.seams.Config, routeros.OutboundAddress), m.clock)
	m.audit.UseCollectorPort(flow.ListenPort(flowCfg.Listen))
	m.hostProbe = newHostProber()
	return m
}

// Audit returns the hygiene auditor (non-nil right after NewManager) behind
// the device page's "Audit now" and "Diagnose now".
func (m *Manager) Audit() *Auditor {
	return m.audit
}

// HostProbe returns the NMS host's ICMP prober (non-nil right after
// NewManager) behind the host-sourced targets' run-nows and
// GET /connectivity/prober.
func (m *Manager) HostProbe() HostProber {
	return m.hostProbe
}

// LatestCPU returns every device's latest quiet-window CPU sample with its
// time, for the telemetry export (which must not pass an old value off as
// current). Empty until the sampler has run.
func (m *Manager) LatestCPU() map[string]CPUReading {
	return m.load.LatestCPU()
}

// PortStats returns the fleet-wide port-counter collector (non-nil right
// after NewManager) for the API's snapshot and history endpoints.
func (m *Manager) PortStats() *PortStatsCollector {
	return m.portStats
}

// newAlertEngine builds the alert engine of this instance. The rules read
// the database only, so they are judged wherever what they read is kept
// current:
//
//   - where the devices are read (MIKROTIK_NMS_POLLERS=local): every rule,
//     and the notifications are sent from here;
//   - on a central that edges feed (polling off, MIKROTIK_NMS_EDGE_TOKENS):
//     the rules whose inputs travel in the stream (alerts.FedRules), only
//     while the edges' records are current (alerts.FedBy), and nothing is
//     sent — the instance that reads the devices judges the same rules and
//     notifies, and two instances must not page for one condition;
//   - nowhere else (nil): on a copy of a database that nothing feeds, the
//     rows are as old as the copy, and stale rows must not page anyone.
func (m *Manager) newAlertEngine() *alerts.Engine {
	var engine *alerts.Engine
	switch {
	case m.cfg.PollersEnabled():
		engine = alerts.NewEngine(m.db, alerts.NewNotifier(m.db, m.cfg.Mailer()), alerts.DefaultRules(m.db)...)
	case len(m.cfg.EdgeTokens) > 0:
		edges := make([]string, 0, len(m.cfg.EdgeTokens))
		for edge := range m.cfg.EdgeTokens {
			edges = append(edges, edge)
		}
		engine = alerts.NewEngine(m.db, nil, alerts.FedRules(m.db)...).UseGate(alerts.FedBy(m.db, edges))
	default:
		return nil
	}
	engine.OnChange = func() {
		m.hub.Publish(alerts.Topic, map[string]any{"at": time.Now().UTC().Format(time.RFC3339)})
	}
	return engine
}

// AlertStatus says what this instance's alert engine does at now: the zero
// Status where none runs.
func (m *Manager) AlertStatus(now time.Time) alerts.Status {
	if m.alerts == nil {
		return alerts.Status{}
	}
	return m.alerts.Status(now)
}

// PortSource is what serves this instance's live port rates: its own
// collector where it reads the devices, else what its edges send.
func (m *Manager) PortSource() PortSource {
	if m.remotePorts != nil {
		return m.remotePorts
	}
	return m.portStats
}

// RemotePorts is where an edge's live port rates are put on an instance
// that reads no devices; nil on one that reads them itself.
func (m *Manager) RemotePorts() *RemotePorts {
	return m.remotePorts
}

// Flows returns the flow collector (non-nil right after NewManager; disabled
// when no listen address is configured) for the API's /flows endpoints.
func (m *Manager) Flows() *flow.Collector {
	return m.flows
}

// Cadence returns the schedule every loop shares (non-nil right after
// NewManager), so the API judges link, egress and FDB staleness by the same
// per-device cadences, floors and pause as the pollers that wrote the rows.
func (m *Manager) Cadence() CadenceSource {
	return m.cadence
}

// ClientRefresh returns the on-demand client refresh (non-nil right after
// NewManager) behind POST /clients/refresh.
func (m *Manager) ClientRefresh() *ClientRefresher {
	return m.clients
}

// quarantineRetention is how long a record ingest kept out — fenced by
// ownership, or set aside by an apply unit — is kept (ingest_quarantine);
// quarantineMaxRows is how many of them at most: a record refused on every
// pass would otherwise add up for a week.
const (
	quarantineRetention = 7 * 24 * time.Hour
	quarantineMaxRows   = 50_000
)

// Start launches the background loops. The central jobs — the hourly
// rollups, retention, the topology pass — run on every instance; everything
// that reaches a device or binds UDP runs only with MIKROTIK_NMS_POLLERS=local,
// so an instance started against a copy of the production database, or one
// whose devices are polled elsewhere, still shows and maintains its history
// without contacting a single device.
func (m *Manager) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel

	go m.jobs.Run(ctx)

	if !m.cfg.PollersEnabled() {
		log.Println("poller: device polling is off (MIKROTIK_NMS_POLLERS=off) — only the central jobs run: rollups, retention, the topology pass, the flow points and address plan")
		if m.alerts != nil {
			log.Println("poller: the alert rules are judged here from what the edges send, while their records are current; notifications are sent by the instance that reads the devices")
		}
		// The map's link rates, from what the edges send: no device is
		// read for them, and nothing is published while nobody watches.
		liveTraffic := NewLiveTrafficCollector(m.db, m.remotePorts, m.hub)
		liveTraffic.UseCadence(m.cadence)
		go liveTraffic.Run(ctx)
		// The alert rules, where edges feed this instance (newAlertEngine).
		if m.alerts != nil {
			go m.alerts.Run(ctx.Done())
		}
		return
	}

	// Every command and pooled dial from here on is counted against its
	// device (device_minutes.nms_*) and times the CPU sample's quiet window.
	routeros.SetObserver(m.load)
	go m.cpu.Run(ctx)

	go m.liveness.Run(ctx)
	go m.info.Run(ctx)
	go m.topologyLoop(ctx)
	go m.firmwareLoop(ctx)

	trafficMgr := NewTrafficManager(m.db, m.pool, m.hub)
	if m.sched != nil {
		trafficMgr.UseProtect(m.sched.Protect)
		trafficMgr.UseDeviceLink(m.Link(devsched.Live))
	}
	go trafficMgr.Run(ctx)

	liveTraffic := NewLiveTrafficCollector(m.db, m.portStats, m.hub)
	liveTraffic.UseCadence(m.cadence)
	go liveTraffic.Run(ctx)

	go m.portStats.Run(ctx)
	// The collector's hosts reads: the FDB dumps and the interface stacking.
	go m.hostReads.Run(ctx)

	go m.flows.Run(ctx)
	if m.flows.Enabled() {
		// What the flow address plan is built from: each device's addresses,
		// read only where the collector listens — the plan classifies what
		// it receives — and stored for the central job that builds it.
		addresses := NewAddressPoller(m.seamsAt(devsched.L2State), m.triggerFlowPlan, m.clock)
		go addresses.Run(ctx)
	}

	// One /log/print per device per window, shared by the wifi and
	// network-health pollers, and one capability probe per device for all.
	logs := NewLogReader()
	caps := m.caps

	// Built on the seams, on the loops' clock.
	wifiTracker := NewWifiTracker(m.seamsAt(devsched.L2State), 30*time.Second, m.clock)
	wifiTracker.UseLogReader(logs)
	wifiTracker.UseCapabilities(caps)
	go wifiTracker.Run(ctx)

	clientDisc := NewClientDiscoveryPoller(m.seamsAt(devsched.L2State), m.externalLeases, resolver.New(m.db), 15*time.Minute)
	go clientDisc.Run(ctx)

	// Built on the seams. It asks for its floor on every wake-up and per
	// device: the floors' own cache answers (one settings read per
	// floorTTL). Its login watch tells the NMS's own sessions by the address
	// this host reaches each device from, and once per floor it has the
	// central job prune the rows devices stopped reporting.
	netHealth := NewNetworkHealthPoller(m.seamsAt(devsched.L2State), m.cfg.NetworkHealthInterval, m.clock)
	netHealth.UseFloor(func() time.Duration { return m.floorOf(devclass.TierBridgePorts, time.Now()) })
	netHealth.UseLogReader(logs)
	netHealth.UseInterfaceSnapshots(m.portStats)
	netHealth.UseLoginWatch(NewLoginWatch(m.seams.Config, routeros.OutboundAddress))
	netHealth.UsePrune(m.triggerHealthPrune)
	go netHealth.Run(ctx)

	// Built on the seams: the targets come from Config already resolved.
	connectivity := NewConnectivityPoller(m.seamsFor(devsched.L2State, devsched.SlowTraceroute), defaultConnectivityInterval, closePooledSession(m.pool), m.clock)
	// A watched client's signal is what the wifi tracker last read of it.
	connectivity.UseWifiReadings(wifiTracker)
	// Plain internet targets and client watches ping from this host.
	connectivity.UseHostProber(m.hostProbe)
	go connectivity.Run(ctx)

	speedTests := NewSpeedTestPoller(m.seamsFor(devsched.L2State, devsched.SlowSpeedTest), defaultSpeedTestInterval, m.clock)
	go speedTests.Run(ctx)

	// The hygiene audit (every 6 h per device) and the diagnose pass.
	go m.audit.Run(ctx)

	// Alerting reads what the loops above store — it never contacts a
	// device (newAlertEngine).
	go m.alerts.Run(ctx.Done())

	log.Println("poller: started all pollers")
}

func (m *Manager) Stop() {
	if m.cancel != nil {
		m.cancel()
	}
	log.Println("poller: stopped")
}

// triggerFlowPlan builds the flow address plan at now, on the caller's
// goroutine (the address reads', right after a pass).
func (m *Manager) triggerFlowPlan(now time.Time) {
	_ = m.jobs.Trigger(centraljobs.JobFlowPlan, now)
}

// triggerHealthPrune runs the network-health prune job at now, on the
// caller's goroutine (the network-health loop's, once per floor interval).
func (m *Manager) triggerHealthPrune(now time.Time) {
	_ = m.jobs.Trigger(centraljobs.JobNetworkHealthPrune, now)
}

// defaultInfoInterval is how often the full device info (cpu/memory/uptime,
// version/board/platform/arch and the CPU class) is refreshed when the admin
// hasn't configured info_interval — the floor of Tier 6, whose class cadence
// is an hour too. Static details rarely change, so the frequent liveness poll
// just pings while this heavier refresh runs rarely.
const defaultInfoInterval = 60 * time.Minute

func (m *Manager) topologyLoop(ctx context.Context) {
	// Wait a bit for initial health poll to populate device info
	if !sleepCtx(ctx, 5*time.Second) {
		return
	}
	for {
		m.safePollTopology(ctx)
		if !sleepCtx(ctx, pollerTick) {
			return
		}
	}
}

func (m *Manager) safePollTopology(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("poller: panic in topology poll: %v", r)
		}
	}()
	m.pollTopology(ctx)
}

// pollTopology is one tick of the topology loop: the neighbor (Tier 3d) and
// default-route (Tier 3e) reads of every device for which they are due
// (topoReads), then — once per MIKROTIK_NMS_TOPOLOGY_INTERVAL, the loop's
// former cadence — the central topology pass (topologyPass: the gateway
// attachment, IP auto-follow and the link-graph rebuild), which reads only
// the database. The pass judges the devices as they stood before the tick's
// reads, so the tick lists them first; the reads list theirs from their
// ConfigSource.
func (m *Manager) pollTopology(ctx context.Context) {
	devices, err := queries.ListDevices(m.db)
	if err != nil {
		log.Printf("poller topology: list devices: %v", err)
		return
	}

	now := m.clock()
	if !m.topoReads.poll(ctx) {
		return
	}

	if !m.lastBuild.IsZero() && now.Sub(m.lastBuild) < m.floorOf(devclass.TierNeighbors, now) {
		return
	}
	m.lastBuild = now

	// The topology pass reads only the database: it is a central job, which
	// this loop runs right after the reads it follows, on this tick's devices.
	m.tickDevices = &devices
	_ = m.jobs.Trigger(centraljobs.JobTopology, now)
	m.tickDevices = nil
}

// topologyPass is the central topology job: the gateway attachment, IP
// auto-follow's proposals and the link-graph rebuild, then the graph on
// topology.update. It reads no device. The topology loop triggers it right
// after its reads, once per MIKROTIK_NMS_TOPOLOGY_INTERVAL, and hands it the
// tick's device list; with polling off the scheduler runs it that often (at
// most once per tick), on the devices it lists.
func (m *Manager) topologyPass(ctx context.Context, now time.Time) error {
	var devices []queries.Device
	if m.tickDevices != nil {
		devices = *m.tickDevices
	} else {
		var err error
		if devices, err = queries.ListDevices(m.db); err != nil {
			return fmt.Errorf("list devices: %w", err)
		}
	}

	// Gateway MACs (from the uplink rows) to look up in the devices' bridge
	// FDBs — locates the switch+port a gateway is physically attached to
	// instead of guessing.
	m.resolveGatewayHosts(m.gatewayObservations(devices, m.gatewayMACs(devices, now), now))

	// Auto-follow IP changes: opt-in reconcile of devices that moved to a new IP,
	// using the neighbors upserted by the reads. Runs before the rebuild so a
	// committed address change is reflected in this same cycle's graph.
	m.reconcileAddresses(ctx)

	// Rebuild topology from neighbors, each judged by its reporting device's
	// own neighbor cadence (egress rows by its route cadence), at the pass's
	// now — the central scheduler's clock, which the loops share.
	graph, err := NewTopologyBuilder(m.db, m.cadence).UseClock(func() time.Time { return now }).Build()
	if err != nil {
		return fmt.Errorf("build graph: %w", err)
	}

	m.hub.Publish("topology.update", graph)
	if n := [2]int{len(graph.Nodes), len(graph.Edges)}; n != m.lastGraph {
		m.lastGraph = n
		log.Printf("poller: topology — %d nodes, %d edges", n[0], n[1])
	}
	return nil
}

// neighborWindowReads is how many of a device's own neighbor reads its rows
// stay current for (link staleness).
const neighborWindowReads = 3

// NeighborAge is the topology builder's staleness rule on cs: a reporting
// device's neighbor rows stay current for three of its effective neighbor
// reads, and do not age while the device is paused or protected — a link it
// reported stays up while nobody reads it.
func NeighborAge(cs CadenceSource) topology.NeighborAge {
	return func(dev queries.Device, now time.Time) (time.Duration, bool) {
		iv := cs.Interval(dev, devclass.TierNeighbors, now)
		if iv <= 0 {
			iv = defaultTopologyFloor
		}
		return neighborWindowReads * iv, frozen(cs, dev, now)
	}
}

// uplinkWindowReads is how many of a device's own route reads its egress
// rows (device_uplinks) stay current for.
const uplinkWindowReads = 3

// UplinkAge is the device_uplinks staleness rule on cs: a device's egress
// rows stay current for three of its route reads (Tier 3e, floored by
// MIKROTIK_NMS_TOPOLOGY_INTERVAL), at least queries.DefaultUplinkWindow —
// the fixed window every reader used before, under which a weak device read
// every 5 min lost its egress after two reads, one failed read and a little
// jitter — and do not age while the device is paused or protected.
func UplinkAge(cs CadenceSource) queries.UplinkAge {
	return func(dev queries.Device, now time.Time) (time.Duration, bool) {
		window := uplinkWindowReads * cs.Interval(dev, devclass.TierRoutes, now)
		return max(window, queries.DefaultUplinkWindow), frozen(cs, dev, now)
	}
}

// AddressAge is the device_addresses staleness rule on cs: a device's
// address rows stay current for three of the address reads (AddressPoller:
// every addressInterval) and do not age while the device is paused or
// protected — nobody reads it then, and what it was last seen to hold stays
// in the flow address plan.
func AddressAge(cs CadenceSource) queries.AddressAge {
	return func(dev queries.Device, now time.Time) (time.Duration, bool) {
		return addressWindowReads * addressInterval, frozen(cs, dev, now)
	}
}

// FreshUplinks returns the device_uplinks rows current at now by
// UplinkAge(cs). cs nil = the fleet-wide schedule.
func FreshUplinks(db *sql.DB, cs CadenceSource, now time.Time) ([]queries.DeviceUplink, error) {
	if cs == nil {
		cs = newFleetCadence(db)
	}
	return queries.ListFreshDeviceUplinks(db, UplinkAge(cs), now)
}

// NewTopologyBuilder is the link-graph builder on cs's staleness rules —
// neighbor rows by NeighborAge, egress rows by UplinkAge — which the
// topology loop and GET /topology share, so both draw the same graph.
func NewTopologyBuilder(db *sql.DB, cs CadenceSource) *topology.Builder {
	if cs == nil {
		cs = newFleetCadence(db)
	}
	return topology.NewBuilder(db).UseNeighborAge(NeighborAge(cs)).UseUplinkAge(UplinkAge(cs))
}

// gatewayMACs returns MAC→IP for the unmanaged private gateways currently in
// device_uplinks (previous cycle) whose MAC the client cache knows. These are
// the addresses whose physical attachment the FDB pass locates.
func (m *Manager) gatewayMACs(devices []queries.Device, now time.Time) map[string]string {
	managed := make(map[string]bool, len(devices))
	for _, d := range devices {
		managed[d.Address] = true
	}
	ups, err := FreshUplinks(m.db, m.cadence, now)
	if err != nil {
		return nil
	}
	out := make(map[string]string)
	for _, u := range ups {
		if u.Kind != "default-route" {
			continue
		}
		gw := u.GatewayIP
		if gw == "" || managed[gw] || !topology.IsPrivateIP(gw) {
			continue
		}
		if mac := queries.MACForIP(m.db, gw); mac != "" {
			out[strings.ToUpper(mac)] = gw
		}
	}
	return out
}

// gatewayObservations locates the gateway MACs in the bridge FDB dumps the
// hosts reads (HostsPoller) store in port_hosts — each online device's latest
// dump only, while current by that device's own dump cadence (a paused
// device's last dump stays current) — so attachment costs no device command
// of its own (it used to be one FDB query per gateway MAC per device per
// cycle). A gateway whose MAC no dump holds yet (a new gateway, or a cold
// start before the first dump) stays unattached until the next dump;
// resolveGatewayHosts keeps the previous rows meanwhile.
func (m *Manager) gatewayObservations(devices []queries.Device, gwMACs map[string]string, now time.Time) []queries.DeviceUplink {
	if len(gwMACs) == 0 {
		return nil
	}
	online := make(map[string]bool, len(devices))
	for _, d := range devices {
		if d.Status == "online" {
			online[d.ID] = true
		}
	}
	macs := make([]string, 0, len(gwMACs))
	for mac := range gwMACs {
		macs = append(macs, mac)
	}
	newest, err := queries.LatestPortHostsDumps(m.db)
	if err != nil {
		log.Printf("poller topology: gateway hosts from port_hosts: %v", err)
		return nil
	}
	cut := portHostsCutoffs(m.cadence, devices, newest, now)
	hosts, err := queries.ListLatestPortHostsForMACs(m.db, earliest(cut, now), macs)
	if err != nil {
		log.Printf("poller topology: gateway hosts from port_hosts: %v", err)
		return nil
	}
	var out []queries.DeviceUplink
	for _, h := range hosts {
		ip, ok := gwMACs[strings.ToUpper(h.MACAddress)]
		if c, known := cut[h.DeviceID]; !ok || !online[h.DeviceID] || !known || h.LastSeen.Before(c) {
			continue
		}
		out = append(out, queries.DeviceUplink{DeviceID: h.DeviceID, Interface: h.InterfaceName, GatewayIP: ip})
	}
	return out
}

// resolveGatewayHosts picks, per gateway, the FDB observation that is NOT on
// an inter-switch link port — the device that learned the gateway's MAC on an
// edge port is its physical attachment. Ties go to the best-connected device.
// Keeps previous rows when this cycle produced no observations (transient
// failures must not flap the map); genuinely stale rows age out via the
// builder's freshness window.
func (m *Manager) resolveGatewayHosts(observations []queries.DeviceUplink) {
	if len(observations) == 0 {
		return
	}
	links, err := queries.ListLinks(m.db)
	if err != nil {
		return
	}
	interSwitch := interSwitchPorts(links)
	linkDegree := make(map[string]int)
	for _, l := range links {
		linkDegree[l.DeviceAID]++
		linkDegree[l.DeviceBID]++
	}

	best := make(map[string]queries.DeviceUplink)
	for _, o := range observations {
		if interSwitch[o.DeviceID+":"+o.Interface] {
			continue // learned via an uplink → transit, not the attachment point
		}
		cur, ok := best[o.GatewayIP]
		if !ok || linkDegree[o.DeviceID] > linkDegree[cur.DeviceID] ||
			(linkDegree[o.DeviceID] == linkDegree[cur.DeviceID] && o.DeviceID < cur.DeviceID) {
			best[o.GatewayIP] = o
		}
	}
	if len(best) == 0 {
		return
	}
	rows := make([]queries.DeviceUplink, 0, len(best))
	for _, o := range best {
		rows = append(rows, o)
	}
	if err := queries.ReplaceGatewayHosts(m.db, rows); err != nil {
		log.Printf("poller topology: store gateway hosts: %v", err)
	}
}

// interSwitchPorts returns the set of "deviceID:port" keys that are endpoints
// of an inter-switch link. Link interfaces come straight from neighbor
// discovery and may list several names ("ether1,bridge"), while the FDB
// reports a single physical port, so each comma-separated name is keyed on
// its own.
func interSwitchPorts(links []queries.Link) map[string]bool {
	out := make(map[string]bool, len(links)*2)
	add := func(deviceID, ifaces string) {
		for _, name := range strings.Split(ifaces, ",") {
			if name = strings.TrimSpace(name); name != "" {
				out[deviceID+":"+name] = true
			}
		}
	}
	for _, l := range links {
		add(l.DeviceAID, l.InterfaceA)
		add(l.DeviceBID, l.InterfaceB)
	}
	return out
}

// firmwareLoop keeps the release feed fresh: every hour it fetches the feed
// if the last successful fetch is older than MIKROTIK_NMS_FIRMWARE_INTERVAL
// (default 24 h), then recomputes every device's comparison. It sends the
// devices nothing — their channel and installed version come from the
// inventory read.
func (m *Manager) firmwareLoop(ctx context.Context) {
	if !sleepCtx(ctx, 30*time.Second) {
		return
	}
	for {
		m.safeCheckFirmware(ctx)
		if !sleepCtx(ctx, FirmwareFetchMinInterval) {
			return
		}
	}
}

func (m *Manager) safeCheckFirmware(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("poller: panic in firmware check: %v", r)
		}
	}()
	if _, err := m.firmware.Refresh(ctx, m.cfg.FirmwareInterval); err != nil {
		log.Printf("poller: firmware release feed: %v", err)
	}
}

// retentionPass is the central retention job: every
// MIKROTIK_NMS_RETENTION_INTERVAL on every instance, polling or not. Every
// cutoff counts back from now, the scheduler's clock.
// How long the edge's outbox keeps a record: one central has confirmed for
// outboxAckedKeep — so that a central restored from a backup of the day
// before can be sent it again —, any record for outboxKeep at most. An
// outbox nobody takes from must not fill the disk; what it loses is said.
const (
	outboxAckedKeep = 48 * time.Hour
	outboxKeep      = 7 * 24 * time.Hour
)

// trimOutbox deletes the outbox's records that are past their keep. It runs
// whatever the flag says: a table left from a time the outbox was on is
// emptied too.
func (m *Manager) trimOutbox(now time.Time) {
	acked, lost, err := queries.TrimOutbox(m.db, now.Add(-outboxAckedKeep), now.Add(-outboxKeep))
	switch {
	case err != nil:
		log.Printf("poller retention: edge outbox: %v", err)
	case lost > 0:
		log.Printf("poller retention: edge outbox: dropped %d records central never confirmed in %s (and %d confirmed ones)",
			lost, outboxKeep, acked)
	case acked > 0:
		log.Printf("poller retention: edge outbox: deleted %d confirmed records", acked)
	}
}

func (m *Manager) retentionPass(_ context.Context, now time.Time) error {
	// Read every cycle: the retention_days setting, or the env
	// variable when one is set.
	days := RetentionDays(m.db, m.cfg)
	cutoff := now.AddDate(0, 0, -days)
	if n, err := queries.DeleteOldTrafficSamples(m.db, cutoff); err != nil {
		log.Printf("poller retention: traffic: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d old traffic samples", n)
	}

	m.sweepNeighbors(now)
	m.trimOutbox(now)

	wifiCutoff := now.AddDate(0, 0, -days)
	if n, err := queries.DeleteOldWifiHistory(m.db, wifiCutoff); err != nil {
		log.Printf("poller retention: wifi history: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d old wifi history entries", n)
	}

	if n, err := queries.DeleteOldClientHistory(m.db, wifiCutoff); err != nil {
		log.Printf("poller retention: client history: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d old client history entries", n)
	}

	if n, err := queries.DeleteOldLoopEvents(m.db, wifiCutoff); err != nil {
		log.Printf("poller retention: loop events: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d old loop events", n)
	}

	if n, err := queries.DeleteOldPingSamples(m.db, wifiCutoff); err != nil {
		log.Printf("poller retention: ping samples: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d old ping samples", n)
	}

	if n, err := queries.DeleteOldClientSignalSamples(m.db, wifiCutoff); err != nil {
		log.Printf("poller retention: client signal samples: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d old client signal samples", n)
	}

	// Speed samples (~4 rows/day) and traceroute runs are sparse series
	// and the UI offers a 30d trend, so keep them at least 90 days
	// regardless of the general retention setting.
	speedDays := days
	if speedDays < 90 {
		speedDays = 90
	}
	speedCutoff := now.AddDate(0, 0, -speedDays)
	if n, err := queries.DeleteOldSpeedSamples(m.db, speedCutoff); err != nil {
		log.Printf("poller retention: speed samples: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d old speed samples", n)
	}

	if n, err := queries.DeleteOldTracerouteRuns(m.db, speedCutoff); err != nil {
		log.Printf("poller retention: traceroute runs: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d old traceroute runs", n)
	}

	if n, err := queries.DeleteStaleMACLookups(m.db, wifiCutoff); err != nil {
		log.Printf("poller retention: mac lookup: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d stale mac-lookup entries", n)
	}

	// Backstop the request-reset handler's lazy cleanup: sweep reset
	// tokens whose expiry passed over 24h ago.
	resetCutoff := now.Add(-24 * time.Hour)
	if n, err := queries.DeleteExpiredResetTokens(m.db, resetCutoff); err != nil {
		log.Printf("poller retention: reset tokens: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d expired reset tokens", n)
	}

	sweepPortStats(m.db, now)
	sweepDeviceLoad(m.db, now)
	sweepAudit(m.db, now)
	// Records ingest kept out (the ownership fence, an apply unit): kept a
	// week for an admin to look at, the newest quarantineMaxRows at most.
	if n, err := queries.DeleteOldQuarantined(m.db, now.Add(-quarantineRetention)); err != nil {
		log.Printf("poller retention: ingest quarantine: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d quarantined records", n)
	}
	if n, err := queries.TrimQuarantined(m.db, quarantineMaxRows); err != nil {
		log.Printf("poller retention: ingest quarantine: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d quarantined records above the newest %d", n, quarantineMaxRows)
	}

	flow.Sweep(m.db, now)

	m.reclaimSpace(now)
	return nil
}

// neighborRetention is how long a neighbor row a device no longer reports is
// kept (the device page lists them; links stop using them after three of the
// device's neighbor reads).
const neighborRetention = 24 * time.Hour

// sweepNeighbors deletes, per device, the neighbor rows it has not reported
// for neighborRetention — or three of its neighbor reads, when an admin set
// a floor longer than that. A paused device's rows are kept: nothing ages
// while nobody reads it.
func (m *Manager) sweepNeighbors(now time.Time) {
	devices, err := queries.ListDevices(m.db)
	if err != nil {
		log.Printf("poller retention: neighbors: %v", err)
		return
	}
	var total int64
	for _, dev := range devices {
		if frozen(m.cadence, dev, now) { // paused or protected: nothing ages
			continue
		}
		keep := max(neighborRetention, neighborWindowReads*m.cadence.Interval(dev, devclass.TierNeighbors, now))
		n, err := queries.DeleteStaleNeighbors(m.db, dev.ID, now.Add(-keep))
		if err != nil {
			log.Printf("poller retention: neighbors of %s: %v", nonempty(dev.Identity, dev.Address), err)
			continue
		}
		total += n
	}
	if total > 0 {
		log.Printf("poller retention: deleted %d stale neighbors", total)
	}
}

// sweepPortStats applies the traffic-analytics retention settings, re-read on
// every sweep: port_stats_1m_days (default 2, clamp 1..90 — the UI reads at
// most 24 h of 1-minute data, and the collector's hourly re-roll relies on at
// least one day of it), port_stats_1h_days (default 365, clamp 7..1825) and
// port_hosts_stale_days (default 7, clamp 1..365; a paused device's rows are
// kept). Deletes run in bounded chunks, so lowering a retention never locks
// the database for long.
func sweepPortStats(db *sql.DB, now time.Time) {
	days1m := settingIntClamped(db, "port_stats_1m_days", 2, 1, 90)
	if n, err := queries.DeleteOldPortStats(db, queries.PortStats1m, now.AddDate(0, 0, -days1m)); err != nil {
		log.Printf("poller retention: port stats 1m: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d old 1-minute port stats", n)
	}

	days1h := settingIntClamped(db, "port_stats_1h_days", 365, 7, 1825)
	if n, err := queries.DeleteOldPortStats(db, queries.PortStats1h, now.AddDate(0, 0, -days1h)); err != nil {
		log.Printf("poller retention: port stats 1h: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d old hourly port stats", n)
	}

	staleDays := settingIntClamped(db, "port_hosts_stale_days", 7, 1, 365)
	if n, err := queries.DeleteStalePortHosts(db, now.AddDate(0, 0, -staleDays), now); err != nil {
		log.Printf("poller retention: port hosts: %v", err)
	} else if n > 0 {
		log.Printf("poller retention: deleted %d stale port hosts", n)
	}
}

// reclaimSpace bounds the WAL on every sweep and compacts the database file
// roughly once a day. DELETEs alone never return freed pages to the OS, so the
// file would otherwise only ever grow.
func (m *Manager) reclaimSpace(now time.Time) {
	if _, err := m.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		log.Printf("poller retention: wal checkpoint: %v", err)
	}
	if now.Sub(m.lastVacuum) < 24*time.Hour {
		return
	}
	if _, err := m.db.Exec(`VACUUM`); err != nil {
		log.Printf("poller retention: vacuum: %v", err)
		return
	}
	m.lastVacuum = now
	log.Println("poller retention: vacuumed database")
}
