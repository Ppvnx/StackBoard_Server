package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// migrateSchema is lib/db.ts migrateSchema, step for step and in the same order (the order is
// load-bearing: see the comments at each step). Every step is idempotent — CREATE … IF NOT EXISTS, or
// guarded by a PRAGMA table_info / sqlite_master probe — so both hosts may run it against the same
// file on every boot. It runs on ONE connection: the FK-off table rebuilds need the PRAGMA and the
// transaction on the same connection, and the TS host has only one.
//
// Never add a Go-only step before cutover: a column added on one side must land on both.
func migrateSchema(ctx context.Context, conn *sql.Conn) error {
	m := &migrator{ctx: ctx, conn: conn}

	// Pre-schema rename: the deferred-message table was `todo`; it is now `scheduled_message`. Rename
	// in place BEFORE the CREATE block would otherwise make an empty new table.
	hasOldTodo := m.exists(`SELECT 1 FROM sqlite_master WHERE type='table' AND name='todo'`)
	hasScheduled := m.exists(`SELECT 1 FROM sqlite_master WHERE type='table' AND name='scheduled_message'`)
	if hasOldTodo && !hasScheduled {
		m.exec(`ALTER TABLE todo RENAME TO scheduled_message`)
	}
	m.exec(`DROP INDEX IF EXISTS idx_todo_status_fire`)

	m.exec(initSQL)

	tdCols := m.cols("task_document")
	m.add(tdCols, "permission", `ALTER TABLE task_document ADD COLUMN permission TEXT NOT NULL DEFAULT 'read'`)
	// No REFERENCES on the added column (ALTER cannot carry one); fresh DBs get the constraint.
	m.add(tdCols, "copy_of", `ALTER TABLE task_document ADD COLUMN copy_of INTEGER`)

	pdCols := m.cols("priority_defer")
	m.add(pdCols, "until", `ALTER TABLE priority_defer ADD COLUMN until INTEGER`)

	saCols := m.cols("slack_activity")
	m.add(saCols, "messages", `ALTER TABLE slack_activity ADD COLUMN messages TEXT`)
	m.add(saCols, "resolved_at", `ALTER TABLE slack_activity ADD COLUMN resolved_at INTEGER`)
	m.add(saCols, "proposed_ts", `ALTER TABLE slack_activity ADD COLUMN proposed_ts TEXT`)

	// slack_sent queue columns: old rows default to 'sent', so history needs no data migration.
	ssCols := m.cols("slack_sent")
	if len(ssCols) > 0 {
		m.add(ssCols, "status", `ALTER TABLE slack_sent ADD COLUMN status TEXT NOT NULL DEFAULT 'sent'`)
		m.add(ssCols, "fire_at", `ALTER TABLE slack_sent ADD COLUMN fire_at INTEGER`)
		m.add(ssCols, "error", `ALTER TABLE slack_sent ADD COLUMN error TEXT`)
	}

	// pr_comment: the `approve` 0/1 flag became the typed `action` column.
	pcCols := m.cols("pr_comment")
	if len(pcCols) > 0 && !pcCols.has("action") {
		m.exec(`ALTER TABLE pr_comment ADD COLUMN action TEXT NOT NULL DEFAULT 'comment'`)
		if pcCols.has("approve") {
			m.exec(`UPDATE pr_comment SET action = 'approve' WHERE approve = 1`)
		}
	}
	if pcCols.has("approve") {
		m.exec(`ALTER TABLE pr_comment DROP COLUMN approve`)
	}
	if len(pcCols) > 0 {
		m.add(pcCols, "quote", `ALTER TABLE pr_comment ADD COLUMN quote TEXT`)
		m.add(pcCols, "thread_id", `ALTER TABLE pr_comment ADD COLUMN thread_id TEXT`)
	}

	auxCols := m.cols("aux_session")
	if len(auxCols) > 0 {
		m.add(auxCols, "activity", `ALTER TABLE aux_session ADD COLUMN activity TEXT NOT NULL DEFAULT 'working'`)
		m.add(auxCols, "last_user_prompt", `ALTER TABLE aux_session ADD COLUMN last_user_prompt TEXT`)
	}

	m.exec(taskDependencySQL)
	m.exec(orchestratorEventSQL)

	have := m.cols("task")
	m.add(have, "jira_assignee_account_id", `ALTER TABLE task ADD COLUMN jira_assignee_account_id TEXT`)
	m.add(have, "jira_assignee_name", `ALTER TABLE task ADD COLUMN jira_assignee_name TEXT`)
	m.add(have, "jira_assignee_email", `ALTER TABLE task ADD COLUMN jira_assignee_email TEXT`)
	m.add(have, "claude_session_id", `ALTER TABLE task ADD COLUMN claude_session_id TEXT`)
	m.add(have, "jira_issue_type", `ALTER TABLE task ADD COLUMN jira_issue_type TEXT`)
	m.add(have, "jira_parent_key", `ALTER TABLE task ADD COLUMN jira_parent_key TEXT`)
	m.add(have, "jira_in_sprint", `ALTER TABLE task ADD COLUMN jira_in_sprint INTEGER NOT NULL DEFAULT 0`)
	m.add(have, "judge_enabled", `ALTER TABLE task ADD COLUMN judge_enabled INTEGER NOT NULL DEFAULT 1`)
	m.add(have, "judge_last_column", `ALTER TABLE task ADD COLUMN judge_last_column TEXT`)
	m.add(have, "judge_last_reason", `ALTER TABLE task ADD COLUMN judge_last_reason TEXT`)
	m.add(have, "judge_last_at", `ALTER TABLE task ADD COLUMN judge_last_at INTEGER`)
	m.add(have, "judge_last_source", `ALTER TABLE task ADD COLUMN judge_last_source TEXT`)
	// Retire the old 'judge_manager' verdict source (every boot; a no-op once none remain).
	m.exec(`UPDATE task SET judge_last_source = 'judge' WHERE judge_last_source = 'judge_manager'`)
	// The Manager is gone (2026-12-16): a verdict it stamped stays on its card, under the source an
	// automation's verdict carries; its run log, its decisions and the per-task switch (below) are dropped.
	m.exec(`UPDATE task SET judge_last_source = 'auto' WHERE judge_last_source = 'manager'`)
	m.exec(`DROP TABLE IF EXISTS manager_decision`)
	m.exec(`DROP TABLE IF EXISTS manager_run`)
	if !have.has("first_in_progress_at") {
		m.exec(`ALTER TABLE task ADD COLUMN first_in_progress_at INTEGER`)
		m.exec(backfillFirstInProgressSQL)
	}
	if !have.has("done_at") {
		m.exec(`ALTER TABLE task ADD COLUMN done_at INTEGER`)
		m.exec(backfillDoneAtSQL)
	}
	if !have.has("blocked_at") {
		m.exec(`ALTER TABLE task ADD COLUMN blocked_at INTEGER`)
		m.exec(`UPDATE task SET blocked_at = updated_at WHERE column_id = 'blocked'`)
	}
	m.add(have, "launcher_name", `ALTER TABLE task ADD COLUMN launcher_name TEXT`)
	m.add(have, "last_launched_with", `ALTER TABLE task ADD COLUMN last_launched_with TEXT`)
	m.add(have, "auto_resume_suppressed", `ALTER TABLE task ADD COLUMN auto_resume_suppressed INTEGER NOT NULL DEFAULT 0`)
	m.add(have, "idle_closed", `ALTER TABLE task ADD COLUMN idle_closed INTEGER NOT NULL DEFAULT 0`)
	m.add(have, "last_user_prompt", `ALTER TABLE task ADD COLUMN last_user_prompt TEXT`)
	m.add(have, "queued_messages", `ALTER TABLE task ADD COLUMN queued_messages TEXT`)
	m.add(have, "mcp_overrides", `ALTER TABLE task ADD COLUMN mcp_overrides TEXT`)
	m.add(have, "last_launched_mcp", `ALTER TABLE task ADD COLUMN last_launched_mcp TEXT`)
	m.add(have, "extra_overrides", `ALTER TABLE task ADD COLUMN extra_overrides TEXT`)
	if have.has("hidden_from_board") {
		m.tryExec(`ALTER TABLE task DROP COLUMN hidden_from_board`)
	}
	if have.has("manager_enabled") {
		m.tryExec(`ALTER TABLE task DROP COLUMN manager_enabled`)
	}
	m.add(have, "auto_compact_enabled", `ALTER TABLE task ADD COLUMN auto_compact_enabled INTEGER NOT NULL DEFAULT 1`)
	m.add(have, "slack_permalink", `ALTER TABLE task ADD COLUMN slack_permalink TEXT`)
	m.add(have, "pastebin", `ALTER TABLE task ADD COLUMN pastebin TEXT`)
	m.add(have, "github_label", `ALTER TABLE task ADD COLUMN github_label TEXT`)
	m.add(have, "integration_branch", `ALTER TABLE task ADD COLUMN integration_branch TEXT`)
	m.add(have, "archived", `ALTER TABLE task ADD COLUMN archived INTEGER NOT NULL DEFAULT 0`)
	m.add(have, "folder_id", `ALTER TABLE task ADD COLUMN folder_id INTEGER`)
	m.add(have, "orchestrator", `ALTER TABLE task ADD COLUMN orchestrator TEXT`)
	if !have.has("seen_at") {
		// The backfill is INSIDE the guard on purpose: run unconditionally it would re-stamp — and so
		// clear the NEW badge on — every unseen card on every boot.
		m.exec(`ALTER TABLE task ADD COLUMN seen_at INTEGER`)
		m.exec(`UPDATE task SET seen_at = unixepoch()`)
	}
	// Legacy task.review_pr_url → a task_tracking_pr row, then drop the column.
	if have.has("review_pr_url") {
		m.exec(migrateReviewPrURLSQL)
		m.tryExec(`ALTER TABLE task DROP COLUMN review_pr_url`)
	}

	// One-shot data migrations, gated by the version read ONCE here.
	userVersion := m.userVersion()
	if userVersion < 1 {
		m.exec(`UPDATE task SET judge_enabled = 1 WHERE judge_enabled = 0`)
		m.exec(`PRAGMA user_version = 1`)
	}
	if userVersion < 2 {
		m.exec(`UPDATE task SET column_id = 'awaiting_user_action' WHERE column_id = 'blocked'`)
		m.exec(`UPDATE task SET judge_last_column = 'awaiting_user_action' WHERE judge_last_column = 'blocked'`)
		m.exec(`PRAGMA user_version = 2`)
	}
	if userVersion < 3 {
		for _, r := range m.everySchedules() {
			if cron, ok := intervalToCron(r.schedule); ok {
				m.exec(`UPDATE cron_job SET schedule = ? WHERE id = ?`, cron, r.id)
			}
		}
		m.exec(`PRAGMA user_version = 3`)
	}
	if userVersion < 4 {
		m.exec(backfillSlackPermalinkSQL)
		m.exec(`PRAGMA user_version = 4`)
	}
	if userVersion < 5 {
		m.exec(moveSlackActivityScheduleSQL)
		m.exec(`PRAGMA user_version = 5`)
	}
	// SQLite cannot DROP a UNIQUE column; rebuild the table without `key`. Note it keeps only the
	// eleven columns it names — exactly as the TS host does; the next boot re-adds the rest.
	if have.has("key") {
		m.rebuild(rebuildTaskSQL)
	}
	m.exec(`CREATE INDEX IF NOT EXISTS idx_task_claude_session ON task(claude_session_id)`)
	m.exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_task_jira_key ON task(jira_key)`)

	wsHave := m.cols("workspace")
	m.add(wsHave, "is_primary", `ALTER TABLE workspace ADD COLUMN is_primary INTEGER NOT NULL DEFAULT 0`)
	m.add(wsHave, "use_worktree", `ALTER TABLE workspace ADD COLUMN use_worktree INTEGER NOT NULL DEFAULT 1`)
	m.add(wsHave, "detached_ref", `ALTER TABLE workspace ADD COLUMN detached_ref TEXT`)
	// A repo may be attached to a task at most once — but the constraint is laid down only when the
	// data already satisfies it, so a legacy DB with dupes does not fail the whole migration.
	if !m.exists(`SELECT 1 FROM workspace GROUP BY task_id, repo_id HAVING COUNT(*) > 1 LIMIT 1`) {
		m.exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_workspace_task_repo ON workspace(task_id, repo_id)`)
	}

	runCols := m.cols("agent_run")
	if !runCols.has("last_activity_at") {
		m.exec(`ALTER TABLE agent_run ADD COLUMN last_activity_at INTEGER`)
		m.exec(backfillLastActivitySQL)
	}
	if runCols.has("context_pct") {
		m.tryExec(`ALTER TABLE agent_run DROP COLUMN context_pct`)
	}
	m.add(runCols, "context_tokens", `ALTER TABLE agent_run ADD COLUMN context_tokens INTEGER`)
	m.add(runCols, "compacted_at", `ALTER TABLE agent_run ADD COLUMN compacted_at INTEGER`)
	m.add(runCols, "cleared_at", `ALTER TABLE agent_run ADD COLUMN cleared_at INTEGER`)
	m.add(runCols, "bg_task_at", `ALTER TABLE agent_run ADD COLUMN bg_task_at INTEGER`)
	m.add(runCols, "bg_wait_since", `ALTER TABLE agent_run ADD COLUMN bg_wait_since INTEGER`)
	m.add(runCols, "token_saving_acted_at", `ALTER TABLE agent_run ADD COLUMN token_saving_acted_at INTEGER`)
	m.add(runCols, "auto_compact_at", `ALTER TABLE agent_run ADD COLUMN auto_compact_at INTEGER`)
	m.add(runCols, "injected_pending_at", `ALTER TABLE agent_run ADD COLUMN injected_pending_at INTEGER`)
	m.add(runCols, "pending_question", `ALTER TABLE agent_run ADD COLUMN pending_question TEXT`)
	m.add(runCols, "queued_compact_at", `ALTER TABLE agent_run ADD COLUMN queued_compact_at INTEGER`)
	m.add(runCols, "cache_ttl", `ALTER TABLE agent_run ADD COLUMN cache_ttl TEXT`)
	m.add(runCols, "role", `ALTER TABLE agent_run ADD COLUMN role TEXT`)
	m.add(runCols, "claude_session_id", `ALTER TABLE agent_run ADD COLUMN claude_session_id TEXT`)
	m.add(runCols, "spawn_settings", `ALTER TABLE agent_run ADD COLUMN spawn_settings TEXT`)

	repoCols := m.cols("repo")
	if repoCols.has("canonical_memory_dir") {
		m.tryExec(`ALTER TABLE repo DROP COLUMN canonical_memory_dir`)
	}
	m.add(repoCols, "color", `ALTER TABLE repo ADD COLUMN color TEXT`)
	m.add(repoCols, "ssh_host", `ALTER TABLE repo ADD COLUMN ssh_host TEXT`)
	// repo.path shipped column-level UNIQUE; rebuild once onto a unique (host, path) index. This runs
	// on a FRESH database too — the CREATE above still says `path … UNIQUE`.
	if repoSQL := m.text(`SELECT sql FROM sqlite_master WHERE type='table' AND name='repo'`); repoSQL != "" && repoPathUnique.MatchString(repoSQL) {
		m.rebuild(rebuildRepoSQL)
	} else {
		m.exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_repo_host_path ON repo(COALESCE(ssh_host, ''), path)`)
	}
	// AFTER the repo rebuild, which would drop it.
	repoCols2 := m.cols("repo")
	m.add(repoCols2, "ci_ignore_checks", `ALTER TABLE repo ADD COLUMN ci_ignore_checks TEXT`)

	// notification.task_id shipped NOT NULL; rebuild once to relax it.
	if notnull, ok := m.cols("notification")["task_id"]; ok && notnull {
		m.rebuild(rebuildNotificationSQL)
	}
	// AFTER the rebuild above, whose column list does not name it.
	notifCols2 := m.cols("notification")
	m.add(notifCols2, "action_item_id", `ALTER TABLE notification ADD COLUMN action_item_id INTEGER`)
	m.exec(`UPDATE notification SET type = 'session_stopped' WHERE type = 'session_ready'`)

	m.exec(prAskReviewSQL)
	prHave := m.cols("task_pr")
	if prHave.has("ask_review_at") {
		m.exec(migrateAskReviewSQL)
		for _, col := range []string{
			"ask_review_slack_url",
			"ask_review_channel",
			"ask_review_ts",
			"ask_review_channel_id",
			"ask_review_at",
		} {
			m.tryExec(`ALTER TABLE task_pr DROP COLUMN ` + col)
		}
	}

	m.exec(dropDeadTablesSQL)

	prSnapHave := m.cols("pr_snapshot")
	m.add(prSnapHave, "pr_number", `ALTER TABLE pr_snapshot ADD COLUMN pr_number INTEGER`)
	m.add(prSnapHave, "title", `ALTER TABLE pr_snapshot ADD COLUMN title TEXT`)
	m.add(prSnapHave, "mergeable", `ALTER TABLE pr_snapshot ADD COLUMN mergeable TEXT`)
	m.add(prSnapHave, "checks_passed", `ALTER TABLE pr_snapshot ADD COLUMN checks_passed INTEGER`)
	m.add(prSnapHave, "checks_failed", `ALTER TABLE pr_snapshot ADD COLUMN checks_failed INTEGER`)
	m.add(prSnapHave, "checks_pending", `ALTER TABLE pr_snapshot ADD COLUMN checks_pending INTEGER`)
	m.add(prSnapHave, "failure_notified_at", `ALTER TABLE pr_snapshot ADD COLUMN failure_notified_at INTEGER`)
	m.add(prSnapHave, "last_review_handled_at", `ALTER TABLE pr_snapshot ADD COLUMN last_review_handled_at TEXT`)
	m.add(prSnapHave, "conflict_notified_at", `ALTER TABLE pr_snapshot ADD COLUMN conflict_notified_at INTEGER`)
	m.add(prSnapHave, "merge_state_status", `ALTER TABLE pr_snapshot ADD COLUMN merge_state_status TEXT`)
	m.add(prSnapHave, "author", `ALTER TABLE pr_snapshot ADD COLUMN author TEXT`)
	m.add(prSnapHave, "is_draft", `ALTER TABLE pr_snapshot ADD COLUMN is_draft INTEGER`)
	m.add(prSnapHave, "reviews_json", `ALTER TABLE pr_snapshot ADD COLUMN reviews_json TEXT`)
	m.add(prSnapHave, "comments_json", `ALTER TABLE pr_snapshot ADD COLUMN comments_json TEXT`)
	m.add(prSnapHave, "last_commit_at", `ALTER TABLE pr_snapshot ADD COLUMN last_commit_at TEXT`)
	m.add(prSnapHave, "labels_json", `ALTER TABLE pr_snapshot ADD COLUMN labels_json TEXT`)
	m.add(prSnapHave, "closed_at", `ALTER TABLE pr_snapshot ADD COLUMN closed_at TEXT`)
	// Review feedback the poller handed to the queue instead of waking the agent (unix s of the newest
	// comment): the pr_review row lasts until a commit or a prompt to the card's agent comes after it.
	m.add(prSnapHave, "review_feedback_at", `ALTER TABLE pr_snapshot ADD COLUMN review_feedback_at INTEGER`)
	// Of checks_pending, the Terrateam/Atlantis APPLY checks: only the apply comment finishes those.
	m.add(prSnapHave, "checks_pending_apply", `ALTER TABLE pr_snapshot ADD COLUMN checks_pending_apply INTEGER`)
	runSnapHave := m.cols("run_snapshot")
	m.add(runSnapHave, "name", `ALTER TABLE run_snapshot ADD COLUMN name TEXT`)
	m.add(runSnapHave, "workflow_name", `ALTER TABLE run_snapshot ADD COLUMN workflow_name TEXT`)
	m.add(runSnapHave, "created_at_iso", `ALTER TABLE run_snapshot ADD COLUMN created_at_iso TEXT`)
	m.add(runSnapHave, "event", `ALTER TABLE run_snapshot ADD COLUMN event TEXT`)

	userPromptHave := m.cols("user_prompt")
	m.add(userPromptHave, "prompt_text", `ALTER TABLE user_prompt ADD COLUMN prompt_text TEXT`)
	if userPromptHave.has("session_id") {
		m.exec(`ALTER TABLE user_prompt DROP COLUMN session_id`) // not tolerated in TS either
	}

	docCols := m.cols("task_document")
	if len(docCols) > 0 {
		m.add(docCols, "title", `ALTER TABLE task_document ADD COLUMN title TEXT`)
	}

	injectedPromptHave := m.cols("injected_prompt")
	m.add(injectedPromptHave, "prompt_text", `ALTER TABLE injected_prompt ADD COLUMN prompt_text TEXT`)
	m.add(injectedPromptHave, "consumed_at", `ALTER TABLE injected_prompt ADD COLUMN consumed_at INTEGER`)
	// After the column is guaranteed to exist.
	m.exec(injectedPromptUnconsumedSQL)

	cronHave := m.cols("cron_job")
	m.add(cronHave, "prev_status", `ALTER TABLE cron_job ADD COLUMN prev_status TEXT`)
	m.add(cronHave, "prev_started_at", `ALTER TABLE cron_job ADD COLUMN prev_started_at INTEGER`)
	m.add(cronHave, "prev_ended_at", `ALTER TABLE cron_job ADD COLUMN prev_ended_at INTEGER`)
	m.add(cronHave, "prev_exit_code", `ALTER TABLE cron_job ADD COLUMN prev_exit_code INTEGER`)
	m.add(cronHave, "prev_log", `ALTER TABLE cron_job ADD COLUMN prev_log TEXT`)

	m.exec(`DROP TABLE IF EXISTS push_subscription`)

	oneshotHave := m.cols("oneshot_run")
	for _, col := range []string{"input_tokens", "cache_write_tokens", "cache_read_tokens", "output_tokens"} {
		m.add(oneshotHave, col, `ALTER TABLE oneshot_run ADD COLUMN `+col+` INTEGER`)
	}

	itemHave := m.cols("action_item")
	for _, col := range []string{"pr_title", "pr_author"} {
		m.add(itemHave, col, `ALTER TABLE action_item ADD COLUMN `+col+` TEXT`)
	}

	m.add(m.cols("background_task"), "pid", `ALTER TABLE background_task ADD COLUMN pid INTEGER`)

	m.exec(noteSQL)
	m.exec(reviewFileSQL)
	m.exec(alertEpisodeSQL)
	m.exec(sessionMessageSQL)
	return m.err
}

var repoPathUnique = regexp.MustCompile(`(?i)path\s+TEXT\s+NOT\s+NULL\s+UNIQUE`)

// intervalToCron maps a legacy `@every <n>s|m|h` to an equivalent cron expression (6-field when it
// needs seconds), for the one-time user_version 3 migration. ok=false if it is not an interval.
func intervalToCron(expr string) (string, bool) {
	m := everyRE.FindStringSubmatch(strings.TrimSpace(expr))
	if m == nil {
		return "", false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return "", false // ponytail: digits past int range; TS would print a float — never seen in a real schedule
	}
	switch strings.ToLower(m[2]) {
	case "s":
		if n >= 60 {
			return fmt.Sprintf("0 */%d * * * *", int(math.Floor(float64(n)/60+0.5))), true // JS Math.round
		}
		return fmt.Sprintf("*/%d * * * * *", n), true
	case "m":
		return fmt.Sprintf("0 */%d * * *", n), true
	}
	return fmt.Sprintf("0 0 */%d * * *", n), true
}

var everyRE = regexp.MustCompile(`(?i)^@every\s+(\d+)(s|m|h)$`)

// migrator runs statements on one connection. The first error sticks: every later step is a no-op
// and every probe answers empty, so migrateSchema reads like the TS it mirrors (where any failure
// throws out of the whole migration).
type migrator struct {
	ctx  context.Context
	conn *sql.Conn
	err  error
}

// columns is PRAGMA table_info: column name → NOT NULL. Empty when the table does not exist.
type columns map[string]bool

func (c columns) has(name string) bool { _, ok := c[name]; return ok }

func (m *migrator) exec(q string, args ...any) {
	if m.err != nil {
		return
	}
	if _, err := m.conn.ExecContext(m.ctx, q, args...); err != nil {
		first, _, _ := strings.Cut(strings.TrimSpace(q), "\n")
		m.err = fmt.Errorf("db migrate: %s: %w", first, err)
	}
}

// add is the guarded ALTER TABLE … ADD COLUMN every probe below gates.
func (m *migrator) add(have columns, name, q string) {
	if !have.has(name) {
		m.exec(q)
	}
}

// tryExec is the TS host's try/catch around a DROP COLUMN (SQLite < 3.35): logged, never fatal.
func (m *migrator) tryExec(q string) {
	if m.err != nil {
		return
	}
	if _, err := m.conn.ExecContext(m.ctx, q); err != nil {
		log.Printf("[db] %s: %v", q, err)
	}
}

// rebuild runs a BEGIN…COMMIT table swap with foreign keys OFF, so DROP TABLE task does not cascade
// and DROP TABLE repo does not trip workspace's RESTRICT. Same connection for the PRAGMA and the
// transaction; foreign keys go back ON whatever happens (TS: try/finally).
func (m *migrator) rebuild(q string) {
	if m.err != nil {
		return
	}
	m.exec(`PRAGMA foreign_keys = OFF`)
	m.exec(q)
	if m.err != nil {
		// TS leaves the failed transaction open on its one connection; a pooled connection must not
		// go back to the pool mid-transaction.
		_, _ = m.conn.ExecContext(m.ctx, `ROLLBACK`)
	}
	if _, err := m.conn.ExecContext(m.ctx, `PRAGMA foreign_keys = ON`); err != nil && m.err == nil {
		m.err = err
	}
}

func (m *migrator) exists(q string) bool {
	return m.text(q) != ""
}

// text answers the first column of the first row as a string ("" for no row or NULL).
func (m *migrator) text(q string) string {
	if m.err != nil {
		return ""
	}
	var v sql.NullString
	err := m.conn.QueryRowContext(m.ctx, q).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		m.err = fmt.Errorf("db migrate: %s: %w", q, err)
		return ""
	}
	if !v.Valid {
		return ""
	}
	return v.String
}

func (m *migrator) cols(table string) columns {
	have := columns{}
	if m.err != nil {
		return have
	}
	rows, err := m.conn.QueryContext(m.ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		m.err = err
		return have
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid, notnull, pk int
			name             string
			typ              sql.NullString
			dflt             any
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			m.err = err
			return have
		}
		have[name] = notnull == 1
	}
	if err := rows.Err(); err != nil {
		m.err = err
	}
	return have
}

func (m *migrator) userVersion() int {
	if m.err != nil {
		return 0
	}
	var v int
	if err := m.conn.QueryRowContext(m.ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		m.err = err
	}
	return v
}

type everySchedule struct {
	id       int64
	schedule string
}

func (m *migrator) everySchedules() []everySchedule {
	if m.err != nil {
		return nil
	}
	rows, err := m.conn.QueryContext(m.ctx, `SELECT id, schedule FROM cron_job WHERE schedule LIKE '@every %'`)
	if err != nil {
		m.err = err
		return nil
	}
	defer rows.Close()
	var out []everySchedule
	for rows.Next() {
		var r everySchedule
		if err := rows.Scan(&r.id, &r.schedule); err != nil {
			m.err = err
			return nil
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		m.err = err
	}
	return out
}
