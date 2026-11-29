package queries

import "database/sql"

// DBTX is what a query function needs of the database. *sql.DB and *sql.Tx
// both satisfy it, so the same write runs on its own or inside a caller's
// transaction: internal/ingest applies a whole batch of observations in one.
// The query functions take it as they are converted (M1); the others still
// take *sql.DB.
type DBTX interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
	// Prepare is for the batch writers: one statement for the many rows of a
	// dump (UpsertPortHosts, ReplaceInterfaceRelations).
	Prepare(query string) (*sql.Stmt, error)
}

// inOwnTx runs write on db — in a transaction of its own when db is the
// database itself, so that a batch writer handed *sql.DB still stores whole or
// not at all; in the caller's transaction otherwise.
func inOwnTx(db DBTX, write func(DBTX) error) error {
	whole, ok := db.(*sql.DB)
	if !ok {
		return write(db)
	}
	tx, err := whole.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := write(tx); err != nil {
		return err
	}
	return tx.Commit()
}

var (
	_ DBTX = (*sql.DB)(nil)
	_ DBTX = (*sql.Tx)(nil)
)
