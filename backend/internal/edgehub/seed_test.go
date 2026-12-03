package edgehub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database"
	"github.com/mikrotik-nms/backend/internal/database/queries"
)

// centralAt is a central over a database file of its own: empty, taking a
// seed from k1m. restarts counts the calls of Seed.Restart.
type centralAt struct {
	path     string
	db       *sql.DB
	h        *Handler
	restarts atomic.Int32
}

func newCentral(t *testing.T) *centralAt {
	t.Helper()
	c := &centralAt{path: filepath.Join(t.TempDir(), "central.db")}
	db, err := database.OpenFresh(c.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c.db = db
	c.h = New(db, nil, tokens).UseSeed(Seed{From: "k1m", DBPath: c.path, Restart: func() { c.restarts.Add(1) }})
	return c
}

// restarted waits for the restart a completed seed asks for.
func (c *centralAt) restarted(t *testing.T) {
	t.Helper()
	for range 200 {
		if c.restarts.Load() > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("central was not told to start again")
}

// edgeCopy is a snapshot of an edge's database as the uplink would send it:
// one device, and edge's outbox (none when edge is ""). change, when given,
// alters the database before the snapshot is taken.
func edgeCopy(t *testing.T, edge string, change func(db *sql.DB)) []byte {
	t.Helper()
	dir := t.TempDir()
	db, err := database.OpenFresh(filepath.Join(dir, "edge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO devices (id, address) VALUES ('sw', '192.0.2.1')`); err != nil {
		t.Fatal(err)
	}
	if edge != "" {
		if _, err := queries.EnsureOutbox(db, edge, func() string { return "epoch-1" }); err != nil {
			t.Fatal(err)
		}
	}
	if change != nil {
		change(db)
	}
	snap := filepath.Join(dir, "snapshot.db")
	if err := database.Snapshot(context.Background(), db, snap); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(snap)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// seedReq sends one request of a seed.
func seedReq(t *testing.T, h http.Handler, method, token, query string, body []byte) (int, Answer) {
	t.Helper()
	req := httptest.NewRequest(method, SeedPath+query, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var ans Answer
	if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil {
		t.Fatalf("the answer %q is not JSON: %v", w.Body.String(), err)
	}
	return w.Code, ans
}

func putPart(t *testing.T, h http.Handler, offset int, part []byte) (int, Answer) {
	t.Helper()
	return seedReq(t, h, http.MethodPut, tokenK1M, fmt.Sprintf("?offset=%d", offset), part)
}

func complete(t *testing.T, h http.Handler, raw []byte) (int, Answer) {
	t.Helper()
	sum := sha256.Sum256(raw)
	return seedReq(t, h, http.MethodPost, tokenK1M, "", jsonOf(t, SeedCommit{Size: int64(len(raw)), SHA256: hex.EncodeToString(sum[:])}))
}

// upload puts raw in parts of size n.
func upload(t *testing.T, h http.Handler, raw []byte, n int) {
	t.Helper()
	for offset := 0; offset < len(raw); offset += n {
		end := min(offset+n, len(raw))
		if status, ans := putPart(t, h, offset, raw[offset:end]); status != http.StatusOK || ans.Size != int64(end) {
			t.Fatalf("the part at %d: %d %+v, want 200 and size %d", offset, status, ans, end)
		}
	}
}

func fileIs(t *testing.T, path string, want []byte) bool {
	t.Helper()
	got, err := os.ReadFile(path)
	return err == nil && bytes.Equal(got, want)
}

func noFile(path string) bool {
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

// A central that holds no device takes no records: it would set aside every
// one that names a device, and count the stream as applied. It says that it
// starts from a copy first — and whether it takes that copy from this edge.
func TestAnEmptyCentralTakesNoRecords(t *testing.T) {
	c := newCentral(t)
	body := jsonOf(t, batchOf("k1m", 0, 2))
	status, ans := post(t, c.h, tokenK1M, body, false)
	if status != http.StatusPreconditionRequired || !ans.Seed || ans.Error == "" {
		t.Fatalf("k1m's batch to an empty central: %d %+v, want 428 asking for a copy", status, ans)
	}
	// site2 is an edge central knows, but not the one it takes a copy from.
	if status, ans := post(t, c.h, tokenSite2, jsonOf(t, batchOf("site2", 0, 2)), false); status != http.StatusPreconditionRequired || ans.Seed {
		t.Errorf("site2's batch: %d %+v, want 428 without the offer", status, ans)
	}
	var n int
	if err := c.db.QueryRow(`SELECT (SELECT COUNT(*) FROM ingest_quarantine) + (SELECT COUNT(*) FROM edge_streams)`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("the refused batches left %d rows behind (%v)", n, err)
	}

	// With a device there is something to store the records against.
	if _, err := c.db.Exec(`INSERT INTO devices (id, address) VALUES ('sw', '192.0.2.1')`); err != nil {
		t.Fatal(err)
	}
	if status, ans := post(t, c.h, tokenK1M, body, false); status != http.StatusOK || ans.AppliedSeq != 2 {
		t.Fatalf("with a device: %d %+v, want the batch applied", status, ans)
	}
	// And once the edge's stream is known, a central whose devices were all
	// deleted still takes it: nothing asks for a copy again.
	if _, err := c.db.Exec(`DELETE FROM devices`); err != nil {
		t.Fatal(err)
	}
	if status, _ := post(t, c.h, tokenK1M, jsonOf(t, batchOf("k1m", 2, 1)), false); status != http.StatusOK {
		t.Errorf("a batch after the devices were deleted: %d, want 200 (set aside, not a new copy)", status)
	}
	if status, ans := putPart(t, c.h, 0, []byte("x")); status != http.StatusConflict || ans.Error == "" {
		t.Errorf("a seed for a central that has the edge's stream: %d %+v, want 409", status, ans)
	}
}

// The copy arrives in parts, is checked and put where the next start finds
// it; central is told to start again, once, and takes nothing more until it
// has.
func TestASeedArrivesInPartsAndIsPutInPlace(t *testing.T) {
	c := newCentral(t)
	raw := edgeCopy(t, "k1m", nil)
	upload(t, c.h, raw, len(raw)/3+1)
	if !fileIs(t, database.SeedPartPath(c.path), raw) || !noFile(database.SeedPath(c.path)) {
		t.Fatal("before it is completed the copy is not the part file, or already in place")
	}
	status, ans := complete(t, c.h, raw)
	if status != http.StatusOK || !ans.Restarting || ans.Size != int64(len(raw)) {
		t.Fatalf("completing the seed: %d %+v, want 200 and restarting", status, ans)
	}
	c.restarted(t)
	if !fileIs(t, database.SeedPath(c.path), raw) || !noFile(database.SeedPartPath(c.path)) {
		t.Fatal("the completed copy is not where the next start looks for it")
	}
	// Until the restart: nothing more is taken.
	if status, _ := post(t, c.h, tokenK1M, jsonOf(t, batchOf("k1m", 0, 1)), false); status != http.StatusServiceUnavailable {
		t.Errorf("a batch while the copy waits: %d, want 503", status)
	}
	if status, _ := putPart(t, c.h, 0, raw[:10]); status != http.StatusServiceUnavailable {
		t.Errorf("another seed while the copy waits: %d, want 503", status)
	}
	if !fileIs(t, database.SeedPath(c.path), raw) {
		t.Error("the waiting copy was touched")
	}
	if n := c.restarts.Load(); n != 1 {
		t.Errorf("central was told to start again %d times", n)
	}

	// The next start puts it in place, and it is the edge's database.
	c.db.Close()
	if _, adopted, err := database.AdoptSeed(c.path, time.Now()); err != nil || !adopted {
		t.Fatalf("adopting the seed: %v, %v", adopted, err)
	}
	db, err := database.Open(c.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var id string
	if err := db.QueryRow(`SELECT id FROM devices`).Scan(&id); err != nil || id != "sw" {
		t.Errorf("central's device after the restart: %q (%v), want the edge's", id, err)
	}
}

// A part must follow exactly what central holds; offset 0 starts over. A
// part that is refused leaves the file as it was.
func TestSeedPartsMustFollow(t *testing.T) {
	origPart, origSize := seedPartLimit, seedSizeLimit
	t.Cleanup(func() { seedPartLimit, seedSizeLimit = origPart, origSize })
	c := newCentral(t)
	part := database.SeedPartPath(c.path)

	if status, ans := putPart(t, c.h, 10, []byte("late")); status != http.StatusConflict || ans.Size != 0 {
		t.Errorf("a part at 10 of nothing: %d %+v, want 409 and size 0", status, ans)
	}
	if status, ans := putPart(t, c.h, 0, []byte("hello")); status != http.StatusOK || ans.Size != 5 {
		t.Fatalf("the first part: %d %+v", status, ans)
	}
	for _, offset := range []int{3, 6} {
		if status, ans := putPart(t, c.h, offset, []byte("xx")); status != http.StatusConflict || ans.Size != 5 {
			t.Errorf("a part at %d of 5: %d %+v, want 409 and size 5", offset, status, ans)
		}
	}
	if status, ans := putPart(t, c.h, 5, []byte(", edge")); status != http.StatusOK || ans.Size != 11 || !fileIs(t, part, []byte("hello, edge")) {
		t.Fatalf("the second part: %d %+v", status, ans)
	}
	for name, query := range map[string]string{"no offset": "", "a negative offset": "?offset=-1", "no number": "?offset=five"} {
		if status, _ := seedReq(t, c.h, http.MethodPut, tokenK1M, query, []byte("x")); status != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, status)
		}
	}
	if status, _ := putPart(t, c.h, 11, nil); status != http.StatusBadRequest {
		t.Errorf("an empty part: %d, want 400", status)
	}

	// Too large: one part, and the whole. The file stays as it was.
	seedPartLimit = 4
	if status, ans := putPart(t, c.h, 11, []byte("12345")); status != http.StatusRequestEntityTooLarge || ans.Size != 11 {
		t.Errorf("a part above the limit: %d %+v, want 413", status, ans)
	}
	seedPartLimit, seedSizeLimit = origPart, 12
	if status, _ := putPart(t, c.h, 11, []byte("12")); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a copy above the limit: %d, want 413", status)
	}
	if !fileIs(t, part, []byte("hello, edge")) {
		t.Errorf("a refused part changed the file")
	}
	if status, ans := putPart(t, c.h, 11, []byte("!")); status != http.StatusOK || ans.Size != 12 {
		t.Errorf("a part up to the limit: %d %+v", status, ans)
	}

	// Offset 0 starts over.
	if status, ans := putPart(t, c.h, 0, []byte("again")); status != http.StatusOK || ans.Size != 5 || !fileIs(t, part, []byte("again")) {
		t.Errorf("starting over: %d %+v", status, ans)
	}
}

// Only the edge central names sends it a database, and only while central
// holds none: a database that holds something is never replaced.
func TestOnlyTheEdgeNamedSeedsAndOnlyAnEmptyCentral(t *testing.T) {
	c := newCentral(t)
	raw := edgeCopy(t, "k1m", nil)
	if status, _ := seedReq(t, c.h, http.MethodPut, "", "?offset=0", raw); status != http.StatusUnauthorized {
		t.Errorf("no token: %d, want 401", status)
	}
	if status, _ := seedReq(t, c.h, http.MethodPut, tokenSite2, "?offset=0", raw); status != http.StatusForbidden {
		t.Errorf("site2, which central takes no database from: %d, want 403", status)
	}
	if status, _ := seedReq(t, c.h, http.MethodGet, tokenK1M, "", nil); status != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d, want 405", status)
	}
	// A central that was not told to takes none from anybody.
	plain := New(c.db, nil, tokens)
	if status, _ := putPart(t, plain, 0, raw); status != http.StatusForbidden {
		t.Errorf("a central without MIKROTIK_NMS_EDGE_SEED: %d, want 403", status)
	}
	if !noFile(database.SeedPartPath(c.path)) {
		t.Fatal("a refused seed wrote a file")
	}

	// A device appears while the copy arrives: it is not completed.
	upload(t, c.h, raw, len(raw))
	if _, err := c.db.Exec(`INSERT INTO devices (id, address) VALUES ('mine', '192.0.2.9')`); err != nil {
		t.Fatal(err)
	}
	if status, ans := complete(t, c.h, raw); status != http.StatusConflict || ans.Restarting {
		t.Errorf("completing a seed for a central that now holds a device: %d %+v, want 409", status, ans)
	}
	if status, _ := putPart(t, c.h, 0, raw); status != http.StatusConflict {
		t.Errorf("a part for a central that holds a device: %d, want 409", status)
	}
	if !noFile(database.SeedPath(c.path)) || c.restarts.Load() != 0 {
		t.Error("a central that holds a device was given a seed, or told to start again")
	}
}

// What is completed is checked before it is kept: it is the file the edge
// sent, a database this binary can start from, and this edge's.
func TestASeedIsCheckedBeforeItIsKept(t *testing.T) {
	good := edgeCopy(t, "k1m", nil)
	sumOf := func(raw []byte) string { s := sha256.Sum256(raw); return hex.EncodeToString(s[:]) }

	// Not the file that was sent: start over, the part stays for a look.
	c := newCentral(t)
	upload(t, c.h, good, len(good))
	for name, commit := range map[string]SeedCommit{
		"another size": {Size: int64(len(good)) + 1, SHA256: sumOf(good)},
		"another hash": {Size: int64(len(good)), SHA256: sumOf([]byte("something else"))},
	} {
		if status, ans := seedReq(t, c.h, http.MethodPost, tokenK1M, "", jsonOf(t, commit)); status != http.StatusConflict || ans.Size != int64(len(good)) {
			t.Errorf("%s: %d %+v, want 409 with what central holds", name, status, ans)
		}
	}
	for name, body := range map[string][]byte{
		"no JSON":      []byte("done"),
		"no hash":      jsonOf(t, SeedCommit{Size: 5}),
		"a short hash": jsonOf(t, SeedCommit{Size: 5, SHA256: "abc123"}),
		"no size":      jsonOf(t, SeedCommit{SHA256: sumOf(good)}),
	} {
		if status, _ := seedReq(t, c.h, http.MethodPost, tokenK1M, "", body); status != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, status)
		}
	}
	// Completing what was never sent.
	none := newCentral(t)
	if status, _ := complete(t, none.h, good); status != http.StatusConflict {
		t.Errorf("completing a seed no part of which arrived: %d, want 409", status)
	}

	// Sent whole, but nothing to start from.
	for name, raw := range map[string][]byte{
		"not a database": bytes.Repeat([]byte("not a database. "), 400),
		"a database of something else": func() []byte {
			path := filepath.Join(t.TempDir(), "other.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`CREATE TABLE notes (body TEXT)`); err != nil {
				t.Fatal(err)
			}
			raw, _ := os.ReadFile(path)
			return raw
		}(),
		"no outbox: the copy would not say where the stream continues": edgeCopy(t, "", nil),
		"another edge's outbox": edgeCopy(t, "site2", nil),
		"the schema of a newer release": edgeCopy(t, "k1m", func(db *sql.DB) {
			if _, err := db.Exec(`INSERT INTO goose_db_version (version_id, is_applied) VALUES (9999, 1)`); err != nil {
				t.Fatal(err)
			}
		}),
	} {
		c := newCentral(t)
		upload(t, c.h, raw, len(raw))
		status, ans := complete(t, c.h, raw)
		if status != http.StatusUnprocessableEntity || ans.Restarting || ans.Error == "" {
			t.Errorf("%s: %d %+v, want 422 and why", name, status, ans)
		}
		if !noFile(database.SeedPath(c.path)) || !noFile(database.SeedPartPath(c.path)) || c.restarts.Load() != 0 {
			t.Errorf("%s: the copy was kept, or central told to start again", name)
		}
		if strings.Contains(name, "newer") && !strings.Contains(ans.Error, "upgrade central") {
			t.Errorf("%s: the answer %q does not say what to do", name, ans.Error)
		}
	}
}
