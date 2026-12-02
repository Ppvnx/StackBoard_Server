package tasks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var localKey = regexp.MustCompile(`(?i)^SB-`)

// absorbable: task id is nothing but the Jira mirror's own shell — no orchestrator blob, no run, no
// owned and no tracked PR — so adoption may delete it to take its key.
func (s *Service) absorbable(ctx context.Context, id int64, orchestrator *string) (bool, error) {
	if orchestrator != nil && *orchestrator != "" {
		return false, nil
	}
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_run WHERE task_id = ?1)
            + EXISTS(SELECT 1 FROM task_pr WHERE task_id = ?1)
            + EXISTS(SELECT 1 FROM task_tracking_pr WHERE task_id = ?1)`, id).Scan(&n)
	return n == 0, err
}

// AdoptJiraKey is adoptJiraKey: re-key a local SB-* task to an existing Jira issue. The issue is
// fetched first (it must exist; its key casing wins); a card the mirror already filed for that key is
// ABSORBED only when it is a bare shell, else refused. Worktrees and branches move BEFORE any row is
// touched (a refused `git worktree move` leaves both rows intact); the shell is deleted after the
// moves and before the key update (jira_key is UNIQUE). Every error is the caller's to fix.
func (s *Service) AdoptJiraKey(ctx context.Context, taskID int64, rawKey string) error {
	t, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if t == nil {
		return fmt.Errorf("task %d not found", taskID)
	}
	if !strings.HasPrefix(t.JiraKey, "SB-") {
		return fmt.Errorf("task is already tracked in Jira (%s)", t.JiraKey)
	}
	want := jsTrim(rawKey)
	if want == "" {
		return errors.New("jira key required")
	}
	if localKey.MatchString(want) {
		return errors.New("cannot attach to a local SB- key")
	}
	if s.Hooks.FetchJiraIssue == nil {
		return errors.New("jira not configured")
	}
	issue, err := s.Hooks.FetchJiraIssue(ctx, want)
	if err != nil {
		return err
	}
	var dupID int64
	var dupOrch *string
	switch err := s.DB.QueryRowContext(ctx, `SELECT id, orchestrator FROM task WHERE jira_key = ? AND id != ?`, issue.Key, taskID).Scan(&dupID, &dupOrch); {
	case errors.Is(err, sql.ErrNoRows):
		dupID = 0
	case err != nil:
		return err
	default:
		ok, err := s.absorbable(ctx, dupID, dupOrch)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s is already on the board with work of its own (task #%d)", issue.Key, dupID)
		}
	}
	if s.Worktrees != nil {
		if err := s.Worktrees.RealignToKey(ctx, taskID, issue.Key); err != nil {
			return err
		}
	}
	if dupID != 0 {
		if _, err := s.Delete(ctx, dupID); err != nil {
			return err
		}
	}
	var issueType *string
	if issue.IssueType != "" {
		issueType = &issue.IssueType
	}
	_, err = s.exec(ctx, `UPDATE task SET jira_key = ?, title = ?, description = ?,
        jira_assignee_account_id = ?, jira_assignee_name = ?, jira_assignee_email = ?,
        jira_issue_type = ?, jira_parent_key = ?, updated_at = unixepoch()
       WHERE id = ?`, issue.Key, issue.Summary, issue.Description, issue.AssigneeAccountID, issue.AssigneeName,
		issue.AssigneeEmail, issueType, issue.ParentKey, taskID)
	s.invalidate()
	return err
}
