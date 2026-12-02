package ingest

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// ApplyLivenessChecked stores a liveness check (edgeproto.KindLivenessChecked)
// on the device row, which owns its status:
//   - reachable: status online, last_seen now, last_error cleared
//     (queries.MarkDeviceOnline; the cached load and details stay);
//   - not: last_error the check's error, and status "unknown" (not
//     responding) while the last contact is less than the body's
//     OfflineAfter ago, "offline" after that or with no contact ever
//     (queries.MarkDeviceUnreachableAfter, judged in the statement that
//     stores it); last_seen untouched.
//
// Its notice tells the browsers on device.health: device_id and status; for
// a reachable device last_seen, the time of the check; for an unreachable
// one the error, and last_seen when there was a contact. A device whose row
// is gone is neither stored nor told of.
func ApplyLivenessChecked(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) ([]Notice, error) {
	l, ok := o.Body.(edgeproto.LivenessChecked)
	if !ok {
		return nil, fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.LivenessChecked", o.Kind, o.Subject, o.Body)
	}
	id := o.Subject
	if id == "" {
		return nil, fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	if l.Reachable {
		if err := queries.MarkDeviceOnline(tx, id, at); err != nil {
			return nil, fmt.Errorf("ingest: %s online: %w", id, err)
		}
		return []Notice{{Topic: "device.health", Data: map[string]any{
			"device_id": id,
			"status":    "online",
			"last_seen": o.ObservedAt.UTC().Format(time.RFC3339),
		}}}, nil
	}
	errStr := l.Error
	status, lastSeen, err := queries.MarkDeviceUnreachableAfter(tx, id, l.OfflineAfter, &errStr, at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ingest: %s unreachable: %w", id, err)
	}
	health := map[string]any{"device_id": id, "status": status, "error": errStr}
	if lastSeen != nil {
		health["last_seen"] = lastSeen.UTC().Format(time.RFC3339)
	}
	return []Notice{{Topic: "device.health", Data: health}}, nil
}
