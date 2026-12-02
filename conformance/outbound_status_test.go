//go:build conformance

package conformance_test

// The outbound status reads (GET /api/v2/outbound and /outbound/pending), the way back out of the
// four review buffers. The buffers are one-way from the agent's side: slack_post and
// queue_pr_comment park a row and answer "queued", and the session never hears whether the user
// approved it. This route is the answer, and the properties that matter are (1) it reaches every
// table in one call, (2) it is scoped to the CALLING task — an agent must not read another task's
// queue — and (3) a `pending` row with a null fire_at is reported as such, because that is the
// difference between "the user will see this" and "this sends itself in ten minutes".
//
// Rows are seeded straight into the host DB — nothing here posts to Slack, GitHub, Gmail or Jira.

import (
	"fmt"
	"sort"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// outboundStatusRun is a bare agent_run, so the route can resolve a task by `?run=<id>` the way a real
// MCP call does, without a PTY.
func outboundStatusRun(t *testing.T, taskID int64) int64 {
	t.Helper()
	return Exec(t, `INSERT INTO agent_run (task_id) VALUES (?)`, taskID)
}

func outboundStatusSlack(t *testing.T, taskID int64, text, status string, fireAt any) int64 {
	t.Helper()
	return Exec(t, `INSERT INTO slack_sent (task_id, channel, channel_name, text, status, fire_at, created_at)
	                VALUES (?, 'C123', 'eng-reviews', ?, ?, ?, ?)`, taskID, text, status, fireAt, time.Now().Unix())
}

// outboundStatusPr seeds a pr_comment; anchor is path, line, quote (all optional).
func outboundStatusPr(t *testing.T, taskID int64, body, action, status string, anchor ...any) int64 {
	t.Helper()
	a := append(anchor, nil, nil, nil)[:3]
	return Exec(t, `INSERT INTO pr_comment (task_id, pr_url, body, action, status, path, line, quote, fire_at, created_at)
	                VALUES (?, 'https://github.com/acme/app/pull/3', ?, ?, ?, ?, ?, ?, NULL, ?)`,
		taskID, body, action, status, a[0], a[1], a[2], time.Now().Unix())
}

func outboundStatusGmail(t *testing.T, taskID int64, text, status string) int64 {
	t.Helper()
	return Exec(t, `INSERT INTO gmail_sent (task_id, thread_id, in_reply_to, to_addr, subject, text, status, fire_at, created_at)
	                VALUES (?, 't1', '<msg-1>', 'dana@example.com', 'Re: the rollout', ?, ?, NULL, ?)`, taskID, text, status, time.Now().Unix())
}

func outboundStatusJira(t *testing.T, taskID int64, body string) int64 {
	t.Helper()
	return Exec(t, `INSERT INTO jira_update (task_id, jira_key, kind, body, context_hash, status, fire_at, created_at)
	                VALUES (?, 'ABC-1', 'comment', ?, 'hash', 'pending', NULL, ?)`, taskID, body, time.Now().Unix())
}

// outboundStatusRow is the item of kind with id.
func outboundStatusRow(items V, kind string, id int64) V {
	return items.Find(func(i V) bool { return i.Get("kind").Str() == kind && i.Get("id").Is(id) })
}

func TestOutboundStatus(t *testing.T) {
	mine := func(run int64) V { return Get(t, fmt.Sprintf("/api/v2/outbound?run=%d", run)).Get("items") }
	pending := func() V { return Get(t, "/api/v2/outbound/pending").Get("items") }

	t.Run("GET /api/v2/outbound", func(t *testing.T) {
		taskID := SeedTask(t, "outbound fixture").Get("id").Int()
		runID := outboundStatusRun(t, taskID)

		t.Run("reaches all four buffers in one call, newest first", func(t *testing.T) {
			slackID := outboundStatusSlack(t, taskID, "can I get a review?", "pending", nil)
			prID := outboundStatusPr(t, taskID, "this leaks a handle", "request_changes", "pending")
			jiraID := outboundStatusJira(t, taskID, "shipped behind a flag")
			gmailID := outboundStatusGmail(t, taskID, "following up on the rollout", "pending")

			items := mine(runID)
			byKind := map[string]V{}
			for _, i := range items.Arr() {
				if _, seen := byKind[i.Get("kind").Str()]; !seen {
					byKind[i.Get("kind").Str()] = i
				}
			}
			slack, pr, jira, gmail := byKind["slack"], byKind["pr_comment"], byKind["jira_update"], byKind["gmail"]
			Eq(t, slack.Get("id"), slackID)
			Eq(t, slack.Get("action"), "post")
			Eq(t, slack.Get("target"), "eng-reviews")
			Eq(t, slack.Get("body"), "can I get a review?")

			Eq(t, pr.Get("id"), prID)
			Eq(t, pr.Get("action"), "request_changes")
			Eq(t, pr.Get("target"), "https://github.com/acme/app/pull/3")
			// The group it is DECIDED with: a PR row is keyed on the pull request, a Jira row on its
			// task, and a send on nothing.
			Eq(t, pr.Get("group_key"), "pr:https://github.com/acme/app/pull/3")
			Eq(t, jira.Get("group_key"), fmt.Sprintf("task:%d", taskID))
			True(t, slack.Get("group_key").Null())
			True(t, gmail.Get("group_key").Null())

			Eq(t, jira.Get("id"), jiraID)
			Eq(t, jira.Get("action"), "comment")
			Eq(t, jira.Get("target"), "ABC-1")

			Eq(t, gmail.Get("id"), gmailID)
			Eq(t, gmail.Get("action"), "reply")
			Eq(t, gmail.Get("target"), "dana@example.com")
			Eq(t, gmail.Get("body"), "following up on the rollout")

			var stamps []float64
			for _, i := range items.Arr() {
				stamps = append(stamps, i.Get("created_at").Num())
			}
			True(t, sort.IsSorted(sort.Reverse(sort.Float64Slice(stamps))), "newest first")
			// Seeded in SECONDS; the wire is epoch MILLISECONDS.
			True(t, slack.Get("created_at").Num() > 1e12, "created_at is epoch ms")
		})

		t.Run("reports a null fire_at — approval-only, it never sends itself", func(t *testing.T) {
			id := outboundStatusSlack(t, taskID, "held", "pending", nil)
			row := outboundStatusRow(mine(runID), "slack", id)
			Eq(t, row.Get("status"), "pending")
			True(t, row.Get("fire_at").Null())
		})

		t.Run("converts a fire_at to epoch ms", func(t *testing.T) {
			fireAt := time.Now().Unix() + 600
			id := outboundStatusSlack(t, taskID, "counting down", "pending", fireAt)
			Eq(t, outboundStatusRow(mine(runID), "slack", id).Get("fire_at"), fireAt*1000)
		})

		t.Run("carries the resolved statuses back, failures with their reason", func(t *testing.T) {
			sentID := outboundStatusPr(t, taskID, "approved one", "comment", "sent")
			cancelledID := outboundStatusPr(t, taskID, "refused one", "comment", "cancelled")
			Exec(t, `UPDATE pr_comment SET status = 'failed', error = ? WHERE id = ?`, "gh: 422 unprocessable", cancelledID)
			items := mine(runID)
			Eq(t, outboundStatusRow(items, "pr_comment", sentID).Get("status"), "sent")
			failed := outboundStatusRow(items, "pr_comment", cancelledID)
			Eq(t, failed.Get("status"), "failed")
			Eq(t, failed.Get("error"), "gh: 422 unprocessable")
		})

		t.Run("is scoped to the calling task — one agent can't read another's queue", func(t *testing.T) {
			otherTask := SeedTask(t, "someone else's work").Get("id").Int()
			otherRun := outboundStatusRun(t, otherTask)
			outboundStatusSlack(t, otherTask, "not yours", "pending", nil)

			True(t, !mine(runID).Some(func(i V) bool { return i.Get("body").Str() == "not yours" }), "the other task's row is absent")
			theirs := mine(otherRun)
			Eq(t, theirs.Len(), 1)
			Eq(t, theirs.Get(0, "body"), "not yours")
		})

		t.Run("rejects a call it can't pin to a task", func(t *testing.T) {
			r := Do(t, "GET", "/api/v2/outbound", nil)
			Status(t, r, 400)
			Match(t, r.JSON.Get("error", "message").Str(), `resolve the calling task`)
		})

		// The task PAGE's read of the same rows: the page knows the id and nothing else, so it
		// addresses the task directly — and the two must answer with the same rows.
		t.Run("answers the same rows by task id", func(t *testing.T) {
			byRun := Get(t, fmt.Sprintf("/api/v2/outbound?run=%d", runID))
			byTask := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/outbound", taskID), nil)
			Status(t, byTask, 200)
			Eq(t, byTask.JSON, byRun)
		})

		t.Run("404s for a task that does not exist", func(t *testing.T) {
			Status(t, Do(t, "GET", "/api/v2/tasks/999999/outbound", nil), 404)
		})
	})

	// The USER's read of the same tables: everything still waiting, across every task. NOT scoped to a
	// task (an approval nobody can see is an agent parked forever), and ONLY `pending` rows.
	t.Run("GET /api/v2/outbound/pending", func(t *testing.T) {
		mineTask := SeedTask(t, "pending fixture").Get("id").Int()
		theirs := SeedTask(t, "another task's queue").Get("id").Int()

		t.Run("lists every task's pending rows, and carries the task they came from", func(t *testing.T) {
			a := outboundStatusSlack(t, mineTask, "waiting on you", "pending", nil)
			b := outboundStatusGmail(t, theirs, "also waiting", "pending")
			items := pending()
			slack, gmail := outboundStatusRow(items, "slack", a), outboundStatusRow(items, "gmail", b)
			True(t, !slack.Null(), "the first task's row")
			True(t, !gmail.Null(), "and the second's — this read has no task scope")
			Eq(t, slack.Get("task_id"), mineTask)
			Eq(t, gmail.Get("task_id"), theirs)
		})

		t.Run("leaves out everything already resolved", func(t *testing.T) {
			sent := outboundStatusSlack(t, mineTask, "already gone", "sent", nil)
			cancelled := outboundStatusPr(t, mineTask, "waved off", "comment", "cancelled")
			items := pending()
			True(t, outboundStatusRow(items, "slack", sent).Null())
			True(t, outboundStatusRow(items, "pr_comment", cancelled).Null())
			True(t, len(items.Filter(func(i V) bool { return i.Get("status").Str() != "pending" })) == 0)
		})

		// A `resolve` row posts a GraphQL node id and nothing else, so the READ half has to say which
		// review comment the user is calling dealt with.
		t.Run("a resolve row reads as its anchor and the comment it resolves", func(t *testing.T) {
			id := outboundStatusPr(t, mineTask, "PRRT_kwDOabc123", "resolve", "pending", "lib/pr_act.ts", 42, "@dana: extract this into a helper")
			bare := outboundStatusPr(t, mineTask, "PRRT_kwDOdef456", "resolve", "pending")
			items := pending()
			Eq(t, outboundStatusRow(items, "pr_comment", id).Get("body"), "lib/pr_act.ts:42\n@dana: extract this into a helper")
			// Queued before `quote` existed, and top-level: the id is still all there is.
			Eq(t, outboundStatusRow(items, "pr_comment", bare).Get("body"), "PRRT_kwDOdef456")
		})

		// A `reply` answers a thread that already exists, so the card has to show what is answered.
		t.Run("a reply row reads as the comment it answers, then the answer", func(t *testing.T) {
			id := outboundStatusPr(t, mineTask, "Fixed — it reads the cached handle now.", "reply", "pending", "lib/pr_act.ts", 42, "@dana: this leaks a handle")
			row := outboundStatusRow(pending(), "pr_comment", id)
			Eq(t, row.Get("body"), "Replying to lib/pr_act.ts:42 — @dana: this leaks a handle\n\nFixed — it reads the cached handle now.")
			Eq(t, row.Get("action"), "reply")
		})

		// The other half of the same union: what the user already decided.
		t.Run("the history is exactly what the pending read left out", func(t *testing.T) {
			failed := outboundStatusGmail(t, theirs, "bounced", "failed")
			waiting := outboundStatusJira(t, mineTask, "still queued")
			r := Do(t, "GET", "/api/v2/outbound/history", nil)
			Status(t, r, 200)
			items := r.JSON.Get("items")
			True(t, !outboundStatusRow(items, "gmail", failed).Null())
			True(t, outboundStatusRow(items, "jira_update", waiting).Null(), "a pending row belongs to the to-do list, never the log")
			True(t, len(items.Filter(func(i V) bool { return i.Get("status").Str() == "pending" })) == 0)
			Eq(t, outboundStatusRow(items, "gmail", failed).Get("task_id"), theirs)
		})
	})

	// POST /api/v2/outbound/cancel — the way an agent takes a queued row BACK. It reaches every
	// buffer, is scoped to the CALLING task, and only ever moves a row pending → cancelled (there is
	// no approve twin at all — a buffer whose filler can approve it is not a buffer).
	t.Run("POST /api/v2/outbound/cancel", func(t *testing.T) {
		taskID := SeedTask(t, "cancel fixture").Get("id").Int()
		runID := outboundStatusRun(t, taskID)
		otherRun := outboundStatusRun(t, SeedTask(t, "someone else's queue").Get("id").Int())
		cancel := func(run int64, body J) Res {
			return Do(t, "POST", fmt.Sprintf("/api/v2/outbound/cancel?run=%d", run), body)
		}

		t.Run("cancels a pending row in every buffer, and the row stays as the log", func(t *testing.T) {
			rows := map[string]int64{
				"slack":       outboundStatusSlack(t, taskID, "withdrawn", "pending", nil),
				"pr_comment":  outboundStatusPr(t, taskID, "my own bug, not theirs", "comment", "pending"),
				"jira_update": outboundStatusJira(t, taskID, "no longer true"),
				"gmail":       outboundStatusGmail(t, taskID, "replacing this", "pending"),
			}
			for kind, id := range rows {
				r := cancel(runID, J{"kind": kind, "id": id})
				Status(t, r, 200, kind)
				Eq(t, r.JSON.Get("status"), "cancelled")
				Eq(t, r.JSON.Get("kind"), kind)
				Eq(t, r.JSON.Get("id"), id)
			}
			after, waiting := mine(runID), pending()
			for kind, id := range rows {
				Eq(t, outboundStatusRow(after, kind, id).Get("status"), "cancelled", kind+" is cancelled, not gone")
				True(t, outboundStatusRow(waiting, kind, id).Null())
			}
		})

		t.Run("refuses a row that is no longer pending", func(t *testing.T) {
			id := outboundStatusSlack(t, taskID, "already gone", "sent", nil)
			r := cancel(runID, J{"kind": "slack", "id": id})
			Status(t, r, 409)
			Match(t, r.JSON.Get("error", "message").Str(), `already sent`)
		})

		t.Run("will not reach another task's queue", func(t *testing.T) {
			id := outboundStatusSlack(t, taskID, "not yours to cancel", "pending", nil)
			Status(t, cancel(otherRun, J{"kind": "slack", "id": id}), 404)
			True(t, !outboundStatusRow(pending(), "slack", id).Null(), "the row is untouched")
		})

		t.Run("rejects a call it can't pin to a task", func(t *testing.T) {
			r := Do(t, "POST", "/api/v2/outbound/cancel", J{"kind": "slack", "id": 1})
			Status(t, r, 400)
			Match(t, r.JSON.Get("error", "message").Str(), `resolve the calling task`)
		})

		t.Run("validates the body", func(t *testing.T) {
			Status(t, cancel(runID, J{"kind": "telegram", "id": 1}), 400)
		})
	})
}
