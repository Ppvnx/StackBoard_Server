//go:build conformance

package apiv2

// The v2 extensions group — the plugin system end to end, on the harness host.
//
// A FIXTURE extension is written into a temp git repo and installed through the real route
// (`POST /api/v2/extensions/installs` with a local path, which `git clone` takes exactly like a
// GitHub URL), so every seam it registers is proven over the wire: its declarative page, its own
// route, its MCP tool, its cron job, its probe, its settings form. Then the switch: off withdraws all
// of them, on brings them back, uninstall deletes the clone. The fixture is a Go extension built
// against this checkout's SDK (extension/), so its source below is extension DATA the host builds and
// runs, not test code.
//
// The bundled extensions are proven the other way round — their seams are compiled in, so what is
// asserted is that switching one OFF withdraws the jobs, probes, tools and routes its manifest says
// it owns, and that switching it back ON restores them.
//
// The host's installed root is `STACKBOARD_EXTENSIONS` (conformance/host.go points it inside the
// run dir), so nothing here touches the real ~/.stackboard/extensions. Switching a bundled
// extension off withdraws its routes, rows, agents and flows host-wide, so every switch flipped here
// is flipped back.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

const extensionsFixtureID = "fixture-ext"

var extensionsManifest = J{
	"id":           extensionsFixtureID,
	"name":         "Fixture",
	"version":      "0.1.0",
	"description":  "The extension the suite installs.",
	"category":     "test",
	"runtime":      "go",
	"cors_origins": A{"https://captions.example.invalid"},
	"pages":        A{J{"id": "home", "label": "Fixture", "icon": "puzzle", "placement": "toolbox"}},
	"settings": A{
		J{"path": "greeting", "label": "Greeting", "type": "text", "help": "What the page says."},
		J{"path": "loud", "label": "Loud", "type": "bool"},
	},
}

// extensionsMain is the fixture extension's main package.
const extensionsMain = `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/extension"
)

func main() {
	extension.Run(func(h *extension.Host) error {
		in := func(r extension.Request) map[string]any {
			var b map[string]any
			_ = json.Unmarshal(r.Body, &b)
			return b
		}
		h.Page("home", func(_ context.Context, query map[string]any) (any, error) {
			greeting, ok := h.Config()["greeting"].(string)
			if !ok {
				greeting = "hello"
			}
			if who, _ := query["who"].(string); who != "" {
				greeting += " " + who
			}
			return []any{
				map[string]any{"type": "markdown", "body": "# " + greeting},
				map[string]any{"type": "actions", "actions": []any{
					map[string]any{"label": "Ping", "method": "POST", "path": "ping", "body": map[string]any{"from": "page"}},
					map[string]any{"label": "Detail", "navigate": "ext:fixture-ext/home?who=you"},
				}},
				map[string]any{"type": "table", "columns": []string{"k", "v"}, "rows": [][]string{{"a", "1"}}},
			}, nil
		})
		// ── contribution points ──
		h.Slot("task", func(_ context.Context, c extension.SlotContext) (any, error) {
			id := "null"
			if c.TaskID != nil {
				id = fmt.Sprint(*c.TaskID)
			}
			return []any{map[string]any{"type": "markdown", "body": "slot for task " + id}}, nil
		})
		h.Cards(func(_ context.Context, ids []int64) (map[int64]extension.Card, error) {
			out := map[int64]extension.Card{}
			for _, id := range ids {
				if id%2 == 1 {
					out[id] = extension.Card{Badge: "odd", Tooltip: fmt.Sprintf("task %d", id)}
				}
			}
			return out, nil
		})
		h.Route("POST", "badge", func(_ context.Context, r extension.Request) (any, error) {
			n, _ := in(r)["count"].(float64)
			h.Badge("home", int(n))
			return map[string]any{}, nil
		})
		// ── a review buffer of its own ──
		var mu sync.Mutex
		var sends []extension.OutboundRow
		decide := func(status string) func(context.Context, int64) error {
			return func(_ context.Context, id int64) error {
				mu.Lock()
				defer mu.Unlock()
				for i := range sends {
					if sends[i].ID == id {
						sends[i].Status = status
					}
				}
				return nil
			}
		}
		h.Outbound(extension.OutboundBuffer{
			List: func(context.Context) ([]extension.OutboundRow, error) {
				mu.Lock()
				defer mu.Unlock()
				out := slices.Clone(sends)
				slices.Reverse(out) // newest first
				return out, nil
			},
			Approve: decide("sent"),
			Cancel:  decide("cancelled"),
		})
		h.Route("POST", "queue", func(_ context.Context, r extension.Request) (any, error) {
			b := in(r)
			row := extension.OutboundRow{Action: "send", Target: "nowhere", Status: "pending", CreatedAt: time.Now().Unix()}
			row.Body, _ = b["text"].(string)
			if n, ok := b["task_id"].(float64); ok {
				task := int64(n)
				row.TaskID = &task
			}
			mu.Lock()
			defer mu.Unlock()
			row.ID = int64(len(sends) + 1)
			sends = append(sends, row)
			return map[string]any{"id": row.ID}, nil
		})
		// ── action items + the accept hook ──
		h.OnAcceptReply(func(context.Context, map[string]any) (*int64, error) { return nil, nil })
		h.Route("POST", "propose", func(ctx context.Context, r extension.Request) (any, error) {
			b := in(r)
			ref, _ := b["ref"].(string)
			link := "https://example.invalid/t"
			rows, err := h.ProposeActionItems(ctx, ref, &link, b["items"])
			if err != nil {
				return nil, err
			}
			ids := []any{}
			for _, row := range rows {
				ids = append(ids, row["id"])
			}
			return map[string]any{"rows": ids}, nil
		})
		// ── a standing fault: one unread row however often it is reported, filed as an item, cleared when over ──
		h.Route("POST", "fault", func(_ context.Context, r extension.Request) (any, error) {
			b := in(r)
			if b["clear"] == true {
				h.ClearNotify("extension_setup", "Fixture fault")
			} else {
				h.Notify(extension.Notification{Type: "extension_setup", Once: "Fixture fault", Title: fmt.Sprint("Fixture fault, pass ", b["n"]),
					Fix: map[string]any{"title": "Fix the fixture", "detail": "d", "link": "/api/v2/extensions/fixture-ext/routes/ping"}})
			}
			return map[string]any{}, nil
		})
		// ── lifecycle hooks: refuse a bad Save, leave a mark on the way off (a file: it outlives the process) ──
		h.OnConfig(func(next, _ map[string]any) error {
			if next["greeting"] == "refuse me" {
				return extension.HTTPError("invalid_request", "not that greeting")
			}
			return nil
		})
		undone := filepath.Join(filepath.Dir(h.DBPath()), "fixture-ext-undone")
		h.OnDisable(func(context.Context) {
			if f, err := os.OpenFile(undone, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				_, _ = f.WriteString("x")
				_ = f.Close()
			}
		})
		h.Route("GET", "undone", func(context.Context, extension.Request) (any, error) {
			b, _ := os.ReadFile(undone)
			return map[string]any{"count": len(b)}, nil
		})
		// ── a one-shot through the configured launcher roles (no model on the harness host, so it answers an error) ──
		h.Route("POST", "ask", func(ctx context.Context, _ extension.Request) (any, error) {
			text, err := h.Oneshot(ctx, extension.OneShot{Name: "ask", System: "s", User: "u", TimeoutMs: 2000})
			if err != nil {
				return map[string]any{"error": err.Error()}, nil
			}
			return map[string]any{"text": text}, nil
		})
		// ── a setup preset — registered on demand, so the preset exists only for
		// the moments the preset test asks (other files assert the stock list) ──
		h.Route("POST", "preset", func(_ context.Context, r extension.Request) (any, error) {
			b := in(r)
			preset := b["preset"]
			if preset == nil {
				exts := b["extensions"]
				if exts == nil {
					exts = []any{}
				}
				preset = map[string]any{"id": "fixture-team", "label": "Fixture team", "description": "from the extension",
					"hints":    map[string]any{"api_key_label": "k", "api_key_url": nil, "api_key_help": "", "slack_help": ""},
					"settings": map[string]any{}, "extensions": exts}
			}
			h.Preset(preset)
			return map[string]any{}, nil
		})
		h.Route("POST", "ping", func(_ context.Context, r extension.Request) (any, error) {
			h.Changed()
			return map[string]any{"pong": in(r)["from"]}, nil
		})
		h.Route("GET", "missing", func(context.Context, extension.Request) (any, error) {
			return nil, extension.HTTPError("not_found", "nothing here")
		})
		h.Tool("fixture_echo", "Echo the input back.", map[string]extension.ToolInput{"text": {Type: "string", Description: "What to echo", Required: true}},
			func(ctx context.Context, input map[string]any) (string, error) {
				run := "none"
				if id := extension.ToolCallOf(ctx).RunID; id != nil {
					run = fmt.Sprint(*id)
				}
				return fmt.Sprint("echo:", input["text"], ":", run), nil
			})
		h.Job("tick", "Tick", "0 0 1 1 *", func(_ context.Context, log func(string)) error {
			log("ticked")
			return nil
		})
		h.Check("ok", "Fixture probe", func(context.Context) (any, error) {
			return map[string]any{"ok": true, "detail": "fine"}, nil
		})
		// ── an alert source: one good row, one with no id (dropped), one with junk fields (coerced) ──
		h.Alerts(func(context.Context) (any, error) {
			return []any{
				map[string]any{"id": "a1", "title": "Disk full", "severity": "critical", "summary": "/ at 99%",
					"labels": map[string]any{"host": "db-1"}, "started_at": 1700000000000, "url": "https://example.invalid/a1"},
				map[string]any{"title": "no id"},
				map[string]any{"id": 7, "title": 42, "labels": map[string]any{"ok": "y", "bad": 3}},
			}, nil
		})
		return nil
	})
}
`

// extensionsBroken is an extension whose register fails.
const extensionsBroken = `package main

import (
	"errors"

	"github.com/Ppvnx/StackBoard_Server/extension"
)

func main() {
	extension.Run(func(*extension.Host) error { return errors.New("boom at register") })
}
`

// extensionsTeamPreset is a team's preset with something in every group the merge treats
// differently — the shape a team's extension contributes, neutral names.
var extensionsTeamPreset = J{
	"id":          "fixture-gateway",
	"label":       "Fixture gateway team",
	"description": "a team's defaults, from an extension",
	"hints":       J{"api_key_label": "Gateway key", "api_key_url": nil, "api_key_help": "", "slack_help": ""},
	"checks":      A{extensionsFixtureID + ":ok"},
	"repos":       A{J{"name": "access", "url": "git@github.com:example/access.git", "color": "#ffc800"}},
	"settings": J{
		"parent_dir": "/tmp/sb-fixture-team",
		"jira": J{
			"enabled":     true,
			"host":        "https://jira.example.invalid/",
			"project_key": "FIX",
			"status_map":  J{"backlog": "To Do", "in_progress": "In Progress", "in_review": "Under Review", "done": "Done"},
		},
		"github":   J{"labels": A{"fixture-label"}},
		"priority": J{"auto_resolve": J{"review_pr": "accept"}},
		"slack": J{
			"oauth_broker_url":  "http://broker.example.invalid/v1",
			"default_channel":   "#fixture-reviews",
			"channel_overrides": J{"infra": "#fixture-ops"},
		},
		"providers": A{
			J{
				"id":              "claude-api",
				"label":           "Claude Code via the gateway",
				"type":            "claude-code",
				"reset_local_env": true,
				"env":             J{"ANTHROPIC_BASE_URL": "https://gateway.example.invalid/anthropic", "ANTHROPIC_API_KEY": ""},
				"models":          A{J{"name": "opus", "id": "opus"}},
			},
			J{
				"id":     "anthropic-api",
				"label":  "Gateway Anthropic API",
				"type":   "anthropic-api",
				"env":    J{"ANTHROPIC_BASE_URL": "https://gateway.example.invalid/anthropic", "ANTHROPIC_API_KEY": ""},
				"models": A{J{"name": "Sonnet", "id": "gw/sonnet"}},
			},
		},
		"launchers": A{
			J{"name": "gw-opus", "provider": "claude-api", "cmd": "claude --dangerously-skip-permissions", "model": "opus"},
			J{"name": "api-sonnet", "provider": "anthropic-api", "model": "gw/sonnet"},
			J{"name": "waterfall-opus", "waterfall": A{"anthropic-opus", "gw-opus"}},
		},
		"default_launcher": "waterfall-opus",
		"launcher_roles":   J{"oneshot_easy": "api-sonnet"},
		"mcp_servers": A{
			J{"id": "grafana", "label": "Grafana", "enabled": true, "transport": "http", "url": "http://127.0.0.1:13543/mcp"},
			J{"id": "fixture-vault", "label": "Vault", "enabled": true, "transport": "http", "url": "https://vault.example.invalid/api/mcp", "headers": J{}},
		},
	},
}

// extensionsFixtureRepo is a git repo holding an extension, in a temp dir: the manifest and, unless
// main is "", main.go with a go.mod that builds it against this checkout's SDK.
func extensionsFixtureRepo(t *testing.T, manifest J, main string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sb-ext-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.MarshalIndent(manifest, "", "  ")
	files := map[string]string{"stackboard-extension.json": string(b)}
	if main != "" {
		files["main.go"] = main
		files["go.mod"] = "module example.invalid/fixture\n\ngo 1.22\n\nrequire github.com/Ppvnx/StackBoard_Server/extension v0.0.0\n\n" +
			"replace github.com/Ppvnx/StackBoard_Server/extension => " + filepath.Join(RepoRoot(), "extension") + "\n"
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	Git(t, dir, "init", "-q")
	Git(t, dir, "add", ".")
	Git(t, dir, "commit", "-q", "-m", "fixture")
	return dir
}

// extensionsWith is a shallow copy of the object v with key set to val.
func extensionsWith(v V, key string, val any) J {
	out := J{}
	for _, k := range v.Keys() {
		out[k] = v.Get(k)
	}
	out[key] = val
	return out
}

func extensionsByID(t *testing.T, id string) V {
	t.Helper()
	return Get(t, "/api/v2/extensions").Get("items").ByID(id)
}

func extensionsCronKeys(t *testing.T) []string {
	t.Helper()
	var keys []string
	for _, j := range Get(t, "/api/v2/cron-jobs").Get("items").Arr() {
		keys = append(keys, j.Get("key").Str())
	}
	return keys
}

func extensionsToolNames(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, tool := range Get(t, "/api/v2/extensions/tools").Get("items").Arr() {
		names = append(names, tool.Get("name").Str())
	}
	return names
}

// extensionsStatus re-probes the named ids and answers the round's `items`.
func extensionsStatus(t *testing.T, ids ...string) V {
	t.Helper()
	return Get(t, fmt.Sprintf("/api/v2/status?refresh=%s", strings.Join(ids, ","))).Get("items")
}

func extensionsPatch(t *testing.T, id string, body J) V {
	t.Helper()
	return API(t, "PATCH", fmt.Sprintf("/api/v2/extensions/%s", id), body)
}

func extensionsPage(t *testing.T) V {
	t.Helper()
	return Get(t, fmt.Sprintf("/api/v2/extensions/%s/pages/home", extensionsFixtureID)).Get("blocks")
}

// extensionsRoute calls one of the fixture's own routes.
func extensionsRoute(t *testing.T, method, route string, body any) V {
	t.Helper()
	return API(t, method, fmt.Sprintf("/api/v2/extensions/%s/routes/%s", extensionsFixtureID, route), body)
}

func TestExtensions(t *testing.T) {
	t.Run("the bundled extensions", func(t *testing.T) {
		t.Run("list as bundled and enabled, each owning what its manifest says", func(t *testing.T) {
			items := Get(t, "/api/v2/extensions").Get("items")
			for _, id := range []string{"slack", "google", "jira", "google-meet"} {
				ext := items.ByID(id)
				True(t, !ext.Null(), "%s is listed", id)
				Eq(t, ext.Get("bundled"), true)
				Eq(t, ext.Get("error"), nil)
			}
			for _, id := range []string{"slack", "google", "jira", "google-meet"} {
				Eq(t, items.ByID(id).Get("enabled"), true, "enabled is the default")
			}
			// ...except a manifest that says `default_enabled: false`.
			for _, id := range []string{"agy", "codex", "pi", "langfuse", "grafana"} {
				Eq(t, items.ByID(id).Get("enabled"), false, "%s comes up off", id)
			}
			for _, id := range []string{"slack", "google", "jira"} {
				ext := items.ByID(id)
				True(t, ext.Get("owns", "jobs").Len() > 0, "%s owns at least one job", id)
				True(t, ext.Get("owns", "mcp_tools").Len() > 0, "%s owns at least one MCP tool", id)
			}
		})

		t.Run("the Google Meet half of the copilot is an extension; the transcript route takes any room code", func(t *testing.T) {
			ext := extensionsByID(t, "google-meet")
			Eq(t, ext.Get("bundled"), true)
			Eq(t, ext.Get("pages"), A{}, "the Meetings page is native; only the Google caption source is the extension")
			// A Zoom-shaped room code is accepted — the copilot is the ROOM's, whatever captions it.
			ack := API(t, "POST", "/api/v2/meet/transcript", J{"code": "zoom-83412345678", "lines": A{}, "left": true})
			Eq(t, ack.Get("ok"), true)
			Status(t, Do(t, "POST", "/api/v2/meet/transcript", J{"code": "../etc", "lines": A{}}), 400)
		})

		t.Run("every owned job is a seeded cron row", func(t *testing.T) {
			keys := extensionsCronKeys(t)
			for _, ext := range Get(t, "/api/v2/extensions").Get("items").Arr() {
				// An extension that is OFF has had its rows pruned, which is the switch working — only an
				// on one can be asked whether its jobs are seeded.
				if !ext.Get("bundled").Bool() || !ext.Get("enabled").Bool() {
					continue
				}
				for _, key := range ext.Get("owns", "jobs").Strs() {
					True(t, slices.Contains(keys, key), "%s owns %s, which exists", ext.Get("id").Str(), key)
				}
			}
		})

		t.Run("switching Slack off withdraws its jobs, its probe and its tool; on restores them", func(t *testing.T) {
			slackGuard := func() V {
				return Do(t, "POST", "/api/agent-hooks/PreToolUse?guard=1", J{
					"tool_name":  "Bash",
					"tool_input": J{"command": "curl https://slack.com/api/chat.postMessage -d text=x"},
				}).JSON
			}

			// Tests run one at a time on this host, so one switch-off holds for every read below.
			off := extensionsPatch(t, "slack", J{"enabled": false})
			defer extensionsPatch(t, "slack", J{"enabled": true})
			Eq(t, off.Get("enabled"), false)
			keysOff := extensionsCronKeys(t)
			for _, key := range off.Get("owns", "jobs").Strs() {
				True(t, !slices.Contains(keysOff, key), "%s is gone while off", key)
			}
			True(t, slices.Contains(Get(t, "/api/v2/extensions/tools").Get("disabled").Strs(), "slack_post"),
				"the MCP server is told to withdraw slack_post")
			True(t, extensionsStatus(t, "slack").ByID("slack").Null(), "a named refresh of the Slack probe runs nothing while off")
			True(t, slices.Contains(Get(t, "/api/v2/settings").Get("extensions", "disabled").Strs(), "slack"),
				"the opt-out list is the only record")
			// As if never written: its routes are not there, nor its agents, flows and triggers.
			Eq(t, Do(t, "GET", "/api/v2/slack/connection", nil).Status, 404, "a Slack route answers 404 while off")
			// Nor its guard (`owns.guards`): a direct Slack post from a shell runs.
			Eq(t, slackGuard(), J{"ok": true}, "a direct Slack post is not guarded while off")
			True(t, Get(t, "/api/v2/agents").Get("items").ByID("slack_reply").Null(), "Slack's agents are not listed")
			flowsOff := Get(t, "/api/v2/flows")
			True(t, flowsOff.Get("items").ByID("slack_actions").Null(), "Slack's flow is not listed")
			True(t, !flowsOff.Get("events").Some(func(e V) bool { return e.Get("event").Str() == "slack.message" }), "nor its triggers")

			on := extensionsPatch(t, "slack", J{"enabled": true})
			Eq(t, on.Get("enabled"), true)
			keysOn := extensionsCronKeys(t)
			for _, key := range on.Get("owns", "jobs").Strs() {
				True(t, slices.Contains(keysOn, key), "%s is back", key)
			}
			True(t, !slices.Contains(Get(t, "/api/v2/extensions/tools").Get("disabled").Strs(), "slack_post"))
			True(t, !extensionsStatus(t, "slack").ByID("slack").Null(), "the Slack probe runs again (and reports not configured)")
			Eq(t, Do(t, "GET", "/api/v2/slack/connection", nil).Status, 200, "its routes are back")
			Eq(t, slackGuard().Get("hookSpecificOutput", "permissionDecision"), "deny", "and its guard")
			True(t, !Get(t, "/api/v2/agents").Get("items").ByID("slack_reply").Null(), "and its agents")
			True(t, Get(t, "/api/v2/flows").Get("events").Some(func(e V) bool { return e.Get("event").Str() == "slack.message" }), "and its triggers")
		})

		t.Run("switching Jira off makes every Jira call a no-op, even with credentials in hand", func(t *testing.T) {
			extensionsPatch(t, "jira", J{"enabled": false})
			defer extensionsPatch(t, "jira", J{"enabled": true})
			// The connection test carries its OWN credentials, so without the gate this would go to the
			// network and fail on DNS; with it, the route is not there at all (`owns.api`) and no request
			// is made.
			r := Do(t, "POST", "/api/v2/jira/connection-test", J{"host": "https://jira.example.invalid", "email": "a@b.c", "api_token": "x"})
			Status(t, r, 404)
		})

		t.Run("refuses to uninstall or update a bundled extension", func(t *testing.T) {
			Status(t, Do(t, "DELETE", "/api/v2/extensions/google", nil), 409)
			Status(t, Do(t, "POST", "/api/v2/extensions/google/update", nil), 409)
			True(t, !extensionsByID(t, "google").Null(), "still there")
		})
	})

	t.Run("an installed extension", func(t *testing.T) {
		repo := extensionsFixtureRepo(t, extensionsManifest, extensionsMain)
		t.Cleanup(func() {
			_ = os.RemoveAll(repo)
			// A run cut short must not leave the fixture's alert source and seams on the host.
			Do(t, "DELETE", fmt.Sprintf("/api/v2/extensions/%s", extensionsFixtureID), nil)
		})
		fixturePath := fmt.Sprintf("/api/v2/extensions/%s", extensionsFixtureID)
		tickKey := fmt.Sprintf("ext:%s:tick", extensionsFixtureID)

		t.Run("installs from a repo path with one call and comes up enabled", func(t *testing.T) {
			ext := API(t, "POST", "/api/v2/extensions/installs", J{"url": repo})
			Eq(t, ext.Get("id"), extensionsFixtureID)
			Eq(t, ext.Get("name"), "Fixture")
			Eq(t, ext.Get("bundled"), false)
			Eq(t, ext.Get("enabled"), true)
			Eq(t, ext.Get("error"), nil, ext.Get("error").Str())
			sep := string(filepath.Separator)
			dir := ext.Get("dir").Str()
			True(t, strings.Contains(dir, sep+"extensions"+sep), "cloned under the installed root")
			home, _ := os.UserHomeDir()
			True(t, !strings.HasPrefix(dir, filepath.Join(home, ".stackboard")), "never the real root")
			var pages []string
			for _, p := range ext.Get("pages").Arr() {
				pages = append(pages, p.Get("id").Str())
			}
			Eq(t, pages, A{"home"})
			Eq(t, ext.Get("settings").Len(), 2)
			Eq(t, Get(t, fixturePath).Get("id"), extensionsFixtureID)
		})

		// `default_enabled: false` parks a bundled extension ONCE. Every reload (an install, an update)
		// re-runs that gate, and it must not undo a switch the user has turned on since.
		t.Run("leaves a default-off extension the user switched on, on, across a reload", func(t *testing.T) {
			extensionsPatch(t, "codex", J{"enabled": true})
			defer extensionsPatch(t, "codex", J{"enabled": false})
			API(t, "POST", fmt.Sprintf("/api/v2/extensions/%s/update", extensionsFixtureID), nil)
			Eq(t, extensionsByID(t, "codex").Get("enabled"), true, "the reload switched codex back off")
		})

		t.Run("serves its declarative page, with the query handed through", func(t *testing.T) {
			blocks := Get(t, fmt.Sprintf("/api/v2/extensions/%s/pages/home?who=world", extensionsFixtureID)).Get("blocks")
			Eq(t, blocks.Get(0, "type"), "markdown")
			Eq(t, blocks.Get(0, "body"), "# hello world")
			Eq(t, blocks.Get(1, "type"), "actions")
			Eq(t, blocks.Get(1, "actions", 0, "path"), "ping")
			Eq(t, blocks.Get(1, "actions", 1, "navigate"), "ext:fixture-ext/home?who=you", "a navigate action")
			Eq(t, blocks.Get(2), J{"type": "table", "columns": A{"k", "v"}, "rows": A{A{"a", "1"}}})
		})

		t.Run("declares the contribution points it registered", func(t *testing.T) {
			ext := extensionsByID(t, extensionsFixtureID)
			slots := ext.Get("slots").Strs()
			slices.Sort(slots)
			Eq(t, slots, A{"cards", "outbound", "task"})
			Eq(t, ext.Get("cors_origins"), A{"https://captions.example.invalid"})
		})

		t.Run("fills the task-page slot and the board-card pills, batched", func(t *testing.T) {
			Eq(t, Get(t, "/api/v2/extensions/slots/task?task_id=42").Get("items"), A{
				J{"extension": extensionsFixtureID, "blocks": A{J{"type": "markdown", "body": "slot for task 42"}}},
			})
			var pills A
			for _, c := range Get(t, "/api/v2/extensions/cards?tasks=1,2,3").Get("items").Arr() {
				pills = append(pills, A{c.Get("task_id"), c.Get("badge")})
			}
			Eq(t, pills, A{A{1, "odd"}, A{3, "odd"}}, "one call for the whole board, only the tasks the extension marked")
			Eq(t, Get(t, "/api/v2/extensions/cards").Get("items"), A{}, "no ids, no render")
			Status(t, Do(t, "GET", "/api/v2/extensions/slots/nope", nil), 400)
		})

		t.Run("reports alerts on Monitoring › Alerts, stamped with its id and coerced to the wire shape", func(t *testing.T) {
			r := Get(t, "/api/v2/alerts")
			Eq(t, r.Get("sources").ByID(extensionsFixtureID), J{"id": extensionsFixtureID, "name": "Fixture", "error": nil})
			mine := Of(r.Get("items").Filter(func(a V) bool { return a.Get("source").Str() == extensionsFixtureID }))
			ids := []string{}
			for _, a := range mine.Arr() {
				ids = append(ids, a.Get("id").Str())
			}
			slices.Sort(ids)
			Eq(t, ids, A{"7", "a1"}, "the row with no id is dropped")
			Eq(t, mine.ByID("a1"), J{
				"source":      extensionsFixtureID,
				"id":          "a1",
				"title":       "Disk full",
				"severity":    "critical",
				"summary":     "/ at 99%",
				"labels":      J{"host": "db-1"},
				"annotations": J{},
				"started_at":  1700000000000,
				"url":         "https://example.invalid/a1",
				"brief":       "[critical] Disk full — / at 99%\nSource: Fixture · firing since 2023-11-14T22:13:20.000Z\nLabels: host=db-1\nLink: https://example.invalid/a1",
			})
			junk := mine.ByID("7")
			Eq(t, junk.Get("title"), "Alert", "a non-string title falls back")
			Eq(t, junk.Get("labels"), J{"ok": "y"}, "a non-string label is dropped")
		})

		t.Run("badges its own nav row, and only a change raises a frame", func(t *testing.T) {
			extensionsRoute(t, "POST", "badge", J{"count": 3})
			Eq(t, extensionsByID(t, extensionsFixtureID).Get("badges"), J{"home": 3})
			extensionsRoute(t, "POST", "badge", J{"count": 0})
			Eq(t, extensionsByID(t, extensionsFixtureID).Get("badges"), J{}, "zero clears")
		})

		t.Run("answers CORS for the origin its manifest names, and refuses any other", func(t *testing.T) {
			url := fmt.Sprintf("/api/v2/extensions/%s/routes/ping", extensionsFixtureID)
			const origin = "https://captions.example.invalid"
			ok := Do(t, "OPTIONS", url, nil, "origin", origin)
			Status(t, ok, 204)
			Eq(t, ok.Header.Get("access-control-allow-origin"), origin)
			post := Do(t, "POST", url, "{}", "origin", origin)
			Eq(t, post.Header.Get("access-control-allow-origin"), origin)
			Status(t, Do(t, "OPTIONS", url, nil, "origin", "https://evil.example.invalid"), 403)
			plain := Do(t, "POST", url, "{}")
			Eq(t, plain.Header.Get("access-control-allow-origin"), "", "same-origin stays plain")
		})

		t.Run("its review buffer lists on the Approvals tab and the Focus queue, and decides through the host", func(t *testing.T) {
			id := extensionsRoute(t, "POST", "queue", J{"text": "hello from the extension"}).Get("id")
			mine := func(r V) bool {
				return r.Get("kind").Str() == "extension" && r.Get("extension").Str() == extensionsFixtureID
			}
			pending := Get(t, "/api/v2/outbound/pending").Get("items").Find(func(r V) bool { return mine(r) && r.Get("id").Is(id) })
			True(t, !pending.Null(), "the row sits beside the host's four buffers")
			Eq(t, pending.Get("body"), "hello from the extension")
			Eq(t, pending.Get("status"), "pending")
			focus := Get(t, "/api/v2/priority").Get("items").Find(func(r V) bool { return mine(r) && r.Get("ref_id").Is(id) })
			True(t, !focus.Null(), "and on the Focus queue")
			Match(t, focus.Get("title").Str(), `fixture-ext send`)
			Eq(t, API(t, "POST", fmt.Sprintf("/api/v2/extensions/%s/outbound/%d/approve", extensionsFixtureID, id.Int()), nil), J{"ok": true})
			history := Get(t, "/api/v2/outbound/history").Get("items").Find(func(r V) bool {
				return r.Get("kind").Str() == "extension" && r.Get("id").Is(id)
			})
			Eq(t, history.Get("status"), "sent", "approve went to the extension's own handler")
			second := extensionsRoute(t, "POST", "queue", J{"text": "never mind"}).Get("id")
			API(t, "POST", fmt.Sprintf("/api/v2/extensions/%s/outbound/%d/cancel", extensionsFixtureID, second.Int()), nil)
			True(t, !Get(t, "/api/v2/outbound/pending").Get("items").Some(func(r V) bool {
				return r.Get("kind").Str() == "extension" && r.Get("id").Is(second)
			}))
		})

		t.Run("files action items under its own source, and Accept of a reply reaches its hook", func(t *testing.T) {
			rows := extensionsRoute(t, "POST", "propose", J{
				"ref": "thread-7",
				"items": A{
					J{"kind": "reply", "title": "Answer the fixture thread", "detail": "They asked when."},
					J{"kind": "other", "title": "Renew the fixture cert", "detail": ""},
				},
			}).Get("rows")
			Eq(t, rows.Len(), 2)
			reply := Get(t, "/api/v2/action-items").Get("items").ByID(rows.Get(0))
			Eq(t, reply.Get("source"), "extension")
			Eq(t, reply.Get("source_ref"), extensionsFixtureID+":thread-7")
			Eq(t, reply.Get("source_link"), "https://example.invalid/t")
			accepted := API(t, "POST", fmt.Sprintf("/api/v2/action-items/%d/accept", rows.Get(0).Int()), "{}")
			Eq(t, accepted.Get("status"), "accepted")
			Eq(t, accepted.Get("task_id"), nil, "the hook returned no task")
			again := extensionsRoute(t, "POST", "propose", J{"ref": "thread-7", "items": A{J{"kind": "other", "title": "Renew the fixture cert", "detail": ""}}})
			Eq(t, again.Get("rows"), A{}, "a title this ref already carries is not filed twice")
		})

		t.Run("reports a standing fault ONCE, filed as an action item, and clears both when it is over", func(t *testing.T) {
			fault := func(body J) { extensionsRoute(t, "POST", "fault", body) }
			unread := func() int {
				return len(Get(t, "/api/v2/notifications").Get("items").Filter(func(n V) bool {
					return n.Get("read_at").Null() && strings.HasPrefix(n.Get("title").Str(), "Fixture fault")
				}))
			}
			item := func() V {
				return Get(t, "/api/v2/action-items").Get("items").Find(func(i V) bool { return i.Get("title").Str() == "Fix the fixture" })
			}
			fault(J{"n": 1})
			fault(J{"n": 2})
			Eq(t, unread(), 1, "`once`: the second report is the same row")
			filed := item()
			Eq(t, filed.Get("status"), "pending")
			Eq(t, filed.Get("source_link"), fmt.Sprintf("/api/v2/extensions/%s/routes/ping", extensionsFixtureID), "`fix.link` is the item's button")
			fault(J{"clear": true})
			Eq(t, unread(), 0, "clearNotify reads it")
			Ne(t, item().Get("status"), "pending", "and the item it was filed as closes with it")
		})

		t.Run("a one-shot runs on the configured roles — and on a host with no model it answers an error, not a hang", func(t *testing.T) {
			out := extensionsRoute(t, "POST", "ask", nil)
			True(t, out.Has("error") || out.Has("text"))
		})

		t.Run("a preset switches the team's extensions on, and installs one it names by path", func(t *testing.T) {
			second := extensionsFixtureRepo(t, J{"id": "preset-ext", "name": "Preset ext", "version": "0.1.0", "description": "", "pages": A{}}, "")
			defer func() {
				_ = os.RemoveAll(second)
				extensionsPatch(t, "jira", J{"enabled": true})
				API(t, "PATCH", "/api/v2/settings", J{"setup": J{"preset": nil}})
			}()
			extensionsPatch(t, "jira", J{"enabled": false})
			extensionsRoute(t, "POST", "preset", J{"extensions": A{"jira", second}})
			listed := Get(t, "/api/v2/setup/presets").Get("items").ByID("fixture-team")
			Eq(t, listed.Get("extensions"), A{"jira", second}, "the wire says what applying turns on")
			applied := API(t, "POST", "/api/v2/setup/presets/fixture-team/apply", nil)
			Eq(t, applied.Get("setup", "preset"), "fixture-team")
			Eq(t, extensionsByID(t, "jira").Get("enabled"), true, "the bundled extension is back on")
			installed := extensionsByID(t, "preset-ext")
			True(t, !installed.Null(), "the extension named by path was installed")
			Eq(t, installed.Get("enabled"), true)
			API(t, "DELETE", "/api/v2/extensions/preset-ext", nil)
		})

		t.Run("contributes a setup preset while on", func(t *testing.T) {
			hasPreset := func() bool {
				return !Get(t, "/api/v2/setup/presets").Get("items").ByID("fixture-team").Null()
			}
			extensionsRoute(t, "POST", "preset", "{}")
			True(t, hasPreset())
			// Off unloads the extension and its preset with it; on loads it fresh, without the preset
			// until something registers it again.
			func() {
				extensionsPatch(t, extensionsFixtureID, J{"enabled": false})
				defer extensionsPatch(t, extensionsFixtureID, J{"enabled": true})
				True(t, !hasPreset())
			}()
			True(t, !hasPreset())
		})

		// A TEAM's defaults are a preset an extension contributes. Applying one is the host's MERGE — by
		// identity where the settings model has one — and it writes settings and nothing else.
		t.Run("a team preset applies as a MERGE that keeps the secrets the install already has", func(t *testing.T) {
			snapshot := Get(t, "/api/v2/settings")
			defer API(t, "PATCH", "/api/v2/settings", configPresetLeaves(snapshot))
			// A key pasted before the preset is the thing a re-apply must not lose.
			var seeded A
			for _, p := range snapshot.Get("providers").Arr() {
				if p.Get("id").Str() == "anthropic-api" {
					seeded = append(seeded, extensionsWith(p, "env", extensionsWith(p.Get("env"), "ANTHROPIC_API_KEY", "sk-kept")))
				} else {
					seeded = append(seeded, p)
				}
			}
			API(t, "PATCH", "/api/v2/settings", J{"providers": seeded})
			extensionsRoute(t, "POST", "preset", J{"preset": extensionsTeamPreset})

			s := API(t, "POST", "/api/v2/setup/presets/fixture-gateway/apply", nil)
			Eq(t, s.Get("setup", "preset"), "fixture-gateway")
			gw := s.Get("providers").ByID("anthropic-api")
			Match(t, gw.Get("env", "ANTHROPIC_BASE_URL").Str(), `gateway\.example\.invalid`, "the preset repointed the gateway")
			Eq(t, gw.Get("env", "ANTHROPIC_API_KEY"), "sk-kept", "the secret survived the apply")
			launcher := func(name string) V {
				return s.Get("launchers").Find(func(l V) bool { return l.Get("name").Str() == name })
			}
			True(t, !launcher("gw-opus").Null(), "preset launchers landed")
			Eq(t, launcher("api-sonnet").Get("model"), "gw/sonnet", "the one-shot launcher keeps its NAME and moves to the gateway")
			True(t, !launcher("anthropic-opus").Null(), "the install's own launchers stay")
			Eq(t, launcher("waterfall-opus").Get("waterfall"), A{"anthropic-opus", "gw-opus"},
				"a launcher the preset names is repointed by NAME, never duplicated")
			Eq(t, s.Get("default_launcher"), "waterfall-opus", "a new task spawns on the preset's default")
			True(t, !s.Get("mcp", "servers").ByID("fixture-vault").Null(), "preset MCP servers merge in")
			// Off in the generic defaults; the preset switches the SAME entry on by id.
			grafana := s.Get("mcp", "servers").Filter(func(m V) bool { return m.Get("id").Str() == "grafana" })
			Eq(t, len(grafana), 1, "the preset's grafana replaces the default entry, never a second")
			Eq(t, grafana[0].Get("enabled"), true)
			Eq(t, s.Get("jira", "status_map", "in_review"), "Under Review", "the team's workflow names ride the preset")
			Eq(t, s.Get("jira", "host"), "https://jira.example.invalid/")
			Eq(t, s.Get("slack", "oauth_broker_url"), "http://broker.example.invalid/v1")
			Eq(t, s.Get("slack", "default_channel"), "#fixture-reviews")
			Eq(t, s.Get("slack", "channel_overrides", "infra"), "#fixture-ops")
			Eq(t, s.Get("launcher_roles", "oneshot_easy"), "api-sonnet", "a role the preset names is set")
			Eq(t, s.Get("launcher_roles", "interactive_hard"), snapshot.Get("launcher_roles", "interactive_hard"), "one it does not name is kept")
			Eq(t, s.Get("priority", "auto_resolve", "review_pr"), "accept")
			Eq(t, s.Get("parent_dir"), "/tmp/sb-fixture-team", "a still-default parent_dir follows the preset")

			// Idempotent: a second apply changes nothing.
			again := API(t, "POST", "/api/v2/setup/presets/fixture-gateway/apply", nil)
			Eq(t, again.Get("providers"), s.Get("providers"))
			Eq(t, again.Get("launchers"), s.Get("launchers"))
			listed := Get(t, "/api/v2/setup/presets")
			Eq(t, listed.Get("active"), "fixture-gateway")
			Eq(t, listed.Get("items").ByID("fixture-gateway").Get("applied"), true)

			// …and a parent_dir the user already changed is theirs.
			API(t, "PATCH", "/api/v2/settings", J{"parent_dir": "/tmp/sb-v2-mine"})
			third := API(t, "POST", "/api/v2/setup/presets/fixture-gateway/apply", nil)
			Eq(t, third.Get("parent_dir"), "/tmp/sb-v2-mine")
		})

		// The preset's probes and checkouts — the two things settings cannot say. Applying must still
		// write only SETTINGS: a preset that cloned repos onto someone's disk because they picked a tile
		// is the failure this catches.
		t.Run("a team preset lists its probes and repos, applying clones nothing, and a checkout links with its tint", func(t *testing.T) {
			snapshot := Get(t, "/api/v2/settings")
			parent, err := os.MkdirTemp("", "sb-preset-")
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = os.RemoveAll(parent)
				API(t, "PATCH", "/api/v2/settings", configPresetLeaves(snapshot))
			}()
			dir := filepath.Join(parent, "access")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			Git(t, dir, "init", "-q")

			extensionsRoute(t, "POST", "preset", J{"preset": extensionsTeamPreset})
			preset := func() V { return Get(t, "/api/v2/setup/presets").Get("items").ByID("fixture-gateway") }
			listed := preset()
			Eq(t, listed.Get("checks"), A{extensionsFixtureID + ":ok"})
			for _, r := range listed.Get("repos").Arr() {
				Match(t, r.Get("color").Str(), `(?i)^#[0-9a-f]{6}$`, "%s carries a tint", r.Get("name").Str())
				True(t, slices.Contains([]string{"registered", "on_disk", "missing"}, r.Get("status").Str()))
			}

			before := Get(t, "/api/v2/repos").Get("items").Len()
			API(t, "POST", "/api/v2/setup/presets/fixture-gateway/apply", nil)
			Eq(t, Get(t, "/api/v2/repos").Get("items").Len(), before, "apply registered nothing")

			// A checkout the user already has, somewhere else — nothing is cloned.
			repo := API(t, "POST", "/api/v2/setup/presets/fixture-gateway/repos", J{"name": "access", "path": dir})
			func() {
				defer Do(t, "DELETE", fmt.Sprintf("/api/v2/repos/%d", repo.Get("id").Int()), nil)
				Eq(t, repo.Get("path"), dir)
				row := preset().Get("repos").Find(func(r V) bool { return r.Get("name").Str() == "access" })
				Eq(t, repo.Get("color"), row.Get("color"), "registered with the preset's tint")
				Eq(t, row.Get("status"), "registered", "a linked checkout is not offered for cloning again")
				Eq(t, row.Get("tinted"), true)
			}()

			bad := func(body J) int { return Do(t, "POST", "/api/v2/setup/presets/fixture-gateway/repos", body).Status }
			Eq(t, bad(J{"name": "nope"}), 400, "a repo the preset does not name")
			Eq(t, bad(J{"name": "access", "path": os.TempDir()}), 400, "a path that is not a checkout")
		})

		t.Run("serves its own routes, errors in the v2 shape", func(t *testing.T) {
			Eq(t, extensionsRoute(t, "POST", "ping", J{"from": "test"}), J{"pong": "test"})
			missing := Do(t, "GET", fmt.Sprintf("/api/v2/extensions/%s/routes/missing", extensionsFixtureID), nil)
			Status(t, missing, 404)
			Eq(t, missing.JSON.Get("error", "code"), "not_found")
			Status(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/extensions/%s/routes/nope", extensionsFixtureID), nil), 404)
		})

		t.Run("lists its MCP tool and answers a call to it", func(t *testing.T) {
			tool := Get(t, "/api/v2/extensions/tools").Get("items").Find(func(x V) bool { return x.Get("name").Str() == "fixture_echo" })
			True(t, !tool.Null(), "the tool is listed for the MCP server")
			Eq(t, tool.Get("extension"), extensionsFixtureID)
			Eq(t, tool.Get("input", "text", "required"), true)
			result := API(t, "POST", fmt.Sprintf("/api/v2/extensions/%s/tools/fixture_echo?run=7", extensionsFixtureID), J{"input": J{"text": "hi"}, "cwd": "/tmp"})
			Eq(t, result, J{"content": "echo:hi:7", "is_error": false})
		})

		t.Run("seeds its cron job and runs it on demand", func(t *testing.T) {
			job := Get(t, "/api/v2/cron-jobs").Get("items").Find(func(j V) bool { return j.Get("key").Str() == tickKey })
			True(t, !job.Null(), "the job row exists")
			Eq(t, job.Get("kind"), "builtin")
			Match(t, job.Get("name").Str(), `Fixture: Tick`)
			API(t, "POST", fmt.Sprintf("/api/v2/cron-jobs/%d/run", job.Get("id").Int()), nil)
			var run V
			Until(t, "the job ran", 10*time.Second, func() bool {
				run = Get(t, "/api/v2/cron-jobs").Get("items").ByID(job.Get("id")).Get("runs").Find(func(r V) bool {
					return r.Get("status").Str() == "success"
				})
				return !run.Null()
			})
			Match(t, run.Get("log").Str(), `ticked`)
		})

		t.Run("runs its probe beside the builtin ones", func(t *testing.T) {
			id := extensionsFixtureID + ":ok"
			probe := extensionsStatus(t, id).ByID(id)
			True(t, !probe.Null(), "the probe answers")
			Eq(t, probe.Get("ok"), true)
			Eq(t, probe.Get("detail"), "fine")
		})

		t.Run("refuses a Save its onConfig hook refuses, and stores nothing", func(t *testing.T) {
			r := Do(t, "PATCH", fixturePath, J{"config": J{"greeting": "refuse me"}})
			Status(t, r, 400)
			Match(t, r.JSON.Get("error", "message").Str(), `not that greeting`)
			Ne(t, extensionsByID(t, extensionsFixtureID).Get("config", "greeting"), "refuse me")
		})

		t.Run("runs its onDisable hook when switched off — and not on a reload", func(t *testing.T) {
			undone := func() int64 { return extensionsRoute(t, "GET", "undone", nil).Get("count").Int() }
			before := undone()
			extensionsPatch(t, extensionsFixtureID, J{"enabled": false})
			extensionsPatch(t, extensionsFixtureID, J{"enabled": true})
			// Not awaited by the switch: give the hook its tick (a bounded wait, not a fixed sleep).
			Until(t, "the onDisable hook to run", 5*time.Second, func() bool { return undone() > before })
			Eq(t, undone(), before+1, "off ran it once")
			extensionsPatch(t, extensionsFixtureID, J{"config": J{"greeting": "howdy"}})
			Eq(t, undone(), before+1, "a Save is not a switch-off")
		})

		t.Run("stores its config and reads it live", func(t *testing.T) {
			ext := extensionsPatch(t, extensionsFixtureID, J{"config": J{"greeting": "howdy", "loud": true}})
			Eq(t, ext.Get("config"), J{"greeting": "howdy", "loud": true})
			Eq(t, extensionsPage(t).Get(0, "body"), "# howdy", "the page reads the new config without a reload")
			dropped := extensionsPatch(t, extensionsFixtureID, J{"config": J{"loud": nil}})
			Eq(t, dropped.Get("config"), J{"greeting": "howdy"}, "null removes a key")
			Eq(t, Get(t, "/api/v2/settings").Get("extensions", "config", extensionsFixtureID), J{"greeting": "howdy"})
		})

		t.Run("off withdraws the page, the routes, the tool, the job and the probe", func(t *testing.T) {
			ext := extensionsPatch(t, extensionsFixtureID, J{"enabled": false})
			Eq(t, ext.Get("enabled"), false)
			Status(t, Do(t, "GET", fmt.Sprintf("/api/v2/extensions/%s/pages/home", extensionsFixtureID), nil), 404)
			Status(t, Do(t, "POST", fmt.Sprintf("/api/v2/extensions/%s/routes/ping", extensionsFixtureID), nil), 404)
			True(t, !slices.Contains(extensionsToolNames(t), "fixture_echo"))
			True(t, !slices.Contains(extensionsCronKeys(t), tickKey), "the job row is pruned")
			True(t, extensionsStatus(t, extensionsFixtureID+":ok").ByID(extensionsFixtureID+":ok").Null())
			True(t, slices.Contains(Get(t, "/api/v2/settings").Get("extensions", "disabled").Strs(), extensionsFixtureID))
			Eq(t, Get(t, "/api/v2/extensions/slots/task?task_id=1").Get("items"), A{}, "the slot is empty")
			Eq(t, Get(t, "/api/v2/extensions/cards?tasks=1").Get("items"), A{})
			True(t, !Get(t, "/api/v2/outbound/pending").Get("items").Some(func(r V) bool { return r.Get("kind").Str() == "extension" }))
			Eq(t, extensionsByID(t, extensionsFixtureID).Get("slots"), A{})
			True(t, Get(t, "/api/v2/alerts").Get("sources").ByID(extensionsFixtureID).Null(), "no alert source")
		})

		t.Run("on loads it again, config intact", func(t *testing.T) {
			ext := extensionsPatch(t, extensionsFixtureID, J{"enabled": true})
			Eq(t, ext.Get("enabled"), true)
			Eq(t, ext.Get("error"), nil, ext.Get("error").Str())
			Eq(t, ext.Get("config"), J{"greeting": "howdy"})
			Eq(t, extensionsPage(t).Get(0, "body"), "# howdy")
			True(t, slices.Contains(extensionsToolNames(t), "fixture_echo"))
			True(t, slices.Contains(extensionsCronKeys(t), tickKey))
		})

		t.Run("updates from its origin and reloads", func(t *testing.T) {
			main := strings.Replace(extensionsMain, `"hello"`, `"hello v2"`, 1)
			if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte(main), 0o644); err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(extensionsWith(Of(extensionsManifest), "version", "0.2.0"))
			if err := os.WriteFile(filepath.Join(repo, "stackboard-extension.json"), b, 0o644); err != nil {
				t.Fatal(err)
			}
			Git(t, repo, "commit", "-qam", "v2")
			ext := API(t, "POST", fmt.Sprintf("/api/v2/extensions/%s/update", extensionsFixtureID), nil)
			Eq(t, ext.Get("version"), "0.2.0")
			Eq(t, ext.Get("error"), nil, ext.Get("error").Str())
			Eq(t, extensionsPage(t).Get(0, "body"), "# howdy", "config still wins over the new default")
		})

		t.Run("uninstalls: the clone is gone and the row with it", func(t *testing.T) {
			before := extensionsByID(t, extensionsFixtureID)
			True(t, !before.Null())
			Eq(t, API(t, "DELETE", fixturePath, nil), J{"deleted": true})
			True(t, extensionsByID(t, extensionsFixtureID).Null())
			_, err := os.Stat(before.Get("dir").Str())
			True(t, os.IsNotExist(err), "the directory was removed")
			True(t, !slices.Contains(extensionsCronKeys(t), tickKey))
			Status(t, Do(t, "GET", fixturePath, nil), 404)
		})

		t.Run("a first-run step parks the extension until it is done, and an update re-raises it", func(t *testing.T) {
			// The setup contract end to end: installed with a pending step the extension is DISABLED —
			// the switch and the step are one control, not two — the switch refuses while it is
			// outstanding, the step's own stamp releases it, and a bumped `setup.version` on an update
			// puts it straight back where it started.
			setup := J{
				"version": 1,
				"title":   "Sign in to the thing",
				"body":    "One click.",
				"action":  J{"label": "Sign in", "method": "POST", "path": "/api/v2/extensions/setup-ext/routes/sign-in", "body": J{}},
			}
			repo2 := extensionsFixtureRepo(t, J{"id": "setup-ext", "name": "Setup ext", "version": "0.1.0", "description": "", "pages": A{}, "setup": setup}, "")
			defer os.RemoveAll(repo2)

			ext := API(t, "POST", "/api/v2/extensions/installs", J{"url": repo2})
			Eq(t, ext.Get("setup_pending"), true)
			Eq(t, ext.Get("enabled"), false, "a pending step parks it — `enabled` is the one predicate")
			Eq(t, ext.Get("setup", "title"), "Sign in to the thing")
			Eq(t, ext.Get("setup", "action", "path"), "/api/v2/extensions/setup-ext/routes/sign-in")

			Status(t, Do(t, "PATCH", "/api/v2/extensions/setup-ext", J{"enabled": true}), 409, "the switch cannot undo a pending step")

			done := API(t, "POST", "/api/v2/extensions/setup-ext/setup", nil)
			Eq(t, done.Get("setup_pending"), false)
			Eq(t, done.Get("enabled"), true, "stamping the step releases the switch")

			// The update half: bump the version in the clone, pull it, and the step is outstanding again
			// at the new version.
			setup["version"] = 2
			b, _ := json.MarshalIndent(J{"id": "setup-ext", "name": "Setup ext", "version": "0.1.0", "description": "", "pages": A{}, "setup": setup}, "", "  ")
			if err := os.WriteFile(filepath.Join(repo2, "stackboard-extension.json"), b, 0o644); err != nil {
				t.Fatal(err)
			}
			Git(t, repo2, "commit", "-qam", "v2")
			updated := API(t, "POST", "/api/v2/extensions/setup-ext/update", nil)
			Eq(t, updated.Get("setup", "version"), 2)
			Eq(t, updated.Get("setup_pending"), true, "a bumped version asks again")
			Eq(t, updated.Get("enabled"), false)

			API(t, "DELETE", "/api/v2/extensions/setup-ext", nil)
		})

		t.Run("a broken extension installs with its error on the row, and a bad manifest does not install", func(t *testing.T) {
			manifest := extensionsWith(Of(extensionsManifest), "id", "broken-ext")
			manifest["name"] = "Broken"
			broken := extensionsFixtureRepo(t, manifest, extensionsBroken)
			defer os.RemoveAll(broken)
			ext := API(t, "POST", "/api/v2/extensions/installs", J{"url": broken})
			Eq(t, ext.Get("id"), "broken-ext")
			Match(t, ext.Get("error").Str(), `boom at register`)
			True(t, !slices.Contains(extensionsToolNames(t), "fixture_echo"))
			API(t, "DELETE", "/api/v2/extensions/broken-ext", nil)

			noManifest := extensionsFixtureRepo(t, J{"name": "no id"}, "")
			defer os.RemoveAll(noManifest)
			r := Do(t, "POST", "/api/v2/extensions/installs", J{"url": noManifest})
			Status(t, r, 400)
			Match(t, r.JSON.Get("error", "message").Str(), `manifest: id`)

			Status(t, Do(t, "POST", "/api/v2/extensions/installs", J{"url": "not a url; rm -rf /"}), 400)
		})
	})
}
