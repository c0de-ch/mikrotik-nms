package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// OpenExisting is for a second process beside the server: it opens what is
// there and never makes a database — a mistyped path must not leave an
// empty file that the next start would take for its own.
func TestOpenExistingNeverCreatesADatabase(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "typo.db")
	if db, err := OpenExisting(missing); err == nil {
		db.Close()
		t.Fatal("a path with no database was opened")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("opening a missing database left %d files behind", len(entries))
	}
	db, err := OpenExisting(dir)
	if err == nil {
		db.Close()
		t.Fatal("a directory was opened as a database")
	}
	if !strings.Contains(err.Error(), "is not a database file") {
		t.Errorf("a directory is refused with %q, want it called no database file", err)
	}
}

// It runs no migration: a file it is pointed at is left as it is, also one
// that is no NMS database at all.
func TestOpenExistingRunsNoMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "other.db")
	plain, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plain.Exec(`CREATE TABLE marker (x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	plain.Close()

	db, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var tables int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table'`).Scan(&tables); err != nil || tables != 1 {
		t.Errorf("after opening it the file holds %d tables (%v), want the one it had: no migration is run", tables, err)
	}
}

// It opens the server's database while the server has it open, runs no
// migration, and what it writes is there for the server.
func TestOpenExistingWorksBesideTheServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nms.db")
	server, err := OpenFresh(path)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	before, err := SchemaVersion(server)
	if err != nil {
		t.Fatal(err)
	}
	// As if a newer binary's command met an older schema: the version is
	// left as it is.
	if _, err := server.Exec(`DELETE FROM goose_db_version WHERE version_id = ?`, before); err != nil {
		t.Fatal(err)
	}

	second, err := OpenExisting(path)
	if err != nil {
		t.Fatalf("beside the server: %v", err)
	}
	defer second.Close()
	if after, err := SchemaVersion(second); err != nil || after != before-1 {
		t.Errorf("schema version after the second open = %d (%v), want %d: no migration is run", after, err, before-1)
	}
	if _, err := second.Exec(`INSERT INTO users (id, username, password_hash, role) VALUES ('u1', 'kim', 'x', 'admin')`); err != nil {
		t.Fatalf("write beside the server: %v", err)
	}
	var n int
	if err := server.QueryRow(`SELECT COUNT(*) FROM users WHERE username = 'kim'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("the server sees %d such users (%v), want the one written beside it", n, err)
	}
	// Foreign keys hold on this connection too.
	if _, err := second.Exec(`INSERT INTO password_reset_tokens (token_hash, user_id, expires_at) VALUES ('h', 'no-such-user', CURRENT_TIMESTAMP)`); err == nil {
		t.Error("a row for a user that does not exist was stored: foreign keys are off on the second connection")
	}
}
