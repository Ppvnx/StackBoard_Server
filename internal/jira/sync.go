package jira

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// SyncResult is one mirror pass's counts. Removed is what the pass ARCHIVED — nothing is deleted.
type SyncResult struct {
	Total, Created, Updated, Removed int
}

// errIncomplete is the pass's refusal, verbatim (tests match /required/i).
var errIncomplete = errors.New("Jira host, email, api_token, and project_key are all required")

// SyncPass is runJiraSyncPass: pull the project's issues and upsert one card per issue. sinceMinutes
// > 0 makes it INCREMENTAL — only what Jira touched that recently — which deliberately SKIPS the
// archive sweep: the sweep infers "gone" from a key's absence, which a partial fetch guarantees.
//
// Every error is the request's problem (the routes answer 400; the cron fails the run).
func (s *Service) SyncPass(ctx context.Context, sinceMinutes float64) (SyncResult, error) {
	v := s.view()
	if v.Host == "" || v.Email == "" || v.APIToken == "" || v.ProjectKey == "" {
		return SyncResult{}, errIncomplete
	}
	c := v.creds()
	issues, err := s.FetchProjectIssues(ctx, v.ProjectKey, c, sinceMinutes)
	if err != nil {
		return SyncResult{}, err
	}
	// Who "assigned to me" is, for the incremental scope check (nil: sprint tickets only, until the
	// next full pass, whose JQL carries assignee = currentUser() itself).
	var me *Self
	if sinceMinutes > 0 {
		me = s.Myself(ctx)
	}

	type move struct {
		id     int64
		column string
	}
	var created, updated int
	var createdIDs []int64
	var moves []move
	err = db.WithTx(ctx, s.DB, func(q db.Querier) error {
		// A full pass fetched EVERY ticket in the active sprint, so one it did not fetch is not in it:
		// cleared here and re-set per issue below, in the one transaction, so no reader sees it drop.
		if sinceMinutes <= 0 {
			if _, err := q.ExecContext(ctx, `UPDATE task SET jira_in_sprint = 0 WHERE jira_key LIKE ?`, v.ProjectKey+"-%"); err != nil {
				return err
			}
		}
		for _, is := range issues {
			done := is.StatusCategory == "done"
			inSprint := 0
			if is.InSprint {
				inSprint = 1
			}
			var issueType any
			if is.IssueType != "" {
				issueType = is.IssueType
			}
			var id int64
			var col string
			switch err := q.QueryRowContext(ctx, `SELECT id, column_id FROM task WHERE jira_key = ?`, is.Key).Scan(&id, &col); {
			case errors.Is(err, sql.ErrNoRows):
				// The board is the active sprint plus the user's own tickets; the project-wide incremental
				// pass sees everything else too and must not file it.
				if !shouldFile(sinceMinutes, is, me) {
					continue
				}
				column := "backlog"
				if done {
					column = "done"
				}
				// seen_at left out: the row starts NULL, which badges it NEW until the user opens it.
				res, err := q.ExecContext(ctx, `INSERT INTO task
				   (title, description, column_id, jira_key,
				    jira_assignee_account_id, jira_assignee_name, jira_assignee_email,
				    jira_issue_type, jira_parent_key, jira_in_sprint)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					is.Summary, is.Description, column, is.Key, is.AssigneeAccountID, is.AssigneeName, is.AssigneeEmail,
					issueType, is.ParentKey, inSprint)
				if err != nil {
					return err
				}
				nid, _ := res.LastInsertId()
				createdIDs = append(createdIDs, nid)
				created++
			case err != nil:
				return err
			default:
				pulled := pulledColumn(col, done, is.StatusName, v.StatusMap)
				if pulled != "" && pulled != col {
					moves = append(moves, move{id, pulled})
				}
				if _, err := q.ExecContext(ctx, `UPDATE task SET title = ?, description = ?,
				    jira_assignee_account_id = ?, jira_assignee_name = ?, jira_assignee_email = ?,
				    jira_issue_type = ?, jira_parent_key = ?, jira_in_sprint = ?,
				    updated_at = unixepoch()
				   WHERE id = ?`,
					is.Summary, is.Description, is.AssigneeAccountID, is.AssigneeName, is.AssigneeEmail,
					issueType, is.ParentKey, inSprint, id); err != nil {
					return err
				}
				updated++
			}
		}
		return nil
	})
	if err != nil {
		return SyncResult{}, err
	}
	if created > 0 || updated > 0 {
		s.Tasks.InvalidateCache()
	}
	// After commit; only creations are announced (a re-announced full pass would be hundreds of frames
	// saying nothing changed).
	for _, id := range createdIDs {
		s.bus().Emit(bus.TaskChanged, bus.TaskRef{TaskID: id})
	}
	// The ticket's moves carry what a board drag does (done_at, task.column_changed), minus the Jira
	// mirror — Jira is where this came from. A Manager mid-triage loses to the human who closed the
	// ticket, and a card dropped in Done does not leave its agent running.
	for _, m := range moves {
		if ok, err := s.Tasks.Move(ctx, m.id, m.column); err != nil || !ok {
			continue
		}
		if s.Tasks.Hooks.PreemptManagers != nil {
			s.Tasks.Hooks.PreemptManagers(m.id)
		}
		if m.column == "done" && s.Tasks.Sessions != nil {
			if run, live := s.Tasks.Sessions.LiveRunIDForTask(m.id); live {
				s.Tasks.Sessions.Stop(run, false)
			}
		}
	}

	removed := 0
	if sinceMinutes <= 0 {
		removed = s.archiveSweep(ctx, v, c, issues)
	}
	return SyncResult{Total: len(issues), Created: created, Updated: updated, Removed: removed}, nil
}

// shouldFile is whether a pass files a NEW card for is. The full pass's JQL is already scoped; the
// incremental one is project-wide, so it files only sprint tickets, active epics and the user's own
// (identity unknown: sprint tickets and active epics only, until the next full pass).
func shouldFile(sinceMinutes float64, is Issue, me *Self) bool {
	return sinceMinutes <= 0 || is.InSprint || (is.IssueType == "Epic" && is.StatusCategory != "done") ||
		(me != nil && is.AssigneeAccountID != nil && *is.AssigneeAccountID == me.AccountID)
}

// pulledColumn is the column the ticket dictates for an EXISTING card, or "" to leave it. Jira's
// authority is one-way: a done ticket pulls its card to Done from any column — to Obsolete when its
// status is the one status_map maps obsolete to — and a card in Done whose ticket reopened comes back
// to Backlog. Nothing else is re-derived: 9 columns map onto 5 statuses, so the ticket cannot say which
// column the user picked, and the local column is the better record.
func pulledColumn(column string, done bool, status string, statusMap map[string]string) string {
	obsolete, mapped := statusMap["obsolete"]
	switch {
	case done && mapped && status == obsolete:
		return "obsolete"
	case done:
		return "done"
	case column == "done":
		return "backlog"
	}
	return ""
}

// archiveSweep archives every task whose local column is done, or whose just-fetched ticket is done,
// that is not on the project's Jira board — and restores one that came back (or is being worked).
// Archiving keeps the row and its done_at, so the stats still count it. A failed board fetch leaves
// everything alone.
func (s *Service) archiveSweep(ctx context.Context, v jiraView, c Creds, issues []Issue) int {
	board := v.boardID()
	if board == 0 {
		id, err := s.FindBoardID(ctx, v.ProjectKey, c)
		if err != nil {
			return 0
		}
		board = id
		if board != 0 && s.Settings != nil {
			if _, err := s.Settings.Update(settings.NewObj("jira", settings.NewObj("board_id", float64(board)))); err != nil {
				log.Printf("[jira] save board_id: %v", err)
			}
		}
	}
	if board == 0 {
		return 0
	}
	onBoard, err := s.BoardVisibleIssueKeys(ctx, board, v.ProjectKey, c)
	if err != nil {
		return 0
	}
	doneKeys := map[string]bool{}
	for _, is := range issues {
		if is.StatusCategory == "done" {
			doneKeys[is.Key] = true
		}
	}
	type cand struct {
		id       int64
		key, col string
		archived bool
	}
	// Orchestrator-managed local rows (epics AND cards) are never candidates: the orchestrator finds
	// its cards through the non-archived task list, so archiving one strands its delivery report.
	rows, err := s.DB.QueryContext(ctx, `SELECT id, jira_key, column_id, archived FROM task
	   WHERE jira_key NOT LIKE 'SB-%' OR orchestrator IS NULL`)
	if err != nil {
		return 0
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if rows.Scan(&c.id, &c.key, &c.col, &c.archived) == nil {
			cands = append(cands, c)
		}
	}
	rows.Close()
	removed, unarchived := 0, 0
	for _, t := range cands {
		live := false
		if s.Tasks.Sessions != nil {
			_, live = s.Tasks.Sessions.LiveRunIDForTask(t.id)
		}
		switch archiveDecision(t.col, t.archived, doneKeys[t.key], onBoard[t.key], live) {
		case "archive":
			if s.Tasks.Worktrees != nil { // best-effort: the row still archives
				_ = s.Tasks.Worktrees.Deprovision(ctx, t.id, true)
			}
			if _, err := s.DB.ExecContext(ctx, `UPDATE task SET archived = 1 WHERE id = ?`, t.id); err == nil {
				removed++
			}
		case "unarchive":
			if _, err := s.DB.ExecContext(ctx, `UPDATE task SET archived = 0 WHERE id = ?`, t.id); err == nil {
				unarchived++
			}
		}
	}
	if removed > 0 || unarchived > 0 {
		s.Tasks.InvalidateCache()
	}
	return removed
}

// archiveDecision is the sweep's rule for one task: "archive", "unarchive" or "keep". A task being
// WORKED (in_progress, in_testing, or a live PTY) is never archived, whatever Jira says, and is
// restored if it already was.
func archiveDecision(column string, archived, jiraDone, onBoard, live bool) string {
	working := column == "in_progress" || column == "in_testing" || live
	isDone := !working && (column == "done" || jiraDone)
	switch {
	case isDone && !onBoard:
		if archived {
			return "keep"
		}
		return "archive"
	case archived && (onBoard || working):
		return "unarchive"
	}
	return "keep"
}

const (
	fullPassEvery     = time.Hour // how long a stale archive can linger
	incrementalWindow = 15        // minutes; wider than the 5-minute cadence on purpose
)

// SyncCron is runJiraSyncCron, builtin:jira-sync's body: a full pass hourly (and the first after
// boot), otherwise the 15-minute incremental one. Only a pass that COMPLETED moves the clock, so a
// failing full pass retries next tick.
func (s *Service) SyncCron(ctx context.Context, logf func(string)) error {
	v := s.view()
	if !v.Enabled || v.Host == "" || v.Email == "" || v.APIToken == "" || v.ProjectKey == "" {
		logf("jira not configured — skipped")
		return nil
	}
	s.mu.Lock()
	full := time.Since(s.lastFullPass) >= fullPassEvery
	s.mu.Unlock()
	since := float64(0)
	if !full {
		since = incrementalWindow
	}
	res, err := s.SyncPass(ctx, since)
	if err != nil {
		return err
	}
	kind := fmt.Sprintf("incremental(%dm)", incrementalWindow)
	if full {
		kind = "full"
		s.mu.Lock()
		s.lastFullPass = time.Now()
		s.mu.Unlock()
	}
	logf(fmt.Sprintf("%s seen=%d created=%d updated=%d archived=%d", kind, res.Total, res.Created, res.Updated, res.Removed))
	return nil
}
