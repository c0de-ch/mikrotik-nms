package edgelink

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database"
	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgehub"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/ingest"
)

const token = "a-token-of-thirty-two-characters!!"

var readAt = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// link is an edge and a central joined by the real endpoint: the edge's
// database with its outbox and the sink that fills it, central's database
// behind an HTTP server, and the uplink between them.
type link struct {
	t       *testing.T
	edge    *sql.DB
	sink    *ingest.Sink
	central *sql.DB
	srv     *httptest.Server
	up      *Uplink
	// answers, when set, replaces central's answer to a post (after central
	// has handled it): the status to send instead, 0 = central's own.
	answers func(n int) int
	posts   atomic.Int32
	// away: central answers 503 and handles nothing.
	away atomic.Bool
	// refuse, when set, answers a request with the status it returns (0:
	// central handles it) without central seeing it.
	refuse func(r *http.Request) int

	// For a central over a file of its own (seed_test.go): its path, the
	// edge it takes a database from, and the restarts a seed asked for.
	centralPath string
	seedFrom    string
	restarts    chan struct{}
	// live, when set, is where central puts the live data it is sent.
	live edgehub.LiveSink
}

// seed is what both databases hold before any record: the device and the
// ping target the records are about.
func seed(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO devices (id, address) VALUES ('sw', '192.0.2.1')`); err != nil {
		t.Fatal(err)
	}
	if err := queries.CreatePingTarget(db, &queries.PingTarget{ID: "isp", Kind: "internet", Address: "198.51.100.1", Enabled: true}); err != nil {
		t.Fatal(err)
	}
}

// newLink builds the pair. central (nil: a new, seeded database) is
// central's database.
func newLink(t *testing.T, central *sql.DB) *link {
	t.Helper()
	l := &link{t: t, edge: dbtest.Open(t), central: central}
	seed(t, l.edge)
	if _, err := queries.EnsureOutbox(l.edge, "k1m", func() string { return "epoch-1" }); err != nil {
		t.Fatal(err)
	}
	l.sink = ingest.NewSink(l.edge, nil)
	l.sink.UseOutbox(nil)
	if l.central == nil {
		l.central = dbtest.Open(t)
		seed(t, l.central)
	}
	l.serve()
	return l
}

// serve (re)starts central's server over l.central and points a new uplink
// at it.
func (l *link) serve() {
	l.listen()
	l.up = New(l.edge, l.srv.URL, "k1m", token)
}

// listen (re)starts central's server over l.central.
func (l *link) listen() {
	hub := edgehub.New(l.central, nil, map[string]string{"k1m": token})
	if l.live != nil {
		hub.UseLive(l.live)
	}
	if l.seedFrom != "" {
		hub.UseSeed(edgehub.Seed{From: l.seedFrom, DBPath: l.centralPath, Restart: func() { l.restarts <- struct{}{} }})
	}
	l.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(l.posts.Add(1))
		if l.away.Load() {
			http.Error(w, "no upstream", http.StatusServiceUnavailable)
			return
		}
		if l.refuse != nil {
			if status := l.refuse(r); status != 0 {
				http.Error(w, "refused on the way", status)
				return
			}
		}
		if l.answers != nil {
			if status := l.answers(n); status != 0 {
				// Central handles the post; its answer does not get through.
				hub.ServeHTTP(httptest.NewRecorder(), r)
				http.Error(w, "the answer was lost", status)
				return
			}
		}
		hub.ServeHTTP(w, r)
	}))
	l.t.Cleanup(l.srv.Close)
}

func down(iface string) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindLoopEvent, Subject: "sw", ObservedAt: readAt,
		Body: edgeproto.LoopEvent{Type: "port_link_down", Severity: "warn", Interface: iface}}
}

func pinged() edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindProbePing, Subject: "isp", ObservedAt: readAt,
		Body: edgeproto.ProbePing{FromHost: true, Address: "198.51.100.1", Sent: 5, Received: 5}}
}

// reads emits obs on the edge, each Emit one transaction.
func (l *link) reads(obs ...edgeproto.Observation) {
	l.t.Helper()
	for _, o := range obs {
		if err := l.sink.Emit(context.Background(), nil, o); err != nil {
			l.t.Fatal(err)
		}
	}
}

// drain passes until the outbox holds nothing new and returns how many
// records went in how many posts.
func (l *link) drain() (records, posts int) {
	l.t.Helper()
	for range 100 {
		n, err := l.up.Pass(context.Background())
		if err != nil {
			l.t.Fatalf("pass: %v", err)
		}
		if n == 0 {
			return records, posts
		}
		records += n
		posts++
	}
	l.t.Fatal("the outbox never emptied")
	return 0, 0
}

func ifaces(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT port_interface FROM loop_events ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func count(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func acked(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	meta, _, err := queries.GetOutboxMeta(db)
	if err != nil {
		t.Fatal(err)
	}
	return meta.AckedSeq
}

// What the edge reads arrives at central: the same rows, in the same order,
// a batch at a time, and the edge knows how far central has them.
func TestUplinkCarriesTheOutboxToCentral(t *testing.T) {
	l := newLink(t, nil)
	l.up.batchRecords = 3
	var want []string
	for i := range 7 {
		want = append(want, fmt.Sprintf("ether%d", i+1))
		l.reads(down(want[i]))
	}
	l.reads(pinged())
	records, posts := l.drain()
	if records != 8 || posts != 3 {
		t.Fatalf("sent %d records in %d posts, want 8 in 3 (batches of 3)", records, posts)
	}
	if got := ifaces(t, l.central); !slices.Equal(got, want) {
		t.Errorf("central's loop events = %q, want %q", got, want)
	}
	if n := count(t, l.central, "ping_samples"); n != 1 {
		t.Errorf("central has %d ping samples, want 1", n)
	}
	if got := acked(t, l.edge); got != 8 {
		t.Errorf("the edge has central's confirmation up to %d, want 8", got)
	}
	// Nothing new: nothing is posted.
	before := l.posts.Load()
	if n, err := l.up.Pass(context.Background()); err != nil || n != 0 || l.posts.Load() != before {
		t.Errorf("a pass with nothing new: %d records, %v, %d posts", n, err, l.posts.Load()-before)
	}
	// And the stream goes on.
	l.reads(down("ether8"))
	if records, _ := l.drain(); records != 1 || count(t, l.central, "loop_events") != 8 {
		t.Errorf("after one more read: sent %d, central has %d loop events; want 1 and 8", records, count(t, l.central, "loop_events"))
	}
}

// Central applies a batch and its answer is lost. The edge sends the batch
// again; central stores each record once all the same.
func TestALostAnswerDoesNotCountARecordTwice(t *testing.T) {
	l := newLink(t, nil)
	l.answers = func(n int) int {
		if n == 1 {
			return http.StatusBadGateway
		}
		return 0
	}
	l.reads(down("ether1"), down("ether2"), pinged())
	if _, err := l.up.Pass(context.Background()); err == nil {
		t.Fatal("a pass whose answer was lost reported success")
	}
	if n, got := count(t, l.central, "loop_events"), acked(t, l.edge); n != 2 || got != 0 {
		t.Fatalf("after the lost answer: central has %d loop events, the edge a confirmation up to %d; want 2 and 0", n, got)
	}
	l.reads(down("ether3"))
	if records, _ := l.drain(); records != 4 {
		t.Fatalf("sent again: %d records, want all 4 (the three unconfirmed and the new one)", records)
	}
	if got := ifaces(t, l.central); !slices.Equal(got, []string{"ether1", "ether2", "ether3"}) {
		t.Errorf("central's loop events = %q, want each once", got)
	}
	if n := count(t, l.central, "ping_samples"); n != 1 {
		t.Errorf("central has %d ping samples, want 1", n)
	}
	if got := acked(t, l.edge); got != 4 {
		t.Errorf("confirmed up to %d, want 4", got)
	}
}

// copyOf is a consistent copy of db, opened as a database of its own: what
// a backup of the edge's database gives.
func copyOf(t *testing.T, db *sql.DB) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "copy.db")
	if _, err := db.Exec(`VACUUM INTO ?`, path); err != nil {
		t.Fatal(err)
	}
	out, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { out.Close() })
	return out
}

// Central starts from a copy of the edge's database. The copy holds the rows
// of everything read before it and the outbox that numbered them, so central
// continues the stream exactly after the copy: what was read before is not
// applied again, what is read after arrives.
func TestCentralContinuesFromACopyOfTheEdgesDatabase(t *testing.T) {
	l := newLink(t, nil)
	l.reads(down("ether1"), down("ether2"), pinged())

	l.srv.Close()
	l.central = copyOf(t, l.edge)
	stream, adopted, err := queries.AdoptCopiedOutbox(l.central, time.Now())
	if err != nil || !adopted || stream.EdgeID != "k1m" || stream.AppliedSeq != 3 {
		t.Fatalf("adopting the copied outbox: %+v, %v, %v; want edge k1m at 3", stream, adopted, err)
	}
	l.serve()

	l.reads(down("ether3"), pinged())
	// The edge never had a confirmation: it sends all five. Central takes
	// the two it does not have.
	if records, _ := l.drain(); records != 5 {
		t.Fatalf("sent %d records, want the 5 the edge holds", records)
	}
	if got := ifaces(t, l.central); !slices.Equal(got, []string{"ether1", "ether2", "ether3"}) {
		t.Errorf("central's loop events = %q, want the copy's two and the new one", got)
	}
	if n := count(t, l.central, "ping_samples"); n != 2 {
		t.Errorf("central has %d ping samples, want 2", n)
	}
	if got := acked(t, l.edge); got != 5 {
		t.Errorf("the edge has central's confirmation up to %d, want 5", got)
	}
	// Central is no edge: the copied outbox is not its own to send.
	if n := count(t, l.central, "edge_outbox"); n != 0 {
		t.Errorf("central still holds %d records of the copied outbox", n)
	}
}

// Central comes back from a backup taken earlier: it holds less of the
// stream than it once confirmed. It says so, the edge goes back to where
// central stands and sends from there what it still has.
func TestCentralRestoredFromABackupIsSentTheRestAgain(t *testing.T) {
	l := newLink(t, nil)
	l.reads(down("ether1"), down("ether2"))
	l.drain()
	backup := copyOf(t, l.central) // central as it was after two records
	l.reads(down("ether3"), down("ether4"))
	l.drain()
	if got := acked(t, l.edge); got != 4 {
		t.Fatalf("confirmed up to %d, want 4", got)
	}

	l.srv.Close()
	l.central = backup
	l.serve()
	l.reads(down("ether5"))
	if n, err := l.up.Pass(context.Background()); err != nil || n != 0 {
		t.Fatalf("the pass that learns central is behind: %d records, %v; want none sent as new", n, err)
	}
	if got := acked(t, l.edge); got != 2 {
		t.Fatalf("after central said it is behind the edge counts %d as confirmed, want 2", got)
	}
	if n := count(t, l.central, "loop_events"); n != 2 {
		t.Fatalf("central applied the newer record before the older ones: %d loop events, want 2", n)
	}
	if records, _ := l.drain(); records != 3 {
		t.Fatalf("sent again: %d records, want 3 (ether3, ether4, ether5)", records)
	}
	if got := ifaces(t, l.central); !slices.Equal(got, []string{"ether1", "ether2", "ether3", "ether4", "ether5"}) {
		t.Errorf("central's loop events = %q, want all five in order", got)
	}
}

// Central down, or refusing: the outbox keeps everything, the pass says
// why, and nothing is lost when central is back.
func TestUplinkKeepsWhatCentralDoesNotTake(t *testing.T) {
	l := newLink(t, nil)
	l.reads(down("ether1"), down("ether2"))

	// Another edge's token, and none at all.
	for _, bad := range []string{"another-token-of-thirty-two-chars!!", ""} {
		l.up.token = bad
		if _, err := l.up.Pass(context.Background()); err == nil || !strings.Contains(err.Error(), "refuses this edge") {
			t.Errorf("token %q: %v, want central's refusal said", bad, err)
		}
	}
	// An outbox that is another edge's is not sent at all.
	l.up.token, l.up.edge = token, "site2"
	before := l.posts.Load()
	if _, err := l.up.Pass(context.Background()); err == nil || !strings.Contains(err.Error(), "not edge site2's") || l.posts.Load() != before {
		t.Errorf("an uplink for site2 over k1m's outbox: %v, %d posts; want it refused here, nothing posted", err, l.posts.Load()-before)
	}
	l.up.edge = "k1m"

	// An answer that is not central's — something in between said 200 —
	// confirms nothing.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("<html>welcome</html>")) }))
	l.up.url = other.URL
	if _, err := l.up.Pass(context.Background()); err == nil || acked(t, l.edge) != 0 {
		t.Errorf("a 200 that is no answer: %v, confirmed up to %d; want an error and nothing confirmed", err, acked(t, l.edge))
	}
	other.Close()
	l.up.url = l.srv.URL

	// Central gone.
	l.srv.Close()
	if _, err := l.up.Pass(context.Background()); err == nil || !strings.Contains(err.Error(), "not reachable") {
		t.Errorf("central down: %v, want it said", err)
	}
	if n, got := count(t, l.central, "loop_events"), acked(t, l.edge); n != 0 || got != 0 {
		t.Fatalf("central has %d loop events, the edge a confirmation up to %d; want none", n, got)
	}
	if n, _, _ := queries.OutboxPending(l.edge); n != 2 {
		t.Fatalf("the outbox holds %d unconfirmed records, want both", n)
	}

	l.serve()
	if records, _ := l.drain(); records != 2 || count(t, l.central, "loop_events") != 2 {
		t.Errorf("central back: sent %d, central has %d; want 2 and 2", records, count(t, l.central, "loop_events"))
	}
}

// A batch central finds too large is sent in halves; a single record it
// finds too large is an error that names it.
func TestUplinkHalvesABatchCentralFindsTooLarge(t *testing.T) {
	l := newLink(t, nil)
	for i := range 8 {
		l.reads(down(fmt.Sprintf("ether%d", i+1)))
	}
	l.up.batchRecords = 8
	sizes := []int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
	}))
	defer srv.Close()
	l.up.url = srv.URL
	for range 5 {
		_, err := l.up.Pass(context.Background())
		if err == nil {
			t.Fatal("a pass central refused as too large reported success")
		}
		sizes = append(sizes, l.up.batchRecords)
	}
	if !slices.Equal(sizes, []int{4, 2, 1, 1, 1}) {
		t.Errorf("batch sizes after each refusal = %v, want 4, 2, 1, 1, 1", sizes)
	}
	if _, err := l.up.Pass(context.Background()); err == nil || !strings.Contains(err.Error(), "record 1 too large") {
		t.Errorf("one record too large: %v, want the record named", err)
	}
	if got := acked(t, l.edge); got != 0 {
		t.Errorf("confirmed up to %d after refusals", got)
	}
}

// The edge's database is restored from a backup. Its outbox counts as it
// did when the backup was taken, while central holds what was numbered after
// it. The start after the restore numbers from the clock on, so what the
// edge reads from then is new to central — not lost under numbers central
// has already seen.
func TestAnEdgeRestoredFromABackupLosesNothingNew(t *testing.T) {
	l := newLink(t, nil)
	l.reads(down("ether1"), down("ether2"))
	l.drain()
	backup := copyOf(t, l.edge) // the outbox at 2, both confirmed
	l.reads(down("ether3"), down("ether4"))
	l.drain()
	if n := count(t, l.central, "loop_events"); n != 4 {
		t.Fatalf("central has %d loop events before the restore, want 4", n)
	}

	// The restore, and the start after it (Manager.useOutbox).
	l.edge = backup
	if err := queries.AdvanceOutbox(l.edge, time.Now().UnixMicro()); err != nil {
		t.Fatal(err)
	}
	l.sink = ingest.NewSink(l.edge, nil)
	l.sink.UseOutbox(nil)
	l.up = New(l.edge, l.srv.URL, "k1m", token)

	l.reads(down("ether5"), down("ether6"))
	if records, _ := l.drain(); records != 2 {
		t.Fatalf("after the restore %d records were sent, want the 2 read since", records)
	}
	if got := ifaces(t, l.central); !slices.Equal(got, []string{"ether1", "ether2", "ether3", "ether4", "ether5", "ether6"}) {
		t.Errorf("central's loop events = %q, want what it had and the two read after the restore", got)
	}
}

// run drives up.Run with a scripted clock: step is called with the number
// and the length of each wait, and Run is stopped once it returns false.
func run(t *testing.T, up *Uplink, step func(n int, d time.Duration) bool) (waits []time.Duration) {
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
	go func() { up.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
	return waits
}

// Run sends what there is, waits when there is nothing, backs off while
// central is away and picks up again — until it is stopped.
func TestUplinkRuns(t *testing.T) {
	l := newLink(t, nil)
	l.reads(down("ether1"), down("ether2"))
	outage := func(iface string) {
		l.away.Store(true)
		if err := l.sink.Emit(context.Background(), nil, down(iface)); err != nil {
			t.Error(err)
		}
	}
	waits := run(t, l.up, func(n int, _ time.Duration) bool {
		switch n {
		case 1: // the pause after the first two: central goes away, and more is read
			outage("ether3")
		case 3: // two failed tries later central is back
			l.away.Store(false)
		case 4: // the pause after the third record: a second outage
			outage("ether4")
		case 5: // one failed try
			l.away.Store(false)
		case 6: // everything is sent
			return false
		}
		return true
	})
	// The second outage starts from the short retry again.
	if want := []time.Duration{idleWait, retryFirst, 2 * retryFirst, idleWait, retryFirst, idleWait}; !slices.Equal(waits, want) {
		t.Errorf("waits = %v, want %v: a pause, two growing retries, a pause, the first retry again, a pause", waits, want)
	}
	if got := ifaces(t, l.central); !slices.Equal(got, []string{"ether1", "ether2", "ether3", "ether4"}) {
		t.Errorf("central's loop events = %q, want all four", got)
	}
}

// While the edge keeps up, a batch is followed by a pause in which the next
// gathers; a backlog is sent batch after batch without one.
func TestUplinkSendsABacklogWithoutPausing(t *testing.T) {
	for name, c := range map[string]struct {
		catchUpAt   int64
		atFirstWait int
	}{
		"a backlog":  {catchUpAt: 2, atFirstWait: 8}, // 3 sent, 5 wait; 3 sent, 2 wait; 2 sent, none: pause
		"keeping up": {catchUpAt: 100, atFirstWait: 3},
	} {
		l := newLink(t, nil)
		for i := range 8 {
			l.reads(down(fmt.Sprintf("ether%d", i+1)))
		}
		l.up.batchRecords, l.up.catchUpAt = 3, c.catchUpAt
		got := -1
		run(t, l.up, func(n int, d time.Duration) bool {
			if n == 1 {
				got = count(t, l.central, "loop_events")
				if d != idleWait {
					t.Errorf("%s: the first wait is %v, want the pause between batches", name, d)
				}
			}
			return false
		})
		if got != c.atFirstWait {
			t.Errorf("%s: central has %d records at the uplink's first pause, want %d", name, got, c.atFirstWait)
		}
	}
}

// The pause after a failure grows to a minute and no further, and a central
// that refuses the edge is not asked again before that.
func TestUplinkBacksOff(t *testing.T) {
	l := newLink(t, nil)
	l.reads(down("ether1"))
	l.away.Store(true)
	waits := run(t, l.up, func(n int, _ time.Duration) bool { return n < 8 })
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second,
		time.Minute, time.Minute, time.Minute}
	if !slices.Equal(waits, want) {
		t.Errorf("waits while central is away = %v, want %v", waits, want)
	}

	l.away.Store(false)
	l.up.token = "a-token-central-does-not-know-0123456789"
	if waits := run(t, l.up, func(n int, _ time.Duration) bool { return n < 2 }); !slices.Equal(waits, []time.Duration{retryMax, retryMax}) {
		t.Errorf("waits while central refuses the edge = %v, want %v each time", waits, retryMax)
	}
	if n := count(t, l.central, "loop_events"); n != 0 {
		t.Errorf("central stored %d records from an edge it refused", n)
	}
}
