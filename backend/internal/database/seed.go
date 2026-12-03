package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// A seed is a whole database for this instance to start from: a central
// that holds nothing yet takes a copy of its edge's (internal/edgehub writes
// the file, the next start puts it in place — AdoptSeed).

// SeedPath is where a complete, checked seed for the database at dbPath
// waits for the next start.
func SeedPath(dbPath string) string { return dbPath + ".seed" }

// SeedPartPath is where a seed is written while it arrives.
func SeedPartPath(dbPath string) string { return dbPath + ".seed.part" }

// AdoptSeed puts a waiting seed in the database's place, before the database
// is opened. What was there — the database file with its -wal and -shm — is
// moved aside as <dbPath>.before-seed-<time> (aside), never deleted. adopted
// is false, and nothing is touched, when no seed waits.
//
// It can be run again after a crash at any point: with the old files already
// aside it only moves the seed in.
func AdoptSeed(dbPath string, now time.Time) (aside string, adopted bool, err error) {
	seed := SeedPath(dbPath)
	if _, err := os.Stat(seed); errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	} else if err != nil {
		return "", false, fmt.Errorf("seed: %w", err)
	}
	aside = dbPath + ".before-seed-" + now.UTC().Format("20060102-150405")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Rename(dbPath+suffix, aside+suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", false, fmt.Errorf("seed: move %s aside: %w", dbPath+suffix, err)
		}
	}
	if err := os.Rename(seed, dbPath); err != nil {
		return aside, false, fmt.Errorf("seed: put it in place: %w", err)
	}
	// A part of an upload that was never finished belongs to no database now.
	if err := os.Remove(SeedPartPath(dbPath)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return aside, true, fmt.Errorf("seed: remove the unfinished upload: %w", err)
	}
	return aside, true, nil
}

// OpenReadOnly opens the database file at path for a look: read-only, no
// migration run, nothing written next to it. The file must not change while
// it is open.
func OpenReadOnly(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dsn := (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: "mode=ro&immutable=1"}).String()
	return sql.Open("sqlite", dsn)
}

// SchemaVersion is the highest migration applied to db.
func SchemaVersion(db *sql.DB) (int64, error) {
	var v sql.NullInt64
	if err := db.QueryRow(`SELECT MAX(version_id) FROM goose_db_version WHERE is_applied`).Scan(&v); err != nil {
		return 0, err
	}
	return v.Int64, nil
}

// LatestMigration is the highest migration this binary carries.
func LatestMigration() (int64, error) {
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return 0, err
	}
	var latest int64
	for _, e := range entries {
		prefix, _, ok := strings.Cut(e.Name(), "_")
		if !ok {
			continue
		}
		if n, err := strconv.ParseInt(prefix, 10, 64); err == nil && n > latest {
			latest = n
		}
	}
	if latest == 0 {
		return 0, errors.New("no migrations found")
	}
	return latest, nil
}

// Snapshot writes a consistent copy of db to path (VACUUM INTO): the
// database as of one moment, whatever is written to it meanwhile. path must
// not exist.
func Snapshot(ctx context.Context, db *sql.DB, path string) error {
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return fmt.Errorf("copy the database: %w", err)
	}
	return nil
}
