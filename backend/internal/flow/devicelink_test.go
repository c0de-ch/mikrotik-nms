package flow

import (
	"context"
	"sync"
	"testing"

	"github.com/mikrotik-nms/backend/internal/routeros"
)

// countingLink is a device link that counts the turns it hands out and the
// commands run on them, over the pooled session.
type countingLink struct {
	pool *routeros.Pool

	mu       sync.Mutex
	turns    int
	commands []string
}

func (l *countingLink) link(ctx context.Context, deviceID string) routeros.Runner {
	l.mu.Lock()
	l.turns++
	l.mu.Unlock()
	run := routeros.PoolExec{Pool: l.pool}.Device(ctx, deviceID)
	if run == nil {
		return nil
	}
	return countedRunner{l: l, run: run}
}

type countedRunner struct {
	l   *countingLink
	run routeros.Runner
}

func (r countedRunner) Run(command string, args ...string) (*routeros.Reply, error) {
	r.l.mu.Lock()
	r.l.commands = append(r.l.commands, command)
	r.l.mu.Unlock()
	return r.run.Run(command, args...)
}

// The collector's device reads go through the link it is handed (the
// per-device scheduler's, with it on): the export confirmation is two
// prints on it, none past it.
func TestCollectorReadsThroughItsDeviceLink(t *testing.T) {
	f := newExportCheckFixture(t, "true", exportTarget)
	l := &countingLink{pool: f.c.pool}
	f.c.UseDeviceLink(l.link)
	if !f.c.checkExport("sw", f.recv) {
		t.Fatal("the confirmation read did not run")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.turns != 1 || len(l.commands) != 2 || len(f.fake.Commands()) != 2 {
		t.Fatalf("link turns %d, commands %q; the device got %q — want the two prints, through the link",
			l.turns, l.commands, f.fake.Commands())
	}
	// With neither a link nor a pool the collector reads no device.
	c := New(f.db, nil, nil, Config{})
	if c.deviceLink() != nil {
		t.Fatal("a collector without a pool or a link has a device link")
	}
}
