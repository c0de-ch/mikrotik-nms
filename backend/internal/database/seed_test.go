package database

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(raw)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// A waiting seed takes the database's place; what was there is moved aside
// whole — with its WAL files, which belong to the old database and would
// corrupt the new one — and never deleted. Without a seed nothing is
// touched.
func TestAdoptSeed(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "nms.db")
	at := time.Date(2026, 12, 3, 23, 4, 5, 0, time.UTC)
	write(t, db, "old")
	write(t, db+"-wal", "old wal")
	write(t, db+"-shm", "old shm")

	if aside, adopted, err := AdoptSeed(db, at); err != nil || adopted || aside != "" {
		t.Fatalf("no seed: %q, %v, %v", aside, adopted, err)
	}
	if read(t, db) != "old" || read(t, db+"-wal") != "old wal" {
		t.Fatal("without a seed the database was touched")
	}

	write(t, SeedPath(db), "seed")
	write(t, SeedPartPath(db), "half an upload")
	aside, adopted, err := AdoptSeed(db, at)
	if err != nil || !adopted || aside != db+".before-seed-20261203-230405" {
		t.Fatalf("adopt: %q, %v, %v", aside, adopted, err)
	}
	if read(t, db) != "seed" {
		t.Errorf("the database is %q, want the seed", read(t, db))
	}
	if exists(db+"-wal") || exists(db+"-shm") {
		t.Error("the old database's WAL files stand next to the seed")
	}
	if read(t, aside) != "old" || read(t, aside+"-wal") != "old wal" || read(t, aside+"-shm") != "old shm" {
		t.Errorf("the old database is not aside whole: %q, %q, %q", read(t, aside), read(t, aside+"-wal"), read(t, aside+"-shm"))
	}
	if exists(SeedPath(db)) || exists(SeedPartPath(db)) {
		t.Error("the seed, or the unfinished upload, is still waiting")
	}
	// Nothing waits any more: a second start changes nothing.
	if _, again, err := AdoptSeed(db, at.Add(time.Minute)); err != nil || again || read(t, db) != "seed" {
		t.Errorf("a second start: adopted %v, %v, database %q", again, err, read(t, db))
	}
}

// A start that was cut off after the old database was moved aside finishes
// the job; and a seed for a database that does not exist yet becomes it.
func TestAdoptSeedAfterACrash(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "nms.db")
	write(t, SeedPath(db), "seed")
	if _, adopted, err := AdoptSeed(db, time.Now()); err != nil || !adopted || read(t, db) != "seed" {
		t.Fatalf("adopted %v, %v; the database is %q", adopted, err, read(t, db))
	}
}

// A snapshot is a database of its own that can be looked at read-only —
// nothing is written next to it — and says which schema it has.
func TestSnapshotAndALookAtIt(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "nms.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO devices (id, address) VALUES ('d1', '192.0.2.1')`); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(dir, "copy of nms #1.db")
	if err := Snapshot(context.Background(), db, snap); err != nil {
		t.Fatal(err)
	}
	if err := Snapshot(context.Background(), db, snap); err == nil {
		t.Error("a snapshot was written over an existing file")
	}
	before, _ := os.ReadDir(dir)

	ro, err := OpenReadOnly(snap)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	var n int
	if err := ro.QueryRow(`SELECT COUNT(*) FROM devices`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the snapshot holds %d devices (%v), want 1", n, err)
	}
	if _, err := ro.Exec(`DELETE FROM devices`); err == nil {
		t.Error("a database opened for a look took a write")
	}
	latest, err := LatestMigration()
	if err != nil || latest < 40 {
		t.Fatalf("latest migration = %d (%v)", latest, err)
	}
	if v, err := SchemaVersion(ro); err != nil || v != latest {
		t.Errorf("the snapshot's schema is %d (%v), want this binary's %d", v, err, latest)
	}
	if after, _ := os.ReadDir(dir); len(after) != len(before) {
		t.Errorf("looking at the snapshot left files behind: %d entries before, %d after", len(before), len(after))
	}
}
