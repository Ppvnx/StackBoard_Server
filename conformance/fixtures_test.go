//go:build conformance

package conformance_test

// M1-F1 — the shared fixture harness (D8, D9). Proves seed.go's SeedFullFixture produces the state the
// client's gates need, asserted over /api/v2 ONLY: the gates read the board through v2, so a fixture
// only visible in SQLite is not a fixture at all. Offline and deterministic — the git repo has no
// remote, the session is a daemon-spawned shell, and the one fixture that cannot exist offline (an
// open PR with CI status) is asserted on its UNAVAILABLE path, which is the path CI always takes.

import (
	"fmt"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestFixtures(t *testing.T) {
	// SeedQueuedSlackSend and SeedNavPlacement write host-global settings: put them back.
	before := Get(t, "/api/v2/settings")
	t.Cleanup(func() {
		API(t, "PATCH", "/api/v2/settings", J{
			"slack":         J{"send_delay_minutes": before.Get("slack", "send_delay_minutes")},
			"nav_placement": before.Get("nav_placement"),
		})
	})
	// Both runs are kept: the second one is the idempotency claim.
	first := SeedFullFixture(t)
	t.Cleanup(func() { CleanupFixture(first.RepoDir, &first.Live) })

	t.Run("seedFullFixture: the board", func(t *testing.T) {
		t.Run("puts at least one task in every board column", func(t *testing.T) {
			tasks := Get(t, "/api/v2/tasks").Get("items")
			for _, column := range ColumnIDs(t) {
				True(t, tasks.Some(func(x V) bool { return x.Get("column_id").Str() == column }), "no task in the %s column", column)
			}
		})

		t.Run("registers at least one repo", func(t *testing.T) {
			repos := Get(t, "/api/v2/repos").Get("items")
			True(t, repos.Len() > 0, "no configured repo — the Toolbox tabs have nothing to pick")
			True(t, !repos.ByID(first.RepoID).Null())
		})
	})

	t.Run("seedFullFixture: the live session and its worktree", func(t *testing.T) {
		t.Run("leaves the task with a running run", func(t *testing.T) {
			runs := Get(t, fmt.Sprintf("/api/v2/runs?task_id=%d&status=running", first.Live.TaskID)).Get("items")
			True(t, !runs.ByID(first.Live.RunID).Null(), "run %d is not running: %s", first.Live.RunID, runs)
		})

		t.Run("returns a non-empty file tree with the agent's change in it", func(t *testing.T) {
			files := Get(t, fmt.Sprintf("/api/v2/tasks/%d/files", first.Live.TaskID))
			True(t, files.Get("files").Len() > 0, "the worktree's tracked file tree is empty")
			True(t, files.Get("changed").Len() > 0, "nothing changed against the base — the diff will be empty")
		})

		t.Run("returns a non-empty diff", func(t *testing.T) {
			diff := Get(t, fmt.Sprintf("/api/v2/tasks/%d/diff", first.Live.TaskID)).Get("diff").Str()
			True(t, len(diff) > 0, "the diff is empty")
			Match(t, diff, `(?m)^diff --git`)
		})
	})

	t.Run("seedFullFixture: the orchestrator project", func(t *testing.T) {
		pid := first.Project.ProjectID
		t.Run("is listed, and carries its contract, its cards and its ledger", func(t *testing.T) {
			True(t, !Get(t, "/api/v2/projects").Get("items").ByID(pid).Null(), "the project is not listed")
			project := Get(t, fmt.Sprintf("/api/v2/projects/%d", pid))
			var ids []string
			for _, d := range project.Get("contract").Arr() {
				ids = append(ids, d.Get("id").Str())
			}
			Eq(t, ids, A{"D1", "D2"}, "the contract's deliverables did not survive the blob write")
			for _, card := range first.Project.CardIDs {
				True(t, !project.Get("cards").ByID(card).Null(), "card %d is missing", card)
			}
			ledger := Get(t, fmt.Sprintf("/api/v2/projects/%d/events", pid)).Get("items")
			True(t, ledger.Len() > 0, "the delivery ledger is empty")
			True(t, ledger.Some(func(e V) bool { return e.Get("kind").Str() == "blocked" }), "no blocked row on the ledger: %s", ledger)
		})

		t.Run("stays out of the build phase, so no cascade starts mid-run", func(t *testing.T) {
			project := Get(t, fmt.Sprintf("/api/v2/projects/%d", pid))
			Eq(t, project.Get("status"), "planning")
			Eq(t, project.Get("cascade_active"), false, "a fixture project must not dispatch workers")
		})
	})

	t.Run("seedFullFixture: the remaining screens", func(t *testing.T) {
		t.Run("configures a custom tab, so /custom/[id] has a route", func(t *testing.T) {
			tabs := Get(t, "/api/v2/custom-tabs").Get("items")
			True(t, tabs.Some(func(x V) bool { return x.Get("id").Str() == first.CustomTabID }), "the custom tab is missing")
		})

		t.Run("leaves an unread notification in the hub", func(t *testing.T) {
			row := Of(first.Notification)
			True(t, row.Get("read_at").Null(), "the fixture did not leave the row unread")
			Eq(t, row.Get("type"), "test")
			True(t, !Get(t, "/api/v2/notifications?limit=500").Get("items").ByID(row.Get("id")).Null(), "the seeded notification is not in the hub")
		})

		t.Run("leaves a pending row in the Slack send queue", func(t *testing.T) {
			items := Get(t, "/api/v2/slack/queue").Get("items")
			row := items.ByID(first.Slack.QueuedSendID)
			True(t, !row.Null(), "the queued send is not pending: %s", items)
			Eq(t, row.Get("status"), "pending")
		})

		t.Run("moves a page into the Toolbox", func(t *testing.T) {
			placement := Get(t, "/api/v2/settings").Get("nav_placement")
			placed := 0
			for _, k := range placement.Keys() {
				if placement.Get(k).Str() == "toolbox" {
					placed++
				}
			}
			True(t, placed > 0, "nav_placement places nothing in the Toolbox — the hosted-page path is untested")
		})

		t.Run("leaves Slack disconnected, which is a fixture and not a skip", func(t *testing.T) {
			conn := Get(t, "/api/v2/slack/connection")
			Eq(t, conn.Get("user_token_configured"), false)
			True(t, conn.Get("team_id").Null())
		})
	})

	t.Run("seedOpenPr", func(t *testing.T) {
		t.Run("reports the fixture unavailable offline, with a reason", func(t *testing.T) {
			pr := first.PR
			True(t, !pr.Available, "an open PR fixture cannot exist offline")
			True(t, pr.Reason != "", "an unavailable fixture must say why")
			True(t, pr.PR == nil, "an unavailable fixture must not carry a faked snapshot")
		})

		t.Run("reports unavailable — never throws — when a supplied PR cannot be tracked", func(t *testing.T) {
			// The failure has to come back as {available: false, reason}, or a consuming gate would crash
			// instead of recording "fixture impossible".
			bad := "https://example.invalid/not/a/pull/request"
			pr := SeedOpenPr(t, bad)
			True(t, !pr.Available)
			Match(t, pr.Reason, `could not be tracked`)
			True(t, pr.PR == nil)
			// Nothing was tracked and nothing was fabricated: a made-up pr_snapshot row would make a gate
			// pass on data nobody ever saw.
			True(t, !Get(t, "/api/v2/prs").Get("items").Some(func(p V) bool { return p.Get("url").Str() == bad }))
		})
	})

	t.Run("seedFullFixture: run twice", func(t *testing.T) {
		t.Run("seeds a second, independent copy without throwing", func(t *testing.T) {
			second := SeedFullFixture(t)
			t.Cleanup(func() { CleanupFixture(second.RepoDir, &second.Live) })
			True(t, second.RepoID != first.RepoID)
			True(t, second.CustomTabID != first.CustomTabID)
			True(t, second.Project.ProjectID != first.Project.ProjectID)
			True(t, second.Live.TaskID != first.Live.TaskID)
			True(t, second.Slack.QueuedSendID != first.Slack.QueuedSendID)

			// And the second copy is as usable as the first.
			True(t, Get(t, fmt.Sprintf("/api/v2/tasks/%d/diff", second.Live.TaskID)).Get("diff").Len() > 0, "the second copy's worktree carries no changes")
			pending := Get(t, "/api/v2/slack/queue").Get("items").Filter(func(s V) bool { return s.Get("status").Str() == "pending" })
			True(t, len(pending) >= 2, "both queued sends should still be pending")
		})
	})
}
