package tasks

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// PRRow is lib/tasks.ts AllPrRow: an owned or tracked PR joined to its task (and, for owned ones,
// the "Ask for review" state, keyed by url).
type PRRow struct {
	ID                int64
	URL               string
	CreatedAt         int64
	TaskID            int64
	TaskTitle         string
	JiraKey           string
	TaskColumn        string
	AskReviewSlackURL *string
	AskReviewChannel  *string
	AskReviewAt       *int64
}

const prRowCols = `p.id, p.url, p.created_at, p.task_id, t.title, t.jira_key, t.column_id`

func (s *Service) prRows(ctx context.Context, query string, args ...any) ([]PRRow, error) {
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PRRow{}
	for rows.Next() {
		var r PRRow
		if err := rows.Scan(&r.ID, &r.URL, &r.CreatedAt, &r.TaskID, &r.TaskTitle, &r.JiraKey, &r.TaskColumn,
			&r.AskReviewSlackURL, &r.AskReviewChannel, &r.AskReviewAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListAllPRs is listAllPrs: every owned PR, newest first, with its ask-review state.
func (s *Service) ListAllPRs(ctx context.Context) ([]PRRow, error) {
	return s.prRows(ctx, `SELECT `+prRowCols+`, a.slack_url, a.channel, a.asked_at
         FROM task_pr p JOIN task t ON t.id = p.task_id
         LEFT JOIN pr_ask_review a ON a.url = p.url
        ORDER BY p.created_at DESC, p.id DESC`)
}

// ListAllTrackingPRs is listAllTrackingPrs: every tracked PR, newest first (never ask-review).
func (s *Service) ListAllTrackingPRs(ctx context.Context) ([]PRRow, error) {
	return s.prRows(ctx, `SELECT `+prRowCols+`, NULL, NULL, NULL
         FROM task_tracking_pr p JOIN task t ON t.id = p.task_id
        ORDER BY p.created_at DESC, p.id DESC`)
}

// ListTrackingPRsForTask is listTrackingPrsForTask.
func (s *Service) ListTrackingPRsForTask(ctx context.Context, taskID int64) ([]PRRow, error) {
	return s.prRows(ctx, `SELECT `+prRowCols+`, NULL, NULL, NULL
         FROM task_tracking_pr p JOIN task t ON t.id = p.task_id
        WHERE p.task_id = ?
        ORDER BY p.created_at DESC, p.id DESC`, taskID)
}

// WirePR is the integrations group's prSchema.
type WirePR struct {
	URL              string        `json:"url"`
	TaskID           int64         `json:"task_id"`
	TaskTitle        string        `json:"task_title"`
	JiraKey          string        `json:"jira_key"`
	TaskColumn       string        `json:"task_column"`
	TrackedAt        int64         `json:"tracked_at"`
	IsTracking       bool          `json:"is_tracking"`
	Snapshotted      bool          `json:"snapshotted"`
	CheckedAt        *int64        `json:"checked_at"`
	Number           *int64        `json:"number"`
	Title            *string       `json:"title"`
	State            *string       `json:"state"`
	IsDraft          bool          `json:"is_draft"`
	Author           *string       `json:"author"`
	MergedAt         *int64        `json:"merged_at"`
	ClosedAt         *int64        `json:"closed_at"`
	LastCommitAt     *int64        `json:"last_commit_at"`
	ReviewDecision   *string       `json:"review_decision"`
	Mergeable        *string       `json:"mergeable"`
	MergeStateStatus *string       `json:"merge_state_status"`
	Checks           wireChecks    `json:"checks"`
	Labels           []wireLabel   `json:"labels"`
	Reviews          []wireReview  `json:"reviews"`
	Comments         []wireComment `json:"comments"`
	AskReview        wireAskReview `json:"ask_review"`
}

type wireChecks struct {
	Passed  int64 `json:"passed"`
	Failed  int64 `json:"failed"`
	Pending int64 `json:"pending"`
}
type wireLabel struct {
	Name  string  `json:"name"`
	Color *string `json:"color"`
}
type wireReview struct {
	Author      *string `json:"author"`
	State       *string `json:"state"`
	Body        *string `json:"body"`
	SubmittedAt *int64  `json:"submitted_at"`
}
type wireComment struct {
	Author    *string `json:"author"`
	Body      *string `json:"body"`
	CreatedAt *int64  `json:"created_at"`
}
type wireAskReview struct {
	Posted   bool    `json:"posted"`
	SlackURL *string `json:"slack_url"`
	Channel  *string `json:"channel"`
	AskedAt  *int64  `json:"asked_at"`
}

type prSnapshot struct {
	state, reviewDecision, mergedAt, closedAt *string
	checkedAt                                 int64
	number                                    *int64
	title, author                             *string
	isDraft                                   *int64
	mergeable, mergeStateStatus               *string
	passed, failed, pending                   *int64
	reviews, comments, lastCommitAt, labels   *string
}

// isoMs is present.ts isoMs: an ISO instant as epoch ms, nil when absent or unparseable.
func isoMs(iso *string) *int64 {
	if iso == nil || *iso == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, *iso)
	if err != nil {
		return nil
	}
	v := t.UnixMilli()
	return &v
}

func orZero(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// PresentPRs is app/api/v2/prs/present.ts presentPrs: each row joined with the poller's snapshot
// (pr_checked's newer check time wins), read in ONE query.
func (s *Service) PresentPRs(ctx context.Context, rows []PRRow, tracking bool) ([]WirePR, error) {
	snaps := map[string]*prSnapshot{}
	var urls []any
	seen := map[string]bool{}
	for _, r := range rows {
		if !seen[r.URL] {
			seen[r.URL] = true
			urls = append(urls, r.URL)
		}
	}
	if len(urls) > 0 {
		q, err := s.DB.QueryContext(ctx, `SELECT s.url, s.state, s.review_decision, s.merged_at, s.closed_at,
              MAX(COALESCE(c.checked_at, 0), s.checked_at),
              s.pr_number, s.title, s.author, s.is_draft, s.mergeable, s.merge_state_status,
              s.checks_passed, s.checks_failed, s.checks_pending,
              s.reviews_json, s.comments_json, s.last_commit_at, s.labels_json
         FROM pr_snapshot s LEFT JOIN pr_checked c ON c.url = s.url
        WHERE s.url IN (?`+strings.Repeat(",?", len(urls)-1)+`)`, urls...)
		if err != nil {
			return nil, err
		}
		for q.Next() {
			var u string
			var p prSnapshot
			if err := q.Scan(&u, &p.state, &p.reviewDecision, &p.mergedAt, &p.closedAt, &p.checkedAt, &p.number,
				&p.title, &p.author, &p.isDraft, &p.mergeable, &p.mergeStateStatus, &p.passed, &p.failed, &p.pending,
				&p.reviews, &p.comments, &p.lastCommitAt, &p.labels); err != nil {
				q.Close()
				return nil, err
			}
			snaps[u] = &p
		}
		q.Close()
	}
	out := make([]WirePR, 0, len(rows))
	for _, r := range rows {
		w := WirePR{URL: r.URL, TaskID: r.TaskID, TaskTitle: r.TaskTitle, JiraKey: r.JiraKey, TaskColumn: r.TaskColumn,
			TrackedAt: ms(r.CreatedAt), IsTracking: tracking,
			Labels: []wireLabel{}, Reviews: []wireReview{}, Comments: []wireComment{},
			AskReview: wireAskReview{Posted: r.AskReviewAt != nil, SlackURL: r.AskReviewSlackURL,
				Channel: r.AskReviewChannel, AskedAt: msOrNil(r.AskReviewAt)}}
		if sn := snaps[r.URL]; sn != nil {
			c := ms(sn.checkedAt)
			w.Snapshotted, w.CheckedAt = true, &c
			w.Number, w.Title, w.State, w.Author = sn.number, sn.title, sn.state, sn.author
			w.IsDraft = sn.isDraft != nil && *sn.isDraft == 1
			w.MergedAt, w.ClosedAt, w.LastCommitAt = isoMs(sn.mergedAt), isoMs(sn.closedAt), isoMs(sn.lastCommitAt)
			w.ReviewDecision, w.Mergeable, w.MergeStateStatus = sn.reviewDecision, sn.mergeable, sn.mergeStateStatus
			w.Checks = wireChecks{orZero(sn.passed), orZero(sn.failed), orZero(sn.pending)}
			var labels []struct {
				Name  string  `json:"name"`
				Color *string `json:"color"`
			}
			if jsonOf(sn.labels, &labels) {
				for _, l := range labels {
					w.Labels = append(w.Labels, wireLabel{l.Name, l.Color})
				}
			}
			var reviews []struct {
				Author      *struct{ Login *string } `json:"author"`
				State       *string                  `json:"state"`
				Body        *string                  `json:"body"`
				SubmittedAt *string                  `json:"submittedAt"`
			}
			if jsonOf(sn.reviews, &reviews) {
				for _, rv := range reviews {
					wr := wireReview{State: rv.State, Body: rv.Body, SubmittedAt: isoMs(rv.SubmittedAt)}
					if rv.Author != nil {
						wr.Author = rv.Author.Login
					}
					w.Reviews = append(w.Reviews, wr)
				}
			}
			var comments []struct {
				Author    *struct{ Login *string } `json:"author"`
				Body      *string                  `json:"body"`
				CreatedAt *string                  `json:"createdAt"`
			}
			if jsonOf(sn.comments, &comments) {
				for _, cm := range comments {
					wc := wireComment{Body: cm.Body, CreatedAt: isoMs(cm.CreatedAt)}
					if cm.Author != nil {
						wc.Author = cm.Author.Login
					}
					w.Comments = append(w.Comments, wc)
				}
			}
		}
		out = append(out, w)
	}
	return out, nil
}

func jsonOf(raw *string, dst any) bool {
	return raw != nil && *raw != "" && json.Unmarshal([]byte(*raw), dst) == nil
}
