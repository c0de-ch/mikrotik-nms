// Package devsched is the per-device scheduler (design 4.3–4.4): every
// command the NMS sends a device goes through one worker per device, which
// runs one command at a time, highest priority first, and only while the
// device's budget — commands, modelled device CPU and reply rows per minute,
// the ceilings of its CPU class (devclass.BudgetOf) — has room for it.
//
// The budget arithmetic (this file) is pure: a device's balances are a
// function of what it was charged and when, with the clock passed in. The
// worker (scheduler.go) applies it to live requests; tests and the call-plan
// gate replay recorded commands through it.
package devsched

import (
	"math"
	"strings"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
)

// Priority orders a device's queue: the lowest value runs first. A request
// carries the priority of the DeviceExec its caller was given.
type Priority int

const (
	// Interactive is an admin or a viewer waiting for the answer (design
	// P0). Beyond budget it is refused at once (BusyError), never queued.
	Interactive Priority = iota
	// Heartbeat is the CPU sample (P1).
	Heartbeat
	// Live is a granted live stream's sample (P2): like Interactive it may
	// use the headroom the scheduled reads leave.
	Live
	// Counters is Tier 0 and the ethernet read (P3).
	Counters
	// L2State is bridges, the FDB, neighbors, routes, wifi, ARP and the
	// other state reads (P4).
	L2State
	// Inventory is the info pass, the audit and the diagnose pass (P5).
	Inventory
)

func (p Priority) String() string {
	switch p {
	case Interactive:
		return "interactive"
	case Heartbeat:
		return "heartbeat"
	case Live:
		return "live"
	case Counters:
		return "counters"
	case L2State:
		return "l2-state"
	case Inventory:
		return "inventory"
	}
	return "unknown"
}

// scheduled reports a priority whose reads keep the headroom free: they run
// only while the command bucket is above scheduledFloor of its capacity.
func (p Priority) scheduled() bool { return p != Interactive && p != Live }

// waitsOutDebt reports a priority that does not start while the cost or the
// rows bucket is in debt: every one but the CPU sample. The sample is one row
// a minute, and it is what tells protect mode — and whoever looks at the
// device — how the device is doing while the NMS holds everything else back;
// a debt that silenced it would blind the scheduler exactly when it backs
// off.
func (p Priority) waitsOutDebt() bool { return p != Heartbeat }

const (
	// scheduledFloor is the share of the command bucket a scheduled read
	// leaves for interactive and live work.
	scheduledFloor = 0.3
	// pacingThreshold and pacingFactor are C1's pacing: after a command whose
	// wall time exceeds the threshold, the next scheduled one waits at least
	// factor × that wall time after its end.
	pacingThreshold = 500 * time.Millisecond
	pacingFactor    = 2
)

// Cost model: the modelled device CPU of one command, in seconds, linear in
// its reply rows (the lean path's per-class base plus per-row cost). C1 is
// anchored on switch001's 74-row counter print, which costs ≈0.5–0.9 CPU-s
// there; the faster classes scale down. Commands that mostly wait — a ping,
// a traceroute, a download, a profile, a once-only traffic monitor — cost a
// fixed amount whatever their wall time.
//
// The per-row cost is the counter print's, whose rows are the dearest a
// device prints (some thirty fields, the counters among them). A plain table
// — the bridge hosts, the neighbors, the log — costs a fraction of that per
// row, and until the coefficients are measured per command (design 4.3) the
// model has no way to know: so a command is charged the model's figure but
// never more than its wall time (charge) — it cannot have kept the device's
// CPU busy for longer than it took to answer. The wall time only ever lowers
// a charge: a slow answer costs what the model says, not what the network or
// a busy device added.
var (
	costBase   = map[devclass.Class]float64{devclass.C1: 0.05, devclass.C2: 0.03, devclass.C3: 0.01}
	costPerRow = map[devclass.Class]float64{devclass.C1: 0.009, devclass.C2: 0.004, devclass.C3: 0.001}
)

const (
	waitingBase   = 0.05
	waitingPerRow = 0.005
)

// waitingCommands are the commands whose wall time is mostly waiting.
var waitingCommands = []string{"/ping", "/tool/traceroute", "/tool/fetch", "/tool/profile", "/interface/monitor-traffic"}

// Cost is the modelled device CPU, in seconds, of command answered with rows
// reply sentences on a device budgeted as class.
func Cost(class devclass.Class, command string, rows int) float64 {
	if waitingCommand(command) {
		return waitingBase + waitingPerRow*float64(rows)
	}
	c := class.Budgeted()
	return costBase[c] + costPerRow[c]*float64(rows)
}

// charge is what a command that took wall to answer is charged: its modelled
// cost, capped at its wall time. A wall time that is not known (zero: a
// replay of recorded commands) leaves the model's figure.
func charge(class devclass.Class, command string, rows int, wall time.Duration) float64 {
	cost := Cost(class, command, rows)
	if wall > 0 && wall.Seconds() < cost {
		return wall.Seconds()
	}
	return cost
}

// waitingCommand reports a command whose wall time is mostly waiting: it is
// charged a fixed cost, and its wall time says nothing about how busy the
// device is (protect mode's latency signal leaves it out).
func waitingCommand(command string) bool {
	command = strings.TrimSpace(command)
	for _, w := range waitingCommands {
		if command == w || strings.HasPrefix(command, w+"/") || strings.HasPrefix(command, w+" ") {
			return true
		}
	}
	return false
}

// Buckets are one device's three token buckets. The command bucket holds up
// to the class's burst and refills at its sustained rate; the cost and rows
// buckets hold the same share of a minute's budget and refill at theirs.
// A command takes one command token when it starts and is charged its cost
// and rows when it ends — those two may go into debt, and nothing scheduled
// but the CPU sample starts until the debt is repaid.
type Buckets struct {
	class  devclass.Class
	budget devclass.Budget
	cmds   float64
	cost   float64
	rows   float64
	at     time.Time // when the balances were last brought up to date
	// paceUntil is when C1's pacing lets the next scheduled read start.
	paceUntil time.Time
}

// NewBuckets returns full buckets for class at now.
func NewBuckets(class devclass.Class, now time.Time) *Buckets {
	b := &Buckets{at: now}
	b.SetClass(class, now)
	b.cmds, b.cost, b.rows = b.capCmds(), b.capCost(), b.capRows()
	return b
}

// SetClass changes the class the device is budgeted as (a probe, an
// override, the light profile); the balances keep what they hold, within the
// new capacities.
func (b *Buckets) SetClass(class devclass.Class, now time.Time) {
	b.refill(now)
	b.class = class.Budgeted()
	b.budget = devclass.BudgetOf(class)
	b.cmds = min(b.cmds, b.capCmds())
	b.cost = min(b.cost, b.capCost())
	b.rows = min(b.rows, b.capRows())
}

// Class is the class the buckets are sized for.
func (b *Buckets) Class() devclass.Class { return b.class }

// burstShare is the share of a minute's budget the buckets hold.
func (b *Buckets) burstShare() float64 {
	return float64(b.budget.BurstCommands) / float64(b.budget.CommandsPerMin)
}

func (b *Buckets) capCmds() float64 { return float64(b.budget.BurstCommands) }
func (b *Buckets) capCost() float64 { return b.budget.CostSecPerMin * b.burstShare() }
func (b *Buckets) capRows() float64 { return float64(b.budget.RowsPerMin) * b.burstShare() }

func (b *Buckets) cmdRate() float64  { return float64(b.budget.CommandsPerMin) / 60 } // per second
func (b *Buckets) costRate() float64 { return b.budget.CostSecPerMin / 60 }
func (b *Buckets) rowRate() float64  { return float64(b.budget.RowsPerMin) / 60 }

// refill brings the balances up to now; a clock that went back refills
// nothing.
func (b *Buckets) refill(now time.Time) {
	dt := now.Sub(b.at).Seconds()
	if dt <= 0 {
		return
	}
	b.at = now
	b.cmds = min(b.cmds+dt*b.cmdRate(), b.capCmds())
	b.cost = min(b.cost+dt*b.costRate(), b.capCost())
	b.rows = min(b.rows+dt*b.rowRate(), b.capRows())
}

// Wait is how long a command of priority p must wait at now before the
// buckets let it start; 0 = it may start now.
func (b *Buckets) Wait(p Priority, now time.Time) time.Duration {
	b.refill(now)
	need := 1.0
	if p.scheduled() {
		need += scheduledFloor * b.capCmds()
	}
	var wait float64
	if b.cmds < need {
		wait = (need - b.cmds) / b.cmdRate()
	}
	if p.waitsOutDebt() {
		if b.cost < 0 {
			wait = max(wait, -b.cost/b.costRate())
		}
		if b.rows < 0 {
			wait = max(wait, -b.rows/b.rowRate())
		}
	}
	d := secondsCeil(wait)
	if p.scheduled() && b.paceUntil.After(now) {
		d = max(d, b.paceUntil.Sub(now))
	}
	return d
}

// secondsCeil turns seconds into a duration, rounded up to the millisecond so
// that a wait of that length is enough.
func secondsCeil(s float64) time.Duration {
	if s <= 0 {
		return 0
	}
	return time.Duration(math.Ceil(s*1000)) * time.Millisecond
}

// Start takes the command token of a command that starts at now.
func (b *Buckets) Start(now time.Time) {
	b.refill(now)
	b.cmds--
}

// Done charges a command that ran from start to end with rows reply
// sentences — its modelled cost, at most its wall time (charge) — and sets
// C1's pacing.
func (b *Buckets) Done(command string, rows int, start, end time.Time) {
	b.refill(end)
	wall := end.Sub(start)
	b.cost -= charge(b.class, command, rows, wall)
	b.rows -= float64(rows)
	if b.class == devclass.C1 && wall > pacingThreshold {
		if until := end.Add(pacingFactor * wall); until.After(b.paceUntil) {
			b.paceUntil = until
		}
	}
}

// Charge takes commands from the command bucket and cost from the cost bucket
// at now — a slow-lane session's login, command and logout, run on a session
// of its own: both may go into debt, which the scheduled reads then wait out.
func (b *Buckets) Charge(commands, cost float64, now time.Time) {
	b.refill(now)
	b.cmds -= commands
	b.cost -= cost
}

// Balances are a device's bucket balances (commands, cost-s, rows) at now.
type Balances struct {
	Commands, CostSec, Rows float64
}

// Balances returns the balances at now.
func (b *Buckets) Balances(now time.Time) Balances {
	b.refill(now)
	return Balances{Commands: b.cmds, CostSec: b.cost, Rows: b.rows}
}
