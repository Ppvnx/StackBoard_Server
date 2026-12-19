//go:build conformance

package apiv2

// The insight group (M0-F16, D12): stats, status, states, todos, toolbox — and `version`, M0-F6's
// worked endpoint, which this group's doc adopted and which is covered here as well as in
// version_test.go.
//
// A 200 is never just "the route answered": the route wrapper validated the real payload against
// its declared schema before shipping it, and a mismatch would have been a 500.
//
// Determinism, which this group has to work for:
//   - `/api/v2/status` and `/api/v2/status/usage` NEVER probe on a plain read — that is the whole
//     reason they answer from the last round / the cron snapshot. No test here passes `?refresh=1`,
//     so no test spawns `gh`, calls Jira, or touches the network. The one named refresh below asks
//     for `git` and nothing else, which is a local `git --version` — and that it stays local is
//     exactly what it is there to prove.
//   - The two toolbox kills are exercised with `dry_run: true` ONLY. A test that actually ran them
//     would SIGKILL the browsers and simulators of whoever is running the suite.
//   - Stats and concurrency read the isolated temp DB, so the numbers are the harness's own; the
//     assertions pin shape, scale and derivation rather than values a sibling test could move.

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// insightPresentation is the presentation check's pattern, applied to LIVE payload keys.
var insightPresentation = regexp.MustCompile(`(?i)display|formatted|_html|_text`)

// insightDateString is a pre-formatted date on the wire.
var insightDateString = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}([T ]|$)`)

// insightMsFloor is epoch ms for 2001-09-09. Anything below it is a seconds value in disguise.
const insightMsFloor = 1_000_000_000_000

func insightIsInt(v V) bool { return v.Type() == "number" && v.Num() == math.Trunc(v.Num()) }

func insightAssertError(t *testing.T, res Res, code string) {
	t.Helper()
	Eq(t, res.JSON.Get("error", "code"), code, "expected %s, got %d: %s", code, res.Status, res.Text)
	Eq(t, res.JSON.Get("error", "message").Type(), "string")
}

// insightDomainOnly walks a payload and fails on every key that looks like presentation and every
// string that looks like a pre-formatted date. Both are banned on the wire.
func insightDomainOnly(t *testing.T, body V, what string) {
	t.Helper()
	presentation, dateStrings := []string{}, []string{}
	var scan func(v V, path string)
	scan = func(v V, path string) {
		switch v.Type() {
		case "array":
			for i, x := range v.Arr() {
				scan(x, fmt.Sprintf("%s[%d]", path, i))
			}
		case "object":
			for _, k := range v.Keys() {
				x := v.Get(k)
				if insightPresentation.MatchString(k) {
					presentation = append(presentation, path+"."+k)
				}
				if x.Type() == "string" && insightDateString.MatchString(x.Str()) {
					dateStrings = append(dateStrings, fmt.Sprintf("%s.%s = %s", path, k, x.Str()))
				}
				scan(x, path+"."+k)
			}
		}
	}
	scan(body, "$")
	Eq(t, presentation, A{}, what+": presentation-shaped key(s)")
	Eq(t, dateStrings, A{}, what+": pre-formatted date string(s)")
}

func TestInsight(t *testing.T) {
	t.Run("api/v2 insight — stats, status, states, todos, toolbox, version", func(t *testing.T) {
		// ── stats ───────────────────────────────────────────────────────────
		t.Run("GET /api/v2/stats", func(t *testing.T) {
			res := Do(t, "GET", "/api/v2/stats", nil)
			Eq(t, res.Status, 200, "expected 200, got %d: %s", res.Status, res.Text)
			body := res.JSON

			t.Run("returns exactly the declared top-level surface", func(t *testing.T) {
				Eq(t, body.Keys(), A{"active_sessions", "by_column", "by_repo", "daily", "done_by_day_14",
					"previous", "tasks_done_all_time", "tasks_total", "windows"})
			})

			t.Run("counts the board — a seeded task shows up in the totals", func(t *testing.T) {
				before := Get(t, "/api/v2/stats").Get("tasks_total").Num()
				SeedTask(t, "insight stats fixture")
				after := Get(t, "/api/v2/stats").Get("tasks_total").Num()
				// ponytail: monotonic, not exact — the JS suite seeded concurrently from other files.
				True(t, after > before, "a new task should raise tasks_total (%v -> %v)", before, after)
			})

			t.Run("buckets by column id, without the lane's label or colour", func(t *testing.T) {
				True(t, body.Get("by_column").Type() == "array" && body.Get("by_column").Len() > 0)
				for _, c := range body.Get("by_column").Arr() {
					Eq(t, c.Keys(), A{"column_id", "count"})
					True(t, insightIsInt(c.Get("count")) && c.Get("count").Num() >= 0)
				}
				backlog := body.Get("by_column").Find(func(c V) bool { return c.Get("column_id").Str() == "backlog" })
				True(t, !backlog.Null(), "every real column is represented, backlog included")
			})

			t.Run("carries every window, with spans in milliseconds", func(t *testing.T) {
				Eq(t, body.Get("windows").Keys(), A{"30d", "7d", "today"})
				for _, name := range body.Get("windows").Keys() {
					w := body.Get("windows", name)
					True(t, insightIsInt(w.Get("agent_runtime_ms")), name+".agent_runtime_ms")
					m := w.Get("median_time_to_done_ms")
					True(t, m.Null() || m.Type() == "number",
						name+`.median_time_to_done_ms is a number or null, never a "2h 5m" string`)
					True(t, !w.Has("medianTimeToDoneSec"), name+" keeps no camelCase lib field")
				}
			})

			t.Run("carries the period before each window, in the same shape", func(t *testing.T) {
				Eq(t, body.Get("previous").Keys(), A{"30d", "7d", "today"})
				for _, name := range body.Get("windows").Keys() {
					Eq(t, body.Get("previous", name).Keys(), body.Get("windows", name).Keys(),
						"previous.%s mirrors windows.%s", name, name)
				}
			})

			t.Run("tiles each window with its daily buckets — the figure IS the sum of the points", func(t *testing.T) {
				// Windows are local calendar days (7d = today + the six before), so what a reader gets
				// by hovering the sparkline and adding up is the headline. Agent runtime included: the
				// integration clips each sample's held span to the bucket, so midnight splits a span
				// instead of dropping it.
				sum := func(series V, n int) float64 {
					points := series.Arr()
					if len(points) > n {
						points = points[len(points)-n:]
					}
					total := 0.0
					for _, p := range points {
						total += p.Get("count").Num()
					}
					return total
				}
				for name, n := range map[string]int{"today": 1, "7d": 7, "30d": 30} {
					w := body.Get("windows", name)
					for _, field := range []string{"done", "prs", "prs_merged", "workflows", "user_prompts",
						"injected_prompts", "agent_runs", "agent_runtime_ms"} {
						Eq(t, w.Get(field), sum(body.Get("daily", field), n), name+"."+field)
					}
				}
			})

			t.Run("keys every daily series by the epoch-ms start of the day, not YYYY-MM-DD", func(t *testing.T) {
				series := body.Get("daily")
				Eq(t, series.Len(), 9, "nine per-day series")
				for _, name := range series.Keys() {
					points := series.Get(name)
					Eq(t, points.Type(), "array", "daily.%s is an array", name)
					prev := 0.0
					for _, p := range points.Arr() {
						True(t, insightIsInt(p.Get("day")) && p.Get("day").Num() > insightMsFloor,
							"daily.%s: day should be epoch ms", name)
						// Chronological, and one bucket per day — a client can index straight in.
						True(t, p.Get("day").Num() >= prev, "daily.%s is chronological", name)
						prev = p.Get("day").Num()
					}
				}
				Eq(t, series.Get("done").Len(), 30, "the daily series covers 30 days")
				Eq(t, body.Get("done_by_day_14").Len(), 14, "done_by_day_14 covers 14")
			})

			t.Run("carries no presentation-shaped key and no date string", func(t *testing.T) {
				insightDomainOnly(t, body, "GET /api/v2/stats")
			})

			t.Run("is the only /api/stats — the legacy route is retired", func(t *testing.T) {
				Eq(t, Do(t, "GET", "/api/stats", nil).Status, 404, "M1-F22 deleted the legacy stats route")
			})
		})

		t.Run("GET /api/v2/stats/concurrency", func(t *testing.T) {
			t.Run("returns the resolved window and its buckets", func(t *testing.T) {
				res := Do(t, "GET", "/api/v2/stats/concurrency?range=1h", nil)
				Eq(t, res.Status, 200, "expected 200, got %d: %s", res.Status, res.Text)
				Eq(t, res.JSON.Get("range_ms"), 3_600_000, "1h resolves to one hour")
				Eq(t, res.JSON.Get("bucket_ms"), 60_000, "…bucketed by the minute")
				for _, b := range res.JSON.Get("buckets").Arr() {
					True(t, insightIsInt(b.Get("start")) && b.Get("start").Num() > insightMsFloor,
						"bucket start is epoch ms, not seconds")
				}
				Eq(t, res.JSON.Get("current_working_run_ids").Type(), "array")
				insightDomainOnly(t, res.JSON, "GET /api/v2/stats/concurrency")
			})

			t.Run("defaults to 24h", func(t *testing.T) {
				res := Do(t, "GET", "/api/v2/stats/concurrency", nil)
				Eq(t, res.Status, 200)
				Eq(t, res.JSON.Get("range_ms"), 24*3_600_000)
			})

			t.Run("400s an unknown range instead of silently serving another window", func(t *testing.T) {
				res := Do(t, "GET", "/api/v2/stats/concurrency?range=90d", nil)
				insightAssertError(t, res, "invalid_request")
				True(t, res.JSON.Get("error", "details", "allowed").Some(func(v V) bool { return v.Str() == "30d" }),
					"the error names the valid set")
			})

			t.Run("drops the legacy route's joined-in task titles", func(t *testing.T) {
				res := Do(t, "GET", "/api/v2/stats/concurrency?range=1h", nil)
				True(t, !res.JSON.Has("currentWorkingTitles"))
				True(t, !res.JSON.Has("current_working_titles"))
				// A title is a fact about a task, so a client that wants one reads the task. The
				// legacy route that joined them in is retired.
				Eq(t, Do(t, "GET", "/api/stats/concurrency?range=1h", nil).Status, 404)
			})
		})

		// ── status ──────────────────────────────────────────────────────────
		t.Run("GET /api/v2/status", func(t *testing.T) {
			t.Run("answers from the last round and never probes on a plain read", func(t *testing.T) {
				res := Do(t, "GET", "/api/v2/status", nil)
				Eq(t, res.Status, 200, "expected 200, got %d: %s", res.Status, res.Text)
				Eq(t, res.JSON.Keys(), A{"checked_at", "items"})
				Eq(t, res.JSON.Get("items").Type(), "array")
				if res.JSON.Get("checked_at").Null() {
					Eq(t, res.JSON.Get("items"), A{}, "no round yet ⇒ nothing to report")
				} else {
					True(t, res.JSON.Get("checked_at").Num() > insightMsFloor, "checked_at is epoch ms")
				}
				for _, c := range res.JSON.Get("items").Arr() {
					Eq(t, c.Keys(), A{"detail", "hint", "id", "ok"})
					Eq(t, c.Get("ok").Type(), "boolean")
					True(t, !c.Has("label"), "the wording is the client's; `id` is the fact")
				}
				insightDomainOnly(t, res.JSON, "GET /api/v2/status")
			})

			t.Run("probes only the checks `refresh` names", func(t *testing.T) {
				// `?refresh=<ids>` is what lets the setup wizard pay for the step on screen instead of
				// a Jira call, `aws sts`, `gh api` and Slack to render "git: ok". Asserted against what
				// was already cached rather than against an empty round, so a sibling that refreshed
				// first cannot make this one fail — nothing NEW may appear but the id asked for.
				//
				// A sibling that refreshes BETWEEN the two reads still can, though (setup's
				// `?refresh=stack` landed inside that window on two full runs in a row). So the pair is
				// retaken when a stranger shows up — a real leak (the named refresh probing more than it
				// was asked) fails all three takes.
				var known map[string]bool
				var res Res
				for take := 0; take < 3; take++ {
					known = map[string]bool{}
					for _, c := range Do(t, "GET", "/api/v2/status", nil).JSON.Get("items").Arr() {
						known[c.Get("id").Str()] = true
					}
					res = Do(t, "GET", "/api/v2/status?refresh=git", nil)
					strangers := res.JSON.Get("items").Filter(func(c V) bool {
						return c.Get("id").Str() != "git" && !known[c.Get("id").Str()]
					})
					if len(strangers) == 0 {
						break
					}
				}
				Eq(t, res.Status, 200, "expected 200, got %d", res.Status)
				True(t, res.JSON.Get("checked_at").Num() > insightMsFloor, "a named refresh IS a round")

				git := res.JSON.Get("items").ByID("git")
				True(t, !git.Null(), "the named check ran")
				Eq(t, git.Get("ok"), true, "`git --version` is the one probe with no network")
				for _, c := range res.JSON.Get("items").Arr() {
					id := c.Get("id").Str()
					True(t, id == "git" || known[id], "%s was probed and nobody asked for it", id)
				}

				// The merge: a named refresh keeps what it did not ask about.
				for id := range known {
					True(t, !res.JSON.Get("items").ByID(id).Null(), "%s was dropped by a refresh that did not name it", id)
				}
			})
		})

		t.Run("GET /api/v2/status/usage", func(t *testing.T) {
			t.Run("serves the cron snapshot, with every collection present", func(t *testing.T) {
				res := Do(t, "GET", "/api/v2/status/usage", nil)
				Eq(t, res.Status, 200, "expected 200, got %d: %s", res.Status, res.Text)
				body := res.JSON
				Eq(t, body.Keys(), A{"antigravity", "bifrost", "claude_platform", "codex", "colab", "cursor", "gemini",
					"google_flow", "minimax", "seats", "snapshot_at"})
				// The test host never connects Colab or has gflow, so there is no balance to read.
				Eq(t, body.Get("colab"), nil)
				Eq(t, body.Get("google_flow"), nil)
				// claude-platform is off by default and has no Admin key here.
				Eq(t, body.Get("claude_platform"), nil)
				for _, key := range []string{"seats", "bifrost", "minimax", "antigravity", "gemini", "cursor"} {
					Eq(t, body.Get(key).Type(), "array", "%s is always an array", key)
				}
				if body.Get("snapshot_at").Null() {
					Eq(t, body.Get("seats"), A{}, "no snapshot ⇒ nothing to price")
					Eq(t, body.Get("codex"), nil)
				}
			})

			t.Run("drops showPacing — a settings mirror is not usage data", func(t *testing.T) {
				body := Do(t, "GET", "/api/v2/status/usage", nil).JSON
				True(t, !body.Has("showPacing") && !body.Has("show_pacing"))
			})

			t.Run("carries no vendor date string, however deep", func(t *testing.T) {
				insightDomainOnly(t, Do(t, "GET", "/api/v2/status/usage", nil).JSON, "GET /api/v2/status/usage")
			})
		})

		// ── states ──────────────────────────────────────────────────────────
		t.Run("GET /api/v2/states", func(t *testing.T) {
			res := Do(t, "GET", "/api/v2/states", nil)
			Eq(t, res.Status, 200, "expected 200, got %d: %s", res.Status, res.Text)
			items := res.JSON.Get("items")

			t.Run("lists every automatic transition, each resolved against the column model", func(t *testing.T) {
				True(t, items.Len() >= 10, "expected the full catalogue, got %d", items.Len())
				ids := map[string]bool{}
				for _, c := range Get(t, "/api/v2/columns").Get("items").Arr() {
					ids[c.Get("id").Str()] = true
				}
				for _, r := range items.Arr() {
					id := r.Get("id").Str()
					True(t, r.Get("to").Null() || ids[r.Get("to").Str()], "%s.to is a real column: %s", id, r.Get("to"))
					for _, f := range r.Get("from").Strs() {
						True(t, ids[f], "%s.from names a real column: %s", id, f)
					}
					Eq(t, r.Get("description").Type(), "string")
					True(t, r.Get("description").Len() > 0)
				}
			})

			t.Run("carries the live patterns for the two configurable rules, and null elsewhere", func(t *testing.T) {
				configurable := items.Filter(func(r V) bool { return r.Get("configurable").Bool() })
				ids := []string{}
				for _, r := range configurable {
					ids = append(ids, r.Get("id").Str())
				}
				sort.Strings(ids)
				Eq(t, ids, A{"review_command", "testing_command"}, "exactly two rules have a knob")
				settings := Get(t, "/api/v2/settings")
				Eq(t, items.ByID("review_command").Get("patterns"), settings.Get("detect", "review_command_patterns"),
					"the patterns are the ones actually in effect, not a copy")
				for _, r := range items.Filter(func(r V) bool { return !r.Get("configurable").Bool() }) {
					Eq(t, r.Get("patterns"), nil, "%s has no knob, so no patterns", r.Get("id").Str())
				}
			})

			t.Run("names the PR rule's real outcome, so a client need not know the poller", func(t *testing.T) {
				merged := items.ByID("prs_resolved")
				Eq(t, merged.Get("to"), "pending_done")
				Eq(t, merged.Get("source"), "external")
				Eq(t, merged.Get("trigger"), "pr.merged")
			})

			t.Run("leaves the judge's landing column open — it varies by verdict", func(t *testing.T) {
				judge := items.ByID("judge_verdict")
				Eq(t, judge.Get("to"), nil)
				Eq(t, judge.Get("from"), A{"in_progress"})
			})
		})

		// ── todos (round-trip) ──────────────────────────────────────────────
		t.Run("todos round-trip", func(t *testing.T) {
			// Far enough out that the scheduled-sweep cron can never fire it mid-test.
			fireAt := time.Now().UnixMilli() + 30*24*3_600_000
			taskID := SeedTask(t, "insight todo fixture").Get("id").Int()
			var created V

			t.Run("writes one", func(t *testing.T) {
				res := Do(t, "POST", "/api/v2/todos", J{"task_id": taskID, "message": "  ship it  ", "fire_at": fireAt})
				Eq(t, res.Status, 200, "expected 200, got %d: %s", res.Status, res.Text)
				created = res.JSON
				Eq(t, created.Get("task_id"), taskID)
				Eq(t, created.Get("message"), "ship it", "the message is trimmed on the way in")
				Eq(t, created.Get("status"), "pending")
				Eq(t, created.Get("task_title"), "insight todo fixture")
			})

			t.Run("reads back exactly what was written", func(t *testing.T) {
				found := Get(t, "/api/v2/todos").Get("items").ByID(created.Get("id"))
				True(t, !found.Null(), "the written todo is in the collection")
				Eq(t, found, created, "write then read returns the written value")
			})

			t.Run("round-trips fire_at in epoch ms, through a table that stores seconds", func(t *testing.T) {
				found := Get(t, "/api/v2/todos").Get("items").ByID(created.Get("id"))
				True(t, found.Get("fire_at").Num() > insightMsFloor, "epoch ms, not the row's unix seconds")
				True(t, found.Get("created_at").Num() > insightMsFloor)
				Eq(t, found.Get("sent_at"), nil)
				// Seconds is the storage resolution, so the ms we sent come back floored.
				Eq(t, found.Get("fire_at"), fireAt/1000*1000)
			})

			t.Run("lands in scheduled_message, still storing unix SECONDS", func(t *testing.T) {
				// Read the table, not a second route: M1-F22 retired /api/scheduled, and the claim
				// worth keeping is that the epoch-ms wire format is a boundary conversion and not a
				// schema change underneath it.
				row := Row(t, "SELECT message, fire_at FROM scheduled_message WHERE id = ?", created.Get("id").Int())
				True(t, !row.Null(), "the v2 write lands in the scheduled_message table")
				Eq(t, row.Get("message"), "ship it")
				Eq(t, row.Get("fire_at"), fireAt/1000, "…still unix seconds there")
			})

			t.Run("rejects a blank message and an unknown task", func(t *testing.T) {
				blank := Do(t, "POST", "/api/v2/todos", J{"task_id": taskID, "message": "   ", "fire_at": fireAt})
				insightAssertError(t, blank, "invalid_request")

				ghost := Do(t, "POST", "/api/v2/todos", J{"task_id": 999_999, "message": "hi", "fire_at": fireAt})
				insightAssertError(t, ghost, "not_found")
			})

			t.Run("cancels it, and cancelling twice is a 404", func(t *testing.T) {
				id := created.Get("id").Int()
				res := Do(t, "DELETE", fmt.Sprintf("/api/v2/todos/%d", id), nil)
				Eq(t, res.Status, 200, res.Text)
				Eq(t, res.JSON, J{"cancelled": true})

				Eq(t, Get(t, "/api/v2/todos").Get("items").ByID(id).Get("status"), "cancelled")

				insightAssertError(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/todos/%d", id), nil), "not_found")
			})

			t.Run("400s a non-numeric id rather than blowing up on the bind", func(t *testing.T) {
				insightAssertError(t, Do(t, "DELETE", "/api/v2/todos/nope", nil), "invalid_request")
			})
		})

		// ── toolbox (round-trip) ────────────────────────────────────────────
		t.Run("toolbox round-trip", func(t *testing.T) {
			res := Do(t, "GET", "/api/v2/toolbox", nil)
			Eq(t, res.Status, 200, "expected 200, got %d: %s", res.Status, res.Text)
			items := res.JSON.Get("items")

			t.Run("reads both utilities and what each currently matches", func(t *testing.T) {
				ids := []string{}
				for _, x := range items.Arr() {
					ids = append(ids, x.Get("id").Str())
					True(t, insightIsInt(x.Get("matched")) && x.Get("matched").Num() >= 0, "%s.matched is a count", x.Get("id").Str())
					Eq(t, x.Get("supported").Type(), "boolean")
				}
				sort.Strings(ids)
				Eq(t, ids, A{"kill-playwright", "kill-simulators"})
			})

			t.Run("agrees with the write path — a dry run matches the read and kills nothing", func(t *testing.T) {
				// dry_run ONLY: a real kill here would SIGKILL the browsers and shut down the
				// simulators of whoever is running the suite.
				for _, x := range items.Arr() {
					id := x.Get("id").Str()
					r := Do(t, "POST", fmt.Sprintf("/api/v2/toolbox/%s", id), J{"dry_run": true})
					Eq(t, r.Status, 200, "%s: %s", id, r.Text)
					Eq(t, r.JSON.Get("killed"), 0, "%s: a dry run kills nothing", id)
					True(t, insightIsInt(r.JSON.Get("matched")) && r.JSON.Get("matched").Num() >= 0)
				}
				matched := func(v V) []float64 {
					out := []float64{}
					for _, x := range v.Arr() {
						out = append(out, x.Get("matched").Num())
					}
					return out
				}
				Eq(t, matched(Get(t, "/api/v2/toolbox").Get("items")), matched(items),
					"a dry run leaves the world exactly as it found it")
			})

			t.Run("rejects a malformed body the way it rejects a malformed response", func(t *testing.T) {
				r := Do(t, "POST", "/api/v2/toolbox/kill-playwright", J{"dry_run": "yes"})
				insightAssertError(t, r, "invalid_request")
			})

			t.Run("is the only toolbox surface left — the legacy route is retired", func(t *testing.T) {
				// M1-F22 deleted it. A GET is the cheap non-destructive way to tell, without firing a
				// POST that would SIGKILL real browsers.
				Eq(t, Do(t, "GET", "/api/toolbox/kill-playwright", nil).Status, 404, "the legacy route should be gone")
			})
		})

		// ── version ─────────────────────────────────────────────────────────
		t.Run("GET /api/v2/version", func(t *testing.T) {
			t.Run("is reachable from this group's doc too — build state as domain facts", func(t *testing.T) {
				res := Do(t, "GET", "/api/v2/version", nil)
				Eq(t, res.Status, 200, "expected 200, got %d: %s", res.Status, res.Text)
				Eq(t, res.JSON.Keys(), A{"behind", "comparable", "upstream"})
				True(t, insightIsInt(res.JSON.Get("behind")) && res.JSON.Get("behind").Num() >= 0)
				Eq(t, res.JSON.Get("comparable").Type(), "boolean")
				True(t, !res.JSON.Has("available"), "`available` is exactly `behind > 0`")
			})
		})
	})
}
