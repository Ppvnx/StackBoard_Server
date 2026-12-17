package tasks

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"
)

// injectedMatchWindow: how long after an Auto Start injection an incoming prompt may still be
// claimed as that injection.
const injectedMatchWindow = 5 * 60

// promptCap caps stored prompt text (JS length).
const promptCap = 2000

// leadingTag matches the opening tag a harness-submitted block starts with.
var leadingTag = regexp.MustCompile(`^<([A-Za-z][\w-]*)[\s>]`)

// IsHarnessNotification: a prompt that opens with a `<tag …>` block and closes it — a
// `<task-notification>` (a background task finished), an `<agent-message …>` (a subagent's
// SendMessage), a `<cross-session-message …>` (another session's SendMessage) and whatever the
// harness wraps next — submitted by the harness, never typed by the user.
func IsHarnessNotification(text string) bool {
	m := leadingTag.FindStringSubmatch(text)
	return m != nil && strings.Contains(text, "</"+m[1]+">")
}

// RecordUserPrompt is recordUserPrompt: harness notifications are dropped entirely; everything else
// becomes the task's last_user_prompt (≤2000); an orchestrator kickoff (displayOnly) stops there; a
// prompt whose exact text matches an unconsumed injection within the window claims it (atomically,
// oldest first) and is not counted; the rest is a user_prompt row. True when it counted as the user's.
func (s *Service) RecordUserPrompt(ctx context.Context, taskID int64, promptText *string, displayOnly bool) (bool, error) {
	var stored *string
	if promptText != nil {
		text := jsTrim(*promptText)
		if IsHarnessNotification(text) && text != "" {
			return false, nil
		}
		if text != "" {
			v := sliceUTF16(text, promptCap)
			stored = &v
		}
	}
	if stored != nil {
		if _, err := s.exec(ctx, `UPDATE task SET last_user_prompt = ? WHERE id = ?`, *stored, taskID); err != nil {
			return false, err
		}
	}
	if displayOnly {
		return false, nil
	}
	if stored != nil {
		var id int64
		err := s.DB.QueryRowContext(ctx, `UPDATE injected_prompt
          SET consumed_at = unixepoch()
        WHERE id = (
          SELECT id FROM injected_prompt
           WHERE task_id = ?
             AND consumed_at IS NULL
             AND prompt_text = ?
             AND created_at >= unixepoch() - ?
           ORDER BY created_at, id
           LIMIT 1
        )
        RETURNING id`, taskID, *stored, injectedMatchWindow).Scan(&id)
		if err == nil {
			return false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	if _, err := s.exec(ctx, `INSERT INTO user_prompt (task_id, prompt_text) VALUES (?, ?)`, taskID, stored); err != nil {
		return false, err
	}
	s.invalidate()
	return true, nil
}

// RecordInjectedPrompt is recordInjectedPrompt: Auto Start injected a prompt (logged for stats, and
// for RecordUserPrompt to recognise when it echoes back).
func (s *Service) RecordInjectedPrompt(ctx context.Context, taskID int64, source string, promptText *string) error {
	var stored *string
	if promptText != nil {
		if text := jsTrim(*promptText); text != "" {
			v := sliceUTF16(text, promptCap)
			stored = &v
		}
	}
	_, err := s.exec(ctx, `INSERT INTO injected_prompt (task_id, source, prompt_text) VALUES (?, ?, ?)`, taskID, source, stored)
	s.invalidate()
	return err
}

// PromptsSince is the text of every prompt counted as the user's on taskID at or after since (unix
// s) — BBot Triage's sign that the user stepped in (triage.Service.Prompts).
func (s *Service) PromptsSince(ctx context.Context, taskID, since int64) []string {
	out := []string{}
	rows, err := s.DB.QueryContext(ctx, `SELECT prompt_text FROM user_prompt
         WHERE task_id = ? AND created_at >= ? AND prompt_text IS NOT NULL`, taskID, since)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var text string
		if rows.Scan(&text) == nil {
			out = append(out, text)
		}
	}
	return out
}

// ClearLastUserPrompt is clearLastUserPrompt (`/clear` wiped the conversation).
func (s *Service) ClearLastUserPrompt(ctx context.Context, taskID int64) error {
	_, err := s.exec(ctx, `UPDATE task SET last_user_prompt = NULL WHERE id = ?`, taskID)
	s.invalidate()
	return err
}

// ClearUserPromptsForTask is clearUserPromptsForTask: drops the task's prompt-log rows.
func (s *Service) ClearUserPromptsForTask(ctx context.Context, taskID int64) (int64, error) {
	n, err := s.exec(ctx, `DELETE FROM user_prompt WHERE task_id = ?`, taskID)
	s.invalidate()
	return n, err
}

// PruneUserPrompts is pruneUserPrompts (builtin:prompt-log-gc): rows older than keepDays (0 keeps
// only today's; the caller skips a negative value).
func (s *Service) PruneUserPrompts(ctx context.Context, keepDays float64) (int64, error) {
	if keepDays < 0 {
		keepDays = 0
	}
	cutoff := time.Now().Unix() - int64(keepDays*86400)
	return s.exec(ctx, `DELETE FROM user_prompt WHERE created_at < ?`, cutoff)
}

// PromptLogGC is builtin:prompt-log-gc's whole body: prune past settings.prompt_log.keep_days, then
// PRAGMA optimize. A negative keep_days disables it.
func (s *Service) PromptLogGC(ctx context.Context, log func(string)) error {
	keep := s.view().PromptLog.KeepDays
	if keep < 0 {
		log("Prompt log retention disabled (keep_days < 0).")
		return nil
	}
	n, err := s.PruneUserPrompts(ctx, keep)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `PRAGMA optimize`)
	log("Pruned " + itoa(n) + " prompt-log row(s).")
	return err
}

// UserPrompt is one row of the prompt log.
type UserPrompt struct {
	ID        int64   `json:"id"`
	CreatedAt int64   `json:"created_at"`
	TaskID    *int64  `json:"task_id"`
	JiraKey   *string `json:"jira_key"`
	Title     *string `json:"title"`
	Session   *string `json:"session"`
	Prompt    *string `json:"prompt"`
}

// ListUserPrompts is listUserPrompts: rows with text only, newest first, `limit` (1..1000) before
// `beforeID`; taskID scopes the page AND the total.
func (s *Service) ListUserPrompts(ctx context.Context, limit int, beforeID, taskID *int64) ([]UserPrompt, int64, error) {
	if limit < 1 {
		limit = 1
	}
	if limit > 1000 {
		limit = 1000
	}
	where, args := "", []any{}
	if taskID != nil {
		where += " AND p.task_id = ?"
		args = append(args, *taskID)
	}
	countArgs := append([]any{}, args...)
	if beforeID != nil {
		where += " AND p.id < ?"
		args = append(args, *beforeID)
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT p.id, p.created_at, p.task_id, t.jira_key, t.title,
                t.claude_session_id, p.prompt_text
           FROM user_prompt p
           LEFT JOIN task t ON t.id = p.task_id
          WHERE p.prompt_text IS NOT NULL`+where+`
          ORDER BY p.id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []UserPrompt{}
	for rows.Next() {
		var p UserPrompt
		if err := rows.Scan(&p.ID, &p.CreatedAt, &p.TaskID, &p.JiraKey, &p.Title, &p.Session, &p.Prompt); err != nil {
			return nil, 0, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	countWhere := ""
	if taskID != nil {
		countWhere = " AND p.task_id = ?"
	}
	var total int64
	err = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_prompt p WHERE p.prompt_text IS NOT NULL`+countWhere, countArgs...).Scan(&total)
	return out, total, err
}
