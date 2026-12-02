package db

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The goldens in testdata/ are databases the TypeScript host migrated (testdata/gen_golden.mjs);
// TestGoldensMatchLiveTS proves they are still what the TS host produces.

func TestFreshSchemaMatchesTS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "db.sqlite") // Open creates the directory
	openAndClose(t, path, false)
	assertSameDump(t, dump(t, golden(t, "fresh")), dump(t, path))
}

func TestLegacyMigrationMatchesTS(t *testing.T) {
	for _, name := range []string{"legacy", "ancient"} {
		t.Run(name, func(t *testing.T) {
			path := fixture(t, name)
			for _, boot := range []string{"boot1", "boot2"} {
				// A TS boot is migrateSchema + the cold-start sweep; Go splits them.
				openAndClose(t, path, true)
				assertSameDump(t, dump(t, golden(t, name+"."+boot)), dump(t, path))
			}
		})
	}
}

// Opening a database the TS host already migrated changes nothing: not the schema (schema_version
// counts every DDL), not a row.
func TestOpenTSMigratedIsNoop(t *testing.T) {
	for _, name := range []string{"fresh", "legacy.boot2", "ancient.boot2"} {
		t.Run(name, func(t *testing.T) {
			path := golden(t, name)
			// Unmasked: a re-stamped unixepoch() (say, the seen_at backfill escaping its guard) is a change.
			before, version := dumpExact(t, path), schemaVersion(t, path)
			openAndClose(t, path, false)
			if got := schemaVersion(t, path); got != version {
				t.Errorf("schema_version %d → %d: Open ran DDL on a migrated database", version, got)
			}
			assertSameDump(t, before, dumpExact(t, path))
		})
	}
}

// The strangler invariant: Open must never sweep — the TypeScript host may own those sessions.
func TestOpenDoesNotSweep(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db := mustOpen(t, path)
	mustExec(t, db, `INSERT INTO task (id, title, jira_key) VALUES (1, 't', 'SB-1')`)
	mustExec(t, db, `INSERT INTO agent_run (task_id, status) VALUES (1, 'running'), (1, 'paused'), (1, 'completed')`)
	mustExec(t, db, `INSERT INTO manager_run (status) VALUES ('running')`)
	db.Close()

	db = mustOpen(t, path)
	defer db.Close()
	if n := count(t, db, `SELECT count(*) FROM agent_run WHERE status IN ('running','paused')`); n != 2 {
		t.Fatalf("Open swept agent_run: %d live rows left, want 2", n)
	}
	if err := ColdStartSweep(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT count(*) FROM agent_run WHERE status = 'killed' AND exit_reason = 'stale-on-restart' AND ended_at IS NOT NULL`); n != 2 {
		t.Errorf("sweep killed %d agent_run rows, want 2", n)
	}
	if n := count(t, db, `SELECT count(*) FROM agent_run WHERE status = 'completed' AND ended_at IS NULL`); n != 1 {
		t.Errorf("sweep touched a finished run")
	}
	if n := count(t, db, `SELECT count(*) FROM manager_run WHERE status = 'killed' AND ended_at IS NOT NULL`); n != 1 {
		t.Errorf("sweep killed %d manager_run rows, want 1", n)
	}
}

// Connection pragmas are per-connection: every pooled connection carries them, including the one the
// migration used (whose table rebuilds turned foreign keys off and must have turned them back on).
func TestPragmasOnEveryConnection(t *testing.T) {
	db := mustOpen(t, filepath.Join(t.TempDir(), "db.sqlite")) // fresh: the repo rebuild runs
	defer db.Close()
	ctx := context.Background()
	want := map[string]string{
		"foreign_keys": "1", "busy_timeout": "5000", "cache_size": "-64000",
		"synchronous": "1", "temp_store": "2", "journal_mode": "wal",
	}
	var conns []*sql.Conn
	for range 3 { // held at once, so the pool must open new ones
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		conns = append(conns, c)
	}
	for i, c := range conns {
		for p, w := range want {
			var got string
			if err := c.QueryRowContext(ctx, "PRAGMA "+p).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != w {
				t.Errorf("conn %d: PRAGMA %s = %s, want %s", i, p, got, w)
			}
		}
		// better-sqlite3 is built with SQLITE_DQS=0: a double-quoted string is never a literal.
		if _, err := c.ExecContext(ctx, `SELECT "no such column"`); err == nil {
			t.Errorf("conn %d: double-quoted string accepted as a literal", i)
		}
	}
}

func TestEnsureConcurrencySample(t *testing.T) {
	db := mustOpen(t, filepath.Join(t.TempDir(), "db.sqlite"))
	defer db.Close()
	ctx := context.Background()
	mustExec(t, db, `CREATE TABLE concurrency_sample (ts INTEGER PRIMARY KEY, count INTEGER NOT NULL)`) // the pre-working_count shape
	for range 2 {
		if err := EnsureConcurrencySample(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(t, db, `INSERT INTO concurrency_sample (ts, count, working_count) VALUES (1, 2, 1)`)
}

func TestIntervalToCron(t *testing.T) {
	for in, want := range map[string]string{
		"@every 30s":    "*/30 * * * * *",
		"@every 59s":    "*/59 * * * * *",
		"@every 60s":    "0 */1 * * * *",
		"@every 90s":    "0 */2 * * * *", // Math.round(1.5) = 2
		"@every 150s":   "0 */3 * * * *",
		"@every 5m":     "0 */5 * * *",
		"@every 2h":     "0 0 */2 * * *",
		" @EVERY 45S  ": "*/45 * * * * *",
		"@every  7m":    "0 */7 * * *",
	} {
		if got, ok := intervalToCron(in); !ok || got != want {
			t.Errorf("intervalToCron(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"@every 7x", "@every 5", "*/15 * * * *", "@every 1.5m", "@every5m"} {
		if got, ok := intervalToCron(in); ok {
			t.Errorf("intervalToCron(%q) = %q; want no match", in, got)
		}
	}
}

// TestGoldensMatchLiveTS regenerates every golden from a TypeScript checkout and compares it with the
// committed one. Set STACKBOARD_TS_ROOT (and STACKBOARD_TS_NODE if `node` on PATH is older than
// 22.18) to run it.
func TestGoldensMatchLiveTS(t *testing.T) {
	root := os.Getenv("STACKBOARD_TS_ROOT")
	if root == "" {
		t.Skip("STACKBOARD_TS_ROOT not set")
	}
	node := os.Getenv("STACKBOARD_TS_NODE")
	if node == "" {
		node = "node"
	}
	out := t.TempDir()
	cmd := exec.Command(node, "testdata/gen_golden.mjs", out)
	cmd.Env = append(os.Environ(), "STACKBOARD_TS_ROOT="+root)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("gen_golden: %v\n%s", err, b)
	}
	for _, name := range []string{"fresh", "legacy.boot1", "legacy.boot2", "ancient.boot1", "ancient.boot2"} {
		t.Run(name, func(t *testing.T) {
			assertSameDump(t, dump(t, golden(t, name)), dump(t, gunzipTo(t, filepath.Join(out, name+".sqlite.gz"))))
		})
	}
}

// --- helpers ---

func mustOpen(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func openAndClose(t *testing.T, path string, sweep bool) {
	t.Helper()
	db := mustOpen(t, path)
	if sweep {
		if err := ColdStartSweep(context.Background(), db); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func mustExec(t *testing.T, db *sql.DB, q string) {
	t.Helper()
	if _, err := db.Exec(q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func count(t *testing.T, db *sql.DB, q string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// raw opens a database WITHOUT migrating it.
func raw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func schemaVersion(t *testing.T, path string) int {
	t.Helper()
	db := raw(t, path)
	defer db.Close()
	return count(t, db, `PRAGMA schema_version`)
}

// fixture builds testdata/<name>.sql into a fresh file, as gen_golden.mjs does for the TS host.
func fixture(t *testing.T, name string) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("testdata", name+".sql"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name+".sqlite")
	db := raw(t, path)
	mustExec(t, db, string(src))
	db.Close()
	return path
}

func golden(t *testing.T, name string) string {
	t.Helper()
	return gunzipTo(t, filepath.Join("testdata", name+".sqlite.gz"))
}

func gunzipTo(t *testing.T, gz string) string {
	t.Helper()
	f, err := os.Open(gz)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), strings.TrimSuffix(filepath.Base(gz), ".gz"))
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// now marks a value a migration stamped with unixepoch(): the fixtures' own timestamps are all small,
// and the golden was stamped at a different moment than this run.
const now = "<unixepoch()>"

// dump renders what a database IS — user_version, every sqlite_master entry (its stored SQL included:
// SQLite keeps the CREATE text verbatim), and every row of every table — as indented JSON, one value
// per line so a mismatch diffs readably.
func dump(t *testing.T, path string) string {
	t.Helper()
	return dumpDB(t, path, true)
}

// dumpExact is dump without masking unixepoch() stamps.
func dumpExact(t *testing.T, path string) string {
	t.Helper()
	return dumpDB(t, path, false)
}

func dumpDB(t *testing.T, path string, mask bool) string {
	t.Helper()
	db := raw(t, path)
	defer db.Close()
	out := map[string]any{"user_version": count(t, db, `PRAGMA user_version`)}

	var schema [][]any
	var tables []string
	for _, r := range query(t, db, `SELECT type, name, tbl_name, sql FROM sqlite_master ORDER BY type, name`) {
		schema = append(schema, r)
		if r[0] == "table" {
			tables = append(tables, r[1].(string))
		}
	}
	out["schema"] = schema
	data := map[string]any{}
	for _, tbl := range tables {
		rows := query(t, db, fmt.Sprintf(`SELECT * FROM "%s" ORDER BY rowid`, tbl))
		for _, r := range rows {
			for i, v := range r {
				if n, ok := v.(int64); ok && mask && n > 1_500_000_000 {
					r[i] = now
				}
			}
		}
		data[tbl] = rows
	}
	out["data"] = data
	b, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func query(t *testing.T, db *sql.DB, q string) [][]any {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				vals[i] = string(b)
			}
		}
		out = append(out, vals)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func assertSameDump(t *testing.T, want, got string) {
	t.Helper()
	if want == got {
		return
	}
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < len(w) || i < len(g); i++ {
		if i >= len(w) || i >= len(g) || w[i] != g[i] {
			lo := max(0, i-6)
			t.Fatalf("dump differs at line %d\n--- TS (want)\n%s\n--- Go (got)\n%s",
				i+1, excerpt(w, lo, i+6), excerpt(g, lo, i+6))
		}
	}
}

func excerpt(lines []string, lo, hi int) string {
	var b bytes.Buffer
	for i := lo; i < hi && i < len(lines); i++ {
		fmt.Fprintf(&b, "%5d %s\n", i+1, lines[i])
	}
	return b.String()
}
