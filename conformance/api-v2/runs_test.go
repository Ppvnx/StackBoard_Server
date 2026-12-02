//go:build conformance

package apiv2

// The /api/v2 runs group (M0-F10, D8): runs + session state, the replay buffer, the pending question,
// the tool-call log, and the session lifecycle writes.
//
// Every assertion here is against real behaviour, not HTTP status alone: the buffer is compared BYTE
// FOR BYTE with the legacy route's for the same live PTY, and each mutation is checked against the
// run row and the PTY it acted on. A 200 already means the host validated the payload against its
// declared schema — a mismatch would have surfaced as a 500 — so these check the things a schema
// cannot: that the effect happened.
//
// Determinism: the lifecycle suite starts a session through the REAL start path, which means a real
// launcher. Spawning `claude` would need network, a seat and a worktree, so the fixture registers a
// launcher whose `cmd` is a shell that prints a marker and then `exec cat` — a genuine PTY that echoes
// instead of thinking. StackBoard appends its own argv (`--settings`, `--resume`, …) to a launcher's
// cmd, so the cmd ends in `#` and those flags are commented out by the shell.
//
// One endpoint is deliberately NOT exercised: `POST /api/v2/runs/restart-all` acts on every live
// session on the host, and every test shares ONE host — calling it would restart another test's
// fixture, and respawn it through the real launcher. Its blast radius is the whole suite.

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"mime/multipart"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// runsPresentation is the presentation check's pattern, applied to LIVE payload keys.
var runsPresentation = regexp.MustCompile(`(?i)display|formatted|_html|_text`)

const (
	// runsLauncherMarker is what the lifecycle fixture's launcher prints before it becomes `cat`.
	runsLauncherMarker = "STACKBOARD_V2_RUNS_READY"
	runsTestLauncher   = "stackboard-v2-runs-test"
	// runsArgvLauncher prints the argv StackBoard appends (runsTestLauncher comments it out).
	runsArgvLauncher = "stackboard-v2-runs-argv"
	// runsWait: the longest thing polled here is a SIGHUP'd PTY exiting, and on a loaded box that
	// crossed 20s. The deadline is a hang-guard, so a regression FAILS instead of hanging.
	runsWait = 30 * time.Second
)

func runsUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// runsTranscriptPool is the real ~/.claude/projects entry Claude Code keeps for cwd — where the host
// looks for a titled transcript to resume.
func runsTranscriptPool(t *testing.T, cwd string) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, ".claude", "projects", strings.NewReplacer("/", "-", ".", "-").Replace(cwd))
}

// runsWriteTitledStub writes a transcript stub titled title into pool and returns its path.
func runsWriteTitledStub(t *testing.T, pool, title string) string {
	t.Helper()
	stub := filepath.Join(pool, runsUUID()+".jsonl")
	if err := os.MkdirAll(pool, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stub, []byte(Of(J{"type": "custom-title", "customTitle": title}).String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return stub
}

func runsBuffer(t *testing.T, runID int64) V {
	t.Helper()
	return Do(t, "GET", fmt.Sprintf("/api/v2/runs/%d/buffer", runID), nil).JSON
}

func runsRun(t *testing.T, runID int64) V {
	t.Helper()
	return Do(t, "GET", fmt.Sprintf("/api/v2/runs/%d", runID), nil).JSON
}

// runsFreshLive is the task's running run other than previous that holds a session (null V if none).
func runsFreshLive(t *testing.T, taskID, previous int64) V {
	t.Helper()
	page := Do(t, "GET", fmt.Sprintf("/api/v2/runs?task_id=%d&status=running", taskID), nil).JSON
	return page.Get("items").Find(func(r V) bool { return !r.Get("id").Is(previous) && !r.Get("session").Null() })
}

func TestRuns(t *testing.T) {
	t.Run("/api/v2 runs", func(t *testing.T) {
		// The seeded live PTY (a daemon-spawned `cat`) and its task.
		fixture := SeedFixture(t, "v2 runs fixture", "")
		taskID := fixture.Task.Get("id").Int()
		// A finished run row on the same task — the "historical" half.
		historicalRunID := Exec(t, `INSERT INTO agent_run (task_id, status, ended_at, exit_reason, duration_ms, cost_usd)
		                            VALUES (?, 'completed', unixepoch(), 'test-fixture', 1234, 0.5)`, taskID)

		t.Run("GET /api/v2/oneshot-runs", func(t *testing.T) {
			// The log is written inside a flow step, which needs an LLM to answer; the rows are seeded
			// straight into the table the route reads, so what is asserted is the route's shape, order,
			// filters and cap.
			seed := func(t *testing.T, rows []J) {
				t.Helper()
				tx, err := DB(t).Begin()
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range rows {
					if _, err := tx.Exec(`INSERT INTO oneshot_run
					      (agent_id, flow_id, task_id, started_at, duration_ms, ok, cached, reason, outputs, launcher, model)
					    VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
						r["agent_id"], r["flow_id"], r["task_id"], r["started_at"], r["duration_ms"], r["ok"],
						r["cached"], r["reason"], r["outputs"], r["launcher"], r["model"]); err != nil {
						t.Fatal(err)
					}
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			row := func(over J) J {
				r := J{
					"agent_id": "judge", "flow_id": "session_stop", "task_id": 1, "started_at": 1_700_000_000,
					"duration_ms": 42, "ok": 1, "cached": 0, "reason": nil, "outputs": `{"column":"in_review"}`,
					"launcher": "test", "model": "m",
				}
				for k, v := range over {
					r[k] = v
				}
				return r
			}

			t.Run("lists the logged calls newest first, decoded", func(t *testing.T) {
				seed(t, []J{
					row(J{"agent_id": "judge"}),
					row(J{"agent_id": "slack_title", "task_id": nil, "ok": 0, "reason": "timeout", "outputs": nil, "cached": 1}),
				})
				r := Do(t, "GET", "/api/v2/oneshot-runs?limit=2", nil)
				Eq(t, r.Status, 200)
				failed, judged := r.JSON.Get("items", 0), r.JSON.Get("items", 1)
				Eq(t, failed.Get("agent_id"), "slack_title")
				Eq(t, failed.Get("ok"), false)
				Eq(t, failed.Get("cached"), true)
				Eq(t, failed.Get("reason"), "timeout")
				Eq(t, failed.Get("outputs"), nil)
				Eq(t, failed.Get("task_id"), nil)
				Eq(t, judged.Get("agent_id"), "judge")
				Eq(t, judged.Get("ok"), true)
				Eq(t, judged.Get("outputs"), J{"column": "in_review"})
				Eq(t, judged.Get("started_at"), 1_700_000_000_000, "seconds in the table, ms on the wire")
				for _, key := range judged.Keys() {
					NoMatch(t, key, runsPresentation.String())
				}
			})

			t.Run("filters by agent and by task", func(t *testing.T) {
				byAgent := Do(t, "GET", "/api/v2/oneshot-runs?agent=slack_title", nil).JSON.Get("items")
				True(t, byAgent.Len() >= 1)
				True(t, !byAgent.Some(func(r V) bool { return r.Get("agent_id").Str() != "slack_title" }))
				byTask := Do(t, "GET", "/api/v2/oneshot-runs?task_id=1", nil).JSON.Get("items")
				True(t, byTask.Len() >= 1)
				True(t, !byTask.Some(func(r V) bool { return !r.Get("task_id").Is(1) }))
			})

			t.Run("keeps only the newest 2000 rows — a read prunes the rest", func(t *testing.T) {
				rows := make([]J, 2100)
				for i := range rows {
					rows[i] = row(J{"agent_id": fmt.Sprintf("bulk-%d", i)})
				}
				seed(t, rows)
				Do(t, "GET", "/api/v2/oneshot-runs?limit=1", nil)
				Eq(t, Row(t, "SELECT COUNT(*) AS n FROM oneshot_run").Get("n"), 2000)
			})

			t.Run("400s a bad query", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/oneshot-runs?limit=0", nil)
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})
		})

		t.Run("GET /api/v2/runs", func(t *testing.T) {
			list := func(t *testing.T) V {
				t.Helper()
				r := Do(t, "GET", fmt.Sprintf("/api/v2/runs?task_id=%d", taskID), nil)
				Status(t, r, 200)
				return r.JSON
			}

			t.Run("returns live AND historical runs, each with its session state", func(t *testing.T) {
				items := list(t).Get("items")
				live, done := items.ByID(fixture.RunID), items.ByID(historicalRunID)
				True(t, !live.Null(), "the live run is missing from the collection")
				True(t, !done.Null(), "the historical run is missing from the collection")

				// The live run carries a session; the finished one carries null. That distinction IS
				// the endpoint's "with their session state".
				True(t, !live.Get("session").Null(), "a run with a live PTY must carry a session")
				Eq(t, live.Get("session", "cwd").Type(), "string")
				Eq(t, live.Get("session", "remote_host"), nil)
				Eq(t, live.Get("session", "stopping"), false)
				Eq(t, live.Get("status"), "running")

				Eq(t, done.Get("session"), nil, "a finished run must carry no session")
				Eq(t, done.Get("status"), "completed")
				Eq(t, done.Get("exit_reason"), "test-fixture")
				Eq(t, done.Get("duration_ms"), 1234)
				Eq(t, done.Get("cost_usd"), 0.5)
			})

			t.Run("returns exactly the declared fields", func(t *testing.T) {
				body := list(t)
				// The schema strips what it does not declare, so the wire surface can only ever be
				// the documented one — no row internals leak through.
				Eq(t, body.Keys(), A{"items", "next_cursor"})
				Eq(t, body.Get("items", 0).Keys(), A{
					"claude_session_id", "cleared_at", "compacted_at", "context_tokens", "cost_usd",
					"duration_ms", "ended_at", "exit_reason", "id", "last_activity_at", "restart_for",
					"role", "session", "session_id_shared", "started_at", "status", "task_id",
				})
			})

			t.Run("reports timestamps as epoch MILLISECONDS, not the stored seconds", func(t *testing.T) {
				live := list(t).Get("items").ByID(fixture.RunID)
				stored := Row(t, "SELECT started_at FROM agent_run WHERE id = ?", fixture.RunID).Get("started_at").Int()
				Eq(t, live.Get("started_at"), stored*1000, "started_at must be the stored seconds × 1000")
				// Cheap independent check that it really is a millisecond epoch.
				True(t, live.Get("started_at").Num() > 1_600_000_000_000, "%v is not epoch ms", live.Get("started_at"))
			})

			t.Run("filters by status — the active-runs view", func(t *testing.T) {
				items := Do(t, "GET", fmt.Sprintf("/api/v2/runs?task_id=%d&status=running", taskID), nil).JSON.Get("items")
				True(t, !items.ByID(fixture.RunID).Null(), "the running run should be listed")
				True(t, items.ByID(historicalRunID).Null(), "a completed run is not `status=running`")
			})

			t.Run("filters by role — `any` is the Agents page's view, a value is one agent's", func(t *testing.T) {
				// A keeper's completed run beside the fixture's two user-driven (null-role) rows;
				// removed again so the paging test below still sees the historical fixture as the
				// newest row.
				keeperRunID := Exec(t, `INSERT INTO agent_run (task_id, status, role, ended_at) VALUES (?, 'completed', 'keeper', unixepoch())`, taskID)
				defer Exec(t, "DELETE FROM agent_run WHERE id = ?", keeperRunID)
				q := func(extra string) A {
					ids := A{}
					for _, r := range Do(t, "GET", fmt.Sprintf("/api/v2/runs?task_id=%d%s", taskID, extra), nil).JSON.Get("items").Arr() {
						ids = append(ids, r.Get("id"))
					}
					return ids
				}
				Eq(t, q("&role=any"), A{keeperRunID}, "`any` must drop every null-role run")
				Eq(t, q("&role=keeper"), A{keeperRunID})
				Eq(t, q("&role=worker"), A{})
				True(t, slices.ContainsFunc(q(""), func(id any) bool { return Of(id).Is(fixture.RunID) }), "no filter still lists the user's own runs")
				Eq(t, Do(t, "GET", "/api/v2/runs?role=nope", nil).Status, 400, "an unknown role is a bad query, not an empty page")
			})

			t.Run("pages, and the cursor resumes where the page stopped", func(t *testing.T) {
				first := Do(t, "GET", fmt.Sprintf("/api/v2/runs?task_id=%d&limit=1", taskID), nil).JSON
				Eq(t, first.Get("items").Len(), 1)
				// Ids descend, so page one is the newest run: the historical fixture.
				Eq(t, first.Get("items", 0, "id"), historicalRunID)
				Eq(t, first.Get("next_cursor"), fmt.Sprint(historicalRunID))

				second := Do(t, "GET", fmt.Sprintf("/api/v2/runs?task_id=%d&limit=1&cursor=%s", taskID, first.Get("next_cursor").Str()), nil).JSON
				Eq(t, second.Get("items", 0, "id"), fixture.RunID, "page two must resume below the cursor")
				Eq(t, second.Get("next_cursor"), nil, "that was the last page")
			})

			t.Run("rejects a query parameter it cannot parse", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/runs?status=nonsense", nil)
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})

			t.Run("carries no presentation-shaped field", func(t *testing.T) {
				items := list(t).Get("items")
				keys := items.Get(0).Keys()
				keys = append(keys, items.Find(func(r V) bool { return !r.Get("session").Null() }).Get("session").Keys()...)
				bad := A{}
				for _, k := range keys {
					if runsPresentation.MatchString(k) {
						bad = append(bad, k)
					}
				}
				Eq(t, bad, A{}, "presentation-shaped key(s) on a live v2 payload")
			})
		})

		t.Run("GET /api/v2/runs/{id}", func(t *testing.T) {
			t.Run("returns the run", func(t *testing.T) {
				r := Do(t, "GET", fmt.Sprintf("/api/v2/runs/%d", fixture.RunID), nil)
				Eq(t, r.Status, 200)
				Eq(t, r.JSON.Get("id"), fixture.RunID)
				Eq(t, r.JSON.Get("task_id"), taskID)
			})

			t.Run("404s an id that is not a run", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/runs/99999999", nil)
				Eq(t, r.Status, 404)
				Eq(t, r.JSON.Get("error", "code"), "not_found")
			})

			t.Run("400s an id that is not a number", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/runs/not-an-id", nil)
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
			})
		})

		t.Run("GET /api/v2/runs/{id}/buffer", func(t *testing.T) {
			t.Run("returns byte-for-byte what the legacy route returns for the same run", func(t *testing.T) {
				// Wait for the fixture PTY's first output so the comparison is over a buffer with real
				// content, not two empty strings.
				Until(t, "the fixture PTY's ready marker", runsWait, func() bool {
					return strings.Contains(runsBuffer(t, fixture.RunID).Get("data").Str(), PtyReadyMarker)
				})

				// Both reads hit the same in-process buffer; read them back to back. The PTY is a `cat`
				// nobody writes to, so no live chunk lands in between.
				next := Do(t, "GET", fmt.Sprintf("/api/v2/runs/%d/buffer", fixture.RunID), nil)
				legacy := Do(t, "GET", fmt.Sprintf("/api/runs/%d/buffer", fixture.RunID), nil)
				Eq(t, next.Status, 200)
				Eq(t, legacy.Status, 200)
				Eq(t, next.JSON.Get("data"), legacy.JSON.Get("data"), "v2's replay buffer must be byte-identical to the legacy route's")
				Eq(t, next.JSON.Get("offset"), legacy.JSON.Get("offset"), "the all-time byte offset must match")
				Eq(t, next.JSON.Get("running"), true)
				Eq(t, next.JSON.Get("cols"), 120)
				Eq(t, next.JSON.Get("rows"), 40)
			})

			t.Run("covers [offset - data.length, offset)", func(t *testing.T) {
				body := runsBuffer(t, fixture.RunID)
				True(t, body.Get("offset").Num() >= float64(body.Get("data").Len()),
					"offset %v cannot be behind the buffer it ends", body.Get("offset"))
			})

			t.Run("answers an unknown run with an empty buffer, not a 404", func(t *testing.T) {
				// The PTY manager retains dead buffers and legitimately knows nothing about an id it
				// never saw — "no output" is the honest answer, not an error.
				r := Do(t, "GET", "/api/v2/runs/99999999/buffer", nil)
				Eq(t, r.Status, 200)
				Eq(t, r.JSON.Get("data"), "")
				Eq(t, r.JSON.Get("running"), false)
			})

			t.Run("drops the settings values that rode along on the legacy response", func(t *testing.T) {
				body := runsBuffer(t, fixture.RunID)
				for _, k := range []string{"bottomPaddingRows", "scrollSensitivity"} {
					True(t, !body.Has(k), k+" is a Settings → Terminal value, not run data")
				}
			})
		})

		t.Run("GET /api/v2/runs/{id}/question", func(t *testing.T) {
			question := func(t *testing.T) Res {
				t.Helper()
				return Do(t, "GET", fmt.Sprintf("/api/v2/runs/%d/question", historicalRunID), nil)
			}

			t.Run("returns null when the agent is not blocked", func(t *testing.T) {
				r := question(t)
				Eq(t, r.Status, 200)
				Eq(t, r.JSON.Get("question"), nil)
			})

			t.Run("passes the AskUserQuestion payload through, extra fields and all", func(t *testing.T) {
				payload := J{"questions": A{J{
					"question":    "Which cache backend?",
					"header":      "Cache",
					"multiSelect": false,
					"options":     A{J{"label": "Redis", "description": "Already deployed"}},
					// A field v2 does not declare: the schema is loose precisely so a newer Claude Code
					// can add one without it being stripped here.
					"preview": "redis://",
				}}}
				Exec(t, "UPDATE agent_run SET pending_question = ? WHERE id = ?", Of(payload).String(), historicalRunID)
				r := question(t)
				Eq(t, r.Status, 200)
				Eq(t, r.JSON.Get("question"), payload)
			})

			t.Run("treats a corrupt payload as no question rather than failing", func(t *testing.T) {
				Exec(t, "UPDATE agent_run SET pending_question = ? WHERE id = ?", "{not json", historicalRunID)
				r := question(t)
				Eq(t, r.Status, 200)
				Eq(t, r.JSON.Get("question"), nil)
				Exec(t, "UPDATE agent_run SET pending_question = NULL WHERE id = ?", historicalRunID)
			})
		})

		t.Run("GET /api/v2/tool-calls", func(t *testing.T) {
			const older, newer = "npm run typecheck", "npm test"
			for _, command := range []string{older, newer} {
				Exec(t, "INSERT INTO tool_call (task_id, run_id, session, cwd, tool, command) VALUES (?, ?, ?, ?, 'Bash', ?)",
					taskID, fixture.RunID, "sess-1", RepoRoot(), command)
			}

			t.Run("returns the log newest-first with the live total", func(t *testing.T) {
				r := Do(t, "GET", "/api/v2/tool-calls", nil)
				Eq(t, r.Status, 200)
				first := r.JSON.Get("items", 0)
				Eq(t, first.Get("command"), newer)
				Eq(t, first.Get("tool"), "Bash")
				Eq(t, first.Get("run_id"), fixture.RunID)
				True(t, r.JSON.Get("total").Num() >= 2, "total should count every retained row, got %v", r.JSON.Get("total"))
				True(t, first.Get("created_at").Num() > 1_600_000_000_000, "created_at must be epoch milliseconds")
			})

			t.Run("pages by cursor", func(t *testing.T) {
				first := Do(t, "GET", "/api/v2/tool-calls?limit=1", nil).JSON
				Eq(t, first.Get("items").Len(), 1)
				Eq(t, first.Get("items", 0, "command"), newer)
				cursor := first.Get("next_cursor").Str()
				True(t, cursor != "", "there is more than one row, so a cursor is expected")

				second := Do(t, "GET", fmt.Sprintf("/api/v2/tool-calls?limit=1&cursor=%s", cursor), nil).JSON
				Eq(t, second.Get("items", 0, "command"), older, "page two must resume below the cursor")
			})
		})

		// ── the session lifecycle ──

		t.Run("session lifecycle", func(t *testing.T) {
			// Register the deterministic launchers ALONGSIDE the configured ones and pin one on this
			// task only, so nothing else on the shared host changes.
			settings := Get(t, "/api/v2/settings")
			provider := settings.Get("providers").Find(func(p V) bool { return p.Get("type").Str() == "claude-code" }).Get("id")
			launchers := A{}
			for _, l := range settings.Get("launchers").Arr() {
				launchers = append(launchers, l)
			}
			launchers = append(launchers,
				// Trailing `#` comments out the argv StackBoard appends.
				J{"name": runsTestLauncher, "provider": provider, "cmd": fmt.Sprintf("sh -c 'echo %s; exec cat' #", runsLauncherMarker)},
				J{"name": runsArgvLauncher, "provider": provider, "cmd": `sh -c 'echo "ARGV $*"; exec cat' argv`},
			)
			API(t, "PATCH", "/api/v2/settings", J{"launchers": launchers})

			repo := SeedRepo(t, "")
			lifeTaskID := SeedTask(t, "v2 lifecycle fixture", repo.Get("id").Int()).Get("id").Int()
			MoveTask(t, lifeTaskID, "in_progress")
			API(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", lifeTaskID), J{"launcher_name": runsTestLauncher})

			// The run POST /api/v2/runs created, then whatever restart replaced it.
			var runID int64
			t.Cleanup(func() {
				// Never leave a PTY running for the next test to trip over.
				if runID != 0 {
					Do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/stop", runID), "{}")
				}
			})
			markerUp := func(t *testing.T, id int64) bool {
				buf := runsBuffer(t, id)
				return buf.Get("running").Bool() && strings.Contains(buf.Get("data").Str(), runsLauncherMarker)
			}

			t.Run("starts a session for a task and returns the live run", func(t *testing.T) {
				// The task's history: a worker's run, then a verifier's — the transient visitor that
				// took the slot after it. A start that names no role (this POST, an Auto Start wake)
				// must come up as the WORKER's, or the card falls off the Agents page's Runs tab and
				// out of the board's service-agent filter.
				for _, role := range []string{"worker", "verifier"} {
					Exec(t, `INSERT INTO agent_run (task_id, status, role, ended_at) VALUES (?, 'completed', ?, unixepoch())`, lifeTaskID, role)
				}
				r := Do(t, "POST", "/api/v2/runs", J{"task_id": lifeTaskID})
				Status(t, r, 200)
				runID = r.JSON.Get("id").Int()
				Eq(t, r.JSON.Get("task_id"), lifeTaskID)
				Eq(t, r.JSON.Get("status"), "running")
				Eq(t, r.JSON.Get("role"), "worker", "a role-less start inherits the latest NON-transient role")
				True(t, !r.JSON.Get("session").Null(), "a just-started run must carry a live session")
				Eq(t, r.JSON.Get("session", "launcher"), runsTestLauncher, "the spawn's launcher is recorded")

				// The row is real, and so is the PTY behind it.
				row := Row(t, "SELECT * FROM agent_run WHERE id = ?", runID)
				Eq(t, row.Get("status"), "running")
				Eq(t, row.Get("task_id"), lifeTaskID)
				Until(t, "the started session's PTY to produce output", runsWait, func() bool { return markerUp(t, runID) })
			})

			t.Run("refuses a second session for a task that already has one", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/runs", J{"task_id": lifeTaskID})
				Eq(t, r.Status, 409)
				Eq(t, r.JSON.Get("error", "code"), "conflict")
				Match(t, r.JSON.Get("error", "message").Str(), fmt.Sprint(runID))
			})

			t.Run("404s a start for a task that does not exist", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/runs", J{"task_id": 99999999})
				Eq(t, r.Status, 404)
				Eq(t, r.JSON.Get("error", "code"), "not_found")
			})

			t.Run("400s a body that misses the schema", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/runs", J{"task_id": "twenty-seven"})
				Eq(t, r.Status, 400)
				Eq(t, r.JSON.Get("error", "code"), "invalid_request")
				Eq(t, r.JSON.Get("error", "details").Type(), "array", "a rejected body reports the failing paths")
			})

			t.Run("delivers a message to the run, and the PTY receives it", func(t *testing.T) {
				before := runsBuffer(t, runID).Get("offset").Num()
				message := fmt.Sprintf("v2-feedback-%d", time.Now().UnixMilli())
				r := Do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/feedback", runID), J{"text": message})
				Eq(t, r.Status, 200)
				Eq(t, r.JSON, J{"ok": true})

				// The fixture PTY echoes, so the message appearing in the buffer AFTER the write
				// offset proves the bytes reached the process — not just that the route answered.
				var buf V
				Until(t, "the PTY to echo the delivered message", runsWait, func() bool {
					buf = runsBuffer(t, runID)
					return strings.Contains(buf.Get("data").Str(), message)
				})
				True(t, buf.Get("offset").Num() > before, "delivering a message must advance the stream offset")
			})

			t.Run("409s feedback for a run with no live session", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/feedback", historicalRunID), J{"text": "nobody is listening"})
				Eq(t, r.Status, 409)
				Eq(t, r.JSON.Get("error", "code"), "conflict")
			})

			t.Run("resizes the PTY", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/resize", runID), J{"cols": 96, "rows": 24})
				Eq(t, r.Status, 200)
				Eq(t, r.JSON, J{"ok": true})

				// Asserted against the PTY's own geometry, which the buffer reports.
				var buf V
				Until(t, "the PTY to adopt the new size", runsWait, func() bool {
					buf = runsBuffer(t, runID)
					return buf.Get("cols").Is(96) && buf.Get("rows").Is(24)
				})
				Eq(t, buf.Get("cols"), 96)
				Eq(t, buf.Get("rows"), 24)
			})

			t.Run("409s a resize for a run with no live session", func(t *testing.T) {
				Eq(t, Do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/resize", historicalRunID), J{"cols": 80, "rows": 24}).Status, 409)
			})

			t.Run("takes an upload and lands it where the agent can read it", func(t *testing.T) {
				name := fmt.Sprintf("v2-upload-%d.txt", time.Now().UnixMilli())
				var form bytes.Buffer
				mw := multipart.NewWriter(&form)
				w, err := mw.CreateFormFile("file", name)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = w.Write([]byte("hello from the api"))
				_ = mw.Close()
				r := Do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/uploads", runID), form.Bytes(), "content-type", mw.FormDataContentType())
				Status(t, r, 200)
				Eq(t, r.JSON.Get("paths").Len(), 1)
				landed := r.JSON.Get("paths", 0).Str()
				Eq(t, filepath.Base(landed), name)
				b, err := os.ReadFile(landed)
				True(t, err == nil && string(b) == "hello from the api", "the bytes must actually be on disk at the returned path")
				_ = os.Remove(landed)
			})

			t.Run("restarts the run, minting a new one that resumes the task", func(t *testing.T) {
				previous := runID
				// A /clear'd conversation stays cleared across a resume (Focus's IDLE). A titled
				// transcript on disk makes this restart a resume; both are dropped again below.
				title := fmt.Sprintf("v2-runs-resume-%d", time.Now().UnixMilli())
				stub := runsWriteTitledStub(t, runsTranscriptPool(t, runsRun(t, previous).Get("session", "cwd").Str()), title)
				defer os.Remove(stub)
				Exec(t, "UPDATE agent_run SET cleared_at = unixepoch() WHERE id = ?", previous)
				Exec(t, "UPDATE task SET claude_session_id = ? WHERE id = ?", title, lifeTaskID)
				r := Do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/restart", previous), "{}")
				Status(t, r, 200)
				Ne(t, r.JSON.Get("id"), previous, "a restart mints a fresh run id")
				Eq(t, r.JSON.Get("task_id"), lifeTaskID)
				True(t, !r.JSON.Get("session").Null())
				runID = r.JSON.Get("id").Int()
				_ = os.Remove(stub)
				Exec(t, "UPDATE task SET claude_session_id = NULL WHERE id = ?", lifeTaskID)
				True(t, !r.JSON.Get("cleared_at").Null(), "the resume must carry the clear")

				// The old run's PTY is gone; the new one's is up.
				Eq(t, runsRun(t, previous).Get("session"), nil, "the replaced run must no longer hold a PTY")
				Until(t, "the restarted session's PTY", runsWait, func() bool { return markerUp(t, runID) })
			})

			t.Run("404s a restart of a run with no live PTY", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/restart", historicalRunID), "{}")
				Eq(t, r.Status, 404)
				Eq(t, r.JSON.Get("error", "code"), "not_found")
			})

			t.Run("swaps the launcher by restarting the live session", func(t *testing.T) {
				previous := runID
				r := Do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/launcher-swap", previous), J{"mode": "stop"})
				Eq(t, r.Status, 200)
				Eq(t, r.JSON, J{"mode": "stop"})

				// Fire-and-forget by design: the swap restarts in the background, so the effect to
				// assert is that the task ends up on a NEW live run.
				var fresh V
				Until(t, "the launcher swap to respawn the session", runsWait, func() bool {
					fresh = runsFreshLive(t, lifeTaskID, previous)
					return !fresh.Null()
				})
				runID = fresh.Get("id").Int()
				Eq(t, fresh.Get("session", "launcher"), runsTestLauncher)
			})

			t.Run("404s a launcher swap for a run with no live session", func(t *testing.T) {
				Eq(t, Do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/launcher-swap", historicalRunID), "{}").Status, 404)
			})

			t.Run("restarts FRESH on a /clear under changed spawn settings, so the respawn re-/renames", func(t *testing.T) {
				// Claude Code's /clear writes a stub transcript that INHERITS the title. A respawn that
				// `--resume`d by title matched that stub, counted as a resume, and never queued the
				// `/rename` a plain /clear injects.
				API(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", lifeTaskID), J{"launcher_name": runsArgvLauncher})
				title := fmt.Sprintf("v2-runs-clear-%d", time.Now().UnixMilli())
				cwd := runsRun(t, runID).Get("session", "cwd").Str()
				pool := runsTranscriptPool(t, cwd)
				stub := runsWriteTitledStub(t, pool, title)
				defer func() {
					_ = os.Remove(stub)
					_ = os.Remove(pool) // not empty, or already gone — leave it
				}()
				// A null snapshot is a run from before `restart_for` — a /clear restarts it.
				Exec(t, "UPDATE task SET claude_session_id = ? WHERE id = ?", title, lifeTaskID)
				Exec(t, "UPDATE agent_run SET spawn_settings = NULL WHERE id = ?", runID)

				previous := runID
				hook := Do(t, "POST", fmt.Sprintf("/api/agent-hooks/SessionStart?run=%d", previous), J{"source": "clear", "cwd": cwd})
				Eq(t, hook.Status, 200)
				var fresh V
				Until(t, "the /clear to respawn the session", runsWait, func() bool {
					fresh = runsFreshLive(t, lifeTaskID, previous)
					return !fresh.Null()
				})
				runID = fresh.Get("id").Int()
				var buf V
				Until(t, "the respawn to print its argv", runsWait, func() bool {
					buf = runsBuffer(t, runID)
					return strings.Contains(buf.Get("data").Str(), "ARGV")
				})
				NoMatch(t, buf.Get("data").Str(), `--resume`, "a cleared conversation has nothing to resume")
				// The pending first-start `/rename <title>` fences input until its
				// SessionStart:startup runs the rename — the plain /clear's path.
				Eq(t, buf.Get("input_locked"), true, "the respawn must be fenced for its /rename")
				// The respawn carries the clear, so Focus reads the card as IDLE.
				Until(t, "the respawn to carry cleared_at", runsWait, func() bool {
					return !runsRun(t, runID).Get("cleared_at").Null()
				})
			})

			t.Run("stops the run — the PTY dies, the row closes and the session parks", func(t *testing.T) {
				stopped := runID
				r := Do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/stop", stopped), "{}")
				Eq(t, r.Status, 200)
				Eq(t, r.JSON, J{"ok": true})

				// The PTY is really gone…
				var gone V
				Until(t, "the stopped run's PTY to exit", runsWait, func() bool {
					gone = runsRun(t, stopped)
					return gone.Get("session").Null()
				})
				// …and the row closed with it, rather than being left `running` forever.
				True(t, slices.Contains([]string{"killed", "completed", "failed"}, gone.Get("status").Str()),
					"a stopped run should not stay open, got %s", gone.Get("status").Str())
				True(t, !gone.Get("ended_at").Null(), "a closed run carries an end time")

				// Same side effect the legacy stop has: an explicit stop PARKS the session, so nothing
				// resumes it on its own.
				parked := Row(t, "SELECT auto_resume_suppressed FROM task WHERE id = ?", lifeTaskID)
				Eq(t, parked.Get("auto_resume_suppressed"), 1, "an explicit stop must park the session")
				runID = 0
			})

			t.Run("409s a stop for a run with no live session", func(t *testing.T) {
				r := Do(t, "POST", fmt.Sprintf("/api/v2/runs/%d/stop", historicalRunID), "{}")
				Eq(t, r.Status, 409)
				Eq(t, r.JSON.Get("error", "code"), "conflict")
			})
		})
	})
}
