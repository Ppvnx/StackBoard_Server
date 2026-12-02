//go:build conformance

package apiv2

// The config group (M0-F13, D10 + D14): settings, launchers, agent definitions, flows, cron jobs,
// scheduled messages, installed tools, custom tabs, the extras catalog, Morning Warm and LAN-HTTPS
// state.
//
// Every assertion runs against the isolated harness host — a temp SQLite file AND a temp
// settings.json (`STACKBOARD_SETTINGS`), so nothing here can reach the user's real board or their
// real settings. A 200 is therefore never just "the route answered": the wrapper validated the live
// payload against its declared schema before shipping it, and a mismatch would have been a 500.
//
// Determinism, which is worth spelling out because this group is the one that touches the outside
// world:
//   - **Morning Warm** is read with `trigger_ids` empty — its default — so it maps over nothing and
//     makes NO call to claude.ai. The write verbs, which unavoidably would, are exercised only
//     through their request validation.
//   - **Extras install** is exercised only through its validation; a real install is a `git clone`.
//   - **setup-token** is exercised only through validation and a missing session;
//     `{ action: "start" }` spawns the `claude` CLI.
//   - **Host restart** is exercised through `dry_run`, which resolves the trigger and finds the
//     supervisor without firing it. Firing it would restart the host this suite is running on.
//   - The cron job this file runs is `true` — a shell builtin that exits 0 immediately — and its
//     completion is awaited by a BOUNDED POLL of the job's own status, never a sleep.
//
// Every settings mutation is undone when the test ends, because the files after it run against the
// same host.

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// configPresentation is the presentation check's pattern, applied to LIVE payload keys.
var configPresentation = regexp.MustCompile(`(?i)display|formatted|_html|_text`)

// configMsFloor is epoch ms for 2001-09-09. Anything below it is a seconds value in disguise.
const configMsFloor = 1_000_000_000_000

func configAssertError(t *testing.T, r Res, code string) {
	t.Helper()
	Eq(t, r.JSON.Get("error", "code"), code, "expected %s, got %d: %s", code, r.Status, r.Text)
	Eq(t, r.JSON.Get("error", "message").Type(), "string")
}

func configNoPresentationKeys(t *testing.T, v V, where string) {
	t.Helper()
	bad := []string{}
	for _, k := range v.Keys() {
		if configPresentation.MatchString(k) {
			bad = append(bad, k)
		}
	}
	Eq(t, bad, A{}, "presentation-shaped key(s) on %s: %s", where, strings.Join(bad, ", "))
}

func TestConfig(t *testing.T) {
	// Everything this file writes, snapshotted so the cleanup can put it all back. NOT `launchers`
	// (every launcher test deletes what it creates, so a wholesale restore would only REPLACE what
	// another file registered), and NOT `agents` or `flows`: `flows` needs no restore (every flow
	// test deletes what it creates), and `agents` needs only the one lingering write this file makes
	// — the `auditor` kickoff_template override — undone by a PER-AGENT write, which cannot drop an
	// entry another file created.
	settings := Get(t, "/api/v2/settings")
	original := J{"github": settings.Get("github"), "custom_tabs": settings.Get("custom_tabs")}
	// The RESOLVED kickoff, not the stored override: the cleanup puts it back with a per-agent
	// write, so what it needs is the string to restore.
	originalAuditorKickoff := Get(t, "/api/v2/agents/auditor").Get("kickoff_template")
	t.Cleanup(func() {
		// Putting the value back rather than removing the entry: a builtin's override cannot be
		// dropped with DELETE (409, by design), and an override holding exactly the code default
		// resolves identically.
		API(t, "PATCH", "/api/v2/agents/auditor", J{"kickoff_template": originalAuditorKickoff})
		API(t, "PATCH", "/api/v2/settings", original)
	})

	// ── settings ──────────────────────────────────────────────────────────

	t.Run("GET /api/v2/settings", func(t *testing.T) {
		t.Run("returns the full settings model, validated", func(t *testing.T) {
			r := Do(t, "GET", "/api/v2/settings", nil)
			Status(t, r, 200)
			configNoPresentationKeys(t, r.JSON, "the settings model")
		})

		t.Run("carries every top-level key the model declares", func(t *testing.T) {
			s := Get(t, "/api/v2/settings")
			// A spot-check across the whole surface — a schema that quietly stopped declaring a group
			// would strip it, and this is what notices.
			for _, key := range []string{"theme", "away", "parent_dir", "branch_prefix", "jira", "github", "terminal",
				"token_saving", "worktree_gc", "cron", "morning_warm", "providers", "launchers", "default_launcher",
				"slack", "notifications", "mcp", "skills", "plugins", "custom_tabs", "agents", "flows"} {
				True(t, s.Has(key), "settings is missing %s", key)
			}
		})

		t.Run("passes an unknown key through instead of stripping it", func(t *testing.T) {
			// The schema pins the shape, not every leaf. A key the settings model grows later must
			// survive the round trip, or every client silently loses it the day it is added.
			API(t, "PATCH", "/api/v2/settings", J{"sb_test_unknown_key": "kept"})
			Eq(t, Get(t, "/api/v2/settings").Get("sb_test_unknown_key"), "kept")
		})
	})

	t.Run("PATCH /api/v2/settings", func(t *testing.T) {
		t.Run("merges `ui` one key at a time — the client's arrangement, not the host's", func(t *testing.T) {
			// `ui` is opaque: the host stores and merges it and never reads a key. What it owes the
			// client is the merge — the board PATCHes one key per drag, and two drags in flight must
			// not clobber each other.
			base := Get(t, "/api/v2/settings")
			Eq(t, base.Get("ui").Type(), "object", "the group ships even when nothing is arranged")

			first := API(t, "PATCH", "/api/v2/settings", J{"ui": J{"stackboard.board.laneOrder": A{"in_review", "backlog"}}})
			Eq(t, first.Get("ui", "stackboard.board.laneOrder"), A{"in_review", "backlog"})

			second := API(t, "PATCH", "/api/v2/settings", J{"ui": J{"stackboard.sessions.favourites": A{"7"}}})
			Eq(t, second.Get("ui", "stackboard.board.laneOrder"), A{"in_review", "backlog"},
				"a second key clobbered the first — the group is being replaced, not merged")
			Eq(t, second.Get("ui", "stackboard.sessions.favourites"), A{"7"})

			// And it survives the read back, which is what makes the next client that connects draw
			// this board rather than its own last machine's.
			Eq(t, Get(t, "/api/v2/settings").Get("ui", "stackboard.board.laneOrder"), A{"in_review", "backlog"})
		})

		t.Run("defaults auto-continue at a usage limit to OFF, and round-trips the toggle", func(t *testing.T) {
			// Claude Code ARMS `autoContinueAtUsageLimit` itself, so a session parked on a weekly cap
			// resumes unattended the moment the window reopens — one here woke at 09:00 on a Saturday
			// and spent 41.7M cache-read tokens across 11 subagents against a laptop that stayed shut.
			// The default must stay false, and `token_saving` is a hand-written merge arm, so a key
			// added without one silently refuses every write.
			base := Get(t, "/api/v2/settings")
			Eq(t, base.Get("token_saving", "auto_continue_at_usage_limit"), false, "a StackBoard session must not resume itself by default")
			on := API(t, "PATCH", "/api/v2/settings", J{"token_saving": J{"auto_continue_at_usage_limit": true}})
			Eq(t, on.Get("token_saving", "auto_continue_at_usage_limit"), true, "the write did not take")
			Eq(t, on.Get("token_saving", "clear_context_on_plan_accept"), base.Get("token_saving", "clear_context_on_plan_accept"),
				"patching one token_saving key clobbered its siblings")
			off := API(t, "PATCH", "/api/v2/settings", J{"token_saving": J{"auto_continue_at_usage_limit": false}})
			Eq(t, off.Get("token_saving", "auto_continue_at_usage_limit"), false, "could not turn it back off")
		})

		t.Run("defaults Claude's file-changes panel to OFF, and round-trips the toggle", func(t *testing.T) {
			Eq(t, Get(t, "/api/v2/settings").Get("token_saving", "claude_diff_panel"), false)
			on := API(t, "PATCH", "/api/v2/settings", J{"token_saving": J{"claude_diff_panel": true}})
			Eq(t, on.Get("token_saving", "claude_diff_panel"), true, "the write did not take")
			off := API(t, "PATCH", "/api/v2/settings", J{"token_saving": J{"claude_diff_panel": false}})
			Eq(t, off.Get("token_saving", "claude_diff_panel"), false, "could not turn it back off")
		})

		t.Run("round-trips the Codex and agy harness knobs, merging rather than replacing", func(t *testing.T) {
			// `codex` is a hand-written merge arm: a key without one refuses every write.
			base := Get(t, "/api/v2/settings")
			Eq(t, base.Get("codex", "web_search"), "default")
			Eq(t, base.Get("agy", "terminal_sandbox"), false)
			Eq(t, base.Get("agy", "remote_control"), true, "Remote Control defaults on")
			Eq(t, base.Get("terminal", "remote_control"), true, "Remote Control defaults on")
			on := API(t, "PATCH", "/api/v2/settings", J{"codex": J{"web_search": "live", "reasoning_summary": "bogus"}, "agy": J{"terminal_sandbox": true}})
			Eq(t, on.Get("codex", "web_search"), "live")
			Eq(t, on.Get("codex", "reasoning_summary"), base.Get("codex", "reasoning_summary"), "an unknown value must not land")
			Eq(t, on.Get("codex", "cost"), base.Get("codex", "cost"), "patching web_search clobbered cost")
			Eq(t, on.Get("agy", "terminal_sandbox"), true)
			Eq(t, on.Get("agy", "fullscreen"), base.Get("agy", "fullscreen"))
			API(t, "PATCH", "/api/v2/settings", J{"codex": J{"web_search": base.Get("codex", "web_search")}, "agy": base.Get("agy")})
		})

		t.Run("round-trips a written value", func(t *testing.T) {
			labels := A{"sb-v2-config-test"}
			written := API(t, "PATCH", "/api/v2/settings", J{"github": J{"labels": labels}})
			Eq(t, written.Get("github", "labels"), labels, "the write did not echo the value")
			Eq(t, Get(t, "/api/v2/settings").Get("github", "labels"), labels, "the value did not survive the read")
		})

		t.Run("keeps an http MCP server's oauth block through the normalizer", func(t *testing.T) {
			// The normalizer rebuilds each server field by field, so a key it does not name is DROPPED.
			// Without `oauth` the pre-registered client id is lost and `--mcp-config` emits a bare url,
			// which sends Claude Code down Dynamic Client Registration; an Okta-style issuer refuses that
			// and the server never starts. Self-restoring: `mcp` is not in the cleanup's snapshot.
			before := Get(t, "/api/v2/settings").Get("mcp")
			defer API(t, "PATCH", "/api/v2/settings", J{"mcp": before})
			oauth := J{"clientId": "sb-test-client", "callbackPort": 3100}
			mcp := J{}
			for _, k := range before.Keys() {
				mcp[k] = before.Get(k)
			}
			mcp["servers"] = append(append(A{}, configToAny(before.Get("servers").Arr())...), J{
				"id": "sb-test-oauth", "label": "sb-test-oauth", "enabled": false,
				"transport": "http", "url": "https://example.invalid/mcp", "oauth": oauth,
			})
			written := API(t, "PATCH", "/api/v2/settings", J{"mcp": mcp})
			found := written.Get("mcp", "servers").ByID("sb-test-oauth")
			Eq(t, found.Get("oauth"), oauth, "oauth was stripped by the normalizer")
		})

		t.Run("merges a config group instead of replacing it", func(t *testing.T) {
			// The settings PATCH is partial one level deep: naming one field in a group must not blank
			// its siblings.
			before := Get(t, "/api/v2/settings")
			API(t, "PATCH", "/api/v2/settings", J{"worktree_gc": J{"keep_days": before.Get("worktree_gc", "keep_days")}})
			after := Get(t, "/api/v2/settings")
			Eq(t, after.Get("worktree_gc"), before.Get("worktree_gc"))
			Eq(t, after.Get("jira"), before.Get("jira"), "an untouched group must not change")
		})

		t.Run("rejects a body that misses its schema", func(t *testing.T) {
			r := Do(t, "PATCH", "/api/v2/settings", J{"away": "yes please"})
			configAssertError(t, r, "invalid_request")
			Eq(t, r.JSON.Get("error", "details").Type(), "array", "the schema issues should ride in details")
		})
	})

	// ── launchers ─────────────────────────────────────────────────────────

	t.Run("/api/v2/launchers", func(t *testing.T) {
		const name = "sb-v2-test-launcher"

		t.Run("lists the stored launchers and the default", func(t *testing.T) {
			r := Do(t, "GET", "/api/v2/launchers", nil)
			Status(t, r, 200)
			True(t, r.JSON.Get("items").Len() > 0, "the default settings ship launchers")
			True(t, r.JSON.Get("items").Some(func(l V) bool { return l.Get("name").Is(r.JSON.Get("default_launcher")) }),
				"default_launcher must name one of the launchers")
		})

		t.Run("creates, edits and deletes one", func(t *testing.T) {
			provider := Get(t, "/api/v2/launchers").Get("items", 0, "provider")

			created := API(t, "POST", "/api/v2/launchers", J{"name": name, "provider": provider, "cmd": "claude"})
			Eq(t, created, J{"name": name, "provider": provider, "cmd": "claude"})

			Eq(t, Get(t, fmt.Sprintf("/api/v2/launchers/%s", name)).Get("cmd"), "claude", "the create did not survive the read")

			patched := API(t, "PATCH", fmt.Sprintf("/api/v2/launchers/%s", name), J{"cmd": "claude --verbose"})
			Eq(t, patched.Get("cmd"), "claude --verbose")
			Eq(t, patched.Get("provider"), provider, "a partial patch must not drop untouched fields")
			Eq(t, Get(t, fmt.Sprintf("/api/v2/launchers/%s", name)).Get("cmd"), "claude --verbose", "the edit did not survive the read")

			Eq(t, API(t, "DELETE", fmt.Sprintf("/api/v2/launchers/%s", name), nil), J{"deleted": true})
			configAssertError(t, Do(t, "GET", fmt.Sprintf("/api/v2/launchers/%s", name), nil), "not_found")
		})

		t.Run("lifts a --model token out of cmd, as getSettings() always has", func(t *testing.T) {
			// Not a v2 behaviour: the settings read normalises CLI launchers onto the model-field shape,
			// so a `cmd` carrying `--model` comes back split. Pinned here because a client that PATCHed
			// the flag and read back a shorter `cmd` would otherwise reasonably think the write was lost.
			items := Get(t, "/api/v2/launchers").Get("items")
			// Only a provider with a model dropdown triggers the lift.
			withModels := Get(t, "/api/v2/settings").Get("providers").Find(func(p V) bool {
				typ := p.Get("type").Str()
				return p.Get("models").Len() > 0 && (typ == "claude-code" || typ == "codex")
			})
			if withModels.Null() {
				return // no such provider configured — nothing to pin
			}
			model := withModels.Get("models", 0, "id").Str()
			const lifted = "sb-v2-lift-launcher"
			API(t, "POST", "/api/v2/launchers", J{"name": lifted, "provider": withModels.Get("id"), "cmd": "claude --model " + model})
			read := Get(t, fmt.Sprintf("/api/v2/launchers/%s", lifted))
			Eq(t, read.Get("cmd"), "claude", "the --model token is stripped from cmd")
			Eq(t, read.Get("model"), model, "…and lifted into model")
			API(t, "DELETE", fmt.Sprintf("/api/v2/launchers/%s", lifted), nil)
			True(t, !items.Some(func(l V) bool { return l.Get("name").Str() == lifted }))
		})

		t.Run("refuses a duplicate name and an unknown provider", func(t *testing.T) {
			r := Get(t, "/api/v2/launchers")
			first := r.Get("items", 0)
			configAssertError(t, Do(t, "POST", "/api/v2/launchers", J{"name": first.Get("name"), "provider": first.Get("provider")}), "conflict")
			configAssertError(t, Do(t, "POST", "/api/v2/launchers", J{"name": "sb-v2-bogus", "provider": "no-such-provider"}), "invalid_request")
			// Deleting the default would leave every task unable to spawn.
			configAssertError(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/launchers/%s", r.Get("default_launcher").Str()), nil), "conflict")
		})
	})

	t.Run("/api/v2/setup/presets", func(t *testing.T) {
		snapshot := Get(t, "/api/v2/settings")
		// After EVERY test, not the describe: an applied preset turns on `priority.auto_resolve`.
		run := func(name string, fn func(t *testing.T)) {
			t.Run(name, func(t *testing.T) {
				t.Cleanup(func() { API(t, "PATCH", "/api/v2/settings", configPresetLeaves(snapshot)) })
				fn(t)
			})
		}

		run("lists every preset with its hints, and which one is active", func(t *testing.T) {
			r := Do(t, "GET", "/api/v2/setup/presets", nil)
			Status(t, r, 200)
			var ids []string
			for _, p := range r.JSON.Get("items").Arr() {
				ids = append(ids, p.Get("id").Str())
			}
			// Only the generic one is code; a team's comes from its extension (extensions_test.go
			// proves the merge on one).
			Eq(t, ids, A{"standard"})
			for _, p := range r.JSON.Get("items").Arr() {
				configNoPresentationKeys(t, p, "preset "+p.Get("id").Str())
				Eq(t, p.Get("hints", "api_key_label").Type(), "string")
				Eq(t, p.Get("hints", "slack_help").Type(), "string")
				Eq(t, p.Get("applied"), p.Get("id").Is(r.JSON.Get("active")))
			}
		})

		run("404s an unknown preset", func(t *testing.T) {
			configAssertError(t, Do(t, "POST", "/api/v2/setup/presets/nope/apply", nil), "not_found")
		})

		run("404s an unknown preset's repos", func(t *testing.T) {
			configAssertError(t, Do(t, "POST", "/api/v2/setup/presets/nope/repos", J{"name": "access"}), "not_found")
		})
	})

	t.Run("POST /api/v2/launchers/setup-token", func(t *testing.T) {
		t.Run("rejects a body that names no action", func(t *testing.T) {
			configAssertError(t, Do(t, "POST", "/api/v2/launchers/setup-token", J{}), "invalid_request")
			configAssertError(t, Do(t, "POST", "/api/v2/launchers/setup-token", J{"action": "submit"}), "invalid_request")
		})

		t.Run("404s on a session that does not exist", func(t *testing.T) {
			configAssertError(t, Do(t, "POST", "/api/v2/launchers/setup-token", J{"action": "status", "session_id": "sut_nope"}), "not_found")
		})

		t.Run("cancels unknown sessions idempotently", func(t *testing.T) {
			r := API(t, "POST", "/api/v2/launchers/setup-token", J{"action": "cancel", "session_id": "sut_nope"})
			Eq(t, r.Get("done"), true)
			Eq(t, r.Get("token"), nil)
		})
	})

	// ── agents ────────────────────────────────────────────────────────────

	t.Run("/api/v2/agents", func(t *testing.T) {
		t.Run("returns the resolved set, builtins and kickoff templates included", func(t *testing.T) {
			r := Do(t, "GET", "/api/v2/agents", nil)
			Status(t, r, 200)
			byBuiltin := map[string]V{}
			for _, a := range r.JSON.Get("items").Arr() {
				if b := a.Get("builtin").Str(); b != "" {
					byBuiltin[b] = a
				}
			}
			for _, builtin := range []string{"judge", "manager", "planner", "worker", "verifier", "auditor"} {
				_, ok := byBuiltin[builtin]
				True(t, ok, "the resolved set is missing the %s builtin", builtin)
			}
			// The orchestrator builtins carry the per-run kickoff, and it must be readable through v2.
			True(t, byBuiltin["worker"].Get("kickoff_template").Len() > 0, "the worker builtin should carry its kickoff_template")
		})

		// THE SUBJECT IS `auditor`. The claim is about *a* builtin, so any will do — but this file
		// leaves the override in place until its cleanup, and for that time every reader on the
		// shared host sees it. A page test that reads a live builtin's `kickoff_template` and then
		// asserts a document carries it uses `judge` and `verifier`; `auditor` is asserted here and
		// nowhere else except by id, so the two stay on DISJOINT builtins.
		t.Run("round-trips an edit to a builtin's kickoff_template", func(t *testing.T) {
			kickoff := "sb-v2-config-test kickoff {task_key}"
			patched := API(t, "PATCH", "/api/v2/agents/auditor", J{"kickoff_template": kickoff})
			Eq(t, patched.Get("kickoff_template"), kickoff, "the write did not echo the value")
			read := Get(t, "/api/v2/agents/auditor")
			Eq(t, read.Get("kickoff_template"), kickoff, "the value did not survive the read")
			Eq(t, read.Get("builtin"), "auditor", "the builtin tag is re-asserted from code")

			// The override is stored, not the whole resolved list — every other builtin must still be
			// tracking its code definition. Narrowed to the BUILTINS (another file creates a user agent
			// on this host), and `people_summary` aside (the people tests pin it to a stand-in launcher).
			builtinIDs := map[string]bool{}
			for _, a := range Get(t, "/api/v2/agents").Get("items").Arr() {
				if a.Get("builtin").Str() != "" {
					builtinIDs[a.Get("id").Str()] = true
				}
			}
			stored := []string{}
			for _, a := range Get(t, "/api/v2/settings").Get("agents").Arr() {
				if id := a.Get("id").Str(); builtinIDs[id] && id != "people_summary" {
					stored = append(stored, id)
				}
			}
			Eq(t, stored, A{"auditor"}, "patching one agent must not persist an override for every other one")
		})

		t.Run("creates and deletes a user agent, and refuses to delete a builtin", func(t *testing.T) {
			const id = "sb-v2-test-agent"
			created := API(t, "POST", "/api/v2/agents", J{"id": id, "name": "Test agent"})
			Eq(t, created.Get("id"), id)
			Eq(t, created.Get("mode"), "oneshot", "unset fields take the normaliser's defaults")
			Eq(t, created.Get("enabled"), false)

			configAssertError(t, Do(t, "POST", "/api/v2/agents", J{"id": id, "name": "Again"}), "conflict")
			configAssertError(t, Do(t, "POST", "/api/v2/agents", J{"id": "judge", "name": "Hijack"}), "conflict")
			configAssertError(t, Do(t, "DELETE", "/api/v2/agents/judge", nil), "conflict")

			Eq(t, API(t, "DELETE", fmt.Sprintf("/api/v2/agents/%s", id), nil), J{"deleted": true})
			configAssertError(t, Do(t, "GET", fmt.Sprintf("/api/v2/agents/%s", id), nil), "not_found")
		})
	})

	// ── flows ─────────────────────────────────────────────────────────────

	t.Run("/api/v2/flows", func(t *testing.T) {
		const id = "sb-v2-test-flow"

		t.Run("returns the resolved flows and the trigger catalog", func(t *testing.T) {
			r := Do(t, "GET", "/api/v2/flows", nil)
			Status(t, r, 200)
			True(t, r.JSON.Get("items").Some(func(f V) bool { return f.Get("builtin").Str() != "" }), "the builtin flows should be there")
			True(t, r.JSON.Get("events").Len() > 0, "the trigger catalog should be there")
			merged := r.JSON.Get("events").Find(func(e V) bool { return e.Get("event").Str() == "pr.merged" })
			True(t, merged.Get("fields").Some(func(f V) bool { return f.Get("key").Str() == "task_id" }), "an event declares the fields it carries")
		})

		// Every builtin flow is wired in STRINGS — an agent id, an action id, an `event.<field>`
		// source — none of which the compiler checks. A typo makes a step resolve to nothing and the
		// flow silently stops doing its work. This walks the whole builtin set against the two
		// catalogs the same route serves, so a new flow is covered the day it is added.
		t.Run("every builtin flow's steps and mappings resolve", func(t *testing.T) {
			r := Get(t, "/api/v2/flows")
			agents := Get(t, "/api/v2/agents").Get("items")
			for _, flow := range r.Get("items").Filter(func(f V) bool { return f.Get("builtin").Str() != "" }) {
				fid, event := flow.Get("id").Str(), flow.Get("event").Str()
				trigger := r.Get("events").Find(func(e V) bool { return e.Get("event").Str() == event })
				True(t, !trigger.Null(), "%s: unknown trigger %s", fid, event)
				fields := map[string]bool{}
				for _, f := range trigger.Get("fields").Arr() {
					fields[f.Get("key").Str()] = true
				}
				seen := map[string]bool{}
				for i, step := range flow.Get("steps").Arr() {
					stepID := step.Get("id").Str()
					if step.Get("id").Null() {
						stepID = fmt.Sprintf("step%d", i)
					}
					where := fmt.Sprintf("%s step %s", fid, stepID)
					switch step.Get("ref", "kind").Str() {
					case "agent":
						agentID := step.Get("ref", "agentId")
						True(t, agents.ByID(agentID).Raw() != nil, "%s: no agent %q", where, agentID.Str())
					case "action":
						actionID := step.Get("ref", "actionId")
						True(t, r.Get("actions").ByID(actionID).Raw() != nil, "%s: no action %q", where, actionID.Str())
					}
					mapping := step.Get("mapping")
					for _, key := range mapping.Keys() {
						src := mapping.Get(key).Str()
						if strings.HasPrefix(src, "literal:") || strings.HasPrefix(src, "template:") {
							continue
						}
						scope, field, _ := strings.Cut(src, ".")
						if scope == "event" {
							True(t, fields[field], "%s: %s reads event.%s, which %s does not carry", where, key, field, event)
						} else {
							// A step may only read an EARLIER step's output — a forward reference resolves
							// to "" at runtime and says nothing.
							True(t, seen[scope], "%s: %s reads %s, but no earlier step is %q", where, key, src, scope)
						}
					}
					seen[stepID] = true
				}
			}
		})

		t.Run("creates, edits and deletes a user flow", func(t *testing.T) {
			steps := A{J{"ref": J{"kind": "action", "actionId": "wake_task"}, "mapping": J{"task_id": "event.task_id"}}}
			created := API(t, "POST", "/api/v2/flows", J{"id": id, "name": "Test flow", "event": "pr.merged", "steps": steps})
			Eq(t, created.Get("id"), id)
			Eq(t, created.Get("steps").Len(), 1)

			patched := API(t, "PATCH", fmt.Sprintf("/api/v2/flows/%s", id), J{"enabled": true})
			Eq(t, patched.Get("enabled"), true)
			Eq(t, patched.Get("steps"), created.Get("steps"), "a partial patch must not drop the chain")
			Eq(t, Get(t, fmt.Sprintf("/api/v2/flows/%s", id)).Get("enabled"), true)

			Eq(t, API(t, "DELETE", fmt.Sprintf("/api/v2/flows/%s", id), nil), J{"deleted": true})
			configAssertError(t, Do(t, "GET", fmt.Sprintf("/api/v2/flows/%s", id), nil), "not_found")
		})

		t.Run("refuses a flow with no steps", func(t *testing.T) {
			// The normalizer drops one, so accepting it would 200 a create that never happened.
			configAssertError(t, Do(t, "POST", "/api/v2/flows", J{"id": "sb-v2-empty", "name": "Empty", "event": "pr.merged", "steps": A{}}), "invalid_request")
		})

		t.Run("runs a flow on demand, and answers `ran: false` for a disabled one", func(t *testing.T) {
			// The manual door a POLLED trigger needs: a schedule.fired / slack.message flow has nothing
			// to wait for in a test. The step is an `event` emit — it runs, produces no output, and
			// spawns nothing; a `start_task` step here would mint a card and a real `claude`.
			const runID = "sb-v2-run-flow"
			steps := A{J{"ref": J{"kind": "event", "event": "pr.merged"}, "id": "emit", "mapping": J{"task_id": "literal:0"}}}
			API(t, "POST", "/api/v2/flows", J{"id": runID, "name": "Run me", "enabled": false, "event": "schedule.fired", "steps": steps})
			defer API(t, "DELETE", fmt.Sprintf("/api/v2/flows/%s", runID), nil)
			Eq(t, API(t, "POST", fmt.Sprintf("/api/v2/flows/%s/run", runID), nil), J{"ran": false, "steps": J{}},
				"a disabled flow is never run by hand either")
			API(t, "PATCH", fmt.Sprintf("/api/v2/flows/%s", runID), J{"enabled": true})
			ran := API(t, "POST", fmt.Sprintf("/api/v2/flows/%s/run", runID), nil)
			Eq(t, ran.Get("ran"), true)
			Eq(t, ran.Get("steps", "emit"), J{}, "the chain reports each step that completed")
			configAssertError(t, Do(t, "POST", "/api/v2/flows/sb-v2-no-such-flow/run", nil), "not_found")
		})

		t.Run("refuses to delete a builtin flow that has no override", func(t *testing.T) {
			builtin := Get(t, "/api/v2/flows").Get("items").Find(func(f V) bool { return f.Get("builtin").Str() != "" })
			configAssertError(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/flows/%s", builtin.Get("id").Str()), nil), "conflict")
		})
	})

	// ── cron jobs ─────────────────────────────────────────────────────────

	t.Run("/api/v2/cron-jobs", func(t *testing.T) {
		var jobID int64

		t.Run("lists the builtins with their run history", func(t *testing.T) {
			r := Do(t, "GET", "/api/v2/cron-jobs", nil)
			Status(t, r, 200)
			builtin := r.JSON.Get("items").Find(func(j V) bool { return j.Get("kind").Str() == "builtin" })
			True(t, !builtin.Null(), "the builtin jobs are seeded on first read")
			Eq(t, builtin.Get("runs").Type(), "array")
			True(t, builtin.Get("created_at").Num() > configMsFloor, "created_at must be epoch ms, not the row's seconds")
			Eq(t, builtin.Get("enabled").Type(), "boolean", "SQLite's 0/1 is normalised to a boolean")
			configNoPresentationKeys(t, builtin, "a cron job")
		})

		t.Run("creates a custom job and round-trips an edit", func(t *testing.T) {
			// 1 Jan, midnight: this never fires during a test run. The manual run below is what actually
			// exercises execution.
			created := API(t, "POST", "/api/v2/cron-jobs", J{"name": "sb-v2 test job", "schedule": "0 0 1 1 *", "command": "true"})
			jobID = created.Get("id").Int()
			Eq(t, created.Get("kind"), "command")
			Eq(t, created.Get("command"), "true")

			patched := API(t, "PATCH", fmt.Sprintf("/api/v2/cron-jobs/%d", jobID), J{"enabled": false})
			Eq(t, patched.Get("enabled"), false)
			Eq(t, patched.Get("command"), "true", "a partial patch must not drop untouched fields")
			Eq(t, Get(t, fmt.Sprintf("/api/v2/cron-jobs/%d", jobID)).Get("enabled"), false)
		})

		t.Run("rejects an unparseable schedule", func(t *testing.T) {
			configAssertError(t, Do(t, "POST", "/api/v2/cron-jobs", J{"name": "bad", "schedule": "not a cron", "command": "true"}), "invalid_request")
			configAssertError(t, Do(t, "PATCH", fmt.Sprintf("/api/v2/cron-jobs/%d", jobID), J{"schedule": "nope"}), "invalid_request")
		})

		t.Run("runs a job now and records the run", func(t *testing.T) {
			Eq(t, API(t, "POST", fmt.Sprintf("/api/v2/cron-jobs/%d/run", jobID), nil), J{"started": true})
			var done V
			Until(t, "the manual cron run to finish", 20*time.Second, func() bool {
				done = Get(t, fmt.Sprintf("/api/v2/cron-jobs/%d", jobID))
				s := done.Get("last_status").Str()
				return s != "" && s != "running"
			})
			Eq(t, done.Get("last_status"), "success", "`true` exits 0")
			Eq(t, done.Get("last_exit_code"), 0)
			True(t, done.Get("last_started_at").Num() > configMsFloor, "last_started_at must be epoch ms")
			True(t, done.Get("runs").Len() > 0, "the run should be in the history")
			True(t, done.Get("runs", 0, "started_at").Num() > configMsFloor, "a run's started_at must be epoch ms")
		})

		t.Run("refuses to delete a builtin, and deletes a custom job", func(t *testing.T) {
			builtin := Get(t, "/api/v2/cron-jobs").Get("items").Find(func(j V) bool { return j.Get("kind").Str() == "builtin" })
			configAssertError(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/cron-jobs/%d", builtin.Get("id").Int()), nil), "conflict")

			Eq(t, API(t, "DELETE", fmt.Sprintf("/api/v2/cron-jobs/%d", jobID), nil), J{"deleted": true})
			configAssertError(t, Do(t, "GET", fmt.Sprintf("/api/v2/cron-jobs/%d", jobID), nil), "not_found")
			configAssertError(t, Do(t, "GET", "/api/v2/cron-jobs/not-a-number", nil), "invalid_request")
		})
	})

	// ── scheduled messages ────────────────────────────────────────────────

	t.Run("/api/v2/scheduled", func(t *testing.T) {
		t.Run("stages a message, reads it back and cancels it", func(t *testing.T) {
			task := SeedTask(t, "sb-v2 config scheduled fixture")
			// Far enough out that the scheduled-sweep cron cannot deliver it mid-run.
			fireAt := time.Now().UnixMilli() + 365*24*60*60*1000

			created := API(t, "POST", "/api/v2/scheduled", J{"task_id": task.Get("id"), "message": "sb-v2 test message", "fire_at": fireAt})
			Eq(t, created.Get("task_id"), task.Get("id"))
			Eq(t, created.Get("status"), "pending")
			Eq(t, created.Get("task_title"), task.Get("title"))
			// Seconds on disk, milliseconds on the wire — within a second of what was asked for, since
			// `fire_at` is floored to whole seconds on the way in.
			True(t, math.Abs(created.Get("fire_at").Num()-float64(fireAt)) < 1000, "fire_at came back as %v", created.Get("fire_at"))
			True(t, created.Get("created_at").Num() > configMsFloor, "created_at must be epoch ms")

			listed := Get(t, "/api/v2/scheduled").Get("items").ByID(created.Get("id"))
			True(t, !listed.Null(), "the staged message should be in the list")
			Eq(t, listed.Get("message"), "sb-v2 test message")

			Eq(t, API(t, "DELETE", fmt.Sprintf("/api/v2/scheduled/%d", created.Get("id").Int()), nil), J{"deleted": true})
			// Cancelling twice is a 404: there is no pending message left to cancel.
			configAssertError(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/scheduled/%d", created.Get("id").Int()), nil), "not_found")
		})

		t.Run("404s on an unknown task", func(t *testing.T) {
			configAssertError(t, Do(t, "POST", "/api/v2/scheduled", J{"task_id": 999_999, "message": "nope", "fire_at": time.Now().UnixMilli() + 60_000}), "not_found")
		})
	})

	// ── custom tabs ───────────────────────────────────────────────────────

	t.Run("/api/v2/custom-tabs", func(t *testing.T) {
		t.Run("creates, edits and deletes one, minting the id", func(t *testing.T) {
			created := API(t, "POST", "/api/v2/custom-tabs", J{"label": "Test tab", "url": "https://example.invalid"})
			id := created.Get("id").Str()
			True(t, id != "", "an id should be minted when the caller sends none")
			Eq(t, created.Get("label"), "Test tab")

			patched := API(t, "PATCH", fmt.Sprintf("/api/v2/custom-tabs/%s", id), J{"label": "Renamed"})
			Eq(t, patched.Get("label"), "Renamed")
			Eq(t, patched.Get("url"), "https://example.invalid", "a partial patch must not drop the url")

			Eq(t, Get(t, "/api/v2/custom-tabs").Get("items").ByID(id).Get("label"), "Renamed", "the edit did not survive the read")
			// The same rows the settings model carries — one resource, not two copies.
			Eq(t, Get(t, "/api/v2/settings").Get("custom_tabs").ByID(id), patched)

			Eq(t, API(t, "DELETE", fmt.Sprintf("/api/v2/custom-tabs/%s", id), nil), J{"deleted": true})
			configAssertError(t, Do(t, "GET", fmt.Sprintf("/api/v2/custom-tabs/%s", id), nil), "not_found")
		})

		t.Run("refuses a duplicate id", func(t *testing.T) {
			const id = "sb-v2-dupe-tab"
			API(t, "POST", "/api/v2/custom-tabs", J{"id": id, "label": "One", "url": "https://example.invalid"})
			configAssertError(t, Do(t, "POST", "/api/v2/custom-tabs", J{"id": id, "label": "Two", "url": "https://example.invalid"}), "conflict")
			API(t, "DELETE", fmt.Sprintf("/api/v2/custom-tabs/%s", id), nil)
		})
	})

	// ── the three surfaces with no page of their own ──────────────────────

	t.Run("GET /api/v2/extras", func(t *testing.T) {
		t.Run("returns the curated catalog", func(t *testing.T) {
			r := Do(t, "GET", "/api/v2/extras", nil)
			Status(t, r, 200)
			True(t, r.JSON.Get("skills").Len() > 0 && r.JSON.Get("plugins").Len() > 0)
			True(t, !r.JSON.Get("skills").Some(func(e V) bool { return e.Get("repo").Type() != "string" || e.Get("repo").Len() == 0 }))
		})
	})

	t.Run("POST /api/v2/extras/installs", func(t *testing.T) {
		t.Run("rejects a source that is neither owner/repo nor a git URL", func(t *testing.T) {
			// Validation only: a real install is a `git clone` over the network.
			configAssertError(t, Do(t, "POST", "/api/v2/extras/installs", J{"group": "skills", "url": "not a repo"}), "invalid_request")
			configAssertError(t, Do(t, "POST", "/api/v2/extras/installs", J{"group": "wat", "url": "owner/repo"}), "invalid_request")
		})
	})

	t.Run("GET /api/v2/morning-warm/routines", func(t *testing.T) {
		t.Run("answers with the connected routines — none, by default", func(t *testing.T) {
			// `trigger_ids` is empty out of the box, so this makes no call to claude.ai.
			r := Do(t, "GET", "/api/v2/morning-warm/routines", nil)
			Status(t, r, 200)
			Eq(t, r.JSON, J{"items": A{}, "trigger_ids": A{}})
		})

		t.Run("validates the write bodies without reaching the platform", func(t *testing.T) {
			configAssertError(t, Do(t, "POST", "/api/v2/morning-warm/routines", J{"action": "add", "time": "25:00"}), "invalid_request")
			configAssertError(t, Do(t, "POST", "/api/v2/morning-warm/routines", J{}), "invalid_request")
			configAssertError(t, Do(t, "PATCH", "/api/v2/morning-warm/routines/whatever", J{"time": "nope"}), "invalid_request")
		})

		t.Run("404s on a routine StackBoard has not connected", func(t *testing.T) {
			configAssertError(t, Do(t, "GET", "/api/v2/morning-warm/routines/sb-v2-unknown", nil), "not_found")
		})
	})

	t.Run("GET /api/v2/lan-https", func(t *testing.T) {
		t.Run("returns the URLs and no pre-rendered QR", func(t *testing.T) {
			r := Do(t, "GET", "/api/v2/lan-https", nil)
			Status(t, r, 200)
			Eq(t, r.JSON.Get("port").Type(), "number")
			Eq(t, r.JSON.Get("root_ca_ready").Type(), "boolean")
			// A QR is a rendering of a string the payload already carries, so it is the client's to draw.
			qr := slices.DeleteFunc(r.JSON.Keys(), func(k string) bool { return !strings.Contains(strings.ToLower(k), "qr") })
			Eq(t, qr, A{}, "a pre-rendered QR is presentation")
			if !r.JSON.Get("ip").Null() {
				True(t, strings.HasPrefix(r.JSON.Get("app_url").Str(), "https://"), "the app URL is the TLS one")
				True(t, strings.HasPrefix(r.JSON.Get("cert_url").Str(), "http://"), "the cert download dodges the TLS warning")
			}
		})
	})

	// ── installed tools and the host ──────────────────────────────────────

	t.Run("GET /api/v2/installed-tools", func(t *testing.T) {
		t.Run("returns the three groups, each item tagged with its source", func(t *testing.T) {
			r := Do(t, "GET", "/api/v2/installed-tools", nil)
			Status(t, r, 200)
			for _, group := range []string{"mcp", "plugins", "skills"} {
				Eq(t, r.JSON.Get(group).Type(), "array", "%s should be an array", group)
				for _, item := range r.JSON.Get(group).Arr() {
					Eq(t, item.Get("name").Type(), "string")
					Eq(t, item.Get("source").Type(), "string")
				}
			}
			// The legacy route shipped an `errors` array that is never written to.
			True(t, !r.JSON.Has("errors"), "a dead field should not cross into v2")
		})
	})

	t.Run("POST /api/v2/host/restart", func(t *testing.T) {
		t.Run("resolves the trigger without firing it", func(t *testing.T) {
			// dry_run only. The real path would restart the host running this suite.
			r := Do(t, "POST", "/api/v2/host/restart", J{"dry_run": true})
			Status(t, r, 200)
			Eq(t, r.JSON.Get("restarting"), false)
			True(t, slices.Contains([]string{"signal", "channel"}, r.JSON.Get("trigger").Str()))
			Eq(t, r.JSON.Get("supervised").Type(), "boolean")
			Eq(t, r.JSON.Get("supervised"), true, "the harness host runs under a supervisor")
		})
	})
}

// configPresetLeaves is the PATCH that puts an applied setup preset back: exactly the LEAVES a preset
// writes, from a settings snapshot — not the whole groups, which would land on top of another
// file's own `*_on_timeout` flip.
func configPresetLeaves(snapshot V) J {
	jira, slack := snapshot.Get("jira"), snapshot.Get("slack")
	return J{
		"providers":        snapshot.Get("providers"),
		"launchers":        snapshot.Get("launchers"),
		"mcp":              snapshot.Get("mcp"),
		"parent_dir":       snapshot.Get("parent_dir"),
		"default_launcher": snapshot.Get("default_launcher"),
		"priority":         J{"auto_resolve": snapshot.Get("priority", "auto_resolve")},
		"setup":            snapshot.Get("setup"),
		"jira": J{
			"enabled": jira.Get("enabled"), "host": jira.Get("host"), "project_key": jira.Get("project_key"),
			"board_id": jira.Get("board_id"), "status_map": jira.Get("status_map"),
		},
		"github": J{"labels": snapshot.Get("github", "labels")},
		"slack": J{
			"oauth_broker_url": slack.Get("oauth_broker_url"), "default_channel": slack.Get("default_channel"),
			"channel_overrides": slack.Get("channel_overrides"),
		},
		"launcher_roles": snapshot.Get("launcher_roles"),
	}
}

// configToAny widens []V to []any for an A literal.
func configToAny(vs []V) []any {
	out := make([]any, len(vs))
	for i, v := range vs {
		out[i] = v
	}
	return out
}
