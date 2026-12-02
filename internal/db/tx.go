package db

import (
	"context"
	"database/sql"
	"fmt"
)

// Querier is what a statement runs on: *sql.DB, *sql.Conn and *sql.Tx all satisfy it, so a store
// function takes one and runs the same inside or outside a transaction.
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// WithTx runs fn inside one write transaction opened with BEGIN IMMEDIATE — better-sqlite3's
// db.transaction() takes the write lock up front the same way, so two writers never both read under
// a deferred transaction and then deadlock upgrading it (SQLITE_BUSY that busy_timeout cannot wait
// out). fn's error (or panic) rolls back; nil commits.
//
// The rule that goes with it: emit on the bus only AFTER WithTx returns nil. A listener that reads
// the row must see the committed write, and a rolled-back write must never have been announced.
func WithTx(ctx context.Context, d *sql.DB, fn func(q Querier) error) (err error) {
	conn, err := d.Conn(ctx)
	if err != nil {
		return fmt.Errorf("db: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("db: begin: %w", err)
	}
	done := false
	defer func() {
		if !done {
			// Background context: the caller's may be what was cancelled, and the connection goes
			// back to the pool — it must not go back mid-transaction.
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	if err := fn(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("db: commit: %w", err)
	}
	done = true
	return nil
}
