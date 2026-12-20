// Package bgtasks is the background work a task's Claude Code session has in flight, and the log
// each piece writes (lib/background_tasks.ts). Claude Code has NO background-task hook: a task
// STARTS on PostToolUse Bash (run_in_background + backgroundTaskId) and FINISHES by its absence from
// the next Stop's background_tasks list — a Stop WITHOUT the field is no news, not an empty list.
package bgtasks

import (
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
)

// Task is one background_task row (created_at / updated_at in stored seconds).
type Task struct {
	ID          int64
	TaskID      int64
	BgID        string
	Type        *string // shell | subagent | monitor | workflow | …; nil before a Stop
	Status      string
	Command     *string
	Description *string
	OutputPath  *string
	Pid         *int64 // set for a harness whose Stop carries no list (Codex, Cursor): SettleDeadPids ends it
	CreatedAt   int64
	UpdatedAt   int64
}

var finishedStatus = map[string]bool{"completed": true, "killed": true, "failed": true}

// IsFinished: an unknown status reads as still running (forward-compatible).
func IsFinished(status string) bool { return finishedStatus[status] }

// Store reads and writes background_task.
type Store struct {
	DB  *sql.DB
	Bus *bus.Bus
}

func (s *Store) emit(taskID int64) {
	b := s.Bus
	if b == nil {
		b = bus.Default
	}
	b.Emit(bus.TaskBackgroundTasksChanged, bus.TaskRef{TaskID: taskID})
}

var bgIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
var nonAlnum = regexp.MustCompile(`[^a-zA-Z0-9]`)

// ResolveOutputPath finds Claude Code's <tmp>/claude-<uid>/<slug(cwd)>/<session>/tasks/<bg_id>.output.
// The SESSION segment is scanned, never derived: a resumed or /cleared session adopts an older id's
// directory. "" when nothing matches (a subagent writes no log).
func ResolveOutputPath(cwd, bgID string) string {
	if cwd == "" || !bgIDRe.MatchString(bgID) {
		return ""
	}
	tmp, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		return ""
	}
	project := filepath.Join(tmp, fmt.Sprintf("claude-%d", os.Getuid()), nonAlnum.ReplaceAllString(cwd, "-"))
	ents, err := os.ReadDir(project)
	if err != nil {
		return ""
	}
	for _, e := range ents {
		f := filepath.Join(project, e.Name(), "tasks", bgID+".output")
		if _, err := os.Stat(f); err == nil {
			return f
		}
	}
	return ""
}

// Tail is the end of a file, read by SEEKING (a build log runs to tens of MB).
type Tail struct {
	Content   string
	Truncated bool
	Size      int64
}

// ReadTail reads the last max bytes of path; nil when unreadable.
func ReadTail(path string, max int64) *Tail {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	want := min(fi.Size(), max)
	buf := make([]byte, want)
	n, err := f.ReadAt(buf, fi.Size()-want)
	if err != nil && err != io.EOF {
		return nil
	}
	return &Tail{Content: strings.ToValidUTF8(string(buf[:n]), "�"), Truncated: fi.Size() > max, Size: fi.Size()}
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// upsert stamps created_at once and keeps output_path once KNOWN (a null at PostToolUse is fillable
// by the next Stop; a resolved path survives a swept temp dir).
func (s *Store) upsert(taskID int64, bgID string, typ, status, command, description, outputPath string, pid int) error {
	if status == "" {
		status = "running"
	}
	var pidArg any
	if pid > 0 {
		pidArg = pid
	}
	_, err := s.DB.Exec(`INSERT INTO background_task (task_id, bg_id, type, status, command, description, output_path, pid)
       VALUES (?, ?, ?, ?, ?, ?, ?, ?)
       ON CONFLICT(task_id, bg_id) DO UPDATE SET
         type        = COALESCE(excluded.type, background_task.type),
         status      = excluded.status,
         command     = COALESCE(excluded.command, background_task.command),
         description = COALESCE(excluded.description, background_task.description),
         output_path = COALESCE(background_task.output_path, excluded.output_path),
         pid         = COALESCE(excluded.pid, background_task.pid),
         updated_at  = unixepoch()`,
		taskID, bgID, nullable(typ), status, nullable(command), nullable(description), nullable(outputPath), pidArg)
	return err
}

// RecordStart is PostToolUse:Bash — a run_in_background command just started (pid: Cursor's, 0 when
// unknown). Never fails the hook.
func (s *Store) RecordStart(taskID int64, bgID, command, description, cwd string, pid int) {
	out := ""
	if cwd != "" {
		out = ResolveOutputPath(cwd, bgID)
	}
	if s.upsert(taskID, bgID, "shell", "running", command, description, out, pid) == nil {
		s.emit(taskID)
	}
}

// Live is one entry of a Stop hook's background_tasks list.
type Live struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Status      string `json:"status"`
	Command     string `json:"command"`
	Description string `json:"description"`
	Pid         int    `json:"pid"` // Codex's and Cursor's; 0 otherwise
}

// Reconcile is Stop: upsert everything in the live list, mark every other non-terminal row
// completed (absence is the completion signal — so an empty list, and a session's end, settle all).
// Emits only when what the routes serve changed: every task frame makes clients refetch the task list.
func (s *Store) Reconcile(taskID int64, live []Live, cwd string) {
	served := func() string {
		rows, err := s.DB.Query(`SELECT bg_id, type, status, command, description, output_path IS NOT NULL
         FROM background_task WHERE task_id = ? ORDER BY id`, taskID)
		if err != nil {
			return ""
		}
		defer rows.Close()
		var b strings.Builder
		for rows.Next() {
			var id, st string
			var typ, cmd, desc sql.NullString
			var has bool
			_ = rows.Scan(&id, &typ, &st, &cmd, &desc, &has)
			fmt.Fprintf(&b, "%q|%v|%q|%v|%v|%v\n", id, typ, st, cmd, desc, has)
		}
		return b.String()
	}
	before := ""
	if len(live) > 0 {
		before = served()
	}
	var seen []any
	for _, t := range live {
		if t.ID == "" {
			continue
		}
		seen = append(seen, t.ID)
		out := ""
		if cwd != "" {
			out = ResolveOutputPath(cwd, t.ID)
		}
		if s.upsert(taskID, t.ID, t.Type, t.Status, t.Command, t.Description, out, t.Pid) != nil {
			return
		}
	}
	q := `UPDATE background_task SET status = 'completed', updated_at = unixepoch()
         WHERE task_id = ? AND status NOT IN ('completed', 'killed', 'failed')`
	args := []any{taskID}
	if len(seen) > 0 {
		q += ` AND bg_id NOT IN (?` + strings.Repeat(",?", len(seen)-1) + `)`
		args = append(args, seen...)
	}
	res, err := s.DB.Exec(q, args...)
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n > 0 || (len(seen) > 0 && served() != before) {
		s.emit(taskID)
	}
}

var (
	taskIDTag = regexp.MustCompile(`<task-id>([^<]+)</task-id>`)
	statusTag = regexp.MustCompile(`<status>([^<]+)</status>`)
)

// SettleFromPrompt is UserPromptSubmit: Claude Code hands a finished background task back as a
// <task-notification> prompt mid-turn, and the Stop that would reconcile it may never come (a turn
// ending on a usage limit fires StopFailure, with no list). An unknown status leaves the row alone.
func (s *Store) SettleFromPrompt(taskID int64, prompt string) {
	if !strings.Contains(prompt, "<task-notification>") {
		return
	}
	var changed int64
	for _, block := range strings.Split(prompt, "<task-notification>")[1:] {
		id, st := taskIDTag.FindStringSubmatch(block), statusTag.FindStringSubmatch(block)
		if id == nil || st == nil {
			continue
		}
		bgID, status := strings.TrimSpace(id[1]), strings.TrimSpace(st[1])
		if bgID == "" || !finishedStatus[status] {
			continue
		}
		res, err := s.DB.Exec(`UPDATE background_task SET status = ?, updated_at = unixepoch()
         WHERE task_id = ? AND bg_id = ? AND status NOT IN ('completed', 'killed', 'failed')`, status, taskID, bgID)
		if err == nil {
			n, _ := res.RowsAffected()
			changed += n
		}
	}
	if changed > 0 {
		s.emit(taskID)
	}
}

// Outcome of a Terminate.
const (
	Signalled       = "signalled"
	AlreadyFinished = "already_finished"
	Unsupported     = "unsupported"
)

// Terminate signals the process GROUP holding the task's log open (StackBoard never learns a pid —
// the log file is the handle) and says what actually happened. nil when there is no such row.
func (s *Store) Terminate(taskID int64, bgID string) (string, *Task, error) {
	row, err := s.Get(taskID, bgID)
	if err != nil || row == nil {
		return "", nil, err
	}
	if IsFinished(row.Status) {
		return AlreadyFinished, row, nil
	}
	if row.OutputPath == nil {
		return Unsupported, row, nil
	}
	signalled := platform.TerminateBackgroundTask(runtime.GOOS, *row.OutputPath)
	if len(signalled) == 0 && runtime.GOOS == "windows" {
		return Unsupported, row, nil
	}
	status := "completed"
	outcome := AlreadyFinished
	if len(signalled) > 0 {
		status, outcome = "killed", Signalled
	}
	if _, err := s.DB.Exec(`UPDATE background_task SET status = ?, updated_at = unixepoch() WHERE id = ?`, status, row.ID); err != nil {
		return "", nil, err
	}
	s.emit(taskID)
	row.Status = status
	return outcome, row, nil
}

const cols = `id, task_id, bg_id, type, status, command, description, output_path, pid, created_at, updated_at`

func scan(rows *sql.Rows) ([]Task, error) {
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.TaskID, &t.BgID, &t.Type, &t.Status, &t.Command, &t.Description, &t.OutputPath,
			&t.Pid, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, present(t))
	}
	return out, rows.Err()
}

// present re-words ONE stored string on the way out: a monitor listed `running` (a watch that
// executes nothing) is served as `watching`, so `running` keeps meaning work is happening.
func present(t Task) Task {
	if t.Type != nil && *t.Type == "monitor" && t.Status == "running" {
		t.Status = "watching"
	}
	return t
}

// List is a task's background tasks, newest first.
func (s *Store) List(taskID int64) ([]Task, error) {
	rows, err := s.DB.Query(`SELECT `+cols+` FROM background_task WHERE task_id = ? ORDER BY id DESC`, taskID)
	if err != nil {
		return nil, err
	}
	return scan(rows)
}

// Get is one row (presented); nil when absent.
func (s *Store) Get(taskID int64, bgID string) (*Task, error) {
	rows, err := s.DB.Query(`SELECT `+cols+` FROM background_task WHERE task_id = ? AND bg_id = ?`, taskID, bgID)
	if err != nil {
		return nil, err
	}
	ts, err := scan(rows)
	if err != nil || len(ts) == 0 {
		return nil, err
	}
	return &ts[0], nil
}

// SettleDeadPids completes every live row whose process is gone — the only end a Codex background
// terminal has (Codex fires no hook and starts no turn when one exits) and a backstop for Cursor's.
// It returns the tasks it changed.
// ponytail: a recycled pid reads as alive; record the process start time beside it if that bites.
func (s *Store) SettleDeadPids(alive func(int) bool) []int64 {
	rows, err := s.DB.Query(`SELECT id, task_id, pid FROM background_task
         WHERE pid IS NOT NULL AND status NOT IN ('completed', 'killed', 'failed')`)
	if err != nil {
		return nil
	}
	type row struct{ id, task, pid int64 }
	var dead []row
	for rows.Next() {
		var r row
		if rows.Scan(&r.id, &r.task, &r.pid) == nil && !alive(int(r.pid)) {
			dead = append(dead, r)
		}
	}
	rows.Close()
	var changed []int64
	for _, r := range dead {
		if _, err := s.DB.Exec(`UPDATE background_task SET status = 'completed', updated_at = unixepoch() WHERE id = ?`, r.id); err == nil &&
			!slices.Contains(changed, r.task) {
			changed = append(changed, r.task)
			s.emit(r.task)
		}
	}
	return changed
}

// Running is a task's live rows (a monitor included), oldest first.
func (s *Store) Running(taskID int64) ([]Task, error) {
	rows, err := s.DB.Query(`SELECT `+cols+` FROM background_task
         WHERE task_id = ? AND status NOT IN ('completed', 'killed', 'failed') ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	return scan(rows)
}
