package ingest

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// The ownership fence (design 5.5, MIKROTIK_NMS_TENURE=enforce): a record is
// written only if its sender owned what it was read from when it read it.
// Until the edges exist the one sender is the monolith's own pollers
// (queries.EdgeLocal), so the fence stops what is read of a device that is
// no longer the sender's — deleted, or (from M2) handed to an edge — from
// being written in its name. A fenced record is quarantined
// (ingest_quarantine), never silently dropped.

const (
	// tenureTTL is how long the copy of the tenure table stands: tenures
	// change when a device is added, deleted or handed over.
	tenureTTL = 5 * time.Second
	// tenureMissRefresh is how often a device without a tenure in the copy
	// makes the copy be read again at once (a device added a moment ago).
	tenureMissRefresh = time.Second
)

// Tenures is the copy of the device tenures a sender's records are judged
// by, for edge. It is read outside the apply transactions — an apply
// function writes before it reads — every tenureTTL, and at once when a
// device has no tenure in it.
type Tenures struct {
	db   *sql.DB
	edge string
	now  func() time.Time

	mu       sync.Mutex
	byDevice map[string][]queries.Tenure
	at       time.Time // when the copy was read (zero: never)
	missAt   time.Time // when a miss last made it read again
}

// NewTenures is the copy of db's device tenures for edge.
func NewTenures(db *sql.DB, edge string) *Tenures {
	return &Tenures{db: db, edge: edge, now: time.Now}
}

// rowsLocked returns deviceID's tenure rows, reading the table again when
// the copy is old, or when the device has none and the last miss is a
// while ago. t.mu held.
func (t *Tenures) rowsLocked(deviceID string) []queries.Tenure {
	now := t.now()
	stale := t.byDevice == nil || now.Sub(t.at) >= tenureTTL || now.Before(t.at)
	if !stale {
		if rows, ok := t.byDevice[deviceID]; ok {
			return rows
		}
		if now.Sub(t.missAt) < tenureMissRefresh && !now.Before(t.missAt) {
			return nil
		}
		t.missAt = now
	}
	all, err := queries.ListDeviceTenures(t.db)
	if err != nil {
		log.Printf("ingest: read the device tenures: %v", err)
		return t.byDevice[deviceID] // the copy as it was
	}
	t.byDevice = make(map[string][]queries.Tenure, len(all))
	for _, r := range all {
		t.byDevice[r.SubjectID] = append(t.byDevice[r.SubjectID], r)
	}
	t.at = now
	return t.byDevice[deviceID]
}

// Generation is deviceID's active tenure generation under t's edge; 0 when
// the edge does not own it.
func (t *Tenures) Generation(deviceID string) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, r := range t.rowsLocked(deviceID) {
		if r.State == queries.TenureActive && r.EdgeID == t.edge {
			return r.Generation
		}
	}
	return 0
}

// accept judges a record of deviceID read under generation gen at
// observedAt: "" when it is accepted, else why it is fenced. Accepted: the
// generation is the edge's and active or releasing — or released, and the
// record was read no later than the last one read under it.
func (t *Tenures) accept(deviceID string, gen int64, observedAt time.Time) string {
	if gen <= 0 {
		return "the record carries no owner generation"
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	rows := t.rowsLocked(deviceID)
	if len(rows) == 0 {
		return "the device has no owner (deleted, or never granted)"
	}
	for _, r := range rows {
		if r.Generation != gen {
			continue
		}
		switch {
		case r.EdgeID != t.edge:
			return fmt.Sprintf("generation %d is edge %s's", gen, r.EdgeID)
		case r.State == queries.TenureActive || r.State == queries.TenureReleasing:
			return ""
		case r.State == queries.TenureReleased && !observedAt.IsZero() && !r.ReleaseObservedAt.IsZero() &&
			!observedAt.After(r.ReleaseObservedAt):
			return "" // read before the release: the backlog is kept
		}
		return fmt.Sprintf("generation %d is %s", gen, r.State)
	}
	return fmt.Sprintf("generation %d is not one of the device's", gen)
}

// screen applies the fence to o inside tx: o as it is accepted — a minute
// batch without the rows of devices the edge does not own — and whether
// nothing of it is left. What it fences is written to ingest_quarantine in
// tx, so it lands or not with the rest of the Emit.
func (t *Tenures) screen(tx queries.DBTX, o edgeproto.Observation) (edgeproto.Observation, bool, error) {
	switch edgeproto.ScopeOf(o.Kind) {
	case edgeproto.ScopeDevice:
		if reason := t.accept(o.Subject, o.OwnerGen, o.ObservedAt); reason != "" {
			return o, true, quarantine(tx, o.Kind, o.Subject, o.Subject, o.OwnerGen, reason, o.Body)
		}
	case edgeproto.ScopeRows:
		const notOwned = "the device is not owned by this edge"
		switch b := o.Body.(type) {
		case edgeproto.PortMinutesSeen:
			kept := b.Rows[:0:0]
			for _, r := range b.Rows {
				if t.Generation(r.DeviceID) > 0 {
					kept = append(kept, r)
				} else if err := quarantine(tx, o.Kind, o.Subject, r.DeviceID, 0, notOwned, r); err != nil {
					return o, false, err
				}
			}
			b.Rows = kept
			o.Body = b // after the line above: b is copied into the body here
		case edgeproto.DeviceMinutesSeen:
			kept := b.Rows[:0:0]
			for _, r := range b.Rows {
				if t.Generation(r.DeviceID) > 0 {
					kept = append(kept, r)
				} else if err := quarantine(tx, o.Kind, o.Subject, r.DeviceID, 0, notOwned, r); err != nil {
					return o, false, err
				}
			}
			b.Rows = kept
			o.Body = b // after the line above: b is copied into the body here
		}
	}
	return o, false, nil
}

// quarantine keeps a fenced record (or row) in tx and logs it.
func quarantine(tx queries.DBTX, kind edgeproto.Kind, subject, deviceID string, gen int64, reason string, body any) error {
	log.Printf("ingest: fenced a %s record of %s (generation %d): %s", kind, nonemptyDevice(deviceID, subject), gen, reason)
	return keepQuarantined(tx, kind, subject, deviceID, gen, reason, body)
}

// keepQuarantined writes a record (or row) that was kept out to
// ingest_quarantine in tx, its body as JSON.
func keepQuarantined(tx queries.DBTX, kind edgeproto.Kind, subject, deviceID string, gen int64, reason string, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		raw = []byte(fmt.Sprintf("%q", fmt.Sprint(body)))
	}
	if err := queries.InsertQuarantined(tx, queries.Quarantined{At: time.Now(), Kind: string(kind), Subject: subject,
		DeviceID: deviceID, OwnerGen: gen, Reason: reason, Body: string(raw)}); err != nil {
		return fmt.Errorf("ingest: quarantine a %s record: %w", kind, err)
	}
	return nil
}

func nonemptyDevice(deviceID, subject string) string {
	if deviceID != "" {
		return deviceID
	}
	return subject
}
