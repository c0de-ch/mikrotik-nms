package edgelink

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database"
	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/ingest"
)

// newSeedLink is an edge with its device, its probe and its outbox, and a
// central that holds nothing — a new database in a file of its own — which
// takes its database from seedFrom ("": from nobody). The uplink may write a
// copy of the edge's database.
func newSeedLink(t *testing.T, seedFrom string) *link {
	t.Helper()
	l := &link{t: t, edge: dbtest.Open(t), seedFrom: seedFrom, restarts: make(chan struct{}, 4)}
	seed(t, l.edge)
	if _, err := queries.EnsureOutbox(l.edge, "k1m", func() string { return "epoch-1" }); err != nil {
		t.Fatal(err)
	}
	l.sink = ingest.NewSink(l.edge, nil)
	l.sink.UseOutbox(nil)
	l.centralPath = filepath.Join(t.TempDir(), "central.db")
	db, err := database.OpenFresh(l.centralPath)
	if err != nil {
		t.Fatal(err)
	}
	l.central = db
	t.Cleanup(func() { l.central.Close() })
	l.serve()
	l.up.UseSnapshots(filepath.Join(t.TempDir(), "edge.db.seed-out"))
	return l
}

// restartCentral is what central's supervisor and its next start do once a
// seed is complete: the process stops, the seed is put in the database's
// place, the copied outbox becomes the point the stream continues from, and
// central listens again.
func (l *link) restartCentral() {
	l.t.Helper()
	select {
	case <-l.restarts:
	case <-time.After(5 * time.Second):
		l.t.Fatal("central was not told to start again")
	}
	l.srv.Close()
	l.central.Close()
	if _, adopted, err := database.AdoptSeed(l.centralPath, time.Now()); err != nil || !adopted {
		l.t.Fatalf("central's start: seed adopted %v, %v", adopted, err)
	}
	db, err := database.Open(l.centralPath)
	if err != nil {
		l.t.Fatal(err)
	}
	l.central = db
	if stream, adopted, err := queries.AdoptCopiedOutbox(db, time.Now()); err != nil || !adopted || stream.EdgeID != "k1m" {
		l.t.Fatalf("central's start: the copied outbox adopted as %+v (%v, %v)", stream, adopted, err)
	}
	l.listen()
	l.up.url = l.srv.URL
}

func noFile(path string) bool {
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

// A central that holds nothing, and takes this edge's database, is sent it:
// in parts, as of one moment, outbox included. It starts again onto it — it
// has the edge's devices, probes and everything read so far — and the stream
// goes on from exactly there: nothing twice, nothing missing.
func TestAnEmptyCentralIsSentTheEdgesDatabase(t *testing.T) {
	l := newSeedLink(t, "k1m")
	l.up.seedPart = 16 << 10
	l.reads(down("ether1"), down("ether2"), pinged())
	// A copy an earlier run was cut off writing is in the way of nothing.
	if err := os.WriteFile(l.up.snapshot, []byte("half a copy"), 0o600); err != nil {
		t.Fatal(err)
	}

	if n, err := l.up.Pass(context.Background()); err != nil || n != 0 {
		t.Fatalf("the pass that seeds central: %d records, %v; want the copy sent and no record yet", n, err)
	}
	if l.posts.Load() < 5 {
		t.Errorf("the copy went in %d requests, want it in parts of %d bytes", l.posts.Load(), l.up.seedPart)
	}
	if !noFile(l.up.snapshot) {
		t.Error("the copy is still on the edge's disk")
	}
	l.restartCentral()

	// Central is the edge's database now.
	if got := ifaces(t, l.central); !slices.Equal(got, []string{"ether1", "ether2"}) {
		t.Fatalf("central's loop events after the seed = %q, want what the edge had read", got)
	}
	if n, m := count(t, l.central, "devices"), count(t, l.central, "ping_targets"); n != 1 || m != 1 {
		t.Fatalf("central has %d devices and %d probes, want the edge's one of each", n, m)
	}
	asides, _ := filepath.Glob(l.centralPath + ".before-seed-*")
	if len(asides) == 0 {
		t.Error("central's database from before the seed was not kept")
	}

	// And the stream goes on.
	l.reads(down("ether3"), pinged())
	if records, _ := l.drain(); records != 5 {
		t.Fatalf("sent %d records, want the 5 the edge holds (central has 3 of them in the copy)", records)
	}
	if got := ifaces(t, l.central); !slices.Equal(got, []string{"ether1", "ether2", "ether3"}) {
		t.Errorf("central's loop events = %q, want the copy's two and the new one, each once", got)
	}
	if n := count(t, l.central, "ping_samples"); n != 2 {
		t.Errorf("central has %d ping samples, want 2", n)
	}
	if n := count(t, l.central, "ingest_quarantine"); n != 0 {
		t.Errorf("central set %d records aside", n)
	}
	// It is asked for no copy again.
	if !noFile(l.up.snapshot) || len(l.restarts) != 0 {
		t.Error("a second copy was sent")
	}
}

// A central that holds nothing and takes no database from this edge is sent
// neither a copy nor records — records it could not store, and would count
// as taken. The uplink says what to do, and asks again a minute later.
func TestACentralThatTakesNoCopyIsSentNothing(t *testing.T) {
	l := newSeedLink(t, "")
	l.reads(down("ether1"), down("ether2"))
	_, err := l.up.Pass(context.Background())
	if !errors.Is(err, errNoCopy) || !strings.Contains(err.Error(), "MIKROTIK_NMS_EDGE_SEED") {
		t.Fatalf("pass = %v, want the refusal that names the setting", err)
	}
	if l.posts.Load() != 1 || !noFile(l.up.snapshot) || !noFile(database.SeedPartPath(l.centralPath)) {
		t.Errorf("%d requests, a copy written or sent: want the one batch and nothing else", l.posts.Load())
	}
	if n, got := count(t, l.central, "ingest_quarantine"), acked(t, l.edge); n != 0 || got != 0 {
		t.Errorf("central set %d records aside, the edge counts %d as confirmed; want neither", n, got)
	}
	if waits := run(t, l.up, func(n int, _ time.Duration) bool { return n < 2 }); !slices.Equal(waits, []time.Duration{retryMax, retryMax}) {
		t.Errorf("waits = %v, want %v each time: the answer is central's configuration", waits, retryMax)
	}
}

// A central that asks for a copy again right after it was sent one did not
// start from it: it is not sent another, over and over, but the uplink says
// so. Later it is.
func TestACopyIsNotSentAgainAtOnce(t *testing.T) {
	l := newSeedLink(t, "k1m")
	now := time.Date(2026, 12, 3, 23, 0, 0, 0, time.UTC)
	l.up.now = func() time.Time { return now }
	l.reads(down("ether1"))
	if _, err := l.up.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-l.restarts
	// Central loses the copy instead of starting from it.
	if err := os.Remove(database.SeedPath(l.centralPath)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(seedAgain - time.Second)
	before := l.posts.Load()
	if _, err := l.up.Pass(context.Background()); err == nil || !strings.Contains(err.Error(), "asks again") {
		t.Fatalf("pass = %v, want it said that central asks again", err)
	}
	if l.posts.Load() != before+1 || len(l.restarts) != 0 {
		t.Errorf("%d requests after central asked again, want the batch alone", l.posts.Load()-before)
	}
	now = now.Add(time.Second)
	if _, err := l.up.Pass(context.Background()); err != nil {
		t.Fatalf("a pass %s after the first copy: %v, want another sent", seedAgain, err)
	}
	l.restartCentral()
	if n := count(t, l.central, "devices"); n != 1 {
		t.Errorf("central has %d devices after the second copy", n)
	}
}

// A copy that is cut off on the way is removed here, and the next one starts
// from its beginning: central never keeps a mix of two.
func TestACopyCutOffIsSentAgainFromItsStart(t *testing.T) {
	l := newSeedLink(t, "k1m")
	l.up.seedPart = 16 << 10
	l.reads(down("ether1"))
	puts := 0
	l.refuse = func(r *http.Request) int {
		if r.Method == http.MethodPut {
			if puts++; puts == 3 {
				return http.StatusBadGateway
			}
		}
		return 0
	}
	if _, err := l.up.Pass(context.Background()); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("pass = %v, want the failed part said", err)
	}
	if !noFile(l.up.snapshot) || !noFile(database.SeedPath(l.centralPath)) || len(l.restarts) != 0 {
		t.Fatal("after a copy was cut off: it is still on the edge's disk, or central keeps it, or starts again")
	}
	// More is read before the next try: the next copy is another file.
	l.reads(down("ether2"))
	l.refuse = nil
	if _, err := l.up.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	l.restartCentral()
	if got := ifaces(t, l.central); !slices.Equal(got, []string{"ether1", "ether2"}) {
		t.Errorf("central's loop events = %q, want the second copy's", got)
	}
}

// Something on the way to central takes no request above a size the edge
// cannot know. A part refused as too large makes the next try cut the copy
// into smaller ones, down to a floor.
func TestACopyIsCutSmallerWhenItsPartsAreRefused(t *testing.T) {
	l := newSeedLink(t, "k1m")
	l.reads(down("ether1"))
	l.up.seedPart = 4 * minSeedPart
	const limit = minSeedPart + 1000 // what the proxy on the way lets through
	l.refuse = func(r *http.Request) int {
		if r.Method == http.MethodPut && r.ContentLength > limit {
			return http.StatusRequestEntityTooLarge
		}
		return 0
	}
	var sizes []int
	for range 2 {
		if _, err := l.up.Pass(context.Background()); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Fatalf("a pass whose parts are refused: %v, want it said", err)
		}
		sizes = append(sizes, l.up.seedPart)
	}
	if !slices.Equal(sizes, []int{2 * minSeedPart, minSeedPart}) {
		t.Fatalf("part sizes after each refusal = %v, want halved to %d", sizes, minSeedPart)
	}
	if _, err := l.up.Pass(context.Background()); err != nil {
		t.Fatalf("with parts of %d bytes: %v, want the copy sent", l.up.seedPart, err)
	}
	l.restartCentral()
	if n := count(t, l.central, "devices"); n != 1 {
		t.Errorf("central has %d devices after the copy", n)
	}

	// At the floor a refusal is central's answer, not a size to halve.
	m := newSeedLink(t, "k1m")
	m.reads(down("ether1"))
	m.up.seedPart = minSeedPart
	m.refuse = func(r *http.Request) int {
		if r.Method == http.MethodPut {
			return http.StatusRequestEntityTooLarge
		}
		return 0
	}
	if _, err := m.up.Pass(context.Background()); err == nil || m.up.seedPart != minSeedPart || !strings.Contains(err.Error(), "413") {
		t.Errorf("a refusal at the smallest part: %v, parts of %d; want the 413 said and the size kept", err, m.up.seedPart)
	}
}

// The copy holds the device logins and the users' password hashes: it leaves
// this host only encrypted. And an edge that was given no place to write it
// sends none.
func TestACopyGoesOverHTTPSOnly(t *testing.T) {
	for url, want := range map[string]bool{
		"https://central.example":      true,
		"https://192.0.2.7:8443":       true,
		"http://127.0.0.1:8080":        true,
		"http://localhost:8080":        true,
		"http://[::1]:8080":            true,
		"http://central.example":       false,
		"http://192.0.2.7":             false,
		"http://localhost.example.com": false,
		"://":                          false,
	} {
		if got := confidential(url); got != want {
			t.Errorf("confidential(%q) = %v, want %v", url, got, want)
		}
	}

	l := newSeedLink(t, "k1m")
	l.reads(down("ether1"))
	local := l.up.url
	l.up.url = "http://central.example"
	if err := l.up.seedCentral(context.Background()); err == nil || !strings.Contains(err.Error(), "https") {
		t.Errorf("a copy for a central over plain http: %v, want it refused", err)
	}
	l.up.url, l.up.snapshot = local, ""
	if _, err := l.up.Pass(context.Background()); err == nil || !strings.Contains(err.Error(), "no place") {
		t.Errorf("a copy from an edge without a place for it: %v, want it said", err)
	}
	if l.posts.Load() != 1 || len(l.restarts) != 0 {
		t.Errorf("%d requests, want the one batch and no copy", l.posts.Load())
	}
}

// Something on the way that answers 200 to everything is not a central that
// took the copy: the edge does not count it as sent.
func TestA200ThatIsNoAnswerIsNoCopyTaken(t *testing.T) {
	for name, answer := range map[string]func(w http.ResponseWriter, r *http.Request, got *int64){
		"to every part": func(w http.ResponseWriter, r *http.Request, _ *int64) {
			_, _ = w.Write([]byte("<html>welcome</html>"))
		},
		"to the completion": func(w http.ResponseWriter, r *http.Request, got *int64) {
			if r.Method == http.MethodPut {
				n, _ := io.Copy(io.Discard, r.Body)
				*got += n
				_, _ = fmt.Fprintf(w, `{"size":%d}`, *got)
				return
			}
			_, _ = w.Write([]byte("{}"))
		},
	} {
		l := newSeedLink(t, "k1m")
		l.up.seedPart = 16 << 10
		l.reads(down("ether1"))
		var got int64
		parts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == recordsPath {
				w.WriteHeader(http.StatusPreconditionRequired)
				_, _ = w.Write([]byte(`{"seed":true}`))
				return
			}
			if r.Method == http.MethodPut {
				parts++
			}
			answer(w, r, &got)
		}))
		l.up.url = srv.URL
		if _, err := l.up.Pass(context.Background()); err == nil {
			t.Errorf("a 200 that is no answer %s: the pass reported the copy sent", name)
		}
		if !l.up.seeded.IsZero() || !noFile(l.up.snapshot) {
			t.Errorf("a 200 that is no answer %s: the edge counts a copy as sent, or left it on disk", name)
		}
		// The first part that is not confirmed ends it: the rest of the
		// database is not sent to who knows where.
		if name == "to every part" && parts != 1 {
			t.Errorf("after a part that was not confirmed %d parts were sent, want that one", parts)
		}
		srv.Close()
	}
}
