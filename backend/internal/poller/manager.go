package poller

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/alerts"
	"github.com/mikrotik-nms/backend/internal/centraljobs"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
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

	// flows is the NetFlow/IPFIX/sFlow collector (disabled unless
	// MIKROTIK_NMS_FLOW_LISTEN is set), built in NewManager for the same
	// reason as portStats.
	flows *flow.Collector

	// cadence is the per-class schedule every loop shares (NewCadence).
	cadence CadenceSource
	// seams are the Config, Exec and Sink of the loops split into their
	// collect half (monolithSeams: the database, the pool, ingest).
	seams Seams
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
	// hostProbe is the NMS host's ICMP prober, which the plain internet
	// targets and the client watches ping from (the connectivity loop, the
	// API's run-nows). Built in NewManager because main hands it to the API;
	// its fence is icmpprobe's policy (nothing is sent with polling off).
	hostProbe HostProber
	// inventory schedules Tier 6 (the info refresh) per device, topoClock
	// the topology loop's neighbor and route reads; classes holds the class
	// probe's pending changes (hysteresis).
	inventory *tierClock
	topoClock *tierClock
	classes   *classGate
	// infoBusy guards against two concurrent info refreshes of one device
	// (the info loop and the liveness poll's enrichment of a new device).
	infoBusy sync.Map
	// lastBuild is when the topology loop last rebuilt the link graph.
	lastBuild time.Time
	// jobs runs what needs no device or UDP I/O — the hourly rollup
	// (rollup), retention, the topology pass — on every instance, polling or
	// not (wireCentralJobs); lastGraph is the node and edge count the
	// topology pass last logged.
	jobs      *centraljobs.Scheduler
	rollup    *centraljobs.PortRollup
	lastGraph [2]int
	// tickDevices is the device list of the topology tick that is
	// triggering the topology pass, which judges the gateway attachment on
	// it as it did when it ran inline at the end of the tick. Set and read
	// only on the topology loop's goroutine, for the length of that Trigger;
	// nil: the pass lists the devices itself (the scheduler's timed runs,
	// polling off).
	tickDevices *[]queries.Device
	// Test seams, all optional: runner is the topology loop's device link
	// (nil = no pooled connection; the pool when unset), now the clock of
	// the per-device loops, infoRefresh the info refresh the info loop runs.
	// stagger spaces the devices one topology tick reads (NewManager: a
	// second).
	runner      func(deviceID string) routeros.Runner
	now         func() time.Time
	infoRefresh func(dev queries.Device)
	stagger     time.Duration
}

// deviceRunner is deviceID's device link for the topology loop.
func (m *Manager) deviceRunner(deviceID string) routeros.Runner {
	if m.runner != nil {
		return m.runner(deviceID)
	}
	return poolRunner(m.pool, deviceID)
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
		db:        db,
		pool:      pool,
		hub:       hub,
		cfg:       cfg,
		portStats: NewPortStatsCollector(db, pool, hub),
		flows:     flow.New(db, pool, hub, flowCfg),
		cadence:   NewCadence(db, cfg),
		floors:    newFloors(db, cfg),
		inventory: newTierClock(Schedule()),
		topoClock: newTierClock(Schedule()),
		classes:   newClassGate(),
		stagger:   time.Second,
		caps:      NewCapabilityCache(),
	}
	// The seams of the loops split into collect and apply halves: their
	// cadence and pause are this schedule's, judged on the loops' clock.
	m.seams = monolithSeams(db, pool, m.cadence, m.clock)
	m.clients = NewClientRefresher(db, pool, resolver.New(db), m.caps, m.cadence)
	m.firmware = NewFirmwareChecker(db, hub)
	// One schedule for every loop: the class cadences, floored by the
	// fleet-wide settings and env vars, and the per-device pause.
	m.portStats.UseCadence(m.cadence)
	// The port-stats collector's Tier 0 read is the one interface print:
	// the flow ifIndex sync (here), the port monitor and the uplink pass
	// (Start, topology) read its snapshot instead of printing again; its
	// stacking read (Tier 3c) also serves the sync's VLAN rows.
	m.flows.UseIfaceSource(m.portStats)
	// The flow plan and point facing judge egress rows as the map does.
	m.flows.UseUplinkAge(UplinkAge(m.cadence))
	// Device load: the recorder gets the collector's Tier 0 coverage on
	// every flush and writes the device-minutes; the sampler adds the CPU.
	m.load = NewLoadRecorder(db)
	m.load.SetLivenessSpan(3 * cfg.HealthInterval)
	m.portStats.UseCoverageSink(m.load)
	// The jobs that need no device: built here so the harness and the tests
	// step the very scheduler Start runs.
	m.wireCentralJobs()
	m.cpu = NewCPUSampler(db, pool, hub, m.load, m.portStats)
	m.cpu.UseCadence(m.cadence)
	// The hygiene audit and the diagnose pass: they read the device's CPU
	// samples, interface snapshot and capabilities from the collectors
	// above, and take the flow collector's "exporter accepted" as the start
	// of a CPU watch (G6).
	m.audit = NewAuditor(db, pool, m.load, m.portStats, m.caps)
	m.audit.UseCadence(m.cadence)
	m.audit.UseCollectorPort(flow.ListenPort(flowCfg.Listen))
	m.flows.UseAcceptHook(m.audit.NoteExporterAccepted)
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
		log.Println("poller: device polling is off (MIKROTIK_NMS_POLLERS=off) — only the central jobs run: rollups, retention, the topology pass")
		return
	}

	// Every command and pooled dial from here on is counted against its
	// device (device_minutes.nms_*) and times the CPU sample's quiet window.
	routeros.SetObserver(m.load)
	go m.cpu.Run(ctx)

	go m.healthLoop(ctx)
	go m.infoLoop(ctx)
	go m.topologyLoop(ctx)
	go m.firmwareLoop(ctx)

	trafficMgr := NewTrafficManager(m.db, m.pool, m.hub)
	go trafficMgr.Run(ctx)

	liveTraffic := NewLiveTrafficCollector(m.db, m.portStats, m.hub)
	liveTraffic.UseCadence(m.cadence)
	go liveTraffic.Run(ctx)

	go m.portStats.Run(ctx)

	go m.flows.Run(ctx)

	// One /log/print per device per window, shared by the wifi and
	// network-health pollers, and one capability probe per device for all.
	logs := NewLogReader()
	caps := m.caps

	wifiTracker := NewWifiTracker(m.db, m.pool, m.hub, 30*time.Second)
	wifiTracker.UseLogReader(logs)
	wifiTracker.UseCapabilities(caps)
	wifiTracker.UseCadence(m.cadence)
	go wifiTracker.Run(ctx)

	clientDisc := NewClientDiscoveryPoller(m.seams, m.externalLeases, resolver.New(m.db), 15*time.Minute)
	go clientDisc.Run(ctx)

	netHealth := NewNetworkHealthPoller(m.db, m.pool, m.hub, m.cfg.NetworkHealthInterval)
	// Both loops ask on every wake-up and per device: the floors' own
	// cache answers (one settings read per floorTTL).
	netHealth.UseFloor(func() time.Duration { return m.floorOf(devclass.TierBridgePorts, time.Now()) })
	netHealth.UseLogReader(logs)
	netHealth.UseInterfaceSnapshots(m.portStats)
	netHealth.UseCadence(m.cadence)
	go netHealth.Run(ctx)

	connectivity := NewConnectivityPoller(m.db, m.pool, m.hub, defaultConnectivityInterval)
	connectivity.UseCadence(m.cadence)
	// A watched client's signal is what the wifi tracker last read of it.
	connectivity.UseWifiReadings(wifiTracker)
	// Plain internet targets and client watches ping from this host.
	connectivity.UseHostProber(m.hostProbe)
	go connectivity.Run(ctx)

	speedTests := NewSpeedTestPoller(m.db, m.hub, defaultSpeedTestInterval)
	go speedTests.Run(ctx)

	// The hygiene audit (every 6 h per device) and the diagnose pass.
	go m.audit.Run(ctx)

	// Alerting reads what the loops above store — it never contacts a
	// device — and only runs here, on an instance that polls: on a copy of a
	// database nothing refreshes device status, and stale rows must not page
	// anyone.
	alertEngine := alerts.NewEngine(m.db, alerts.NewNotifier(m.db, m.cfg.Mailer()), alerts.DefaultRules(m.db)...)
	alertEngine.OnChange = func() {
		m.hub.Publish(alerts.Topic, map[string]any{"at": time.Now().UTC().Format(time.RFC3339)})
	}
	go alertEngine.Run(ctx.Done())

	log.Println("poller: started all pollers")
}

func (m *Manager) Stop() {
	if m.cancel != nil {
		m.cancel()
	}
	log.Println("poller: stopped")
}

func (m *Manager) healthLoop(ctx context.Context) {
	ticker := time.NewTicker(m.cfg.HealthInterval)
	defer ticker.Stop()

	// Run immediately on start
	m.pollAllDevices(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.pollAllDevices(ctx)
		}
	}
}

func (m *Manager) pollAllDevices(ctx context.Context) {
	devices, err := queries.ListDevices(m.db)
	if err != nil {
		log.Printf("poller: list devices: %v", err)
		return
	}
	// Deleted devices leave the schedule view and the per-device clocks.
	keep := deviceIDs(devices)
	Schedule().Retain(keep)
	m.inventory.retain(keep)
	m.topoClock.retain(keep)
	m.classes.forget(keep)

	for _, dev := range devices {
		select {
		case <-ctx.Done():
			return
		default:
			m.safePollDevice(dev)
		}
	}
}

func (m *Manager) safePollDevice(dev queries.Device) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("poller: panic polling %s (%s): %v\n%s", dev.Identity, dev.Address, r, debug.Stack())
			m.pool.Close(dev.ID)
		}
	}()
	m.pollDevice(dev)
}

// pollDevice is the lightweight liveness check run on the frequent health
// interval, for every device — paused or not. It only answers "is the device
// up?" via a cheap TCP ping that bypasses the RouterOS API session, so it
// can't contend with the heavier pollers and doesn't flap on transient API
// slowness. The full stats/version/interface refresh is the infoLoop's job
// (see refreshDeviceInfo).
func (m *Manager) pollDevice(dev queries.Device) {
	err := m.ping(dev)
	if m.load != nil {
		m.load.NoteLiveness(dev.ID, m.clock(), err == nil)
	}
	if err != nil {
		m.markUnreachable(dev, err)
		return
	}
	// The API port answers again after the device was reported down: the
	// pool must not make the pollers wait out a reconnect backoff that grew
	// (up to ten minutes) while it was away.
	if dev.Status != "online" {
		m.pool.ResetBackoff(dev.ID)
	}

	_ = queries.MarkDeviceOnline(m.db, dev.ID)
	m.hub.Publish("device.health", map[string]interface{}{
		"device_id": dev.ID,
		"status":    "online",
		"last_seen": time.Now().UTC().Format(time.RFC3339),
	})

	// A device we've never gathered details from (freshly added) gets enriched
	// right away instead of waiting up to a full info interval — unless its
	// polling is paused: then only this ping runs. (A device that has details
	// but no class yet is picked up by the info loop's next tick.)
	if (dev.Board == "" || dev.ROSVersion == "") && !m.cadence.Paused(dev, time.Now()) {
		m.refreshDeviceInfo(dev)
	}
}

// ping does a couple of quick TCP dials so a single dropped packet doesn't
// register as the device being down.
func (m *Manager) ping(dev queries.Device) error {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if err = routeros.Ping(dev.Address, dev.APIPort, 3*time.Second); err == nil {
			return nil
		}
		time.Sleep(400 * time.Millisecond)
	}
	return err
}

// defaultOfflineThreshold is how long a device may stay unreachable before it's
// reported offline, when the admin hasn't configured offline_threshold_seconds.
const defaultOfflineThreshold = 120 * time.Second

// offlineThreshold reads the runtime-tunable grace period from app_settings,
// falling back to the default. Read each failed poll so Settings changes apply
// without a backend restart.
func (m *Manager) offlineThreshold() time.Duration {
	v, err := queries.GetSetting(m.db, "offline_threshold_seconds")
	if err != nil {
		return defaultOfflineThreshold
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return defaultOfflineThreshold
	}
	return time.Duration(n) * time.Second
}

// statusAfterFailedPoll decides what status to record for a device whose poll
// just failed. While still within the grace period (measured from its last
// successful contact) it reports "unknown" — surfaced in the UI as the gray
// "not responding" state — and only flips to "offline" once the grace period
// elapses (or if the device has never been reached).
func statusAfterFailedPoll(lastSeen *time.Time, threshold time.Duration, now time.Time) string {
	if lastSeen != nil && now.Sub(*lastSeen) < threshold {
		return "unknown"
	}
	return "offline"
}

// markUnreachable records a failed poll. To avoid flapping a device to offline
// on a single missed poll, it's only reported "offline" once it has been out of
// contact (last_seen) for longer than the configured grace period. Within that
// window it's reported "unknown" ("not responding" in the UI).
func (m *Manager) markUnreachable(dev queries.Device, pollErr error) {
	errStr := pollErr.Error()
	status := statusAfterFailedPoll(dev.LastSeen, m.offlineThreshold(), time.Now())
	_ = queries.MarkDeviceUnreachable(m.db, dev.ID, status, &errStr)

	payload := map[string]interface{}{
		"device_id": dev.ID,
		"status":    status,
		"error":     errStr,
	}
	if dev.LastSeen != nil {
		payload["last_seen"] = dev.LastSeen.UTC().Format(time.RFC3339)
	}
	m.hub.Publish("device.health", payload)
}

// defaultInfoInterval is how often the full device info (cpu/memory/uptime,
// version/board/platform/arch and the CPU class) is refreshed when the admin
// hasn't configured info_interval — the floor of Tier 6, whose class cadence
// is an hour too. Static details rarely change, so the frequent liveness poll
// just pings while this heavier refresh runs rarely.
const defaultInfoInterval = 60 * time.Minute

// classProbeRetry is how soon a device that is online but has never been
// classified gets its resource print again after an attempt that did not
// classify it (no connection, a failing print), instead of an hour later.
const classProbeRetry = 5 * time.Minute

func (m *Manager) infoLoop(ctx context.Context) {
	// Every device is due right after startup so cached stats are fresh on
	// boot, then on its Tier 6 cadence (info_interval as the floor).
	if !sleepCtx(ctx, 8*time.Second) {
		return
	}
	for {
		m.refreshDueInfo(ctx, m.clock())
		if !sleepCtx(ctx, pollerTick) {
			return
		}
	}
}

// refreshDueInfo runs the info refresh of every device whose Tier 6 is due at
// now, offline ones included: dialling the pooled connection here is what
// lets the other loops reach a device at all. A device whose polling is
// paused is skipped. A device that was never classified is also due once
// online, every classProbeRetry, so a freshly added device is classified
// within a tick of its first successful ping.
func (m *Manager) refreshDueInfo(ctx context.Context, now time.Time) {
	devices, err := queries.ListDevices(m.db)
	if err != nil {
		log.Printf("poller: info refresh list devices: %v", err)
		return
	}
	for _, dev := range devices {
		if ctx.Err() != nil {
			return
		}
		iv := runInterval(m.cadence, dev, devclass.TierInventory, now)
		due := m.inventory.due(dev.ID, devclass.TierInventory, iv, now)
		if !due && iv > 0 && dev.DeviceClass == "" && dev.Status == "online" {
			due = now.Sub(m.inventory.lastEnd(dev.ID, devclass.TierInventory)) >= classProbeRetry
		}
		if !due {
			continue
		}
		if m.infoRefresh != nil {
			m.infoRefresh(dev)
		} else {
			m.safeRefreshInfo(dev)
		}
	}
}

func (m *Manager) safeRefreshInfo(dev queries.Device) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("poller: panic refreshing info for %s (%s): %v\n%s", dev.Identity, dev.Address, r, debug.Stack())
			m.pool.Close(dev.ID)
		}
	}()
	m.refreshDeviceInfo(dev)
}

// refreshDeviceInfo does the heavy lifting: a full RouterOS API session to read
// system resources (cpu/memory/uptime) and static details (version/board/
// platform/arch), caching them in the DB, and the CPU class derived from the
// same print (probeClass). The interface inventory is not read here: the
// port-stats collector's Tier 0 print keeps the interfaces table current
// (PortStatsCollector.syncInventory). Dialling the pooled connection here is
// still what lets that collector reach a freshly added device. Status stays
// owned by the liveness poll — on a connection failure here we leave status
// alone. The attempt counts as the device's Tier 6 run either way.
func (m *Manager) refreshDeviceInfo(dev queries.Device) {
	if _, busy := m.infoBusy.LoadOrStore(dev.ID, true); busy {
		return
	}
	defer m.infoBusy.Delete(dev.ID)
	defer func() {
		end := m.clock()
		m.inventory.ran(dev.ID, devclass.TierInventory, runInterval(m.cadence, dev, devclass.TierInventory, end), end)
	}()

	client, err := m.pool.EnsureConnection(dev.ID, DialTarget(dev), dev.Username, dev.PasswordEnc)
	if err != nil {
		return
	}

	res, err := routeros.GetSystemResource(client)
	if err != nil {
		// A session that is merely busy with another poller's command is
		// left alone: closing it would end that command too.
		if !routeros.IsSessionBusy(err) {
			m.pool.Close(dev.ID)
		}
		return
	}
	m.probeClass(dev, res.Fields, m.clock())

	memUsed := res.MemoryTotal - res.MemoryFree
	_ = queries.UpdateDeviceHealth(m.db, dev.ID, "online",
		&res.CPULoad, &memUsed, &res.MemoryTotal, &res.Uptime, nil)
	_ = queries.UpdateDeviceInfo(m.db, dev.ID,
		res.Platform, res.Board, res.Version, "", res.Architecture)

	// The firmware facts ride on the same pass: channel + installed version
	// and the RouterBOARD firmware, read-only. Availability is compared with
	// the release feed here, never asked of the device.
	if pkg, rb, err := ReadFirmware(routeros.ClientRunner{Client: client}); err != nil {
		log.Printf("poller: firmware read %s: %v", dev.Identity, err)
	} else if m.firmware != nil {
		m.firmware.RecordDevice(dev.ID, pkg, rb)
	}

	memPct := 0
	if res.MemoryTotal > 0 {
		memPct = int(memUsed * 100 / res.MemoryTotal)
	}
	m.hub.Publish("device.health", map[string]interface{}{
		"device_id":  dev.ID,
		"status":     "online",
		"cpu_load":   res.CPULoad,
		"memory_pct": memPct,
		"uptime":     res.Uptime,
		"last_seen":  time.Now().UTC().Format(time.RFC3339),
	})
}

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
// default-route (Tier 3e) reads of every device for which they are due, then
// — once per MIKROTIK_NMS_TOPOLOGY_INTERVAL, the loop's former cadence — the
// central topology pass (topologyPass: the gateway attachment, IP
// auto-follow and the link-graph rebuild), which reads only the database.
func (m *Manager) pollTopology(ctx context.Context) {
	devices, err := queries.ListDevices(m.db)
	if err != nil {
		log.Printf("poller topology: list devices: %v", err)
		return
	}

	now := m.clock()
	polled := 0
	for _, dev := range devices {
		if ctx.Err() != nil {
			return
		}
		var nIv, rIv time.Duration
		if dev.Status == "online" {
			nIv = runInterval(m.cadence, dev, devclass.TierNeighbors, now)
			rIv = runInterval(m.cadence, dev, devclass.TierRoutes, now)
		}
		nDue := m.topoClock.due(dev.ID, devclass.TierNeighbors, nIv, now)
		rDue := m.topoClock.due(dev.ID, devclass.TierRoutes, rIv, now)
		if !nDue && !rDue {
			continue
		}

		run := m.deviceRunner(dev.ID)
		if run == nil {
			retry := now.Add(noClientRetry)
			if nDue {
				m.topoClock.retryAt(dev.ID, devclass.TierNeighbors, retry)
			}
			if rDue {
				m.topoClock.retryAt(dev.ID, devclass.TierRoutes, retry)
			}
			continue
		}
		if polled > 0 {
			time.Sleep(m.stagger) // stagger between devices
		}
		polled++
		if nDue {
			m.collectNeighbors(dev, run)
			m.topoClock.ran(dev.ID, devclass.TierNeighbors, nIv, m.clock())
		}
		if rDue {
			m.collectUplinks(dev, run)
			m.topoClock.ran(dev.ID, devclass.TierRoutes, rIv, m.clock())
		}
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
	// own neighbor cadence (egress rows by its route cadence).
	graph, err := NewTopologyBuilder(m.db, m.cadence).Build()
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

// collectNeighbors upserts the device's /ip/neighbor rows (Tier 3d).
func (m *Manager) collectNeighbors(dev queries.Device, run routeros.Runner) {
	neighbors, err := routeros.ReadNeighbors(run)
	if err != nil {
		log.Printf("poller topology: get neighbors for %s: %v", dev.Identity, err)
		return
	}
	for _, n := range neighbors {
		if n.NeighborMAC == "" {
			continue
		}
		_ = queries.UpsertNeighbor(m.db, &queries.Neighbor{
			ID:                dev.ID + ":" + n.LocalInterface + ":" + n.NeighborMAC,
			DeviceID:          dev.ID,
			LocalInterface:    n.LocalInterface,
			NeighborAddress:   n.NeighborAddress,
			NeighborMAC:       n.NeighborMAC,
			NeighborIdentity:  n.NeighborIdentity,
			NeighborPlatform:  n.NeighborPlatform,
			NeighborBoard:     n.NeighborBoard,
			NeighborVersion:   n.NeighborVersion,
			NeighborInterface: n.NeighborInterface,
			DiscoveredBy:      n.DiscoveredBy,
		})
	}
}

// neighborWindowReads is how many of a device's own neighbor reads its rows
// stay current for (link staleness).
const neighborWindowReads = 3

// NeighborAge is the topology builder's staleness rule on cs: a reporting
// device's neighbor rows stay current for three of its effective neighbor
// reads, and do not age while the device is paused — a link it reported
// stays up while nobody reads it.
func NeighborAge(cs CadenceSource) topology.NeighborAge {
	return func(dev queries.Device, now time.Time) (time.Duration, bool) {
		iv := cs.Interval(dev, devclass.TierNeighbors, now)
		if iv <= 0 {
			iv = defaultTopologyFloor
		}
		return neighborWindowReads * iv, cs.Paused(dev, now)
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
// jitter — and do not age while the device is paused.
func UplinkAge(cs CadenceSource) queries.UplinkAge {
	return func(dev queries.Device, now time.Time) (time.Duration, bool) {
		window := uplinkWindowReads * cs.Interval(dev, devclass.TierRoutes, now)
		return max(window, queries.DefaultUplinkWindow), cs.Paused(dev, now)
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
// port-stats collector stores in port_hosts — each online device's latest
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

// collectUplinks refreshes the device's egress rows: its active IPv4 default
// routes (one cheap /ip/route query) plus running VPN tunnel interfaces. The
// interface types and running state come from the port-stats collector's
// interface snapshot (at most a few counter intervals old), the interfaces
// table only when there is none — no interface print of its own.
func (m *Manager) collectUplinks(dev queries.Device, run routeros.Runner) {
	routes, err := routeros.GetDefaultRoutes(run)
	if err != nil {
		// Keep the previous rows: a transient API failure must not flap the
		// map's egress edges. Rows age out via the builder's freshness window
		// once the device is genuinely unreachable.
		log.Printf("poller topology: default routes for %s: %v", dev.Identity, err)
		return
	}

	typeByName := make(map[string]string)
	var vpnNames []string
	add := func(name, typ string, running, disabled bool) {
		typeByName[name] = typ
		if running && !disabled && topology.IsVPNIfaceType(typ) {
			vpnNames = append(vpnNames, name)
		}
	}
	if rows, _, ok := m.portStats.DeviceSnapshot(dev.ID); ok {
		for _, i := range rows {
			add(i.Name, i.Type, i.Running, i.Disabled)
		}
	} else if cached, cerr := queries.ListInterfacesByDevice(m.db, dev.ID); cerr == nil {
		for _, i := range cached {
			add(i.Name, i.Type, i.Running, i.Disabled)
		}
	}

	var ups []queries.DeviceUplink
	for _, r := range routes {
		ups = append(ups, queries.DeviceUplink{
			DeviceID: dev.ID, Kind: "default-route",
			Interface: r.Interface, IfaceType: typeByName[r.Interface], GatewayIP: r.Gateway,
		})
	}
	for _, name := range vpnNames {
		ups = append(ups, queries.DeviceUplink{
			DeviceID: dev.ID, Kind: "vpn", Interface: name, IfaceType: typeByName[name],
		})
	}

	if err := queries.ReplaceDeviceUplinks(m.db, dev.ID, ups); err != nil {
		log.Printf("poller topology: store uplinks for %s: %v", dev.Identity, err)
	}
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
		if m.cadence.Paused(dev, now) {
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
