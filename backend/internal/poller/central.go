package poller

import (
	"log"
	"time"

	"github.com/mikrotik-nms/backend/internal/centraljobs"
	"github.com/mikrotik-nms/backend/internal/devclass"
)

const (
	// topologyFirstRun is when the first topology pass runs after the start
	// with polling off — the topology loop's own start delay.
	topologyFirstRun = 5 * time.Second
	// retentionFallback is the retention period when
	// MIKROTIK_NMS_RETENTION_INTERVAL is not one: the configuration's
	// default.
	retentionFallback = time.Hour
)

// wireCentralJobs builds the scheduler of the jobs that need no device or UDP
// I/O (internal/centraljobs) and registers them: the hourly port and
// device-hour rollup, retention, the topology pass and — on an instance that
// polls — the network-health prune and the flow-export CPU watch. Start runs it on every instance. With
// polling on, the loops whose reads a job follows drive it — the port-stats
// flush the rollup, the topology loop the topology pass — so
// each runs exactly where it ran before it moved, and the counters loop
// waits for the rollup's catch-up before its first cycle, as it did when the
// catch-up was its own; with polling off the scheduler runs both on its own
// clock, the topology pass no more often than the topology loop's tick would.
// Retention is on the scheduler's clock either way. The network-health prune
// is driven by the network-health loop, and only exists where it runs: it
// takes a row as gone when its device's reads stopped refreshing it, and with
// polling off nothing refreshes any.
func (m *Manager) wireCentralJobs() {
	driven := m.cfg.PollersEnabled()

	m.rollup = centraljobs.NewPortRollup(m.db)
	// The minutes are final as far as this instance's collector flushed
	// them; zero (polling off: it never runs) leaves it to the clock.
	m.rollup.UseFinal(m.portStats.FlushedThrough)

	// A period that is none would stop retention without a word on the
	// instance with the least disk to spare: the default instead.
	retention := m.cfg.RetentionInterval
	if retention <= 0 {
		log.Printf("poller: MIKROTIK_NMS_RETENTION_INTERVAL %v is not a period: retention runs every %v", retention, retentionFallback)
		retention = retentionFallback
	}

	m.jobs = centraljobs.New(centraljobs.Always, m.clock)
	m.jobs.Add(m.rollup.Job(driven))
	m.jobs.Add(centraljobs.Job{
		Name:  centraljobs.JobRetention,
		Run:   m.retentionPass,
		First: retention,
		Every: func(time.Time) time.Duration { return retention },
	})
	m.jobs.Add(centraljobs.Job{
		Name:  centraljobs.JobTopology,
		Run:   m.topologyPass,
		First: topologyFirstRun,
		// The topology floor (MIKROTIK_NMS_TOPOLOGY_INTERVAL counts as set,
		// unclamped), but never below the tick that bounds the topology loop
		// with polling on.
		Every:  func(now time.Time) time.Duration { return max(m.floorOf(devclass.TierNeighbors, now), pollerTick) },
		Driven: driven,
	})

	if driven {
		m.healthPrune = newHealthPrune(m.db, m.cadence, m.healthFloor)
		m.jobs.Add(centraljobs.Job{
			Name:   centraljobs.JobNetworkHealthPrune,
			Run:    m.healthPrune.run,
			Driven: true,
		})
		// The CPU watch of an accepted flow exporter (G6): the accepts come
		// from this instance's flow collector, which binds only here.
		m.jobs.Add(centraljobs.Job{
			Name:  centraljobs.JobFlowExportWatch,
			Run:   m.flowWatch.run,
			First: flowWatchFirst,
			Every: func(time.Time) time.Duration { return flowWatchEvery },
		})
	}

	useRollup(m.portStats, m.jobs, m.rollup)
}

// healthFloor is the network-health floor interval at now, as the
// network-health loop judges it: the floors' answer, else the configured
// interval (60 s without one).
func (m *Manager) healthFloor(now time.Time) time.Duration {
	if d := m.floorOf(devclass.TierBridgePorts, now); d > 0 {
		return d
	}
	if m.cfg.NetworkHealthInterval > 0 {
		return m.cfg.NetworkHealthInterval
	}
	return 60 * time.Second
}

// useRollup hands c the rollup job of jobs: the catch-up its Run waits for,
// the run each flush triggers, and how far the rollup got.
func useRollup(c *PortStatsCollector, jobs *centraljobs.Scheduler, r *centraljobs.PortRollup) {
	c.UseRollup(func(now time.Time) {
		_ = jobs.Begun(centraljobs.JobPortRollup, now)
	}, func(now time.Time) {
		_ = jobs.Trigger(centraljobs.JobPortRollup, now)
	}, r.RolledThrough)
}
