// Package edgehub is central's end of the edge link (M2): the HTTP endpoint
// an edge sends the records of its outbox to. It authenticates the edge by
// its token and hands the batch to ingest, which applies each record once
// (ingest.Sink.Receive).
//
//	POST /api/edge/v1/records
//	Authorization: Bearer <the edge's token>
//	Content-Type: application/json          (Content-Encoding: gzip allowed)
//	{"edge":"k1m","epoch":"…","after":123,"records":[{"seq":124,"record":{…}}, …]}
//
//	200 {"applied_seq":150}      the stream is applied up to here
//	409 {"applied_seq":100,…}    central is behind "after": send again from here
//	428 {"seed":true|false,…}    central holds nothing to store the records
//	                             against: it starts from a copy of the edge's
//	                             database first (seed.go)
//	400 / 401 / 403 / 413 / 500  {"error":"…"}
package edgehub

import (
	"compress/gzip"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/ingest"
)

// RecordsPath is where an edge posts its batches.
const RecordsPath = "/api/edge/v1/records"

// Batch is the body of a post to RecordsPath.
type Batch struct {
	Edge  string `json:"edge"`
	Epoch string `json:"epoch"`
	// After is what the edge believes central has applied: Records hold
	// what follows it.
	After   int64              `json:"after"`
	Records []ingest.Sequenced `json:"records"`
}

// Answer is the body of central's reply.
type Answer struct {
	AppliedSeq int64  `json:"applied_seq"`
	Error      string `json:"error,omitempty"`
	// Seed, with a 428: central takes a copy of this edge's database
	// (SeedPath); false: it takes none from this edge, and somebody has to
	// give it one.
	Seed bool `json:"seed,omitempty"`
	// Size, in an answer about a seed: how much of it central holds.
	Size int64 `json:"size,omitempty"`
	// Restarting: the seed is complete, and central starts again onto it.
	Restarting bool `json:"restarting,omitempty"`
}

// Limits of one post: its body as sent and inflated, and the time an
// authenticated edge has to send it and central to apply it.
const (
	maxBody     = 32 << 20
	maxInflated = 96 << 20 // above the largest record an edge can pack (64 MiB)
	requestTime = 90 * time.Second
)

// The limits in force (variables for the tests).
var bodyLimit, inflatedLimit = maxBody, maxInflated

// Receiver applies a batch of an edge's stream (ingest.Sink.Receive).
type Receiver interface {
	Receive(ctx context.Context, stream ingest.Stream, after int64, batch []ingest.Sequenced, now time.Time) (int64, error)
}

// Handler serves the edges' paths: RecordsPath, SeedPath, LivePortsPath,
// ConfigPath, ActionsPath and ActionResultPath.
type Handler struct {
	recv   Receiver
	tokens map[string]string // edge → token
	now    func() time.Time
	// db, when set, is asked whether central holds anything to store an
	// edge's records against (queries.HoldsNothingFor).
	db *sql.DB
	// seed, when set, lets one edge give an empty central its database.
	seed   *Seed
	seedMu sync.Mutex
	// live, when set, takes what the edges send live (live.go).
	live LiveSink
	// config remembers what each edge that asks for its configuration last
	// had (config.go).
	config configLog
	// actions is where the device actions central hands its edge wait
	// (actions.go).
	actions actionDesk
}

// New returns the handler over db for the edges in tokens (edge id →
// token), publishing what it applies on pub (nil: nowhere).
func New(db *sql.DB, pub ingest.Publisher, tokens map[string]string) *Handler {
	h := NewOn(ingest.NewSink(db, pub), tokens, time.Now)
	h.db = db
	return h
}

// NewOn is New on a given receiver and clock.
func NewOn(recv Receiver, tokens map[string]string, now func() time.Time) *Handler {
	return &Handler{recv: recv, tokens: tokens, now: now}
}

// Before returns a handler that serves the edge's paths itself and hands
// every other request to next unchanged — the browsers' router, which is to
// see its requests exactly as it would without an edge.
func (h *Handler) Before(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case RecordsPath, SeedPath, LivePortsPath, ConfigPath, ActionsPath, ActionResultPath:
			h.ServeHTTP(w, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// edgeOf is the edge whose token the request carries, "" when it carries
// none of an edge's. Every token is compared in constant time, so the time
// an answer takes says nothing about a token.
func (h *Handler) edgeOf(r *http.Request) string {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return ""
	}
	found := ""
	for edge, want := range h.tokens {
		if subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1 {
			found = edge
		}
	}
	return found
}

func answer(w http.ResponseWriter, status int, a Answer) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(a)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case RecordsPath:
		h.records(w, r)
	case SeedPath:
		h.seeding(w, r)
	case LivePortsPath:
		h.livePorts(w, r)
	case ConfigPath:
		h.configuration(w, r)
	case ActionsPath:
		h.actionsAsked(w, r)
	case ActionResultPath:
		h.actionAnswered(w, r)
	default:
		answer(w, http.StatusNotFound, Answer{Error: "no such edge endpoint"})
	}
}

// extend gives an authenticated edge's request more time than a browser's
// is given (the server's read and write timeouts): a batch, or a part of a
// database, may take longer to arrive and to be stored. The connection's
// deadlines are the wall clock's, not h.now's.
func extend(w http.ResponseWriter) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(requestTime))
	_ = rc.SetWriteDeadline(time.Now().Add(requestTime))
}

// awaitsCopy reports whether central holds nothing to store edge's records
// against, and so starts from a copy of the edge's database first.
func (h *Handler) awaitsCopy(edge string) (bool, error) {
	if h.db == nil {
		return false, nil
	}
	return queries.HoldsNothingFor(h.db, edge)
}

func (h *Handler) records(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		answer(w, http.StatusMethodNotAllowed, Answer{Error: "records are posted"})
		return
	}
	edge := h.edgeOf(r)
	if edge == "" {
		answer(w, http.StatusUnauthorized, Answer{Error: "no edge has this token"})
		return
	}
	// A central without a device would set aside every record that names
	// one, and count the stream as applied: it says so instead, before it
	// takes anything.
	switch empty, err := h.awaitsCopy(edge); {
	case err != nil:
		log.Printf("edgehub: is there anything to store the records of edge %s against: %v", edge, err)
		answer(w, http.StatusInternalServerError, Answer{Error: "the batch could not be applied; send it again"})
		return
	case empty && h.seedWaits():
		answer(w, http.StatusServiceUnavailable, Answer{Error: "central is starting again onto the copy it was sent"})
		return
	case empty:
		answer(w, http.StatusPreconditionRequired, Answer{Seed: h.takesSeedFrom(edge),
			Error: "central holds no devices: it starts from a copy of the edge's database before it takes records"})
		return
	}
	extend(w)
	batch, status, err := readBatch(w, r)
	if err != nil {
		answer(w, status, Answer{Error: err.Error()})
		return
	}
	if batch.Edge != edge {
		// A token is one edge's: it does not write another edge's stream.
		answer(w, http.StatusForbidden, Answer{Error: "the token is not this edge's"})
		return
	}
	if batch.Epoch == "" || len(batch.Epoch) > 64 || batch.After < 0 {
		answer(w, http.StatusBadRequest, Answer{Error: "a batch names its epoch and what it follows"})
		return
	}
	applied, err := h.recv.Receive(r.Context(), ingest.Stream{Edge: edge, Epoch: batch.Epoch}, batch.After, batch.Records, h.now())
	var behind *ingest.BehindError
	switch {
	case err == nil:
		answer(w, http.StatusOK, Answer{AppliedSeq: applied})
	case errors.As(err, &behind):
		log.Printf("edgehub: %v", err)
		answer(w, http.StatusConflict, Answer{AppliedSeq: behind.Applied, Error: "central is behind: send again from applied_seq"})
	case errors.Is(err, ingest.ErrBadBatch):
		answer(w, http.StatusBadRequest, Answer{AppliedSeq: applied, Error: err.Error()})
	default:
		// Not the batch's fault: the edge keeps it and sends it again.
		log.Printf("edgehub: batch of %d records from edge %s not applied: %v", len(batch.Records), edge, err)
		answer(w, http.StatusInternalServerError, Answer{AppliedSeq: applied, Error: "the batch could not be applied; send it again"})
	}
}

// readBatch reads the posted batch within the limits; status is the answer's
// when it fails.
func readBatch(w http.ResponseWriter, r *http.Request) (batch Batch, status int, err error) {
	raw, status, err := readBody(w, r)
	if err != nil {
		return Batch{}, status, err
	}
	if err := json.Unmarshal(raw, &batch); err != nil {
		return Batch{}, http.StatusBadRequest, errors.New("the body is not a batch")
	}
	return batch, 0, nil
}

// readBody reads a request's JSON body — gzip when it says so — within the
// limits: as sent, and inflated. status is the answer's when it fails.
func readBody(w http.ResponseWriter, r *http.Request) (raw []byte, status int, err error) {
	body := io.Reader(http.MaxBytesReader(w, r.Body, int64(bodyLimit)))
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		zr, err := gzip.NewReader(body)
		if err != nil {
			return nil, http.StatusBadRequest, errors.New("the body is not gzip")
		}
		defer zr.Close()
		body = zr
	}
	raw, err = io.ReadAll(io.LimitReader(body, int64(inflatedLimit)+1))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge) || len(raw) > inflatedLimit:
		return nil, http.StatusRequestEntityTooLarge, errors.New("the batch is too large: send fewer records at a time")
	case err != nil:
		return nil, http.StatusBadRequest, errors.New("the body could not be read")
	}
	return raw, 0, nil
}
