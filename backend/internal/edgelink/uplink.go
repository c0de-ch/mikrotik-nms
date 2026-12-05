// Package edgelink is the edge's end of the edge link (M2): the uplink that
// sends what the outbox holds to central, in order, a batch at a time.
//
// It keeps no state of its own. The outbox says what central has confirmed
// (edge_outbox_meta.acked_seq), and central's answer to each batch says how
// far the stream is applied there — so a lost answer, a restart of either
// side or a central restored from a backup all end the same way: the next
// batch starts where central stands.
package edgelink

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
)

// recordsPath and seedPath are central's endpoints (edgehub.RecordsPath,
// edgehub.SeedPath; not imported: the edge does not link central's apply
// half).
const (
	recordsPath = "/api/edge/v1/records"
	seedPath    = "/api/edge/v1/seed"
)

// Defaults of the uplink.
const (
	// batchRecords and batchBytes bound one post: so many records, so many
	// bytes as stored (compressed) — always at least one record.
	batchRecords = 500
	batchBytes   = 1 << 20
	// idleWait is the pause between two batches while the edge keeps up: a
	// record waits that long at most, and what is read meanwhile goes in one
	// post instead of one each.
	idleWait = 2 * time.Second
	// catchUpAt: with so many records still waiting after a batch, the next
	// one follows at once — a backlog is sent as fast as central takes it.
	catchUpAt = 100
	// retryFirst and retryMax bound the pause after a failed post.
	retryFirst = 2 * time.Second
	retryMax   = time.Minute
	// postTimeout bounds one post, central's apply included.
	postTimeout = 60 * time.Second
	// seedPart is how much of a copy of the database goes in one request.
	seedPart = 8 << 20
	// seedAgain: a central that asks for a copy again sooner than this after
	// it was sent one is not sent another — something is wrong there.
	seedAgain = 15 * time.Minute
)

// Uplink sends an edge's outbox to central.
type Uplink struct {
	db     *sql.DB
	url    string // central, without a path
	edge   string
	token  string
	client *http.Client

	batchRecords, batchBytes int
	catchUpAt                int64
	// snapshot is where a copy of the database is written when central
	// asks for one ("": this edge sends none); seedPart how much of it goes
	// in one request; seeded when the last one was sent.
	snapshot string
	seedPart int
	seeded   time.Time
	now      func() time.Time
	// live gives the live port snapshot RunLive sends (nil: none is sent).
	live LiveSource
	// followConfig has RunConfig take this edge's configuration from central
	// (config.go); configChanged is told what each snapshot changed.
	followConfig  bool
	configChanged func(queries.ConfigChange)
	// runAction runs a device action central hands this edge (actions.go;
	// nil: none is asked for).
	runAction ActionRunner
	// sleep waits d or until ctx is done (false then); a test seam.
	sleep func(ctx context.Context, d time.Duration) bool
}

// New returns the uplink of edge over db to central at centralURL
// (https://central.example), authenticating with token.
func New(db *sql.DB, centralURL, edge, token string) *Uplink {
	return &Uplink{db: db, url: centralURL, edge: edge, token: token,
		client:       &http.Client{Timeout: postTimeout},
		batchRecords: batchRecords, batchBytes: batchBytes, catchUpAt: catchUpAt,
		seedPart: seedPart, now: time.Now,
		sleep: func(ctx context.Context, d time.Duration) bool {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return false
			case <-t.C:
				return true
			}
		}}
}

// UseSnapshots lets the uplink send central a copy of the database when
// central holds none and asks for it: the copy is written to path (next to
// the database: it needs as much room), sent, and removed.
func (u *Uplink) UseSnapshots(path string) *Uplink {
	u.snapshot = path
	return u
}

// post is one batch as central takes it (edgehub.Batch).
type post struct {
	Edge    string     `json:"edge"`
	Epoch   string     `json:"epoch"`
	After   int64      `json:"after"`
	Records []numbered `json:"records"`
}

type numbered struct {
	Seq    int64           `json:"seq"`
	Record json.RawMessage `json:"record"`
}

// reply is central's answer (edgehub.Answer).
type reply struct {
	AppliedSeq int64  `json:"applied_seq"`
	Error      string `json:"error"`
	Seed       bool   `json:"seed"`
	Size       int64  `json:"size"`
	Restarting bool   `json:"restarting"`
}

// errRefused: central does not take this edge's posts — its token is not
// one central knows, or not this edge's. Retrying sooner changes nothing.
var errRefused = errors.New("central refuses this edge: check MIKROTIK_NMS_EDGE_ID and MIKROTIK_NMS_EDGE_TOKEN here and MIKROTIK_NMS_EDGE_TOKENS on central")

// errNoCopy: central holds no devices — nothing to store this edge's
// records against — and takes no copy of the database from this edge. That
// is central's configuration, or a copy somebody has to bring it.
var errNoCopy = errors.New("central holds no devices and takes no copy of this edge's database: " +
	"set MIKROTIK_NMS_EDGE_SEED to this edge's name on central, or start central from a copy of this database")

// Run sends until ctx is done: a batch, then a short pause in which the next
// one gathers — or none while a backlog waits —, and a growing pause after a
// failure. What changes is logged once: central unreachable, reachable again.
func (u *Uplink) Run(ctx context.Context) {
	log.Printf("edge uplink: sending the outbox of edge %s to %s", u.edge, u.url)
	retry := retryFirst
	failing := ""
	for ctx.Err() == nil {
		sent, err := u.Pass(ctx)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return
			}
			if msg := err.Error(); msg != failing {
				log.Printf("edge uplink: %v — the outbox keeps what was read; retrying", err)
				failing = msg
			}
			wait := retry
			if errors.Is(err, errRefused) || errors.Is(err, errNoCopy) {
				wait = retryMax
			}
			if !u.sleep(ctx, wait) {
				return
			}
			retry = min(retry*2, retryMax)
			continue
		case failing != "" && sent > 0:
			log.Printf("edge uplink: central takes records again")
			failing = ""
		}
		retry = retryFirst
		if sent > 0 {
			if waiting, _, err := queries.OutboxPending(u.db); err == nil && waiting >= u.catchUpAt {
				continue
			}
		}
		if !u.sleep(ctx, idleWait) {
			return
		}
	}
}

// Pass sends one batch — the records after what central has confirmed — and
// records central's answer. It returns how many records it sent; 0 when the
// outbox holds nothing new.
func (u *Uplink) Pass(ctx context.Context) (sent int, err error) {
	meta, ok, err := queries.GetOutboxMeta(u.db)
	if err != nil {
		return 0, fmt.Errorf("read the outbox: %w", err)
	}
	if !ok || meta.EdgeID != u.edge {
		return 0, fmt.Errorf("the outbox is not edge %s's: is MIKROTIK_NMS_EDGE_OUTBOX on?", u.edge)
	}
	rows, err := queries.OutboxBatch(u.db, meta.AckedSeq, u.batchRecords, u.batchBytes)
	if err != nil {
		return 0, fmt.Errorf("read the outbox: %w", err)
	}
	if len(rows) == 0 {
		return 0, nil
	}
	p := post{Edge: u.edge, Epoch: meta.Epoch, After: meta.AckedSeq, Records: make([]numbered, 0, len(rows))}
	for _, r := range rows {
		raw, err := inflate(r.Record)
		if err != nil {
			return 0, fmt.Errorf("outbox record %d: %w", r.Seq, err)
		}
		p.Records = append(p.Records, numbered{Seq: r.Seq, Record: raw})
	}
	status, ans, err := u.send(ctx, p)
	if err != nil {
		return 0, err
	}
	switch status {
	case http.StatusOK:
		if last := rows[len(rows)-1].Seq; ans.AppliedSeq < last {
			// Not an answer of this protocol (something in between
			// answered): nothing is taken as confirmed.
			return 0, fmt.Errorf("central answered a batch up to %d with applied_seq %d", last, ans.AppliedSeq)
		}
		// Central may be further along than what was sent (it started from
		// a copy of this database): its word counts.
		if err := queries.AckOutbox(u.db, ans.AppliedSeq); err != nil {
			return 0, fmt.Errorf("record central's confirmation: %w", err)
		}
		return len(rows), nil
	case http.StatusConflict:
		// Central is behind what it once confirmed: send again from there.
		if err := queries.RewindOutbox(u.db, ans.AppliedSeq); err != nil {
			return 0, fmt.Errorf("go back to where central stands: %w", err)
		}
		log.Printf("edge uplink: central holds the stream only up to %d (confirmed here: %d); sending again from there",
			ans.AppliedSeq, meta.AckedSeq)
		return 0, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return 0, errRefused
	case http.StatusPreconditionRequired:
		// Central holds nothing to store the records against.
		if !ans.Seed {
			return 0, errNoCopy
		}
		if err := u.seedCentral(ctx); err != nil {
			return 0, fmt.Errorf("central holds no devices and asked for a copy of this database: %w", err)
		}
		return 0, nil
	case http.StatusRequestEntityTooLarge:
		if u.batchRecords > 1 {
			u.batchRecords, u.batchBytes = max(u.batchRecords/2, 1), max(u.batchBytes/2, 1)
			return 0, fmt.Errorf("central found a batch of %d records too large; sending %d at a time", len(rows), u.batchRecords)
		}
		return 0, fmt.Errorf("central finds record %d too large on its own", rows[0].Seq)
	default:
		return 0, fmt.Errorf("central answered %d: %s", status, ans.Error)
	}
}

// send posts p, gzip-compressed, and returns central's status and answer.
func (u *Uplink) send(ctx context.Context, p post) (int, reply, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return 0, reply{}, err
	}
	var body bytes.Buffer
	zw := gzip.NewWriter(&body)
	if _, err := zw.Write(raw); err != nil {
		return 0, reply{}, err
	}
	if err := zw.Close(); err != nil {
		return 0, reply{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.url+recordsPath, &body)
	if err != nil {
		return 0, reply{}, err
	}
	req.Header.Set("Authorization", "Bearer "+u.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	res, err := u.client.Do(req)
	if err != nil {
		return 0, reply{}, fmt.Errorf("central is not reachable: %w", err)
	}
	defer res.Body.Close()
	var ans reply
	// An answer that is no JSON (a proxy's error page) leaves ans empty: the
	// status says what happened.
	_ = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&ans)
	return res.StatusCode, ans, nil
}

// inflate is a stored record (gzip of its JSON) as its JSON.
func inflate(packed []byte) (json.RawMessage, error) {
	zr, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	raw, err := io.ReadAll(io.LimitReader(zr, 64<<20))
	if err != nil {
		return nil, err
	}
	if !json.Valid(raw) {
		return nil, errors.New("not a record")
	}
	return raw, nil
}
