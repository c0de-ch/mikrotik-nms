package ingest

import (
	"fmt"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/rosversion"
)

// ApplyDeviceInfoSeen stores what a device's info pass read
// (edgeproto.KindDeviceInfoSeen), with the statements the pass wrote before
// the split, in their order:
//   - the class, when the body has one (queries.SetDeviceClass: the class, its
//     probe time, the CPU count and the highest frequency seen), and an
//     audit row device_class_probed with no user when it changes the stored
//     class ("C3 → C1 (facts)");
//   - the device row's health (queries.UpdateDeviceHealth): status online,
//     the CPU load, the memory in use (total less free) and the total, the
//     uptime, last_seen now, last_error cleared;
//   - the static details (queries.UpdateDeviceInfo): platform, board,
//     version, architecture, and firmware_version cleared.
//
// Its notice tells the browsers on device.health: device_id, status online,
// cpu_load, memory_pct (0 without a total), uptime and last_seen, the time of
// the read.
func ApplyDeviceInfoSeen(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) ([]Notice, error) {
	i, ok := o.Body.(edgeproto.DeviceInfoSeen)
	if !ok {
		return nil, fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.DeviceInfoSeen", o.Kind, o.Subject, o.Body)
	}
	id := o.Subject
	if id == "" {
		return nil, fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	if c := i.Class; c != nil {
		if err := queries.SetDeviceClass(tx, id, c.Class, c.Facts, c.ProbedAt, at); err != nil {
			return nil, fmt.Errorf("ingest: class of %s: %w", id, err)
		}
		if c.Class != c.Previous {
			if _, err := queries.InsertAuditLog(tx, &queries.AuditEntry{
				At: at.Time(), Action: "device_class_probed", DeviceID: id,
				Detail: fmt.Sprintf("%s → %s (%s)", c.Previous, c.Class, c.Facts.Describe()),
			}); err != nil {
				return nil, fmt.Errorf("ingest: audit the class change of %s: %w", id, err)
			}
		}
	}
	memUsed := i.MemoryTotal - i.MemoryFree
	if err := queries.UpdateDeviceHealth(tx, id, "online", &i.CPULoad, &memUsed, &i.MemoryTotal, &i.Uptime, nil, at); err != nil {
		return nil, fmt.Errorf("ingest: health of %s: %w", id, err)
	}
	if err := queries.UpdateDeviceInfo(tx, id, i.Platform, i.Board, i.Version, "", i.Architecture, at); err != nil {
		return nil, fmt.Errorf("ingest: details of %s: %w", id, err)
	}
	memPct := 0
	if i.MemoryTotal > 0 {
		memPct = int(memUsed * 100 / i.MemoryTotal)
	}
	return []Notice{{Topic: "device.health", Data: map[string]any{
		"device_id":  id,
		"status":     "online",
		"cpu_load":   i.CPULoad,
		"memory_pct": memPct,
		"uptime":     i.Uptime,
		"last_seen":  o.ObservedAt.UTC().Format(time.RFC3339),
	}}}, nil
}

// ApplyFirmwareSeen stores a device's firmware read
// (edgeproto.KindFirmwareSeen) in firmware_status (queries.UpsertDeviceFirmware)
// with its comparison against the stored release feed
// (rosversion.Newest — the one availability rule); without a RouterBOARD
// read the stored RouterBOARD values stay. A read without an installed
// version stores nothing.
//
// Its notice tells the browsers on firmware.update when the read makes an
// update available that the stored row did not have: device_id, installed,
// latest, update_available.
func ApplyFirmwareSeen(tx queries.DBTX, o edgeproto.Observation, at queries.Stamp) ([]Notice, error) {
	f, ok := o.Body.(edgeproto.FirmwareSeen)
	if !ok {
		return nil, fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.FirmwareSeen", o.Kind, o.Subject, o.Body)
	}
	id := o.Subject
	if id == "" {
		return nil, fmt.Errorf("ingest: %s without a device", o.Kind)
	}
	if f.InstalledVersion == "" {
		return nil, nil
	}
	releases, err := queries.FirmwareNewestByChannel(tx)
	if err != nil {
		return nil, fmt.Errorf("ingest: firmware releases: %w", err)
	}
	// No stored row, or one that cannot be read: an available update is news.
	prev, _ := queries.GetFirmwareStatusByDevice(tx, id)
	latest, avail := rosversion.Newest(releases, f.Channel, f.InstalledVersion)
	st := &queries.FirmwareStatus{
		DeviceID:         id,
		Channel:          f.Channel,
		InstalledVersion: f.InstalledVersion,
		LatestVersion:    latest,
		UpdateAvailable:  avail,
	}
	if f.Routerboard {
		st.RouterboardCurrent = &f.RouterboardCurrent
		st.RouterboardUpgrade = &f.RouterboardUpgrade
	}
	if err := queries.UpsertDeviceFirmware(tx, st, at); err != nil {
		return nil, fmt.Errorf("ingest: store the firmware of %s: %w", id, err)
	}
	if !avail || (prev != nil && prev.UpdateAvailable) {
		return nil, nil
	}
	return []Notice{{Topic: "firmware.update", Data: map[string]any{
		"device_id":        id,
		"installed":        f.InstalledVersion,
		"latest":           *latest,
		"update_available": true,
	}}}, nil
}
