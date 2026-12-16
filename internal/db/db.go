// Package db is the StackBoard database: the SQLite file the TypeScript host also opens (lib/db.ts is
// authoritative for the schema), its pragmas, and its idempotent migrations — ported verbatim so both
// hosts can migrate the same file during the strangler and cutover is a binary swap.
//
// Open once per process and share the handle. Open applies the schema; it never runs the cold-start
// sweep — that belongs to whichever process owns session lifecycle (ColdStartSweep).
package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite" // pure-Go SQLite, driver name "sqlite"
)

// pragmas are lib/db.ts's, applied by the driver to EVERY pooled connection (they are per-connection
// in SQLite — set once, the second connection would run without busy_timeout or foreign keys; only
// journal_mode persists in the file). The driver runs busy_timeout first, so the rest wait on a lock.
// _dqs=0 matches better-sqlite3, which is built with SQLITE_DQS=0: a double-quoted string is an
// identifier, never a string literal, on both hosts.
const pragmas = "?_pragma=journal_mode(WAL)" +
	"&_pragma=foreign_keys(1)" +
	"&_pragma=busy_timeout(5000)" +
	"&_pragma=cache_size(-64000)" +
	"&_pragma=synchronous(NORMAL)" +
	"&_pragma=temp_store(MEMORY)" +
	"&_dqs=0"

// Open opens (creating it and its directory if needed) the database at path — STACKBOARD_DB, else
// ~/.stackboard/db.sqlite, resolved by the caller — and applies the schema.
//
// ponytail: the path rides the DSN as-is, so a path containing '?' would be cut there; no StackBoard
// path has one. Percent-encode into a file: URI if one ever does.
func Open(path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return nil, fmt.Errorf("db: %w", err)
	}
	db, err := sql.Open("sqlite", path+pragmas)
	if err != nil {
		return nil, fmt.Errorf("db: %w", err)
	}
	if err := migrate(context.Background(), db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// migrate applies the schema on one dedicated connection (see migrateSchema).
func migrate(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("db: %w", err)
	}
	defer conn.Close()
	return migrateSchema(ctx, conn)
}

// ColdStartSweep marks every agent_run a previous host lifecycle left 'running' as
// killed: PTY sessions die with the process, and a stale 'running' row
// makes start refuse with 409. lib/db.ts runs it on the first open in a process; here it is explicit
// because it must run ONLY in the process that owns session lifecycle — run while the TypeScript host
// still owns the PTYs, it would mark every live session killed under it.
func ColdStartSweep(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `UPDATE agent_run
     SET status = 'killed',
         ended_at = COALESCE(ended_at, unixepoch()),
         exit_reason = COALESCE(exit_reason, 'stale-on-restart')
     WHERE status IN ('running', 'paused')`); err != nil {
		return fmt.Errorf("db: sweep agent_run: %w", err)
	}
	// The Manager pool is gone, its history is not: a run the last host that had one left 'running'
	// ended with that host.
	if _, err := db.ExecContext(ctx, `UPDATE manager_run SET status = 'killed', ended_at = COALESCE(ended_at, unixepoch())
      WHERE status = 'running'`); err != nil {
		return fmt.Errorf("db: sweep manager_run: %w", err)
	}
	return nil
}

// EnsureConcurrencySample creates concurrency_sample the way lib/concurrency.ts does — lazily, by its
// owner, not in Open (a fresh TS database does not have it until the sampler first runs, so creating
// it in Open would make the two hosts' fresh schemas differ). Idempotent.
func EnsureConcurrencySample(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("db: %w", err)
	}
	defer conn.Close()
	m := &migrator{ctx: ctx, conn: conn}
	m.exec(`
    CREATE TABLE IF NOT EXISTS concurrency_sample (
      ts INTEGER PRIMARY KEY,
      count INTEGER NOT NULL
    );
  `)
	m.add(m.cols("concurrency_sample"), "working_count", `ALTER TABLE concurrency_sample ADD COLUMN working_count INTEGER`)
	return m.err
}

// EnsureActionItemAlertKey adds action_item.alert_key (actionitems.ProposeInput.AlertKey: the alert a
// row is one firing of; NULL = written before the column, empty = not an alert). Go-only, so it lives
// with its owner and not in Open, whose schema the TS goldens pin. Idempotent.
func EnsureActionItemAlertKey(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("db: %w", err)
	}
	defer conn.Close()
	m := &migrator{ctx: ctx, conn: conn}
	m.add(m.cols("action_item"), "alert_key", `ALTER TABLE action_item ADD COLUMN alert_key TEXT`)
	return m.err
}
