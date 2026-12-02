package tasks

import (
	"context"
	"net/http"
	"strconv"
	"sync/atomic"
)

// The tool_call log (Toolbox → Commands): PreToolUse inserts (agent-driver calls RecordToolCall), the
// list reads. Kept at 30 days and 50k rows, pruned every 200 inserts and on every read — a GET that
// deletes, as in TS.

const (
	toolCallRetention = 30 * 24 * 60 * 60
	toolCallMaxRows   = 50_000
	toolCallPruneGap  = 200
)

var toolCallWrites atomic.Int64

func (s *Service) pruneToolCalls(ctx context.Context) error {
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM tool_call WHERE created_at < unixepoch() - ?`, toolCallRetention); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, `DELETE FROM tool_call WHERE id <= (SELECT MAX(id) FROM tool_call) - ?`, toolCallMaxRows)
	return err
}

// ToolCall is one tool_call row (toolCallSchema once created_at is ms).
type ToolCall struct {
	ID        int64   `json:"id"`
	CreatedAt int64   `json:"created_at"`
	TaskID    *int64  `json:"task_id"`
	RunID     *int64  `json:"run_id"`
	Session   *string `json:"session"`
	Cwd       *string `json:"cwd"`
	Tool      string  `json:"tool"`
	Command   *string `json:"command"`
}

// RecordToolCall is recordToolCall: best-effort, never fails the hook.
func (s *Service) RecordToolCall(ctx context.Context, c ToolCall) {
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO tool_call (task_id, run_id, session, cwd, tool, command) VALUES (?, ?, ?, ?, ?, ?)`,
		c.TaskID, c.RunID, c.Session, c.Cwd, c.Tool, c.Command); err != nil {
		return
	}
	if toolCallWrites.Add(1)%toolCallPruneGap == 0 {
		_ = s.pruneToolCalls(ctx)
	}
}

func (s *Service) toolCallsRoute(r *http.Request) (any, error) {
	ctx := r.Context()
	limit, cursor, _, err := pageQuery(r, 100, 500, "")
	if err != nil {
		return nil, err
	}
	_ = s.pruneToolCalls(ctx)
	where, args := "", []any{}
	if cursor != nil {
		where, args = "WHERE id < ?", []any{*cursor}
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id, created_at, task_id, run_id, session, cwd, tool, command
         FROM tool_call `+where+` ORDER BY id DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	calls := []ToolCall{}
	for rows.Next() {
		var c ToolCall
		if err := rows.Scan(&c.ID, &c.CreatedAt, &c.TaskID, &c.RunID, &c.Session, &c.Cwd, &c.Tool, &c.Command); err != nil {
			return nil, err
		}
		calls = append(calls, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var total int64
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM tool_call`).Scan(&total); err != nil {
		return nil, err
	}
	var next *string
	if len(calls) > limit {
		calls = calls[:limit]
		c := strconv.FormatInt(calls[limit-1].ID, 10)
		next = &c
	}
	for i := range calls {
		calls[i].CreatedAt *= 1000
	}
	return struct {
		Items      []ToolCall `json:"items"`
		NextCursor *string    `json:"next_cursor"`
		Total      int64      `json:"total"`
	}{calls, next, total}, nil
}
