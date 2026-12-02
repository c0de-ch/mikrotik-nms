package poller

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/centraljobs"
	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/hygiene/hygienetest"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// failingSink refuses every Emit that carries an observation of a kind in
// fail, and hands the others to next.
type failingSink struct {
	next edgeproto.Sink
	mu   sync.Mutex
	fail map[edgeproto.Kind]bool
	seen map[edgeproto.Kind]int
}

func (s *failingSink) Emit(ctx context.Context, tx edgeproto.StateTx, obs ...edgeproto.Observation) error {
	s.mu.Lock()
	refuse := false
	for _, o := range obs {
		s.seen[o.Kind]++
		refuse = refuse || s.fail[o.Kind]
	}
	s.mu.Unlock()
	if refuse {
		return errors.New("database is locked")
	}
	return s.next.Emit(ctx, tx, obs...)
}

func (s *failingSink) Live(o edgeproto.Observation) { s.next.Live(o) }

func (s *failingSink) set(kind edgeproto.Kind, fail bool) {
	s.mu.Lock()
	s.fail[kind] = fail
	s.mu.Unlock()
}

// A pass whose start cannot be stored does not run: no command is sent, and
// the audit is tried again a minute later, as when its row could not be
// inserted. A pass whose end cannot be stored has still ended: the device is
// free, and the next audit is scheduled by what the pass was — what the
// auditor did when its run row could not be updated.
func TestAuditWhenTheSinkRefusesAPass(t *testing.T) {
	h := newAuditHarness(t)
	h.add("ap", hygienetest.Load(t, "ap_clean")) // C3: 12 reads, 2 s apart
	sink := &failingSink{next: h.a.sink, fail: map[edgeproto.Kind]bool{}, seen: map[edgeproto.Kind]int{}}
	h.a.sink = sink

	sink.set(edgeproto.KindAuditPassStarted, true)
	h.run(auditStartupDelay + 10*time.Second)
	if h.count("ap") != 0 || h.a.Running("ap") != "" || h.lastRun("ap", queries.AuditKindAudit) != nil {
		t.Fatalf("a pass whose start was refused ran: %d commands, running %q", h.count("ap"), h.a.Running("ap"))
	}
	if next, ok := h.nextAudit("ap"); !ok || next.Sub(h.clock.now()) > auditNoSampleRetry {
		t.Fatalf("next audit after a refused start = %v, %v; want within %v", next, ok, auditNoSampleRetry)
	}

	sink.set(edgeproto.KindAuditPassStarted, false)
	sink.set(edgeproto.KindAuditPassFinished, true)
	h.run(2 * time.Minute)
	if h.count("ap") != 12 || h.a.Running("ap") != "" || sink.seen[edgeproto.KindAuditPassFinished] != 1 {
		t.Fatalf("the pass: %d commands, running %q, %d ends reported; want 12, none, 1",
			h.count("ap"), h.a.Running("ap"), sink.seen[edgeproto.KindAuditPassFinished])
	}
	// Nothing of its end was stored: the row is still the running one.
	if r := h.lastRun("ap", queries.AuditKindAudit); r == nil || r.Status != queries.AuditRunning || len(h.findings("ap")) != 0 {
		t.Fatalf("stored run = %+v, findings %v; want the start only", r, h.findings("ap"))
	}
	// It was complete: the next audit is six hours on, not a retry.
	if next, ok := h.nextAudit("ap"); !ok || next.Sub(h.clock.now()) < 5*time.Hour {
		t.Fatalf("next audit after a complete pass whose end was refused = %v, %v; want ~6 h on", next, ok)
	}
}

// The flow-export watch is central's job, and only where the pollers run: the
// accepts come from that instance's flow collector.
func TestFlowExportWatchIsAJobWhereThePollersRun(t *testing.T) {
	for mode, want := range map[string]bool{config.PollersLocal: true, config.PollersOff: false} {
		t.Run(mode, func(t *testing.T) {
			noDeviceIO(t)
			cfg := pollingOffConfig()
			cfg.Pollers, cfg.FlowListen = mode, nil
			db := pollerTestDB(t)
			m := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg)
			st, ok := jobStatus(m)[centraljobs.JobFlowExportWatch]
			if ok != want {
				t.Fatalf("flow-export-watch registered = %v, want %v", ok, want)
			}
			if !want {
				return
			}
			if st.Driven {
				t.Errorf("flow-export-watch is driven; want it on the scheduler's clock")
			}
			mustCreateDevice(t, db, &queries.Device{ID: "r", Identity: "r", Address: "192.0.2.7"})
			m.flowWatch.NoteExporterAccepted(queries.FlowExporter{ID: 3, Address: "192.0.2.7", DeviceID: "r"}, time.Now())
			if err := m.flowWatch.run(context.Background(), time.Now()); err != nil {
				t.Fatal(err)
			}
			if ws, err := queries.ListFlowExportWatches(db); err != nil || len(ws) != 1 || ws[0].DeviceID != "r" {
				t.Fatalf("watches = %+v, %v", ws, err)
			}
		})
	}
}

// A capable device an admin put on the light profile is read as gently as a
// weak one: its audit is paced as C1 (DeviceSpec.BudgetClass), not by its
// probed class.
func TestAuditOnTheLightProfileIsPacedAsC1(t *testing.T) {
	h := newAuditHarness(t)
	h.add("ap", hygienetest.Load(t, "ap_clean")) // probed C3: 2 s apart
	if err := queries.SetDevicePollProfile(h.db, "ap", devclass.ProfileLight); err != nil {
		t.Fatal(err)
	}
	h.run(auditStartupDelay + 10*time.Minute)
	cmds := h.commands("ap")
	if len(cmds) != 12 {
		t.Fatalf("%d audit commands, want 12", len(cmds))
	}
	if gap := minGap(cmds); gap < 20*time.Second {
		t.Fatalf("the light-profile device got two audit commands %v apart, want at least 20 s (C1)", gap)
	}
}
