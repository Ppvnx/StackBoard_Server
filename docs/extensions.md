# Writing a StackBoard extension

An extension is a git repo holding a Go program. StackBoard clones it, builds it, runs it in a process
of its own and gives it one object to talk to. Install one from the **Extensions** page (⌘K →
Extensions) by pasting `owner/repo`, a git URL or a local path; the same page switches it off, updates
it and uninstalls it. The HTTP surface is `/api/v2/extensions` (`schema/v2/extensions.json`).

Extensions are written in **Go**, against the SDK in [`extension/`](../extension). The host runs no
JavaScript: a manifest that names a `main` without `"runtime": "go"` is refused at install, and one
cloned before shows that refusal on its card instead of loading.

Eighteen extensions ship **bundled** (`extensions/<id>/`): the six session harnesses (Claude Code,
Codex, Antigravity `agy`, pi, Cursor `cursor-agent` and OpenCode `opencode` — each gates its launchers
and owns a probe of its CLI), Claude
Platform (an organization's monthly API spend in the usage rail), Slack, Google, Google AI Studio (the
Connect card, the spend gauge and every launcher on a Gemini API provider), Jira, the Google Meet
caption source, Langfuse, Grafana (a Grafana's firing alerts on Monitoring › Alerts and as action items,
set up with one browser Sign in that also passes an SSO gate in front of it; the `grafana` probe), Colab
(Google's hosted Colab MCP in every session, set up with one Connect button), Google Flow (a
`generate_image` tool in every session, on the user's AI Pro plan through the unofficial gflow-cli, set
up with one Sign in button), Forced Break (off by default: an elapsed-work timer in the corner that
runs only while you have touched a key or the mouse in the last 5 minutes, and a break lock over every
client after 30 minutes, held for a live Meet call or recent typing — the host owns the clock,
`internal/forcedbreak`) and Language (StackBoard's own interface in 中文, हिन्दी, Español, العربية or Français, from the
translation files it ships in `extensions/language/locales/` — no model call, `internal/i18n`). They cannot be uninstalled — their code is compiled into the host and their
screens into the client — but they switch off like any other, and a board that does not use Jira should
turn it off: its sync stops, its probe stops, its settings section and MCP tool disappear, and every
Jira call becomes a no-op. A replacement (Linear, Discord, Outlook…) is an installed extension that
registers the same kinds of thing — and, through the contribution points below, lands on the same
screens: the board's cards, the task page, the Approvals tab, the Focus queue, the Action Items inbox.

## The smallest one

```
my-extension/
├── stackboard-extension.json
├── go.mod
└── main.go
```

```jsonc
// stackboard-extension.json
{
  "id": "hello",                       // [a-z][a-z0-9_-]* — unique on the host
  "name": "Hello",
  "version": "0.1.0",
  "description": "Says hello on its own page.",
  "category": "demo",                  // free text; the Extensions page groups by it
  "default_enabled": true,             // false: comes up off once, until the user turns it on
  "runtime": "go",
  "main": ".",                         // the package to build, relative to this directory (default ".")
  "pages": [
    { "id": "home", "label": "Hello", "icon": "smile", "placement": "sidebar" }
  ],
  "settings": [
    { "path": "name", "label": "Who to greet", "type": "text", "help": "Shown on the page.", "default": "world" }
  ]
}
```

```go
// main.go
package main

import (
	"context"

	"github.com/Ppvnx/StackBoard_Server/extension"
)

func main() {
	extension.Run(func(h *extension.Host) error {
		h.Page("home", func(ctx context.Context, query map[string]any) (any, error) {
			name, _ := h.Config()["name"].(string)
			if name == "" {
				name = "world"
			}
			return []map[string]any{
				{"type": "markdown", "body": "# Hello, " + name},
				{"type": "actions", "actions": []map[string]any{{"label": "Wave", "method": "POST", "path": "wave"}}},
			}, nil
		})
		h.Route("POST", "wave", func(ctx context.Context, r extension.Request) (any, error) {
			h.Notify(extension.Notification{Title: "A wave from the Hello extension"})
			return map[string]string{"message": "Waved."}, nil
		})
		return nil
	})
}
```

```sh
go mod init github.com/you/my-extension
go get github.com/Ppvnx/StackBoard_Server/extension@main
```

Push it to GitHub, paste `you/my-extension` into the Extensions page, done. The page appears in the
sidebar, the setting appears on the extension's card, and the button fires the route.
A field's `default` is what the form shows before anything is saved; `h.Config()` returns only
what was saved, so keep the same fallback in your code (the `"world"` above).

## Building and running

The SDK is its own module (`extension/` in this repo, the standard library only). On install and on
update the host runs `go build -o <extensions dir>/.bin/<id> ./<main>` in the clone — through your
login shell, so a host started from the app finds `go` where a terminal does — and again at start if
the binary is missing. So **the machine running the host needs the Go toolchain**
([go.dev/dl](https://go.dev/dl)); without it, or when the build fails, the install fails with the
build's error. The extension's dependencies are its `go.mod`, fetched by that build.

The register function passed to `Run` is called once when the extension loads (boot, install, enable,
update). Everything it registers is withdrawn when it unloads, and the process is killed after the
unload, so an update or a switch-off is real and there is no cleanup function. A crash costs that
extension alone: its row says why, and it comes back on a doubling backoff while it stays enabled.

- **stdout is the protocol.** `Run` points `os.Stdout` at stderr, so a stray `fmt.Println` lands in
  the host log as `[ext:<id>] …`; a child process you hand `os.Stdout` writes there too.
- **Calls run concurrently**, each on its own goroutine: guard your own state. An event listener runs
  on the protocol's read loop, in order — a settings push or an event is seen before whatever the host
  sends after it — so hand slow work to a goroutine.
- **What waits on the host's answer** (`ProposeActionItems`, `Oneshot`) is read on that same loop, so
  call it from a route, a job, a slot or your own goroutine — never from register or an `On` listener.
- **A panic** in a route, page, check, tool or job answers that call as an error; in register it is
  the load error on the extension's card, with its stack. A job id the host would refuse panics there.

Test it with `go test ./...` — the register function is plain Go, and the SDK's `Run` is the only
part that needs a host.

## The host object

| | |
|---|---|
| `h.ID()`, `h.Dir()` | the manifest id; the extension's directory |
| `h.Logf(format, args…)` | prefixed `[ext:<id>]` into the host log, like anything written to stdout or stderr |
| `h.Config()` | the extension's settings, `settings.extensions.config[<id>]`, read LIVE — the user's Save is visible on the next read (a copy, decoded from the host's pushes) |
| `h.SetConfig(patch) error` | write them (one level deep; a `nil` value removes a key) |
| `h.Settings()` | the whole settings model, read-only by convention |
| `h.DBPath()` | the board's SQLite file — open it with your own driver (WAL, a busy timeout). Prefix your tables `ext_<id>_`; they survive disable and uninstall |
| `h.On(name, fn) (off func())` | subscribe to a bus event (`task.column_changed`, `pr.merged`, `notification.created`, … — `internal/bus/events.go` is the list), `"*"` for every event; `fn(name, payload)` |
| `h.Changed()` | tell clients your pages changed — every mounted page of yours refetches |
| `h.Page(id, render)` | content for a page the manifest declares: `render(ctx, query)` → blocks (below) |
| `h.Route(method, path, fn)` | your own API at `/api/v2/extensions/<id>/routes/<path>`: `fn(ctx, extension.Request{Method, Path, Query, Body})` → JSON. Return `extension.HTTPError("not_found", …)` for a typed error |
| `h.Job(id, name, schedule, run)` | a cron job (5-field, or 6 with leading seconds) that lists on the Cron page as `ext:<id>:<job>`; `run(ctx, log)` |
| `h.Tool(name, description, input, handler)` | an MCP tool every agent session gets: `input` is a flat `map[string]extension.ToolInput{Type, Description, Required}` (`string` / `number` / `boolean` / `string[]`); `handler(ctx, input)` returns the text the agent reads, and `extension.ToolCallOf(ctx)` is the calling session's `{RunID, Cwd}`. Sessions already running keep the tool list they started with. Every extension tool — this and a bundled one's owned tools alike — is a row in a task's **Tools** dialog (session gear), so one task can switch it on/off (`tool_overrides.tools`); its default is **Settings → MCP, Skills & Plugins → Tools** (`settings.tools.defaults`, global + per-repo, On when unset), and your switch stays the control over all of them |
| `h.Check(id, label, run)` | a status probe on the Status page, as `<id>:<probe>`; `run(ctx)` → `{ ok, detail, hint? }` |
| `h.Notify(extension.Notification{Title, Type, Once, TaskID, Fix})` | a notification in the hub. `Once` (a stable title prefix) makes it a STANDING fault — one unread row while it lasts, however often you report it; `Fix: { title, detail?, link?, key? }` files a card-less one as an action item whose button is `link` (a `/api/v2/…` path is POSTed where it stands). `key` SHARES that item: every notification of yours with the same key folds into the one pending item, which closes once all of them are read — several faults with one remedy (an SSO keeper's one Sign in) |
| `h.ClearNotify(type, once)` | the fault is over: reads every unread `type` row starting with `once`, which also closes the action item it was filed as |
| `h.API(ctx, method, path, body, out) error` | call the host's own `/api/v2` — tasks, action items, outbound queues, everything; JSON both ways, a non-2xx answer is an error. The escape hatch for anything above has no verb for |
| `h.Oneshot(ctx, extension.OneShot{Name, System, User, Role, MaxTokens, TimeoutMs, TaskID}) (string, error)` | one headless model call on the board's configured launcher roles (`oneshot_easy` by default, or `oneshot_medium`), answered as the model's text — a host with no model for the role, or a failed call, is the error — and logged as a one-shot run under `ext:<id>:<name>` so it shows on the Costs page |
| `h.OnConfig(func(next, prev) error)` | runs on a Save of your settings, before anything is stored (and on your own `SetConfig`): return `extension.HTTPError("invalid_request", …)` to refuse it (a 400, nothing saved), or act on the change |
| `h.OnDisable(fn)` | runs when the user switches you OFF or uninstalls you — never on an update or a reload. For taking back what your setup step installed; the step is asked again on the way back on. The unload waits for it to return |
| `h.MCPServer(func(harness) (any, error))` | an MCP server to hand every session of `harness` (`claude`, `codex`, `agy`, `pi`, `cursor`, `opencode`) while you are on: `{ id, transport: "stdio", command, args, env? }` or `{ id, transport: "http", url, headers? }`; `nil` is none. A server the session already resolves by that id wins |
| `h.Preset(preset)` | a setup preset the setup assistant offers while this extension is on — the shape in `internal/presets` (`id`, `label`, `description`, `hints`, `settings`, `checks?`, `repos?`, `extensions?`). `extensions` names what applying switches on: bundled ids, or a repo/URL to install |

## A first-run step

Some extensions cannot work until a human does one thing once — sign a browser into an
IdP, authorise a device, pull a model down. That is not a settings field, it is an ACT,
so a manifest can declare it:

```jsonc
"setup": {
  "version": 1,                      // bump it and an UPDATE asks again
  "title": "Sign the approval browser into your IdP",
  "body": "Markdown. What this does and why, in the user's words.",
  "action": {
    "label": "Sign in",
    "method": "POST",
    "path": "/api/v2/extensions/acme/routes/idp",  // absolute: a host route, or your own
    "body": {}
  },
  "verify": ["acme:idp"]             // the probes that say this step still holds
}
```

`verify` names the status probes the Extensions card warns on when they fail — the step's own,
not every probe the extension owns (an extension whose cloud-credential rows stay red for a minute
after a sign-in while its keeper renews them must not have the card ask again for what was just done —
so it names the sign-in's probe alone). Empty falls back to every probe the extension owns.

The button **does** the step. `path` is an absolute `/api/v2/…`, so the same shape names
a host route (what a bundled extension needs — it has no `main` to register a page with)
or one of your own at `/api/v2/extensions/<id>/routes/<path>`. Nothing here prints a
command for the user to paste into a terminal; if your step genuinely has no API, say so
in `body` and leave `action` out, and the button becomes **Mark as done**.

It is mandatory in the only way that costs nothing: an extension whose step is
outstanding is parked in `settings.extensions.disabled`, so `Enabled(id)` — the one
predicate every seam reads — already answers false, and the switch on the Extensions
page refuses to turn it on (409) until the step is stamped. The card reads `Setup
required` rather than `Off`, and the panel cannot be folded away. Once done it folds
behind a **Setup** button on the card, which is how it reopens months later.

The action's success is not the HTTP status alone: an answer carrying `ok: false`, at the
top level or on any item, is read as a failure and nothing is stamped — a sign-in route that
answers 200 with `{ok: false, detail}` when the sign-in does not land must not record a sign-in
that never happened. **Already done** stamps it without running the action, because a mandatory
step needs a way past it for the one user it does not apply to, or it is a trap rather than a gate.

A bumped `version` no longer matches `settings.extensions.setup_done[<id>]`, so the next
load parks the extension again — which is how an update ships a step that did not exist
before. Someone who had finished the previous version gets a notification; an extension
nobody has ever set up parks silently, because every bundled extension is on by default
and nagging a fresh install about a team integration it has no use for is noise.

## Contribution points: putting things on existing pages

| | |
|---|---|
| `h.Slot("task", render)` | a section on EVERY task page: `render(ctx, extension.SlotContext{TaskID, Query})` → blocks. Its actions refetch the slot |
| `h.Cards(render)` | a pill on board cards: `render(ctx, taskIDs)` → `map[int64]extension.Card{Badge, Tooltip}`, called ONCE per board read with every task id, never once per card |
| `h.Badge(pageID, count)` | a count on one of your nav rows (and in the Dock total); `0` clears it; only a change raises a frame |
| `h.Outbound(extension.OutboundBuffer{List, Approve, Cancel})` | your own review buffer. `List(ctx)` returns your `[]extension.OutboundRow` (`{ id, task_id, action, target, body, status, fire_at, error, created_at }`, newest first, bounded); they list on the Approvals tab and the Focus queue beside Slack's, Gmail's, Jira's and the PR comments', and Send now / Cancel there call your `Approve(ctx, id)` / `Cancel(ctx, id)`. Call `h.Changed()` when you queue a row so the lists refresh |
| `h.ProposeActionItems(ctx, ref, link, items)` | file action items under source `extension` (ref `<id>:<ref>`): `items` are `{ kind: task\|review_pr\|reply\|other, title, detail, repo?, pr_url? }`, deduped by title per ref like every other producer, and the user sees them on the Action Items screen with your link as the way back. Answers the rows filed |
| `h.Alerts(list)` | an alert source on Monitoring › Alerts: `list(ctx)` returns what is firing NOW as `{ id, title?, severity?, summary?, labels?, annotations?, started_at?, url? }` (epoch ms; string maps), read live each time the tab asks and bounded at 15s. The host stamps `source` with your id; an error is shown as your source's error beside everyone else's alerts. An alert that STARTS firing becomes a Start-task action item and a notification on its own (`builtin:alerts-watch`); on the tab the user ticks alerts and **Investigate** files and starts a task briefed with them. The Grafana source is the bundled one |
| `h.OnAcceptReply(fn)` | what Accept does with one of YOUR `reply` items: `fn(ctx, item)` returns the task id the reply is being drafted in, or `nil`. Start the agent and return. `task`, `review_pr` and `other` items take the host's own path (a task is created and started, a PR review spawned) |

Nothing is fetched for a contribution point unless some extension registered it: the client reads
each extension's `slots` and asks for a slot only when one is there, the board's pills are one call,
and a badge is a number on the extensions list it already holds. A board without such an extension
pays nothing.

## Pages

A page is a list of **blocks** (any JSON your render returns); the client draws them with its own
widgets, so a page looks native on every platform and the extension never touches the client. Six
kinds:

```jsonc
{ "type": "markdown", "body": "# Title\nAny GFM, mermaid fences included." }
{ "type": "list", "items": [{ "title", "subtitle"?, "badge"?, "actions"?: [action] }] }
{ "type": "form", "fields": [{ "name", "label", "type"?, "value"?, "options"? }], "submit": action }
{ "type": "actions", "actions": [action] }
{ "type": "table", "columns": ["Channel", "Unread"], "rows": [["#ops", "3"], ["#eng", "0"]] }
{ "type": "web", "url": "https://vault.example.com/" }
```

A **`web`** block draws a web page IN the page — WebKit on macOS, the system browser's sheet on
iOS/Android, the browser elsewhere (no WebView package anywhere). On a page it fills whatever the
blocks above it leave, which is how a page can BE a web app the extension watches; in a slot it is a
box.

An **action** is `{ label, method?, path?, body?, confirm?, open?, navigate? }`: it runs one of your
routes (a form merges its field values into `body`), hands `open` to the browser, or `navigate`s —
to a client location (`/tasks/12`) or to one of your own pages as `ext:<id>/<page>?key=value`, which
is how a list leads to a detail page. After a route action the page refetches; a route that returns
`{ message }` shows it as a toast. Field types are the settings field types: `text`, `secret`,
`number`, `bool`, `select`.

Pages are live: call `h.Changed()` from a job or an event handler and the open page redraws.

## A browser script as a caption source (or anything cross-origin)

A manifest may name `cors_origins`: `["https://zoom.us"]`. Your routes then answer the preflight
and carry the CORS headers for that origin and no other, the way the host does for meet.google.com,
so a script running on a meeting page can POST captions to `/api/v2/extensions/<id>/routes/…`
directly. The meeting copilot is native: forward what you receive to `POST /api/v2/meet/transcript`
(`{ code, lines: [{ id, speaker, text }], title?, left? }` — `code` is any lowercase room code, a
heartbeat with empty `lines` registers the meeting, `left: true` ends it) and the copilot, the
Meetings page and the meeting agent's suggestions work for your calls exactly as they do for Google
Meet. The Google half — the caption script, the Chrome extension, the auto-start — is the bundled
`google-meet` extension, and is what you are replacing.

## What an extension is trusted with

Everything. It runs as you, in a process the host spawns, with the board's database file and the
host's API on loopback — the same trust as the code you chose to clone, and the same model Home
Assistant's custom integrations use. There is no sandbox. Install from sources you would run on your
own machine, because you are.

## Replacing a bundled integration

The bundled extensions own compiled-in seams, listed in `extensions/<id>/stackboard-extension.json`
under `owns` — the cron jobs, status probes, MCP tools, Settings sections and (for a harness) the
session backend that follow the switch, plus the builtin agents, flows and flow triggers the Agents
page stops listing and the `/api/v2` routes that answer 404. Off reads as never built: nothing of
it is drawn, not even an "off" placeholder.
Every kind there is CODE. **What an extension must not own is configuration**: a setup preset is a
settings payload and `settings.setup.preset` is already its opt-in, so `owns.presets` was two
controls over one outcome — it is gone, and the code-defined presets in `internal/presets` list
unconditionally. The test is whether the switch withdraws something settings alone could not
express. A TEAM's defaults are not core code at all: a team's presets, probes and SSO keeper are one
installed extension that contributes its presets through `h.Preset` — content the host does not
otherwise have, additive, never a gate.
What they do NOT own is the board's vocabulary: `task.jira_key` is the card's key whether or not
Jira exists (`SB-n` without it), epics group by `jira_parent_key`, "mine" filters by
`jira_assignee_email`. A replacement issue tracker fills those columns from its own system through
`h.API(ctx, "POST", "/api/v2/tasks", …)` and `h.On("task.column_changed", …)` for the outbound
half. A replacement chat or mail feed registers a page for its inbox, a tool for the agent's reply
path, and proposes action items through `POST /api/v2/action-items`.

## Developing one locally

`POST /api/v2/extensions/installs` takes an absolute path, so a working copy on disk installs
without a push: `git clone`s it, which is also why it needs at least one commit. Edit, commit,
then **Update** on the Extensions page pulls, rebuilds, and reloads it. The host logs
`[ext:<id>]` lines, and a register that returns an error (or panics) puts its reason on the
extension's card rather than taking the host down.
