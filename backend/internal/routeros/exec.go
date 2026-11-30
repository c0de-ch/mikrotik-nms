package routeros

import (
	"context"
	"time"
)

// DeviceExec is how a collect half reaches a device: the one choke point of
// device I/O (design 3.5). It hands out the device's link — the Runner every
// read helper takes — for one turn of reads. Today that is the device's
// pooled session (PoolExec); the per-device scheduler of M1 (devsched)
// implements it next, its per-device handle being the Runner.
//
// It is declared here, beside Runner, and not in internal/edgeproto with the
// other two seams: edgeproto is shared with central, and a seam that names
// Runner would link the device package into it.
type DeviceExec interface {
	// Device returns the link one turn of reads of deviceID runs on, or nil
	// when there is no usable session now: not dialled yet, a redial held
	// back by the pool's backoff, or a dial that just failed. No read of the
	// turn was sent then, and the caller tries again later. Device may
	// (re)establish the session itself — dial and log in, blocking up to the
	// dial deadlines (PoolExec redials a device whose session ended); a
	// devsched behind it keeps that redial. Every read of the turn goes to
	// the session the turn started with. ctx is the turn's: today the pool's
	// own deadlines bound each command, devsched will bound its requests by
	// it.
	Device(ctx context.Context, deviceID string) Runner
}

// PoolExec is DeviceExec on the connection pool: deviceID's pooled session
// (Pool.GetLive, which redials a device whose session ended, within the
// backoff) through ClientRunner — the device link the pollers have always
// had.
type PoolExec struct {
	Pool *Pool
}

// Device returns deviceID's pooled session, or nil while the pool has none.
func (e PoolExec) Device(_ context.Context, deviceID string) Runner {
	if e.Pool == nil {
		return nil
	}
	if client := e.Pool.GetLive(deviceID); client != nil {
		return ClientRunner{Client: client}
	}
	return nil
}

// DeviceConnect is DeviceExec for the read that opens a device's shared
// session: the info pass (Tier 6), which every other loop waits for — it
// dials a device the pool has never had, or one whose parameters were
// forgotten (an edited address, port, TLS flag or login), where
// DeviceExec.Device only reuses or redials a session the pool already knows.
type DeviceConnect interface {
	// Connect returns the link on deviceID's shared session, dialling and
	// logging in first when there is none (within the dial deadlines and
	// the pool's backoff). The error says why there is no session; the link
	// is nil then and no read was sent.
	Connect(ctx context.Context, deviceID string) (Runner, error)
}

// DeviceReach is the liveness check's way to a device: a plain TCP connect
// to its API port — no login, no session, no command (Ping) — so a check
// never waits behind the heavier reads on the shared session and transient
// API slowness does not flap the device's status.
type DeviceReach interface {
	// Reach connects to deviceID's API port and closes the connection,
	// giving up after timeout. nil: the port answered; the error says why
	// not, fit to store as the device's last error.
	Reach(ctx context.Context, deviceID string, timeout time.Duration) error
}

// DedicatedExec is DeviceExec for a read too long for the shared session (a
// speed-test download, a traceroute): every other read of the device would
// wait behind it there, past its own deadline.
type DedicatedExec interface {
	// Dedicated opens a session of its own to deviceID — dial and log in,
	// within the dial deadlines — and returns the link on it, whose commands
	// may each run for up to timeout, and the func that ends the session,
	// which the caller calls once. The error says why there is no session
	// and is fit to store as the reason the read did not run; link and end
	// are nil then.
	Dedicated(ctx context.Context, deviceID string, timeout time.Duration) (link Runner, end func(), err error)
}
