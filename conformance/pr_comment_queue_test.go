//go:build conformance

package conformance_test

// The PR review comment queue and its v2 routes (the queue_pr_comment enqueue hook, the queue
// listing, approve/cancel). Pending rows are seeded straight into the host DB, then the HTTP surface
// is driven. The one path deliberately NOT exercised is approve-that-posts — it shells `gh`, which
// would dial out to GitHub; `approve` is reached only on an already-resolved row, where the 409
// guard fires before any gh call.
//
// The property that matters most is the ASSOCIATION: a queue_pr_comment call lands on the PR its task
// was spawned to review (its task_tracking_pr) and can't be redirected; a task tracking no PR must
// NAME one, which is then tracked. The other half of "every agent comment is reviewable" is the
// PreToolUse deny of the direct `gh` paths, pinned further down.
//
// Deleted with the port (they read TS sources and failed in JS): the hook files forwarding only the
// deny (internal/hooks' TestSettingsFilesMatchTS byte-compares every written settings file), and the
// posted-comment wiring — park on comment/reply, settle on approve (internal/prcomments'
// TestPostSideEffects; internal/github's TestTrackedSettleClosesOnlyAReviewer), trackPrToTask
// canonicalising (the /prs/track test below), a resume keeping a standing role (no Go test;
// internal/pty/start.go's standingRoles).

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// prCommentQueueSeed writes a pending pr_comment row; it fires an hour out so the per-minute sweep
// can't post it under an assertion. anchor is path, line, side (all optional).
func prCommentQueueSeed(t *testing.T, prURL, body string, anchor ...any) int64 {
	t.Helper()
	a := append(anchor, nil, nil, nil)[:3]
	now := time.Now().Unix()
	return Exec(t, `INSERT INTO pr_comment (task_id, task_key, pr_url, body, path, line, side, status, fire_at, created_at)
	                VALUES (NULL, NULL, ?, ?, ?, ?, ?, 'pending', ?, ?)`, prURL, body, a[0], a[1], a[2], now+3600, now)
}

func prCommentQueueRow(t *testing.T, id int64) V {
	t.Helper()
	return Row(t, `SELECT * FROM pr_comment WHERE id = ?`, id)
}

// prCommentQueueRun is a bare agent_run so the MCP hook can resolve a task by `?run=<id>` without a
// real PTY.
func prCommentQueueRun(t *testing.T, taskID int64, role string) int64 {
	t.Helper()
	var r any
	if role != "" {
		r = role
	}
	return Exec(t, `INSERT INTO agent_run (task_id, role) VALUES (?, ?)`, taskID, r)
}

// prCommentQueueOwned is the PRs a task OWNS (task_pr): `/api/v2/tasks/<id>/prs` has no GET.
func prCommentQueueOwned(t *testing.T, taskID int64) []string {
	t.Helper()
	return Query(t, `SELECT url FROM task_pr WHERE task_id = ? ORDER BY id`, taskID).Strs()
}

// prCommentQueueTrack tracks a PR against a task the way the spawn route (POST /api/v2/prs/review)
// does — a task_tracking_pr row, which is what queue_pr_comment targets.
func prCommentQueueTrack(t *testing.T, taskID int64, url string) {
	t.Helper()
	Exec(t, `INSERT OR IGNORE INTO task_tracking_pr (task_id, url) VALUES (?, ?)`, taskID, url)
}

func prCommentQueueTracking(t *testing.T, taskID int64) []string {
	t.Helper()
	var out []string
	for _, p := range Get(t, fmt.Sprintf("/api/v2/tasks/%d/tracking-prs", taskID)).Get("items").Arr() {
		out = append(out, p.Get("url").Str())
	}
	return out
}

func prCommentQueueCancel(t *testing.T, id int64) Res {
	t.Helper()
	return Do(t, "POST", fmt.Sprintf("/api/v2/pr-comments/queue/%d/cancel", id), nil)
}

func TestPrCommentQueue(t *testing.T) {
	queue := func() V { return Get(t, "/api/v2/pr-comments/queue").Get("items") }
	task := func(title string) int64 { return SeedTask(t, title).Get("id").Int() }
	mineOf := func(taskIDs ...int64) []V {
		return queue().Filter(func(i V) bool {
			for _, id := range taskIDs {
				if i.Get("task_id").Is(id) {
					return true
				}
			}
			return false
		})
	}
	errMsg := func(r Res) string { return r.JSON.Get("error", "message").Str() }

	t.Run("PR comment review queue", func(t *testing.T) {
		t.Run("GET /api/v2/pr-comments/queue", func(t *testing.T) {
			t.Run("lists pending rows with epoch-ms fire_at", func(t *testing.T) {
				id := prCommentQueueSeed(t, "https://github.com/acme/app/pull/7", "top-level note")
				item := queue().ByID(id)
				True(t, !item.Null(), "the seeded row shows in the queue")
				Eq(t, item.Get("status"), "pending")
				Eq(t, item.Get("pr_url"), "https://github.com/acme/app/pull/7")
				Eq(t, item.Get("body"), "top-level note")
				True(t, item.Get("path").Null())
				Eq(t, item.Get("fire_at"), prCommentQueueRow(t, id).Get("fire_at").Int()*1000, "fire_at is epoch ms")
				prCommentQueueCancel(t, id)
			})

			t.Run("carries inline anchor fields", func(t *testing.T) {
				id := prCommentQueueSeed(t, "https://github.com/acme/app/pull/1", "inline", "lib/x.ts", 12, "RIGHT")
				item := queue().ByID(id)
				Eq(t, item.Get("path"), "lib/x.ts")
				Eq(t, item.Get("line"), 12)
				Eq(t, item.Get("side"), "RIGHT")
				prCommentQueueCancel(t, id)
			})
		})

		t.Run("GET /api/v2/pr-comments/sent", func(t *testing.T) {
			t.Run("lists resolved rows newest first, and never a pending one", func(t *testing.T) {
				pending := prCommentQueueSeed(t, "https://github.com/acme/app/pull/1", "still waiting")
				resolved := prCommentQueueSeed(t, "https://github.com/acme/app/pull/1", "dropped")
				Status(t, prCommentQueueCancel(t, resolved), 200)

				r := Do(t, "GET", "/api/v2/pr-comments/sent", nil)
				Status(t, r, 200)
				items := r.JSON.Get("items")
				True(t, !items.ByID(resolved).Null(), "the cancelled row is in the log")
				True(t, items.ByID(pending).Null(), "a row still in the queue is not")
				Eq(t, items.ByID(resolved).Get("status"), "cancelled")
				var ids []float64
				for _, i := range items.Arr() {
					ids = append(ids, i.Get("id").Num())
				}
				True(t, sort.IsSorted(sort.Reverse(sort.Float64Slice(ids))), "newest first")
				prCommentQueueCancel(t, pending)
			})
		})

		t.Run("POST /api/v2/pr-comments/queue/{id}/{cancel,approve}", func(t *testing.T) {
			t.Run("cancels a pending row; a resolved row is a conflict, not a no-op", func(t *testing.T) {
				id := prCommentQueueSeed(t, "https://github.com/acme/app/pull/1", "note")
				first := prCommentQueueCancel(t, id)
				Status(t, first, 200)
				Eq(t, first.JSON.Get("status"), "cancelled")
				Eq(t, prCommentQueueRow(t, id).Get("status"), "cancelled")
				True(t, queue().ByID(id).Null(), "a cancelled row leaves the queue")

				// A second cancel — and an approve — on a resolved row are 409s. The approve 409s
				// BEFORE it would ever shell gh.
				Status(t, prCommentQueueCancel(t, id), 409)
				Status(t, Do(t, "POST", fmt.Sprintf("/api/v2/pr-comments/queue/%d/approve", id), nil), 409)
			})

			t.Run("a failed row is still the user's to dismiss (and to retry)", func(t *testing.T) {
				// GitHub refused this one — the row keeps its buttons, as the Jira queue's does.
				id := prCommentQueueSeed(t, "https://github.com/acme/app/pull/1", "note")
				Exec(t, `UPDATE pr_comment SET status = 'failed', error = ? WHERE id = ?`, "gh: Validation Failed (HTTP 422)", id)
				r := prCommentQueueCancel(t, id)
				Status(t, r, 200)
				Eq(t, r.JSON.Get("status"), "cancelled")
				Eq(t, prCommentQueueRow(t, id).Get("status"), "cancelled")
			})

			t.Run("404s an unknown id", func(t *testing.T) {
				Status(t, prCommentQueueCancel(t, 99999999), 404)
			})
		})

		t.Run(`pr(action: "reply") — answering a thread instead of opening one`, func(t *testing.T) {
			t.Run("refuses a reply that names no thread, and says where the ids come from", func(t *testing.T) {
				// An inline comment on a line somebody already commented on opens a SECOND thread
				// beside theirs. A reply has to name the thread it answers, and the refusal is reached
				// before any GitHub call.
				runID := prCommentQueueRun(t, task("pr act reply"), "")
				r := Do(t, "POST", fmt.Sprintf("/api/v2/prs/act?run=%d", runID), J{
					"action": "reply", "url": "https://github.com/acme/app/pull/70", "body": "fixed in the latest push"})
				Status(t, r, 400)
				Match(t, errMsg(r), `reply needs`)
				Match(t, errMsg(r), `threads`)
			})
		})

		// The grouped decision: a PR's queued rows are ONE review, approved or refused together.
		t.Run("POST /api/v2/pr-comments/queue/{approve,cancel} — the whole PR", func(t *testing.T) {
			t.Run("cancels every row queued on one PR, and leaves another PR's alone", func(t *testing.T) {
				pr := "https://github.com/acme/app/pull/90"
				first := prCommentQueueSeed(t, pr, "the rewritten description")
				second := prCommentQueueSeed(t, pr, "answering the thread")
				elsewhere := prCommentQueueSeed(t, "https://github.com/acme/app/pull/91", "another PR entirely")

				r := Do(t, "POST", "/api/v2/pr-comments/queue/cancel", J{"pr_url": pr})
				Status(t, r, 200)
				Eq(t, r.JSON.Get("cancelled"), 2)
				Eq(t, r.JSON.Get("items"), A{}, "the PR's queue is empty afterwards")
				Eq(t, prCommentQueueRow(t, first).Get("status"), "cancelled")
				Eq(t, prCommentQueueRow(t, second).Get("status"), "cancelled")
				Eq(t, prCommentQueueRow(t, elsewhere).Get("status"), "pending", "one PR's no is never another's — the key is the url, not the task")
				prCommentQueueCancel(t, elsewhere)
			})

			t.Run("approves nothing on a PR with nothing queued", func(t *testing.T) {
				// The one approve path reachable offline: no pending row means no gh call at all.
				r := Do(t, "POST", "/api/v2/pr-comments/queue/approve", J{"pr_url": "https://github.com/acme/app/pull/999"})
				Status(t, r, 200)
				Eq(t, J{"applied": r.JSON.Get("applied"), "failed": r.JSON.Get("failed"), "items": r.JSON.Get("items").Len()},
					J{"applied": 0, "failed": 0, "items": 0})
			})
		})

		t.Run("POST /api/v2/prs/act (the `pr` MCP tool)", func(t *testing.T) {
			act := func(runID int64, body J) Res {
				return Do(t, "POST", fmt.Sprintf("/api/v2/prs/act?run=%d", runID), body)
			}

			t.Run("track attaches a PR the task did not make, without acting on it", func(t *testing.T) {
				id := task("pr act track")
				r := act(prCommentQueueRun(t, id, ""), J{"action": "track", "url": "https://github.com/acme/app/pull/60/files"})
				Status(t, r, 200)
				Eq(t, r.JSON.Get("mode"), "done")
				// canonicalised on the way in — one spelling, or the same PR lands twice
				Eq(t, r.JSON.Get("url"), "https://github.com/acme/app/pull/60")
				Eq(t, prCommentQueueTracking(t, id), A{"https://github.com/acme/app/pull/60"})
				Eq(t, len(prCommentQueueOwned(t, id)), 0, "tracking must never own")
			})

			t.Run("a comment queues behind the review buffer AND attaches the PR first", func(t *testing.T) {
				id := task("pr act comment")
				r := act(prCommentQueueRun(t, id, ""), J{"action": "comment", "url": "https://github.com/acme/app/pull/61", "body": "critical: this breaks callers"})
				Status(t, r, 200)
				Eq(t, r.JSON.Get("mode"), "queued")
				True(t, r.JSON.Get("id").Num() > 0)
				// Attached even though the comment has NOT reached GitHub.
				Eq(t, prCommentQueueTracking(t, id), A{"https://github.com/acme/app/pull/61"})
			})

			t.Run("refuses an owning action from a read-only pr_review, by role not by argument", func(t *testing.T) {
				id := task("pr act ro")
				runID := prCommentQueueRun(t, id, "pr_review")
				prCommentQueueTrack(t, id, "https://github.com/acme/app/pull/62")
				for _, action := range []string{"merge", "close", "create", "ready", "reopen", "request_changes"} {
					r := act(runID, J{"action": action, "title": "t", "body": "b"})
					Status(t, r, 400, action)
					Match(t, errMsg(r), `read-only PR reviewer|does not open one`)
				}
				// ...and the PR it reviews never becomes one it OWNS.
				Eq(t, len(prCommentQueueOwned(t, id)), 0)
			})

			t.Run("rejects an unknown action and a create with nothing to create from", func(t *testing.T) {
				runID := prCommentQueueRun(t, task("pr act shape"), "")
				Status(t, act(runID, J{"action": "rebase"}), 400)
				// `create` runs `gh` for real, so the offline assertion is the shape gate in front of it:
				// no title ⇒ refused before anything is spawned.
				untitled := act(runID, J{"action": "create", "body": "no title", "cwd": "/tmp"})
				Status(t, untitled, 400)
				Match(t, errMsg(untitled), `title`)
			})

			t.Run("create opens the PR in the repo `repo` names, not only the agent's cwd", func(t *testing.T) {
				// A task spans N repos and the agent's cwd is only the PRIMARY worktree — ABC-1358 got
				// nine "No commits between master and <a branch of infra>" refusals because every create
				// ran in widgets. A second repo beside the checkout stands in for infra.
				other, err := os.MkdirTemp("", fmt.Sprintf("sb-pr-act-%d-", os.Getpid()))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.RemoveAll(other) })
				Git(t, other, "init", "-q", "-b", "main")
				Git(t, other, "commit", "-q", "--allow-empty", "-m", "init")
				primary := SeedRepo(t, "")
				second := SeedRepo(t, other)
				runID := prCommentQueueRun(t, SeedTask(t, "pr act repo", primary.Get("id").Int(), second.Get("id").Int()).Get("id").Int(), "")

				// A repo the task has no workspace for is refused, naming the ones it has.
				unknown := act(runID, J{"action": "create", "title": "t", "repo": "nope", "cwd": primary.Get("path")})
				Status(t, unknown, 400)
				Match(t, errMsg(unknown), `isn't one of this task's repos`)
				True(t, strings.Contains(errMsg(unknown), filepath.Base(other)), errMsg(unknown))

				// A known name gets past the repo gate — the next refusal is the title's, which is how
				// the resolution is pinned without spawning `gh`.
				known := act(runID, J{"action": "create", "body": "b", "repo": filepath.Base(other), "cwd": primary.Get("path")})
				Status(t, known, 400)
				Match(t, errMsg(known), `title`)
			})

			t.Run("a task with no PR is told to name one, and can't be redirected off its review", func(t *testing.T) {
				id := task("pr act target")
				runID := prCommentQueueRun(t, id, "")
				none := act(runID, J{"action": "comment", "body": "hi"})
				Status(t, none, 400)
				Match(t, errMsg(none), `tracks no PR`)

				prCommentQueueTrack(t, id, "https://github.com/acme/app/pull/63")
				elsewhere := act(runID, J{"action": "comment", "body": "hi", "url": "https://github.com/acme/other/pull/9"})
				Status(t, elsewhere, 400)
				Match(t, errMsg(elsewhere), `can't target another PR`)
			})
		})

		// The Focus page's Quick Post: the same actions as the `pr` tool, as the USER — no run, no role.
		t.Run("POST /api/v2/tasks/{id}/pr-act (the user's own PR actions)", func(t *testing.T) {
			t.Run("track attaches the PR, canonicalised, without acting on it", func(t *testing.T) {
				id := task("pr-act track")
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/pr-act", id), J{"action": "track", "url": "https://github.com/acme/app/pull/63/files"})
				Status(t, r, 200)
				Eq(t, r.JSON.Get("mode"), "done")
				Eq(t, r.JSON.Get("url"), "https://github.com/acme/app/pull/63")
				Eq(t, prCommentQueueTracking(t, id), A{"https://github.com/acme/app/pull/63"})
				Eq(t, len(prCommentQueueOwned(t, id)), 0, "tracking must never own")
			})

			t.Run("rejects an unknown action and an unknown task", func(t *testing.T) {
				Status(t, Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/pr-act", task("pr-act shape")), J{"action": "rebase"}), 400)
				Status(t, Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/pr-act", 99999999), J{"action": "track", "url": "https://github.com/acme/app/pull/63"}), 404)
			})
		})

		t.Run("POST /api/v2/pr-comments/enqueue (queue_pr_comment hook)", func(t *testing.T) {
			enqueue := func(runID int64, body J) Res {
				return Do(t, "POST", fmt.Sprintf("/api/v2/pr-comments/enqueue?run=%d", runID), body)
			}

			t.Run("a task tracking no PR must name one, which it then tracks; a reviewer can't redirect", func(t *testing.T) {
				id := task("review gate")
				runID := prCommentQueueRun(t, id, "")

				Status(t, enqueue(runID, J{"body": "  "}), 400)

				// A task tracking no PR and naming none can't queue anything.
				ungated := enqueue(runID, J{"body": "looks good"})
				Status(t, ungated, 400)
				Match(t, errMsg(ungated), `tracks no PR — pass pr_url`)

				// Naming a non-PR url is rejected too.
				junk := enqueue(runID, J{"body": "x", "pr_url": "https://github.com/acme/app/issues/9"})
				Status(t, junk, 400)
				Match(t, errMsg(junk), `isn't a GitHub PR url`)

				// Naming a PR queues it AND tracks that PR against the task (canonicalised).
				named := enqueue(runID, J{"body": "nit here", "path": "a.ts", "line": 5, "pr_url": "https://github.com/acme/app/pull/42/files"})
				Status(t, named, 200)
				Eq(t, named.JSON.Get("queued"), true)
				Eq(t, prCommentQueueTracking(t, id), A{"https://github.com/acme/app/pull/42"})

				// Now that the task tracks a PR, omitting pr_url targets it — the spawned reviewer's
				// path — and naming ANOTHER PR is refused.
				Status(t, enqueue(runID, J{"body": "second", "path": "a.ts", "line": 6}), 200)
				redirect := enqueue(runID, J{"body": "elsewhere", "pr_url": "https://github.com/acme/app/pull/43"})
				Status(t, redirect, 400)
				Match(t, errMsg(redirect), `can't target another PR`)

				mine := mineOf(id)
				Eq(t, len(mine), 2)
				for _, row := range mine {
					Eq(t, row.Get("pr_url"), "https://github.com/acme/app/pull/42")
				}
				first := Of(mine).Find(func(i V) bool { return i.Get("body").Str() == "nit here" })
				Eq(t, first.Get("path"), "a.ts")
				Eq(t, first.Get("line"), 5)
				Eq(t, first.Get("side"), "RIGHT")
				for _, row := range mine {
					prCommentQueueCancel(t, row.Get("id").Int())
				}
			})

			t.Run("approve is top-level only and rides the row (legacy flag included)", func(t *testing.T) {
				id := task("approve gate")
				runID := prCommentQueueRun(t, id, "")
				prCommentQueueTrack(t, id, "https://github.com/acme/app/pull/44")
				inline := enqueue(runID, J{"body": "x", "path": "a.ts", "line": 1, "action": "approve"})
				Status(t, inline, 400)
				Match(t, errMsg(inline), `omit path/line`)
				// `approve: true` is the pre-`action` spelling and still means the same thing.
				Status(t, enqueue(runID, J{"body": "nit: fine as is, approving", "approve": true}), 200)
				row := mineOf(id)[0]
				Eq(t, row.Get("action"), "approve")
				True(t, row.Get("path").Null())
				prCommentQueueCancel(t, row.Get("id").Int())
			})

			t.Run("an ordinary agent may queue every action; the read-only reviewer may not", func(t *testing.T) {
				// Anything a human can do to a PR can be QUEUED — the queue is the review.
				id := task("every action")
				runID := prCommentQueueRun(t, id, "worker")
				prCommentQueueTrack(t, id, "https://github.com/acme/app/pull/45")
				for _, action := range []string{"comment", "approve", "request_changes", "close", "merge"} {
					Status(t, enqueue(runID, J{"body": "doing " + action, "action": action}), 200, action)
				}
				var actions []string
				for _, r := range mineOf(id) {
					actions = append(actions, r.Get("action").Str())
				}
				sort.Strings(actions)
				Eq(t, actions, A{"approve", "close", "comment", "merge", "request_changes"})

				// …but the read-only reviewer is held to comment + approve, and the refusal names what
				// it MAY do rather than failing silently.
				ro := task("read-only reviewer")
				roRun := prCommentQueueRun(t, ro, "pr_review")
				prCommentQueueTrack(t, ro, "https://github.com/acme/app/pull/46")
				for _, action := range []string{"request_changes", "close", "merge"} {
					r := enqueue(roRun, J{"body": "doing " + action, "action": action})
					Status(t, r, 400, action)
					Match(t, errMsg(r), `only "comment", "reply" and "approve"`)
				}
				for _, action := range []string{"comment", "approve"} {
					Status(t, enqueue(roRun, J{"body": "doing " + action, "action": action}), 200, action)
				}
				// request_changes without a body says so rather than posting an empty one.
				Status(t, enqueue(runID, J{"body": "   ", "action": "request_changes"}), 400)

				for _, row := range mineOf(id, ro) {
					prCommentQueueCancel(t, row.Get("id").Int())
				}
			})

			t.Run("rejects a partial inline anchor (path without line)", func(t *testing.T) {
				id := task("partial anchor")
				runID := prCommentQueueRun(t, id, "")
				prCommentQueueTrack(t, id, "https://github.com/acme/app/pull/43")
				r := enqueue(runID, J{"body": "x", "path": "a.ts"})
				Status(t, r, 400)
				Match(t, errMsg(r), `both path and line`)
			})
		})

		t.Run("PreToolUse denies direct PR commenting and Slack posting", func(t *testing.T) {
			hook := func(runID int64, command string) Res {
				return Do(t, "POST", fmt.Sprintf("/api/agent-hooks/PreToolUse?run=%d", runID), J{"tool_name": "Bash", "tool_input": J{"command": command}})
			}

			t.Run("blocks gh pr comment / review and gh api writes, naming the tool; reads pass", func(t *testing.T) {
				runID := prCommentQueueRun(t, task("deny gate"), "")
				for _, cmd := range []string{
					"gh pr comment 18005 --body 'looks fine'",
					"cd /tmp/wt\ngh pr review 7 --approve",
					"gh issue comment 7 --body hi",
					"gh pr close 7 --comment 'superseded'",
					"gh api repos/acme/app/pulls/7/comments -f body=x -f path=a.ts",
					"gh api -X PATCH repos/acme/app/pulls/comments/4049175723 -f body=edited",
					"gh api --method POST repos/acme/app/issues/7/comments --input body.json",
					// The curl fallback an agent reaches for when `gh` can't resolve github.com
					// (ABC-1445). Same endpoint, same floor.
					`curl -s --resolve api.github.com:443:140.82.114.5 -H "Authorization: Bearer $(gh auth token)"` +
						" -X POST https://api.github.com/repos/acme/app/pulls/7/reviews -d @review.json",
					`curl https://api.github.com/repos/acme/app/issues/7/comments --data '{"body":"hi"}'`,
					// The merge that walked past the review buffer (task #318, PR #255).
					"export GH_TOKEN=$(gh auth token --user someone 2>/dev/null); gh pr merge 7 --repo acme/app --squash",
				} {
					r := hook(runID, cmd)
					Status(t, r, 200, cmd)
					Eq(t, r.JSON.Get("hookSpecificOutput", "permissionDecision"), "deny", cmd)
					// Claude Code rejects any top-level `decision` but approve|block and then drops the
					// WHOLE reply — the deny above never lands and the command runs.
					True(t, !r.JSON.Has("decision"), cmd)
					// The deny names the `pr` tool — one door for every action, and the reason says
					// WHICH action it caught.
					reason := r.JSON.Get("hookSpecificOutput", "permissionDecisionReason").Str()
					Match(t, reason, "`pr` MCP tool")
					Match(t, reason, `pr\(action: "`)
				}
				for _, cmd := range []string{
					"curl -s -X POST https://slack.com/api/chat.postMessage -H 'Authorization: Bearer $TOK' -d channel=C1 -d text=hi",
					`curl -X POST -H 'Content-type: application/json' --data '{"text":"hi"}' https://hooks.slack.com/services/T0/B0/xyz`,
				} {
					r := hook(runID, cmd)
					Eq(t, r.JSON.Get("hookSpecificOutput", "permissionDecision"), "deny", cmd)
					Match(t, r.JSON.Get("hookSpecificOutput", "permissionDecisionReason").Str(), `slack_post`)
				}
				r := hook(runID, `curl -s -X POST -H "Authorization: Bearer $TOK" https://gmail.googleapis.com/gmail/v1/users/me/messages/send -d @mail.json`)
				Eq(t, r.JSON.Get("hookSpecificOutput", "permissionDecision"), "deny")
				Match(t, r.JSON.Get("hookSpecificOutput", "permissionDecisionReason").Str(), `email_post`)
				// A task session's kill by name meets the same kill guard as the guard route below.
				Eq(t, hook(runID, `pkill -f "next dev"`).JSON.Get("hookSpecificOutput", "permissionDecision"), "deny")
				for _, cmd := range []string{
					"gh api repos/acme/app/pulls/7/comments --jq '.[] | .body'",
					`curl -s -H "Authorization: Bearer $TOK" https://api.github.com/repos/acme/app/pulls/7/comments`,
					"gh pr view 7 --comments",
					"gh pr diff 7",
					"curl -s https://slack.com/api/conversations.history?channel=C1",
					// Reading mail is not sending it.
					`curl -s -H "Authorization: Bearer $TOK" https://gmail.googleapis.com/gmail/v1/users/me/threads`,
				} {
					True(t, !hook(runID, cmd).JSON.Has("hookSpecificOutput"), cmd)
				}
			})

			t.Run("the guard route answers the same for a session with no task (Manager / aux / chat)", func(t *testing.T) {
				guard := func(body J) V { return Do(t, "POST", "/api/agent-hooks/PreToolUse?guard=1", body).JSON }
				bash := func(command string) V { return guard(J{"tool_name": "Bash", "tool_input": J{"command": command}}) }
				Eq(t, bash("gh pr comment 5 --body 'ship it'").Get("hookSpecificOutput", "permissionDecision"), "deny")
				Eq(t, bash("curl https://slack.com/api/chat.postMessage -d text=x").Get("hookSpecificOutput", "permissionDecision"), "deny")
				Eq(t, bash("gh pr view 5"), J{"ok": true})
				// Killing by search or name is denied whoever asks (outbound/kill.go); a recorded pid is not.
				killLoop := bash(`for p in $(lsof -t -d cwd +D /tmp/x); do kill $p; done`)
				Eq(t, killLoop.Get("hookSpecificOutput", "permissionDecision"), "deny")
				Match(t, killLoop.Get("hookSpecificOutput", "permissionDecisionReason").Str(), `pidfile`)
				Eq(t, bash("kill $(cat /tmp/harness.pid)"), J{"ok": true})
				// Not a Bash call at all → nothing to judge.
				Eq(t, guard(J{"tool_name": "Read", "tool_input": J{"file_path": "x"}}), J{"ok": true})
				// A Jira MCP write is the same door as curl (#4820); a read is not.
				mcp := func(tool string) V {
					return guard(J{"tool_name": tool, "tool_input": J{"cloudId": "x", "issueIdOrKey": "ABC-1"}})
				}
				write := mcp("mcp__claude_ai_Atlassian_MCP__editJiraIssue")
				Eq(t, write.Get("hookSpecificOutput", "permissionDecision"), "deny")
				Match(t, write.Get("hookSpecificOutput", "permissionDecisionReason").Str(), `jira_propose`)
				Eq(t, mcp("mcp__claude_ai_Atlassian_MCP__getJiraIssue"), J{"ok": true})
			})
		})

		t.Run("POST /api/v2/prs/track (track_pr hook)", func(t *testing.T) {
			t.Run("tracks a PR against the calling run's task, canonicalised and idempotent", func(t *testing.T) {
				id := task("track_pr")
				runID := prCommentQueueRun(t, id, "")
				r := Do(t, "POST", fmt.Sprintf("/api/v2/prs/track?run=%d", runID), J{"url": "https://github.com/acme/app/pull/99/files#diff-1"})
				Status(t, r, 200)
				Eq(t, r.JSON, J{"tracked": true, "task_id": id, "url": "https://github.com/acme/app/pull/99"})
				Do(t, "POST", fmt.Sprintf("/api/v2/prs/track?run=%d", runID), J{"url": "https://github.com/acme/app/pull/99"})
				tracking := Get(t, fmt.Sprintf("/api/v2/tasks/%d/tracking-prs", id)).Get("items")
				Eq(t, prCommentQueueTracking(t, id), A{"https://github.com/acme/app/pull/99"}, "idempotent per (task, url)")
				// Tracked, never owned — the poller must not drive this task's column.
				Eq(t, tracking.Get(0, "is_tracking"), true)
			})

			t.Run("400s a non-PR url and an unresolvable caller", func(t *testing.T) {
				runID := prCommentQueueRun(t, task("track_pr guards"), "")
				junk := Do(t, "POST", fmt.Sprintf("/api/v2/prs/track?run=%d", runID), J{"url": "https://github.com/acme/app/issues/9"})
				Status(t, junk, 400)
				Match(t, errMsg(junk), `not a GitHub PR url`)
				nobody := Do(t, "POST", "/api/v2/prs/track", J{"url": "https://github.com/acme/app/pull/99"})
				Status(t, nobody, 400)
				Match(t, errMsg(nobody), `resolve the calling task`)
			})
		})

		t.Run("POST /api/v2/prs/review", func(t *testing.T) {
			t.Run("400s a url that isn't a GitHub PR", func(t *testing.T) {
				Status(t, Do(t, "POST", "/api/v2/prs/review", J{"url": "https://github.com/acme/app"}), 400)
			})

			t.Run("400s a PR whose repo StackBoard has not configured", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/prs/review", J{"url": "https://github.com/no-such-owner/no-such-repo/pull/1"})
				Status(t, r, 400)
				Match(t, errMsg(r), `(?i)configured`)
			})
		})

		t.Run("POST /api/v2/prs/recheck", func(t *testing.T) {
			// The nudge itself can't be driven here (it wakes a real PTY); what this pins is the
			// refusal — no open reviewer means recheck must NOT quietly spawn a first one.
			t.Run("400s a PR with no open review session", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/prs/recheck", J{"url": "https://github.com/acme/app/pull/4242"})
				Status(t, r, 400)
				Match(t, errMsg(r), `(?i)no open review`)
			})
		})
	})
}
