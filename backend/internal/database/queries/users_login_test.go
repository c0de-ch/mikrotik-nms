package queries

import (
	"testing"

	"github.com/mikrotik-nms/backend/internal/database/dbtest"
)

// SetLogin gives an existing account a new password hash, ends its sessions
// and leaves its role; an account that does not exist is created as an
// admin. Other accounts are not touched.
func TestSetLogin(t *testing.T) {
	db := dbtest.Open(t)
	for _, u := range []User{
		{ID: "u-admin", Username: "kim@example.org", PasswordHash: "old-admin", Role: "admin"},
		{ID: "u-viewer", Username: "guest", PasswordHash: "old-viewer", Role: "viewer"},
	} {
		if err := CreateUser(db, &u); err != nil {
			t.Fatal(err)
		}
	}
	if err := BumpTokenVersion(db, "u-viewer"); err != nil { // guest is at version 1
		t.Fatal(err)
	}
	state := func(username string) (id, hash, role string, version int) {
		t.Helper()
		if err := db.QueryRow(`SELECT id, password_hash, role, token_version FROM users WHERE username = ?`, username).
			Scan(&id, &hash, &role, &version); err != nil {
			t.Fatalf("%s: %v", username, err)
		}
		return id, hash, role, version
	}

	// An existing account: a viewer stays a viewer, under its own id.
	role, created, err := SetLogin(db, "unused-id", "guest", "new-viewer")
	if err != nil || created || role != "viewer" {
		t.Fatalf("an existing viewer: role %q, created %v, %v; want viewer, not created", role, created, err)
	}
	if id, hash, role, version := state("guest"); id != "u-viewer" || hash != "new-viewer" || role != "viewer" || version != 2 {
		t.Errorf("guest is now %s / %s / %s / version %d; want its own id, the new hash, viewer, version 2 (sessions ended)", id, hash, role, version)
	}
	// The other account was not touched.
	if id, hash, role, version := state("kim@example.org"); id != "u-admin" || hash != "old-admin" || role != "admin" || version != 0 {
		t.Errorf("the other account changed: %s / %s / %s / version %d", id, hash, role, version)
	}

	// An account that does not exist: created as an admin under the id given.
	role, created, err = SetLogin(db, "u-new", "kim.new@example.org", "new-admin")
	if err != nil || !created || role != "admin" {
		t.Fatalf("a new account: role %q, created %v, %v; want admin, created", role, created, err)
	}
	if id, hash, role, version := state("kim.new@example.org"); id != "u-new" || hash != "new-admin" || role != "admin" || version != 0 {
		t.Errorf("the new account is %s / %s / %s / version %d", id, hash, role, version)
	}
	if n, _ := CountUsers(db); n != 3 {
		t.Errorf("%d accounts, want 3", n)
	}

	// Again for the same name: the account is there now, and is not made twice.
	if _, created, err := SetLogin(db, "u-other", "kim.new@example.org", "newer"); err != nil || created {
		t.Fatalf("the same name again: created %v, %v", created, err)
	}
	if id, hash, _, version := state("kim.new@example.org"); id != "u-new" || hash != "newer" || version != 1 {
		t.Errorf("after the second reset: %s / %s / version %d", id, hash, version)
	}

	// Inside a caller's transaction that is rolled back, nothing stays.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := SetLogin(tx, "u-gone", "gone", "x"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if n, _ := CountUsers(db); n != 3 {
		t.Errorf("after a rolled-back reset there are %d accounts, want 3", n)
	}
}
