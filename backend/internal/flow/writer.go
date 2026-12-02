package flow

import (
	"log"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/flow/decode"
)

// writerCap bounds the batches waiting for SQLite; a full channel drops the
// batch (writer_dropped) — ingest never blocks on the database.
const writerCap = 8

// flushBatch is one flushed minute of every exporter.
type flushBatch struct {
	minute      time.Time
	final       bool // shutdown flush: no FlushedThrough, no rollup
	rows        []queries.FlowRow
	meta        []queries.FlowMeta
	exporterIDs []int64
	touches     map[int64][]queries.FlowIfaceSeen
	points      []pointKey
	rollupHour  time.Time // non-zero: FlushedThrough crossed this hour boundary
}

type statusDelta struct {
	id    int64
	delta queries.FlowExporterStatusDelta
}

// templateWithdraw deletes templates an exporter withdrew.
type templateWithdraw struct {
	exporterID int64
	keys       []queries.FlowTemplateKey
}

// writeOp is one unit of work for the writer goroutine; exactly one field is
// set.
type writeOp struct {
	flush           *flushBatch
	template        *queries.FlowTemplate
	deleteTemplates int64
	withdraw        *templateWithdraw
	status          []statusDelta
	drops           []senderDrop // datagrams dropped from blocked senders
	startupRollup   time.Time
}

// submit hands op to the writer without blocking. A full channel drops it:
// flush batches count writer_dropped. During shutdown (drainBy set) it waits
// for room until that deadline instead, so the final flush is not lost to a
// momentarily full channel. Tests set syncWrites to apply inline.
func (c *Collector) submit(op writeOp) bool {
	if c.syncWrites {
		c.applyWrite(op)
		return true
	}
	var wait <-chan time.Time
	if !c.drainBy.IsZero() {
		timer := time.NewTimer(max(time.Until(c.drainBy), 0))
		defer timer.Stop()
		wait = timer.C
	}
	if wait != nil {
		select {
		case c.writeCh <- op:
			return true
		case <-wait:
		}
	}
	select {
	case c.writeCh <- op:
		return true
	default:
		if op.flush != nil {
			c.global.writerDropped.Add(1)
			log.Printf("flow collector: writer busy, dropped the batch of %s", op.flush.minute.Format("15:04"))
		}
		return false
	}
}

// submitMaint is submit for template ops: it queues op only while at least
// half the writer channel is free, so template churn (a sender withdrawing
// and announcing templates at the rate limit) can never crowd out the flush
// batches that carry every exporter's minute. The caller retries a refused
// op on the exporter's next announcement.
func (c *Collector) submitMaint(op writeOp) bool {
	if !c.syncWrites && c.drainBy.IsZero() && len(c.writeCh) >= writerCap/2 {
		return false
	}
	return c.submit(op)
}

// writerLoop applies ops until the channel is closed.
func (c *Collector) writerLoop() {
	for op := range c.writeCh {
		c.applyWrite(op)
	}
}

func (c *Collector) applyWrite(op writeOp) {
	defer func() {
		if r := recover(); r != nil {
			c.global.panics.Add(1)
			log.Printf("flow collector: panic in writer: %v", r)
		}
	}()
	if c.db == nil {
		return
	}
	switch {
	case op.flush != nil:
		c.applyFlush(op.flush)
	case op.template != nil:
		if err := queries.UpsertFlowTemplate(c.db, *op.template); err != nil {
			log.Printf("flow collector: save template %d: %v", op.template.TemplateID, err)
		} else if _, err := queries.TrimFlowTemplates(c.db, op.template.ExporterID, decode.MaxTemplates); err != nil {
			log.Printf("flow collector: trim templates: %v", err)
		}
	case op.deleteTemplates != 0:
		if err := queries.DeleteFlowTemplates(c.db, op.deleteTemplates); err != nil {
			log.Printf("flow collector: delete templates: %v", err)
		}
	case op.withdraw != nil:
		if err := queries.DeleteFlowTemplateKeys(c.db, op.withdraw.exporterID, op.withdraw.keys); err != nil {
			log.Printf("flow collector: delete withdrawn templates: %v", err)
		}
	case len(op.status) > 0:
		for _, s := range op.status {
			if err := queries.AddFlowExporterStatus(c.db, s.id, s.delta); err != nil {
				log.Printf("flow collector: persist status: %v", err)
			}
		}
	case len(op.drops) > 0:
		for _, d := range op.drops {
			if err := queries.AddFlowSenderDrops(c.db, d.address, d.datagrams, d.lastSeen); err != nil {
				log.Printf("flow collector: persist blocked sender %s: %v", d.address, err)
			}
		}
	case !op.startupRollup.IsZero():
		// The rollup's startup catch-up, before the first flush.
		if c.rollup.begun != nil {
			c.rollup.begun(op.startupRollup)
		}
	}
}

func (c *Collector) applyFlush(b *flushBatch) {
	if len(b.rows) > 0 || len(b.meta) > 0 {
		if err := queries.InsertFlows1m(c.db, b.rows, b.meta); err != nil {
			log.Printf("flow collector: write %s: %v", b.minute.Format("15:04"), err)
			return
		}
	}
	for id, seen := range b.touches {
		if err := queries.TouchFlowIfaces(c.db, id, seen, b.minute); err != nil {
			log.Printf("flow collector: touch interfaces: %v", err)
		}
	}
	if len(b.points) > 0 {
		c.ensureNativePoints(b.points)
	}
	if b.final {
		return
	}
	through := b.minute.Add(time.Minute)
	c.flushedThrough.Store(through.Unix())
	if len(b.exporterIDs) > 0 && c.hub != nil && c.hub.TopicSubscriberCount(TopicFlushed) > 0 {
		c.hub.Publish(TopicFlushed, FlushedEvent{ExporterIDs: b.exporterIDs, Bucket: b.minute, FlushedThrough: through})
	}
	// After the minutes above, which the hourly rollup reads: the hour this
	// flush completed is rolled now, on the writer.
	if !b.rollupHour.IsZero() && c.rollup.flushed != nil {
		c.rollup.flushed(b.rollupHour)
	}
}
