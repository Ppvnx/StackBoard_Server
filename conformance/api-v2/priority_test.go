//go:build conformance

package apiv2

// The v2 priority group: the one list answering "what should I do next".
//
// What is asserted here is the STATIC FLOOR and the union, not the groomer — the groomer is a model
// call, and a test that needed one would be a test of the network. The floor is the half that must
// hold when the model is absent, which is exactly the state the harness host runs in, so these
// assertions and the real failure mode are the same thing.
//
// Seeded over `/api/v2` through the shared helpers, so the rows are real board tasks and real action
// items, moved by the real column API.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func priorityQueue(t *testing.T) V { t.Helper(); return Get(t, "/api/v2/priority") }

// priorityIndex is the position of the (kind, ref_id) row in items, -1 when it is not there.
func priorityIndex(items V, kind string, refID any) int {
	for i, r := range items.Arr() {
		if r.Get("kind").Str() == kind && r.Get("ref_id").Is(refID) {
			return i
		}
	}
	return -1
}

// priorityFind is the (kind, ref_id) row, a null V when it is not there.
func priorityFind(items V, kind string, refID any) V {
	return items.Get(priorityIndex(items, kind, refID))
}

func priorityRule(rules V, id string) V { return rules.ByID(id) }

func priorityPR(n int) string { return fmt.Sprintf("https://github.com/acme/web/pull/%d", n) }

func priorityAttach(t *testing.T, taskID V, url string) {
	t.Helper()
	API(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/prs", taskID.Int()), J{"url": url})
}

// priorityMerge is `{...base, ...over}` over a settings group.
func priorityMerge(base V, over J) J {
	out := J{}
	for _, k := range base.Keys() {
		out[k] = base.Get(k)
	}
	for k, v := range over {
		out[k] = v
	}
	return out
}

func prioritySetPriority(t *testing.T, saved V, over J) {
	t.Helper()
	API(t, "PATCH", "/api/v2/settings", J{"priority": priorityMerge(saved, over)})
}

func priorityHook(t *testing.T, event string, runID int64, body J) {
	t.Helper()
	API(t, "POST", fmt.Sprintf("/api/agent-hooks/%s?run=%d", event, runID), body)
}

func priorityAgo(d time.Duration) int64 { return time.Now().Add(-d).Unix() }

func TestPriority(t *testing.T) {
	t.Run("GET /api/v2/priority", func(t *testing.T) {
		t.Run("answers with a collection, whatever is on the board", func(t *testing.T) {
			Eq(t, priorityQueue(t).Get("items").Type(), "array")
		})

		t.Run("lists a parked card and leaves out one an agent is working", func(t *testing.T) {
			parked := SeedTask(t, "Priority: parked")
			working := SeedTask(t, "Priority: working")
			MoveTask(t, working.Get("id").Int(), "in_progress")

			items := priorityQueue(t).Get("items")
			row := priorityFind(items, "task", parked.Get("id"))
			True(t, !row.Null(), "a backlog card is a candidate")
			Eq(t, row.Get("title"), "Priority: parked")
			True(t, priorityFind(items, "task", working.Get("id")).Null(), "in_progress is the agent's move, not the user's")
		})

		t.Run("ranks an agent's question over a card merely sitting in the backlog", func(t *testing.T) {
			asking := SeedTask(t, "Priority: asking")
			idle := SeedTask(t, "Priority: idle")
			MoveTask(t, asking.Get("id").Int(), "awaiting_feedback")

			items := priorityQueue(t).Get("items")
			ai, bi := priorityIndex(items, "task", asking.Get("id")), priorityIndex(items, "task", idle.Get("id"))
			True(t, ai >= 0 && bi >= 0)
			a, b := items.Get(ai), items.Get(bi)
			True(t, a.Get("score").Num() > b.Get("score").Num(), "%v should beat %v", a.Get("score"), b.Get("score"))
			True(t, ai < bi, "and sort above it")
			Match(t, a.Get("reason").Str(), `waiting on your answer`)
		})

		t.Run("carries no ranking until the groomer has run", func(t *testing.T) {
			// The harness host has no model reachable, so every row is unranked — and that is the
			// contract: null, never an invented position.
			for _, row := range priorityQueue(t).Get("items").Arr() {
				Eq(t, row.Get("rank"), nil)
				Eq(t, row.Get("ranked_at"), nil)
				Eq(t, row.Get("groomer_note"), nil, "and no judgement it never made")
				True(t, row.Get("reason").Len() > 0, "but the signal is always there")
				True(t, row.Get("score").Num() > 0, "and so is the score that orders it meanwhile")
			}
		})

		t.Run("ships timestamps in epoch milliseconds", func(t *testing.T) {
			// Seconds would read as 1970 in a Dart DateTime. 2001-09-09 in ms.
			for _, r := range priorityQueue(t).Get("items").Arr() {
				True(t, r.Get("since").Num() > 1_000_000_000_000)
			}
		})

		t.Run("puts no number or duration in a reason", func(t *testing.T) {
			for _, row := range priorityQueue(t).Get("items").Arr() {
				NoMatch(t, row.Get("reason").Str(), `\d`, `"%s" pre-formats an age`, row.Get("reason").Str())
			}
		})
	})

	// Someone else's request, and the one thing that lifts it over the user's own.
	//
	// A routine review request scoring 75 — above a finished card waiting on the user's sign-off — is
	// what made this list read as an inbox to drain. It now scores 30, and only the ask's OWN words
	// ("hotfix", "blocking the release") put it back on top. The items are written straight into the
	// host's DB: the POST is the MCP hook and wants a live session behind it.
	t.Run("GET /api/v2/priority — a review request", func(t *testing.T) {
		mine := SeedTask(t, "Priority: my own card")
		MoveTask(t, mine.Get("id").Int(), "pending_done")
		add := func(title, detail, ref string) int64 {
			return Exec(t, `INSERT INTO action_item (kind, title, detail, source, source_ref)
				VALUES ('review_pr', ?, ?, 'session', ?)`, title, detail, ref)
		}
		routine := add("Review acme/web#1", "Whenever you get a chance, could you take a look?", "priority:routine")
		urgent := add("Review acme/web#2", "Hotfix for the checkout outage — this is blocking the release.", "priority:urgent")

		t.Run("sits under the user's own work when the ask is routine", func(t *testing.T) {
			items := priorityQueue(t).Get("items")
			ri, ci := priorityIndex(items, "action_item", routine), priorityIndex(items, "task", mine.Get("id"))
			True(t, ri >= 0 && ci >= 0)
			row, card := items.Get(ri), items.Get(ci)
			True(t, row.Get("score").Num() < card.Get("score").Num(), "%v must not beat %v", row.Get("score"), card.Get("score"))
			True(t, ci < ri, "and sort below it")
		})

		t.Run("goes to the top when the ask says it is urgent, and says why", func(t *testing.T) {
			items := priorityQueue(t).Get("items")
			row := priorityFind(items, "action_item", urgent)
			True(t, !row.Null())
			Eq(t, row.Get("score"), 100)
			Match(t, row.Get("reason").Str(), `the ask says it is urgent`)
			True(t, row.Get("score").Num() > priorityFind(items, "action_item", routine).Get("score").Num())
			// A tag on the item's own row, never a signal of its own: it is still a review request.
			True(t, row.Get("urgent").Bool())
			Eq(t, row.Get("signal"), "item_review_pr")
			True(t, !priorityFind(items, "action_item", routine).Get("urgent").Bool())
		})
	})

	// The PR lifecycle, on the one page the user works top-down.
	//
	// Each of these rows has a SINGLE move that ends it — post your own LGTM, land the PR, sign the
	// card off — and the client picks which button to draw from `signal`, the rule id, never from
	// `reason`, which is a sentence the user can see change. So the contract tested here is: every row
	// names a rule that exists in the same payload, and the lifecycle rules are ordered the way the
	// flow runs. Whether a given PR has YOUR LGTM on it depends on which `gh` account this machine is
	// logged into, which is not something to pin to a host.
	t.Run("GET /api/v2/priority — the signal a client acts on", func(t *testing.T) {
		t.Run("names a rule from the same payload on every row", func(t *testing.T) {
			q := priorityQueue(t)
			for _, row := range q.Get("items").Arr() {
				signal := row.Get("signal").Str()
				True(t, signal != "", "%s:%v carries no signal", row.Get("kind").Str(), row.Get("ref_id"))
				True(t, !priorityRule(q.Get("rules"), signal).Null(), `"%s" is not a rule in the table`, signal)
			}
		})

		t.Run("agrees with the rule it names about the sentence and the score", func(t *testing.T) {
			q := priorityQueue(t)
			for _, row := range q.Get("items").Arr() {
				signal := row.Get("signal").Str()
				rule := priorityRule(q.Get("rules"), signal)
				// The unread bonus is ADDED to a task row, so only the sentence is pinned there;
				// everything else must be the rule's own number. `includes` rather than equality: the
				// urgent tag composes the item's own sentence with ", and the ask says it is urgent" and
				// takes the urgent rule's score.
				True(t, strings.Contains(row.Get("reason").Str(), rule.Get("reason").Str()), `%s: "%s"`, signal, row.Get("reason").Str())
				if row.Get("unread").Num() == 0 {
					want := rule.Get("score")
					if row.Get("urgent").Bool() {
						want = priorityRule(q.Get("rules"), "urgent").Get("score")
					}
					Eq(t, row.Get("score"), want, signal)
				}
			}
		})

		t.Run("runs the PR lifecycle in the order the flow does", func(t *testing.T) {
			rules := priorityQueue(t).Get("rules")
			score := func(id string) float64 {
				rule := priorityRule(rules, id)
				True(t, !rule.Null(), "the table is missing %s", id)
				return rule.Get("score").Num()
			}
			// A red PR first, then your own sign-off, then the merge, then the card.
			True(t, score("ci_failure") > score("pr_approved"))
			True(t, score("pr_approved") > score("needs_lgtm"))
			True(t, score("needs_lgtm") > score("in_review"))
			// Once the ask is out there is nothing to do but wait, so it is the lowest signal there
			// is — but still ABOVE the backlog catch-all, whose `when` is `true`: a rule under that
			// one can never be reached, and the row then reads "waiting in the backlog", which a PR
			// out for review is precisely not.
			True(t, score("peer_review") > score("backlog"))
			True(t, score("peer_review") < score("unread"))
		})
	})

	// A card's PRs, not its lane, decide whether the work is done.
	//
	// `pr.merged` → `pending_done` only fires on the tick that SEES the merge, on a PR the task owns,
	// with every sibling already resolved. Miss any of those — the PR merged while the host was down,
	// it was only ever tracked, a second PR was still open at the time — and the card sits in the lane
	// it reached for good. On a board where cards live in In Review that is the normal case, not the
	// edge one, so the queue asks GitHub: nothing open and something merged IS "move it to Done".
	t.Run("GET /api/v2/priority — a card whose PRs have landed", func(t *testing.T) {
		snapshot := func(t *testing.T, url, state string) {
			var mergedAt any
			if state == "MERGED" {
				mergedAt = "2026-10-22T10:00:00Z"
			}
			Exec(t, `INSERT INTO pr_snapshot (url, state, merged_at) VALUES (?, ?, ?)`, url, state, mergedAt)
		}
		landed := SeedTask(t, "Priority: everything landed")
		partly := SeedTask(t, "Priority: one still open")
		// Seeded cards start in Backlog; this one stays there.
		shelved := SeedTask(t, "Priority: landed, then shelved")
		snapshot(t, priorityPR(9004), "MERGED")
		priorityAttach(t, shelved.Get("id"), priorityPR(9004))
		// Both stay in In Review the whole time — the lane never moves, which is exactly the state
		// this rule exists for.
		MoveTask(t, landed.Get("id").Int(), "in_review")
		MoveTask(t, partly.Get("id").Int(), "in_review")
		snapshot(t, priorityPR(9001), "MERGED")
		snapshot(t, priorityPR(9002), "MERGED")
		snapshot(t, priorityPR(9003), "OPEN")
		priorityAttach(t, landed.Get("id"), priorityPR(9001))
		priorityAttach(t, partly.Get("id"), priorityPR(9002))
		priorityAttach(t, partly.Get("id"), priorityPR(9003))

		t.Run("asks for the sign-off a lane that never moved cannot ask for", func(t *testing.T) {
			row := priorityFind(priorityQueue(t).Get("items"), "task", landed.Get("id"))
			True(t, !row.Null())
			Eq(t, row.Get("signal"), "prs_merged")
			Match(t, row.Get("reason").Str(), `move it to Done`)
			Eq(t, row.Get("score"), 70, "level with the lane it should have reached")
		})

		t.Run("keeps watching while one of them is still open", func(t *testing.T) {
			row := priorityFind(priorityQueue(t).Get("items"), "task", partly.Get("id"))
			True(t, !row.Null())
			Ne(t, row.Get("signal"), "prs_merged", "one merge of three is not done")
			Eq(t, row.Get("pr_url"), priorityPR(9003), "and the row is about the one still open")
		})

		t.Run("leaves a card the user moved to Backlog in the backlog", func(t *testing.T) {
			row := priorityFind(priorityQueue(t).Get("items"), "task", shelved.Get("id"))
			True(t, !row.Null())
			Eq(t, row.Get("signal"), "backlog", "the move to Backlog overrules 'move it to Done'")
		})

		// SB-392: a long-lived ops card lands PRs as it goes; quiet in In Progress it is an idle
		// session, not a sign-off.
		t.Run("never asks to sign off a card still in a working lane", func(t *testing.T) {
			card := SeedTask(t, "Priority: landed, still in progress")
			MoveTask(t, card.Get("id").Int(), "in_progress")
			snapshot(t, priorityPR(9005), "MERGED")
			priorityAttach(t, card.Get("id"), priorityPR(9005))
			Exec(t, `UPDATE task SET updated_at = ? WHERE id = ?`, priorityAgo(10*time.Minute), card.Get("id").Int())
			Eq(t, priorityFind(priorityQueue(t).Get("items"), "task", card.Get("id")).Get("signal"), "session_idle")
		})
	})

	// A /clear lands a card in Pending Done with an empty session — idle, not a sign-off.
	t.Run("GET /api/v2/priority — a cleared session in Pending Done", func(t *testing.T) {
		t.Run("reads IDLE while the latest run is cleared, SIGN OFF once it is not", func(t *testing.T) {
			card := SeedTask(t, "Priority: cleared")
			MoveTask(t, card.Get("id").Int(), "pending_done")
			// An older cleared run must not count — only the latest one does.
			insert := `INSERT INTO agent_run (task_id, status, cleared_at) VALUES (?, 'completed', ?)`
			Exec(t, insert, card.Get("id").Int(), 1)
			latest := Exec(t, insert, card.Get("id").Int(), 2)
			row := priorityFind(priorityQueue(t).Get("items"), "task", card.Get("id"))
			Eq(t, row.Get("signal"), "idle")
			Eq(t, row.Get("score"), 20)

			Exec(t, `UPDATE agent_run SET cleared_at = NULL WHERE id = ?`, latest)
			row = priorityFind(priorityQueue(t).Get("items"), "task", card.Get("id"))
			Eq(t, row.Get("signal"), "pending_done")
		})

		// A card started and forgotten: In Progress with nothing running on it.
		t.Run("lists an In Progress card whose session is quiet as session_idle, once past the grace", func(t *testing.T) {
			card := SeedTask(t, "Priority: forgotten start")
			id := card.Get("id").Int()
			MoveTask(t, id, "in_progress")
			True(t, priorityFind(priorityQueue(t).Get("items"), "task", id).Null(), "just moved — still in the grace")
			old := priorityAgo(10 * time.Minute)
			Exec(t, `UPDATE task SET updated_at = ? WHERE id = ?`, old, id)
			Exec(t, `INSERT INTO agent_run (task_id, status, started_at) VALUES (?, 'completed', ?)`, id, old)
			row := priorityFind(priorityQueue(t).Get("items"), "task", id)
			Eq(t, row.Get("signal"), "session_idle")
			Eq(t, row.Get("score"), 20)

			// 30+ minutes quiet: forgotten — promoted out of Idle, onto the badge.
			older := priorityAgo(time.Hour)
			Exec(t, `UPDATE task SET updated_at = ? WHERE id = ?`, older, id)
			Exec(t, `UPDATE agent_run SET started_at = ? WHERE task_id = ?`, older, id)
			Eq(t, priorityFind(priorityQueue(t).Get("items"), "task", id).Get("signal"), "session_forgotten")
		})

		// SB-392: a host bounce empties the in-memory working set, and a session waiting on a
		// background job — in-turn, so no Stop ever lands — fires no hook to refill it. A freshly
		// re-attached live run is exactly that state.
		t.Run("keeps a live session waiting on a background job off the list, until the job ends", func(t *testing.T) {
			card := SeedTask(t, "Priority: waiting on a background job")
			id := card.Get("id").Int()
			MoveTask(t, id, "in_progress")
			runID, _ := SeedRun(t, id, "")
			old := priorityAgo(10 * time.Minute)
			Exec(t, `UPDATE task SET updated_at = ? WHERE id = ?`, old, id)
			Exec(t, `UPDATE agent_run SET started_at = ? WHERE id = ?`, old, runID)
			bg := `INSERT INTO background_task (task_id, bg_id, type, status) VALUES (?, ?, ?, 'running')`
			Exec(t, bg, id, "bg-monitor", "monitor")
			Eq(t, priorityFind(priorityQueue(t).Get("items"), "task", id).Get("signal"), "session_idle", "a monitor is not a wait")

			Exec(t, bg, id, "bg-wait", "shell")
			True(t, priorityFind(priorityQueue(t).Get("items"), "task", id).Null(), "the agent is waiting on the job")

			Exec(t, `UPDATE background_task SET status = 'completed' WHERE bg_id = 'bg-wait'`)
			Eq(t, priorityFind(priorityQueue(t).Get("items"), "task", id).Get("signal"), "session_idle")
		})

		// SB-325 sat dead on a server_error for hours behind its headless Chrome: a turn that ended on an
		// API error is the user's move even while a background job is up.
		t.Run("lists a card whose turn died on an API error, background job or not", func(t *testing.T) {
			card := SeedTask(t, "Priority: died on an API error")
			id := card.Get("id").Int()
			MoveTask(t, id, "in_progress")
			runID, _ := SeedRun(t, id, "")
			Exec(t, `INSERT INTO background_task (task_id, bg_id, type, status) VALUES (?, 'bg-chrome', 'shell', 'running')`, id)
			priorityHook(t, "StopFailure", runID, J{"error": "server_error", "session_title": Uniq("api-error-")})
			row := priorityFind(priorityQueue(t).Get("items"), "task", id)
			True(t, !row.Null(), "the dead turn must reach the queue")
			Eq(t, row.Get("unread"), 1)
		})

		// SB-392: the agent called mark_awaiting_user_action and kept working; the card sat in Action
		// Items for the whole turn.
		t.Run("keeps a parked card off the list while its agent is mid-turn, lists it once the turn ends", func(t *testing.T) {
			card := SeedTask(t, "Priority: parked, agent still working")
			id := card.Get("id").Int()
			MoveTask(t, id, "awaiting_user_action")
			runID, _ := SeedRun(t, id, "")
			True(t, !priorityFind(priorityQueue(t).Get("items"), "task", id).Null(), "parked and idle: the user's move")

			priorityHook(t, "PreToolUse", runID, J{"tool_name": "Bash", "tool_input": J{"command": "true"}})
			True(t, priorityFind(priorityQueue(t).Get("items"), "task", id).Null(), "the agent is still at it")

			priorityHook(t, "Stop", runID, J{"stop_hook_active": false})
			True(t, !priorityFind(priorityQueue(t).Get("items"), "task", id).Null(), "the turn ended: the user's move")

			// An open AskUserQuestion keeps the turn "working". Written straight to the run: the real
			// hook files a notification, which is another test's subject.
			priorityHook(t, "PreToolUse", runID, J{"tool_name": "Bash", "tool_input": J{"command": "true"}})
			Exec(t, `UPDATE agent_run SET pending_question = '{}' WHERE id = ?`, runID)
			True(t, !priorityFind(priorityQueue(t).Get("items"), "task", id).Null(), "a question mid-turn is the user's move")
		})

		// Replying to a FORGOTTEN card moves no card, so nothing told the client to refetch and the
		// row sat there. The turn's first hook must say so.
		t.Run("announces a reply to a forgotten card on the priority stream, and drops the row", func(t *testing.T) {
			card := SeedTask(t, "Priority: forgotten, then answered")
			id := card.Get("id").Int()
			MoveTask(t, id, "in_progress")
			runID, _ := SeedRun(t, id, "")
			Exec(t, `UPDATE agent_run SET started_at = ? WHERE id = ?`, priorityAgo(time.Hour), runID)
			Eq(t, priorityFind(priorityQueue(t).Get("items"), "task", id).Get("signal"), "session_forgotten")

			EventFrom(t, "/api/v2/events", "priority", nil, func() {
				priorityHook(t, "UserPromptSubmit", runID, J{"prompt": "carry on"})
			}, 10*time.Second)
			True(t, priorityFind(priorityQueue(t).Get("items"), "task", id).Null(), "the reply un-forgets it")
		})

		// SB-271: the resume inherited the stub's /clear mark but landed on the pre-clear conversation
		// (90k tokens of context), and read IDLE for days.
		t.Run("stays IDLE resuming the cleared stub, drops it resuming another conversation", func(t *testing.T) {
			card := SeedTask(t, "Priority: cleared then resumed")
			id := card.Get("id").Int()
			MoveTask(t, id, "pending_done")
			resume := func(runID int64, sessionID string) {
				Do(t, "POST", fmt.Sprintf("/api/agent-hooks/SessionStart?run=%d", runID), J{"source": "resume", "session_id": sessionID})
			}
			insert := `INSERT INTO agent_run (task_id, status, cleared_at, claude_session_id) VALUES (?, ?, ?, ?)`
			Exec(t, insert, id, "completed", 7, "stub")
			// createRun's inheritance: the mark, but no session until a hook stamps it.
			run := Exec(t, insert, id, "completed", 7, nil)
			resume(run, "stub")
			Eq(t, priorityFind(priorityQueue(t).Get("items"), "task", id).Get("signal"), "idle")

			run = Exec(t, insert, id, "completed", 7, nil)
			resume(run, "pre-clear")
			Eq(t, priorityFind(priorityQueue(t).Get("items"), "task", id).Get("signal"), "pending_done")
		})
	})

	// An approval is not permission to merge.
	//
	// A branch protected by CODEOWNERS wants a *specific* approval, a base that moved on wants a
	// rebase, a conflict wants a human — and GitHub says so in `mergeStateStatus`, which the poller
	// already stores. Offering **Merge** on any of those produces a click that fails, which is worse
	// than not offering one. Each reason it cannot merge that wants a move has its own row (CI red,
	// conflicts, review feedback, a pending apply); the rest is no merge row at all.
	t.Run("GET /api/v2/priority — approved, and GitHub still says no", func(t *testing.T) {
		approved := func(url, mergeState, viewer string, failed, pending, applying int) {
			// Your own LGTM is already on it, so `needs_lgtm` is out of the way and the merge gate is
			// the only thing left to decide the row. Keyed to whoever `gh` is HERE: with no account
			// resolved the host answers "cannot tell", which keeps that rule out of the way just the
			// same.
			comments := A{}
			if viewer != "" {
				comments = A{J{"author": J{"login": viewer}, "body": "LGTM", "createdAt": "2026-10-22T09:00:00Z"}}
			}
			Exec(t, `INSERT INTO pr_snapshot
				(url, state, review_decision, merge_state_status, comments_json, checks_failed, checks_pending, checks_pending_apply)
				VALUES (?, 'OPEN', 'APPROVED', ?, ?, ?, ?, ?)`, url, mergeState, Of(comments).String(), failed, pending, applying)
		}

		viewer := Get(t, "/api/v2/github/viewer").Get("login").Str()
		clean := SeedTask(t, "Priority: approved and clean")
		blocked := SeedTask(t, "Priority: approved and blocked")
		gated := SeedTask(t, "Priority: approved, apply pending")
		running := SeedTask(t, "Priority: approved, CI still running")
		MoveTask(t, clean.Get("id").Int(), "in_review")
		MoveTask(t, blocked.Get("id").Int(), "in_review")
		MoveTask(t, gated.Get("id").Int(), "in_review")
		MoveTask(t, running.Get("id").Int(), "in_review")
		approved(priorityPR(9101), "CLEAN", viewer, 0, 0, 0)
		approved(priorityPR(9102), "BLOCKED", viewer, 0, 0, 0)
		// Same BLOCKED, and nothing wrong with it: an apply-before-merge gate (Terrateam, Atlantis)
		// holding a required check open until the comment that runs it lands.
		approved(priorityPR(9103), "BLOCKED", viewer, 0, 2, 2)
		// Same BLOCKED, and only CI still running: nothing for anyone to do but wait.
		approved(priorityPR(9104), "BLOCKED", viewer, 0, 2, 0)
		priorityAttach(t, clean.Get("id"), priorityPR(9101))
		priorityAttach(t, blocked.Get("id"), priorityPR(9102))
		priorityAttach(t, gated.Get("id"), priorityPR(9103))
		priorityAttach(t, running.Get("id"), priorityPR(9104))

		t.Run("offers the merge when every gate is green", func(t *testing.T) {
			row := priorityFind(priorityQueue(t).Get("items"), "task", clean.Get("id"))
			True(t, !row.Null())
			Eq(t, row.Get("signal"), "pr_approved")
			Match(t, row.Get("reason").Str(), `ready to merge`)
		})

		// Nothing for you to do on either, so no row at all (In Review alone is not a move).
		t.Run("offers no row when GitHub refuses for no reason with a move", func(t *testing.T) {
			for _, task := range []V{blocked, running} {
				True(t, priorityFind(priorityQueue(t).Get("items"), "task", task.Get("id")).Null())
			}
		})

		// The same BLOCKED, and the opposite move. Nobody has to approve anything and nothing has to
		// be rebased — a required check has not finished, which in an apply-before-merge repo means
		// the comment that runs the apply IS the merge. Calling that "blocked" sent the user looking
		// for a reviewer who was never missing.
		t.Run("separates a gate that is only a pending check", func(t *testing.T) {
			row := priorityFind(priorityQueue(t).Get("items"), "task", gated.Get("id"))
			True(t, !row.Null())
			Eq(t, row.Get("signal"), "merge_checks")
			Match(t, row.Get("reason").Str(), `post the apply`)
			True(t, row.Get("score").Num() < 80, "it sits under the one GitHub will take right now")
		})
	})

	// Asking for the review, and asking again.
	//
	// A PR nobody has been told about is not "in review", it is parked — and the only person who can
	// un-park it is its author, so that row carries a move (`ask_review`) rather than sitting at the
	// bottom with the ones that are genuinely only waiting. Once asked it leaves the queue
	// (`peer_review` — the move is a teammate's) until `priority.review_stale_hours` runs out, and
	// then it comes back up as `review_stale` —
	// a nudge, which `review-request` posts as a threaded re-ask rather than a second top-level
	// message.
	t.Run("GET /api/v2/priority — asking for a review", func(t *testing.T) {
		// openPr is an open PR nobody has decided on, already carrying your own LGTM so `needs_lgtm`
		// is out of the way whether or not `gh` is logged in here. decision `REVIEW_REQUIRED` is what
		// a protected repo answers from the moment a PR opens, and the value that once made every
		// rule here unreachable; nil is the unprotected repo. askedAgoHours < 0: never asked.
		openPr := func(url, viewer string, askedAgoHours, lgtmAgoHours int, decision any) {
			comments := A{}
			if viewer != "" {
				comments = A{J{"author": J{"login": viewer}, "body": "LGTM",
					"createdAt": time.Now().Add(-time.Duration(lgtmAgoHours) * time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")}}
			}
			Exec(t, `INSERT INTO pr_snapshot (url, state, review_decision, merge_state_status, comments_json)
				VALUES (?, 'OPEN', ?, 'CLEAN', ?)`, url, decision, Of(comments).String())
			if askedAgoHours >= 0 {
				Exec(t, `INSERT INTO pr_ask_review (url, slack_url, channel, ts, channel_id, asked_at)
					VALUES (?, 'https://acme.slack.com/archives/C1/p1', '#eng', '1.2', 'C1', ?)`,
					url, priorityAgo(time.Duration(askedAgoHours)*time.Hour))
			}
		}

		savedPriority := Get(t, "/api/v2/settings").Get("priority")
		t.Cleanup(func() { API(t, "PATCH", "/api/v2/settings", J{"priority": savedPriority}) })
		// Keyed to whoever `gh` is HERE; with none, `self_lgtm` is "cannot tell", which keeps
		// `needs_lgtm` out of the way just the same.
		viewer := Get(t, "/api/v2/github/viewer").Get("login").Str()
		unasked := SeedTask(t, "Priority: nobody asked")
		waiting := SeedTask(t, "Priority: signed off two hours ago")
		fresh := SeedTask(t, "Priority: asked just now")
		stale := SeedTask(t, "Priority: asked two days ago")
		for _, task := range []V{unasked, waiting, fresh, stale} {
			MoveTask(t, task.Get("id").Int(), "in_review")
		}
		openPr(priorityPR(9201), viewer, -1, 48, "REVIEW_REQUIRED")
		openPr(priorityPR(9204), viewer, -1, 2, "REVIEW_REQUIRED")
		// Two hours, not one: the window is in whole hours and the rule is a strict `>`, so "asked
		// exactly one hour ago" against a one-hour window is the boundary and would flip on the
		// second the test took to run.
		openPr(priorityPR(9202), viewer, 2, 48, nil)
		openPr(priorityPR(9203), viewer, 48, 48, "REVIEW_REQUIRED")
		priorityAttach(t, unasked.Get("id"), priorityPR(9201))
		priorityAttach(t, waiting.Get("id"), priorityPR(9204))
		priorityAttach(t, fresh.Get("id"), priorityPR(9202))
		priorityAttach(t, stale.Get("id"), priorityPR(9203))

		t.Run("asks you to ask, when nobody has been asked", func(t *testing.T) {
			row := priorityFind(priorityQueue(t).Get("items"), "task", unasked.Get("id"))
			True(t, !row.Null(), "REVIEW_REQUIRED is 'undecided', not a decision")
			Eq(t, row.Get("signal"), "ask_review")
			Match(t, row.Get("reason").Str(), `nobody has been asked`)
		})

		// The window is for a nudge, never the first ask: signed off two hours ago is ask_review now.
		t.Run("asks you to ask as soon as you have signed it off", func(t *testing.T) {
			Eq(t, priorityFind(priorityQueue(t).Get("items"), "task", waiting.Get("id")).Get("signal"), "ask_review")
		})

		t.Run("leaves the queue once the ask is out", func(t *testing.T) {
			True(t, priorityFind(priorityQueue(t).Get("items"), "task", fresh.Get("id")).Null(),
				"waiting on someone else is not your move")
		})

		t.Run("comes back up when the ask has gone unanswered past the window", func(t *testing.T) {
			items := priorityQueue(t).Get("items")
			row := priorityFind(items, "task", stale.Get("id"))
			True(t, !row.Null())
			Eq(t, row.Get("signal"), "review_stale")
		})

		t.Run("measures the wait against the user's own window", func(t *testing.T) {
			// A week-long window: two days is no longer stale.
			prioritySetPriority(t, savedPriority, J{"review_stale_hours": 168})
			True(t, priorityFind(priorityQueue(t).Get("items"), "task", stale.Get("id")).Null())
			Eq(t, priorityFind(priorityQueue(t).Get("items"), "task", unasked.Get("id")).Get("signal"), "ask_review",
				"the window never holds back the first ask")

			// …and zero turns the nudge off entirely rather than making everything stale.
			prioritySetPriority(t, savedPriority, J{"review_stale_hours": 0})
			True(t, priorityFind(priorityQueue(t).Get("items"), "task", stale.Get("id")).Null())
			Eq(t, priorityFind(priorityQueue(t).Get("items"), "task", unasked.Get("id")).Get("signal"), "ask_review")

			prioritySetPriority(t, savedPriority, J{"review_stale_hours": 1})
			Eq(t, priorityFind(priorityQueue(t).Get("items"), "task", fresh.Get("id")).Get("signal"), "review_stale")
		})
	})

	// A blocked card is nobody's move here — until it has been blocked long enough that "is it
	// still?" becomes one. Past `priority.blocked_recheck_hours` it comes back as `recheck_blocked`;
	// "Still blocked" (the same PATCH, to the same lane) re-stamps `blocked_at` and the window starts
	// over.
	t.Run("GET /api/v2/priority — rechecking a blocked card", func(t *testing.T) {
		savedPriority := Get(t, "/api/v2/settings").Get("priority")
		t.Cleanup(func() { API(t, "PATCH", "/api/v2/settings", J{"priority": savedPriority}) })
		setHours := func(t *testing.T, h int) { prioritySetPriority(t, savedPriority, J{"blocked_recheck_hours": h}) }
		fresh := SeedTask(t, "Priority: blocked just now")
		old := SeedTask(t, "Priority: blocked two days ago")
		MoveTask(t, fresh.Get("id").Int(), "blocked")
		MoveTask(t, old.Get("id").Int(), "blocked")
		Exec(t, `UPDATE task SET blocked_at = ? WHERE id = ?`, priorityAgo(48*time.Hour), old.Get("id").Int())

		t.Run("leaves a freshly blocked card off the list", func(t *testing.T) {
			True(t, priorityFind(priorityQueue(t).Get("items"), "task", fresh.Get("id")).Null())
		})

		t.Run("asks you to look again once it has sat there past the window", func(t *testing.T) {
			row := priorityFind(priorityQueue(t).Get("items"), "task", old.Get("id"))
			True(t, !row.Null())
			Eq(t, row.Get("signal"), "recheck_blocked")
			Match(t, row.Get("reason").Str(), `still is`)
		})

		t.Run("measures the wait against the user's own window, and 0 never asks", func(t *testing.T) {
			setHours(t, 168)
			True(t, priorityFind(priorityQueue(t).Get("items"), "task", old.Get("id")).Null())
			setHours(t, 0)
			True(t, priorityFind(priorityQueue(t).Get("items"), "task", old.Get("id")).Null())
			setHours(t, 1)
			Eq(t, priorityFind(priorityQueue(t).Get("items"), "task", old.Get("id")).Get("signal"), "recheck_blocked")
		})

		t.Run("'Still blocked' re-stamps the card and the row leaves", func(t *testing.T) {
			MoveTask(t, old.Get("id").Int(), "blocked")
			True(t, priorityFind(priorityQueue(t).Get("items"), "task", old.Get("id")).Null())
		})
	})

	// The rule table is the user's.
	//
	// The scores were constants — StackBoard's opinion of what matters, with no way for a user whose
	// week looks different to say so. They are now `settings.priority`, served beside the rows so the
	// Focus page can edit the same table the ranker reads. What is asserted here is the half that must
	// hold without a model: an override moves the rows that rule scored, and the urgent words are the
	// user's vocabulary rather than a constant.
	t.Run("GET /api/v2/priority — the rule table", func(t *testing.T) {
		savedPriority := Get(t, "/api/v2/settings").Get("priority")
		t.Cleanup(func() { API(t, "PATCH", "/api/v2/settings", J{"priority": savedPriority}) })
		signoff := SeedTask(t, "Priority: rules — my own card")
		MoveTask(t, signoff.Get("id").Int(), "pending_done")
		review := Exec(t, `INSERT INTO action_item (kind, title, detail, source, source_ref)
			VALUES ('review_pr', 'Review acme/web#3', 'No rush at all.', 'session', 'priority:rules')`)

		t.Run("serves every rule with what it is worth and what it ships as", func(t *testing.T) {
			rules := priorityQueue(t).Get("rules")
			True(t, rules.Type() == "array" && rules.Len() >= 14)
			// The ids a client binds its fields to: `priority.scores.<id>`.
			for _, id := range []string{"ci_failure", "backlog", "item_review_pr", "urgent", "unread_bonus"} {
				True(t, !priorityRule(rules, id).Null(), "the table is missing %s", id)
			}
			for _, rule := range rules.Arr() {
				True(t, rule.Get("reason").Len() > 0, "%s has no sentence", rule.Get("id").Str())
				// Untouched settings: every rule is worth exactly what it ships as.
				Eq(t, rule.Get("score"), rule.Get("default_score"), rule.Get("id").Str())
			}
		})

		t.Run("moves the rows a rule scored when the user changes its number", func(t *testing.T) {
			before := priorityQueue(t).Get("items")
			was := priorityFind(before, "action_item", review)
			card := priorityFind(before, "task", signoff.Get("id"))
			True(t, !was.Null() && !card.Null())
			True(t, was.Get("score").Num() < card.Get("score").Num(), "a routine review starts under your own work")

			// The number IS the precedence: nothing else is said, and the review goes over a card the
			// shipped table put above it.
			prioritySetPriority(t, savedPriority, J{"scores": J{"item_review_pr": 99}})
			after := priorityQueue(t)
			items := after.Get("items")
			ni := priorityIndex(items, "action_item", review)
			Eq(t, items.Get(ni, "score"), 99)
			True(t, ni < priorityIndex(items, "task", signoff.Get("id")), "and it sorts above the card it now outscores")
			rule := priorityRule(after.Get("rules"), "item_review_pr")
			Eq(t, rule.Get("score"), 99, "the table reports the user's number")
			Eq(t, rule.Get("default_score"), 30, "and still says what it shipped as")
		})

		t.Run("escalates on the user's own urgent words, and only those", func(t *testing.T) {
			Exec(t, `UPDATE action_item SET detail = ? WHERE id = ?`, "This is a firedrill, the checkout is down.", review)
			// "firedrill" is nobody's default — it is this shop's word for it.
			prioritySetPriority(t, savedPriority, J{"scores": J{}, "urgent_words": A{"firedrill"}})
			row := priorityFind(priorityQueue(t).Get("items"), "action_item", review)
			Eq(t, row.Get("score"), 100)
			Match(t, row.Get("reason").Str(), `says it is urgent`)

			// And an empty list is a real choice: never escalate, not escalate everything.
			prioritySetPriority(t, savedPriority, J{"scores": J{}, "urgent_words": A{}})
			Eq(t, priorityFind(priorityQueue(t).Get("items"), "action_item", review).Get("score"), 30)
		})
	})

	// Only the user's own work is a candidate.
	//
	// The Jira mirror pulls the WHOLE project — that is what lets any ticket be tagged, searched and
	// linked from a card — so the board legitimately carries every colleague's ticket. The queue is
	// the opposite question: "what should I do next" has exactly one owner. Before this filter the
	// list was 390 rows of which 22 were the user's, and the groomer was billed to rank all of them.
	//
	// The identity has to be configured for the filter to mean anything, hence the settings patch —
	// and `jira` is restored on the way out.
	t.Run("GET /api/v2/priority — whose work it is", func(t *testing.T) {
		savedJira := Get(t, "/api/v2/settings").Get("jira")
		t.Cleanup(func() { API(t, "PATCH", "/api/v2/settings", J{"jira": savedJira}) })
		// A card created while `jira.email` is X is stamped as X's (POST /tasks).
		beMe := func(t *testing.T, email string) {
			API(t, "PATCH", "/api/v2/settings", J{"jira": priorityMerge(savedJira, J{"email": email})})
		}

		t.Run("keeps a StackBoard-local card and drops a ticket that is not yours", func(t *testing.T) {
			beMe(t, "colleague@example.com")
			theirs := API(t, "POST", "/api/v2/tasks", J{"title": "Priority: someone else's ticket", "jira_key": "ABC-99001"})
			Eq(t, theirs.Get("jira_assignee_email"), "colleague@example.com")

			beMe(t, "me@example.com")
			// An `SB-` key has no Jira assignee of its own but IS the user's work — the same carve-out
			// the board's "Mine" filter makes.
			mine := SeedTask(t, "Priority: my own card")

			items := priorityQueue(t).Get("items")
			True(t, !priorityFind(items, "task", mine.Get("id")).Null(), "your own card is on the list")
			True(t, priorityFind(items, "task", theirs.Get("id")).Null(),
				"a mirrored ticket you are not the assignee of is not your move")
		})
	})

	// The fourth thing that wants the user: a send parked in a review buffer.
	//
	// Until these were candidates the four queues were four screens the user had to remember to
	// visit, which is the opposite of what this list claims to be. What is asserted is the floor and
	// the NAMING: a buffer row's ids are per-table, so (kind, ref_id) is the only thing that names one
	// — two rows with the same id in different buffers must be two rows here.
	t.Run("GET /api/v2/priority — a queued send", func(t *testing.T) {
		task := SeedTask(t, "Priority: the agent that queued it")
		taskID := task.Get("id").Int()
		slackID := Exec(t, `INSERT INTO slack_sent (task_id, channel, channel_name, text, status, fire_at)
			VALUES (?, 'C1', 'eng-reviews', 'shipping this now', 'pending', NULL)`, taskID)
		prID := Exec(t, `INSERT INTO pr_comment (task_id, pr_url, body, action, status, fire_at)
			VALUES (?, 'https://github.com/acme/web/pull/42', 'LGTM', 'approve', 'pending', NULL)`, taskID)
		// Resolved rows are the LOG, not a decision — each buffer's own screen has them.
		Exec(t, `INSERT INTO slack_sent (task_id, channel, channel_name, text, status)
			VALUES (?, 'C1', 'eng-reviews', 'already went out', 'sent')`, taskID)

		t.Run("lists a pending send, named by its buffer and its own id", func(t *testing.T) {
			slack := priorityFind(priorityQueue(t).Get("items"), "slack", slackID)
			True(t, !slack.Null(), "the queued Slack message is a candidate")
			Match(t, slack.Get("reason").Str(), `waiting for your approval`)
			Eq(t, slack.Get("task_id"), taskID, "and carries the task whose agent queued it")
			Match(t, slack.Get("title").Str(), `Slack post → #eng-reviews`)
		})

		t.Run("keeps two buffers' rows apart even when their ids collide", func(t *testing.T) {
			items := priorityQueue(t).Get("items")
			pr := priorityFind(items, "pr_comment", prID)
			True(t, !pr.Null(), "the queued PR verdict is its own row")
			Match(t, pr.Get("title").Str(), `PR approve → acme/web#42`, "and names the PR, not its url")
			Eq(t, pr.Get("pr_url"), "https://github.com/acme/web/pull/42")
			if prID == slackID {
				Ne(t, pr.Get("title"), priorityFind(items, "slack", slackID).Get("title"), "two rows, not one")
			}
		})

		t.Run("outranks the card it was queued from, and leaves resolved rows alone", func(t *testing.T) {
			items := priorityQueue(t).Get("items")
			slack := priorityFind(items, "slack", slackID)
			if card := priorityFind(items, "task", taskID); !card.Null() {
				True(t, slack.Get("score").Num() > card.Get("score").Num(), "%v should beat %v", slack.Get("score"), card.Get("score"))
			}
			True(t, !items.Some(func(r V) bool {
				return r.Get("kind").Str() == "slack" && strings.Contains(r.Get("title").Str(), "already went out")
			}), "a sent row is the log, not a decision")
		})

		t.Run("offers the approval rule in the table it serves beside the rows", func(t *testing.T) {
			rule := priorityRule(priorityQueue(t).Get("rules"), "approval")
			True(t, !rule.Null(), "the user can reprice it like every other signal")
			Eq(t, rule.Get("default_score"), 85)
		})
	})

	// "Later" — the queue's one manual move.
	//
	// The claim worth pinning is that it beats the ORDER and not the list: the row stays, keeps its
	// signal and its score, and sorts under everything until the same call undoes it. A deferral that
	// quietly dropped the row would be a dismissal, which is a different thing and is not what this
	// button says.
	t.Run("POST /api/v2/priority/defer", func(t *testing.T) {
		defer_ := func(t *testing.T, kind string, refID V, deferred bool) V {
			return API(t, "POST", "/api/v2/priority/defer", J{"kind": kind, "ref_id": refID, "deferred": deferred}).Get("items")
		}
		last := func(items V) V { return items.Get(items.Len()-1, "ref_id") }

		t.Run("sends a row to the bottom and brings it back", func(t *testing.T) {
			loud := SeedTask(t, "Defer: the agent is asking").Get("id")
			quiet := SeedTask(t, "Defer: just sitting there").Get("id")
			MoveTask(t, loud.Int(), "awaiting_feedback")

			before := priorityQueue(t).Get("items")
			True(t, priorityIndex(before, "task", loud) < priorityIndex(before, "task", quiet),
				"the asking card leads on signal alone")

			after := defer_(t, "task", loud, true)
			row := priorityFind(after, "task", loud)
			Eq(t, row.Get("deferred"), true)
			Match(t, row.Get("reason").Str(), `waiting on your answer`, "its signal is untouched")
			True(t, row.Get("score").Num() > priorityFind(after, "task", quiet).Get("score").Num(), "and so is its score")
			Eq(t, last(after), loud, "it just sits at the bottom now")

			back := defer_(t, "task", loud, false)
			Eq(t, priorityFind(back, "task", loud).Get("deferred"), false)
			True(t, priorityIndex(back, "task", loud) < priorityIndex(back, "task", quiet), "and leads again")
		})

		// The bottom is the BOTTOM, including under the rows that are already there. Deferring the
		// top row used to re-sort the deferred group by rank and score, so once everything was
		// deferred the row came back to the top of it and "later" on the first row did nothing at all.
		t.Run("puts a row under the rows already deferred, every time", func(t *testing.T) {
			first := SeedTask(t, "Defer order: asked first").Get("id")
			second := SeedTask(t, "Defer order: asked second").Get("id")
			MoveTask(t, first.Int(), "awaiting_feedback")
			MoveTask(t, second.Int(), "awaiting_feedback")

			defer_(t, "task", first, true)
			two := defer_(t, "task", second, true)
			Eq(t, last(two), second, "the one sent down last is last")
			True(t, priorityIndex(two, "task", first) < priorityIndex(two, "task", second),
				"and the first one sent down stays above it")

			again := defer_(t, "task", first, true)
			Eq(t, last(again), first, "deferring it again moves it under")

			defer_(t, "task", first, false)
			defer_(t, "task", second, false)
		})

		// "Later" is for an hour, and so is a dismissal's window once it is past: then the row is
		// back where its signal puts it, not parked at the bottom for good.
		t.Run("lets a row go after an hour, and a dismissal once its window is past", func(t *testing.T) {
			later := SeedTask(t, "Defer: later, an hour ago").Get("id")
			dismissed := SeedTask(t, "Defer: dismissed, window past").Get("id")
			quiet := SeedTask(t, "Defer: still sitting there").Get("id")
			MoveTask(t, later.Int(), "awaiting_feedback")
			MoveTask(t, dismissed.Int(), "awaiting_feedback")

			defer_(t, "task", later, true)
			API(t, "POST", "/api/v2/priority/defer", J{"kind": "task", "ref_id": dismissed, "deferred": true, "dismiss_hours": 24})
			Exec(t, `UPDATE priority_defer SET at = unixepoch() - 3601 WHERE ref = ?`, fmt.Sprintf("task:%d", later.Int()))
			Exec(t, `UPDATE priority_defer SET until = unixepoch() - 1 WHERE ref = ?`, fmt.Sprintf("task:%d", dismissed.Int()))

			items := priorityQueue(t).Get("items")
			for _, id := range []V{later, dismissed} {
				Eq(t, priorityFind(items, "task", id).Get("deferred"), false)
				True(t, priorityIndex(items, "task", id) < priorityIndex(items, "task", quiet), "and leads again")
			}
			defer_(t, "task", later, false)
			defer_(t, "task", dismissed, false)
		})

		// Dismiss is the same call with a window: OFF the list rather than under it, and back on its
		// own when the window is up. It cannot be a "never" — the signal behind the row is a checked
		// fact and the next read would put it straight back — so what is pinned here is that the row
		// LEAVES, that the same call undoes it, and that a window already past hides nothing.
		t.Run("dismisses a row for a window, and brings it back", func(t *testing.T) {
			hidden := SeedTask(t, "Dismiss: the agent is asking").Get("id")
			MoveTask(t, hidden.Int(), "awaiting_feedback")
			True(t, !priorityFind(priorityQueue(t).Get("items"), "task", hidden).Null(), "on the list to start with")

			after := API(t, "POST", "/api/v2/priority/defer", J{"kind": "task", "ref_id": hidden, "deferred": true, "dismiss_hours": 24}).Get("items")
			True(t, priorityFind(after, "task", hidden).Null(), "dismissed rows are off the list, not at the bottom of it")

			back := defer_(t, "task", hidden, false)
			True(t, !priorityFind(back, "task", hidden).Null(), "and the same call brings it back")

			// 0 is the setting's "off": nothing to hide a row for, so it is a plain "later" and the
			// row stays.
			zero := API(t, "POST", "/api/v2/priority/defer", J{"kind": "task", "ref_id": hidden, "deferred": true, "dismiss_hours": 0}).Get("items")
			Eq(t, priorityFind(zero, "task", hidden).Get("deferred"), true, "a 0-hour dismissal is a defer")
			defer_(t, "task", hidden, false)
		})
	})

	// An unread notification is always the user's move — whatever its card is.
	//
	// The fold ("unread notifications raise their task's row and are counted on it") only ever worked
	// for a card that was ALREADY a candidate. A `pr_merged` ping on a card with siblings still open,
	// a `ci_failed` on one an agent is still working, a late merge on a card already signed off: the
	// hub counted them, the Action Items badge lit, and this list said nothing — so the only way to
	// clear one was the Notifications pane, which is the one place Focus exists to make unnecessary.
	//
	// Two halves, and both have to hold: the row EXISTS, and it says the one true thing about itself
	// rather than borrowing its lane's sentence.
	t.Run("GET /api/v2/priority — an unread notification puts its card on the list", func(t *testing.T) {
		readTask := func(t *testing.T, taskID int64) { API(t, "PATCH", "/api/v2/notifications", J{"read_task_id": taskID}) }

		t.Run("lists a card an agent is working, and says why it is here", func(t *testing.T) {
			busy := SeedTask(t, "Unread: agent still working").Get("id").Int()
			MoveTask(t, busy, "in_progress")
			True(t, priorityFind(priorityQueue(t).Get("items"), "task", busy).Null(),
				"nothing unread yet, so in_progress is still the agent's move")

			SeedNotification(t, busy, 0)
			row := priorityFind(priorityQueue(t).Get("items"), "task", busy)
			True(t, !row.Null(), "the notification is the user's move even while the agent works")
			Eq(t, row.Get("signal"), "unread")
			Match(t, row.Get("reason").Str(), `unread notifications`)
			Eq(t, row.Get("unread"), 1)

			readTask(t, busy)
			True(t, priorityFind(priorityQueue(t).Get("items"), "task", busy).Null(),
				"clearing it from the pane takes the row with it")
		})

		// A card that is already signed off must not come back reading "its pull requests have all
		// landed — move it to Done" and offering a Mark done on a card that is done. On the list for
		// its notifications ⇒ it says so.
		t.Run("does not borrow a finished card's lane for its sentence", func(t *testing.T) {
			settled := SeedTask(t, "Unread: already signed off").Get("id").Int()
			MoveTask(t, settled, "done")
			SeedNotification(t, settled, 0)

			row := priorityFind(priorityQueue(t).Get("items"), "task", settled)
			True(t, !row.Null(), "a late ping on a done card is still a count someone must clear")
			Eq(t, row.Get("signal"), "unread")

			readTask(t, settled)
			True(t, priorityFind(priorityQueue(t).Get("items"), "task", settled).Null())
		})

		// The other half of the hub: a notification with NO task. "Auto Start woke a task",
		// "Morning Warm ran", a session that crashed before it had a task — there is no card to fold
		// these into, so folding meant dropping them: the Action Items badge counted them and this list
		// could not say what they were. They get a row of their own, which is the only kind of row
		// here that IS a notification.
		t.Run("gives a task-less notification a row of its own", func(t *testing.T) {
			id, title := SeedNotification(t, 0, 0)
			listed := priorityFind(priorityQueue(t).Get("items"), "notification", id)
			True(t, !listed.Null(), "nothing else on this list could have carried it")
			Eq(t, listed.Get("title"), title, "the title is the whole content")
			Eq(t, listed.Get("signal"), "notification")
			Eq(t, listed.Get("task_id"), nil, "there is no card to open")
			Eq(t, listed.Get("unread"), 1)

			API(t, "PATCH", "/api/v2/notifications", J{"read_id": id})
			True(t, priorityFind(priorityQueue(t).Get("items"), "notification", id).Null(),
				"the pane's one click takes the row with it")
		})

		// The rule table is what the Focus page's editor renders, and a signal the table does not
		// carry is a row the user cannot re-score or even explain.
		t.Run("carries its rule in the table the editor reads", func(t *testing.T) {
			rule := priorityRule(priorityQueue(t).Get("rules"), "notification")
			True(t, !rule.Null(), "the row's signal must be a rule the editor can show")
			Eq(t, rule.Get("default_score"), 20, "under every ask, over a backlog card")
			Match(t, rule.Get("reason").Str(), `no card behind it`)
		})
	})

	// CI RED is about a PR that is still open, not about a run that was ever red.
	//
	// The signal used to read `task_workflow_run` — an append-only log of every run a task ever
	// touched — so "has this card ever had a red run" decided a 90. Three cards sat in the backlog
	// reading CI RED for months on a failure from August that a green batch superseded nine minutes
	// later, their PRs closed the same day. The live check counts on the PR snapshot are what the
	// poller's own `ci_failure` arm and the PRs page already ask.
	t.Run("GET /api/v2/priority — CI red on a PR that is still open", func(t *testing.T) {
		run := func(n int) string { return fmt.Sprintf("https://github.com/acme/web/actions/runs/%d", n) }
		snapshot := func(url, state string, failed int) {
			Exec(t, `INSERT INTO pr_snapshot (url, state, checks_failed, checks_pending) VALUES (?, ?, ?, 0)`, url, state, failed)
		}
		failedRun := func(taskID int64, url string) {
			Exec(t, `INSERT INTO run_snapshot (url, status, conclusion) VALUES (?, 'completed', 'failure')`, url)
			Exec(t, `INSERT INTO task_workflow_run (task_id, url) VALUES (?, ?)`, taskID, url)
		}
		stale := SeedTask(t, "Priority: red once, PR closed")
		red := SeedTask(t, "Priority: red right now")
		snapshot(priorityPR(9301), "CLOSED", 0)
		snapshot(priorityPR(9302), "OPEN", 1)
		priorityAttach(t, stale.Get("id"), priorityPR(9301))
		priorityAttach(t, red.Get("id"), priorityPR(9302))
		// Both have a failed run in their history; only one has anything to fix.
		failedRun(stale.Get("id").Int(), run(1))
		failedRun(red.Get("id").Int(), run(2))

		t.Run("leaves a backlog card with a closed PR in the backlog", func(t *testing.T) {
			row := priorityFind(priorityQueue(t).Get("items"), "task", stale.Get("id"))
			True(t, !row.Null())
			Eq(t, row.Get("signal"), "backlog", "a closed PR's old red run is no move")
			Match(t, row.Get("reason").Str(), `backlog`)
		})

		t.Run("still says so while the red PR is open", func(t *testing.T) {
			row := priorityFind(priorityQueue(t).Get("items"), "task", red.Get("id"))
			True(t, !row.Null())
			Eq(t, row.Get("signal"), "ci_failure")
		})
	})

	// A conflicted branch and review feedback are rows on the card the same way (2026-12-17): the poller
	// hands each to the queue, and only the user's choice for that kind wakes the agent.
	t.Run("GET /api/v2/priority — a conflicted PR and unanswered review feedback", func(t *testing.T) {
		snapshot := func(url, merge string, feedbackAt int64) {
			Exec(t, `INSERT INTO pr_snapshot (url, state, merge_state_status, checks_failed, checks_pending,
			         review_feedback_at, last_commit_at) VALUES (?, 'OPEN', ?, 0, 0, NULLIF(?, 0), '2026-01-01T00:00:00Z')`,
				url, merge, feedbackAt)
		}
		conflicted := SeedTask(t, "Priority: conflicted PR")
		reviewed := SeedTask(t, "Priority: review feedback")
		answered := SeedTask(t, "Priority: review feedback, then a commit")
		snapshot(priorityPR(9303), "DIRTY", 0)
		snapshot(priorityPR(9304), "CLEAN", 1790000000) // after the last commit
		snapshot(priorityPR(9305), "CLEAN", 1760000000) // before it
		priorityAttach(t, conflicted.Get("id"), priorityPR(9303))
		priorityAttach(t, reviewed.Get("id"), priorityPR(9304))
		priorityAttach(t, answered.Get("id"), priorityPR(9305))
		items := priorityQueue(t).Get("items")

		t.Run("says a DIRTY branch needs a rebase", func(t *testing.T) {
			Eq(t, priorityFind(items, "task", conflicted.Get("id")).Get("signal"), "branch_conflicts")
		})
		t.Run("says feedback nothing has answered is waiting", func(t *testing.T) {
			Eq(t, priorityFind(items, "task", reviewed.Get("id")).Get("signal"), "pr_review")
		})
		t.Run("drops it once a commit came after the feedback", func(t *testing.T) {
			True(t, priorityFind(items, "task", answered.Get("id")).Get("signal").Str() != "pr_review")
		})
	})
}
