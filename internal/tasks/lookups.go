package tasks

import (
	"context"
	"database/sql"
	"errors"
)

// The cross-cutting reads other subsystems take off the task tables (github-outbound's poller and
// PRs page, the Slack and Jira mirrors).

// ListLinkable is listLinkableTasks: the board minus the backlog (and minus done/obsolete unless
// includeDone). Folders are cosmetic, so a task parked in one stays linkable.
func (s *Service) ListLinkable(ctx context.Context, includeDone bool) ([]*Task, error) {
	all, err := s.List(ctx)
	out := all[:0]
	for _, t := range all {
		if t.ColumnID != "backlog" && (includeDone || !terminal(t.ColumnID)) {
			out = append(out, t)
		}
	}
	return out, err
}

// ListByParentKey is listTasksByParentKey: the board tasks filed under an epic's key.
func (s *Service) ListByParentKey(ctx context.Context, parentKey string) ([]*Task, error) {
	if parentKey == "" {
		return []*Task{}, nil
	}
	return s.queryTasks(ctx, `WHERE t.archived = 0 AND t.jira_parent_key = ? ORDER BY t.id ASC`, parentKey)
}

// ListByParentKeyWithArchived is ListByParentKey plus the archived children: the Jira sweep archives an
// alert once its issue is done, and an epic's IRE summary is mostly those.
func (s *Service) ListByParentKeyWithArchived(ctx context.Context, parentKey string) ([]*Task, error) {
	if parentKey == "" {
		return []*Task{}, nil
	}
	return s.queryTasks(ctx, `WHERE t.jira_parent_key = ? ORDER BY t.id ASC`, parentKey)
}

func (s *Service) keyed(ctx context.Context, query string, args ...any) (map[string]int64, error) {
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]int64{}
	for rows.Next() {
		var k string
		var id int64
		if err := rows.Scan(&id, &k); err != nil {
			return nil, err
		}
		m[k] = id
	}
	return m, rows.Err()
}

// TaskIDsByJiraKey is taskIdsByJiraKey: jira_key → id across ALL tasks; a non-archived row wins.
func (s *Service) TaskIDsByJiraKey(ctx context.Context) (map[string]int64, error) {
	return s.keyed(ctx, `SELECT id, jira_key FROM task WHERE jira_key != '' ORDER BY archived DESC, id ASC`)
}

// TrackingTaskIDsByURL is trackingTaskIdsByUrl: PR url → the newest non-archived task tracking it.
func (s *Service) TrackingTaskIDsByURL(ctx context.Context) (map[string]int64, error) {
	// ascending, so the last write — the newest task — wins
	return s.keyed(ctx, `SELECT tp.task_id, tp.url FROM task_tracking_pr tp JOIN task t ON t.id = tp.task_id
        WHERE t.archived = 0 ORDER BY tp.task_id ASC`)
}

// WorkflowRunRow is lib/tasks.ts AllRunRow.
type WorkflowRunRow struct {
	URL        string
	TaskID     int64
	TaskTitle  string
	JiraKey    string
	TaskColumn string
	CreatedAt  int64
}

// ListAllWorkflowRuns is listAllWorkflowRuns: newest first.
func (s *Service) ListAllWorkflowRuns(ctx context.Context) ([]WorkflowRunRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT r.url, r.task_id, t.title, t.jira_key, t.column_id, r.created_at
         FROM task_workflow_run r JOIN task t ON t.id = r.task_id
        ORDER BY r.created_at DESC, r.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkflowRunRow{}
	for rows.Next() {
		var r WorkflowRunRow
		if err := rows.Scan(&r.URL, &r.TaskID, &r.TaskTitle, &r.JiraKey, &r.TaskColumn, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// TaskWorkflowRuns is listTaskWorkflowRuns: oldest first.
func (s *Service) TaskWorkflowRuns(ctx context.Context, taskID int64) ([]TaskPR, error) {
	return s.urlRows(ctx, `SELECT id, url, created_at FROM task_workflow_run WHERE task_id = ? ORDER BY created_at ASC, id ASC`, taskID)
}

// PRDetail is lib/tasks.ts TaskPrDetail: an owned PR with what its snapshot says was shipped.
type PRDetail struct {
	URL    string
	Number *int64
	Title  *string
	State  *string
	Merged bool
}

// TaskPRDetails is listTaskPrDetails.
func (s *Service) TaskPRDetails(ctx context.Context, taskID int64) ([]PRDetail, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT tp.url, ps.pr_number, ps.title, ps.state, ps.merged_at
         FROM task_pr tp LEFT JOIN pr_snapshot ps ON ps.url = tp.url
        WHERE tp.task_id = ? ORDER BY tp.created_at ASC, tp.id ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PRDetail{}
	for rows.Next() {
		var d PRDetail
		var merged *string
		if err := rows.Scan(&d.URL, &d.Number, &d.Title, &d.State, &merged); err != nil {
			return nil, err
		}
		d.Merged = (merged != nil && *merged != "") || (d.State != nil && *d.State == "MERGED")
		out = append(out, d)
	}
	return out, rows.Err()
}

// OpenPRCountByTask is openPrCountByTask: task → owned PRs still open (no snapshot counts as open).
func (s *Service) OpenPRCountByTask(ctx context.Context) (map[int64]int64, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT tp.task_id, COUNT(*) FROM task_pr tp
         LEFT JOIN pr_snapshot ps ON ps.url = tp.url
        WHERE ps.merged_at IS NULL AND (ps.state IS NULL OR ps.state NOT IN ('MERGED', 'CLOSED'))
        GROUP BY tp.task_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[int64]int64{}
	for rows.Next() {
		var id, n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		m[id] = n
	}
	return m, rows.Err()
}

// AskReview is the "Ask for review" state of a PR (pr_ask_review, keyed by url).
type AskReview struct {
	SlackURL, Channel, TS, ChannelID *string
	At                               *int64
}

// GetAskReview is getAskReview; nil when never asked.
func (s *Service) GetAskReview(ctx context.Context, url string) (*AskReview, error) {
	var a AskReview
	err := s.DB.QueryRowContext(ctx, `SELECT slack_url, channel, asked_at, ts, channel_id FROM pr_ask_review WHERE url = ?`, url).
		Scan(&a.SlackURL, &a.Channel, &a.At, &a.TS, &a.ChannelID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &a, err
}

// RecordAskReview is recordAskReview: upsert by url, asked_at = now.
func (s *Service) RecordAskReview(ctx context.Context, url string, a AskReview) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO pr_ask_review (url, slack_url, channel, ts, channel_id, asked_at)
       VALUES (?, ?, ?, ?, ?, unixepoch())
       ON CONFLICT(url) DO UPDATE SET slack_url = excluded.slack_url, channel = excluded.channel,
         ts = excluded.ts, channel_id = excluded.channel_id, asked_at = unixepoch()`,
		url, a.SlackURL, a.Channel, a.TS, a.ChannelID)
	return err
}
