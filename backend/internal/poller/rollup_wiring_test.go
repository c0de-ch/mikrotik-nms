package poller

import (
	"time"

	"github.com/mikrotik-nms/backend/internal/centraljobs"
)

// rollupFor wires the hourly rollup to c as wireCentralJobs does with polling
// on — the flush triggers it, RolledThrough is its — and runs the startup
// catch-up as c's Run does before its first cycle: at c's now, through the
// job's Begin, so a flush does not run it again.
func rollupFor(c *PortStatsCollector) *centraljobs.PortRollup {
	r := centraljobs.NewPortRollup(c.db())
	r.UseFinal(c.FlushedThrough)
	jobs := centraljobs.New(centraljobs.Always, func() time.Time { return c.now() })
	jobs.Add(r.Job(true))
	useRollup(c, jobs, r)
	c.startupRollup()
	return r
}
