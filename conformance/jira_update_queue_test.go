//go:build conformance

package conformance_test

// The Jira update queue and its v2 routes: the task's queue listing, the "Update Jira" proposal,
// approve / cancel. Rows are seeded straight into the host DB, then the HTTP surface is driven. The
// one path deliberately NOT exercised is the proposal that calls a model — the host has no launcher
// to answer it — so what is pinned instead is the two guards in FRONT of that call (a local key, an
// unconfigured Jira), which refuse before asking. Approve IS reached: with no Jira configured the row
// lands `failed` saying so, which is the honest outcome and the retry path.

import (
	"fmt"
	"os"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// jiraUpdateQueueSeed writes a jira_update row; a pending one fires an hour out, so the per-minute
// sweep can't apply it under an assertion.
func jiraUpdateQueueSeed(t *testing.T, task V, kind, body, status string) int64 {
	t.Helper()
	now := time.Now().Unix()
	var fireAt any
	if status == "pending" {
		fireAt = now + 3600
	}
	return Exec(t, `INSERT INTO jira_update (task_id, jira_key, kind, body, context_hash, status, fire_at, created_at)
	                VALUES (?, ?, ?, ?, 'ctx', ?, ?, ?)`, task.Get("id").Int(), task.Get("jira_key").Str(), kind, body, status, fireAt, now)
}

// jiraUpdateQueueTask creates a task with an explicit Jira key, deleted when t ends.
func jiraUpdateQueueTask(t *testing.T, title, key string) V {
	t.Helper()
	task := API(t, "POST", "/api/v2/tasks", J{"title": title, "jira_key": key})
	t.Cleanup(func() { Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d", task.Get("id").Int()), nil) })
	return task
}

// jiraUpdateQueueRun is a TERMINAL agent_run so `?run=` resolves the calling task with no PTY: the
// route only reads task_id off it, while a 'running' row with nothing behind it is a state the host's
// live-session machinery would act on.
func jiraUpdateQueueRun(t *testing.T, taskID int64) int64 {
	t.Helper()
	return Exec(t, "INSERT INTO agent_run (task_id, status, ended_at) VALUES (?, 'completed', unixepoch())", taskID)
}

func jiraUpdateQueueList(t *testing.T, task V) V {
	t.Helper()
	return Get(t, fmt.Sprintf("/api/v2/tasks/%d/jira-updates", task.Get("id").Int())).Get("items")
}

func TestJiraUpdateQueue(t *testing.T) {
	pid := os.Getpid()
	key := func(prefix string, n int) string { return fmt.Sprintf("%s%d-%d", prefix, pid, n) }
	approve := func(id int64) Res { return Do(t, "POST", fmt.Sprintf("/api/v2/jira-updates/%d/approve", id), nil) }
	cancel := func(id int64) Res { return Do(t, "POST", fmt.Sprintf("/api/v2/jira-updates/%d/cancel", id), nil) }

	t.Run("jira update queue", func(t *testing.T) {
		local := SeedTask(t, "jira-update local")
		t.Cleanup(func() { Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d", local.Get("id").Int()), nil) })
		// A real-looking key, so the local-key guard is not what is being tested; the host has no Jira
		// credentials, so it short-circuits without a fetch.
		keyed := jiraUpdateQueueTask(t, "jira-update keyed", key("SBJU", 1))

		t.Run("lists nothing for a task with nothing queued, a local key included", func(t *testing.T) {
			r := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/jira-updates", local.Get("id").Int()), nil)
			Status(t, r, 200)
			Eq(t, r.JSON, J{"items": A{}})
		})

		t.Run("refuses to propose for a local key, and for an unconfigured Jira, before any model call", func(t *testing.T) {
			Match(t, local.Get("jira_key").Str(), `^SB-`)
			onLocal := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/jira-updates", local.Get("id").Int()), nil)
			Status(t, onLocal, 400)
			Match(t, onLocal.JSON.Get("error", "message").Str(), `local key`)

			onKeyed := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/jira-updates", keyed.Get("id").Int()), nil)
			Status(t, onKeyed, 400)
			Match(t, onKeyed.JSON.Get("error", "message").Str(), `not configured`)
		})

		t.Run("lists the task's pending and failed rows with epoch-ms fire_at, and never a sent one", func(t *testing.T) {
			pending := jiraUpdateQueueSeed(t, keyed, "comment", "Shipped it.", "pending")
			failed := jiraUpdateQueueSeed(t, keyed, "title", "Better title", "failed")
			jiraUpdateQueueSeed(t, keyed, "description", "Shipped it.", "sent")
			items := jiraUpdateQueueList(t, keyed)
			var got A
			for _, r := range items.Arr() {
				got = append(got, A{r.Get("id"), r.Get("kind"), r.Get("status")})
			}
			Eq(t, got, A{A{pending, "comment", "pending"}, A{failed, "title", "failed"}})
			row := items.Get(0)
			Eq(t, row.Get("task_id"), keyed.Get("id"))
			Eq(t, row.Get("jira_key"), keyed.Get("jira_key"))
			True(t, row.Get("fire_at").Num() > float64(time.Now().UnixMilli()+3000*1000), "fire_at is epoch MILLISECONDS")
			True(t, !row.Has("context_hash"), "the dedup hash is a host detail, not a wire field")
			// And the other task sees none of them.
			Eq(t, jiraUpdateQueueList(t, local), A{})
		})

		t.Run("approve applies now — with no Jira it lands failed saying so — and a failed row retries or cancels", func(t *testing.T) {
			id := jiraUpdateQueueSeed(t, keyed, "title", "Renamed", "pending")
			first := approve(id)
			Status(t, first, 200)
			Eq(t, first.JSON.Get("status"), "failed")
			Match(t, first.JSON.Get("error").Str(), `not configured`)
			True(t, first.JSON.Get("fire_at").Null())

			// A failed row is the retry path: approve is allowed again.
			retry := approve(id)
			Status(t, retry, 200)
			Eq(t, retry.JSON.Get("status"), "failed")

			// Cancel drops it; a cancelled row is a conflict for both verbs.
			c := cancel(id)
			Status(t, c, 200)
			Eq(t, c.JSON.Get("status"), "cancelled")
			Status(t, cancel(id), 409)
			Status(t, approve(id), 409)

			// And it has left the task's list.
			True(t, jiraUpdateQueueList(t, keyed).ByID(id).Null())
		})

		t.Run("404s an unknown id", func(t *testing.T) {
			Status(t, approve(999999), 404)
			Status(t, cancel(999999), 404)
		})

		t.Run("jira propose — the agent's queue door", func(t *testing.T) {
			epic := jiraUpdateQueueTask(t, "Platform hardening", key("SBEP", 1))
			// A task the board reads as a Jira EPIC.
			Exec(t, "UPDATE task SET jira_issue_type = 'Epic' WHERE id = ?", epic.Get("id").Int())
			ticket := jiraUpdateQueueTask(t, "a historical ticket", key("SBEP", 2))
			runID := jiraUpdateQueueRun(t, ticket.Get("id").Int())
			propose := func(payload J) Res { return Do(t, "POST", fmt.Sprintf("/api/v2/jira/propose?run=%d", runID), payload) }
			epicKey, ticketKey := epic.Get("jira_key").Str(), ticket.Get("jira_key").Str()

			t.Run("serves the epics a parent may name, and only epics", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/jira/epics", nil)
				Status(t, r, 200)
				keys := r.JSON.Get("items")
				has := func(k string) bool { return keys.Some(func(e V) bool { return e.Get("key").Str() == k }) }
				True(t, has(epicKey), "the seeded epic is listed")
				True(t, !has(ticketKey), "an ordinary ticket is not an epic")
			})

			t.Run("refuses a parent that is not an epic on this board", func(t *testing.T) {
				r := propose(J{"kind": "parent", "body": "ABC-999999"})
				Status(t, r, 400)
				Match(t, r.JSON.Get("error", "message").Str(), `not an epic`)
			})

			t.Run("queues a parent naming a real epic, against the calling task's own issue", func(t *testing.T) {
				r := propose(J{"kind": "parent", "body": epicKey})
				Status(t, r, 200)
				Eq(t, r.JSON.Get("queued"), true)
				Eq(t, r.JSON.Get("duplicate"), false)
				Eq(t, r.JSON.Get("kind"), "parent")
				Eq(t, r.JSON.Get("jira_key"), ticketKey, "the row targets the CALLING task")

				// The same proposal again is the same row, not a second one.
				again := propose(J{"kind": "parent", "body": epicKey})
				Status(t, again, 200)
				Eq(t, again.JSON.Get("duplicate"), true)
				Eq(t, again.JSON.Get("id"), r.JSON.Get("id"))
			})

			t.Run("targets another issue when jira_key names one, still filed under the calling task", func(t *testing.T) {
				r := propose(J{"kind": "comment", "body": "Blocked on this — see the linked PR.", "jira_key": "ABC-424242"})
				Status(t, r, 200)
				Eq(t, r.JSON.Get("jira_key"), "ABC-424242", "the row targets the NAMED issue")

				// On the ASKING task's queue — that page is where it is approved.
				row := jiraUpdateQueueList(t, ticket).ByID(r.JSON.Get("id"))
				True(t, !row.Null())
				Eq(t, row.Get("jira_key"), "ABC-424242")

				bad := propose(J{"kind": "comment", "body": "x", "jira_key": "not a key"})
				Status(t, bad, 400)
				Match(t, bad.JSON.Get("error", "message").Str(), `not a Jira issue key`)
				loc := propose(J{"kind": "comment", "body": "x", "jira_key": "SB-12"})
				Status(t, loc, 400)
				Match(t, loc.JSON.Get("error", "message").Str(), `local SB- key`)
			})

			t.Run("refuses a new issue with no epic, and one with no summary", func(t *testing.T) {
				noEpic := propose(J{"kind": "create", "body": "Fix the thing", "parent": "ABC-999999"})
				Status(t, noEpic, 400)
				Match(t, noEpic.JSON.Get("error", "message").Str(), `not an epic`)

				noParent := propose(J{"kind": "create", "body": "Fix the thing"})
				Status(t, noParent, 400)
				Match(t, noParent.JSON.Get("error", "message").Str(), `epic key`)
			})

			t.Run("queues a new issue under the epic it names, not under the calling ticket", func(t *testing.T) {
				r := propose(J{"kind": "create", "parent": epicKey, "body": "Backfill the staging validator\n\nThe scope, as found in the PRs."})
				Status(t, r, 200)
				Eq(t, r.JSON.Get("kind"), "create")
				Eq(t, r.JSON.Get("jira_key"), epicKey, "a create targets its EPIC, not the caller")

				// It is on the calling task's queue — every change stays task-associated.
				items := jiraUpdateQueueList(t, ticket)
				True(t, items.Some(func(r V) bool { return r.Get("kind").Str() == "create" }))
				True(t, items.Some(func(r V) bool { return r.Get("kind").Str() == "parent" }))
			})

			t.Run("moves a ticket's status only when no card is working it", func(t *testing.T) {
				setColumn := func(taskID int64, column string) {
					Exec(t, "UPDATE task SET column_id = ? WHERE id = ?", column, taskID)
				}
				worked := jiraUpdateQueueTask(t, "a card being worked", key("SBST", 1))
				workedID, workedKey := worked.Get("id").Int(), worked.Get("jira_key").Str()

				// A ticket no card tracks is free to move.
				untracked := propose(J{"kind": "status", "body": "Done", "jira_key": "ABC-515151"})
				Status(t, untracked, 200)
				Eq(t, untracked.JSON.Get("kind"), "status")

				// A card in a working column owns its ticket's status.
				setColumn(workedID, "in_progress")
				busy := propose(J{"kind": "status", "body": "Done", "jira_key": workedKey})
				Status(t, busy, 400)
				Match(t, busy.JSON.Get("error", "message").Str(), `being worked on.*In Progress`)

				// Parked in Backlog / Obsolete / Done, it may move.
				for _, column := range []string{"backlog", "obsolete", "done"} {
					setColumn(workedID, column)
					Status(t, propose(J{"kind": "status", "body": "To " + column, "jira_key": workedKey}), 200, column)
				}

				// Re-checked at apply: the card was started while the row sat pending.
				queued := propose(J{"kind": "status", "body": "Won't Do", "jira_key": workedKey})
				Status(t, queued, 200)
				setColumn(workedID, "in_review")
				applied := approve(queued.JSON.Get("id").Int())
				Status(t, applied, 200)
				Eq(t, applied.JSON.Get("status"), "failed")
				Match(t, applied.JSON.Get("error").Str(), `being worked on.*In Review`)
			})

			t.Run("approves a whole ticket in one call, in kind order", func(t *testing.T) {
				// Queue a second ticket's worth so the bulk route is scoped, not global.
				other := jiraUpdateQueueTask(t, "a bystander", key("SBEP", 3))
				otherRun := jiraUpdateQueueRun(t, other.Get("id").Int())
				Do(t, "POST", fmt.Sprintf("/api/v2/jira/propose?run=%d", otherRun), J{"kind": "comment", "body": "leave me alone"})

				before := jiraUpdateQueueList(t, ticket)
				True(t, before.Len() >= 2, "the ticket has several queued rows")

				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/jira-updates/approve", ticket.Get("id").Int()), nil)
				Status(t, r, 200)
				// No Jira configured, so every row lands `failed` saying so — which is the honest
				// outcome AND proves each one was attempted.
				Eq(t, r.JSON.Get("applied").Int()+r.JSON.Get("failed").Int(), before.Len())

				// The bystander ticket is untouched: this is a PER-TICKET decision.
				bystander := jiraUpdateQueueList(t, other)
				Eq(t, bystander.Len(), 1)
				Eq(t, bystander.Get(0, "status"), "pending")
			})

			t.Run("cancels a whole ticket in one call", func(t *testing.T) {
				Status(t, propose(J{"kind": "comment", "body": "a fresh one to reject"}), 200)
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/jira-updates/cancel", ticket.Get("id").Int()), nil)
				Status(t, r, 200)
				True(t, r.JSON.Get("cancelled").Num() >= 1, r.Text)
				// Nothing actionable is left on the ticket.
				Eq(t, jiraUpdateQueueList(t, ticket), A{})
			})

			t.Run("refuses a proposal from outside any task session", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/jira/propose", J{"kind": "comment", "body": "from nowhere"})
				Status(t, r, 400)
				Match(t, r.JSON.Get("error", "message").Str(), `no calling task`)
			})
		})
	})

	// The bulk action: approve every queued change on tickets nobody will review. What is pinned is
	// the GATE, because bulk is the one approval with no reader: a reason is required, `preview`
	// counts without touching anything, and "closed" is `done_at` — not `updated_at`, which the Jira
	// sync rewrites on every pass.
	t.Run("bulk approve — tickets closed long enough that nobody reviews them", func(t *testing.T) {
		closeTask := func(task V, days int) {
			Exec(t, `UPDATE task SET column_id = 'done', done_at = unixepoch() - ? * 86400, updated_at = unixepoch() WHERE id = ?`, days, task.Get("id").Int())
		}
		old := jiraUpdateQueueTask(t, "closed long ago", key("SBBK", 1))
		fresh := jiraUpdateQueueTask(t, "closed yesterday", key("SBBK", 2))
		jiraUpdateQueueSeed(t, old, "comment", "old work", "pending")
		jiraUpdateQueueSeed(t, fresh, "comment", "recent work", "pending")
		closeTask(old, 90)
		closeTask(fresh, 1)
		approveClosed := func(body J) Res { return Do(t, "POST", "/api/v2/jira-updates/approve-closed", body) }

		t.Run("previews only the tickets closed long enough, and touches nothing", func(t *testing.T) {
			r := approveClosed(J{"days": 30, "preview": true})
			Status(t, r, 200)
			Eq(t, r.JSON.Get("preview"), true)
			True(t, r.JSON.Get("tickets").Num() >= 1, r.Text)
			Eq(t, r.JSON.Get("applied"), 0, "a preview applies nothing")

			// The recently-closed ticket still has its row.
			still := jiraUpdateQueueList(t, fresh)
			Eq(t, still.Len(), 1)
			Eq(t, still.Get(0, "status"), "pending")
		})

		t.Run("refuses to run without a reason", func(t *testing.T) {
			r := approveClosed(J{"days": 30})
			Status(t, r, 400)
			Match(t, r.JSON.Get("error", "message").Str(), `reason`)
			// And nothing moved.
			Eq(t, jiraUpdateQueueList(t, old).Get(0, "status"), "pending")
		})

		t.Run("leaves a recently-closed ticket alone when it runs", func(t *testing.T) {
			r := approveClosed(J{"days": 30, "reason": "history nobody will review"})
			Status(t, r, 200)
			Eq(t, r.JSON.Get("preview"), false)
			// No Jira ⇒ each attempt lands `failed`, which still proves it was ATTEMPTED.
			Eq(t, r.JSON.Get("applied").Int()+r.JSON.Get("failed").Int(), r.JSON.Get("rows"))

			fresher := jiraUpdateQueueList(t, fresh)
			Eq(t, fresher.Len(), 1, "the recent ticket was out of scope")
			Eq(t, fresher.Get(0, "status"), "pending")
		})
	})

	// The bulk approval as a ROW: the ASK is an ordinary `jira_update` row on the task that is doing
	// the grooming, and therefore on Focus, in Approvals and on that task's page with every other
	// approval. It writes nothing to Jira itself.
	t.Run("bulk approve as an approval row — the ask itself is reviewed", func(t *testing.T) {
		// A LOCAL key on purpose: the grooming task is a StackBoard card, and the SB- guard that
		// refuses every other kind must not refuse this one.
		asker := jiraUpdateQueueTask(t, "Groom all previous tasks", "SB-999")
		runID := jiraUpdateQueueRun(t, asker.Get("id").Int())
		propose := func(payload J) Res { return Do(t, "POST", fmt.Sprintf("/api/v2/jira/propose?run=%d", runID), payload) }
		buried := jiraUpdateQueueTask(t, "closed last spring", key("SBRW", 1))
		jiraUpdateQueueSeed(t, buried, "comment", "what shipped", "pending")
		Exec(t, `UPDATE task SET column_id = 'done', done_at = unixepoch() - 200 * 86400 WHERE id = ?`, buried.Get("id").Int())

		t.Run("refuses a scope with no day window and a scope with no reason", func(t *testing.T) {
			noWindow := propose(J{"kind": "bulk_approve", "body": "Everything old\nnobody reviews it"})
			Status(t, noWindow, 400)
			Match(t, noWindow.JSON.Get("error", "message").Str(), `day window`)

			noReason := propose(J{"kind": "bulk_approve", "body": "Closed 30+ days"})
			Status(t, noReason, 400)
			Match(t, noReason.JSON.Get("error", "message").Str(), `reason`)
		})

		t.Run("queues on the grooming task's own local key, where every other kind is refused", func(t *testing.T) {
			refused := propose(J{"kind": "comment", "body": "an ordinary comment"})
			Status(t, refused, 400, "a comment on an SB- key is still refused")
			Match(t, refused.JSON.Get("error", "message").Str(), `SB-`)

			r := propose(J{"kind": "bulk_approve", "body": "Closed 30+ days — 1 ticket\nNobody is going to review a ticket that closed last spring."})
			Status(t, r, 200)
			Eq(t, r.JSON.Get("queued"), true)
			Eq(t, r.JSON.Get("kind"), "bulk_approve")
			Eq(t, r.JSON.Get("jira_key"), "SB-999")

			// And it is on the asking task's page like any other approval.
			list := jiraUpdateQueueList(t, asker)
			Eq(t, list.Len(), 1)
			Eq(t, list.Get(0, "kind"), "bulk_approve")
			Eq(t, list.Get(0, "status"), "pending")
		})

		t.Run("is never its own candidate — the ask cannot approve itself", func(t *testing.T) {
			r := Do(t, "POST", "/api/v2/jira-updates/approve-closed", J{"days": 30, "preview": true})
			Eq(t, jiraUpdateQueueList(t, asker).Len(), 1, "the ask is still queued")
			// The asking task is not done, and a bulk row is excluded whatever column it sits in — so
			// the ask is in nobody's scope, its own included.
			True(t, r.JSON.Get("tickets").Num() >= 1, r.Text)
			True(t, !r.JSON.Get("taskIds").Some(func(id V) bool { return id.Is(asker.Get("id")) }))
		})

		t.Run("approving the ask runs the sweep — and says so honestly when Jira refuses", func(t *testing.T) {
			askID := jiraUpdateQueueList(t, asker).Get(0, "id").Int()
			r := approve(askID)
			Status(t, r, 200)
			// No Jira ⇒ every swept row fails, so the ask reports the failure rather than reading
			// `sent` over writes that never happened.
			Eq(t, r.JSON.Get("status"), "failed")
			Match(t, r.JSON.Get("error").Str(), `failed`)

			// The buried ticket WAS attempted: it is no longer pending.
			Eq(t, jiraUpdateQueueList(t, buried).Get(0, "status"), "failed", "the closed ticket's row was swept")
		})
	})
}
