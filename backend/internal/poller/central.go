package poller

import (
	"time"

	"github.com/mikrotik-nms/backend/internal/centraljobs"
)

// wireCentralJobs builds the scheduler of the jobs that need no device or UDP
// I/O (internal/centraljobs) and registers them: the hourly port and
// device-hour rollup. Start runs it on every instance. With polling on, the
// loop whose reads a job follows drives it — the port-stats flush the
// rollup — so it runs exactly where it ran before it moved; with polling off
// the scheduler runs it on its own clock.
func (m *Manager) wireCentralJobs() {
	driven := m.cfg.PollersEnabled()

	m.rollup = centraljobs.NewPortRollup(m.db)
	// The minutes are final as far as this instance's collector flushed
	// them; zero (polling off: it never runs) leaves it to the clock.
	m.rollup.UseFinal(m.portStats.FlushedThrough)

	m.jobs = centraljobs.New(centraljobs.Always, m.clock)
	m.jobs.Add(m.rollup.Job(driven))

	m.portStats.UseRollup(func(now time.Time) {
		_ = m.jobs.Trigger(centraljobs.JobPortRollup, now)
	}, m.rollup.RolledThrough)
}
