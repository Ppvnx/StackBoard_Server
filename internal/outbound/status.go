// Package outbound is the review buffers seen as one (lib/outbound_status.ts) — what the fleet has put
// in front of the user across slack_sent, pr_comment, jira_update, gmail_sent and session_message, plus
// any extension's own buffer — and the outbound guard that denies the direct shell paths around them.
//
// Two readers ask opposite questions: the AGENT that filled a buffer (check_outbound_status — its own
// task's rows, every status) and the USER (every task's pending rows, uncapped: a truncated to-do list
// would quietly hide an approval). An agent may WITHDRAW its own pending rows; there is deliberately no
// approve twin — each buffer's own route claims a row, and the guard denies agents those routes.
package outbound

import (
	"context"
	"database/sql"
	"sort"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/prcomments"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Row is one buffer row in the uniform shape. Extension is set on an extension buffer's rows only.
// Times are the tables' unix SECONDS.
type Row struct {
	Kind      string // slack | pr_comment | jira_update | gmail | session_message | extension
	Extension *string
	ID        int64
	TaskID    *int64
	Action    string
	Target    string
	Body      string
	Status    string // pending | sent | cancelled | failed
	FireAt    *int64
	Error     *string
	CreatedAt int64
	ToTaskID  *int64 // session_message: the recipient task (TaskID is the sender)
}

// Wire is outboundItemSchema. `extension` is omitted on host rows; times are epoch ms.
type Wire struct {
	Kind      string  `json:"kind"`
	Extension *string `json:"extension,omitempty"`
	ID        int64   `json:"id"`
	TaskID    *int64  `json:"task_id"`
	Action    string  `json:"action"`
	GroupKey  *string `json:"group_key"`
	Target    string  `json:"target"`
	Body      string  `json:"body"`
	Status    string  `json:"status"`
	FireAt    *int64  `json:"fire_at"`
	Error     *string `json:"error"`
	CreatedAt int64   `json:"created_at"`
	ToTaskID  *int64  `json:"to_task_id,omitempty"`
}

// Present is the row as the wire resource, carrying the group it is DECIDED with.
func (r Row) Present() Wire {
	return Wire{r.Kind, r.Extension, r.ID, r.TaskID, r.Action, GroupKey(r), r.Target, r.Body, r.Status,
		api.MsOrNull(r.FireAt), r.Error, api.Ms(r.CreatedAt), r.ToTaskID}
}

// GroupKey is the ONE definition of "these are approved together": a Jira row by its TASK (a create
// row's target is the epic), a PR row by its PULL REQUEST (a task owns several PRs); a Slack send or
// a mail is its own decision. The client groups by this key and must not re-derive it.
func GroupKey(r Row) *string {
	var k string
	switch {
	case r.Kind == "jira_update" && r.TaskID != nil:
		k = "task:" + strconv.FormatInt(*r.TaskID, 10)
	case r.Kind == "pr_comment" && r.Target != "":
		k = "pr:" + r.Target
	default:
		return nil
	}
	return &k
}

// union flattens the five tables; where applies to every arm. A resolve row reads as the thread's
// anchor and the comment it resolves (its body is a node id); a reply row as the comment it answers,
// then the answer.
func union(where string) string {
	return `
  SELECT 'slack' AS kind, id, task_id,
         CASE WHEN thread_ts IS NULL THEN 'post' ELSE 'reply' END AS action,
         COALESCE(channel_name, channel) AS target,
         text AS body, status, fire_at, error, created_at, NULL AS to_task_id
    FROM slack_sent WHERE ` + where + `
  UNION ALL
  SELECT 'pr_comment', id, task_id, action, pr_url,
         CASE WHEN action = 'resolve'
              THEN COALESCE(
                     NULLIF(CONCAT_WS(CHAR(10), path || COALESCE(':' || line, ''), quote), ''),
                     body)
              WHEN action = 'reply' AND quote IS NOT NULL
              THEN 'Replying to ' || COALESCE(path || COALESCE(':' || line, ''), 'the PR')
                   || ' — ' || quote || CHAR(10) || CHAR(10) || body
              ELSE body END,
         status, fire_at, error, created_at, NULL
    FROM pr_comment WHERE ` + where + `
  UNION ALL
  SELECT 'jira_update', id, task_id, kind, jira_key, body, status, fire_at, error, created_at, NULL
    FROM jira_update WHERE ` + where + `
  UNION ALL
  SELECT 'gmail', id, task_id,
         CASE WHEN in_reply_to IS NULL THEN 'send' ELSE 'reply' END,
         to_addr, text, status, fire_at, error, created_at, NULL
    FROM gmail_sent WHERE ` + where + `
  UNION ALL
  SELECT 'session_message', id, task_id, 'message',
         '#' || to_task_id || COALESCE(' ' || (SELECT title FROM task WHERE task.id = to_task_id), ''),
         body, status, NULL, error, created_at, to_task_id
    FROM session_message WHERE ` + where + `
  ORDER BY created_at DESC, id DESC`
}

var (
	taskSQL    = union("task_id = ?") + " LIMIT ?"
	pendingSQL = union("status = 'pending'")
	historySQL = union("status != 'pending'") + " LIMIT ?"
)

// bufferExtension is the bundled extension each host buffer belongs to; off, its rows are not listed.
var bufferExtension = map[string]string{"slack": "slack", "gmail": "google", "jira_update": "jira"}

// Extensions is the extension system's outbound seam (google-monitoring-extensions): every registered
// extension buffer's rows, and the one door that decides one.
type Extensions interface {
	OutboundRows() []Row
	DecideOutbound(ctx context.Context, ext string, id int64, decision string) error
}

// Cancellers are the other buffers' own cancel (pending → cancelled, plus their queue_changed emit);
// nil runs the same conditional UPDATE and emit their TS owner does, until that owner is wired.
type Cancellers struct {
	Slack   func(id int64) bool // lib/slack_queue cancelSlackSend
	Jira    func(id int64) bool // lib/jira_update_queue cancelJiraUpdate
	Session func(id int64) bool // sessionmsg.Service.Cancel; nil: session messages cannot be withdrawn
}

// Service reads the union and withdraws rows.
type Service struct {
	DB         *sql.DB
	Settings   func() settings.Settings
	PRComments *prcomments.Queue
	Gmail      *Gmail
	Extensions Extensions // nil: no extension buffers
	Cancel     Cancellers
	Bus        *bus.Bus
}

func (s *Service) bus() *bus.Bus {
	if s.Bus != nil {
		return s.Bus
	}
	return bus.Default
}

func (s *Service) count(q string, args ...any) int64 {
	var n int64
	_ = s.DB.QueryRow(q, args...).Scan(&n)
	return n
}

func (s *Service) live(r Row) bool {
	ext, ok := bufferExtension[r.Kind]
	return !ok || s.Settings == nil || s.Settings().ExtensionEnabled(ext)
}

// query runs one union statement: rows of a switched-off buffer dropped, edit rows made readable. Any
// SQL error (a table absent mid-deploy) is an empty list, never a 500.
// ponytail: the extension filter runs after the history LIMIT, so that page can come up short.
func (s *Service) query(q string, args ...any) []Row {
	rs, err := s.DB.Query(q, args...)
	if err != nil {
		return []Row{}
	}
	defer rs.Close()
	out := []Row{}
	for rs.Next() {
		var r Row
		var target, body *string
		if err := rs.Scan(&r.Kind, &r.ID, &r.TaskID, &r.Action, &target, &body, &r.Status, &r.FireAt, &r.Error, &r.CreatedAt, &r.ToTaskID); err != nil {
			return []Row{}
		}
		if target != nil {
			r.Target = *target
		}
		if body != nil {
			r.Body = *body
		}
		if s.live(r) {
			out = append(out, readable(r))
		}
	}
	if rs.Err() != nil {
		return []Row{}
	}
	return out
}

// readable renders an `edit` row's JSON body as the user will see it on GitHub; the sender still
// runs off the stored JSON.
func readable(r Row) Row {
	if r.Kind != "pr_comment" || r.Action != "edit" {
		return r
	}
	f := prcomments.ParseEditFields(r.Body)
	if f == nil {
		return r
	}
	var parts []string
	if f.Title != "" {
		parts = append(parts, "Title: "+f.Title)
	}
	if f.Body != nil {
		parts = append(parts, *f.Body)
	}
	if f.Base != "" {
		parts = append(parts, "Base: "+f.Base)
	}
	if f.AddLabel != "" {
		parts = append(parts, "Label: "+f.AddLabel)
	}
	if len(f.AddReviewer) > 0 {
		parts = append(parts, "Reviewers: "+strings.Join(f.AddReviewer, ", "))
	}
	if len(parts) > 0 {
		r.Body = strings.Join(parts, "\n\n")
	}
	return r
}

// withExtensions merges the extension buffers' rows (filtered by keep), newest first. A board with no
// extension buffer pays nothing beyond the one statement.
func (s *Service) withExtensions(rows []Row, keep func(Row) bool) []Row {
	if s.Extensions == nil {
		return rows
	}
	var ext []Row
	for _, r := range s.Extensions.OutboundRows() {
		if keep(r) {
			ext = append(ext, r)
		}
	}
	if len(ext) == 0 {
		return rows
	}
	all := append(append([]Row{}, rows...), ext...)
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].CreatedAt != all[j].CreatedAt {
			return all[i].CreatedAt > all[j].CreatedAt
		}
		return all[i].ID > all[j].ID
	})
	return all
}

func capped(rows []Row, n int) []Row {
	if len(rows) > n {
		return rows[:n]
	}
	return rows
}

// ForTask is one task's queued and resolved rows, newest first, capped at 50.
func (s *Service) ForTask(taskID int64) []Row {
	rows := s.query(taskSQL, taskID, taskID, taskID, taskID, taskID, 50)
	return capped(s.withExtensions(rows, func(r Row) bool { return r.TaskID != nil && *r.TaskID == taskID }), 50)
}

// Pending is every task's pending rows, newest first, UNCAPPED (Approvals, Focus).
func (s *Service) Pending() []Row {
	return s.withExtensions(s.query(pendingSQL), func(r Row) bool { return r.Status == "pending" })
}

// History is every decided row (sent/cancelled/failed), newest first, capped at 100.
func (s *Service) History() []Row {
	return capped(s.withExtensions(s.query(historySQL, 100), func(r Row) bool { return r.Status != "pending" }), 100)
}

// cancelRow withdraws a row through its own buffer's cancel.
func (s *Service) cancelRow(ctx context.Context, r Row) bool {
	switch r.Kind {
	case "slack":
		if s.Cancel.Slack != nil {
			return s.Cancel.Slack(r.ID)
		}
		if !s.exec(`UPDATE slack_sent SET status = 'cancelled' WHERE id = ? AND status = 'pending'`, r.ID) {
			return false
		}
		s.bus().Emit(bus.SlackQueueChanged, bus.Pending{Pending: s.count(`SELECT COUNT(*) FROM slack_sent WHERE status = 'pending'`)})
		return true
	case "pr_comment":
		return s.PRComments.Cancel(r.ID)
	case "jira_update":
		if s.Cancel.Jira != nil {
			return s.Cancel.Jira(r.ID)
		}
		if !s.exec(`UPDATE jira_update SET status = 'cancelled', fire_at = NULL WHERE id = ? AND status IN ('pending', 'failed')`, r.ID) {
			return false
		}
		if r.TaskID != nil {
			s.bus().Emit(bus.JiraUpdateQueueChanged, bus.JiraUpdateQueueChangedPayload{TaskID: *r.TaskID,
				Pending: s.count(`SELECT COUNT(*) FROM jira_update WHERE task_id = ? AND status = 'pending'`, *r.TaskID)})
		}
		return true
	case "gmail":
		return s.Gmail.Cancel(r.ID)
	case "session_message":
		return s.Cancel.Session != nil && s.Cancel.Session(r.ID)
	case "extension":
		if r.Extension == nil || s.Extensions == nil {
			return false
		}
		_ = s.Extensions.DecideOutbound(ctx, *r.Extension, r.ID, "cancel")
		return true
	}
	return false
}

func (s *Service) exec(q string, args ...any) bool {
	res, err := s.DB.Exec(q, args...)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}
