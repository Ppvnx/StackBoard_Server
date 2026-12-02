//go:build conformance

package apiv2

// The orchestrator group (M0-F12, D9 + D14).
//
// Every 200 below is more than "the route answered": the host validated the real payload against its
// declared schema before shipping it, so a drift between the code and the wire format would have been
// a 500 here.
//
// Determinism, which this group has to work harder for than any other, because the thing it exposes
// SPAWNS AGENTS:
//
//   - The fixture project stays in `discovery`. The cascade is inactive outside a build phase, so
//     dispatch — reached by clearing a blocker and by every terminal column move — returns
//     immediately and no worker is ever launched.
//   - The lifecycle actions are exercised on a REPO-LESS project. Resume relaunches a dead discovery
//     interview only when the epic has workspaces, so with none attached it is a guaranteed no-op.
//     The one project that does get a repo attached is never resumed.
//   - Cards are seeded through the Planner's own `create_subtask` endpoint, so they are real cascade
//     cards rather than hand-written rows. The epic is a local `SB-` key, so no Jira issue is filed
//     and nothing touches the network.
//   - The ledger rows the dispatch listener writes land on a deferred queue, so they are awaited by
//     POLLING the paged ledger to a deadline — never slept on.
//
// Nothing here provisions a worktree: no session is ever started, so every workspace this file
// creates stays `pending` and materialises nothing on disk.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// orchestratorPresentation is the presentation check's pattern, applied to LIVE payload keys.
var orchestratorPresentation = regexp.MustCompile(`(?i)display|formatted|_html|_text`)

// orchestratorMsFloor is epoch ms for 2001-09-09. Anything below it is a seconds value in disguise.
const orchestratorMsFloor = 1_000_000_000_000

// orchestratorWait bounds every eventually-consistent read here: the dispatch listener defers its
// ledger writes onto a serial queue, and a blob written straight to SQLite becomes visible a beat
// later. Both resolve in milliseconds; the deadline exists so a regression FAILS instead of hanging.
const orchestratorWait = 15 * time.Second

func orchestratorError(t *testing.T, r Res, code string) {
	t.Helper()
	Eq(t, r.JSON.Get("error", "code"), code, fmt.Sprintf("expected %s, got %d: %.300s", code, r.Status, r.Text))
	Eq(t, r.JSON.Get("error", "message").Type(), "string")
}

func orchestratorNoPresentationKeys(t *testing.T, obj V) {
	t.Helper()
	bad := A{}
	for _, k := range obj.Keys() {
		if orchestratorPresentation.MatchString(k) {
			bad = append(bad, k)
		}
	}
	Eq(t, bad, A{}, "presentation-shaped key(s) on a live v2 payload")
}

// orchestratorSeedCard is a card, built by the Planner's own `create_subtask` call. The endpoint
// resolves its project from a run row, so one is written straight to SQLite — already `exited`, so
// nothing downstream mistakes the fixture for a live session. No PTY is spawned: the route only reads
// the row's `task_id`.
func orchestratorSeedCard(t *testing.T, projectID int64, card J) V {
	t.Helper()
	runID := Exec(t, "INSERT INTO agent_run (task_id, status) VALUES (?, 'exited')", projectID)
	card["action"] = "create_subtask"
	created := API(t, "POST", fmt.Sprintf("/api/mcp/plan?run=%d", runID), card)
	True(t, !created.Get("id").Null(), "create_subtask failed: "+created.String())
	return created
}

// orchestratorPatchBlob merges a patch into a task's `orchestrator` blob, the way the host writes it.
func orchestratorPatchBlob(t *testing.T, taskID int64, patch J) {
	t.Helper()
	merged := map[string]any{}
	if blob := Row(t, "SELECT orchestrator FROM task WHERE id = ?", taskID).Get("orchestrator"); !blob.Null() {
		if err := json.Unmarshal([]byte(blob.Str()), &merged); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range patch {
		merged[k] = v
	}
	Exec(t, "UPDATE task SET orchestrator = ? WHERE id = ?", Of(merged).String(), taskID)
}

// orchestratorAllEvents is every ledger row for a project, walked page by page.
func orchestratorAllEvents(t *testing.T, projectID int64) V {
	t.Helper()
	out := A{}
	cursor := ""
	for {
		path := fmt.Sprintf("/api/v2/projects/%d/events?limit=100", projectID)
		if cursor != "" {
			path = fmt.Sprintf("/api/v2/projects/%d/events?limit=100&cursor=%s", projectID, cursor)
		}
		page := Get(t, path)
		for _, e := range page.Get("items").Arr() {
			out = append(out, e)
		}
		if cursor = page.Get("next_cursor").Str(); cursor == "" {
			return Of(out)
		}
	}
}

// orchestratorProject polls the project detail until ok accepts it.
func orchestratorProject(t *testing.T, id int64, what string, ok func(V) bool) V {
	t.Helper()
	var p V
	Until(t, what, orchestratorWait, func() bool { p = Get(t, fmt.Sprintf("/api/v2/projects/%d", id)); return ok(p) })
	return p
}

func orchestratorRow(events V, kind string, taskID V) V {
	return events.Find(func(e V) bool { return e.Get("kind").Str() == kind && e.Get("task_id").Is(taskID) })
}

func TestOrchestrator(t *testing.T) {
	t.Run("api/v2 orchestrator — projects", func(t *testing.T) {
		project := API(t, "POST", "/api/v2/projects", J{"title": "V2 fixture project", "goal": "prove D9 end to end"})
		pid := project.Get("id").Int()

		t.Run("creates a project in the discovery stage", func(t *testing.T) {
			Eq(t, project.Get("status"), "discovery")
			Eq(t, project.Get("goal"), "prove D9 end to end")
			Eq(t, project.Get("stopped"), false)
			Eq(t, project.Get("cascade_active"), false, "discovery is not a build phase")
			Eq(t, project.Get("cards"), A{})
			Eq(t, project.Get("contract"), A{})
			Eq(t, project.Get("phases"), A{})
			Eq(t, project.Get("live_run_id"), nil)
			orchestratorNoPresentationKeys(t, project)
		})

		t.Run("requires a title or a jira key", func(t *testing.T) {
			orchestratorError(t, Do(t, "POST", "/api/v2/projects", J{}), "invalid_request")
		})

		t.Run("lists the project with its card counts and an epoch-ms timestamp", func(t *testing.T) {
			row := Get(t, "/api/v2/projects").Get("items").ByID(pid)
			True(t, !row.Null(), "the new project is not in the list")
			Eq(t, row.Get("jira_key"), project.Get("jira_key"))
			Eq(t, row.Get("status"), "discovery")
			Eq(t, row.Get("has_prd"), false)
			Eq(t, row.Get("child_count"), 0)
			True(t, row.Get("updated_at").Num() > orchestratorMsFloor, "updated_at %v is unix seconds, not ms", row.Get("updated_at"))
			orchestratorNoPresentationKeys(t, row)
		})

		t.Run("404s a task that is not an orchestrator project", func(t *testing.T) {
			task := SeedTask(t, "not a project")
			orchestratorError(t, Do(t, "GET", fmt.Sprintf("/api/v2/projects/%d", task.Get("id").Int()), nil), "not_found")
		})

		t.Run("400s a non-numeric id rather than 404ing it", func(t *testing.T) {
			orchestratorError(t, Do(t, "GET", "/api/v2/projects/nope", nil), "invalid_request")
		})

		t.Run("patches goal and status, and leaves unsent fields alone", func(t *testing.T) {
			patched := API(t, "PATCH", fmt.Sprintf("/api/v2/projects/%d", pid), J{"goal": "a sharper goal"})
			Eq(t, patched.Get("goal"), "a sharper goal")
			Eq(t, patched.Get("status"), "discovery", "an unsent field must not change")

			rejected := Do(t, "PATCH", fmt.Sprintf("/api/v2/projects/%d", pid), J{"status": "shipping"})
			orchestratorError(t, rejected, "invalid_request")
		})

		t.Run("reads the design and mission docs as absent rather than erroring", func(t *testing.T) {
			for _, kind := range []string{"design", "mission"} {
				doc := Get(t, fmt.Sprintf("/api/v2/projects/%d/%s", pid, kind))
				Eq(t, doc.Get("path"), nil, kind+" path")
				Eq(t, doc.Get("content"), nil, kind+" content")
			}
		})

		t.Run("refuses to start a stage agent with no repo attached", func(t *testing.T) {
			for _, stage := range []string{"discovery", "plan", "review", "design"} {
				orchestratorError(t, Do(t, "POST", fmt.Sprintf("/api/v2/projects/%d/%s", pid, stage), nil), "conflict")
			}
		})

		t.Run("refuses a phase gate on a project that is not a phased mission", func(t *testing.T) {
			orchestratorError(t, Do(t, "POST", fmt.Sprintf("/api/v2/projects/%d/phases", pid), J{}), "conflict")
		})

		t.Run("stops and un-stops the cascade", func(t *testing.T) {
			stopped := API(t, "POST", fmt.Sprintf("/api/v2/projects/%d/stop", pid), J{"stopped": true})
			Eq(t, stopped, J{"stopped": true, "actions": A{}})
			Eq(t, Get(t, fmt.Sprintf("/api/v2/projects/%d", pid)).Get("stopped"), true)

			resumed := API(t, "POST", fmt.Sprintf("/api/v2/projects/%d/stop", pid), J{"stopped": false})
			Eq(t, resumed.Get("stopped"), false)
			// Repo-less, so there is nothing for the re-entry to relaunch.
			Eq(t, resumed.Get("actions"), A{})
			Eq(t, Get(t, fmt.Sprintf("/api/v2/projects/%d", pid)).Get("stopped"), false)
		})

		t.Run("resumes idempotently, relaunching nothing on a healthy project", func(t *testing.T) {
			resumed := API(t, "POST", fmt.Sprintf("/api/v2/projects/%d/resume", pid), nil)
			Eq(t, resumed.Get("actions"), A{})
			Eq(t, resumed.Get("recheck"), true)
		})

		t.Run("renders the contract and the roadmap the discovery stage writes", func(t *testing.T) {
			// finalize_prd's own output, written straight to the blob: reaching it through the MCP
			// tool would need a provisioned worktree to commit a PRD file into, and what is under test
			// is the projection, not that commit.
			orchestratorPatchBlob(t, pid, J{
				"contract": A{
					J{"id": "D1", "statement": "the thing exists", "acceptance": "run it", "demo": "open it"},
					J{"id": "D2", "statement": "the other thing", "acceptance": "check it", "demo": "see it"},
				},
				"phases": A{
					J{"id": "M1", "title": "foundations", "outcome": "the base is laid", "status": "active", "startedAt": 1_700_000_000},
					J{"id": "M2", "title": "the rest", "outcome": "shipped", "status": "queued", "dependsOn": A{"M1"}},
				},
			})
			detail := orchestratorProject(t, pid, "the contract to appear on the project detail", func(p V) bool {
				return p.Get("contract").Len() == 2
			})
			var contract A
			for _, c := range detail.Get("contract").Arr() {
				contract = append(contract, A{c.Get("id"), c.Get("status"), c.Get("cards")})
			}
			Eq(t, contract, A{A{"D1", "pending", A{}}, A{"D2", "pending", A{}}}, "a contract item nothing delivers yet is pending")
			Eq(t, detail.Get("phases").Len(), 2)
			Eq(t, detail.Get("phases", 1, "depends_on"), A{"M1"})
			Eq(t, detail.Get("phases", 0, "started_at"), 1_700_000_000_000, "phase timestamps are epoch ms")
			Eq(t, detail.Get("phases", 1, "started_at"), nil)

			// Polled: wait for the route to answer AS a route, with a v2 error envelope; one that is
			// genuinely broken still fails, on the deadline.
			var missing Res
			Until(t, "the phase-doc route to answer with a v2 error envelope", orchestratorWait, func() bool {
				missing = Do(t, "GET", fmt.Sprintf("/api/v2/projects/%d/phases/M2/doc", pid), nil)
				return missing.JSON.Get("error", "code").Type() == "string"
			})
			orchestratorError(t, missing, "not_found")
		})

		t.Run("attaches a repo to a project, recording it on the project", func(t *testing.T) {
			// A second, throwaway project: attaching a repo makes `resume` able to relaunch a
			// discovery interview, and no test may spawn a real agent.
			other := API(t, "POST", "/api/v2/projects", J{"title": "V2 repo-attach fixture"})
			oid := other.Get("id").Int()
			Eq(t, other.Get("repo_ids"), A{})

			repo := API(t, "POST", "/api/v2/repos", J{"path": MakeFixtureRepo(t)})
			attached := API(t, "POST", fmt.Sprintf("/api/v2/projects/%d/repos", oid), J{"repo_id": repo.Get("id")})
			Eq(t, attached.Get("repo_ids"), A{repo.Get("id")})

			workspaces := Get(t, fmt.Sprintf("/api/v2/workspaces?task_id=%d", oid))
			Eq(t, workspaces.Get("items").Len(), 1, "the attach created the epic's workspace")

			orchestratorError(t, Do(t, "POST", fmt.Sprintf("/api/v2/projects/%d/repos", oid), J{}), "invalid_request")

			API(t, "DELETE", fmt.Sprintf("/api/v2/projects/%d", oid), nil)
			orchestratorError(t, Do(t, "GET", fmt.Sprintf("/api/v2/projects/%d", oid), nil), "not_found")
		})
	})

	t.Run("api/v2 orchestrator — cards, blockers and the ledger", func(t *testing.T) {
		project := API(t, "POST", "/api/v2/projects", J{"title": "V2 cascade fixture", "goal": "cards and the ledger"})
		pid := project.Get("id").Int()
		orchestratorPatchBlob(t, pid, J{"contract": A{
			J{"id": "D1", "statement": "the API", "acceptance": "call it", "demo": "curl it"},
			J{"id": "D2", "statement": "the docs", "acceptance": "read them", "demo": "open them"},
		}})
		f0 := orchestratorSeedCard(t, pid, J{
			"feature_id": "F0", "title": "the foundation", "description": "delivers D1",
			"verification": "npm test passes", "delivers": A{"D1"},
		})
		f1 := orchestratorSeedCard(t, pid, J{
			"feature_id": "F1", "title": "the follow-up", "description": "delivers D2",
			"verification": "the doc exists", "delivers": A{"D2"}, "depends_on": A{"F0"},
		})
		f0id, f1id := f0.Get("id").Int(), f1.Get("id").Int()

		t.Run("carries every card fact the tab renders, with the state matrix's inputs", func(t *testing.T) {
			detail := orchestratorProject(t, pid, "both seeded cards to appear", func(p V) bool { return p.Get("cards").Len() == 2 })
			c0, c1 := detail.Get("cards", 0), detail.Get("cards", 1)
			Eq(t, c0.Get("feature_id"), "F0")
			Eq(t, c0.Get("card_type"), "code")
			Eq(t, c0.Get("delivers"), A{"D1"})
			Eq(t, c0.Get("verification"), "npm test passes")
			Eq(t, c0.Get("column"), "backlog")
			Eq(t, c0.Get("live_role"), nil)
			Eq(t, c0.Get("pending_question"), false)
			Eq(t, c0.Get("park_reason"), nil)
			Eq(t, c0.Get("review_attempts"), 0)
			Eq(t, c0.Get("verify_attempts"), 0)
			Eq(t, c0.Get("pr_approved"), false)
			Eq(t, c0.Get("blockers"), A{})
			orchestratorNoPresentationKeys(t, c0)

			// The DAG edge, both as ids and as the feature ids that name the wait.
			Eq(t, c0.Get("depends_on"), A{})
			Eq(t, c0.Get("blocked_by"), A{})
			Eq(t, c1.Get("depends_on"), A{c0.Get("id")})
			Eq(t, c1.Get("blocked_by"), A{"F0"})
			// Both read "blocked" here for DIFFERENT reasons — F1 on its dependency, F0 only because
			// the cascade is not driving this project. The tone alone cannot tell them apart, and it
			// is not meant to: `blocked_by` and `cascade_active` ship so the client can say which.
			Eq(t, c0.Get("state_tone"), "blocked")
			Eq(t, c1.Get("state_tone"), "blocked")
			Eq(t, detail.Get("cascade_active"), false)

			// The contract now knows which cards deliver each item.
			var contract A
			for _, c := range detail.Get("contract").Arr() {
				contract = append(contract, A{c.Get("id"), c.Get("status"), c.Get("cards")})
			}
			Eq(t, contract, A{A{"D1", "pending", A{"F0"}}, A{"D2", "pending", A{"F1"}}})
		})

		t.Run("files a blocker, and the ledger records it", func(t *testing.T) {
			filed := API(t, "POST", fmt.Sprintf("/api/v2/cards/%d/blockers", f0id), J{
				"type": "decision", "label": "F0 needs a naming call", "question": "snake_case or camelCase on the wire?",
			})
			Match(t, filed.Get("message").Str(), `(?i)decision`)

			detail := orchestratorProject(t, pid, "the blocker to land on the card", func(p V) bool {
				return p.Get("cards", 0, "blockers").Len() == 1
			})
			blocker := detail.Get("cards", 0, "blockers", 0)
			Eq(t, blocker.Get("index"), 0)
			Eq(t, blocker.Get("type"), "decision")
			Eq(t, blocker.Get("question"), "snake_case or camelCase on the wire?")
			Eq(t, blocker.Get("answer"), nil)
			Eq(t, blocker.Get("cleared_at"), nil)
			True(t, blocker.Get("created_at").Num() > orchestratorMsFloor, "created_at %v is not epoch ms", blocker.Get("created_at"))
			// A decision is the user's turn, not a wait on the machine — which is what puts the card
			// in the Decision Inbox rather than the blocked pile.
			Eq(t, detail.Get("cards", 0, "state_tone"), "yours")

			events := orchestratorAllEvents(t, pid)
			row := orchestratorRow(events, "blocked", f0.Get("id"))
			True(t, !row.Null(), "no 'blocked' ledger row: "+events.String())
			Match(t, row.Get("summary").Str(), `F0 blocked \(decision\)`)
			Eq(t, row.Get("data", "type"), "decision", "the row carries the blocker's typed payload")
			True(t, row.Get("at").Num() > orchestratorMsFloor, "ledger at %v is unix seconds, not ms", row.Get("at"))
			orchestratorNoPresentationKeys(t, row)
		})

		t.Run("rejects a blocker missing the field its type requires", func(t *testing.T) {
			for _, body := range []J{
				{"type": "decision", "label": "no question"},
				{"type": "external_pr", "label": "no url"},
			} {
				orchestratorError(t, Do(t, "POST", fmt.Sprintf("/api/v2/cards/%d/blockers", f0id), body), "invalid_request")
			}
			notACard := SeedTask(t, "a plain task")
			res := Do(t, "POST", fmt.Sprintf("/api/v2/cards/%d/blockers", notACard.Get("id").Int()), J{"type": "external_condition", "label": "nope"})
			orchestratorError(t, res, "conflict")
		})

		t.Run("answers a decision-inbox item, and the ledger records the answer", func(t *testing.T) {
			answer := "snake_case, and it is not up for debate"
			cleared := API(t, "PATCH", fmt.Sprintf("/api/v2/cards/%d/blockers/0", f0id), J{"cleared": true, "answer": answer})
			Eq(t, cleared.Get("message"), "blocker cleared")

			detail := orchestratorProject(t, pid, "the blocker to read as cleared", func(p V) bool {
				return !p.Get("cards", 0, "blockers", 0, "cleared_at").Null()
			})
			blocker := detail.Get("cards", 0, "blockers", 0)
			Eq(t, blocker.Get("answer"), answer, "the answer rides into the resuming worker's kickoff")
			True(t, blocker.Get("cleared_at").Num() > orchestratorMsFloor)
			Eq(t, detail.Get("cards", 0, "blockers").Len(), 1,
				"a cleared blocker stays on the wire — dropping it would renumber the live ones")

			row := orchestratorRow(orchestratorAllEvents(t, pid), "unblocked", f0.Get("id"))
			True(t, !row.Null(), "no 'unblocked' ledger row")
			Match(t, row.Get("summary").Str(), `answered: snake_case`)

			// Same effect as the Decision Inbox button: clearing twice is a conflict, not a silent
			// second write.
			orchestratorError(t, Do(t, "PATCH", fmt.Sprintf("/api/v2/cards/%d/blockers/0", f0id), J{"cleared": true}), "conflict")
			orchestratorError(t, Do(t, "PATCH", fmt.Sprintf("/api/v2/cards/%d/blockers/7", f0id), J{"cleared": true}), "not_found")
		})

		t.Run("moves a parked card back to the cascade, with the board move's side effects", func(t *testing.T) {
			// A card the cascade parked on a cap trip, exactly as parking leaves it.
			orchestratorPatchBlob(t, f1id, J{"escalated": true, "parkReason": "verify attempts exhausted", "verifyAttempts": 3, "reviewAttempts": 2})
			API(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", f1id), J{"column_id": "awaiting_user_action"})
			parked := orchestratorProject(t, pid, "the parked card to read as parked", func(p V) bool {
				return p.Get("cards", 1, "park_reason").Str() == "verify attempts exhausted"
			})
			Eq(t, parked.Get("cards", 1, "state_tone"), "parked")
			Eq(t, parked.Get("cards", 1, "verify_attempts"), 3)

			// The drag back to In Progress — through v2, as a FIELD edit on the task.
			moved := API(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", f1id), J{"column_id": "in_progress"})
			Eq(t, moved.Get("column_id"), "in_progress")

			var row V
			Until(t, "the 'resumed' ledger row the drag-back writes", orchestratorWait, func() bool {
				row = orchestratorRow(orchestratorAllEvents(t, pid), "resumed", f1.Get("id"))
				return !row.Null()
			})
			Match(t, row.Get("summary").Str(), `retry budgets reset`)

			// …and the same side effect the web UI drag has: the loop counters reset.
			after := orchestratorProject(t, pid, "the cap counters to reset", func(p V) bool {
				return p.Get("cards", 1, "verify_attempts").Is(0)
			})
			Eq(t, after.Get("cards", 1, "review_attempts"), 0)
			Eq(t, after.Get("cards", 1, "park_reason"), nil)
		})

		t.Run("pages the ledger in a stable, non-overlapping sequence", func(t *testing.T) {
			whole := Get(t, fmt.Sprintf("/api/v2/projects/%d/events?limit=500", pid))
			var kinds A
			for _, e := range slices.Backward(whole.Get("items").Arr()) {
				kinds = append(kinds, e.Get("kind"))
			}
			Eq(t, kinds, A{"blocked", "unblocked", "resumed"}, "the fixture's three writes, oldest first")
			Eq(t, whole.Get("next_cursor"), nil, "one page held everything")

			var walked []V
			cursor, pages := "", 0
			for {
				path := fmt.Sprintf("/api/v2/projects/%d/events?limit=2", pid)
				if cursor != "" {
					path = fmt.Sprintf("/api/v2/projects/%d/events?limit=2&cursor=%s", pid, cursor)
				}
				page := Get(t, path)
				True(t, page.Get("items").Len() <= 2, "a page may not exceed its limit")
				walked = append(walked, page.Get("items").Arr()...)
				pages++
				if cursor = page.Get("next_cursor").Str(); cursor == "" {
					break
				}
				True(t, pages < 50, "the cursor is not advancing")
			}
			Eq(t, pages, 2, "three rows at limit=2 is two pages")
			var walkedIDs, wholeIDs A
			seen := map[float64]bool{}
			for _, e := range walked {
				walkedIDs = append(walkedIDs, e.Get("id"))
				seen[e.Get("id").Num()] = true
			}
			for _, e := range whole.Get("items").Arr() {
				wholeIDs = append(wholeIDs, e.Get("id"))
			}
			Eq(t, walkedIDs, wholeIDs, "walking the cursor must reproduce the unpaged sequence exactly")
			Eq(t, len(seen), len(walked), "pages overlapped")
			for i := 1; i < len(walked); i++ {
				True(t, walked[i].Get("id").Num() < walked[i-1].Get("id").Num(), "the ledger is not strictly newest-first")
			}
		})

		t.Run("rejects a cursor that is not one it issued", func(t *testing.T) {
			orchestratorError(t, Do(t, "GET", fmt.Sprintf("/api/v2/projects/%d/events?cursor=yesterday", pid), nil), "invalid_request")
			orchestratorError(t, Do(t, "GET", fmt.Sprintf("/api/v2/projects/%d/events?limit=0", pid), nil), "invalid_request")
		})

		t.Run("dissolves the project into ordinary tickets, keeping every card", func(t *testing.T) {
			res := API(t, "POST", fmt.Sprintf("/api/v2/projects/%d/dissolve", pid), nil)
			Eq(t, res, J{"dissolved": true, "card_ids": A{f0id, f1id}})
			card := Get(t, fmt.Sprintf("/api/v2/tasks/%d", f1id))
			Eq(t, card.Get("orchestrator"), nil)
			Eq(t, card.Get("depends_on"), A{})
			Eq(t, Get(t, fmt.Sprintf("/api/v2/tasks/%d", pid)).Get("orchestrator"), nil)
			orchestratorError(t, Do(t, "GET", fmt.Sprintf("/api/v2/projects/%d", pid), nil), "not_found")
		})
	})
}
