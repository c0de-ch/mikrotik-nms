package poller

import (
	"context"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/devsched"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/routeros/routerostest"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// schedReplay is what a device's hour of the call plan would have met in the
// per-device scheduler: each command, one at a time, from when it was sent,
// as a scheduled read of its loop's priority (the CPU sample, the counter
// reads; everything else as a state read). The fakes answer at once, so a
// command's wall time is not known and it is charged the whole modelled cost
// — the most the scheduler ever charges it.
type schedReplay struct {
	delayed   int
	maxWait   time.Duration
	maxAt     time.Duration // when the longest wait began, since the start
	waited    time.Duration
	cost      float64   // modelled device CPU of the hour, seconds
	costPerMn []float64 // … per minute
	rowsPerMn []int
	// longest is the longest wait of each priority after the start-up
	// minutes, sampleAt and countersAt when it began.
	longest              map[devsched.Priority]time.Duration
	sampleAt, countersAt time.Duration
}

// replayStartUp is how long the start-up burst — every tier's first read,
// the capability probes, the inventory pass — is left out of the per-priority
// waits: the reads of a start are bunched by design and spread by the budget.
const replayStartUp = 2 * time.Minute

// replayPriority is the priority the scheduler runs a recorded command at:
// that of the loop that sends it.
func replayPriority(c planCall) devsched.Priority {
	switch {
	case c.key == "/system/resource/print [3 fields]", c.key == "/system/resource/print [1 field]":
		return devsched.Heartbeat // the quiet-window sample and the post-poll one
	case c.command == "/interface/print", c.command == "/interface/ethernet/print":
		return devsched.Counters // Tier 0 and Tier 4a
	}
	return devsched.L2State
}

func replayThroughScheduler(class devclass.Class, calls []planCall, hour time.Duration) schedReplay {
	calls = append([]planCall(nil), calls...)
	sort.SliceStable(calls, func(i, j int) bool { return calls[i].at < calls[j].at })
	r := schedReplay{costPerMn: make([]float64, int(hour/time.Minute)), rowsPerMn: make([]int, int(hour/time.Minute)),
		longest: map[devsched.Priority]time.Duration{}}
	b := devsched.NewBuckets(class, callPlanStart)
	free := callPlanStart
	for _, c := range calls {
		prio := replayPriority(c)
		sent := callPlanStart.Add(c.at)
		start := sent
		if free.After(start) {
			start = free
		}
		start = start.Add(b.Wait(prio, start))
		b.Start(start)
		b.Done(c.command, c.rows, start, start) // the fake answers at once
		free = start
		cost := devsched.Cost(class, c.command, c.rows)
		r.cost += cost
		if m := int(c.at / time.Minute); m < len(r.costPerMn) {
			r.costPerMn[m] += cost
			r.rowsPerMn[m] += c.rows
		}
		if w := start.Sub(sent); w > 0 {
			r.delayed++
			r.waited += w
			if w > r.maxWait {
				r.maxWait, r.maxAt = w, c.at
			}
			if c.at >= replayStartUp && w > r.longest[prio] {
				r.longest[prio] = w
				switch prio {
				case devsched.Heartbeat:
					r.sampleAt = c.at
				case devsched.Counters:
					r.countersAt = c.at
				}
			}
		}
	}
	return r
}

// The scheduled plan fits the per-device scheduler (MIKROTIK_NMS_DEVSCHED):
// replayed through each class's buckets, no read waits long — the CPU sample
// and the counter reads, whose lateness shows as a minute without a sample
// or a gap, least of all — the capable classes never wait, and the modelled
// device CPU and reply rows stay well inside the class ceilings (design 4.4:
// C1 ≈0.8–1.1 cost-s a minute of 2.0). A weak device's reads are spread only
// where the plan bunches them — the start-up minute, the hourly inventory
// pass. The personalities' tables are small; what a production core switch's
// tables do to the budget is devsched's TestBigTablesDoNotStarveAWeakDevice.
func TestCallPlansFitTheScheduler(t *testing.T) {
	h := fleetHourOf(t)
	const hour = time.Hour
	for _, d := range h.devices {
		r := replayThroughScheduler(d.p.Class, h.calls[d.id], hour)
		budget := devclass.BudgetOf(d.p.Class)
		t.Logf("%-6s %s: %.2f cost-s/min (max minute %.2f of %.1f), %d delayed (max %v at +%v, total %v); after start-up the sample waits at most %v, a counter read %v, a state read %v",
			d.id, d.p.Class, r.cost/hour.Minutes(), maxOf(r.costPerMn), budget.CostSecPerMin, r.delayed, r.maxWait, r.maxAt, r.waited,
			r.longest[devsched.Heartbeat], r.longest[devsched.Counters], r.longest[devsched.L2State])
		if r.maxWait > time.Minute {
			t.Errorf("%s (class %s): a read would wait %v for the budget (at +%v); the plan bunches more than the class can take",
				d.id, d.p.Class, r.maxWait, r.maxAt)
		}
		// The reads whose lateness shows: a CPU sample is dropped 30 s after
		// its slot (the minute then has none), and a counter read that comes
		// much later than its interval leaves its minute a gap.
		if w := r.longest[devsched.Heartbeat]; w > 10*time.Second {
			t.Errorf("%s (class %s): a CPU sample would wait %v for the budget (at +%v); it is dropped after 30 s",
				d.id, d.p.Class, w, r.sampleAt)
		}
		if w := r.longest[devsched.Counters]; w > 15*time.Second {
			t.Errorf("%s (class %s): a counter read would wait %v for the budget (at +%v); its minute would be a gap",
				d.id, d.p.Class, w, r.countersAt)
		}
		if d.p.Class.Budgeted() != devclass.C1 && r.waited > 5*time.Second {
			t.Errorf("%s (class %s): its reads would wait %v in all for the budget; a capable device's plan should never meet it",
				d.id, d.p.Class, r.waited)
		}
		if avg := r.cost / hour.Minutes(); avg > 0.6*budget.CostSecPerMin {
			t.Errorf("%s (class %s): %.2f modelled cost-s a minute on average, above 60 %% of the class's %.1f",
				d.id, d.p.Class, avg, budget.CostSecPerMin)
		}
		for m, rows := range r.rowsPerMn {
			if rows > budget.RowsPerMin {
				t.Errorf("%s (class %s): %d reply rows in minute %d, above the class's %d", d.id, d.p.Class, rows, m, budget.RowsPerMin)
			}
		}
	}
}

func maxOf(xs []float64) float64 {
	m := 0.0
	for _, x := range xs {
		m = max(m, x)
	}
	return m
}

// With MIKROTIK_NMS_DEVSCHED=on the manager builds the scheduler and hands
// each loop seams whose reads go through it at that loop's priority, over the
// real pooled session; off, the loops get the pool's links as before.
func TestManagerWiresTheScheduler(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "sw", Identity: "sw", Address: "192.0.2.9", Status: "online"})
	if err := queries.SetDeviceClass(db, "sw", devclass.C2, devclass.ResourceFacts{}, time.Now(), queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{config.DevschedOff, config.DevschedOn} {
		t.Run(mode, func(t *testing.T) {
			pool := routeros.NewPool()
			fake := routerostest.NewDevice(t)
			fake.Reply("/system/identity/print", map[string]string{"name": "sw"})
			fake.Dial(t, pool, "sw")
			cfg := pollingOffConfig()
			cfg.Devsched, cfg.FlowListen = mode, nil
			m := NewManager(db, pool, ws.NewHub(), cfg)
			if (m.sched != nil) != (mode == config.DevschedOn) {
				t.Fatalf("scheduler built = %v with MIKROTIK_NMS_DEVSCHED=%s", m.sched != nil, mode)
			}
			link := m.seamsAt(devsched.Counters).Exec.Device(context.Background(), "sw")
			if link == nil {
				t.Fatal("no link on the pooled session")
			}
			if _, err := link.Run("/system/identity/print", "=.proplist=name"); err != nil {
				t.Fatal(err)
			}
			if got := len(fake.Exchanges()); got != 1 {
				t.Fatalf("%d commands reached the device, want 1", got)
			}
			if m.sched == nil {
				return
			}
			snap, ok := m.sched.Snapshot("sw")
			if !ok || snap.Stats.Commands != 1 || snap.Class != devclass.C2 {
				t.Fatalf("scheduler snapshot = %+v, %v; want one command on a C2 budget", snap, ok)
			}
		})
	}
}

// With the scheduler on, the CPU sampler's samples reach it, its protect
// state drives the manager's cadence, and a level change reaches the
// device-minutes and the device page's polling view.
func TestManagerWiresProtectMode(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "sw", Identity: "sw", Address: "192.0.2.9", Status: "online"})
	if err := queries.SetDeviceClass(db, "sw", devclass.C1, devclass.ResourceFacts{}, time.Now(), queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	cfg := pollingOffConfig()
	cfg.Devsched, cfg.FlowListen = config.DevschedOn, nil
	m := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg)
	t.Cleanup(func() { Schedule().UseProtect(nil) }) // the registry is process-wide
	dev, err := queries.GetDevice(db, "sw")
	if err != nil {
		t.Fatal(err)
	}
	base := m.cadence.Interval(*dev, devclass.TierCounters, time.Now())
	now := time.Now()
	for i := 0; i < 3; i++ {
		m.cpu.load.AddSample("sw", now.Add(time.Duration(i)*time.Minute), routeros.LoadSample{CPULoad: 95})
	}
	if got := m.sched.Protect("sw"); got.Level != devclass.ProtectShed {
		t.Fatalf("after three samples at 95 %% the scheduler has %+v, want L1", got)
	}
	if got := m.cadence.Interval(*dev, devclass.TierCounters, now); got != 4*base {
		t.Errorf("Tier 0 interval at L1 = %v, want ×4 of %v", got, base)
	}
	if p := Schedule().Polling(*dev, now); p.Protect == nil || p.Protect.Level != "L1" {
		t.Errorf("polling view = %+v, want protect L1", p.Protect)
	}
	m.load.mu.Lock()
	marks := append([]protectMark(nil), m.load.devs["sw"].protect...)
	m.load.mu.Unlock()
	if len(marks) != 1 || marks[0].level != devclass.ProtectShed {
		t.Errorf("recorder's protect marks = %+v, want the change to L1", marks)
	}
}

// The on-demand reads outside the collect halves go through the device link
// they are handed: the live sample and the client refresh.
func TestLiveSampleAndClientRefreshUseTheirLink(t *testing.T) {
	run := &fakeRunner{byCmd: map[string]fakeReply{
		"/interface/monitor-traffic": rep(map[string]string{"name": "ether1", "rx-bits-per-second": "8000", "tx-bits-per-second": "16000"}),
	}}
	var linked []string
	link := DeviceLink(func(_ context.Context, id string) routeros.Runner {
		linked = append(linked, id)
		return run
	})
	db := pollerTestDB(t)
	tm := NewTrafficManager(db, nil, ws.NewHub())
	tm.UseDeviceLink(link)
	data, err := tm.poolSample(queries.Device{ID: "sw"}, []string{"ether1"})
	if err != nil || data["ether1"].RxBitsPerSec != 8000 || len(linked) != 1 || linked[0] != "sw" {
		t.Fatalf("live sample = %+v, %v (link asked for %v), want it read through the link", data, err, linked)
	}

	cr := NewClientRefresher(db, nil, nil, nil, nil)
	if cr.runner("sw") != nil {
		t.Fatal("a refresher without a pool has a link")
	}
	cr.UseDeviceLink(link)
	if got := cr.runner("sw"); got != routeros.Runner(run) || len(linked) != 2 {
		t.Fatalf("refresh link = %v (asked %v), want the one it was handed", got, linked)
	}
}

// With the scheduler on, the manager's links (the API's interactive one, the
// refresh's, the flow collector's) go through it; off, through the pool.
func TestManagerLinksGoThroughTheScheduler(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "sw", Identity: "sw", Address: "192.0.2.9", Status: "online"})
	pool := routeros.NewPool()
	fake := routerostest.NewDevice(t)
	fake.Reply("/ip/address/print", map[string]string{"address": "192.0.2.9/24", "interface": "ether1"})
	fake.Dial(t, pool, "sw")
	cfg := pollingOffConfig()
	cfg.Devsched, cfg.FlowListen = config.DevschedOn, nil
	m := NewManager(db, pool, ws.NewHub(), cfg)
	t.Cleanup(func() { Schedule().UseProtect(nil) })
	run := m.Link(devsched.Interactive)(context.Background(), "sw")
	if run == nil {
		t.Fatal("no interactive link")
	}
	if _, err := routeros.ListAddresses(run); err != nil {
		t.Fatal(err)
	}
	if _, err := routeros.CountOnly(m.clients.runner("sw"), "/ip/arp/print"); err != nil && !routeros.IsNoSuchCommand(err) {
		t.Logf("refresh read: %v", err)
	}
	snap, ok := m.sched.Snapshot("sw")
	if !ok || snap.Stats.Commands < 4 {
		t.Fatalf("scheduler snapshot = %+v, %v; want the addresses read (3 prints) and the refresh's through it", snap, ok)
	}
	// The flow collector was handed a link too (its reads have no exported
	// entry; the wiring is what is checked here).
	if reflect.ValueOf(m.flows).Elem().FieldByName("link").IsNil() {
		t.Error("the flow collector reads past the scheduler: no device link handed to it")
	}
}

// With the scheduler on, the loops' sessions of their own and the API's
// run-nows share the device's slow lane: a session reserved through the gate
// keeps a speed test's from being dialled.
func TestManagerSlowLaneIsShared(t *testing.T) {
	db := pollerTestDB(t)
	mustCreateDevice(t, db, &queries.Device{ID: "r", Identity: "r", Address: "192.0.2.12", Status: "online"})
	for _, mode := range []string{config.DevschedOff, config.DevschedOn} {
		cfg := pollingOffConfig()
		cfg.Devsched, cfg.FlowListen = mode, nil
		m := NewManager(db, routeros.NewPool(), ws.NewHub(), cfg)
		hold, err := m.Slow()("r", devsched.SlowTraceroute)
		if err != nil {
			t.Fatalf("%s: the first reservation: %v", mode, err)
		}
		if mode == config.DevschedOff {
			// No scheduler, no lane: the gate refuses nothing (and the
			// loops' sessions are dialled as before — not tried here).
			if again, err := m.Slow()("r", devsched.SlowTraceroute); err != nil {
				t.Errorf("scheduler off: the gate refused (%v)", err)
			} else {
				again.Release()
			}
		} else {
			_, _, err = m.seamsFor(devsched.L2State, devsched.SlowSpeedTest).Dedicated.Dedicated(context.Background(), "r", time.Second)
			if !devsched.IsBusy(err) {
				t.Errorf("scheduler on: a second slow session on the device: %v, want refused before dialling", err)
			}
		}
		hold.Release()
	}
	Schedule().UseProtect(nil)
}
