package edgelink

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
)

// runConfig drives up.RunConfig with a scripted clock, as run drives Run.
func runConfig(t *testing.T, up *Uplink, step func(n int, d time.Duration) bool) (waits []time.Duration) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up.sleep = func(_ context.Context, d time.Duration) bool {
		waits = append(waits, d)
		if !step(len(waits), d) {
			cancel()
			return false
		}
		return true
	}
	done := make(chan struct{})
	go func() { up.RunConfig(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RunConfig did not stop")
	}
	return waits
}

// changes collects what RunConfig reports.
type changes struct {
	mu  sync.Mutex
	got []queries.ConfigChange
}

func (c *changes) note(change queries.ConfigChange) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, change)
}

func (c *changes) all() []queries.ConfigChange {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.got)
}

func device(t *testing.T, db *sql.DB, id string) *queries.Device {
	t.Helper()
	d, err := queries.GetDevice(db, id)
	if err != nil {
		t.Fatalf("device %s: %v", id, err)
	}
	return d
}

// An edge that follows central takes central's configuration as its own:
// the first time without a change (central was copied from it), then every
// edit an admin makes on central, a few seconds later — and it asks without
// being sent anything while nothing changed.
func TestTheEdgeTakesItsConfigurationFromCentral(t *testing.T) {
	l := newLink(t, nil)
	seen := &changes{}
	l.up.UseConfig(seen.note)
	ctx := context.Background()

	change, applied, err := l.up.ConfigPass(ctx)
	if err != nil || !applied || !change.Takeover || !change.Empty() {
		t.Fatalf("the first pass: %+v, applied %v, %v; want a takeover that changes nothing", change, applied, err)
	}
	if _, applied, err := l.up.ConfigPass(ctx); err != nil || applied {
		t.Fatalf("a pass with nothing new: applied %v, %v", applied, err)
	}

	// An admin's edits on central.
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	if err := queries.PauseDevicePolling(l.central, "sw", until); err != nil {
		t.Fatal(err)
	}
	if _, err := l.central.Exec(`INSERT INTO devices (id, address, username) VALUES ('ap', '192.0.2.2', 'nms-poll')`); err != nil {
		t.Fatal(err)
	}
	if err := queries.SetSetting(l.central, "wifi_interval", "120"); err != nil {
		t.Fatal(err)
	}
	if err := queries.DeletePingTarget(l.central, "isp"); err != nil {
		t.Fatal(err)
	}
	waits := runConfig(t, l.up, func(n int, _ time.Duration) bool { return n < 3 })
	if want := []time.Duration{0, configEvery, configEvery}; !slices.Equal(waits, want) {
		t.Errorf("waits = %v, want %v: at once, then every %v", waits, want, configEvery)
	}
	got := seen.all()
	if len(got) != 1 {
		t.Fatalf("RunConfig reported %d changes, want the one snapshot that changed something: %+v", len(got), got)
	}
	want := queries.ConfigChange{Added: []string{"ap"}, Changed: []string{"sw"}, Settings: []string{"wifi_interval"}, PingTargets: 1}
	if !reflect.DeepEqual(got[0], want) {
		t.Errorf("change = %+v\n  want %+v", got[0], want)
	}
	if sw := device(t, l.edge, "sw"); sw.PollingPausedUntil == nil || !sw.PollingPausedUntil.Equal(until) {
		t.Errorf("the device paused on central is paused until %v here, want %v", sw.PollingPausedUntil, until)
	}
	if ap := device(t, l.edge, "ap"); ap.Address != "192.0.2.2" || ap.Username != "nms-poll" {
		t.Errorf("the device added on central = %+v", ap)
	}
	if v, _ := queries.GetSetting(l.edge, "wifi_interval"); v != "120" {
		t.Errorf("wifi_interval = %q here, want central's 120", v)
	}
	if n := count(t, l.edge, "ping_targets"); n != 0 {
		t.Errorf("%d ping targets here, want the one central removed gone", n)
	}

	// Central knows what the edge has.
	revision, _, _, _ := queries.EdgeConfigState(l.edge)
	central, _ := queries.ReadEdgeConfig(l.central)
	if current, _ := central.Revision(); revision != current || revision == "" {
		t.Errorf("the edge has revision %q, central's is %q", revision, current)
	}
}

// While central cannot be asked, or gives no configuration, the edge goes on
// with what it has — and asks a central that gives none only once a minute.
func TestTheEdgeKeepsItsConfigurationWhileCentralGivesNone(t *testing.T) {
	l := newLink(t, nil)
	seen := &changes{}
	l.up.UseConfig(seen.note)
	if err := queries.SetSetting(l.central, "wifi_interval", "120"); err != nil {
		t.Fatal(err)
	}
	l.away.Store(true)
	status := 0
	l.refuse = func(*http.Request) int { return status }
	waits := runConfig(t, l.up, func(n int, _ time.Duration) bool {
		switch n {
		case 2: // central was away: now something on the way answers 404
			l.away.Store(false)
			status = http.StatusNotFound
		case 3: // … then central refuses the token
			status = http.StatusUnauthorized
		case 4: // … then it is itself again
			status = 0
		case 6:
			return false
		}
		return true
	})
	if want := []time.Duration{0, configEvery, configNotGiven, configNotGiven, configEvery, configEvery}; !slices.Equal(waits, want) {
		t.Errorf("waits = %v, want %v", waits, want)
	}
	if got := seen.all(); len(got) != 1 || !got[0].Takeover || !slices.Equal(got[0].Settings, []string{"wifi_interval"}) {
		t.Errorf("changes = %+v, want the one taken once central gave its configuration", got)
	}

	// A central that holds nothing has no word to give: the edge keeps its
	// devices.
	empty := newLink(t, nil)
	if _, err := empty.central.Exec(`DELETE FROM devices`); err != nil {
		t.Fatal(err)
	}
	empty.up.UseConfig(nil)
	_, applied, err := empty.up.ConfigPass(context.Background())
	var notGiven *configNotGivenError
	if applied || err == nil || !strings.Contains(err.Error(), "holds no devices") || !errors.As(err, &notGiven) {
		t.Errorf("an empty central: applied %v, %v; want it to give none", applied, err)
	}
	if n := count(t, empty.edge, "devices"); n != 1 {
		t.Errorf("%d devices here after an empty central was asked, want the edge's one", n)
	}
}

// A central that was copied before a device was added must not take the
// device away: the edge refuses the takeover, says which device, and goes on
// as it was.
func TestTheEdgeRefusesATakeoverThatWouldLoseADevice(t *testing.T) {
	l := newLink(t, nil)
	if _, err := l.edge.Exec(`INSERT INTO devices (id, address, identity) VALUES ('late', '192.0.2.9', 'added-later')`); err != nil {
		t.Fatal(err)
	}
	if err := queries.SetSetting(l.central, "wifi_interval", "120"); err != nil {
		t.Fatal(err)
	}
	l.up.UseConfig(nil)
	_, applied, err := l.up.ConfigPass(context.Background())
	if applied || err == nil || !strings.Contains(err.Error(), "added-later") {
		t.Fatalf("applied %v, %v; want a refusal that names the device", applied, err)
	}
	if n := count(t, l.edge, "devices"); n != 2 {
		t.Errorf("%d devices here, want both kept", n)
	}
	if v, _ := queries.GetSetting(l.edge, "wifi_interval"); v == "120" {
		t.Error("a refused takeover took central's settings all the same")
	}
}

// What central says decides which devices this instance logs in to, and
// where: it is taken over https only (or from this host). And a 200 from
// something on the way is no configuration.
func TestAConfigurationIsTakenFromCentralOnly(t *testing.T) {
	l := newLink(t, nil)
	l.up.UseConfig(nil)
	before := l.posts.Load()
	local := l.up.url
	l.up.url = "http://central.example"
	if _, applied, err := l.up.ConfigPass(context.Background()); applied || err == nil || !strings.Contains(err.Error(), "https") {
		t.Errorf("over plain http: applied %v, %v; want it refused", applied, err)
	}
	if waits := runConfig(t, l.up, func(int, time.Duration) bool { return true }); len(waits) != 0 {
		t.Errorf("RunConfig over plain http waited %v, want it not to run at all", waits)
	}
	if l.posts.Load() != before {
		t.Error("a request was sent over plain http")
	}
	l.up.url = local

	for name, body := range map[string]string{
		"a proxy's page":      "<html>welcome</html>",
		"an empty answer":     "{}",
		"an answer cut short": `{"revision":"abc","config":{"devices":[{"id":"sw"`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
		l.up.url = srv.URL
		if _, applied, err := l.up.ConfigPass(context.Background()); applied || err == nil {
			t.Errorf("%s: applied %v, %v; want nothing taken", name, applied, err)
		}
		srv.Close()
	}
	if _, _, ok, _ := queries.EdgeConfigState(l.edge); ok {
		t.Error("an answer that is no configuration left a state behind")
	}
	if n := count(t, l.edge, "devices"); n != 1 {
		t.Errorf("%d devices here, want the edge's one", n)
	}

	// An edge that was not told to follow central does not ask.
	plain := newLink(t, nil)
	before = plain.posts.Load()
	if waits := runConfig(t, plain.up, func(int, time.Duration) bool { return true }); len(waits) != 0 || plain.posts.Load() != before {
		t.Errorf("an edge that keeps its own configuration asked central (%v waits)", waits)
	}
}
