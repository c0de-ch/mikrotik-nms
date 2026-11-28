package poller

import (
	"log"
	"time"

	"github.com/mikrotik-nms/backend/internal/centraljobs"
)

// retentionFallback is the retention period when
// MIKROTIK_NMS_RETENTION_INTERVAL is not one: the configuration's default.
const retentionFallback = time.Hour

// wireCentralJobs builds the scheduler of the jobs that need no device or UDP
// I/O (internal/centraljobs) and registers them: the hourly port and
// device-hour rollup, and retention. Start runs it on every instance. With
// polling on, the loop whose reads a job follows drives it — the port-stats
// flush the rollup — so it runs exactly where it ran before it moved; with
// polling off the scheduler runs it on its own clock. Retention is on the
// scheduler's clock in both cases.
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

	m.portStats.UseRollup(func(now time.Time) {
		_ = m.jobs.Trigger(centraljobs.JobPortRollup, now)
	}, m.rollup.RolledThrough)
}
