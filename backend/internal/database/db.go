package database

import (
	"database/sql"
	"embed"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

func Open(dbPath string) (*sql.DB, error) {
	// Pragmas like foreign_keys and busy_timeout are PER-CONNECTION, and
	// database/sql pools connections — the Exec pragmas below only ever hit the
	// one connection that happens to serve them. The modernc driver applies
	// _pragma DSN params to EVERY new connection, so FK enforcement (which the
	// ON DELETE CASCADE tables rely on) and the busy timeout hold pool-wide.
	sep := "?"
	if strings.Contains(dbPath, "?") {
		sep = "&"
	}
	dsn := dbPath + sep + "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	// SQLite pragmas for performance (kept for cache_size/temp_store, which the
	// DSN doesn't carry; the rest harmlessly re-applies on the first conn)
	pragmas := []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
		"PRAGMA busy_timeout=5000",
		"PRAGMA cache_size=-20000", // 20MB
		"PRAGMA foreign_keys=ON",
		"PRAGMA temp_store=MEMORY",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			db.Close()
			return nil, fmt.Errorf("exec pragma %q: %w", p, err)
		}
	}

	if err := runMigrations(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("run migrations: %w", err)
	}

	return db, nil
}

// OpenExisting opens the database file at path as a second process beside
// the server that owns it: the file must exist — a mistyped path must not
// leave an empty database behind —, no migration is run (the server's
// binary has run its own), and a write waits for the server's instead of
// failing at once.
func OpenExisting(dbPath string) (*sql.DB, error) {
	info, err := os.Stat(dbPath)
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("no database at %s", dbPath)
	}
	if err != nil {
		return nil, fmt.Errorf("the database at %s cannot be opened: %w", dbPath, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a database file", dbPath)
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, err
	}
	// mode=rw: open it, never create it.
	dsn := (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs),
		RawQuery: "mode=rw&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open database %s: %w", dbPath, err)
	}
	return db, nil
}

func runMigrations(db *sql.DB) error {
	goose.SetBaseFS(migrations)
	if err := goose.SetDialect("sqlite3"); err != nil {
		return err
	}
	return goose.Up(db, "migrations")
}
