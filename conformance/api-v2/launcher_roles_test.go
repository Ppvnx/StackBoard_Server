//go:build conformance

package apiv2

// Launcher ROLES: an agent declares what kind of call it makes, and one setting decides what that
// kind runs on.

import (
	"slices"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func launcherRolesAgents(t *testing.T) V { t.Helper(); return Get(t, "/api/v2/agents").Get("items") }

func TestLauncherRoles(t *testing.T) {
	t.Run("launcher roles", func(t *testing.T) {
		t.Run("ships the four defaults", func(t *testing.T) {
			cfg := Get(t, "/api/v2/settings")
			Eq(t, cfg.Get("launcher_roles").Keys(), A{"interactive_hard", "interactive_medium", "oneshot_easy", "oneshot_medium"})
		})

		t.Run("resolves an agent's launcher from its role, not from source", func(t *testing.T) {
			rows := launcherRolesAgents(t)
			cfg := Get(t, "/api/v2/settings")
			// The planning agents all declare the same role, so they all move together.
			for _, id := range []string{"discovery", "reviewer", "designer", "planner"} {
				Eq(t, rows.ByID(id).Get("launcher_role"), "interactive_hard", id)
				Eq(t, rows.ByID(id).Get("launcher_name"), cfg.Get("launcher_roles", "interactive_hard"), id)
			}
			Eq(t, rows.ByID("groomer").Get("launcher_name"), cfg.Get("launcher_roles", "oneshot_medium"))
			Eq(t, rows.ByID("slack_title").Get("launcher_name"), cfg.Get("launcher_roles", "oneshot_easy"))
		})

		t.Run("moves every agent of a role when the role moves — the whole point", func(t *testing.T) {
			before := launcherRolesAgents(t)
			pinned := before.ByID("planner").Get("launcher_name")
			API(t, "PATCH", "/api/v2/settings", J{"launcher_roles": J{"interactive_hard": "anthropic-sonnet"}})
			after := launcherRolesAgents(t)
			for _, id := range []string{"discovery", "reviewer", "designer", "planner"} {
				Eq(t, after.ByID(id).Get("launcher_name"), "anthropic-sonnet", id)
			}
			// …and nothing else moved.
			Eq(t, after.ByID("groomer").Get("launcher_name"), before.ByID("groomer").Get("launcher_name"))
			API(t, "PATCH", "/api/v2/settings", J{"launcher_roles": J{"interactive_hard": pinned}})
		})

		t.Run("lets an explicit pin beat the role", func(t *testing.T) {
			// A stored override fully replaces the builtin, so it carries the whole agent — which is
			// exactly the shape that must still beat the role.
			API(t, "PATCH", "/api/v2/settings", J{"agents": A{J{
				"id": "groomer", "name": "Groomer", "enabled": true, "mode": "oneshot",
				"launcher_name": "anthropic-sonnet", "launcher_role": "oneshot_medium", "system_prompt": "x",
			}}})
			Eq(t, launcherRolesAgents(t).ByID("groomer").Get("launcher_name"), "anthropic-sonnet")
			API(t, "PATCH", "/api/v2/settings", J{"agents": A{}})
		})

		t.Run("heals a builtin's role that a client round-tripped as null", func(t *testing.T) {
			// The wire carries `launcher_role` total and nullable, so an Agents tab saved before roles
			// existed wrote null on every builtin — and null read as "no role" sent slack_link to the
			// first API launcher in the list.
			API(t, "PATCH", "/api/v2/settings", J{"agents": A{J{
				"id": "slack_link", "name": "Slack: AI link task", "enabled": true, "mode": "oneshot",
				"launcher_name": "", "launcher_role": nil, "system_prompt": "x",
			}}})
			cfg := Get(t, "/api/v2/settings")
			row := launcherRolesAgents(t).ByID("slack_link")
			Eq(t, row.Get("launcher_role"), "oneshot_easy", "the builtin's role is the code's")
			Eq(t, row.Get("launcher_name"), cfg.Get("launcher_roles", "oneshot_easy"))
			API(t, "PATCH", "/api/v2/settings", J{"agents": A{}})
		})

		t.Run("keeps no duplicate of the api-sonnet contract launcher", func(t *testing.T) {
			var names []string
			for _, l := range Get(t, "/api/v2/launchers").Get("items").Arr() {
				names = append(names, l.Get("name").Str())
			}
			True(t, slices.Contains(names, "api-sonnet"), "the contract name survives")
			True(t, !slices.Contains(names, "bifrost-sonnet-api"), "its identical twin does not")
		})

		t.Run("points the interactive roles at CLI launchers and the one-shot roles at API ones", func(t *testing.T) {
			cfg := Get(t, "/api/v2/settings")
			items := Get(t, "/api/v2/launchers").Get("items")
			find := func(n V) V { return items.Find(func(l V) bool { return l.Get("name").Is(n) }) }
			var execType func(l V) string
			execType = func(l V) string {
				if l.Get("waterfall").Len() > 0 {
					return execType(find(l.Get("waterfall", 0)))
				}
				return cfg.Get("providers").Find(func(p V) bool { return p.Get("id").Is(l.Get("provider")) }).Get("type").Str()
			}
			// A one-shot on a CLI launcher cold-boots `claude -p` and hangs past any one-shot budget —
			// the whole reason the two halves are separate roles.
			for _, k := range []string{"oneshot_easy", "oneshot_medium"} {
				typ := execType(find(cfg.Get("launcher_roles", k)))
				True(t, typ == "anthropic-api" || typ == "openai-api", k+" is "+typ+", must be API-typed")
			}
			for _, k := range []string{"interactive_medium", "interactive_hard"} {
				typ := execType(find(cfg.Get("launcher_roles", k)))
				True(t, typ == "claude-code" || typ == "codex", k+" is "+typ+", must be CLI-typed")
			}
		})
	})
}
