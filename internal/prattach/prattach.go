// Package prattach is the PR↔task association — TWO tables (lib/tasks.ts):
//
//   - task_pr: the task OWNS the PR, and the poller drives the task's column off it;
//   - task_tracking_pr: the task only TRACKS it (a review, a comment) and the poller never drives it.
//
// Attach is the one door every writer goes through, so a url never sits in both tables (it showed up
// twice on the task page and read as two relationships) and "owned" is never silently downgraded.
package prattach

import (
	"database/sql"
	"errors"
	"regexp"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
)

var prURL = regexp.MustCompile(`(?i)^https?://github\.com/[^/\s]+/[^/\s]+/pull/\d+`)

// CanonicalURL is any github.com PR link (…/pull/7/files#diff, http:, trailing junk) as
// https://github.com/<owner>/<repo>/pull/<n>; "" when it is not a PR url. Every writer must agree on
// it or one PR lands twice.
func CanonicalURL(raw string) string {
	m := prURL.FindString(api.JSTrim(raw))
	if m == "" {
		return ""
	}
	// Only a lowercase "http:" is upgraded — the TS replace has no i flag, and every writer must agree.
	if strings.HasPrefix(m, "http:") {
		return "https:" + m[len("http:"):]
	}
	return m
}

// Store reads and writes the two association tables.
type Store struct {
	DB *sql.DB
	// Invalidate is lib/tasks invalidateTaskCache (the task model's stats cache + stats.dirty); nil
	// emits stats.dirty alone.
	Invalidate func()
}

// Intent is what a session's touch of a PR means: a write owns it, a comment or verdict tracks it.
type Intent string

const (
	Owned   Intent = "owned"
	Tracked Intent = "tracked"
)

// Attach attaches a PR a session touched to its task. Owned wins and PROMOTES (the stale tracking row
// goes); a task that owns a PR and then comments on it stays the owner; a pr_review run never owns —
// the read-only reviewer's task exists to review a PR it does not control, and owning would hand the
// poller its column. true only when a row was genuinely added.
func (s *Store) Attach(taskID int64, rawURL string, intent Intent, role string) (bool, error) {
	url := CanonicalURL(rawURL)
	if url == "" {
		return false, nil
	}
	if intent == Tracked || role == "pr_review" {
		// One statement, so a concurrent owned attach cannot slip between the owned check and the insert.
		res, err := s.DB.Exec(`INSERT OR IGNORE INTO task_tracking_pr (task_id, url)
		  SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM task_pr WHERE task_id = ? AND url = ?)`, taskID, url, taskID, url)
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			s.invalidate()
			bus.Default.Emit(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: taskID, Kind: "pr", URL: url})
			return true, nil
		}
		return false, nil
	}
	added, err := s.Record(taskID, url)
	if err != nil {
		return false, err
	}
	res, err := s.DB.Exec("DELETE FROM task_tracking_pr WHERE task_id = ? AND url = ?", taskID, url)
	if err != nil {
		return added, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.invalidate()
	}
	return added, nil
}

// Record inserts an OWNED row as given (recordTaskPr: no canonicalising, no demotion — POST …/prs and
// the orchestrator call it directly). true for a genuinely new row, which is also when it fans out.
func (s *Store) Record(taskID int64, url string) (bool, error) {
	if url == "" {
		return false, nil
	}
	res, err := s.DB.Exec("INSERT OR IGNORE INTO task_pr (task_id, url) VALUES (?, ?)", taskID, url)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.invalidate()
		bus.Default.Emit(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: taskID, Kind: "pr", URL: url})
		return true, nil
	}
	return false, nil
}

// Remove unlinks an owned PR from one task (the other tasks linking it keep it).
func (s *Store) Remove(taskID int64, url string) error {
	res, err := s.DB.Exec("DELETE FROM task_pr WHERE task_id = ? AND url = ?", taskID, url)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.invalidate()
		bus.Default.Emit(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: taskID, Kind: "pr", URL: url})
	}
	return nil
}

// Track records that a task TRACKS a PR (trackPrToTask: the pr_review spawn, the task page's attach).
// Many tasks may track one url. Canonicalised here, falling back to the raw url. Note the TS asymmetry
// kept on purpose: it does not consult task_pr.
func (s *Store) Track(taskID int64, rawURL string) error {
	url := CanonicalURL(rawURL)
	if url == "" {
		url = rawURL
	}
	res, err := s.DB.Exec("INSERT OR IGNORE INTO task_tracking_pr (task_id, url) VALUES (?, ?)", taskID, url)
	if err != nil {
		return err
	}
	s.invalidate()
	if n, _ := res.RowsAffected(); n > 0 {
		// A pr frame, like Attach/Record/Remove — the board and session PR chips repaint on it.
		bus.Default.Emit(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: taskID, Kind: "pr", URL: url})
	}
	return nil
}

// Untrack stops a task tracking a PR.
func (s *Store) Untrack(taskID int64, url string) error {
	res, err := s.DB.Exec("DELETE FROM task_tracking_pr WHERE task_id = ? AND url = ?", taskID, url)
	if err != nil {
		return err
	}
	s.invalidate()
	if n, _ := res.RowsAffected(); n > 0 {
		bus.Default.Emit(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: taskID, Kind: "pr", URL: url})
	}
	return nil
}

// PR is one owned-PR row.
type PR struct {
	ID        int64  `json:"id"`
	URL       string `json:"url"`
	CreatedAt int64  `json:"created_at"` // unix seconds
}

func strings1(rows *sql.Rows, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListOwned is a task's owned PRs, oldest first.
func (s *Store) ListOwned(taskID int64) ([]PR, error) {
	rows, err := s.DB.Query("SELECT id, url, created_at FROM task_pr WHERE task_id = ? ORDER BY created_at ASC, id ASC", taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PR{}
	for rows.Next() {
		var p PR
		if err := rows.Scan(&p.ID, &p.URL, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// TrackedURLs is the urls a task tracks, oldest first.
func (s *Store) TrackedURLs(taskID int64) ([]string, error) {
	return strings1(s.DB.Query("SELECT url FROM task_tracking_pr WHERE task_id = ? ORDER BY created_at ASC, id ASC", taskID))
}

// ReviewTarget is the one PR a review task tracks (newest wins); "" when it tracks none.
func (s *Store) ReviewTarget(taskID int64) (string, error) {
	var url string
	err := s.DB.QueryRow("SELECT url FROM task_tracking_pr WHERE task_id = ? ORDER BY created_at DESC, id DESC LIMIT 1", taskID).Scan(&url)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return url, err
}

// OwnsOrTracks reports whether the task owns or tracks url (the pr-diff / reviewers routes' gate).
func (s *Store) OwnsOrTracks(taskID int64, url string) (bool, error) {
	var n int
	err := s.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM task_pr WHERE task_id = ?1 AND url = ?2)
	      + (SELECT COUNT(*) FROM task_tracking_pr WHERE task_id = ?1 AND url = ?2)`, taskID, url).Scan(&n)
	return n > 0, err
}

// HasSiblingOwner reports whether another task also owns url — the DELETE …/prs guard that never
// orphans a PR.
func (s *Store) HasSiblingOwner(taskID int64, url string) (bool, error) {
	var n int
	err := s.DB.QueryRow("SELECT COUNT(*) FROM task_pr WHERE url = ? AND task_id <> ?", url, taskID).Scan(&n)
	return n > 0, err
}

// OwnsDraft reports whether the task OWNS url and its snapshot says draft (unknown is not draft).
func (s *Store) OwnsDraft(taskID int64, url string) (bool, error) {
	var one int
	err := s.DB.QueryRow(`SELECT 1 FROM task_pr tp JOIN pr_snapshot ps ON ps.url = tp.url
	  WHERE tp.task_id = ? AND tp.url = ? AND ps.is_draft = 1`, taskID, url).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// HasOpenOwned reports whether any owned PR is still open — conservative: a PR with no snapshot yet
// counts as open, so a stale snapshot never flips the lane.
func (s *Store) HasOpenOwned(taskID int64) (bool, error) {
	var n int
	err := s.DB.QueryRow(`SELECT COUNT(*) FROM task_pr tp LEFT JOIN pr_snapshot ps ON ps.url = tp.url
	  WHERE tp.task_id = ? AND (ps.url IS NULL
	        OR NOT (COALESCE(ps.state, '') IN ('MERGED', 'CLOSED') OR COALESCE(ps.merged_at, '') <> ''))`, taskID).Scan(&n)
	return n > 0, err
}

// OpenCountByTask is task → owned PRs still open (no snapshot counts as open), one query; zero-count
// tasks are absent.
func (s *Store) OpenCountByTask() (map[int64]int, error) {
	rows, err := s.DB.Query(`SELECT tp.task_id, COUNT(*) FROM task_pr tp LEFT JOIN pr_snapshot ps ON ps.url = tp.url
	  WHERE ps.merged_at IS NULL AND (ps.state IS NULL OR ps.state NOT IN ('MERGED', 'CLOSED'))
	  GROUP BY tp.task_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// TrackingTaskIDsByURL is url → the newest non-archived task tracking it.
func (s *Store) TrackingTaskIDsByURL() (map[string]int64, error) {
	rows, err := s.DB.Query(`SELECT tp.url, tp.task_id FROM task_tracking_pr tp JOIN task t ON t.id = tp.task_id
	  WHERE t.archived = 0 ORDER BY tp.task_id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var url string
		var id int64
		if err := rows.Scan(&url, &id); err != nil {
			return nil, err
		}
		if _, ok := out[url]; !ok {
			out[url] = id
		}
	}
	return out, rows.Err()
}

// AbsorbableMirror is adoptJiraKey's predicate for the card already holding a Jira key: deletable only
// when it is the mirror's own shell — no orchestrator blob, no run, no owned and no tracked PR.
func (s *Store) AbsorbableMirror(taskID int64, orchestrator string) (bool, error) {
	if orchestrator != "" {
		return false, nil
	}
	var n int
	err := s.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM agent_run WHERE task_id = ?1)
	      + EXISTS(SELECT 1 FROM task_pr WHERE task_id = ?1)
	      + EXISTS(SELECT 1 FROM task_tracking_pr WHERE task_id = ?1)`, taskID).Scan(&n)
	return n == 0, err
}

func (s *Store) invalidate() {
	if s.Invalidate != nil {
		s.Invalidate()
		return
	}
	bus.Default.Emit(bus.StatsDirty, bus.Empty{})
}
