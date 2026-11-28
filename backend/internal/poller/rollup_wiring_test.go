package poller

import (
	"context"
	"time"

	"github.com/mikrotik-nms/backend/internal/centraljobs"
)

// rollupFor wires the hourly rollup to c as wireCentralJobs does with polling
// on — the flush triggers it, RolledThrough is its — and begins its
// scheduler at c's now, as Start does: the catch-up runs then (the job's
// Begin), and a flush does not run it again.
func rollupFor(c *PortStatsCollector) *centraljobs.PortRollup {
	r := centraljobs.NewPortRollup(c.db)
	r.UseFinal(c.FlushedThrough)
	jobs := centraljobs.New(centraljobs.Always, func() time.Time { return c.now() })
	jobs.Add(r.Job(true))
	c.UseRollup(func(now time.Time) { _ = jobs.Trigger(centraljobs.JobPortRollup, now) }, r.RolledThrough)
	jobs.Step(context.Background(), c.now())
	return r
}
