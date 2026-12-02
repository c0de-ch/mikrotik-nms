package ingest

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// ApplyDeviceLoadSeen stores a device's quiet-window load sample on its row
// (edgeproto.KindDeviceLoadSeen; queries.UpdateDeviceLoad): the CPU load; the
// memory in use, the row's own memory_total less the sample's free memory
// (never below 0), when the sample has free memory and that total is above 0;
// and the uptime when the sample has one; updated_at stamped at. What
// the sample does not have keeps its stored value; status, last_seen and
// last_error stay the liveness check's.
//
// Its notice tells the browsers on device.health: device_id, status "online"
// (it has just answered), cpu_load, memory_pct when the memory in use was
// stored, and uptime when the sample has one. A device whose row is gone is
// neither stored nor told of.
func ApplyDeviceLoadSeen(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) ([]Notice, error) {
	l, ok := o.Body.(edgeproto.DeviceLoadSeen)
	if !ok {
		return nil, fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.DeviceLoadSeen", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" {
		return nil, fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	var free *int64
	if l.HasFreeMemory {
		free = &l.FreeMemory
	}
	used, total, err := queries.UpdateDeviceLoad(tx, o.Subject, l.CPULoad, free, l.Uptime, at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ingest: load of %s: %w", o.Subject, err)
	}
	health := map[string]any{"device_id": o.Subject, "status": "online", "cpu_load": l.CPULoad}
	if used != nil {
		health["memory_pct"] = int(*used * 100 / total)
	}
	if l.Uptime != "" {
		health["uptime"] = l.Uptime
	}
	return []Notice{{Topic: "device.health", Data: health}}, nil
}
