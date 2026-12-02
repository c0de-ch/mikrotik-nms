package ingest

import (
	"reflect"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

func infoSeen(deviceID string, i edgeproto.DeviceInfoSeen) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindDeviceInfoSeen, Subject: deviceID,
		ObservedAt: time.Unix(1_767_614_400, 0), Body: i}
}

func firmwareSeen(deviceID string, f edgeproto.FirmwareSeen) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindFirmwareSeen, Subject: deviceID,
		ObservedAt: time.Unix(1_767_614_400, 0), Body: f}
}

// The info read lands on the device row — health with status online and
// last_error cleared, the details with firmware_version cleared —, a class
// with its facts (the highest frequency kept), an audit row only for a
// change; the browsers are told the health.
func TestApplyDeviceInfoSeenStoresTheReadAndTheClass(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "sw")
	if _, err := db.Exec(`UPDATE devices SET status = 'unknown', last_error = 'no answer', firmware_version = 'x',
		cpu_mhz_max = 1400 WHERE id = 'sw'`); err != nil {
		t.Fatal(err)
	}
	probed := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	facts := devclass.ResourceFacts{Architecture: "arm64", CPUCount: 4, CPUFrequencyMHz: 1200, BoardName: "CRS326"}
	body := edgeproto.DeviceInfoSeen{CPULoad: 9, MemoryFree: 256 << 20, MemoryTotal: 1 << 30, Uptime: "3d",
		Platform: "MikroTik", Board: "CRS326", Version: "7.20", Architecture: "arm64",
		Class: &edgeproto.ClassProbe{Class: devclass.C3, Previous: devclass.C0Unknown, Facts: facts, ProbedAt: probed}}

	notices, err := ApplyDeviceInfoSeen(db, infoSeen("sw", body), queries.Stamp{})
	if err != nil {
		t.Fatal(err)
	}
	got := tableRows(t, db, `SELECT status, cpu_load, memory_used, memory_total, uptime, last_seen IS NOT NULL,
		COALESCE(last_error, '-'), platform, board, ros_version, firmware_version, architecture,
		device_class, cpu_count, cpu_mhz_max FROM devices`)
	want := []string{"online|9|805306368|1073741824|3d|1|-|MikroTik|CRS326|7.20||arm64|C3|4|1400"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("row = %v, want %v", got, want)
	}
	d, err := queries.GetDevice(db, "sw")
	if err != nil || d.ClassProbedAt == nil || !d.ClassProbedAt.Equal(probed) {
		t.Errorf("class_probed_at = %v, %v; want %v", d.ClassProbedAt, err, probed)
	}
	wantNotice := []Notice{{Topic: "device.health", Data: map[string]any{"device_id": "sw", "status": "online",
		"cpu_load": 9, "memory_pct": 75, "uptime": "3d", "last_seen": "2026-01-05T12:00:00Z"}}}
	if !reflect.DeepEqual(notices, wantNotice) {
		t.Errorf("notices = %v, want %v", notices, wantNotice)
	}
	// No user: the system did it (stored as the empty strings the pass always wrote).
	audit := tableRows(t, db, `SELECT action, user_id || '/' || username, device_id, detail FROM audit_log`)
	if len(audit) != 1 || audit[0] != "device_class_probed|/|sw|C0 → C3 (CRS326, arm64, 4 cores, 1200 MHz)" {
		t.Errorf("audit = %v, want the first classification", audit)
	}

	// A confirming probe and a read without a class: no audit row; no total
	// gives memory_pct 0.
	body.Class = &edgeproto.ClassProbe{Class: devclass.C3, Previous: devclass.C3, Facts: facts, ProbedAt: probed.Add(time.Hour)}
	if _, err := ApplyDeviceInfoSeen(db, infoSeen("sw", body), queries.Stamp{}); err != nil {
		t.Fatal(err)
	}
	body.Class, body.MemoryTotal, body.MemoryFree = nil, 0, 0
	notices, err = ApplyDeviceInfoSeen(db, infoSeen("sw", body), queries.Stamp{})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(tableRows(t, db, `SELECT id FROM audit_log`)); n != 1 {
		t.Errorf("%d audit rows, want only the change's", n)
	}
	if d, _ := queries.GetDevice(db, "sw"); d.ClassProbedAt == nil || !d.ClassProbedAt.Equal(probed.Add(time.Hour)) {
		t.Errorf("a read without a class moved the probe time: %v", d.ClassProbedAt)
	}
	if pct := notices[0].Data.(map[string]any)["memory_pct"]; pct != 0 {
		t.Errorf("memory_pct without a total = %v, want 0", pct)
	}
}

// The firmware read is stored with its comparison; the browsers are told of
// an update only when it has just become available; a read without an
// installed version stores nothing; without a RouterBOARD read the stored
// RouterBOARD values stay.
func TestApplyFirmwareSeenComparesAndTellsANewUpdateOnce(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "r")
	if err := queries.UpsertFirmwareRelease(db, queries.FirmwareRelease{Channel: "stable", Version: "7.17", FetchedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	read := edgeproto.FirmwareSeen{Channel: "stable", InstalledVersion: "7.16.2",
		Routerboard: true, RouterboardCurrent: "7.16.2", RouterboardUpgrade: "7.16.2"}
	notices, err := ApplyFirmwareSeen(db, firmwareSeen("r", read), queries.Stamp{})
	if err != nil {
		t.Fatal(err)
	}
	want := []Notice{{Topic: "firmware.update", Data: map[string]any{"device_id": "r", "installed": "7.16.2",
		"latest": "7.17", "update_available": true}}}
	if !reflect.DeepEqual(notices, want) {
		t.Errorf("notices = %v, want %v", notices, want)
	}
	rows := func() []string {
		return tableRows(t, db, `SELECT channel, installed_version, COALESCE(latest_version, '-'), update_available,
			COALESCE(routerboard_current, '-'), COALESCE(routerboard_upgrade, '-') FROM firmware_status`)
	}
	if got := rows(); !reflect.DeepEqual(got, []string{"stable|7.16.2|7.17|1|7.16.2|7.16.2"}) {
		t.Errorf("stored %v", got)
	}

	// Still available: stored, not told again. No RouterBOARD read (CHR, or
	// the read failed): the stored values kept.
	read.Routerboard, read.RouterboardCurrent, read.RouterboardUpgrade = false, "", ""
	if notices, err = ApplyFirmwareSeen(db, firmwareSeen("r", read), queries.Stamp{}); err != nil || notices != nil {
		t.Errorf("second read: notices %v, %v; want none", notices, err)
	}
	if got := rows(); !reflect.DeepEqual(got, []string{"stable|7.16.2|7.17|1|7.16.2|7.16.2"}) {
		t.Errorf("stored %v", got)
	}
	// Upgraded: no update, nothing told.
	read.InstalledVersion = "7.17"
	if notices, err = ApplyFirmwareSeen(db, firmwareSeen("r", read), queries.Stamp{}); err != nil || notices != nil {
		t.Errorf("up to date: notices %v, %v; want none", notices, err)
	}
	if got := rows(); !reflect.DeepEqual(got, []string{"stable|7.17|7.17|0|7.16.2|7.16.2"}) {
		t.Errorf("stored %v", got)
	}
	// No installed version: nothing stored.
	if notices, err = ApplyFirmwareSeen(db, firmwareSeen("r", edgeproto.FirmwareSeen{Channel: "testing"}), queries.Stamp{}); err != nil || notices != nil {
		t.Errorf("empty read: notices %v, %v", notices, err)
	}
	if got := rows(); !reflect.DeepEqual(got, []string{"stable|7.17|7.17|0|7.16.2|7.16.2"}) {
		t.Errorf("an empty read changed the row: %v", got)
	}
}
