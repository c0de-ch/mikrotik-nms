package ingest

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// The outbox side of a Sink (M2): an instance that reads devices keeps what
// it emits for central — every observation of an Emit, in its wire form, in
// the transaction that applies it here. So a record is in the outbox exactly
// when its rows are in this database: an Emit that fails leaves none, and a
// copy of the database holds, with its rows, the point in the stream they go
// up to.

// maxPackedRecord bounds what UnpackRecord inflates: a record is one
// observation, and the largest — a minute's rows of every port — is far
// below it. (A variable for the test of the bound.)
var maxPackedRecord = 64 << 20

// PackRecord is o as the outbox stores it: its wire form as JSON,
// gzip-compressed (a minute batch names its fields once per row and shrinks
// to a tenth).
func PackRecord(o edgeproto.Observation) ([]byte, error) {
	rec, err := edgeproto.Encode(o)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil, fmt.Errorf("ingest: %s %q: %w", o.Kind, o.Subject, err)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// UnpackRecord is the record PackRecord packed.
func UnpackRecord(packed []byte) (edgeproto.Record, error) {
	zr, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return edgeproto.Record{}, fmt.Errorf("ingest: outbox record: %w", err)
	}
	defer zr.Close()
	raw, err := io.ReadAll(io.LimitReader(zr, int64(maxPackedRecord)+1))
	if err != nil {
		return edgeproto.Record{}, fmt.Errorf("ingest: outbox record: %w", err)
	}
	if len(raw) > maxPackedRecord {
		return edgeproto.Record{}, fmt.Errorf("ingest: outbox record is larger than %d bytes", maxPackedRecord)
	}
	var rec edgeproto.Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return edgeproto.Record{}, fmt.Errorf("ingest: outbox record: %w", err)
	}
	return rec, nil
}

// UseOutbox makes the sink keep every observation it is emitted for
// central: appended to the outbox (queries.AppendOutbox), stamped with now's
// time, in the Emit's own transaction or the caller's. An observation that
// cannot be put into its wire form fails the Emit — it could be stored here
// and never reach central. Call before the sink is used.
func (s *Sink) UseOutbox(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	s.outbox = now
}

// keep appends obs to the outbox within tx, when the sink has one.
func (s *Sink) keep(tx queries.DBTX, obs []edgeproto.Observation) error {
	if s.outbox == nil {
		return nil
	}
	packed := make([][]byte, 0, len(obs))
	for _, o := range obs {
		p, err := PackRecord(o)
		if err != nil {
			return err
		}
		packed = append(packed, p)
	}
	if err := queries.AppendOutbox(tx, packed, s.outbox()); err != nil {
		return fmt.Errorf("ingest: outbox: %w", err)
	}
	return nil
}
