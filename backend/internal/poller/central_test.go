package poller

import (
	"context"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/config"
	"github.com/mikrotik-nms/backend/internal/routeros"
	"github.com/mikrotik-nms/backend/internal/ws"
)

// The counters loop's first cycle — and its first flush, whose minutes the
// hourly rollups read — comes after the startup catch-up, as when the
// catch-up ran on the loop's own goroutine: Run waits for it, whether the
// scheduler or the loop gets to it first. Here a writer holds the database,
// so the catch-up cannot end; a loop that did not wait for it would be in its
// startup delay already, and return as soon as it is stopped.
func TestTheCountersLoopWaitsForTheStartupCatchUp(t *testing.T) {
	db := pollerTestDB(t)
	m := NewManager(db, routeros.NewPool(), ws.NewHub(), &config.Config{Pollers: config.PollersLocal,
		HealthInterval: 30 * time.Second, TopologyInterval: time.Minute, NetworkHealthInterval: time.Minute,
		RetentionInterval: time.Hour})

	writer, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	held := true
	release := func() {
		if held {
			held = false
			if _, err := writer.ExecContext(context.Background(), "ROLLBACK"); err != nil {
				t.Error(err)
			}
		}
	}
	defer release()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.jobs.Run(ctx)
	done := make(chan struct{})
	go func() { m.portStats.Run(ctx); close(done) }()
	time.Sleep(50 * time.Millisecond) // both started; the catch-up waits for the writer
	cancel()
	select {
	case <-done:
		t.Fatal("the counters loop went on before the startup catch-up had finished")
	case <-time.After(300 * time.Millisecond):
	}
	release()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the counters loop did not go on once the catch-up could finish")
	}
	if m.PortStats().RolledThrough().IsZero() {
		t.Error("the startup catch-up did not run")
	}
}
