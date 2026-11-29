package poller

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/ingest"
	"github.com/mikrotik-nms/backend/internal/leasesource"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// Seams are what a poller split into its collect half is built on (design
// 3.5, the M1 series converts one poller at a time): where it learns what to
// read (Config), how it reaches a device (Exec, or Dedicated for a read too
// long for the shared session), and where what it saw goes (Sink). Its
// collect half holds neither the database nor the pool (internal/fences,
// which list what it may hold). The manager builds the monolith's seams once.
type Seams struct {
	Config    edgeproto.ConfigSource
	Exec      routeros.DeviceExec
	Dedicated routeros.DedicatedExec
	Sink      edgeproto.Sink
}

// monolithSeams are the seams over the paths the pollers always took: the
// device table, the settings, the speed tests and cadence for Config; the
// pooled sessions for Exec; a one-shot dial with the stored login for
// Dedicated; ingest, applying every Emit in one transaction and then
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
		Dedicated: storedLoginDial{db: db},
		Sink:      ingest.NewSink(db, publisher),
	}
}

// dbConfig is the monolith's edgeproto.ConfigSource: the device table, the
// app settings and the cadence every loop shares, read at each call.
type dbConfig struct {
	db      *sql.DB
	cadence CadenceSource
	now     func() time.Time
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
		specs = append(specs, deviceSpec(dev, c.cadence, now))
	}
	return specs, nil
}

// deviceSpec is dev as the seams describe it at now: its cadence per tier
// and its pause as cadence judges them (CadenceSource.Interval, .Paused).
func deviceSpec(dev queries.Device, cadence CadenceSource, now time.Time) edgeproto.DeviceSpec {
	spec := edgeproto.DeviceSpec{
		ID:      dev.ID,
		Name:    nonempty(dev.Identity, dev.Address),
		Online:  dev.Status == "online",
		Status:  dev.Status,
		Paused:  cadence.Paused(dev, now),
		Cadence: make(map[devclass.Tier]time.Duration),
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
	return countingRunner{c: e.ports, deviceID: deviceID, inner: run}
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

// RunSpeedTest runs test now, for the API's run-now: measured exactly as the
// scheduled loop measures it (measureSpeed), on a session of its own. The
// caller stores and publishes the sample.
func RunSpeedTest(db *sql.DB, test queries.SpeedTest) *queries.SpeedSample {
	var spec *edgeproto.DeviceSpec
	if dev, err := queries.GetDevice(db, test.DeviceID); err == nil {
		s := deviceSpec(*dev, newFleetCadence(db), time.Now())
		spec = &s
	}
	run := measureSpeed(context.Background(), storedLoginDial{db: db}, speedTestSpec(test), spec)
	return ingest.SpeedSample(test.ID, run, time.Time{})
}
