package queries

import (
	"testing"
	"time"
)

// A device is created with its first tenure — generation 1 under the
// pseudo-edge local — and deleted with all of it; a start gives the devices
// an older binary created theirs, once.
func TestDeviceTenureLifecycle(t *testing.T) {
	db := testDB(t)
	if err := CreateDevice(db, &Device{ID: "d1", Address: "192.0.2.1", Username: "u", PasswordEnc: "p", Status: "online", Tags: "[]"}); err != nil {
		t.Fatal(err)
	}
	tenures, err := ListDeviceTenures(db)
	if err != nil || len(tenures) != 1 || tenures[0].SubjectID != "d1" || tenures[0].Generation != 1 ||
		tenures[0].EdgeID != EdgeLocal || tenures[0].State != TenureActive {
		t.Fatalf("after creating d1: %+v (%v)", tenures, err)
	}
	// An older binary's device: no tenure.
	if _, err := db.Exec(`INSERT INTO devices (id, address, username, password_enc, status, tags) VALUES ('d2', '192.0.2.2', 'u', 'p', 'online', '[]')`); err != nil {
		t.Fatal(err)
	}
	if n, err := EnsureLocalTenures(db, time.Now()); err != nil || n != 1 {
		t.Fatalf("EnsureLocalTenures = %d, %v; want d2's", n, err)
	}
	if n, _ := EnsureLocalTenures(db, time.Now()); n != 0 {
		t.Fatalf("a second EnsureLocalTenures gave %d more", n)
	}
	if err := DeleteDevice(db, "d1"); err != nil {
		t.Fatal(err)
	}
	tenures, _ = ListDeviceTenures(db)
	if len(tenures) != 1 || tenures[0].SubjectID != "d2" {
		t.Fatalf("after deleting d1: %+v, want only d2's", tenures)
	}
	// Two active generations of one device cannot coexist.
	if _, err := db.Exec(`INSERT INTO ownership_tenure (subject_kind, subject_id, generation, edge_id, state, granted_at, actor)
		VALUES ('device', 'd2', 2, 'local', 'active', 0, 'test')`); err == nil {
		t.Fatal("a second active tenure of d2 was accepted")
	}
}
