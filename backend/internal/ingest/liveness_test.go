package ingest

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

func livenessChecked(deviceID string, l edgeproto.LivenessChecked) edgeproto.Observation {
	return edgeproto.Observation{Kind: edgeproto.KindLivenessChecked, Subject: deviceID,
		ObservedAt: time.Unix(1_767_614_400, 0), Body: l}
}

// A failed check never touches last_seen; the status is "unknown" (not
// responding) while the last contact is within the grace period, "offline"
// once it is not — at the boundary too — and with no contact ever. The
// browsers are told the status, the error and the last contact.
func TestApplyLivenessCheckedJudgesTheGracePeriod(t *testing.T) {
	db := dbtest.Open(t)
	addDevices(t, db, "recent", "stale", "edge", "never")
	for id, ago := range map[string]int{"recent": 30, "stale": 300, "edge": 120} {
		if _, err := db.Exec(`UPDATE devices SET status = 'online', last_seen = datetime('now', ?) WHERE id = ?`,
			fmt.Sprintf("-%d seconds", ago), id); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{"recent": "unknown", "stale": "offline", "edge": "offline", "never": "offline"}
	for id, status := range want {
		notices, err := ApplyLivenessChecked(db, livenessChecked(id, edgeproto.LivenessChecked{
			Error: "dial tcp: i/o timeout", OfflineAfter: 2 * time.Minute}), queries.Stamp{})

		if err != nil {
			t.Fatal(err)
		}
		data := notices[0].Data.(map[string]any)
		if notices[0].Topic != "device.health" || data["status"] != status || data["error"] != "dial tcp: i/o timeout" ||
			data["device_id"] != id || (data["last_seen"] != nil) != (id != "never") {
			t.Errorf("%s: notice %v, want status %s", id, data, status)
		}
	}
	got := tableRows(t, db, `SELECT id, status, last_seen IS NOT NULL, last_error FROM devices ORDER BY id`)
	wantRows := []string{"edge|offline|1|dial tcp: i/o timeout", "never|offline|0|dial tcp: i/o timeout",
		"recent|unknown|1|dial tcp: i/o timeout", "stale|offline|1|dial tcp: i/o timeout"}
	if !reflect.DeepEqual(got, wantRows) {
		t.Errorf("rows = %v, want %v", got, wantRows)
	}
	var seen string
	if err := db.QueryRow(`SELECT last_seen FROM devices WHERE id = 'recent'`).Scan(&seen); err != nil || seen == "" {
		t.Fatalf("last_seen = %q, %v", seen, err)
	}

	// Reachable: online, last_seen now, last_error cleared; told with the
	// time of the check.
	notices, err := ApplyLivenessChecked(db, livenessChecked("never", edgeproto.LivenessChecked{Reachable: true}), queries.Stamp{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []Notice{{Topic: "device.health", Data: map[string]any{"device_id": "never", "status": "online",
		"last_seen": "2026-01-05T12:00:00Z"}}}; !reflect.DeepEqual(notices, want) {
		t.Errorf("notices = %v, want %v", notices, want)
	}
	got = tableRows(t, db, `SELECT status, last_seen >= datetime('now', '-1 minute'), last_error IS NULL FROM devices WHERE id = 'never'`)
	if !reflect.DeepEqual(got, []string{"online|1|1"}) {
		t.Errorf("reachable row = %v", got)
	}

	// A device that is gone: nothing stored, nothing told.
	if notices, err := ApplyLivenessChecked(db, livenessChecked("gone", edgeproto.LivenessChecked{Error: "x"}), queries.Stamp{}); err != nil || notices != nil {
		t.Errorf("gone device: %v, %v", notices, err)
	}
}
