package edgehub

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/mikrotik-nms/backend/internal/database"
	"github.com/mikrotik-nms/backend/internal/database/queries"
)

// The seed: an empty central's first database.
//
// What an edge sends are records about devices, probes and settings central
// must already know — they are not in the stream. So a central that holds
// nothing starts from a copy of the edge's database, and when it is told to
// (MIKROTIK_NMS_EDGE_SEED names the edge) it takes that copy over the link
// itself:
//
//	PUT  /api/edge/v1/seed?offset=N     the next part of the file, raw;
//	                                    offset 0 starts over
//	     200 {"size":M}                 central holds M bytes now
//	     409 {"size":M}                 the part does not follow what central
//	                                    holds: start over
//	POST /api/edge/v1/seed              {"size":N,"sha256":"…"}: the file is
//	                                    complete
//	     200 {"restarting":true}        checked and in place; central starts
//	                                    again onto it
//
// Only the edge named may send one, and only while central holds no device
// and no stream of that edge: a central that has a database never has it
// replaced. The copy carries the edge's outbox, so after the restart central
// knows where the edge's stream continues (queries.AdoptCopiedOutbox).

// SeedPath is where an edge sends its database.
const SeedPath = "/api/edge/v1/seed"

// Limits of a seed: one part, and the whole.
const (
	maxSeedPart = 32 << 20
	maxSeedSize = 64 << 30
)

// The limits in force (variables for the tests).
var seedPartLimit, seedSizeLimit = int64(maxSeedPart), int64(maxSeedSize)

// Seed is what lets a central take its first database from an edge.
type Seed struct {
	// From is the edge whose database central may start from.
	From string
	// DBPath is central's database file: the seed is written next to it
	// (database.SeedPath) and put in its place at the next start.
	DBPath string
	// Restart is called, once, when a seed is complete: the process is to
	// stop and be started again (database.AdoptSeed runs then).
	Restart func()
}

// UseSeed lets the edge s names give this central its database while it
// holds none.
func (h *Handler) UseSeed(s Seed) *Handler {
	h.seed = &s
	return h
}

// takesSeedFrom reports whether edge may send this central its database.
func (h *Handler) takesSeedFrom(edge string) bool {
	return h.seed != nil && h.seed.From == edge && h.seed.DBPath != ""
}

// seedWaits reports whether a complete seed waits for the restart.
func (h *Handler) seedWaits() bool {
	if h.seed == nil {
		return false
	}
	_, err := os.Stat(database.SeedPath(h.seed.DBPath))
	return err == nil
}

// SeedCommit is the body that completes a seed.
type SeedCommit struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func (h *Handler) seeding(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut && r.Method != http.MethodPost {
		w.Header().Set("Allow", "PUT, POST")
		answer(w, http.StatusMethodNotAllowed, Answer{Error: "a seed is put in parts and completed with a post"})
		return
	}
	edge := h.edgeOf(r)
	if edge == "" {
		answer(w, http.StatusUnauthorized, Answer{Error: "no edge has this token"})
		return
	}
	if !h.takesSeedFrom(edge) {
		answer(w, http.StatusForbidden, Answer{Error: "this central takes no database from this edge"})
		return
	}
	h.seedMu.Lock()
	defer h.seedMu.Unlock()
	if h.seedWaits() {
		answer(w, http.StatusServiceUnavailable, Answer{Error: "central is starting again onto the copy it was sent"})
		return
	}
	// Never over a database that holds something.
	switch empty, err := h.awaitsCopy(edge); {
	case err != nil:
		log.Printf("edgehub: seed from edge %s: %v", edge, err)
		answer(w, http.StatusInternalServerError, Answer{Error: "central could not look at its own database"})
		return
	case !empty:
		answer(w, http.StatusConflict, Answer{Error: "central holds devices, or this edge's stream: its database is not replaced"})
		return
	}
	extend(w)
	if r.Method == http.MethodPut {
		h.seedPart(w, r, edge)
		return
	}
	h.seedComplete(w, r, edge)
}

// seedPart appends a part of the file. Offset 0 starts the file over; any
// other offset must be exactly what central holds.
func (h *Handler) seedPart(w http.ResponseWriter, r *http.Request, edge string) {
	offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err != nil || offset < 0 {
		answer(w, http.StatusBadRequest, Answer{Error: "a part says the offset it starts at"})
		return
	}
	part := database.SeedPartPath(h.seed.DBPath)
	flags := os.O_CREATE | os.O_WRONLY
	if offset == 0 {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(part, flags, 0o600)
	if err != nil {
		log.Printf("edgehub: seed from edge %s: %v", edge, err)
		answer(w, http.StatusInternalServerError, Answer{Error: "central could not write the copy"})
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		log.Printf("edgehub: seed from edge %s: %v", edge, err)
		answer(w, http.StatusInternalServerError, Answer{Error: "central could not write the copy"})
		return
	}
	if info.Size() != offset {
		answer(w, http.StatusConflict, Answer{Size: info.Size(), Error: "the part does not follow what central holds: start over at offset 0"})
		return
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		log.Printf("edgehub: seed from edge %s: %v", edge, err)
		answer(w, http.StatusInternalServerError, Answer{Error: "central could not write the copy"})
		return
	}
	// One byte more than a part may have shows a part that is too large.
	n, err := io.Copy(f, io.LimitReader(r.Body, seedPartLimit+1))
	status, msg := 0, ""
	switch {
	case err != nil:
		status, msg = http.StatusBadRequest, "the part did not arrive whole"
	case n > seedPartLimit:
		status, msg = http.StatusRequestEntityTooLarge, "the part is too large"
	case offset+n > seedSizeLimit:
		status, msg = http.StatusRequestEntityTooLarge, "the copy is larger than central takes"
	case n == 0:
		status, msg = http.StatusBadRequest, "an empty part"
	}
	if status != 0 {
		// What was written of the part is taken back: the file is as it was.
		if terr := f.Truncate(offset); terr != nil {
			log.Printf("edgehub: seed from edge %s: take a refused part back: %v", edge, terr)
		}
		answer(w, status, Answer{Size: offset, Error: msg})
		return
	}
	answer(w, http.StatusOK, Answer{Size: offset + n})
}

// seedComplete checks the file — its size and hash as the edge states them,
// and that it is a database this binary can start from and this edge's — and
// puts it where the next start finds it.
func (h *Handler) seedComplete(w http.ResponseWriter, r *http.Request, edge string) {
	var c SeedCommit
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&c); err != nil || c.Size <= 0 || len(c.SHA256) != sha256.Size*2 {
		answer(w, http.StatusBadRequest, Answer{Error: "a seed is completed with its size and its sha256"})
		return
	}
	part := database.SeedPartPath(h.seed.DBPath)
	size, sum, err := sizeAndHash(part)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		answer(w, http.StatusConflict, Answer{Error: "central holds no part of a copy: start over at offset 0"})
		return
	case err != nil:
		log.Printf("edgehub: seed from edge %s: %v", edge, err)
		answer(w, http.StatusInternalServerError, Answer{Error: "central could not read the copy"})
		return
	case size != c.Size:
		answer(w, http.StatusConflict, Answer{Size: size, Error: "central holds another amount than the copy has: start over at offset 0"})
		return
	case !strings.EqualFold(sum, c.SHA256):
		answer(w, http.StatusConflict, Answer{Size: size, Error: "what central holds is not the copy that was sent: start over at offset 0"})
		return
	}
	if err := checkSeed(part, edge); err != nil {
		log.Printf("edgehub: the copy edge %s sent is not one to start from: %v", edge, err)
		if rerr := os.Remove(part); rerr != nil {
			log.Printf("edgehub: remove it: %v", rerr)
		}
		answer(w, http.StatusUnprocessableEntity, Answer{Error: "central cannot start from this copy: " + err.Error()})
		return
	}
	if err := os.Rename(part, database.SeedPath(h.seed.DBPath)); err != nil {
		log.Printf("edgehub: seed from edge %s: %v", edge, err)
		answer(w, http.StatusInternalServerError, Answer{Error: "central could not keep the copy"})
		return
	}
	log.Printf("edgehub: edge %s sent a copy of its database (%d bytes): starting again onto it", edge, size)
	answer(w, http.StatusOK, Answer{Size: size, Restarting: true})
	_ = http.NewResponseController(w).Flush()
	if h.seed.Restart != nil {
		go h.seed.Restart()
	}
}

// sizeAndHash reads the file at path through once.
func sizeAndHash(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	sum := sha256.New()
	n, err := io.Copy(sum, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(sum.Sum(nil)), nil
}

// checkSeed says why the database file at path is not one this central can
// start from as edge's: it is no database of this application, it is of a
// newer release than this binary, or it does not carry edge's outbox — the
// point its stream continues from.
func checkSeed(path, edge string) (err error) {
	db, err := database.OpenReadOnly(path)
	if err != nil {
		return errors.New("it does not open as a database")
	}
	defer func() {
		if cerr := db.Close(); err == nil && cerr != nil {
			err = cerr
		}
	}()
	return checkSeedDB(db, edge)
}

func checkSeedDB(db *sql.DB, edge string) error {
	version, err := database.SchemaVersion(db)
	if err != nil {
		return errors.New("it is not a database of this application")
	}
	latest, err := database.LatestMigration()
	if err != nil {
		return err
	}
	if version > latest {
		return fmt.Errorf("its schema (%d) is newer than this central's (%d): upgrade central first", version, latest)
	}
	meta, ok, err := queries.GetOutboxMeta(db)
	switch {
	case err != nil:
		return fmt.Errorf("its schema (%d) has no outbox: upgrade the edge and switch MIKROTIK_NMS_EDGE_OUTBOX on first", version)
	case !ok:
		return errors.New("it holds no outbox: switch MIKROTIK_NMS_EDGE_OUTBOX on at the edge, so that the copy says where its stream continues")
	case meta.EdgeID != edge:
		return fmt.Errorf("its outbox is edge %q's", meta.EdgeID)
	}
	return nil
}
