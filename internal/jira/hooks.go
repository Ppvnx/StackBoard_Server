package jira

import (
	"context"
	"database/sql"
	"log"

	"github.com/Ppvnx/StackBoard_Server/internal/adf"
	"github.com/Ppvnx/StackBoard_Server/internal/blocked"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// taskKey is a task's Jira key when it is a REAL issue ("" for none, a local SB- key, or no task).
func (s *Service) taskKey(ctx context.Context, taskID int64) string {
	var key sql.NullString
	if err := s.DB.QueryRowContext(ctx, `SELECT jira_key FROM task WHERE id = ?`, taskID).Scan(&key); err != nil {
		return ""
	}
	if !key.Valid || isLocalKey(key.String) {
		return ""
	}
	return key.String
}

// OnColumnChange is lib/jira.ts onColumnChange: mirror a board move onto the task's issue.
//
//   - The issue transitions to the column's mapped status (skipped when it is already there).
//   - ONE comment, only for `blocked` with a reason AND a template: the WHY is the one part of that
//     lane a Jira reader cannot infer from the status.
//   - Any move off Backlog puts the issue in the active sprint and the card wears "In Sprint" from
//     then on (only the sync takes the flag off).
//   - Reaching Done QUEUES the ticket's text update (jira.update_on_done) behind the review buffer —
//     nothing here reaches Jira's text unapproved.
//
// Every Jira failure is logged and swallowed: the board move already happened.
func (s *Service) OnColumnChange(taskID int64, column, reason string) {
	ctx := context.Background()
	v := s.view()
	if !s.configured(v.creds()) {
		return
	}
	key := s.taskKey(ctx, taskID)
	if key == "" {
		return
	}
	if _, err := s.transitionIssue(ctx, key, column); err != nil {
		log.Printf("[jira] %s → %s: %v", key, column, err)
	}
	if column == "blocked" {
		if body := blocked.CommentBody(reason, v.BlockedCommentTemplate); body != "" {
			if _, err := s.CommentAdfOnIssue(ctx, key, []adf.Node{adf.Paragraph(body)}); err != nil {
				log.Printf("[jira] %s blocked comment: %v", key, err)
			}
		}
	}
	if column != "backlog" {
		if in, err := s.ensureInActiveSprint(ctx, key); err == nil && in {
			res, err := s.DB.ExecContext(ctx, `UPDATE task SET jira_in_sprint = 1 WHERE id = ? AND jira_in_sprint = 0`, taskID)
			if n, _ := rowsAffected(res, err); n > 0 {
				s.Tasks.InvalidateCache()
				s.bus().Emit(bus.TaskChanged, bus.TaskRef{TaskID: taskID})
			}
		}
	}
	if column == "done" && v.UpdateOnDone {
		if t, _ := s.Tasks.Get(ctx, taskID); t != nil {
			if _, err := s.Propose(ctx, t); err != nil { // the user can still click Update Jira
				log.Printf("[jira] %s done-proposal: %v", key, err)
			}
		}
	}
}

func rowsAffected(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// OnTitleChange is onTitleChange: a renamed card renames its issue (so the next sync re-asserts the
// edit instead of clobbering it). A Jira failure is returned for the caller to surface; a local key
// stays local.
func (s *Service) OnTitleChange(ctx context.Context, taskID int64, title string) error {
	if !s.Configured() {
		return nil
	}
	if key := s.taskKey(ctx, taskID); key != "" {
		_, err := s.UpdateIssueSummary(ctx, key, title)
		return err
	}
	return nil
}

// OnParentChange is onParentChange: a re-parented card re-parents its issue (nil unlinks). A local
// SB- epic has no Jira identity, so that move stays local; a Jira failure is returned.
func (s *Service) OnParentChange(ctx context.Context, taskID int64, parent *string) error {
	if !s.Configured() {
		return nil
	}
	key := s.taskKey(ctx, taskID)
	if key == "" || (parent != nil && isLocalKey(*parent)) {
		return nil
	}
	p := ""
	if parent != nil {
		p = *parent
	}
	_, err := s.UpdateIssueParent(ctx, key, p)
	return err
}

// ── the task model's and the orchestrator's seams ─────────────────────────

// JiraMe is tasks.Hooks.JiraMe (getMyself); nil, nil when Jira cannot say.
func (s *Service) JiraMe(ctx context.Context) (*tasks.JiraUser, error) {
	me := s.Myself(ctx)
	if me == nil {
		return nil, nil
	}
	u := &tasks.JiraUser{DisplayName: me.DisplayName, AccountID: me.AccountID}
	if me.Email != nil {
		u.Email = *me.Email
	}
	return u, nil
}

// FetchJiraIssue is tasks.Hooks.FetchJiraIssue and orchestrator.Deps.FetchJiraIssue (fetchIssue).
func (s *Service) FetchJiraIssue(ctx context.Context, key string) (tasks.JiraIssue, error) {
	is, err := s.FetchIssue(ctx, key)
	if err != nil {
		return tasks.JiraIssue{}, err
	}
	return tasks.JiraIssue{Key: is.Key, Summary: is.Summary, Description: is.Description,
		AssigneeAccountID: is.AssigneeAccountID, AssigneeName: is.AssigneeName, AssigneeEmail: is.AssigneeEmail,
		IssueType: is.IssueType, ParentKey: is.ParentKey}, nil
}

// CreateChildIssue is orchestrator.Deps.CreateJiraIssue: createIssue under an epic.
func (s *Service) CreateChildIssue(ctx context.Context, summary, description, parentKey string) (string, error) {
	return s.CreateIssue(ctx, CreateArgs{Summary: summary, Description: description, ParentKey: parentKey})
}
