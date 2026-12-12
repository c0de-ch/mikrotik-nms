package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mikrotik-nms/backend/internal/routeros"
)

// scanRig is a server whose scans block until released, with its routes.
type scanRig struct {
	t        *testing.T
	r        chi.Router
	started  chan string // "mndp" or "sweep" when a scan begins
	release  chan struct{}
	released sync.Once
	failNext bool
}

func newScanRig(t *testing.T) *scanRig {
	rig := &scanRig{t: t, started: make(chan string, 16), release: make(chan struct{})}
	s := &Server{db: newTestDB(t)}
	s.scanMNDP = func(time.Duration) ([]routeros.DiscoveredDevice, error) {
		rig.started <- "mndp"
		<-rig.release
		if rig.failNext {
			rig.failNext = false
			return nil, errors.New("socket gone")
		}
		return []routeros.DiscoveredDevice{{IPAddress: "192.0.2.9"}}, nil
	}
	s.scanSubnet = func(context.Context, string, []int, time.Duration, int) ([]routeros.PortScanResult, error) {
		rig.started <- "sweep"
		<-rig.release
		return []routeros.PortScanResult{{Address: "192.0.2.10", OpenPorts: []int{8728}}}, nil
	}
	rig.r = chi.NewRouter()
	rig.r.Get("/discovery", s.handleDiscoverDevices)
	rig.r.Get("/discovery/deep", s.handleDeepScan)
	t.Cleanup(rig.unblock) // no scan is left waiting when the test ends
	return rig
}

func (rig *scanRig) unblock() { rig.released.Do(func() { close(rig.release) }) }

// start asks for path in the background and waits until its scan runs.
func (rig *scanRig) start(path, kind string) <-chan *httptest.ResponseRecorder {
	rig.t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		rig.r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		done <- rec
	}()
	select {
	case got := <-rig.started:
		if got != kind {
			rig.t.Fatalf("%s started a %s scan, want %s", path, got, kind)
		}
	case rec := <-done:
		rig.t.Fatalf("%s did not run: %d %s", path, rec.Code, rec.Body.String())
	case <-time.After(5 * time.Second):
		rig.t.Fatalf("%s did not start", path)
	}
	return done
}

// get asks for path and gives the answer it gets within 5 s — a request
// that is not answered by then is running a scan it should not.
func (rig *scanRig) get(path string) *httptest.ResponseRecorder {
	rig.t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		rig.r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		done <- rec
	}()
	select {
	case rec := <-done:
		return rec
	case <-time.After(5 * time.Second):
		rig.t.Fatalf("%s was not answered at once: it runs a scan beside the one running", path)
		return nil
	}
}

// wait gives the answer of a request started with start.
func (rig *scanRig) wait(what string, done <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	rig.t.Helper()
	select {
	case rec := <-done:
		return rec
	case <-time.After(5 * time.Second):
		rig.t.Fatalf("%s did not end once its scan was released", what)
		return nil
	}
}

func (rig *scanRig) refused(what string, rec *httptest.ResponseRecorder, lo, hi int) {
	rig.t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	retry, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	if rec.Code != http.StatusTooManyRequests || body.Code != CodeScanRunning || err != nil || retry < lo || retry > hi {
		rig.t.Errorf("%s = %d %s (Retry-After %q), want 429 %s and %d to %d s", what, rec.Code, rec.Body.String(),
			rec.Header().Get("Retry-After"), CodeScanRunning, lo, hi)
	}
}

// One scan of each kind runs at a time on an instance. A scan cannot be
// called back once it runs, and on an edge it holds one of the few slots in
// which the edge runs its central's device actions — so a second one is
// refused at once, with how long the running one may still take, instead of
// waiting for it: anyone allowed to scan could otherwise tie up every action
// the edge runs, admins' included.
func TestOneScanOfAKindRunsAtATime(t *testing.T) {
	rig := newScanRig(t)

	// An MNDP scan runs; a second one is refused with the time the first
	// may still take.
	mndp := rig.start("/discovery?duration=20", "mndp")
	rig.refused("a second MNDP scan", rig.get("/discovery?duration=5"), 15, 20)

	// A sweep is another kind and runs beside it — one at a time too. A deep
	// scan that names no subnet sweeps nothing and is never refused.
	sweep := rig.start("/discovery/deep?cidr=192.0.2.0/28", "sweep")
	rig.refused("a second sweep", rig.get("/discovery/deep?cidr=192.0.2.0/28"), 55, 60)
	if rec := rig.get("/discovery/deep"); rec.Code != http.StatusOK {
		t.Errorf("a deep scan without a subnet while a sweep runs = %d %s, want 200", rec.Code, rec.Body.String())
	}

	rig.unblock()
	if rec := rig.wait("the first MNDP scan", mndp); rec.Code != http.StatusOK {
		t.Errorf("the first MNDP scan = %d %s", rec.Code, rec.Body.String())
	}
	if rec := rig.wait("the first sweep", sweep); rec.Code != http.StatusOK {
		t.Errorf("the first sweep = %d %s", rec.Code, rec.Body.String())
	}

	// A scan that has ended — also one that failed — makes way for the next.
	rig.failNext = true
	if rec := rig.get("/discovery?duration=5"); rec.Code != http.StatusInternalServerError {
		t.Errorf("a failing scan = %d %s, want 500", rec.Code, rec.Body.String())
	}
	if rec := rig.get("/discovery?duration=5"); rec.Code != http.StatusOK {
		t.Errorf("an MNDP scan after one that failed = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if rec := rig.get("/discovery/deep?cidr=192.0.2.0/28"); rec.Code != http.StatusOK {
		t.Errorf("a sweep after the first ended = %d %s, want 200", rec.Code, rec.Body.String())
	}
}

// A scan that runs past the time it was given is still running: the next
// one is told to come back in a second, never in none.
func TestAScanThatOverrunsIsStillInTheWay(t *testing.T) {
	rig := newScanRig(t)
	first := rig.start("/discovery?duration=1", "mndp")
	time.Sleep(1200 * time.Millisecond) // past its second
	rec := rig.get("/discovery?duration=1")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
		t.Errorf("a scan while one overruns = %d with Retry-After %q, want 429 and 1", rec.Code, rec.Header().Get("Retry-After"))
	}
	rig.unblock()
	rig.wait("the overrunning scan", first)
}
