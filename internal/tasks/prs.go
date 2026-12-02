package tasks

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
)

// PR ↔ task is TWO tables: task_pr = the task OWNS the PR (the poller drives its column off it);
// task_tracking_pr = it only TRACKS one (the poller never drives it). AttachPR is the one door a
// session's PR touch goes through, so a url can never sit in both and "owned" is never downgraded.

var prURL = regexp.MustCompile(`(?i)^https?://github\.com/[^/\s]+/[^/\s]+/pull/\d+`)
var httpScheme = regexp.MustCompile(`^http:`)

// CanonicalPRURL is canonicalPrUrl: any github.com PR link (`…/pull/7/files#diff-1`, http, trailing
// junk) → https://github.com/owner/repo/pull/<n>; "" when it is not a PR url. Every writer agrees on
// this or one PR lands twice.
func CanonicalPRURL(raw string) string {
	m := prURL.FindString(jsTrim(raw))
	return httpScheme.ReplaceAllString(m, "https:")
}

// RecordTaskPR is recordTaskPr: INSERT OR IGNORE into task_pr; true only for a new row, which also
// emits ci.snapshot_changed. It does not demote a tracking row (POST …/prs calls it directly; the
// hooks route goes through AttachPR).
func (s *Service) RecordTaskPR(ctx context.Context, taskID int64, url string) (bool, error) {
	if url == "" {
		return false, nil
	}
	n, err := s.exec(ctx, `INSERT OR IGNORE INTO task_pr (task_id, url) VALUES (?, ?)`, taskID, url)
	if err != nil || n == 0 {
		return false, err
	}
	s.invalidate()
	s.emit(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: taskID, Kind: "pr", URL: url})
	return true, nil
}

// RemoveTaskPR is removeTaskPr.
func (s *Service) RemoveTaskPR(ctx context.Context, taskID int64, url string) error {
	n, err := s.exec(ctx, `DELETE FROM task_pr WHERE task_id = ? AND url = ?`, taskID, url)
	if err != nil || n == 0 {
		return err
	}
	s.invalidate()
	s.emit(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: taskID, Kind: "pr", URL: url})
	return nil
}

// AttachPR is attachPr. intent "tracked", or a pr_review run (which never owns), inserts a tracking
// row unless the task already owns the PR; "owned" records it and PROMOTES (drops the tracking row).
// True only when a row was genuinely added.
func (s *Service) AttachPR(ctx context.Context, taskID int64, rawURL, intent string, role *string) (bool, error) {
	url := CanonicalPRURL(rawURL)
	if url == "" {
		return false, nil
	}
	if intent == "tracked" || (role != nil && *role == "pr_review") {
		var one int
		err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM task_pr WHERE task_id = ? AND url = ?`, taskID, url).Scan(&one)
		if err == nil {
			return false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		n, err := s.exec(ctx, `INSERT OR IGNORE INTO task_tracking_pr (task_id, url) VALUES (?, ?)`, taskID, url)
		if err != nil || n == 0 {
			return false, err
		}
		s.invalidate()
		s.emit(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: taskID, Kind: "pr", URL: url})
		return true, nil
	}
	added, err := s.RecordTaskPR(ctx, taskID, url)
	if err != nil {
		return false, err
	}
	if n, err := s.exec(ctx, `DELETE FROM task_tracking_pr WHERE task_id = ? AND url = ?`, taskID, url); err != nil {
		return added, err
	} else if n > 0 {
		s.invalidate()
	}
	return added, nil
}

// TrackPR is trackPrToTask: canonicalised (falling back to the raw url), idempotent per (task, url),
// no sibling guard and — as in TS — no check against task_pr.
func (s *Service) TrackPR(ctx context.Context, taskID int64, rawURL string) error {
	url := CanonicalPRURL(rawURL)
	if url == "" {
		url = rawURL
	}
	_, err := s.exec(ctx, `INSERT OR IGNORE INTO task_tracking_pr (task_id, url) VALUES (?, ?)`, taskID, url)
	s.invalidate()
	return err
}

// UntrackPR is untrackPrFromTask.
func (s *Service) UntrackPR(ctx context.Context, taskID int64, url string) error {
	_, err := s.exec(ctx, `DELETE FROM task_tracking_pr WHERE task_id = ? AND url = ?`, taskID, url)
	s.invalidate()
	return err
}

// TaskPR is one task_pr / task_workflow_run row.
type TaskPR struct {
	ID        int64
	URL       string
	CreatedAt int64
}

func (s *Service) urlRows(ctx context.Context, query string, args ...any) ([]TaskPR, error) {
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TaskPR{}
	for rows.Next() {
		var p TaskPR
		if err := rows.Scan(&p.ID, &p.URL, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// TaskPRs is listTaskPrs: the owned PRs, oldest first.
func (s *Service) TaskPRs(ctx context.Context, taskID int64) ([]TaskPR, error) {
	return s.urlRows(ctx, `SELECT id, url, created_at FROM task_pr WHERE task_id = ? ORDER BY created_at ASC, id ASC`, taskID)
}

// TrackedPRs is the task's task_tracking_pr rows, newest first (listTrackingPrsForTask's order).
func (s *Service) TrackedPRs(ctx context.Context, taskID int64) ([]TaskPR, error) {
	return s.urlRows(ctx, `SELECT id, url, created_at FROM task_tracking_pr WHERE task_id = ? ORDER BY created_at DESC, id DESC`, taskID)
}

// TrackingPRURLs is trackingPrUrlsForTask: oldest first.
func (s *Service) TrackingPRURLs(ctx context.Context, taskID int64) ([]string, error) {
	rows, err := s.urlRows(ctx, `SELECT id, url, created_at FROM task_tracking_pr WHERE task_id = ? ORDER BY created_at ASC, id ASC`, taskID)
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.URL
	}
	return out, err
}

// ReviewTargetURL is reviewTargetUrlForTask: the newest tracked PR, "" when none.
func (s *Service) ReviewTargetURL(ctx context.Context, taskID int64) (string, error) {
	var url string
	err := s.DB.QueryRowContext(ctx, `SELECT url FROM task_tracking_pr WHERE task_id = ? ORDER BY created_at DESC, id DESC LIMIT 1`, taskID).Scan(&url)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return url, err
}

// HasOpenTrackedPR is hasOpenTrackedPr: an owned PR with no snapshot counts as OPEN (the poller has
// not confirmed it closed).
func (s *Service) HasOpenTrackedPR(ctx context.Context, taskID int64) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_pr tp
        LEFT JOIN pr_snapshot ps ON ps.url = tp.url
       WHERE tp.task_id = ?
         AND (ps.url IS NULL OR (ps.merged_at IS NULL AND (ps.state IS NULL OR ps.state NOT IN ('MERGED', 'CLOSED'))))`, taskID).Scan(&n)
	return n > 0, err
}

// OwnsDraftPR is ownsDraftPr: owned (not merely tracked) and snapshotted as a draft.
func (s *Service) OwnsDraftPR(ctx context.Context, taskID int64, url string) (bool, error) {
	var one int
	err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM task_pr tp JOIN pr_snapshot ps ON ps.url = tp.url
          WHERE tp.task_id = ? AND tp.url = ? AND ps.is_draft = 1`, taskID, url).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// RecordWorkflowRun is recordTaskWorkflowRun (new row → ci.snapshot_changed kind "run").
func (s *Service) RecordWorkflowRun(ctx context.Context, taskID int64, url string) error {
	if url == "" {
		return nil
	}
	n, err := s.exec(ctx, `INSERT OR IGNORE INTO task_workflow_run (task_id, url) VALUES (?, ?)`, taskID, url)
	if err != nil || n == 0 {
		return err
	}
	s.invalidate()
	s.emit(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: taskID, Kind: "run", URL: url})
	return nil
}

// otherOwner reports whether a task other than taskID also owns url (the detach sibling guard).
func (s *Service) otherOwner(ctx context.Context, taskID int64, url string) (bool, error) {
	var one int
	err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM task_pr WHERE url = ? AND task_id != ? LIMIT 1`, url, taskID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// EpicLabelFor is epicLabelForTask: the parent epic's GitHub label (non-archived epic), "" when none.
func (s *Service) EpicLabelFor(ctx context.Context, parentKey *string) (string, error) {
	return s.epicField(ctx, "github_label", parentKey)
}

// IntegrationBranchFor is integrationBranchForTask: the parent epic's integration branch, "" when none.
func (s *Service) IntegrationBranchFor(ctx context.Context, parentKey *string) (string, error) {
	return s.epicField(ctx, "integration_branch", parentKey)
}

func (s *Service) epicField(ctx context.Context, col string, parentKey *string) (string, error) {
	if parentKey == nil || *parentKey == "" {
		return "", nil
	}
	var v *string
	err := s.DB.QueryRowContext(ctx, `SELECT `+col+` FROM task WHERE archived = 0 AND jira_key = ? ORDER BY id ASC LIMIT 1`, *parentKey).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) || v == nil {
		return "", nil
	}
	return strings.TrimFunc(*v, jsSpace), err
}
