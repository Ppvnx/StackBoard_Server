//go:build conformance

package apiv2

// The v2 tasks group (D7): the board resources of M0-F7 — tasks, columns and dependency edges — and
// the per-task detail surface of M0-F8 below them.
//
// End-to-end against the isolated harness host, which is what makes these assertions worth
// anything: the kit validates every response against its declared schema before shipping it, so a
// 200 here means the live payload satisfied the task schema — a drift between the schema and what
// the route actually returns is a 500, not a quietly wrong body.
//
// Deterministic by construction: the board fixtures are the harness's seed repo (a real git repo, no
// network), attached WITHOUT a worktree so nothing is provisioned or garbage-collected on disk, and
// Jira/Slack/GitHub are unconfigured on the test host so every mirror call no-ops.
//
// The detail suites need one thing the board suites do not — a REAL provisioned worktree, since
// "does the base resolve to the repo default rather than the cut-point" has no falsifiable answer
// without one. That fixture builds its own throwaway `git init` repo, adopts a pid-unique key so its
// worktree root can never collide with another's, and removes every trace of itself (worktree, repo
// dir, the two ~/.claude/projects entries provisioning lays down) so a second run starts exactly
// where the first did.

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// tasksPresentation is the presentation check's pattern, applied to LIVE payload keys.
var tasksPresentation = regexp.MustCompile(`(?i)display|formatted|_html|_text`)

// tasksKeys is the full declared surface of a task — pinned so a field cannot appear on the wire
// without this test being updated to say why.
var tasksKeys = A{
	// auto_compact_default / judge_default / manager_default: what each mode's "default" resolves to,
	// so the client's mode dropdown reads "Default (On)".
	"agent", "archived", "auto_compact_default", "auto_compact_mode", "auto_resume_suppressed", "claude_session_id", "column_id",
	"created_at", "depends_on", "description", "done_at", "first_in_progress_at", "folder_id",
	"github_label", "id", "idle_closed", "integration_branch", "jira_assignee_account_id",
	"jira_assignee_email", "jira_assignee_name", "jira_in_sprint", "jira_issue_type", "jira_key",
	"jira_parent_key", "judge_default", "judge_last_at", "judge_last_column", "judge_last_reason", "judge_last_source",
	"judge_mode",
	// M1-F4: the tool signature the task last SPAWNED with — what the per-task Tools picker compares
	// against to warn that a resume re-primes the cache.
	"last_launched_tools", "last_launched_with",
	// M1-F4: the user's newest prompt to this task's session.
	"last_user_prompt",
	"launcher_name",
	// The launcher this task would ACTUALLY spawn: `launcher_name` with the default-launcher fallback
	// AND its waterfall resolved. Derived per read, so a waterfall alias fails over without a write.
	"launcher_resolved",
	"manager_default", "manager_mode",
	// M1-F3: the task's Orchestrator role, null for an ordinary task.
	"orchestrator",
	// When the user last opened the task; null = never, which the board badges NEW. Only
	// `builtin:jira-sync` can file a task that starts null.
	"seen_at",
	"slack_permalink", "title",
	// M1-F4: which MCP servers / Skills / Plugins this task overrides.
	"tool_overrides",
	"updated_at", "workspaces",
}

var tasksWorkspaceKeys = A{"base_branch", "branch_name", "id", "is_primary", "repo_id", "repo_name",
	"repo_ssh_host", "status", "task_id", "use_worktree", "worktree_path"}

// tasksColumns are the ten real columns, in workflow order, and which ones are live lanes.
var tasksColumns = A{
	J{"id": "backlog", "live": false},
	J{"id": "in_progress", "live": true},
	J{"id": "awaiting_feedback", "live": true},
	J{"id": "in_review", "live": false},
	J{"id": "pending_done", "live": false},
	J{"id": "awaiting_user_action", "live": true},
	J{"id": "blocked", "live": false},
	J{"id": "in_testing", "live": true},
	J{"id": "done", "live": false},
	J{"id": "obsolete", "live": false},
}

const (
	// tasksFlushed is text staged and then flushed into the live fixture PTY, which echoes it.
	tasksFlushed = "M0-F8-FLUSHED-INTO-THE-SESSION"
	// tasksMidturn is text flushed while the agent is mid-turn — it waits out the turn.
	tasksMidturn = "M0-F8-FLUSHED-AT-A-WORKING-AGENT"
	// tasksCommand is a slash command flushed mid-turn — it does NOT wait out the turn.
	tasksCommand = "/goal M0-F8-COMMAND-AT-A-WORKING-AGENT"
	// tasksInjected is text pasted straight into the composer, bypassing the queue.
	tasksInjected = "M0-F8-INJECTED-INTO-THE-COMPOSER"
	// tasksScrolled is text flushed right after the user SCROLLED the terminal.
	tasksScrolled = "M0-F8-FLUSHED-AFTER-A-SCROLL"

	// The fixture repo's default branch, and the branch its worktree is cut from. They differ on
	// purpose: that difference IS the base-resolution assertion.
	tasksDefaultBranch = "main"
	tasksCutPoint      = "cut-point"
	// tasksCutPointFile is only on `cut-point`, so it appears in a diff against `main` and does NOT
	// appear in one against the cut-point.
	tasksCutPointFile = "only-on-cut-point.txt"
	// tasksWorktreeFile is committed inside the worktree, so it is in the diff whichever base wins.
	tasksWorktreeFile = "added-in-the-worktree.txt"
)

func tasksPath(id V) string { return fmt.Sprintf("/api/v2/tasks/%d", id.Int()) }

func tasksDelete(t *testing.T, id V) {
	t.Helper()
	Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d", id.Int()), nil)
}

// tasksDetailsName: the 400's details name the failing path.
func tasksDetailsName(body V, path string) bool {
	return body.Get("error", "details").Some(func(d V) bool { return d.Get("path").Str() == path })
}

// tasksBuffer is a run's replay buffer.
func tasksBuffer(t *testing.T, runID int64) string {
	t.Helper()
	return Do(t, "GET", fmt.Sprintf("/api/v2/runs/%d/buffer", runID), nil).JSON.Get("data").Str()
}

func tasksQueue(t *testing.T, id V) V {
	t.Helper()
	return Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/queue", id.Int()), nil).JSON.Get("messages")
}

func TestTasks(t *testing.T) {
	t.Run("api/v2 tasks group", func(t *testing.T) {
		repo := SeedRepo(t, "")
		repoID := repo.Get("id").Int()
		// The task every read case inspects. Later cases mutate it in order.
		task := SeedTask(t, "M0-F7 fixture", repoID)
		taskID := task.Get("id")
		// A second task, used as the blocker on the dependency edge.
		blocker := SeedTask(t, "M0-F7 blocker", repoID)
		blockerID := blocker.Get("id")

		// ── the board (M0-F7) ───────────────────────────────────────────────

		t.Run("GET /api/v2/tasks", func(t *testing.T) {
			t.Run("returns the board's tasks, each validating against its schema", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/tasks", nil)
				// A payload that missed the task schema would come back 500 from the wrapper.
				Eq(t, r.Status, 200, "expected 200, got %d: %s", r.Status, r.Text)
				Eq(t, r.JSON.Get("items").Type(), "array", "a bounded collection is { items: [...] }")
				True(t, !r.JSON.Has("next_cursor"), "the board is bounded — it is not paged")
				mine := r.JSON.Get("items").ByID(taskID)
				True(t, !mine.Null(), "the created task is not in the collection")
				Eq(t, mine.Keys(), tasksKeys)
			})

			t.Run("carries each task's column, workspaces and dependency edges", func(t *testing.T) {
				mine := Get(t, "/api/v2/tasks").Get("items").ByID(taskID)
				Eq(t, mine.Get("column_id"), "backlog")
				Eq(t, mine.Get("workspaces").Len(), 1, "the attached repo rides along, not an N+1 fetch")
				ws := mine.Get("workspaces", 0)
				Eq(t, ws.Keys(), tasksWorkspaceKeys)
				Eq(t, ws.Get("repo_id"), repo.Get("id"))
				Eq(t, ws.Get("repo_name"), repo.Get("name"))
				Eq(t, ws.Get("is_primary"), true, "0/1 is normalised to a real boolean")
				Eq(t, ws.Get("use_worktree"), false)
				Eq(t, mine.Get("depends_on"), A{}, "no edges yet")
			})

			t.Run("returns timestamps as epoch milliseconds, not the row's seconds", func(t *testing.T) {
				mine := Get(t, "/api/v2/tasks").Get("items").ByID(taskID)
				// `task` rows stamp unixepoch() — seconds. A missed conversion would put created_at
				// somewhere in 1970 when read as milliseconds.
				created := mine.Get("created_at").Num()
				True(t, created > 1_600_000_000_000, "created_at %v is not epoch milliseconds", created)
				True(t, created < float64(time.Now().UnixMilli()+60_000), "created_at is in the future")
				Eq(t, mine.Get("done_at"), nil, "an unset timestamp stays null, not 0")
			})

			t.Run("carries no presentation-shaped field on any task", func(t *testing.T) {
				bad := []string{}
				for _, x := range Get(t, "/api/v2/tasks").Get("items").Arr() {
					for _, k := range x.Keys() {
						if tasksPresentation.MatchString(k) {
							bad = append(bad, k)
						}
					}
					for _, w := range x.Get("workspaces").Arr() {
						for _, k := range w.Keys() {
							if tasksPresentation.MatchString(k) {
								bad = append(bad, "workspaces."+k)
							}
						}
					}
				}
				Eq(t, bad, A{})
			})
		})

		t.Run("GET /api/v2/tasks/{id}", func(t *testing.T) {
			t.Run("returns the same resource the collection carries", func(t *testing.T) {
				one := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d", taskID.Int()), nil)
				all := Get(t, "/api/v2/tasks")
				Eq(t, one.Status, 200)
				Eq(t, one.JSON, all.Get("items").ByID(taskID))
			})

			t.Run("404s for a task that does not exist", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/tasks/99999999", nil)
				Eq(t, r.Status, 404)
				Eq(t, r.JSON.Get("error", "code"), "not_found")
				Match(t, r.JSON.Get("error", "message").Str(), `99999999`)
			})

			t.Run("400s for an id that is not an integer", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/tasks/not-a-number", nil)
				Eq(t, r.Status, 400, "an unmatchable id is a bad request, not a missing resource")
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})
		})

		t.Run("GET /api/v2/columns", func(t *testing.T) {
			t.Run("returns the ten real columns in workflow order", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/columns", nil)
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("items"), tasksColumns)
			})

			t.Run("omits the label, the colour and the board-only Epics pseudo-lane", func(t *testing.T) {
				items := Get(t, "/api/v2/columns").Get("items")
				for _, c := range items.Arr() {
					Eq(t, c.Keys(), A{"id", "live"})
				}
				// Not a status; a client derives it from a task's own fields.
				True(t, items.ByID("epics").Null())
			})
		})

		// ── writes ──────────────────────────────────────────────────────────

		t.Run("POST /api/v2/tasks", func(t *testing.T) {
			t.Run("created the fixture with a local key and no worktree", func(t *testing.T) {
				Match(t, task.Get("jira_key").Str(), `^SB-\d+$`)
				Eq(t, task.Get("column_id"), "backlog")
				Eq(t, task.Get("description"), "")
				Eq(t, task.Get("judge_mode"), "default", "the 0/1/2 tri-state is decoded")
			})

			t.Run("validates the body the same way it validates the response", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/tasks", J{"description": "no title"})
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
				True(t, tasksDetailsName(r.JSON, "title"), "details should name the failing path: %s", r.JSON.Get("error", "details"))
			})

			t.Run("rejects an unknown repo id as a bad request, not a 500", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/tasks", J{"title": "bad repo", "repo_ids": A{99999999}})
				Eq(t, r.Status, 400, r.Text)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})
		})

		t.Run("PATCH /api/v2/tasks/{id}", func(t *testing.T) {
			t.Run("edits a field, and the legacy route sees the same write", func(t *testing.T) {
				r := Do(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", taskID.Int()), J{"title": "M0-F7 renamed"})
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("title"), "M0-F7 renamed")
				// The write's answer is not the only witness — the collection sees it too.
				Eq(t, Get(t, "/api/v2/tasks").Get("items").ByID(taskID).Get("title"), "M0-F7 renamed")
			})

			t.Run("moves the task between columns as a field edit", func(t *testing.T) {
				r := Do(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", taskID.Int()), J{"column_id": "in_review"})
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("column_id"), "in_review")
				Eq(t, Get(t, "/api/v2/tasks").Get("items").ByID(taskID).Get("column_id"), "in_review")
			})

			t.Run("changes only what is sent", func(t *testing.T) {
				before := Get(t, tasksPath(taskID))
				body := Do(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", taskID.Int()), J{"judge_mode": "off"}).JSON
				Eq(t, body.Get("judge_mode"), "off")
				Eq(t, body.Get("title"), before.Get("title"))
				Eq(t, body.Get("column_id"), before.Get("column_id"))
				Eq(t, body.Get("manager_mode"), before.Get("manager_mode"))
			})

			// The NEW badge is `seen_at == null`, and ONLY the Jira mirror may produce that: a task
			// the user created is a task the user has seen. Were create to stop stamping it, every
			// card on the board would light up at once.
			t.Run("stamps seen_at on create, and `seen` is an idempotent one-way clear", func(t *testing.T) {
				made := SeedTask(t, "M0-F7 seen fixture", repoID)
				True(t, !made.Get("seen_at").Null(), "a task the user created is never NEW")

				r := Do(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", made.Get("id").Int()), J{"seen": true})
				Eq(t, r.Status, 200, r.Text)
				// Already seen, so the stamp is left alone rather than refreshed — being read is not
				// an edit.
				Eq(t, r.JSON.Get("seen_at"), made.Get("seen_at"))

				// `seen: false` is not a value: there is no un-seeing a task.
				refused := Do(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", made.Get("id").Int()), J{"seen": false})
				Eq(t, refused.Status, 400, refused.Text)
			})

			t.Run("rejects a column that is not one of the nine", func(t *testing.T) {
				r := Do(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", taskID.Int()), J{"column_id": "epics"})
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
				True(t, tasksDetailsName(r.JSON, "column_id"))
			})

			t.Run("404s for a task that does not exist", func(t *testing.T) {
				r := Do(t, "PATCH", "/api/v2/tasks/99999999", J{"title": "ghost"})
				Eq(t, r.Status, 404)
				Eq(t, r.JSON.Get("error", "code"), "not_found")
			})
		})

		t.Run("dependency edges", func(t *testing.T) {
			deps := fmt.Sprintf("/api/v2/tasks/%d/dependencies", taskID.Int())

			t.Run("adds an edge, and the task collection carries it", func(t *testing.T) {
				r := Do(t, "POST", deps, J{"depends_on_task_id": blockerID})
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON, J{"task_id": taskID, "depends_on": A{blockerID}})

				all := Get(t, "/api/v2/tasks").Get("items")
				Eq(t, all.ByID(taskID).Get("depends_on"), A{blockerID})
				Eq(t, all.ByID(blockerID).Get("depends_on"), A{}, "the edge points one way only")
			})

			t.Run("is idempotent", func(t *testing.T) {
				r := Do(t, "POST", deps, J{"depends_on_task_id": blockerID})
				Eq(t, r.Status, 200)
				Eq(t, r.JSON.Get("depends_on"), A{blockerID}, "re-adding is not a conflict")
			})

			t.Run("refuses a self-edge", func(t *testing.T) {
				r := Do(t, "POST", deps, J{"depends_on_task_id": taskID})
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			t.Run("404s on an endpoint that does not exist, rather than writing nothing", func(t *testing.T) {
				r := Do(t, "POST", deps, J{"depends_on_task_id": 99999999})
				Eq(t, r.Status, 404)
				Eq(t, r.JSON.Get("error", "code"), "not_found")
			})

			t.Run("removes an edge by path, and is idempotent about it", func(t *testing.T) {
				edge := fmt.Sprintf("/api/v2/tasks/%d/dependencies/%d", taskID.Int(), blockerID.Int())
				first := Do(t, "DELETE", edge, nil)
				Eq(t, first.Status, 200, first.Text)
				Eq(t, first.JSON, J{"task_id": taskID, "depends_on": A{}})
				again := Do(t, "DELETE", edge, nil)
				Eq(t, again.Status, 200)
				Eq(t, again.JSON.Get("depends_on"), A{})
			})
		})

		t.Run("POST /api/v2/tasks/{id}/duplicate", func(t *testing.T) {
			t.Run("creates a fresh backlog copy, and does not copy the edges", func(t *testing.T) {
				Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/dependencies", taskID.Int()), J{"depends_on_task_id": blockerID})
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/duplicate", taskID.Int()), nil)
				Eq(t, r.Status, 200, r.Text)
				body := r.JSON
				Ne(t, body.Get("id"), taskID)
				Eq(t, body.Get("column_id"), "backlog", "a duplicate starts from scratch")
				Eq(t, body.Get("depends_on"), A{})
				Eq(t, body.Get("workspaces").Len(), 1)
				Eq(t, body.Get("workspaces", 0, "repo_id"), repo.Get("id"))
				Eq(t, body.Keys(), tasksKeys)

				// Clean up the copy so the DELETE case below owns an unrelated row.
				Eq(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d", body.Get("id").Int()), nil).Status, 200)
			})

			t.Run("404s for a task that does not exist", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/tasks/99999999/duplicate", nil)
				Eq(t, r.Status, 404)
				Eq(t, r.JSON.Get("error", "code"), "not_found")
			})
		})

		t.Run("realtime", func(t *testing.T) {
			t.Run("puts a v2 write on the bus the React UI already listens to", func(t *testing.T) {
				// The acceptance clause this covers: a task created by a non-browser client shows up
				// on the running board without anyone reloading it.
				var created V
				payload := EventFrom(t, "/api/events/stream", "task.changed", func(p V) bool {
					return !created.Null() && p.Get("taskId").Is(created.Get("id"))
				}, func() { created = SeedTask(t, "M0-F7 realtime", repoID) }, 20*time.Second)
				Eq(t, payload.Get("taskId"), created.Get("id"))
				tasksDelete(t, created.Get("id"))
			})

			t.Run("emits task.column_changed for a v2 move, like any other move", func(t *testing.T) {
				payload := EventFrom(t, "/api/events/stream", "task.column_changed", func(p V) bool {
					return p.Get("taskId").Is(taskID) && p.Get("column").Str() == "in_testing"
				}, func() {
					Do(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", taskID.Int()), J{"column_id": "in_testing"})
				}, 20*time.Second)
				Eq(t, payload.Get("from"), "in_review")
			})
		})

		t.Run("DELETE /api/v2/tasks/{id}", func(t *testing.T) {
			t.Run("deletes the task, and it leaves the collection too", func(t *testing.T) {
				doomed := SeedTask(t, "M0-F7 doomed", repoID).Get("id")
				r := Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d", doomed.Int()), nil)
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON, J{"deleted": true})

				Eq(t, Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d", doomed.Int()), nil).Status, 404)
				True(t, Get(t, "/api/v2/tasks").Get("items").ByID(doomed).Null(),
					"a deleted task must not still be in the collection")
			})

			t.Run("404s for a task that does not exist", func(t *testing.T) {
				r := Do(t, "DELETE", "/api/v2/tasks/99999999", nil)
				Eq(t, r.Status, 404)
				Eq(t, r.JSON.Get("error", "code"), "not_found")
			})
		})

		// ══ task detail (M0-F8, D7) ═════════════════════════════════════════
		//
		// The git reads are checked against a REAL provisioned worktree, because the two things worth
		// proving about them — that the payload is what `git` itself reports, and that the base is the
		// repo's default branch rather than the worktree's cut-point — are invisible without one.
		//
		// Determinism: the fixture repo is built here with `git init` (no network, no remote), the
		// task adopts a pid-unique key so its worktree can never collide with another's, and cleanup
		// deletes the task (which removes the worktree), the repo dir, and the two
		// `~/.claude/projects` entries provisioning lays down.

		t.Run("task detail: files and diff", func(t *testing.T) {
			// A throwaway repo with `main` (the default) and `cut-point` (one commit ahead of it).
			repoDir := MakeFixtureRepo(t)
			var gitTask V
			var worktree string
			t.Cleanup(func() {
				// Deleting the task removes its worktree; then take the fixture's own droppings with
				// it, so a second run starts exactly where the first did.
				if !gitTask.Null() {
					tasksDelete(t, gitTask.Get("id"))
				}
				CleanupFixture(repoDir, &Live{WorktreePath: worktree})
			})
			Git(t, repoDir, "checkout", "-q", "-b", tasksCutPoint)
			Commit(t, repoDir, tasksCutPointFile, "only on the cut point\n", "the cut point")
			Git(t, repoDir, "checkout", "-q", tasksDefaultBranch)

			gitRepo := API(t, "POST", "/api/v2/repos", J{"path": repoDir})
			Eq(t, gitRepo.Get("default_base"), tasksDefaultBranch, "the fixture repo's default branch")

			// A key of our own, so the worktree root cannot collide with a real task's.
			gitTask = API(t, "POST", "/api/v2/tasks", J{"title": "M0-F8 git fixture", "jira_key": fmt.Sprintf("SBF8T%d-1", os.Getpid())})
			id := gitTask.Get("id").Int()

			// Attaching provisions, and `base_branch` is the CUT-POINT — deliberately not the repo
			// default, so "which base does a read resolve to" has a falsifiable answer.
			attached := Do(t, "POST", "/api/v2/workspaces", J{
				"task_id": id, "repo_id": gitRepo.Get("id"), "use_worktree": true, "base_branch": tasksCutPoint,
			})
			Eq(t, attached.Status, 200, "attach failed: %s", attached.Text)
			worktree = attached.JSON.Get("worktree_path").Str()
			True(t, worktree != "", "the workspace must be provisioned for these cases to mean anything")
			_, err := os.Stat(filepath.Join(worktree, ".git"))
			True(t, err == nil, "no worktree at %s", worktree)

			// Work in the worktree, as an agent would.
			Commit(t, worktree, tasksWorktreeFile, "written by the agent\n", "the agent's commit")

			sorted := func(s []string) []string { sort.Strings(s); return s }

			t.Run("resolves the base to the repo's default branch, not the worktree's cut-point", func(t *testing.T) {
				r := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/files", id), nil)
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("base"), tasksDefaultBranch,
					"the base must be the repo default; the cut-point %s is what a naive read returns", tasksCutPoint)
				Ne(t, r.JSON.Get("base"), tasksCutPoint)
				Eq(t, r.JSON.Get("repo_id"), gitRepo.Get("id"))
				Eq(t, r.JSON.Get("scope"), "branch", "branch scope is the default")
				Match(t, r.JSON.Get("branch").Str(), `(?i)sbf8t`, "the worktree's own branch, not the base")
			})

			t.Run("reads the worktree, and the diff against the default base spans BOTH commits", func(t *testing.T) {
				body := Get(t, fmt.Sprintf("/api/v2/tasks/%d/files", id))
				// ls-files in the worktree: everything committed on the branch.
				Eq(t, sorted(body.Get("files").Strs()), sorted([]string{"README.md", tasksCutPointFile, tasksWorktreeFile}))

				changed := func(path string) V {
					return body.Get("changed").Find(func(c V) bool { return c.Get("path").Str() == path })
				}
				// The cut-point's commit is only in the range when the base is `main`. Against
				// `cut-point` this file would be absent — which is exactly the bug the base rule
				// exists to prevent.
				True(t, !changed(tasksCutPointFile).Null(), "the base is not %s after all", tasksDefaultBranch)
				wf := changed(tasksWorktreeFile)
				True(t, !wf.Null())
				Eq(t, wf.Get("status"), "added")
				Eq(t, wf.Get("additions"), 1)
				Eq(t, wf.Get("deletions"), 0)
			})

			t.Run("narrows to the cut-point base when asked, proving ?base= is honoured", func(t *testing.T) {
				body := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/files?base=%s", id, tasksCutPoint), nil).JSON
				Eq(t, body.Get("base"), tasksCutPoint)
				paths := []string{}
				for _, c := range body.Get("changed").Arr() {
					paths = append(paths, c.Get("path").Str())
				}
				Eq(t, paths, A{tasksWorktreeFile}, "against the cut-point only the agent's commit shows")
			})

			t.Run("agrees with git itself about the changed set", func(t *testing.T) {
				// An INDEPENDENT oracle: `git` is what the retired legacy route was reading anyway,
				// and it cannot drift with the code under test.
				base := tasksDefaultBranch
				mine := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/files?base=%s", id, base), nil).JSON
				got := []string{}
				for _, c := range mine.Get("changed").Arr() {
					got = append(got, fmt.Sprintf("%s %d %d", c.Get("path").Str(), c.Get("additions").Int(), c.Get("deletions").Int()))
				}
				want := []string{}
				for _, line := range strings.Split(strings.TrimSpace(Git(t, worktree, "diff", "--numstat", base+"...HEAD")), "\n") {
					if line == "" {
						continue
					}
					f := strings.Split(line, "\t")
					adds, _ := strconv.Atoi(f[0])
					dels, _ := strconv.Atoi(f[1])
					want = append(want, fmt.Sprintf("%s %d %d", f[len(f)-1], adds, dels))
				}
				Eq(t, sorted(got), sorted(want), "the changed set must be what git reports for the same range")
				tracked := []string{}
				for _, f := range strings.Split(strings.TrimSpace(Git(t, worktree, "ls-files")), "\n") {
					if f != "" {
						tracked = append(tracked, f)
					}
				}
				Eq(t, sorted(mine.Get("files").Strs()), sorted(tracked), "the tracked tree must be identical")
			})

			t.Run("ships the unified diff git itself produces, byte for byte", func(t *testing.T) {
				base := tasksDefaultBranch
				mine := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/diff?base=%s", id, base), nil).JSON
				diff := mine.Get("diff").Str()
				Eq(t, diff, Git(t, worktree, "diff", base+"...HEAD"), "the unified diff must be byte-identical to git's own")
				True(t, strings.Contains(diff, tasksWorktreeFile), "and it must not be empty")
				True(t, strings.Contains(diff, tasksCutPointFile))
				Eq(t, mine.Get("base"), base)
				Eq(t, mine.Get("path"), nil)
			})

			t.Run("narrows the diff to one file with ?path=", func(t *testing.T) {
				body := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/diff?base=%s&path=%s", id, tasksDefaultBranch, tasksWorktreeFile), nil).JSON
				diff := body.Get("diff").Str()
				Eq(t, body.Get("path"), tasksWorktreeFile)
				True(t, strings.Contains(diff, tasksWorktreeFile))
				True(t, !strings.Contains(diff, tasksCutPointFile), "the other file must be excluded")
				Eq(t, diff, Git(t, worktree, "diff", tasksDefaultBranch+"...HEAD", "--", tasksWorktreeFile),
					"…and it is git's own single-file diff, byte for byte")
			})

			t.Run("widens every hunk with ?context= (git's -U)", func(t *testing.T) {
				body := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/diff?base=%s&path=%s&context=100000", id, tasksDefaultBranch, tasksWorktreeFile), nil).JSON
				Eq(t, body.Get("diff").Str(), Git(t, worktree, "diff", "-U100000", tasksDefaultBranch+"...HEAD", "--", tasksWorktreeFile))
				Eq(t, Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/diff?context=-1", id), nil).Status, 400)
			})

			t.Run("sees an untracked file in the working scope", func(t *testing.T) {
				scratch := filepath.Join(worktree, "scratch.txt")
				if err := os.WriteFile(scratch, []byte("uncommitted\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				defer os.Remove(scratch)
				body := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/files?scope=working", id), nil).JSON
				Eq(t, body.Get("scope"), "working")
				c := body.Get("changed").Find(func(c V) bool { return c.Get("path").Str() == "scratch.txt" })
				True(t, !c.Null(), "an untracked file belongs to the working scope")
				Eq(t, c.Get("status"), "untracked")
			})

			t.Run("rejects a scope that is not one of the two", func(t *testing.T) {
				r := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/files?scope=everything", id), nil)
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			t.Run("404s a task with no workspace at all", func(t *testing.T) {
				orphan := SeedTask(t, "M0-F8 orphan", gitRepo.Get("id").Int()).Get("id").Int()
				// Detach what create attached, leaving a task with nothing to read.
				for _, w := range Get(t, fmt.Sprintf("/api/v2/workspaces?task_id=%d", orphan)).Get("items").Arr() {
					Do(t, "DELETE", fmt.Sprintf("/api/v2/workspaces/%d", w.Get("id").Int()), nil)
				}
				r := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/files", orphan), nil)
				Eq(t, r.Status, 404, r.Text)
				Eq(t, r.JSON.Get("error", "code"), "not_found")
				Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d", orphan), nil)
			})
		})

		t.Run("task detail: the message queue", func(t *testing.T) {
			queued := SeedTask(t, "M0-F8 queue fixture", repoID).Get("id")
			t.Cleanup(func() { tasksDelete(t, queued) })
			queue := fmt.Sprintf("/api/v2/tasks/%d/queue", queued.Int())
			stage := func(t *testing.T, message string) Res { return Do(t, "POST", queue, J{"message": message}) }

			t.Run("starts empty", func(t *testing.T) {
				r := Do(t, "GET", queue, nil)
				Eq(t, r.Status, 200, r.Text)
				// flush_fire_at is null with no live idle session to arm a flush against.
				Eq(t, r.JSON, J{"task_id": queued, "messages": A{}, "flush_fire_at": nil})
			})

			t.Run("stages a message, and a fresh read sees it", func(t *testing.T) {
				r := stage(t, "  first  ")
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("messages"), A{"first"}, "the message is trimmed, and nothing is sent yet")

				// The write's answer is not the only witness — re-read the resource.
				Eq(t, tasksQueue(t, queued), A{"first"})
			})

			t.Run("appends in order", func(t *testing.T) {
				Eq(t, stage(t, "second").JSON.Get("messages"), A{"first", "second"})
			})

			t.Run("re-queueing a staged message moves it rather than duplicating it", func(t *testing.T) {
				// The queue is a set: the old copy is dropped and the new one appended, so the agent
				// can never be handed the same prompt twice.
				Eq(t, stage(t, "first").JSON.Get("messages"), A{"second", "first"})
				Eq(t, tasksQueue(t, queued), A{"second", "first"})

				// Put the order back for the index-removal tests below.
				Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d/queue?index=1", queued.Int()), nil)
				Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d/queue?index=0", queued.Int()), nil)
				stage(t, "first")
				stage(t, "second")
			})

			t.Run("rejects an empty message", func(t *testing.T) {
				r := stage(t, "   ")
				Eq(t, r.Status, 400)
				True(t, tasksDetailsName(r.JSON, "message"))
			})

			t.Run("removes one by index", func(t *testing.T) {
				r := Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d/queue?index=0", queued.Int()), nil)
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("messages"), A{"second"})
			})

			t.Run("rejects a bad index rather than silently clearing", func(t *testing.T) {
				r := Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d/queue?index=-1", queued.Int()), nil)
				Eq(t, r.Status, 400, r.Text)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
				Eq(t, tasksQueue(t, queued), A{"second"})
			})

			t.Run("clears the whole queue when no index is given", func(t *testing.T) {
				Eq(t, Do(t, "DELETE", queue, nil).JSON.Get("messages"), A{})
				Eq(t, tasksQueue(t, queued), A{})
			})

			t.Run("refuses to flush an empty queue", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/queue/flush", queued.Int()), nil)
				Eq(t, r.Status, 400, r.Text)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			t.Run("refuses to flush with no live session — a conflict, not a bad request", func(t *testing.T) {
				stage(t, "nobody is listening")
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/queue/flush", queued.Int()), nil)
				Eq(t, r.Status, 409, r.Text)
				Eq(t, r.JSON.Get("error", "code"), "conflict")
				// The refusal must not eat the queue.
				Eq(t, tasksQueue(t, queued), A{"nobody is listening"})
				Do(t, "DELETE", queue, nil)
			})

			t.Run("404s every queue verb for a task that does not exist", func(t *testing.T) {
				for _, c := range [][2]string{
					{"GET", "/api/v2/tasks/99999999/queue"},
					{"DELETE", "/api/v2/tasks/99999999/queue"},
					{"POST", "/api/v2/tasks/99999999/queue/flush"},
				} {
					Eq(t, Do(t, c[0], c[1], nil).Status, 404, "%s %s", c[0], c[1])
				}
			})
		})

		t.Run("task detail: the scratchpad", func(t *testing.T) {
			padded := SeedTask(t, "M0-F8 pastebin fixture", repoID).Get("id")
			t.Cleanup(func() { tasksDelete(t, padded) })
			pastebin := fmt.Sprintf("/api/v2/tasks/%d/pastebin", padded.Int())

			t.Run("round-trips through v2, and the legacy route sees the same text", func(t *testing.T) {
				Eq(t, Do(t, "GET", pastebin, nil).JSON, J{"task_id": padded, "content": ""})

				written := Do(t, "PUT", pastebin, J{"content": "## notes\nsomething worth keeping\n"})
				Eq(t, written.Status, 200, written.Text)
				Eq(t, written.JSON.Get("content"), "## notes\nsomething worth keeping\n")

				Eq(t, Do(t, "GET", pastebin, nil).JSON.Get("content"), "## notes\nsomething worth keeping\n")
			})

			t.Run("rejects a non-string body", func(t *testing.T) {
				r := Do(t, "PUT", pastebin, J{"content": 42})
				Eq(t, r.Status, 400)
				True(t, tasksDetailsName(r.JSON, "content"))
			})
		})

		t.Run("task detail: PRs and CI", func(t *testing.T) {
			const pr = "https://github.com/Acme/StackBoard/pull/424242"
			owner := SeedTask(t, "M0-F8 pr fixture", repoID).Get("id")
			sibling := SeedTask(t, "M0-F8 pr sibling", repoID).Get("id")
			t.Cleanup(func() { tasksDelete(t, owner); tasksDelete(t, sibling) })

			t.Run("attaches a PR, normalising the url", func(t *testing.T) {
				// A `/files` deep link, as pasted from a browser tab.
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/prs", owner.Int()), J{"url": pr + "/files#diff-abc"})
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("task_id"), owner)
				Eq(t, r.JSON.Get("items").Len(), 1)
				Eq(t, r.JSON.Get("items", 0, "url"), pr, "normalised to the canonical form")
				True(t, r.JSON.Get("items", 0, "created_at").Num() > 1_600_000_000_000, "epoch milliseconds, not seconds")
			})

			t.Run("is idempotent about re-attaching the same PR", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/prs", owner.Int()), J{"url": pr})
				Eq(t, r.JSON.Get("items").Len(), 1)
			})

			t.Run("rejects a url that is not a GitHub PR", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/prs", owner.Int()), J{"url": "https://example.com/not/a/pr"})
				Eq(t, r.Status, 400, r.Text)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			t.Run("refuses to detach the only link to a PR", func(t *testing.T) {
				r := Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d/prs?url=%s", owner.Int(), url.QueryEscape(pr)), nil)
				Eq(t, r.Status, 400, r.Text)
				Match(t, r.JSON.Get("error", "message").Str(), `only link`)
			})

			t.Run("detaches once a sibling task also tracks it", func(t *testing.T) {
				Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/prs", sibling.Int()), J{"url": pr})
				r := Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d/prs?url=%s", owner.Int(), url.QueryEscape(pr)), nil)
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("items"), A{})
				// The sibling's link survives — detaching is per-task.
				theirs := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/prs", sibling.Int()), J{"url": pr})
				Eq(t, theirs.JSON.Get("items").Len(), 1)
			})

			t.Run("requires a ?url= to detach", func(t *testing.T) {
				Eq(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d/prs", owner.Int()), nil).Status, 400)
			})

			t.Run("reports an un-polled PR as a known-nothing resource, not an error", func(t *testing.T) {
				r := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/ci", sibling.Int()), nil)
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("prs").Len(), 1)
				p := r.JSON.Get("prs", 0)
				Eq(t, p.Get("url"), pr)
				// The poller owns the gh subprocesses; nothing has polled this fake PR, so every field
				// is null. Reaching gh from a test would make it flaky.
				Eq(t, p.Get("number"), nil)
				Eq(t, p.Get("state"), nil)
				Eq(t, p.Get("checks"), J{"passed": 0, "failed": 0, "pending": 0})
				Eq(t, p.Get("ask_review_posted"), false)
				Eq(t, r.JSON.Get("runs"), A{})
			})

			t.Run("carries no presentation-shaped field", func(t *testing.T) {
				for _, p := range Get(t, fmt.Sprintf("/api/v2/tasks/%d/ci", sibling.Int())).Get("prs").Arr() {
					for _, k := range p.Keys() {
						True(t, !tasksPresentation.MatchString(k), k)
					}
				}
			})

			t.Run("404s the CI read for a task that does not exist", func(t *testing.T) {
				Eq(t, Do(t, "GET", "/api/v2/tasks/99999999/ci", nil).Status, 404)
			})
		})

		t.Run("task detail: tracked PRs", func(t *testing.T) {
			const pr = "https://github.com/Acme/StackBoard/pull/525252"
			a := SeedTask(t, "tracking fixture A", repoID).Get("id")
			b := SeedTask(t, "tracking fixture B", repoID).Get("id")
			t.Cleanup(func() { tasksDelete(t, a); tasksDelete(t, b) })

			t.Run("tracks a PR (is_tracking, normalised url) and is idempotent", func(t *testing.T) {
				first := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/tracking-prs", a.Int()), J{"url": pr + "/files#diff-1"})
				Eq(t, first.Status, 200, first.Text)
				Eq(t, first.JSON.Get("items").Len(), 1)
				Eq(t, first.JSON.Get("items", 0, "url"), pr, "normalised")
				Eq(t, first.JSON.Get("items", 0, "is_tracking"), true, "flagged as tracked, not owned")
				again := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/tracking-prs", a.Int()), J{"url": pr})
				Eq(t, again.JSON.Get("items").Len(), 1, "idempotent per (task, url)")
			})

			t.Run("lets MANY tasks track the same PR (no sibling guard)", func(t *testing.T) {
				Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/tracking-prs", b.Int()), J{"url": pr})
				// Untracking is per-task and never blocked, even as the only link.
				del := Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d/tracking-prs?url=%s", b.Int(), url.QueryEscape(pr)), nil)
				Eq(t, del.Status, 200, del.Text)
				Eq(t, del.JSON.Get("items"), A{})
				stillA := Get(t, fmt.Sprintf("/api/v2/tasks/%d/tracking-prs", a.Int())).Get("items")
				Eq(t, stillA.Len(), 1)
				Eq(t, stillA.Get(0, "url"), pr, "A's tracking survives")
			})

			t.Run("rejects a non-PR url and requires ?url= to untrack", func(t *testing.T) {
				bad := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/tracking-prs", a.Int()), J{"url": "https://example.com/nope"})
				Eq(t, bad.Status, 400, bad.Text)
				Eq(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d/tracking-prs", a.Int()), nil).Status, 400)
			})

			t.Run("surfaces a tracked PR on GET /api/v2/prs with is_tracking true", func(t *testing.T) {
				row := Get(t, "/api/v2/prs").Get("items").Find(func(p V) bool {
					return p.Get("url").Str() == pr && p.Get("task_id").Is(a)
				})
				True(t, !row.Null(), "the tracked PR appears in the PRs list")
				Eq(t, row.Get("is_tracking"), true)
			})
		})

		t.Run("task detail: manager decisions", func(t *testing.T) {
			decided := SeedTask(t, "M0-F8 decision fixture", repoID).Get("id")
			t.Cleanup(func() { tasksDelete(t, decided) })
			Do(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", decided.Int()), J{"column_id": "awaiting_feedback"})
			decisions := fmt.Sprintf("/api/v2/tasks/%d/decisions", decided.Int())

			t.Run("starts empty", func(t *testing.T) {
				r := Do(t, "GET", decisions, nil)
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("items"), A{})
			})

			t.Run("logs one, and stamps it on the task's verdict banner", func(t *testing.T) {
				r := Do(t, "POST", decisions, J{"summary": "Answered the reviewer; nothing else to do."})
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("task_id"), decided)
				Eq(t, r.JSON.Get("notification_id"), nil)
				True(t, r.JSON.Get("created_at").Num() > 1_600_000_000_000, "epoch milliseconds, not the row's seconds")

				// A decision IS a verdict — without this the banner keeps a stale one.
				got := Get(t, tasksPath(decided))
				Eq(t, got.Get("judge_last_source"), "manager")
				Eq(t, got.Get("judge_last_reason"), "Answered the reviewer; nothing else to do.")
				Eq(t, got.Get("judge_last_column"), "awaiting_feedback", "the CURRENT column, not a move")
				Eq(t, got.Get("column_id"), "awaiting_feedback", "logging a decision does not move the lane")

				// The log is readable as its own collection, not only off the write.
				log := Get(t, decisions).Get("items")
				Eq(t, log.Len(), 1)
				Eq(t, log.Get(0, "id"), r.JSON.Get("id"))
			})

			t.Run("lists newest first", func(t *testing.T) {
				Do(t, "POST", decisions, J{"summary": "And then this."})
				summaries := []string{}
				for _, d := range Get(t, decisions).Get("items").Arr() {
					summaries = append(summaries, d.Get("summary").Str())
				}
				Eq(t, summaries, A{"And then this.", "Answered the reviewer; nothing else to do."})
			})

			t.Run("rejects an empty summary", func(t *testing.T) {
				r := Do(t, "POST", decisions, J{"summary": "  "})
				Eq(t, r.Status, 400)
				True(t, tasksDetailsName(r.JSON, "summary"))
			})
		})

		t.Run("task detail: the launcher field", func(t *testing.T) {
			launched := SeedTask(t, "M0-F8 launcher fixture", repoID).Get("id")
			t.Cleanup(func() { tasksDelete(t, launched) })
			patch := fmt.Sprintf("/api/v2/tasks/%d", launched.Int())

			t.Run("pins a configured launcher, and the legacy route sees it", func(t *testing.T) {
				// `default_launcher` is by definition one a task can actually spawn under, so it
				// passes the interactive check without this test having to redo it.
				name := Get(t, "/api/v2/launchers").Get("default_launcher")
				True(t, name.Str() != "", "the host must ship at least one interactive launcher")

				r := Do(t, "PATCH", patch, J{"launcher_name": name})
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("launcher_name"), name)
				Eq(t, Get(t, tasksPath(launched)).Get("launcher_name"), name)
			})

			t.Run("clears it with null", func(t *testing.T) {
				Eq(t, Do(t, "PATCH", patch, J{"launcher_name": nil}).JSON.Get("launcher_name"), nil)
			})

			t.Run("refuses a launcher that is not configured", func(t *testing.T) {
				r := Do(t, "PATCH", patch, J{"launcher_name": "no-such-launcher"})
				Eq(t, r.Status, 400, r.Text)
				Match(t, r.JSON.Get("error", "message").Str(), `unknown launcher`)
			})
		})

		// The PR's own patch, so a self-review happens in the client.
		//
		// No 200 here: it shells out to `gh pr diff`, and a fixture PR does not exist on GitHub. What
		// IS worth pinning is the guard — the url must be one the task already owns or tracks,
		// because this route reads a repo through the board's `gh` credentials and must not become a
		// way to read any repo they can see.
		t.Run("task detail: the pull request's diff", func(t *testing.T) {
			diffable := SeedTask(t, "pr-diff fixture", repoID).Get("id")
			t.Cleanup(func() { tasksDelete(t, diffable) })

			t.Run("404s a task that does not exist", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/tasks/99999999/pr-diff", nil)
				Eq(t, r.Status, 404, r.Text)
				Eq(t, r.JSON.Get("error", "code"), "not_found")
			})

			t.Run("refuses a task with no pull request on it", func(t *testing.T) {
				r := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/pr-diff", diffable.Int()), nil)
				Eq(t, r.Status, 400, r.Text)
				Match(t, r.JSON.Get("error", "message").Str(), `no pull request`)
			})

			t.Run("refuses a url this task neither owns nor tracks", func(t *testing.T) {
				u := url.QueryEscape("https://github.com/acme/secrets/pull/1")
				r := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/pr-diff?url=%s", diffable.Int(), u), nil)
				Eq(t, r.Status, 400, r.Text)
				Match(t, r.JSON.Get("error", "message").Str(), `not attached to this task`)
			})
		})

		// Who to ask for a review: a per-repo habit, read from the reviews the poller already stored
		// rather than guessed. The Slack half of each row is best-effort (this host has no Slack), so
		// what is pinned here is the ranking and the filtering.
		t.Run("task detail: who usually reviews this repo", func(t *testing.T) {
			const suggestRepo = "https://github.com/acme/suggest"
			suggesting := SeedTask(t, "review-suggestions fixture", repoID).Get("id")
			t.Cleanup(func() { tasksDelete(t, suggesting) })
			review := func(login, typename, at string) J {
				return J{"author": J{"login": login, "__typename": typename}, "submittedAt": at}
			}
			snap := func(u string, reviews A) {
				Exec(t, `INSERT INTO pr_snapshot (url, state, reviews_json) VALUES (?, 'OPEN', ?)`, u, Of(reviews).String())
			}
			snap(suggestRepo+"/pull/1", A{
				// Twice on one PR is ONE data point about who reviews here.
				review("octo", "User", "2026-10-01T10:00:00Z"),
				review("octo", "User", "2026-10-01T11:00:00Z"),
				review("sonar", "Bot", "2026-10-02T10:00:00Z"),
			})
			snap(suggestRepo+"/pull/2", A{
				review("octo", "User", "2026-10-05T10:00:00Z"),
				review("newer", "User", "2026-10-09T10:00:00Z"),
			})
			// A different repo must not leak into this one's suggestions.
			snap("https://github.com/acme/elsewhere/pull/3", A{review("stranger", "User", "2026-10-10T10:00:00Z")})
			Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/prs", suggesting.Int()), J{"url": suggestRepo + "/pull/9"})
			suggestions := func(t *testing.T) Res {
				return Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/review-suggestions?url=%s", suggesting.Int(), url.QueryEscape(suggestRepo+"/pull/9")), nil)
			}
			byLogin := func(items V, login string) V {
				return items.Find(func(i V) bool { return i.Get("login").Str() == login })
			}

			t.Run("suggests this repo's reviewers, and says why, and drops the bots", func(t *testing.T) {
				r := suggestions(t)
				Eq(t, r.Status, 200, r.Text)
				items := r.JSON.Get("items")
				logins := []string{}
				for _, i := range items.Arr() {
					logins = append(logins, i.Get("login").Str())
				}
				sort.Strings(logins)
				Eq(t, logins, A{"newer", "octo"}, "`sonar` is a Bot and `stranger` reviews another repo")
				octo := byLogin(items, "octo")
				Eq(t, octo.Get("kind"), "user")
				// Two PRs, not the three reviews they left on them.
				Match(t, strings.Join(octo.Get("reasons").Strs(), " "), `reviews this repo \(2 PRs\)`)
				True(t, octo.Get("score").Num() > 0)
				// Nothing is a code owner here (no local clone of acme/suggest), and that must cost
				// the list nothing — the other sources still answer.
				True(t, !items.Some(func(i V) bool {
					return i.Get("reasons").Some(func(r V) bool { return strings.Contains(r.Str(), "code owner") })
				}))
			})

			t.Run("learns from who the user actually asks", func(t *testing.T) {
				// The habit: two asks for someone who has never reviewed here at all.
				Exec(t, `INSERT INTO reviewer_tag (repo, login) VALUES (?, ?)`, "acme/suggest", "habit")
				Exec(t, `INSERT INTO reviewer_tag (repo, login) VALUES (?, ?)`, "acme/suggest", "habit")
				items := suggestions(t).JSON.Get("items")
				habit := byLogin(items, "habit")
				True(t, !habit.Null(), "someone you keep asking is a suggestion even with no review history")
				Match(t, strings.Join(habit.Get("reasons").Strs(), " "), `asked them before \(2×\)`)
				True(t, habit.Get("score").Num() > byLogin(items, "octo").Get("score").Num(),
					"your own habit outweighs the inference")
			})

			t.Run("refuses to put a reviewer on a PR this task does not have", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/reviewers", suggesting.Int()), J{
					"url": "https://github.com/acme/secrets/pull/1", "logins": A{"octo"},
				})
				Eq(t, r.Status, 400, r.Text)
				Match(t, r.JSON.Get("error", "message").Str(), `not attached to this task`)
			})

			t.Run("refuses a url this task neither owns nor tracks", func(t *testing.T) {
				u := url.QueryEscape("https://github.com/acme/secrets/pull/1")
				r := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/review-suggestions?url=%s", suggesting.Int(), u), nil)
				Eq(t, r.Status, 400, r.Text)
				Match(t, r.JSON.Get("error", "message").Str(), `not attached to this task`)
			})
		})

		t.Run("task detail: starting the session", func(t *testing.T) {
			startable := SeedTask(t, "M0-F8 start fixture", repoID).Get("id")
			t.Cleanup(func() { tasksDelete(t, startable) })

			t.Run("404s a task that does not exist", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/tasks/99999999/start", nil)
				Eq(t, r.Status, 404, r.Text)
				Eq(t, r.JSON.Get("error", "code"), "not_found")
			})

			t.Run("refuses to start a task with no repo attached", func(t *testing.T) {
				bare := API(t, "POST", "/api/v2/tasks", J{"title": "M0-F8 repo-less"}).Get("id")
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/start", bare.Int()), nil)
				Eq(t, r.Status, 400, r.Text)
				Match(t, r.JSON.Get("error", "message").Str(), `attach at least one repo`)
				// Refusing must not have moved it out of backlog.
				Eq(t, Get(t, tasksPath(bare)).Get("column_id"), "backlog")
				tasksDelete(t, bare)
			})

			t.Run("rejects a resume_run_id that is not this task's", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/start", startable.Int()), J{"resume_run_id": 99999999})
				Eq(t, r.Status, 404, r.Text)
			})

			t.Run("takes a first-message prompt, and a refused start leaves nothing queued", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/start", startable.Int()), J{
					"resume_run_id": 99999999, "prompt": "Please investigate the following alerts:",
				})
				Eq(t, r.Status, 404)
				Eq(t, tasksQueue(t, startable), A{})
			})
		})

		t.Run("task detail: flushing into a live session", func(t *testing.T) {
			// A live PTY, from the harness's own fixture: a real daemon session running `cat`, so
			// anything written to it echoes straight back into the replay buffer. Deliberately NOT a
			// launcher registered in settings — settings are process-wide on the shared host.
			live := SeedTask(t, "M0-F8 live fixture", repoID).Get("id")
			// Deleting the task stops the PTY, so nothing is left for the next test. SeedRun's cwd
			// (the temp dir) is what keeps the stop's cwd sweep off this checkout.
			t.Cleanup(func() { tasksDelete(t, live) })
			runID, _ := SeedRun(t, live.Int(), "")
			start := fmt.Sprintf("/api/v2/tasks/%d/start", live.Int())
			queue := fmt.Sprintf("/api/v2/tasks/%d/queue", live.Int())
			flush := func(t *testing.T) Res {
				return Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/queue/flush", live.Int()), nil)
			}
			hook := func(t *testing.T, event string, body J) {
				Do(t, "POST", fmt.Sprintf("/api/agent-hooks/%s?run=%d", event, runID), body)
			}
			drained := func(t *testing.T, what string) {
				Until(t, what, 20*time.Second, func() bool { return tasksQueue(t, live).Len() == 0 })
			}
			landed := func(t *testing.T, text, what string) {
				Until(t, what, 20*time.Second, func() bool { return strings.Contains(tasksBuffer(t, runID), text) })
			}

			t.Run("refuses a start while that session is live", func(t *testing.T) {
				before := Get(t, tasksPath(live))
				r := Do(t, "POST", start, nil)
				Eq(t, r.Status, 409, r.Text)
				Eq(t, r.JSON.Get("error", "code"), "conflict")
				// A refusal must leave the row exactly as it was.
				Eq(t, Get(t, tasksPath(live)), before)
			})

			t.Run("answers the same refusal through the run collection — one implementation", func(t *testing.T) {
				// POST /api/v2/tasks/{id}/start and POST /api/v2/runs are the same act on the same
				// rows, sharing one start path. The successful spawn is covered end to end by the runs
				// lifecycle suite; here the point is that both doors reach it.
				viaRuns := Do(t, "POST", "/api/v2/runs", J{"task_id": live})
				viaTask := Do(t, "POST", start, nil)
				Eq(t, viaRuns.Status, viaTask.Status)
				Eq(t, viaRuns.JSON, viaTask.JSON)
			})

			t.Run("flushes the queue into the live session, and the queue empties", func(t *testing.T) {
				staged := Do(t, "POST", queue, J{"message": tasksFlushed})
				Eq(t, staged.JSON.Get("messages"), A{tasksFlushed}, "queued, not sent")

				r := flush(t)
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("task_id"), live)
				Eq(t, r.JSON.Get("run_id"), runID, "the live run the batch is written into")
				Eq(t, r.JSON.Get("messages"), A{tasksFlushed}, "the batch the flush drew from")

				// The write is deferred by a settle window and pops the head, so the proof is the
				// queue emptying and the text landing in the PTY — which echoes it.
				drained(t, "the flushed message to leave the queue")
				landed(t, tasksFlushed, "the flushed message to reach the PTY")

				// And a fresh read of the queue agrees — one flush, one empty queue.
				Eq(t, tasksQueue(t, live), A{})
			})

			t.Run("accepts a flush at a MID-TURN agent and sends it when the turn ends", func(t *testing.T) {
				// A hook other than Stop opens the run's working heartbeat — the same signal the
				// can-send-now check reads. This used to be a 409 ("the agent is mid-turn — the queue
				// sends when the turn ends"), which made sending a `/goal` at a working agent read as
				// an error; "send now" now means "as soon as the session can take it", so the request
				// is accepted and waited out.
				hook(t, "PreToolUse", J{"tool_name": "Read", "tool_input": J{}})
				Do(t, "POST", queue, J{"message": tasksMidturn})

				r := flush(t)
				Eq(t, r.Status, 200, r.Text)

				// ...and it is NOT written into the live turn. The settle window is 400ms, so a second
				// of quiet is the negative: the message is still staged.
				time.Sleep(time.Second)
				Eq(t, tasksQueue(t, live), A{tasksMidturn}, "a mid-turn flush must not write into the live turn")

				// StopFailure ends the turn for the heartbeat exactly as Stop does, and is the cheap
				// one — none of Stop's column/judge advances run on it.
				hook(t, "StopFailure", J{"error": "test"})
				drained(t, "the mid-turn flush to land once the turn ended")
				landed(t, tasksMidturn, "the mid-turn flush to reach the PTY")
			})

			t.Run("sends a SLASH COMMAND into a mid-turn agent without waiting for the turn", func(t *testing.T) {
				// The exception to the rule above: a `/goal` is a directive to the TUI, which holds one
				// typed mid-turn as its own queued message — so making it sit out a turn that may run
				// for an hour buys nothing.
				hook(t, "PreToolUse", J{"tool_name": "Read", "tool_input": J{}})
				Do(t, "POST", queue, J{"message": tasksCommand})

				r := flush(t)
				Eq(t, r.Status, 200, r.Text)

				// No turn-end hook this time — it lands while the run is still working.
				drained(t, "the slash command to leave the queue mid-turn")
				landed(t, tasksCommand, "the slash command to reach the PTY mid-turn")

				hook(t, "StopFailure", J{"error": "test"})
			})

			t.Run("injects into the composer without queuing when asked", func(t *testing.T) {
				r := Do(t, "POST", queue, J{"message": tasksInjected, "inject_only": true})
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("messages"), A{}, "an inject bypasses the queue entirely")
				landed(t, tasksInjected, "the injected message to reach the composer")
			})

			t.Run("holds a flush behind typed-but-unsent text, and NOT behind the terminal's wheel reports", func(t *testing.T) {
				// Per-keystroke input, written as the USER — the same `fromUser` write the terminal
				// socket makes for every byte the client sends.
				typeIn := func(data string) {
					Do(t, "POST", fmt.Sprintf("/api/runs/%d/feedback", runID), J{"data": data})
				}
				Do(t, "POST", queue, J{"message": tasksScrolled})

				// Half a thought sits in the composer: the paste would clobber it.
				typeIn("half a thou")
				held := flush(t)
				Eq(t, held.Status, 409, held.Text)
				Match(t, held.JSON.Get("error", "message").Str(), `unsent input`)

				// Enter submits it (cat echoes it, nothing more); the model is empty again.
				typeIn("\r")
				// Now SCROLL. The native client reports every wheel notch as an SGR mouse report; it is
				// a CSI like an arrow key and must strip like one. It did not — `<` was missing from the
				// parameter class, `<64;33;12M` was kept as typed text, and every flush after a scroll
				// was refused with "unsent input" against an EMPTY prompt (#4012).
				typeIn("\x1b[<64;33;12M\x1b[<65;33;12M\x1b[<64;33;12M")
				r := flush(t)
				Eq(t, r.Status, 200, r.Text)
				drained(t, "the flush to drain the queue after a scroll")
			})
		})

		t.Run("task detail: the epic surfaces", func(t *testing.T) {
			epic := API(t, "POST", "/api/v2/tasks", J{"title": "M0-F8 epic fixture", "is_epic": true})
			epicID := epic.Get("id")
			leaf := SeedTask(t, "M0-F8 leaf fixture", repoID).Get("id")
			t.Cleanup(func() { tasksDelete(t, epicID); tasksDelete(t, leaf) })

			t.Run("reports the IRE summary job as idle before anything has run", func(t *testing.T) {
				r := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/ire-summary", epicID.Int()), nil)
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON, J{"task_id": epicID, "status": "idle", "error": nil, "started_at": nil, "summary": ""})
			})

			t.Run("reads the summary out of the epic's pastebin", func(t *testing.T) {
				Do(t, "PUT", fmt.Sprintf("/api/v2/tasks/%d/pastebin", epicID.Int()), J{"content": "# summary\nwhat happened\n"})
				body := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/ire-summary", epicID.Int()), nil).JSON
				Eq(t, body.Get("summary"), "# summary\nwhat happened\n", "one store, two views of it")
			})

			t.Run("refuses the summary for a task that is not an epic", func(t *testing.T) {
				r := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/ire-summary", leaf.Int()), nil)
				Eq(t, r.Status, 400, r.Text)
				Match(t, r.JSON.Get("error", "message").Str(), `not an epic`)
			})

			t.Run("refuses to post a summary for a local key that has no Jira issue", func(t *testing.T) {
				Match(t, epic.Get("jira_key").Str(), `^SB-`, "a locally-created epic gets a local key")
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/ire-summary/jira-comment", epicID.Int()), nil)
				Eq(t, r.Status, 400, r.Text)
				Match(t, r.JSON.Get("error", "message").Str(), `local key`)
			})

			t.Run("refuses Jira comments on a local key too", func(t *testing.T) {
				Eq(t, Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/jira-comments", epicID.Int()), nil).Status, 400)
				Eq(t, Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/jira-comments", epicID.Int()), J{"comment": "hello"}).Status, 400)
			})

			t.Run("reads Jira comments as an empty collection when Jira is not configured", func(t *testing.T) {
				// A real Jira key, so the local-key guard is not what is being tested; the host has no
				// Jira credentials, so the Jira client short-circuits without a fetch.
				jiraKeyed := API(t, "POST", "/api/v2/tasks", J{"title": "M0-F8 jira-keyed", "jira_key": fmt.Sprintf("SBF8J%d-1", os.Getpid())}).Get("id")
				r := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/jira-comments", jiraKeyed.Int()), nil)
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("items"), A{})

				// And a write reports the missing configuration rather than pretending.
				posted := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/jira-comments", jiraKeyed.Int()), J{"comment": "documented"})
				Eq(t, posted.Status, 400)
				Match(t, posted.JSON.Get("error", "message").Str(), `not configured`)
				tasksDelete(t, jiraKeyed)
			})

			t.Run("refuses a label backfill when the epic has no label", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/github-label/backfill", epicID.Int()), nil)
				Eq(t, r.Status, 400, r.Text)
				Match(t, r.JSON.Get("error", "message").Str(), `no github label`)
			})

			t.Run("backfills nothing, without touching gh, when no child has a PR", func(t *testing.T) {
				// Only a label from the configured preset list is settable, and another test may
				// rewrite that list, so read it fresh and retry rather than pinning a value this file
				// does not own.
				label := ""
				for attempt := 0; attempt < 3 && label == ""; attempt++ {
					candidate := Get(t, "/api/v2/settings").Get("github", "labels", 0).Str()
					if candidate == "" {
						// The defaults ship NO label (a team's come with its preset), so give the host
						// one to pick.
						API(t, "PATCH", "/api/v2/settings", J{"github": J{"labels": A{"sb-epic-label"}}})
						continue
					}
					if Do(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", epicID.Int()), J{"github_label": candidate}).Status == 200 {
						label = candidate
					}
				}
				True(t, label != "", "the host must have at least one configured github label")

				// No child task carries a PR, so the label backfill has no repo to group and never
				// shells out — a real success path that cannot reach the network.
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/github-label/backfill", epicID.Int()), nil)
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON, J{"label": label, "total": 0, "already": 0, "labeled": 0, "failed": 0})
			})

			t.Run("refuses an integration PR when the epic has no integration branch", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/integration-pr", epicID.Int()), nil)
				Eq(t, r.Status, 400, r.Text)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			t.Run("404s the integration PR for a task that does not exist", func(t *testing.T) {
				Eq(t, Do(t, "POST", "/api/v2/tasks/99999999/integration-pr", nil).Status, 404)
			})
		})

		t.Run("task detail: the Slack writes", func(t *testing.T) {
			const untrackedPR = "https://github.com/Acme/StackBoard/pull/424243"
			slacked := SeedTask(t, "M0-F8 slack fixture", repoID).Get("id")
			t.Cleanup(func() { tasksDelete(t, slacked) })

			// The task page's Slack section. Empty on a fresh task — nothing is linked — but it must
			// still be a 200 with an `items` array: the page mounts it unconditionally, so an error
			// here is an error on every task.
			t.Run("lists the task's linked Slack threads, empty when none are", func(t *testing.T) {
				r := Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/slack-threads", slacked.Int()), nil)
				Eq(t, r.Status, 200, r.Text)
				Eq(t, r.JSON.Get("items"), A{})
			})

			t.Run("rejects a link that is not a Slack archive link, before reaching Slack", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/slack-threads", slacked.Int()), J{"link": "https://example.com/nope"})
				Eq(t, r.Status, 400, r.Text)
				Match(t, r.JSON.Get("error", "message").Str(), `not a Slack message link`)
			})

			t.Run("refuses a review request for a PR this task does not track", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/review-request", slacked.Int()), J{"url": untrackedPR})
				// The guard fires before any Slack call — which is also what keeps this route from
				// being a generic "post anything to Slack" surface.
				Eq(t, r.Status, 400, r.Text)
				Match(t, r.JSON.Get("error", "message").Str(), `not tracked`)
			})

			t.Run("refuses a cc for a PR this task does not track", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/review-request/cc", slacked.Int()), J{"url": untrackedPR, "user_id": "U0123ABC"})
				Eq(t, r.Status, 400, r.Text)
				Match(t, r.JSON.Get("error", "message").Str(), `not tracked`)
			})

			t.Run("rejects a user id that is not a Slack id", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/review-request/cc", slacked.Int()), J{"url": untrackedPR, "user_id": "<@everyone>"})
				Eq(t, r.Status, 400, r.Text)
				Match(t, r.JSON.Get("error", "message").Str(), `not a Slack user id`)
			})

			t.Run("404s both review writes for a task that does not exist", func(t *testing.T) {
				for _, u := range []string{"/api/v2/tasks/99999999/review-request", "/api/v2/tasks/99999999/review-request/cc"} {
					Eq(t, Do(t, "POST", u, J{"url": untrackedPR, "user_id": "U0123ABC"}).Status, 404, u)
				}
			})
		})

		t.Run("GET /api/v2/user-prompts", func(t *testing.T) {
			t.Run("returns a paged, schema-valid log with a live total", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/user-prompts", nil)
				// A payload that missed its page schema would come back 500.
				Eq(t, r.Status, 200, "expected 200, got %d: %s", r.Status, r.Text)
				Eq(t, r.JSON.Get("items").Type(), "array", "a page is { items: [...] }")
				True(t, r.JSON.Has("next_cursor"), "the prompt log is paged")
				Eq(t, r.JSON.Get("total").Type(), "number", "the collection carries the live total")
				for _, p := range r.JSON.Get("items").Arr() {
					// No presentation-shaped field, and the timestamp is epoch ms.
					for _, k := range p.Keys() {
						True(t, !tasksPresentation.MatchString(k), k)
					}
					True(t, p.Get("created_at").Num() > 1_600_000_000_000, "created_at %v is not epoch ms", p.Get("created_at"))
				}
			})

			t.Run("rejects a bad limit rather than silently clamping", func(t *testing.T) {
				Eq(t, Do(t, "GET", "/api/v2/user-prompts?limit=0", nil).Status, 400)
			})
		})

		// ── the phase-wide promise ──────────────────────────────────────────

		t.Run("is the only task collection — the legacy routes are retired", func(t *testing.T) {
			// M1-F22 deleted the legacy task routes; every client is on /api/v2 now.
			Eq(t, Do(t, "GET", "/api/tasks", nil).Status, 404)
			Eq(t, Do(t, "GET", fmt.Sprintf("/api/tasks/%d", taskID.Int()), nil).Status, 404)

			mine := Get(t, "/api/v2/tasks").Get("items").ByID(taskID)
			True(t, !mine.Null(), "…and the v2 collection still has the task")
			Eq(t, mine.Get("agent"), nil, "a user-driven task names no agent")
		})
	})
}
