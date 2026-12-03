package edgehub

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/ingest"
)

const (
	tokenK1M   = "the-token-of-edge-k1m-0123456789abcdef"
	tokenSite2 = "the-token-of-edge-site2-0123456789abc"
)

var tokens = map[string]string{"k1m": tokenK1M, "site2": tokenSite2}

// received is a Receiver that records what it was handed and answers as
// told.
type received struct {
	calls   int
	stream  ingest.Stream
	after   int64
	batch   []ingest.Sequenced
	applied int64
	err     error
}

func (r *received) Receive(_ context.Context, stream ingest.Stream, after int64, batch []ingest.Sequenced, _ time.Time) (int64, error) {
	r.calls++
	r.stream, r.after, r.batch = stream, after, batch
	return r.applied, r.err
}

func record(iface string) edgeproto.Record {
	rec, err := edgeproto.Encode(edgeproto.Observation{Kind: edgeproto.KindLoopEvent, Subject: "sw",
		ObservedAt: time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC),
		Body:       edgeproto.LoopEvent{Type: "port_link_down", Severity: "warn", Interface: iface}})
	if err != nil {
		panic(err)
	}
	return rec
}

func batchOf(edge string, after int64, n int) Batch {
	b := Batch{Edge: edge, Epoch: "epoch-1", After: after}
	for i := range n {
		b.Records = append(b.Records, ingest.Sequenced{Seq: after + int64(i) + 1, Record: record("ether1")})
	}
	return b
}

// post sends body to the handler as an edge would and returns the status
// and the answer.
func post(t *testing.T, h http.Handler, token string, body []byte, gz bool) (int, Answer) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, RecordsPath, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if gz {
		req.Header.Set("Content-Encoding", "gzip")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var ans Answer
	if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil {
		t.Fatalf("the answer %q is not JSON: %v", w.Body.String(), err)
	}
	return w.Code, ans
}

func jsonOf(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func gzipped(raw []byte) []byte {
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	_, _ = zw.Write(raw)
	_ = zw.Close()
	return b.Bytes()
}

// An edge's batch reaches the receiver as it was sent — plain or gzip —
// under the edge its token names, and the answer says how far the stream is
// applied.
func TestABatchIsHandedToTheReceiver(t *testing.T) {
	for _, gz := range []bool{false, true} {
		recv := &received{applied: 12}
		h := NewOn(recv, tokens, time.Now)
		body := jsonOf(t, batchOf("k1m", 9, 3))
		if gz {
			body = gzipped(body)
		}
		status, ans := post(t, h, tokenK1M, body, gz)
		if status != http.StatusOK || ans.AppliedSeq != 12 || ans.Error != "" {
			t.Fatalf("gzip %v: %d %+v, want 200 and applied_seq 12", gz, status, ans)
		}
		if recv.stream != (ingest.Stream{Edge: "k1m", Epoch: "epoch-1"}) || recv.after != 9 || len(recv.batch) != 3 ||
			recv.batch[0].Seq != 10 || recv.batch[2].Seq != 12 || recv.batch[0].Record.Kind != edgeproto.KindLoopEvent {
			t.Errorf("gzip %v: the receiver got stream %+v after %d: %+v", gz, recv.stream, recv.after, recv.batch)
		}
	}
}

// Only an edge central knows writes, and only its own stream.
func TestOnlyAnEdgeWithItsTokenWrites(t *testing.T) {
	recv := &received{}
	h := NewOn(recv, tokens, time.Now)
	body := jsonOf(t, batchOf("k1m", 0, 1))
	for name, token := range map[string]string{
		"no token":              "",
		"a token no edge has":   "some-other-token-0123456789abcdefghij",
		"a prefix of the token": tokenK1M[:len(tokenK1M)-1],
		"the token and more":    tokenK1M + "x",
	} {
		if status, ans := post(t, h, token, body, false); status != http.StatusUnauthorized || ans.Error == "" {
			t.Errorf("%s: %d %+v, want 401", name, status, ans)
		}
	}
	// Another edge's token does not write this edge's stream.
	if status, _ := post(t, h, tokenSite2, body, false); status != http.StatusForbidden {
		t.Errorf("site2's token on k1m's stream: %d, want 403", status)
	}
	if recv.calls != 0 {
		t.Fatalf("a refused post reached the receiver %d times", recv.calls)
	}
	// "Bearer" is the scheme: the bare token is none.
	req := httptest.NewRequest(http.MethodPost, RecordsPath, bytes.NewReader(body))
	req.Header.Set("Authorization", tokenK1M)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("a token without the Bearer scheme: %d, want 401", w.Code)
	}
	// With no edge configured nobody writes, whatever is sent.
	none := NewOn(recv, nil, time.Now)
	if status, _ := post(t, none, tokenK1M, body, false); status != http.StatusUnauthorized {
		t.Errorf("no edges configured: %d, want 401", status)
	}
}

// What is no batch is refused before the receiver sees it.
func TestWhatIsNoBatchIsRefused(t *testing.T) {
	recv := &received{}
	h := NewOn(recv, tokens, time.Now)
	noEpoch := batchOf("k1m", 0, 1)
	noEpoch.Epoch = ""
	negative := batchOf("k1m", 0, 1)
	negative.After = -1
	for name, c := range map[string]struct {
		body []byte
		gz   bool
		want int
	}{
		"not JSON":                    {[]byte("records, lots of them"), false, http.StatusBadRequest},
		"said to be gzip, but is not": {jsonOf(t, batchOf("k1m", 0, 1)), true, http.StatusBadRequest},
		"gzip cut short":              {gzipped(jsonOf(t, batchOf("k1m", 0, 1)))[:20], true, http.StatusBadRequest},
		"no epoch":                    {jsonOf(t, noEpoch), false, http.StatusBadRequest},
		"a negative after":            {jsonOf(t, negative), false, http.StatusBadRequest},
	} {
		if status, ans := post(t, h, tokenK1M, c.body, c.gz); status != c.want || ans.Error == "" {
			t.Errorf("%s: %d %+v, want %d with a reason", name, status, ans, c.want)
		}
	}
	if recv.calls != 0 {
		t.Fatalf("a refused post reached the receiver %d times", recv.calls)
	}

	// Other methods and other paths.
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, RecordsPath, http.StatusMethodNotAllowed},
		{http.MethodPost, RecordsPath + "/more", http.StatusNotFound},
	} {
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Header.Set("Authorization", "Bearer "+tokenK1M)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != c.want {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, w.Code, c.want)
		}
	}
}

// A post above the limits is refused as too large — as sent, and as it
// inflates: a small gzip body may hold any amount of zeros.
func TestAPostAboveTheLimitsIsTooLarge(t *testing.T) {
	origBody, origInflated := bodyLimit, inflatedLimit
	t.Cleanup(func() { bodyLimit, inflatedLimit = origBody, origInflated })
	recv := &received{}
	h := NewOn(recv, tokens, time.Now)
	body := jsonOf(t, batchOf("k1m", 0, 50))

	bodyLimit, inflatedLimit = len(body)-1, 1<<20
	if status, _ := post(t, h, tokenK1M, body, false); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a body above the limit: %d, want 413", status)
	}
	// The same batch fits compressed, and is then too large inflated.
	bodyLimit, inflatedLimit = len(body)-1, len(body)-1
	packed := gzipped(body)
	if len(packed) >= bodyLimit {
		t.Fatalf("the test's batch does not compress: %d of %d bytes", len(packed), len(body))
	}
	if status, _ := post(t, h, tokenK1M, packed, true); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a body that inflates above the limit: %d, want 413", status)
	}
	if recv.calls != 0 {
		t.Fatalf("a post that was too large reached the receiver")
	}
	// At the limit it passes.
	bodyLimit, inflatedLimit = len(packed), len(body)
	if status, _ := post(t, h, tokenK1M, packed, true); status != http.StatusOK || recv.calls != 1 {
		t.Errorf("a post at the limits: %d, %d calls; want 200 and one", status, recv.calls)
	}
}

// counting counts what is read through it.
type counting struct {
	r io.Reader
	n int
}

func (c *counting) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// A body that inflates beyond the limit is refused without being read to its
// end: what central holds of a post is bounded, whatever the post holds.
func TestABodyThatInflatesTooFarIsNotReadToItsEnd(t *testing.T) {
	origBody, origInflated := bodyLimit, inflatedLimit
	t.Cleanup(func() { bodyLimit, inflatedLimit = origBody, origInflated })
	// A megabyte that does not compress.
	raw := make([]byte, 1<<20)
	rnd := rand.New(rand.NewPCG(1, 2))
	for i := range raw {
		raw[i] = byte(rnd.Uint32())
	}
	packed := gzipped(raw)
	bodyLimit, inflatedLimit = 2<<20, 64<<10

	body := &counting{r: bytes.NewReader(packed)}
	req := httptest.NewRequest(http.MethodPost, RecordsPath, body)
	req.Header.Set("Authorization", "Bearer "+tokenK1M)
	req.Header.Set("Content-Encoding", "gzip")
	w := httptest.NewRecorder()
	recv := &received{}
	NewOn(recv, tokens, time.Now).ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge || recv.calls != 0 {
		t.Fatalf("answer %d, %d calls; want 413 and the receiver not reached", w.Code, recv.calls)
	}
	if body.n > len(packed)/2 {
		t.Errorf("%d of the body's %d bytes were read to refuse it at a limit of %d inflated", body.n, len(packed), inflatedLimit)
	}
}

// What the receiver says becomes the edge's answer: where central stands
// when it is behind, a refusal of a batch out of order, and — for anything
// else — the word to send the batch again, without what went wrong inside.
func TestTheReceiversErrorsAnswerTheEdge(t *testing.T) {
	for name, c := range map[string]struct {
		err     error
		applied int64
		status  int
		seq     int64
	}{
		"central is behind": {&ingest.BehindError{Stream: ingest.Stream{Edge: "k1m", Epoch: "epoch-1"}, Applied: 4, After: 9}, 4,
			http.StatusConflict, 4},
		"numbers that do not grow": {ingest.ErrBadBatch, 4, http.StatusBadRequest, 4},
		"the database fails":       {errors.New("disk I/O error at /data/mikrotik-nms.db"), 4, http.StatusInternalServerError, 4},
	} {
		h := NewOn(&received{applied: c.applied, err: c.err}, tokens, time.Now)
		status, ans := post(t, h, tokenK1M, jsonOf(t, batchOf("k1m", 9, 1)), false)
		if status != c.status || ans.AppliedSeq != c.seq || ans.Error == "" {
			t.Errorf("%s: %d %+v, want %d with applied_seq %d", name, status, ans, c.status, c.seq)
		}
		if strings.Contains(ans.Error, "/data/") {
			t.Errorf("%s: the answer tells the edge what failed inside: %q", name, ans.Error)
		}
	}
}

// New's handler applies to the database: a batch posted twice is stored
// once, and the second answer is the first's.
func TestTheHandlerAppliesThroughIngest(t *testing.T) {
	db := dbtest.Open(t)
	if _, err := db.Exec(`INSERT INTO devices (id, address) VALUES ('sw', '192.0.2.1')`); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(db, nil, tokens))
	defer srv.Close()
	body := gzipped(jsonOf(t, batchOf("k1m", 0, 3)))
	for range 2 {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+RecordsPath, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokenK1M)
		req.Header.Set("Content-Encoding", "gzip")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		var ans Answer
		if err := json.Unmarshal(raw, &ans); err != nil || res.StatusCode != http.StatusOK || ans.AppliedSeq != 3 {
			t.Fatalf("answer %d %s (%v), want 200 and applied_seq 3", res.StatusCode, raw, err)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM loop_events`).Scan(&n); err != nil || n != 3 {
		t.Errorf("%d loop events stored (%v), want 3", n, err)
	}
	streams, err := queries.ListEdgeStreams(db)
	if err != nil || len(streams) != 1 || streams[0].EdgeID != "k1m" || streams[0].AppliedSeq != 3 {
		t.Errorf("streams = %+v (%v), want k1m at 3", streams, err)
	}
}

// In front of the browsers' router the handler takes its own path and
// nothing else: every other request reaches the router as it was sent.
func TestBeforeLeavesEveryOtherRequestToTheRouter(t *testing.T) {
	recv := &received{applied: 1}
	var seen []string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	})
	h := NewOn(recv, tokens, time.Now).Before(next)
	for _, path := range []string{"/api/v1/health", "/api/v1//devices", "/api/edge/v1/records/", "/api/edge/v1", "/"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusTeapot {
			t.Errorf("GET %s: %d, want the router's answer", path, w.Code)
		}
	}
	if want := []string{"GET /api/v1/health", "GET /api/v1//devices", "GET /api/edge/v1/records/", "GET /api/edge/v1", "GET /"}; strings.Join(seen, ", ") != strings.Join(want, ", ") {
		t.Errorf("the router saw %q, want %q", seen, want)
	}
	if status, ans := post(t, h, tokenK1M, jsonOf(t, batchOf("k1m", 0, 1)), false); status != http.StatusOK || ans.AppliedSeq != 1 || recv.calls != 1 {
		t.Errorf("a batch through the front handler: %d %+v, %d calls", status, ans, recv.calls)
	}
	if len(seen) != 5 {
		t.Errorf("the edge's post reached the router: %q", seen)
	}
	// The seed's path is the handler's too.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPut, SeedPath+"?offset=0", strings.NewReader("x")))
	if w.Code != http.StatusUnauthorized || len(seen) != 5 {
		t.Errorf("a seed request without a token: %d, the router saw %d requests; want the handler's 401", w.Code, len(seen))
	}
}
