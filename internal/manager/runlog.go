package manager

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// The durable side of the pool: the manager_run row per spawn (lib/manager_run_log.ts), the Manager
// transcripts Claude leaves under the manager-cwd project dir (lib/manager_runs.ts), and the slice of
// the decision log (lib/manager_decisions.ts) that bridges a task to one of them. Every manager_run
// write is a log, never the pool: an error is swallowed.

// maxRunRows caps manager_run; a pruned row takes its transcript with it.
const maxRunRows = 500

// sessionRe: a Claude session id is a uuid — anything else could escape the project dir.
var sessionRe = regexp.MustCompile(`^[0-9a-fA-F-]{8,64}$`)

// Cwd is the pool's working directory, ~/.stackboard/manager-cwd: outside every git repo, so Claude keys
// the Managers' auto-memory to a namespace of their own.
func Cwd() string { return filepath.Join(paths.Dir(), "manager-cwd") }

func projectDir() string { return pty.PoolDirForCwd(Cwd()) }

func recordSpawn(db *sql.DB, launcher string) int64 {
	if db == nil {
		return 0
	}
	res, err := db.Exec(`INSERT INTO manager_run (launcher) VALUES (?)`, launcher)
	if err != nil {
		return 0
	}
	id, _ := res.LastInsertId()
	pruneRuns(db)
	return id
}

func pruneRuns(db *sql.DB) {
	rows, err := db.Query(`SELECT claude_session_id FROM manager_run
        WHERE id <= (SELECT MAX(id) FROM manager_run) - ?`, maxRunRows)
	if err != nil {
		return
	}
	var stale []sql.NullString
	for rows.Next() {
		var s sql.NullString
		if rows.Scan(&s) == nil {
			stale = append(stale, s)
		}
	}
	rows.Close()
	if len(stale) == 0 {
		return
	}
	for _, s := range stale {
		if s.Valid && s.String != "" {
			deleteTranscript(s.String)
		}
	}
	_, _ = db.Exec(`DELETE FROM manager_run WHERE id <= (SELECT MAX(id) FROM manager_run) - ?`, maxRunRows)
}

func logExec(db *sql.DB, id int64, q string, args ...any) {
	if db == nil || id == 0 {
		return
	}
	_, _ = db.Exec(q, append(args, id)...)
}

func markAssigned(db *sql.DB, id int64, taskID *int64, notificationID int64) {
	logExec(db, id, `UPDATE manager_run SET task_id = ?, notification_id = ? WHERE id = ?`, taskID, notificationID)
}

func markSession(db *sql.DB, id int64, sessionID string) {
	logExec(db, id, `UPDATE manager_run SET claude_session_id = ? WHERE id = ?`, sessionID)
}

func closeRun(db *sql.DB, id int64, status string) {
	logExec(db, id, `UPDATE manager_run SET status = ?, ended_at = unixepoch() WHERE id = ?`, status)
}

// RunRecord is one manager_run row on the wire (managerRunRecordSchema): seconds → ms.
type RunRecord struct {
	ID             int64   `json:"id"`
	SessionID      *string `json:"session_id"`
	Launcher       *string `json:"launcher"`
	StartedAt      int64   `json:"started_at"`
	EndedAt        *int64  `json:"ended_at"`
	Status         string  `json:"status"`
	TaskID         *int64  `json:"task_id"`
	NotificationID *int64  `json:"notification_id"`
}

// History is listManagerRunHistory: newest first, limit clamped to 1..500.
func History(db *sql.DB, limit int) ([]RunRecord, error) {
	rows, err := db.Query(`SELECT id, claude_session_id, launcher, started_at, ended_at, status, task_id, notification_id
        FROM manager_run ORDER BY id DESC LIMIT ?`, max(1, min(500, limit)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RunRecord{}
	for rows.Next() {
		var r RunRecord
		if err := rows.Scan(&r.ID, &r.SessionID, &r.Launcher, &r.StartedAt, &r.EndedAt, &r.Status, &r.TaskID, &r.NotificationID); err != nil {
			return nil, err
		}
		r.StartedAt = api.Ms(r.StartedAt)
		r.EndedAt = api.MsOrNull(r.EndedAt)
		out = append(out, r)
	}
	return out, rows.Err()
}

// RunSummary is the newest Manager run of one still-active task (managerRunSummarySchema).
type RunSummary struct {
	TaskID    int64  `json:"task_id"`
	SessionID string `json:"session_id"`
	CreatedAt int64  `json:"created_at"`
}

// LatestPerActiveTask is latestManagerRunPerActiveTask: one row per non-Done task a Manager logged a
// decision on with its session captured, newest task first. The bare manager_session_id comes from the
// MAX(created_at) row — SQLite's documented single-MIN/MAX rule.
func LatestPerActiveTask(db *sql.DB) ([]RunSummary, error) {
	rows, err := db.Query(`SELECT d.task_id, d.manager_session_id, MAX(d.created_at) AS createdAt
         FROM manager_decision d
         JOIN task t ON t.id = d.task_id
        WHERE d.manager_session_id IS NOT NULL
          AND t.column_id != 'done'
        GROUP BY d.task_id
        ORDER BY createdAt DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RunSummary{}
	for rows.Next() {
		var r RunSummary
		if err := rows.Scan(&r.TaskID, &r.SessionID, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.CreatedAt = api.Ms(r.CreatedAt)
		out = append(out, r)
	}
	return out, rows.Err()
}

// listDecisions is listManagerDecisions: newest first.
func listDecisions(db *sql.DB, taskID int64, limit int) ([]bus.Decision, error) {
	rows, err := db.Query(`SELECT id, task_id, notification_id, summary, manager_session_id, created_at
        FROM manager_decision WHERE task_id = ? ORDER BY id DESC LIMIT ?`, taskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []bus.Decision{}
	for rows.Next() {
		var d bus.Decision
		if err := rows.Scan(&d.ID, &d.TaskID, &d.NotificationID, &d.Summary, &d.ManagerSessionID, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListDecisions is listManagerDecisions (newest first) for the Manager's kickoff context.
func ListDecisions(db *sql.DB, taskID int64, limit int) ([]bus.Decision, error) {
	return listDecisions(db, taskID, limit)
}

// ClearDecisions is clearManagerDecisions: the user ran /clear, so the task's whole log is stale.
func ClearDecisions(db *sql.DB, b *bus.Bus, taskID int64) error {
	if _, err := db.Exec(`DELETE FROM manager_decision WHERE task_id = ?`, taskID); err != nil {
		return err
	}
	b.Emit(bus.ManagerDecisionsCleared, bus.TaskRef{TaskID: taskID})
	return nil
}

// voidDecisionsForSessions drops only the decisions the given Manager runs logged, then tells each
// affected task's page what survived (decisions_changed) or that nothing did (decisions_cleared).
func voidDecisionsForSessions(db *sql.DB, b *bus.Bus, sessionIDs []string) {
	if len(sessionIDs) == 0 || db == nil {
		return
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(sessionIDs)), ",")
	args := make([]any, len(sessionIDs))
	for i, s := range sessionIDs {
		args[i] = s
	}
	rows, err := db.Query(`SELECT DISTINCT task_id FROM manager_decision WHERE manager_session_id IN (`+marks+`)`, args...)
	if err != nil {
		return
	}
	var affected []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			affected = append(affected, id)
		}
	}
	rows.Close()
	if len(affected) == 0 {
		return
	}
	if _, err := db.Exec(`DELETE FROM manager_decision WHERE manager_session_id IN (`+marks+`)`, args...); err != nil {
		return
	}
	for _, taskID := range affected {
		survivors, _ := listDecisions(db, taskID, 20)
		if len(survivors) == 0 {
			b.Emit(bus.ManagerDecisionsCleared, bus.TaskRef{TaskID: taskID})
		} else {
			b.Emit(bus.ManagerDecisionsChanged, bus.ManagerDecisionsChangedPayload{TaskID: taskID, Decisions: survivors})
		}
	}
}

// ── transcripts ──────────────────────────────────────────────────────────────

func deleteTranscript(sessionID string) {
	if !sessionRe.MatchString(sessionID) {
		return
	}
	_ = os.Remove(filepath.Join(projectDir(), sessionID+".jsonl"))
}

// Message is one transcript line on the wire: {role, kind:"text", text, ts} or
// {role:"assistant", kind:"tool", tool, detail, ts}.
type Message any

type textMessage struct {
	Role string `json:"role"`
	Kind string `json:"kind"`
	Text string `json:"text"`
	TS   int64  `json:"ts"`
}

type toolMessage struct {
	Role   string `json:"role"`
	Kind   string `json:"kind"`
	Tool   string `json:"tool"`
	Detail string `json:"detail"`
	TS     int64  `json:"ts"`
}

// Run is one parsed Manager transcript (managerRunSchema).
type Run struct {
	SessionID string    `json:"session_id"`
	StartedAt int64     `json:"started_at"`
	EndedAt   int64     `json:"ended_at"`
	Messages  []Message `json:"messages"`
}

// ReadRun is readManagerRun: nil for a malformed id or a transcript that is not on disk.
func ReadRun(sessionID string) *Run {
	if !sessionRe.MatchString(sessionID) {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(projectDir(), sessionID+".jsonl"))
	if err != nil {
		return nil
	}
	run := &Run{SessionID: sessionID, Messages: []Message{}}
	for _, line := range strings.Split(string(b), "\n") {
		if api.JSTrim(line) == "" {
			continue
		}
		var o struct {
			Type      string          `json:"type"`
			IsMeta    json.RawMessage `json:"isMeta"`
			Timestamp json.RawMessage `json:"timestamp"`
			Message   *struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(line), &o) != nil {
			continue
		}
		ts := tsMs(o.Timestamp)
		if ts != 0 {
			if run.StartedAt == 0 {
				run.StartedAt = ts
			}
			run.EndedAt = ts
		}
		var content json.RawMessage
		if o.Message != nil {
			content = o.Message.Content
		}
		switch o.Type {
		case "user": // array content is a tool_result: the assistant's tool_use already named it
			var c string
			if truthy(o.IsMeta) || json.Unmarshal(content, &c) != nil || api.JSTrim(c) == "" {
				continue
			}
			run.Messages = append(run.Messages, textMessage{"user", "text", c, ts})
		case "assistant":
			var items []json.RawMessage
			if json.Unmarshal(content, &items) != nil {
				continue
			}
			for _, raw := range items {
				var it struct {
					Type  string          `json:"type"`
					Text  *string         `json:"text"`
					Name  json.RawMessage `json:"name"`
					Input json.RawMessage `json:"input"`
				}
				if json.Unmarshal(raw, &it) != nil {
					continue
				}
				switch {
				case it.Type == "text" && it.Text != nil && api.JSTrim(*it.Text) != "":
					run.Messages = append(run.Messages, textMessage{"assistant", "text", *it.Text, ts})
				case it.Type == "tool_use":
					run.Messages = append(run.Messages, toolMessage{"assistant", "tool", toolName(it.Name), toolDetail(it.Input), ts})
				}
			}
		}
	}
	return run
}

// tsMs is Date.parse of a string timestamp, 0 for anything else.
func tsMs(raw json.RawMessage) int64 {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return 0
	}
	if ms := api.IsoMs(s); ms != nil {
		return *ms
	}
	return 0
}

// truthy is JS truthiness of a JSON value (absent = undefined = false).
func truthy(raw json.RawMessage) bool {
	switch s := strings.TrimSpace(string(raw)); s {
	case "", "null", "false", "0", `""`, "-0":
		return false
	}
	return true
}

// toolName is String(it.name ?? "tool").
func toolName(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil || v == nil {
		return "tool"
	}
	if s, ok := v.(string); ok {
		return s
	}
	return string(raw) // ponytail: a non-string name prints as its JSON, not JS String() (Claude sends strings)
}

// toolDetail is the one line of a tool_use input worth showing.
func toolDetail(raw json.RawMessage) string {
	var o map[string]any
	if json.Unmarshal(raw, &o) != nil {
		return ""
	}
	if s, ok := o["command"].(string); ok {
		return firstLine(s, 120)
	}
	if s, ok := o["description"].(string); ok {
		return firstLine(s, 120)
	}
	for _, k := range []string{"file_path", "path", "pattern"} {
		if s, ok := o[k].(string); ok {
			return s
		}
	}
	return ""
}

// firstLine is the first non-blank line, trimmed, clipped to max UTF-16 units with an ellipsis.
func firstLine(s string, max int) string {
	line := s
	for _, l := range strings.Split(s, "\n") {
		if api.JSTrim(l) != "" {
			line = l
			break
		}
	}
	t := api.JSTrim(line)
	if daemon.Len16(t) > max {
		return daemon.Head16(t, max-1) + "…"
	}
	return t
}
