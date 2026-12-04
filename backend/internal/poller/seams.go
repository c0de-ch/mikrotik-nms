package poller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/devsched"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/ingest"
	"github.com/mikrotik-nms/backend/internal/leasesource"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// Seams are what a poller split into its collect half is built on (design
// 3.5, the M1 series converts one poller at a time): where it learns what to
// read (Config), how it reaches a device (Exec, or Dedicated for a read too
// long for the shared session), what its detectors resume from after a
// start (State), what only central can tell it of a device (Audit: the
// hygiene audit's stored facts, passes on record and diagnose alerts), and
// where what it saw goes (Sink). Its collect half holds
// neither the database nor the pool (internal/fences, which list what it may
// hold). The manager builds the monolith's seams once.
type Seams struct {
	Config    edgeproto.ConfigSource
	Exec      routeros.DeviceExec
	Connect   routeros.DeviceConnect
	Reach     routeros.DeviceReach
	Dedicated routeros.DedicatedExec
	State     edgeproto.StateSource
	Audit     edgeproto.AuditSource
	Sink      edgeproto.Sink
}

// monolithSeams are the seams over the paths the pollers always took: the
// device table, the settings, the speed tests, the ping targets (resolved as
// the connectivity loop resolved them) and cadence for Config; the
// pooled sessions for Exec, and for Connect, dialled with the stored login
// when the pool has none; a one-shot dial with the stored login for
// Dedicated; a TCP connect to the stored address and API port for Reach; the
// stored interface states, bridges and interface types for State; the stored
// role, links, bridge ports, passes and open alerts for Audit (storedAudit,
// judged by cadence's staleness rules); ingest,
// applying every Emit in one transaction and then
// publishing on hub what the writes give browsers to know (nil: nothing is
// published), for Sink. now is the loops' clock the cadence and the pause are
// judged at.
func monolithSeams(db *sql.DB, pool *routeros.Pool, hub *ws.Hub, cadence CadenceSource, now func() time.Time) Seams {
	var publisher ingest.Publisher
	if hub != nil {
		publisher = hub // a nil *ws.Hub would not be a nil Publisher
	}
	return Seams{
		Config:    &dbConfig{db: db, cadence: cadence, now: now},
		Exec:      routeros.PoolExec{Pool: pool},
		Connect:   storedLoginConnect{db: db, pool: pool},
		Reach:     storedAddressReach{db: db},
		Dedicated: storedLoginDial{db: db},
		State:     storedState{db: db},
		Audit:     &storedAudit{db: db, cadence: cadence},
		Sink:      ingest.NewSink(db, publisher),
	}
}

// dbConfig is the monolith's edgeproto.ConfigSource: the device table, the
// app settings and the cadence every loop shares, read at each call.
type dbConfig struct {
	db      *sql.DB
	cadence CadenceSource
	now     func() time.Time
	// owned is the generation of each device's tenure this process holds
	// (MIKROTIK_NMS_TENURE=enforce): only the devices it owns are listed,
	// each with its generation. nil = every device, generation 0.
	owned func(deviceID string) int64
}

// Devices lists the devices with each one's cadence and pause as of now.
func (c *dbConfig) Devices() ([]edgeproto.DeviceSpec, error) {
	devices, err := queries.ListDevices(c.db)
	if err != nil {
		return nil, err
	}
	now := c.now()
	specs := make([]edgeproto.DeviceSpec, 0, len(devices))
	for _, dev := range devices {
		spec := deviceSpec(dev, c.cadence, now)
		if c.owned != nil {
			if spec.OwnerGen = c.owned(dev.ID); spec.OwnerGen == 0 {
				continue // not this process's: another owner reads it, or nobody
			}
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

// dialRevSalt makes dialRev's values useless outside this process: the login
// is one of the things they are made of.
var dialRevSalt = func() []byte {
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		panic("poller: no random salt: " + err.Error())
	}
	return salt
}()

// dialRev is edgeproto.DeviceSpec.DialRev of dev: a value that changes when
// any of what its sessions are dialled with does (DialTarget and the login).
func dialRev(dev queries.Device) string {
	h := sha256.New()
	h.Write(dialRevSalt)
	for _, part := range []string{dev.Address, strconv.Itoa(dev.APIPort), strconv.FormatBool(dev.UseTLS), dev.PinCertSHA256,
		dev.Username, dev.PasswordEnc} {
		h.Write([]byte(strconv.Itoa(len(part)) + ":" + part))
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// deviceSpec is dev as the seams describe it at now: its cadence per tier
// and its pause as cadence judges them (CadenceSource.Interval, .Paused).
func deviceSpec(dev queries.Device, cadence CadenceSource, now time.Time) edgeproto.DeviceSpec {
	spec := edgeproto.DeviceSpec{
		ID:      dev.ID,
		Name:    nonempty(dev.Identity, dev.Address),
		Address: dev.Address,
		APIPort: dev.APIPort,
		DialRev: dialRev(dev),
		Version: dev.ROSVersion,
		Online:  dev.Status == "online",
		Status:  dev.Status,
		Paused:  cadence.Paused(dev, now),
		Class:   devclass.Class(dev.DeviceClass),
		// The budget class as the live view and the audit pace by it.
		BudgetClass:  liveClassOf(&dev),
		Board:        dev.Board,
		Architecture: dev.Architecture,
		Username:     dev.Username,
		// HasDetails as the liveness check judged it: board and version.
		HasDetails: dev.Board != "" && dev.ROSVersion != "",
		Cadence:    make(map[devclass.Tier]time.Duration),
		Protect:    protectOf(cadence, dev, now),
	}
	if dev.CPUMHzMax != nil {
		spec.CPUMHzMax = *dev.CPUMHzMax
	}
	if dev.MemoryTotal != nil {
		spec.MemoryTotal = *dev.MemoryTotal
	}
	if spec.Paused && dev.PollingPausedUntil != nil {
		spec.PausedUntil = dev.PollingPausedUntil.UTC()
	}
	for _, tier := range devclass.Tiers() {
		if iv := cadence.Interval(dev, tier, now); iv > 0 {
			spec.Cadence[tier] = iv
		}
	}
	return spec
}

// Setting is the stored value of key, "" when there is none or it cannot be
// read — the row, also for a key an environment variable fixes
// (edgeproto.ConfigSource.Setting).
func (c *dbConfig) Setting(key string) string {
	if c.db == nil {
		return ""
	}
	v, err := queries.GetSetting(c.db, key)
	if err != nil {
		return ""
	}
	return v
}

// LookupSetting is the stored value of key and whether there is one; false
// also when it cannot be read.
func (c *dbConfig) LookupSetting(key string) (string, bool) {
	if c.db == nil {
		return "", false
	}
	v, err := queries.GetSetting(c.db, key)
	if err != nil {
		return "", false
	}
	return v, true
}

// storedState is the monolith's edgeproto.StateSource: what the network-health
// detectors and the wifi tracker resume from, read from the tables the apply
// half writes — interface_state, bridge_status, interfaces and wifi_history.
// On the edge (M2) the collect half keeps it in its own state.db (design
// 4.12).
type storedState struct {
	db *sql.DB
}

// PortStates are the interface_state rows.
func (s storedState) PortStates() ([]edgeproto.PortState, error) {
	rows, err := queries.ListInterfaceStates(s.db)
	if err != nil {
		return nil, err
	}
	out := make([]edgeproto.PortState, 0, len(rows))
	for _, r := range rows {
		out = append(out, edgeproto.PortState{
			DeviceID: r.DeviceID, Interface: r.InterfaceName, Running: r.Running, Disabled: r.Disabled,
			LastLinkUp: r.LastLinkUp, LastLinkDown: r.LastLinkDown, LoopProtectStatus: r.LoopProtectStatus,
		})
	}
	return out, nil
}

// STPBridges are the bridge_status rows whose protocol is stp, rstp or mstp.
func (s storedState) STPBridges() ([]edgeproto.BridgeKey, error) {
	rows, err := queries.ListBridgeStatus(s.db)
	if err != nil {
		return nil, err
	}
	var out []edgeproto.BridgeKey
	for _, b := range rows {
		switch strings.ToLower(b.Protocol) {
		case "stp", "rstp", "mstp":
			out = append(out, edgeproto.BridgeKey{DeviceID: b.DeviceID, Bridge: b.BridgeName})
		}
	}
	return out, nil
}

// InterfaceTypes are the device's interfaces rows: name → type.
func (s storedState) InterfaceTypes(deviceID string) (map[string]string, error) {
	rows, err := queries.ListInterfacesByDevice(s.db, deviceID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		out[r.Name] = r.Type
	}
	return out, nil
}

// WifiClients are the wireless clients wifi_history last placed on an access
// point (queries.GetWifiClientsCurrentAP).
func (s storedState) WifiClients() ([]edgeproto.WifiClientPosition, error) {
	rows, err := queries.GetWifiClientsCurrentAP(s.db)
	if err != nil {
		return nil, err
	}
	out := make([]edgeproto.WifiClientPosition, 0, len(rows))
	for _, r := range rows {
		out = append(out, edgeproto.WifiClientPosition{MAC: r.MACAddress, AP: r.APName, ControllerID: r.ControllerID})
	}
	return out, nil
}

// useTenure puts m's seams under ownership tenure (MIKROTIK_NMS_TENURE=
// enforce): the device list holds only the devices this process (the
// pseudo-edge local) owns, each observation is stamped with its device's
// generation, and the sink quarantines what is not this process's to write.
// Call before any loop is built.
func (m *Manager) useTenure() {
	t := ingest.NewTenures(m.db, queries.EdgeLocal)
	if c, ok := m.seams.Config.(*dbConfig); ok {
		c.owned = t.Generation
	}
	var publisher ingest.Publisher
	if m.hub != nil {
		publisher = m.hub
	}
	sink := ingest.NewSink(m.db, publisher)
	sink.UseFence(t)
	sink.UseSemantics(ingestSemantics(m.cfg))
	m.seams.Sink = ownerStamp{inner: sink, gen: t.Generation}
}

// ownerStamp is a Sink that stamps each observation read from a device with
// the generation of the device's tenure the sender holds (OwnerGen) when
// the collect half left it 0 — the generation the fence then checks. It
// stamps at Emit, as the edges' outbox will: a release stops the reads
// before it completes, so what is emitted after it carries no generation of
// the device and is fenced.
type ownerStamp struct {
	inner edgeproto.Sink
	gen   func(deviceID string) int64
}

func (s ownerStamp) Emit(ctx context.Context, tx edgeproto.StateTx, obs ...edgeproto.Observation) error {
	stamped := make([]edgeproto.Observation, len(obs))
	for i, o := range obs {
		if o.OwnerGen == 0 && edgeproto.ScopeOf(o.Kind) == edgeproto.ScopeDevice {
			o.OwnerGen = s.gen(o.Subject)
		}
		stamped[i] = o
	}
	return s.inner.Emit(ctx, tx, stamped...)
}

func (s ownerStamp) Live(o edgeproto.Observation) { s.inner.Live(o) }

// seamsFor are seamsAt(p) for a loop that also opens sessions of its own
// (Dedicated) for slow reads of kind: with the scheduler on, each such
// session is reserved in its slow lane first (its limits, protect mode).
func (m *Manager) seamsFor(p devsched.Priority, kind devsched.SlowKind) Seams {
	s := m.seamsAt(p)
	if m.sched != nil {
		s.Dedicated = m.sched.Dedicated(s.Dedicated, kind)
	}
	return s
}

// SlowHold is a slow-lane reservation as the code outside the loops holds it
// (a *devsched.Hold): the device takes no other slow session until Release;
// Session charges one more session opened under it — the reservation stands
// for the first.
type SlowHold interface {
	Session()
	Release()
}

// SlowLane reserves the slow lane of a device for the code that opens the
// session itself — the API's run-now traceroute and speed test, an admin's
// firmware action; the error is the refusal (*devsched.BusyError,
// *devsched.ProtectedError).
type SlowLane func(deviceID string, kind devsched.SlowKind) (SlowHold, error)

// OpenLane is the slow lane without a scheduler: it lets everything through
// and charges nothing.
func OpenLane(string, devsched.SlowKind) (SlowHold, error) { return openHold{}, nil }

type openHold struct{}

func (openHold) Session() {}
func (openHold) Release() {}

// Slow is the scheduler's slow lane; with the scheduler off, OpenLane.
func (m *Manager) Slow() SlowLane {
	if m.sched == nil {
		return OpenLane
	}
	return func(deviceID string, kind devsched.SlowKind) (SlowHold, error) {
		h, err := m.sched.Hold(deviceID, kind)
		if err != nil {
			return nil, err // not a nil *devsched.Hold in the interface
		}
		return h, nil
	}
}

// SessionTurn makes a session an admin's action opened to a device itself —
// the address-move verification's, dialled at the proposed address — one turn
// of that device's work: with the per-device scheduler on its commands wait
// for the device's worker at a priority and count against its budget (a
// refusal is devsched.IsRefusal); with it off the session is returned as it
// is. ctx bounds the turn.
type SessionTurn func(ctx context.Context, deviceID string, run routeros.Runner) routeros.Runner

// Turn is the session turn at priority p.
func (m *Manager) Turn(p devsched.Priority) SessionTurn {
	if m.sched == nil {
		return func(_ context.Context, _ string, run routeros.Runner) routeros.Runner { return run }
	}
	return func(ctx context.Context, deviceID string, run routeros.Runner) routeros.Runner {
		return m.sched.Turn(ctx, deviceID, p, run)
	}
}

// Scheduling is the per-device scheduler as the API reaches it: Link for an
// on-demand read on the pooled session and Turn for a session an action
// opened itself, both at interactive priority, and Slow for the sessions of
// the slow lane. The zero value is no scheduler at all (tests).
type Scheduling struct {
	Link DeviceLink
	Slow SlowLane
	Turn SessionTurn
}

// Scheduling is m's scheduler for the API (the same links with the scheduler
// off, minus its limits).
func (m *Manager) Scheduling() Scheduling {
	return Scheduling{Link: m.Link(devsched.Interactive), Slow: m.Slow(), Turn: m.Turn(devsched.Interactive)}
}

// DeviceLink is a device's link for the code that is no collect half — the
// API's on-demand reads, the live streams, the on-demand client refresh, the
// flow collector's reads: the per-device scheduler's at a priority when it
// is on (MIKROTIK_NMS_DEVSCHED=on), the pooled session otherwise. nil = no
// session now. ctx bounds the reads of the turn.
type DeviceLink func(ctx context.Context, deviceID string) routeros.Runner

// Link is the device link at priority p (Manager.seamsAt's Exec).
func (m *Manager) Link(p devsched.Priority) DeviceLink {
	exec := m.seamsAt(p).Exec
	return func(ctx context.Context, deviceID string) routeros.Runner {
		return exec.Device(ctx, deviceID)
	}
}

// seamsAt are m's seams for a poller whose reads run at priority p: with the
// per-device scheduler on (MIKROTIK_NMS_DEVSCHED=on), every command of its
// Exec and Connect links waits for the device's worker at p; with it off they
// are m's seams unchanged. The other seams carry no device command
// (Dedicated, the speed tests' and traceroutes' own sessions, joins the
// scheduler's slow lane later).
func (m *Manager) seamsAt(p devsched.Priority) Seams {
	s := m.seams
	if m.sched != nil {
		s.Exec = m.sched.Exec(s.Exec, p)
		s.Connect = m.sched.Connect(s.Connect, p)
	}
	return s
}

// schedDevices is what the per-device scheduler needs to know of each device:
// the class it is budgeted as (DeviceSpec.BudgetClass: C1 on the light
// profile or unprobed, a gentler override), its total memory (protect mode's
// memory signal) and its name (the protect-mode log lines), from config's
// device list, read at most every schedDevicesTTL.
type schedDevices struct {
	config edgeproto.ConfigSource
	now    func() time.Time

	mu      sync.Mutex
	devices map[string]edgeproto.DeviceSpec
	at      time.Time
}

// schedDevicesTTL is how long a read of the device list stands: a class
// change, an override or the light profile reaches the budget within it.
const schedDevicesTTL = 30 * time.Second

// spec is deviceID's spec as last listed; ok is false for a device the list
// does not have (or while it cannot be read).
func (b *schedDevices) spec(deviceID string) (edgeproto.DeviceSpec, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if b.devices == nil || now.Sub(b.at) >= schedDevicesTTL || now.Before(b.at) {
		devices, err := b.config.Devices()
		if err == nil {
			b.devices = make(map[string]edgeproto.DeviceSpec, len(devices))
			for _, d := range devices {
				b.devices[d.ID] = d
			}
			b.at = now
		} else if b.devices == nil {
			log.Printf("devsched: list the devices: %v", err)
		}
	}
	d, ok := b.devices[deviceID]
	return d, ok
}

// Of is deviceID's budget class; C1 for a device the list does not have, or
// while the list cannot be read.
func (b *schedDevices) Of(deviceID string) devclass.Class {
	if d, ok := b.spec(deviceID); ok {
		return d.BudgetClass.Budgeted()
	}
	return devclass.C1
}

// name is what the log calls deviceID.
func (b *schedDevices) name(deviceID string) string {
	if d, ok := b.spec(deviceID); ok && d.Name != "" {
		return d.Name
	}
	return deviceID
}

// protectSamples is the CPU sampler's SampleRecorder with every quiet-window
// sample also told to the per-device scheduler: protect mode's CPU and
// memory signals.
type protectSamples struct {
	SampleRecorder
	sched   *devsched.Scheduler
	devices *schedDevices
}

// AddSample records the sample and hands it to the scheduler.
func (p protectSamples) AddSample(deviceID string, t time.Time, s routeros.LoadSample) {
	p.SampleRecorder.AddSample(deviceID, t, s)
	var total int64
	if d, ok := p.devices.spec(deviceID); ok {
		total = d.MemoryTotal
	}
	p.sched.NoteSample(deviceID, t, s.CPULoad, s.FreeMemory, total, s.HasFreeMemory)
}

// protectTransitions is the scheduler's transition hook: the device-minutes
// carry the level (rec), and every change is logged.
func protectTransitions(rec interface {
	NoteProtect(deviceID string, level devclass.ProtectLevel, t time.Time)
}, devices *schedDevices) devsched.Transition {
	return func(deviceID string, from, to devclass.Protect, at time.Time) {
		rec.NoteProtect(deviceID, to.Level, at)
		name := devices.name(deviceID)
		switch {
		case to.Level > from.Level:
			log.Printf("devsched: %s enters protect %s: %s", name, to.Level, to.Reason)
		case to.Level == devclass.ProtectNone:
			log.Printf("devsched: %s leaves protect %s after %s; its reads get their cadence back group by group, one every %s",
				name, from.Level, at.Sub(from.Since).Round(time.Second), devclass.ProtectRestoreStep)
		default:
			log.Printf("devsched: %s steps down to protect %s: %s", name, to.Level, to.Reason)
		}
	}
}

// externalLeases is the client discovery's external lease source in the
// monolith: the Kea Control Agents and OPNsense instances app_settings name.
func (m *Manager) externalLeases() []leasesource.Lease {
	return leasesource.FromSettings(m.db)
}

// hostsSeams are s as the hosts reads use them. Those are reads of the
// port-stats collector: every command of a turn counts against its device
// there, as the collector's own do (DeviceIfaces.CommandsLastMinute).
func hostsSeams(s Seams, ports *PortStatsCollector) Seams {
	s.Exec = countingExec{exec: s.Exec, ports: ports}
	return s
}

// countingExec is exec with every command of its links counted by ports.
type countingExec struct {
	exec  routeros.DeviceExec
	ports *PortStatsCollector
}

// Device returns exec's link for deviceID, counting what runs on it; nil when
// exec has none.
func (e countingExec) Device(ctx context.Context, deviceID string) routeros.Runner {
	run := e.exec.Device(ctx, deviceID)
	if run == nil {
		return nil
	}
	return e.ports.counting(deviceID, run)
}

// closePooledSession ends a device's pooled session, which the hosts reads and
// the CPU sampler do after a panic in a read of it; the pool keeps the dial
// parameters and dials the device again on a later use.
func closePooledSession(pool *routeros.Pool) func(deviceID string) {
	return func(deviceID string) {
		if pool != nil {
			pool.Close(deviceID)
		}
	}
}

// resetPoolBackoff ends a device's reconnect backoff in the pool, which the
// liveness check does when a device it had reported down answers again.
func resetPoolBackoff(pool *routeros.Pool) func(deviceID string) {
	return func(deviceID string) {
		if pool != nil {
			pool.ResetBackoff(deviceID)
		}
	}
}

// SpeedTests lists the enabled speed_tests, the oldest first.
func (c *dbConfig) SpeedTests() ([]edgeproto.SpeedTestSpec, error) {
	tests, err := queries.ListEnabledSpeedTests(c.db)
	if err != nil {
		return nil, err
	}
	specs := make([]edgeproto.SpeedTestSpec, 0, len(tests))
	for _, t := range tests {
		specs = append(specs, speedTestSpec(t))
	}
	return specs, nil
}

func speedTestSpec(t queries.SpeedTest) edgeproto.SpeedTestSpec {
	return edgeproto.SpeedTestSpec{ID: t.ID, DeviceID: t.DeviceID, URL: t.URL, SrcAddress: t.SrcAddress}
}

// storedLoginDial is the monolith's routeros.DedicatedExec: a one-shot
// session (routeros.DialOnce: the same policy, deadlines and pins as the
// pool's) dialled with the device's row and stored login.
type storedLoginDial struct {
	db *sql.DB
}

// Dedicated dials deviceID. A device whose row is gone, or a dial or login
// that fails, is the error.
func (d storedLoginDial) Dedicated(_ context.Context, deviceID string, timeout time.Duration) (routeros.Runner, func(), error) {
	dev, err := queries.GetDevice(d.db, deviceID)
	if err != nil {
		return nil, nil, errors.New("device no longer exists")
	}
	client, err := routeros.DialOnce(DialTarget(*dev), dev.Username, dev.PasswordEnc)
	if err != nil {
		return nil, nil, err
	}
	return routeros.OnceRunner{Client: client, Timeout: timeout}, func() { _ = client.Close() }, nil
}

// storedLoginConnect is the monolith's routeros.DeviceConnect: the device's
// pooled session, dialled with its row and stored login when the pool has
// none (Pool.EnsureConnection: the policy, deadlines, pins and backoff every
// session has).
type storedLoginConnect struct {
	db   *sql.DB
	pool *routeros.Pool
}

// Connect returns deviceID's pooled session. A device whose row is gone, or
// a dial or login that fails, is the error.
func (c storedLoginConnect) Connect(_ context.Context, deviceID string) (routeros.Runner, error) {
	dev, err := queries.GetDevice(c.db, deviceID)
	if err != nil {
		return nil, errors.New("device no longer exists")
	}
	client, err := c.pool.EnsureConnection(dev.ID, DialTarget(*dev), dev.Username, dev.PasswordEnc)
	if err != nil {
		return nil, err
	}
	return routeros.ClientRunner{Client: client}, nil
}

// storedAddressReach is the monolith's routeros.DeviceReach: a TCP connect
// (routeros.Ping, through the dial policy) to the address and API port of
// the device's row.
type storedAddressReach struct {
	db *sql.DB
}

// Reach connects to deviceID's API port. A device whose row is gone is the
// error.
func (r storedAddressReach) Reach(_ context.Context, deviceID string, timeout time.Duration) error {
	dev, err := queries.GetDevice(r.db, deviceID)
	if err != nil {
		return errors.New("device no longer exists")
	}
	return routeros.Ping(dev.Address, dev.APIPort, timeout)
}

// applyNow applies obs as the monolith's Sink does — in one transaction,
// then its notices published on hub (nil: none), under ingest semantics v2
// or v1 — for a read made outside the loops: an admin's firmware action
// re-reads the firmware on its own session (FirmwareChecker.RecordDevice).
// It is not fenced by ownership (MIKROTIK_NMS_TENURE): the admin's action
// reads the device itself.
func applyNow(db *sql.DB, hub *ws.Hub, ingestV2, outbox bool, obs ...edgeproto.Observation) error {
	var publisher ingest.Publisher
	if hub != nil {
		publisher = hub // a nil *ws.Hub would not be a nil Publisher
	}
	sink := ingest.NewSink(db, publisher)
	if ingestV2 {
		sink.UseSemantics(ingest.V2)
	}
	if outbox {
		// Central is to learn of this read as of the loops' (useOutbox).
		sink.UseOutbox(time.Now)
	}
	return sink.Emit(context.Background(), nil, obs...)
}

// told keeps what a sink publishes — the rows its apply functions stored —
// and passes it on.
type told struct {
	next ingest.Publisher
	rows []any
}

func (t *told) Publish(topic string, data any) {
	t.rows = append(t.rows, data)
	if t.next != nil {
		t.next.Publish(topic, data)
	}
}

// recordNow stores what an on-demand action of the API measured — a ping, a
// traceroute, a speed test run now — as the loops' own are stored: one
// observation applied by ingest, so that it is kept for central where this
// instance keeps an outbox (the same transaction as its row) and told to
// the browsers once committed. It returns the stored row its notice
// carries. Like applyNow it is not fenced by ownership: the admin's action
// measured it here.
func recordNow(db *sql.DB, hub *ws.Hub, cfg *config.Config, o edgeproto.Observation) (any, error) {
	keep := &told{}
	if hub != nil {
		keep.next = hub // a nil *ws.Hub would not be a nil Publisher
	}
	sink := ingest.NewSink(db, keep)
	sink.UseSemantics(ingestSemantics(cfg))
	if cfg != nil && cfg.EdgeOutboxEnabled() {
		sink.UseOutbox(time.Now)
	}
	if err := sink.Emit(context.Background(), nil, o); err != nil {
		return nil, err
	}
	if len(keep.rows) != 1 {
		return nil, fmt.Errorf("%s of %s: %d rows were stored, want one", o.Kind, o.Subject, len(keep.rows))
	}
	return keep.rows[0], nil
}

// StorePingSample stores the sample of a probe the API ran now, measured at
// at, the way a scheduled probe's is stored (recordNow: ingest's
// ApplyProbePing, the outbox, connectivity.sample) and returns it as
// stored, id and time included.
func StorePingSample(db *sql.DB, hub *ws.Hub, cfg *config.Config, s *queries.PingSample, at time.Time) (*queries.PingSample, error) {
	body := edgeproto.ProbePing{
		FromHost: s.ProbeFrom == queries.ProbeFromHost, DeviceID: s.DeviceID, Address: s.Address,
		Sent: s.Sent, Received: s.Received, LossPct: s.LossPct,
		RTTMinMs: s.RTTMinMs, RTTAvgMs: s.RTTAvgMs, RTTMaxMs: s.RTTMaxMs, JitterMs: s.JitterMs, Error: s.Error,
	}
	if s.AwaySince != nil {
		body.AwaySince = *s.AwaySince
	}
	row, err := recordNow(db, hub, cfg, edgeproto.Observation{Kind: edgeproto.KindProbePing, Subject: s.TargetID, ObservedAt: at, Body: body})
	if err != nil {
		return nil, err
	}
	stored, ok := row.(*queries.PingSample)
	if !ok {
		return nil, fmt.Errorf("a ping sample was stored as %T", row)
	}
	return stored, nil
}

// StoreTracerouteRun is StorePingSample for a traceroute the API ran now
// (ApplyTracerouteRun, connectivity.traceroute).
func StoreTracerouteRun(db *sql.DB, hub *ws.Hub, cfg *config.Config, r *queries.TracerouteRun, at time.Time) (*queries.TracerouteRun, error) {
	body := edgeproto.TracerouteRun{FromHost: r.ProbeFrom == queries.ProbeFromHost, DeviceID: r.DeviceID,
		Address: r.Address, Hops: r.Hops, Error: r.Error}
	row, err := recordNow(db, hub, cfg, edgeproto.Observation{Kind: edgeproto.KindTracerouteRun, Subject: r.TargetID, ObservedAt: at, Body: body})
	if err != nil {
		return nil, err
	}
	stored, ok := row.(*queries.TracerouteRun)
	if !ok {
		return nil, fmt.Errorf("a traceroute was stored as %T", row)
	}
	return stored, nil
}

// StoreSpeedSample is StorePingSample for a speed test the API ran now
// (ApplySpeedTestRun, connectivity.speed): at is when the run ended, and
// the sample's time.
func StoreSpeedSample(db *sql.DB, hub *ws.Hub, cfg *config.Config, s *queries.SpeedSample, at time.Time) (*queries.SpeedSample, error) {
	body := edgeproto.SpeedTestRun{DeviceID: s.DeviceID, Mbps: s.Mbps, Bytes: s.Bytes, DurationMs: s.DurationMs, Error: s.Error}
	row, err := recordNow(db, hub, cfg, edgeproto.Observation{Kind: edgeproto.KindSpeedTestRun, Subject: s.TestID, ObservedAt: at, Body: body})
	if err != nil {
		return nil, err
	}
	stored, ok := row.(*queries.SpeedSample)
	if !ok {
		return nil, fmt.Errorf("a speed sample was stored as %T", row)
	}
	return stored, nil
}

// newEpoch names a new outbox: 16 random bytes in hex.
func newEpoch() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("poller: no random epoch: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// useOutbox makes the loops' sink keep what it is emitted for central
// (MIKROTIK_NMS_EDGE_OUTBOX=on): the outbox is made this edge's
// (queries.EnsureOutbox — a first use, or a database that came from another
// edge, starts a new epoch) and every Emit appends to it in its own
// transaction. Call after the sink is in place (useTenure replaces it).
func (m *Manager) useOutbox() {
	meta, err := queries.EnsureOutbox(m.db, m.cfg.EdgeID, newEpoch)
	if err != nil {
		// Keeping nothing would lose records without a word; a sink that
		// cannot append fails its Emits instead, which is loud.
		log.Printf("poller: edge outbox: %v", err)
	} else {
		log.Printf("poller: keeping what is read for central: edge %s, outbox epoch %s, confirmed up to %d",
			meta.EdgeID, meta.Epoch, meta.AckedSeq)
	}
	// Each start numbers from the clock on (the wall clock, whatever the
	// loops run on): a database restored from a backup must not give out
	// again the numbers it gave out after the backup, which central holds.
	if err := queries.AdvanceOutbox(m.db, time.Now().UnixMicro()); err != nil {
		log.Printf("poller: edge outbox: move the numbering past the clock: %v — a database restored from a backup "+
			"could number records as central already has others", err)
	}
	switch sink := m.seams.Sink.(type) {
	case *ingest.Sink:
		sink.UseOutbox(m.clock)
	case ownerStamp:
		if inner, ok := sink.inner.(*ingest.Sink); ok {
			inner.UseOutbox(m.clock)
		}
	}
}

// ingestSemantics is how cfg has ingest stamp its rows
// (MIKROTIK_NMS_INGEST_SEMANTICS; nil: v1).
func ingestSemantics(cfg *config.Config) ingest.Semantics {
	if cfg != nil && cfg.IngestV2() {
		return ingest.V2
	}
	return ingest.V1
}

// useIngestSemantics makes the loops' sink stamp the rows it applies as the
// manager's config says.
func (m *Manager) useIngestSemantics() {
	if s, ok := m.seams.Sink.(*ingest.Sink); ok {
		s.UseSemantics(ingestSemantics(m.cfg))
	}
}

// RunSpeedTest runs test now, for the API's run-now: measured exactly as the
// scheduled loop measures it (measureSpeed), on a session of its own. The
// caller stores and publishes the sample.
func RunSpeedTest(db *sql.DB, test queries.SpeedTest) *queries.SpeedSample {
	var spec *edgeproto.DeviceSpec
	if dev, err := queries.GetDevice(db, test.DeviceID); err == nil {
		s := deviceSpec(*dev, newFleetCadence(db), time.Now())
		spec = &s
	}
	run, _ := measureSpeed(context.Background(), storedLoginDial{db: db}, speedTestSpec(test), spec) // no slow lane here: the API reserved it
	return ingest.SpeedSample(test.ID, run, time.Time{})
}

// Probes lists the enabled ping targets, the oldest first, each resolved as
// the connectivity loop always resolved them at the start of its pass: a
// watch's client judged present or away (LoadPresence, on the loops' clock
// and cadence), its address taken from the client cache and cached in its
// row for the UI, and — when it pings from a device — its probing device
// chosen (queries.ResolveClientProbe). A watch whose client's address is
// another client's now is resolved no further.
func (c *dbConfig) Probes() ([]edgeproto.ProbeSpec, error) {
	targets, err := queries.ListEnabledPingTargets(c.db)
	if err != nil {
		return nil, err
	}
	presence := c.watchPresence(targets)
	specs := make([]edgeproto.ProbeSpec, 0, len(targets))
	for _, t := range targets {
		specs = append(specs, c.probeSpec(t, presence))
	}
	return specs, nil
}

// watchPresence is the judgement a pass's watches go by: nil without a watch
// to judge, or when it cannot be read — every watch is then pinged.
func (c *dbConfig) watchPresence(targets []queries.PingTarget) *Presence {
	for _, t := range targets {
		if t.Kind != "client" {
			continue
		}
		p, err := LoadPresence(c.db, c.cadence, c.now())
		if err != nil {
			log.Printf("connectivity: client presence: %v", err)
		}
		return p
	}
	return nil
}

// probeSpec resolves t for a probe pass (Probes).
func (c *dbConfig) probeSpec(t queries.PingTarget, presence *Presence) edgeproto.ProbeSpec {
	spec := edgeproto.ProbeSpec{
		TargetID: t.ID, Watch: t.Kind == "client", FromHost: t.EffectiveProbeFrom() == queries.ProbeFromHost,
		SrcAddress: t.SrcAddress, SrcInterface: t.SrcInterface,
	}
	if !spec.Watch {
		spec.Address = t.Address
		if !spec.FromHost {
			spec.DeviceID = t.DeviceID
		}
		return spec
	}
	spec.MAC = strings.ToUpper(t.MACAddress)
	absence := watchAbsence(c.db, t, presence)
	spec.AwaySince = absence.Since
	if absence.Reused {
		spec.AddressReused, spec.Address = true, absence.Address
		return spec
	}
	var address, reason string
	if spec.FromHost {
		address, _, reason = queries.ResolveClientAddress(c.db, &t)
	} else {
		spec.DeviceID, address, _, reason = queries.ResolveClientProbe(c.db, &t)
	}
	if address != "" && address != t.Address {
		// Cache the freshly-resolved IP for the UI.
		if err := queries.UpdatePingTargetAddress(c.db, t.ID, address); err != nil {
			log.Printf("connectivity: cache the address of watch %s: %v", t.ID, err)
		}
	}
	spec.Address, spec.Unresolved = address, reason
	return spec
}

// watchAbsence is the absence a watch t's probe goes by: none for a client
// the cache does not know (the resolver records why).
func watchAbsence(db *sql.DB, t queries.PingTarget, presence *Presence) Absence {
	lookup, err := queries.GetMACLookup(db, t.MACAddress)
	if err != nil {
		return Absence{}
	}
	return presence.WatchAbsence(db, lookup)
}

// HostPingSample runs one burst from the host to address, for t, as the
// scheduled loop does (pingFromHost), for the API's run-now. The sample is
// never nil unless ctx was cancelled (shutdown, a client gone): the
// statistics, or — sent 0 — the error that kept the burst from running:
// polling off, outside MIKROTIK_NMS_PROBE_CIDRS, not permitted (with the
// fix), an unresolvable name, no route. No device is used, whatever the
// error. err is the prober's, for the API's mapping. The caller marks an
// away client's sample, stores and publishes it.
func HostPingSample(ctx context.Context, p HostProber, t queries.PingTarget, address string, count int) (*queries.PingSample, error) {
	s, err := pingFromHost(ctx, p, address, count)
	if s == nil {
		return nil, err
	}
	return ingest.PingSample(t.ID, *s), err
}

// HostTracerouteRun traces the path to t.Address from the host, as the
// scheduled loop does (traceFromHost), for the API's run-now: the same
// vantage point as its pings. The run is nil only when ctx was cancelled; an
// error is stored in the run, with no hops. The caller stores and publishes
// it.
func HostTracerouteRun(ctx context.Context, p HostProber, t queries.PingTarget) (*queries.TracerouteRun, error) {
	run, err := traceFromHost(ctx, p, t.Address)
	if run == nil {
		return nil, err
	}
	return ingest.TracerouteRun(t.ID, *run), err
}
