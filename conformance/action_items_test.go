//go:build conformance

package conformance_test

// Action items + their v2 routes: the propose_action_items hook, the listing, accept, done and
// dismiss.
//
// A live run seeded through the daemon drives the MCP hook (`POST /api/v2/action-items?run=`),
// Slack-sourced rows are seeded straight into the throwaway host DB (the one-shot that would propose
// them needs an LLM), and the HTTP surface is asserted on top.
//
// What is deliberately NOT exercised: an accept that SPAWNS — a `task` or a `reply` with a repo wakes
// a real `claude`, a `review_pr` launches the reviewer. Every accept below is repo-less, which the host
// answers with the task and its staged kickoff and no session, and that is every state change the
// routes own without a process behind it.

import (
	"fmt"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// actionItemsConversation writes a Slack conversation the feed would have stored — a DM awaiting a
// reply — and returns its id.
func actionItemsConversation(t *testing.T) int64 {
	t.Helper()
	now := time.Now().Unix()
	return Exec(t, `INSERT INTO slack_activity
	     (dedup_key, kind, channel, channel_name, author, author_name, text, permalink, ts, thread_ts, created_at, messages)
	   VALUES (?, 'dm', 'D1', NULL, 'U2', 'Alice', 'can you look at the retry?', 'https://acme.slack.com/archives/D1/p1', '1700000000.000100', NULL, ?, ?)`,
		Uniq(fmt.Sprintf("dm:D1:%d:", now)), now,
		Of(A{J{"author": "U2", "authorName": "Alice", "authorAvatar": nil, "text": "can you look at the retry?", "ts": "1700000000.000100"}}).String())
}

// actionItemsRow is a proposed row as the Slack one-shot would have written it. Status + ResolvedAt +
// TaskID seed an already-settled round, which is what a re-review arrives on top of.
type actionItemsRow struct {
	Kind, Title, Detail, Source, SourceRef, PrURL, Status string
	ResolvedAt, TaskID                                    int64
}

func actionItemsSeed(t *testing.T, r actionItemsRow) int64 {
	t.Helper()
	if r.Source == "" {
		r.Source = "slack"
	}
	if r.Status == "" {
		r.Status = "pending"
	}
	var pr any
	if r.PrURL != "" {
		pr = r.PrURL
	}
	return Exec(t, `INSERT INTO action_item (kind, title, detail, source, source_ref, source_link, pr_url, status, resolved_at, task_id)
	   VALUES (?, ?, ?, ?, ?, 'https://acme.slack.com/archives/D1/p1', ?, ?, ?, ?)`,
		r.Kind, r.Title, r.Detail, r.Source, r.SourceRef, pr, r.Status, actionItemsNull(r.ResolvedAt), actionItemsNull(r.TaskID))
}

func actionItemsNull(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}

// actionItemsPendingSends is the ids of the pending Slack sends. A plain count over the table is a
// claim about the whole shared host; only sends ADDED since a snapshot are this test's.
func actionItemsPendingSends(t *testing.T) map[float64]bool {
	t.Helper()
	ids := map[float64]bool{}
	for _, r := range Query(t, "SELECT id FROM slack_sent WHERE status = 'pending'").Arr() {
		ids[r.Get("id").Num()] = true
	}
	return ids
}

func actionItemsAddedSince(t *testing.T, before map[float64]bool) []float64 {
	t.Helper()
	var out []float64
	for id := range actionItemsPendingSends(t) {
		if !before[id] {
			out = append(out, id)
		}
	}
	return out
}

func actionItemsList(t *testing.T) V { t.Helper(); return Get(t, "/api/v2/action-items").Get("items") }

func TestActionItems(t *testing.T) {
	task := SeedTask(t, "Action items fixture")
	taskID := task.Get("id").Int()
	runID, _ := SeedRun(t, taskID, "")
	propose := func(t *testing.T, items A) Res {
		t.Helper()
		return Do(t, "POST", fmt.Sprintf("/api/v2/action-items?run=%d", runID), J{"items": items})
	}
	post := func(t *testing.T, verb string, id int64) Res {
		t.Helper()
		return Do(t, "POST", fmt.Sprintf("/api/v2/action-items/%d/%s", id, verb), nil)
	}
	patch := func(t *testing.T, id int64, body J) Res {
		t.Helper()
		return Do(t, "PATCH", fmt.Sprintf("/api/v2/action-items/%d", id), body)
	}
	prURLs := func(items V) []string {
		out := []string{}
		for _, r := range items.Arr() {
			out = append(out, r.Get("pr_url").Str())
		}
		return out
	}

	t.Run("action items", func(t *testing.T) {
		t.Run("the propose hook", func(t *testing.T) {
			t.Run("refuses a call it cannot pin to a session", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/action-items", J{"items": A{J{"kind": "other", "title": "x"}}})
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			t.Run("files a session's proposals against its task, repo names resolved, review_pr without a url kept as other", func(t *testing.T) {
				r := propose(t, A{
					J{"kind": "task", "title": "Add retry to the sync", "detail": "429s go unretried", "repo": "no-such-repo"},
					J{"kind": "review_pr", "title": "Look at the retry PR"},
					J{"kind": "review_pr", "title": "Look at #9", "pr_url": "https://github.com/acme/app/pull/9"},
				})
				Status(t, r, 200)
				items := r.JSON.Get("items")
				Eq(t, items.Len(), 3)
				for _, row := range items.Arr() {
					Eq(t, row.Get("source"), "session")
					Eq(t, row.Get("source_ref"), fmt.Sprint(taskID))
					Eq(t, row.Get("status"), "pending")
					Eq(t, row.Get("created_at").Type(), "number")
				}
				Eq(t, items.Get(0, "repo_id"), nil, "an unknown repo name resolves to no repo")
				Eq(t, items.Get(1, "kind"), "other", "a review with no PR is not a review")
				Eq(t, items.Get(2, "kind"), "review_pr")
				Eq(t, items.Get(2, "pr_url"), "https://github.com/acme/app/pull/9")
			})

			t.Run("does not double up a title the source already carries, and an empty list is fine", func(t *testing.T) {
				again := propose(t, A{J{"kind": "task", "title": "add retry to the sync"}})
				Eq(t, again.Status, 200)
				Eq(t, again.JSON.Get("items"), A{})
				empty := propose(t, A{})
				Eq(t, empty.Status, 200)
				Eq(t, empty.JSON.Get("items"), A{})
			})

			t.Run("proposes a PR over ONCE, across sources", func(t *testing.T) {
				// A Slack thread already asked for this PR; a session proposing it under its own
				// source_ref must not add a second row — the title gate cannot see across source_refs,
				// which is how one PR got two items.
				actionItemsSeed(t, actionItemsRow{Kind: "review_pr", Title: "Review it", SourceRef: "9001", PrURL: "https://github.com/acme/other/pull/42"})
				r := propose(t, A{
					// Same PR, different wording and different owner CASE — still skipped.
					J{"kind": "review_pr", "title": "Review PR #42 in other", "pr_url": "https://github.com/ACME/other/pull/42"},
					J{"kind": "review_pr", "title": "Review #43", "pr_url": "https://github.com/acme/other/pull/43"},
				})
				Status(t, r, 200)
				Eq(t, prURLs(r.JSON.Get("items")), []string{"https://github.com/acme/other/pull/43"})
			})

			t.Run("LINKS the folded source to the item it was deduped into", func(t *testing.T) {
				// Dropping the proposal left the thread looking like one nothing was ever proposed from —
				// the Slack page resolves its "Open action item" button through (source, source_ref).
				url := "https://github.com/acme/other/pull/88"
				kept := actionItemsSeed(t, actionItemsRow{Kind: "review_pr", Title: "Review 88", SourceRef: "9200", PrURL: url})
				r := propose(t, A{J{"kind": "review_pr", "title": "Approve #88", "pr_url": url}})
				Status(t, r, 200)
				Eq(t, r.JSON.Get("items"), A{}, "no duplicate row")
				Eq(t, actionItemsList(t).ByID(kept).Get("links"), A{J{"source": "session", "source_ref": fmt.Sprint(taskID)}})
				// And the folded source counts as asked, so it is not re-proposed over.
				again := propose(t, A{J{"kind": "review_pr", "title": "Approve #88 again", "pr_url": url}})
				Eq(t, again.JSON.Get("items"), A{})
				Eq(t, actionItemsList(t).ByID(kept).Get("links").Len(), 1, "linking twice writes one row")
			})

			t.Run("re-proposes a PR whose round is OVER, carrying the earlier review", func(t *testing.T) {
				// A teammate asking again after you reviewed is new work, not a duplicate. The new row
				// carries the settled row's task so the review that read the PR the first time is one
				// click away, and accept sends THAT session back instead of spawning a second reviewer.
				url := "https://github.com/acme/other/pull/6726"
				earlier := actionItemsSeed(t, actionItemsRow{Kind: "review_pr", Title: "Review PR #6726", SourceRef: "9300", PrURL: url,
					Status: "accepted", ResolvedAt: time.Now().Unix() - 3600, TaskID: taskID})
				r := propose(t, A{J{"kind": "review_pr", "title": "Re-review PR #6726", "pr_url": url}})
				Status(t, r, 200)
				Eq(t, prURLs(r.JSON.Get("items")), []string{url}, "a settled round does not suppress a later ask")
				Eq(t, r.JSON.Get("items", 0, "task_id"), taskID, "links back to the earlier review")
				Ne(t, r.JSON.Get("items", 0, "id"), earlier)
			})

			t.Run("stamps the reviewer already OPEN on a PR, with no earlier item to inherit from", func(t *testing.T) {
				// A review started from the PRs page leaves no action item behind; the item now carries
				// that task from birth — a task_tracking_pr row and a latest run of role `pr_review`,
				// the way POST /api/v2/prs/review leaves one.
				url := "https://github.com/acme/other/pull/6747"
				reviewer := SeedTask(t, "Review: acme/other#6747").Get("id").Int()
				Exec(t, "INSERT INTO agent_run (task_id, role) VALUES (?, 'pr_review')", reviewer)
				Exec(t, "INSERT OR IGNORE INTO task_tracking_pr (task_id, url) VALUES (?, ?)", reviewer, url)
				r := propose(t, A{J{"kind": "review_pr", "title": "Review PR #6747", "pr_url": url + "/files"}})
				Status(t, r, 200)
				Eq(t, r.JSON.Get("items", 0, "status"), "pending")
				Eq(t, r.JSON.Get("items", 0, "task_id"), reviewer, "the open reviewer, url canonicalised")
			})

			t.Run("still folds an ask that PREDATES the round it duplicates", func(t *testing.T) {
				// The carve-out above is about asking AGAIN, not about asking late: a second thread that
				// was already open when the user accepted is the duplicate the gate exists for.
				url := "https://github.com/acme/other/pull/6727"
				kept := actionItemsSeed(t, actionItemsRow{Kind: "review_pr", Title: "Review PR #6727", SourceRef: "9400", PrURL: url,
					Status: "accepted", ResolvedAt: time.Now().Unix() + 3600})
				r := propose(t, A{J{"kind": "review_pr", "title": "Please look at #6727", "pr_url": url}})
				Eq(t, r.JSON.Get("items"), A{}, "folded, not re-proposed")
				Eq(t, actionItemsList(t).ByID(kept).Get("links").Len(), 1, "folded sources are still linked")
			})

			t.Run("re-proposes a PR whose only row was DISMISSED", func(t *testing.T) {
				// Dismissing says "not this ask", not "never this PR". pending/accepted/done still
				// suppress — those are rows the user acted on.
				url := "https://github.com/acme/other/pull/77"
				seeded := actionItemsSeed(t, actionItemsRow{Kind: "review_pr", Title: "Team: add metrics", SourceRef: "9100", PrURL: url})
				Eq(t, post(t, "dismiss", seeded).JSON.Get("status"), "dismissed")
				r := propose(t, A{J{"kind": "review_pr", "title": "Approve PR #77", "pr_url": url}})
				Status(t, r, 200)
				Eq(t, prURLs(r.JSON.Get("items")), []string{url})
			})
		})

		t.Run("the list", func(t *testing.T) {
			t.Run("serves pending rows, newest first, with the resolved ones behind them", func(t *testing.T) {
				list := actionItemsList(t)
				pending := list.Filter(func(r V) bool { return r.Get("status").Str() == "pending" })
				True(t, len(pending) >= 3)
				for i := 1; i < len(pending); i++ {
					True(t, pending[i-1].Get("id").Num() > pending[i].Get("id").Num(), "pending rows are newest first")
				}
				seenResolved := false
				for _, r := range list.Arr() {
					if r.Get("status").Str() != "pending" {
						seenResolved = true
					} else {
						True(t, !seenResolved, "resolved rows come after every pending one")
					}
				}
			})
		})

		t.Run("accept", func(t *testing.T) {
			t.Run("a repo-less task becomes a board task with the brief as its pastebin, and nothing spawns", func(t *testing.T) {
				item := actionItemsList(t).Find(func(r V) bool { return r.Get("title").Str() == "Add retry to the sync" })
				r := post(t, "accept", item.Get("id").Int())
				Status(t, r, 200)
				Eq(t, r.JSON.Get("status"), "accepted")
				Eq(t, r.JSON.Get("task_id").Type(), "number")
				Eq(t, r.JSON.Get("resolved_at").Type(), "number")
				created := Get(t, fmt.Sprintf("/api/v2/tasks/%d", r.JSON.Get("task_id").Int()))
				Eq(t, created.Get("title"), "Add retry to the sync")
				Eq(t, created.Get("column_id"), "backlog", "no repo ⇒ not started")
				Match(t, Get(t, fmt.Sprintf("/api/v2/tasks/%d/pastebin", r.JSON.Get("task_id").Int())).Get("content").Str(), `429s go unretried`)
			})

			t.Run("a reply puts an agent on the thread — a task with the thread staged, nothing sent", func(t *testing.T) {
				// The item's `detail` is the one-shot's read of the ASK, not a message: queueing it
				// verbatim is what posted a description at the person who asked. Accept now spawns the
				// reply agent, whose own draft goes through the send queue later.
				convo := actionItemsConversation(t)
				id := actionItemsSeed(t, actionItemsRow{Kind: "reply", Title: "Answer Alice",
					Detail: "Alice asked whether the retry is in — she needs to know before the release.", SourceRef: fmt.Sprint(convo)})
				before := actionItemsPendingSends(t)
				r := post(t, "accept", id)
				Status(t, r, 200)
				Eq(t, r.JSON.Get("status"), "accepted")
				Eq(t, r.JSON.Get("task_id").Type(), "number", "the reply agent's task")
				Eq(t, len(actionItemsAddedSince(t, before)), 0, "the agent writes the reply, not the item")
				created := Get(t, fmt.Sprintf("/api/v2/tasks/%d", r.JSON.Get("task_id").Int()))
				Eq(t, created.Get("title"), "Answer Alice")
				Eq(t, created.Get("column_id"), "backlog", "no repo ⇒ nowhere to spawn; left for Start")
				// The kickoff is staged for that session: the thread, the ask, and the address
				// slack_post has to be given.
				messages := Get(t, fmt.Sprintf("/api/v2/tasks/%d/queue", r.JSON.Get("task_id").Int())).Get("messages")
				Eq(t, messages.Len(), 1)
				m := messages.Get(0).Str()
				Match(t, m, `Answer Alice`)
				Match(t, m, "channel `D1`")
				Match(t, m, `can you look at the retry\?`, "the conversation itself")
				Match(t, m, `before the release`, "the item's brief, as context")
			})

			t.Run("a message-keyed Slack ref still resolves its conversation", func(t *testing.T) {
				// The one-shot writes '<conversation>:<message ts>' so the Slack page can hang its button
				// on the one message that asks — every reader of the ref must still find the thread.
				convo := actionItemsConversation(t)
				id := actionItemsSeed(t, actionItemsRow{Kind: "reply", Title: "Answer Alice, from message 1", Detail: "Looking now.",
					SourceRef: fmt.Sprintf("%d:1700000000.000100", convo)})
				r := post(t, "accept", id)
				Status(t, r, 200)
				messages := Get(t, fmt.Sprintf("/api/v2/tasks/%d/queue", r.JSON.Get("task_id").Int())).Get("messages")
				Match(t, messages.Get(0).Str(), "channel `D1`", "the thread behind the message ref")
			})

			t.Run("a reply whose conversation is gone stays pending with the reason", func(t *testing.T) {
				id := actionItemsSeed(t, actionItemsRow{Kind: "reply", Title: "Ghost", Detail: "hi", SourceRef: "999999"})
				r := post(t, "accept", id)
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
				Eq(t, actionItemsList(t).ByID(id).Get("status"), "pending")
			})

			t.Run("`other` is a tick, and a second accept is a conflict", func(t *testing.T) {
				id := actionItemsSeed(t, actionItemsRow{Kind: "other", Title: "Book the room", SourceRef: "1"})
				first := post(t, "accept", id)
				Eq(t, first.Status, 200)
				Eq(t, first.JSON.Get("status"), "accepted")
				Eq(t, first.JSON.Get("task_id"), nil)
				second := post(t, "accept", id)
				Eq(t, second.Status, 409)
				Eq(t, second.JSON.Get("error", "code"), "conflict")
			})
		})

		t.Run("change kind", func(t *testing.T) {
			t.Run("a pending reply re-kinded as a task is accepted as one: a board task, nothing sent to Slack", func(t *testing.T) {
				convo := actionItemsConversation(t)
				id := actionItemsSeed(t, actionItemsRow{Kind: "reply", Title: "File the retry fix", Detail: "On it.", SourceRef: fmt.Sprint(convo)})
				patched := patch(t, id, J{"kind": "task"})
				Status(t, patched, 200)
				Eq(t, patched.JSON.Get("kind"), "task")
				Eq(t, patched.JSON.Get("status"), "pending")
				before := actionItemsPendingSends(t)
				r := post(t, "accept", id)
				Status(t, r, 200)
				Eq(t, r.JSON.Get("task_id").Type(), "number")
				Eq(t, len(actionItemsAddedSince(t, before)), 0, "a task, not a reply: nothing queued")
				Eq(t, Get(t, fmt.Sprintf("/api/v2/tasks/%d", r.JSON.Get("task_id").Int())).Get("title"), "File the retry fix")
				// Settled rows are settled: the kind is no longer the user's to change.
				Eq(t, patch(t, id, J{"kind": "reply"}).Status, 409)
			})
		})

		// The same three gestures for an item with no thread behind it: the link goes on the ITEM, and
		// the AI's guess is asked of the item's brief.
		t.Run("linking an item that has no Slack thread", func(t *testing.T) {
			t.Run("`task_id` on the item closes it as accepted, exactly as the thread's link does", func(t *testing.T) {
				id := actionItemsSeed(t, actionItemsRow{Kind: "task", Title: "Build the code-base scanner",
					Detail: "Weekly cron that files findings as issues.", Source: "meet", SourceRef: "aya-ubnt-iin-2026-11-03T14-02-43"})
				r := patch(t, id, J{"task_id": taskID})
				Status(t, r, 200)
				Eq(t, r.JSON.Get("status"), "accepted")
				Eq(t, r.JSON.Get("task_id"), taskID)
				Eq(t, r.JSON.Get("resolved_at").Type(), "number")
				// Settled is settled — the same 409 the kind edit gets.
				Eq(t, patch(t, id, J{"task_id": taskID}).Status, 409)
			})

			t.Run("an empty patch is a 400, not a silent no-op", func(t *testing.T) {
				id := actionItemsSeed(t, actionItemsRow{Kind: "task", Title: "Nothing to change", SourceRef: "3"})
				r := patch(t, id, J{})
				Status(t, r, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			// `link-suggestion` spawns a real one-shot on its happy path. What IS deterministic is that
			// it resolves the ITEM first and refuses a missing one before doing any of that: a
			// regression moving the lookup after the agent call would hang the suite rather than 404.
			t.Run("404s a link suggestion for an item that does not exist", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/action-items/99999999/link-suggestion", nil)
				Status(t, r, 404)
				Eq(t, r.JSON.Get("error", "code"), "not_found")
				Match(t, r.JSON.Get("error", "message").Str(), `action item 99999999`)
			})
		})

		t.Run("the Slack thread's own task buttons", func(t *testing.T) {
			linkThread := func(t *testing.T, convo int64, body J) {
				t.Helper()
				Status(t, Do(t, "PATCH", fmt.Sprintf("/api/v2/slack/conversations/%d", convo), body), 200)
			}

			t.Run("a pending `task` closes as accepted when its thread is linked to a task", func(t *testing.T) {
				convo := actionItemsConversation(t)
				id := actionItemsSeed(t, actionItemsRow{Kind: "task", Title: "Investigate the failed uploads", Detail: "Alice asked.",
					SourceRef: fmt.Sprintf("%d:1700000000.000100", convo)})
				// What the Action Items pane's "Link task" and the Slack page's own both do — one route,
				// so the row closes wherever it was clicked.
				linkThread(t, convo, J{"task_id": taskID})
				row := actionItemsList(t).ByID(id)
				Eq(t, row.Get("status"), "accepted")
				Eq(t, row.Get("task_id"), taskID, "the task behind it is the one the thread got")
				Eq(t, row.Get("resolved_at").Type(), "number")
			})

			t.Run("`action_item_id` closes that ask alone, and leaves the thread's key on the first task", func(t *testing.T) {
				// One standup message, three asks — what the one-shot actually proposes.
				convo := actionItemsConversation(t)
				ref := fmt.Sprintf("%d:1700000000.000100", convo)
				first := actionItemsSeed(t, actionItemsRow{Kind: "task", Title: "Add TTL for S3 Tables", SourceRef: ref})
				second := actionItemsSeed(t, actionItemsRow{Kind: "task", Title: "Add Grafana metrics", SourceRef: ref})
				other := SeedTask(t, "The second ask's own task").Get("id").Int()
				linkThread(t, convo, J{"task_id": taskID, "action_item_id": first})
				linkThread(t, convo, J{"task_id": other, "action_item_id": second})

				rows := actionItemsList(t)
				Eq(t, rows.ByID(first).Get("task_id"), taskID)
				Eq(t, rows.ByID(second).Get("task_id"), other, "the second ask kept its own task — the first link must not have swept it")
				Eq(t, Row(t, "SELECT jira_key FROM slack_activity WHERE id = ?", convo).Get("jira_key"), task.Get("jira_key"), "the thread points at the FIRST task filed")
			})

			t.Run("leaves a thread's other kinds, and an already-resolved row, alone", func(t *testing.T) {
				convo := actionItemsConversation(t)
				reply := actionItemsSeed(t, actionItemsRow{Kind: "reply", Title: "Answer Bob", SourceRef: fmt.Sprint(convo)})
				dismissed := actionItemsSeed(t, actionItemsRow{Kind: "task", Title: "Not happening", SourceRef: fmt.Sprint(convo),
					Status: "dismissed", ResolvedAt: time.Now().Unix()})
				Do(t, "PATCH", fmt.Sprintf("/api/v2/slack/conversations/%d", convo), J{"task_id": taskID})
				rows := actionItemsList(t)
				Eq(t, rows.ByID(reply).Get("status"), "pending")
				Eq(t, rows.ByID(dismissed).Get("status"), "dismissed")
			})
		})

		t.Run("done", func(t *testing.T) {
			t.Run("stamps a pending row without doing anything, conflicts on a resolved one, 404s on none", func(t *testing.T) {
				id := actionItemsSeed(t, actionItemsRow{Kind: "task", Title: "Handled it myself", SourceRef: "3"})
				first := post(t, "done", id)
				Eq(t, first.Status, 200)
				Eq(t, first.JSON.Get("status"), "done")
				Eq(t, first.JSON.Get("task_id"), nil, "done spawns nothing")
				Eq(t, post(t, "done", id).Status, 409)
				Eq(t, post(t, "done", 999999).Status, 404)
			})
		})

		t.Run("dismiss", func(t *testing.T) {
			t.Run("resolves a pending row, conflicts on a resolved one, 404s on none", func(t *testing.T) {
				id := actionItemsSeed(t, actionItemsRow{Kind: "task", Title: "Not this", SourceRef: "2"})
				first := post(t, "dismiss", id)
				Eq(t, first.Status, 200)
				Eq(t, first.JSON.Get("status"), "dismissed")
				Eq(t, post(t, "dismiss", id).Status, 409)
				Eq(t, post(t, "dismiss", 999999).Status, 404)
			})

			t.Run("undismiss puts a dismissed row back to pending and nothing else", func(t *testing.T) {
				id := actionItemsSeed(t, actionItemsRow{Kind: "task", Title: "Wrong click", SourceRef: "3"})
				Eq(t, post(t, "undismiss", id).Status, 409, "a pending row is not dismissed")
				post(t, "dismiss", id)
				back := post(t, "undismiss", id)
				Eq(t, back.Status, 200)
				Eq(t, back.JSON.Get("status"), "pending")
				Eq(t, back.JSON.Get("resolved_at"), nil)
				Eq(t, post(t, "undismiss", 999999).Status, 404)
			})

			t.Run("undone puts a done row back to pending, and only a done one", func(t *testing.T) {
				id := actionItemsSeed(t, actionItemsRow{Kind: "task", Title: "Not done after all", SourceRef: "4"})
				Eq(t, post(t, "undone", id).Status, 409, "a pending row is not done")
				post(t, "done", id)
				back := post(t, "undone", id)
				Eq(t, back.Status, 200)
				Eq(t, back.JSON.Get("status"), "pending")
				Eq(t, back.JSON.Get("resolved_at"), nil)
				// Each undo is its own stamp's: a dismissed row is not undone.
				post(t, "dismiss", id)
				Eq(t, post(t, "undone", id).Status, 409)
				Eq(t, post(t, "undone", 999999).Status, 404)
			})
		})

		// `priority.auto_resolve` is the table that says which kinds never get asked about. `dismiss` is
		// the verb exercised here for the same reason the accept tests are repo-less: `accept` on a
		// `review_pr` spawns the reviewer.
		t.Run("auto-resolve", func(t *testing.T) {
			setAutoResolve := func(t *testing.T, table J) {
				t.Helper()
				priority := map[string]any{}
				for k, v := range Get(t, "/api/v2/settings").Get("priority").Raw().(map[string]any) {
					priority[k] = v
				}
				priority["auto_resolve"] = table
				Status(t, Do(t, "PATCH", "/api/v2/settings", J{"priority": priority}), 200)
			}
			t.Cleanup(func() { setAutoResolve(t, J{}) })

			t.Run("resolves a listed kind at proposal time and leaves the others pending", func(t *testing.T) {
				setAutoResolve(t, J{"review_pr": "dismiss"})
				r := propose(t, A{
					J{"kind": "review_pr", "title": "Auto PR", "pr_url": "https://github.com/acme/app/pull/555"},
					J{"kind": "task", "title": "Auto task"},
				})
				Status(t, r, 200)
				items := r.JSON.Get("items")
				Eq(t, items.Len(), 2)
				// The row comes back already stamped — it never sat on the list.
				Eq(t, items.Get(0, "kind"), "review_pr")
				Eq(t, items.Get(0, "status"), "dismissed")
				Eq(t, items.Get(0, "resolved_at").Type(), "number")
				// A kind the table does not name is untouched by the same call.
				Eq(t, items.Get(1, "status"), "pending")
			})

			t.Run("an empty table asks about everything, which is how it ships", func(t *testing.T) {
				setAutoResolve(t, J{})
				r := propose(t, A{J{"kind": "review_pr", "title": "Asked PR", "pr_url": "https://github.com/acme/app/pull/556"}})
				Status(t, r, 200)
				Eq(t, r.JSON.Get("items", 0, "status"), "pending")
			})
		})
	})
}
