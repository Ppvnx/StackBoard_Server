# Writing a StackBoard extension

An extension is a git repo. StackBoard clones it, installs its dependencies (or builds it), runs it in
a process of its own and gives it one object to talk to. Install one from the **Extensions** page (⌘K →
Extensions) by pasting `owner/repo`, a git URL or a local path; the same page switches it off, updates
it and uninstalls it. The HTTP surface is `/api/v2/extensions` (`schema/v2/extensions.json`).

An extension is written in **JavaScript** (`main` is an ES module) or in **Go** (`"runtime": "go"`, a
program built from the SDK in [`extension/`](../extension) — [below](#writing-one-in-go)). Both speak
the same protocol to the host and register the same kinds of thing.

Fifteen extensions ship **bundled** (`extensions/<id>/`): the four session harnesses (Claude Code,
Codex, Antigravity `agy` and pi — each gates its launchers and owns a probe of its CLI), Claude
Platform (an organization's monthly API spend in the usage rail), Slack, Google, Google AI Studio (the
Connect card, the spend gauge and every launcher on a Gemini API provider), Jira, the Google Meet
caption source, Langfuse, Grafana (a Grafana's firing alerts on Monitoring › Alerts and as action items,
set up with one browser Sign in that also passes an SSO gate in front of it; the `grafana` probe), Colab
(Google's hosted Colab MCP in every session, set up with one Connect button), Google Flow (a
`generate_image` tool in every session, on the user's AI Pro plan through the unofficial gflow-cli, set
up with one Sign in button) and Forced Break (off by default: an elapsed-work timer in the corner that
runs only while you have touched a key or the mouse in the last 5 minutes, and a break lock over every
client after 30 minutes, held for a live Meet call or recent typing — the host owns the clock,
`internal/forcedbreak`). They cannot be uninstalled — their code is compiled into the host and their
screens into the client — but they switch off like any other, and a board that does not use Jira should
turn it off: its sync stops, its probe stops, its settings section and MCP tool disappear, and every
Jira call becomes a no-op. A replacement (Linear, Discord, Outlook…) is an installed extension that
registers the same kinds of thing — and, through the contribution points below, lands on the same
screens: the board's cards, the task page, the Approvals tab, the Focus queue, the Action Items inbox.

## The smallest one

```
my-extension/
├── stackboard-extension.json
└── index.mjs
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
  "runtime": "node",                   // the default; "go" for a Go extension
  "main": "index.mjs",                 // ESM, relative to this directory (Go: the package dir, default ".")
  "pages": [
    { "id": "home", "label": "Hello", "icon": "smile", "placement": "sidebar" }
  ],
  "settings": [
    { "path": "name", "label": "Who to greet", "type": "text", "help": "Shown on the page.", "default": "world" }
  ]
}
```

```js
// index.mjs
export function register(host) {
  host.page("home", () => [
    { type: "markdown", body: `# Hello, ${host.config().name ?? "world"}` },
    { type: "actions", actions: [{ label: "Wave", method: "POST", path: "wave" }] },
  ]);
  host.route("POST", "wave", () => {
    host.notify({ title: "A wave from the Hello extension" });
    return { message: "Waved." };
  });
  return () => host.log("unloaded");   // optional cleanup, run on disable/uninstall/update
}
```

Push it to GitHub, paste `you/my-extension` into the Extensions page, done. The page appears in the
sidebar, the setting appears on the extension's card, and the button fires the route.
A field's `default` is what the form shows before anything is saved; `host.config()` returns only
what was saved, so keep the same fallback in your code (the `?? "world"` above).

## The host object

`register(host)` is called once when the extension loads (boot, install, enable, update). Everything
it registers is withdrawn when it unloads, so there is nothing to clean up but your own timers and
listeners — return a function and it runs then. The process is killed after the unload, so an update
or a switch-off is real, and a crash costs that extension alone: its row says why, and it comes back on
a doubling backoff while it stays enabled.

| | |
|---|---|
| `host.id`, `host.dir` | the manifest id; the extension's directory |
| `host.log(msg)` | prefixed `[ext:<id>]` into the host log. So is anything written to stdout or stderr — stdout is the protocol, so the runner sends `console.*` to stderr |
| `host.config()` | the extension's settings, `settings.extensions.config[<id>]`, read LIVE — the user's Save is visible on the next read |
| `host.setConfig(patch)` | write them (one level deep; `null` removes a key) |
| `host.settings()` | the whole settings model, read-only by convention |
| `host.db` | the runner's own handle on the board's SQLite (WAL): `node:sqlite` behind `better-sqlite3`'s common calls (`exec`, `prepare` → `run`/`get`/`all`/`iterate`/`pluck`, `pragma`, `transaction`, `close`). Prefix your tables `ext_<id>_`; they survive disable and uninstall |
| `host.events.on(name, fn)` | subscribe to a bus event (`task.column_changed`, `pr.merged`, `notification.created`, … — `internal/bus/events.go` is the list); returns unsubscribe |
| `host.events.onAny(fn)` | every event |
| `host.changed()` | tell clients your pages changed — every mounted page of yours refetches |
| `host.page(id, render)` | content for a page the manifest declares: `render({ query })` → blocks (below) |
| `host.route(method, path, fn)` | your own API at `/api/v2/extensions/<id>/routes/<path>`: `fn({ method, path, query, body })` → JSON. Throw `host.httpError("not_found", …)` for a typed error |
| `host.job({ id, name, schedule, run })` | a cron job (5-field, or 6 with leading seconds) that lists on the Cron page as `ext:<id>:<job>`; `run(log)` |
| `host.tool({ name, description, input, handler })` | an MCP tool every agent session gets: `input` is a flat `{ field: { type, description, required } }` (`string` / `number` / `boolean` / `string[]`); `handler(input, { runId, cwd })` returns the text the agent reads. Sessions already running keep the tool list they started with. Every extension tool — this and a bundled one's owned tools alike — is a row in a task's **Tools** dialog (session gear), so one task can switch it on/off (`tool_overrides.tools`); its default is **Settings → MCP, Skills & Plugins → Tools** (`settings.tools.defaults`, global + per-repo, On when unset), and your switch stays the control over all of them |
| `host.check({ id, label, run })` | a status probe on the Status page, as `<id>:<probe>`; `run()` → `{ ok, detail, hint? }` |
| `host.notify({ title, type?, taskId?, once?, fix? })` | a notification in the hub. `once` (a stable title prefix) makes it a STANDING fault — one unread row while it lasts, however often you report it; `fix: { title, detail?, link?, key? }` files a card-less one as an action item whose button is `link` (a `/api/v2/…` path is POSTed where it stands). `key` SHARES that item: every notification of yours with the same key folds into the one pending item, which closes once all of them are read — several faults with one remedy (an SSO keeper's one Sign in) |
| `host.clearNotify(type, once)` | the fault is over: reads every unread `type` row starting with `once`, which also closes the action item it was filed as |
| `host.api(path, init?)` | call the host's own `/api/v2` — tasks, action items, outbound queues, everything. The escape hatch for anything above has no verb for |
| `host.oneshot({ name, system, user, role?, maxTokens?, timeoutMs?, taskId? })` | one headless model call on the board's configured launcher roles (`oneshot_easy` by default, or `oneshot_medium`), answered as `{ text }` or `{ error }` and logged as a one-shot run under `ext:<id>:<name>` so it shows on the Costs page |
| `host.onConfig((next, prev) => …)` | runs on a Save of your settings, before anything is stored (and on your own `setConfig`): throw `host.httpError("invalid_request", …)` to refuse it (a 400, nothing saved), or act on the change |
| `host.onDisable(fn)` | runs when the user switches you OFF or uninstalls you — never on an update or a reload. For taking back what your setup step installed; the step is asked again on the way back on. Not awaited: the process outlives the unload until it settles |
| `host.mcpServer(({ harness }) => server \| null)` | an MCP server to hand every session of `harness` (`claude`, `codex`, `agy`, `pi`) while you are on: `{ id, transport: "stdio", command, args, env? }` or `{ id, transport: "http", url, headers? }`. A server the session already resolves by that id wins |
| `host.preset(preset)` | a setup preset the setup assistant offers while this extension is on — the shape in `internal/presets` (`id`, `label`, `description`, `hints`, `settings`, `checks?`, `repos?`, `extensions?`). `extensions` names what applying switches on: bundled ids, or a repo/URL to install |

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
| `host.slot("task", render)` | a section on EVERY task page: `render({ task_id, query })` → blocks. Its actions refetch the slot |
| `host.cards(render)` | a pill on board cards: `render(taskIds)` → `{ [taskId]: { badge, tooltip? } }`, called ONCE per board read with every task id, never once per card |
| `host.badge(pageId, count)` | a count on one of your nav rows (and in the Dock total); `0` clears it; only a change raises a frame |
| `host.outbound({ list, approve, cancel })` | your own review buffer. `list()` returns your rows (`{ id, task_id, action, target, body, status, fire_at, error, created_at }`, newest first, bounded); they list on the Approvals tab and the Focus queue beside Slack's, Gmail's, Jira's and the PR comments', and Send now / Cancel there call your `approve(id)` / `cancel(id)`. Call `host.changed()` when you queue a row so the lists refresh |
| `host.proposeActionItems({ ref, link?, items })` | file action items under source `extension` (ref `<id>:<ref>`): `items` are `{ kind: task\|review_pr\|reply\|other, title, detail, repo?, pr_url? }`, deduped by title per ref like every other producer, and the user sees them on the Action Items screen with your link as the way back |
| `host.alerts(list)` | an alert source on Monitoring › Alerts: `list()` returns what is firing NOW as `{ id, title?, severity?, summary?, labels?, annotations?, started_at?, url? }` (epoch ms; string maps), read live each time the tab asks and bounded at 15s. The host stamps `source` with your id; a throw is shown as your source's error beside everyone else's alerts. An alert that STARTS firing becomes a Start-task action item and a notification on its own (`builtin:alerts-watch`); on the tab the user ticks alerts and **Investigate** files and starts a task briefed with them. The Grafana source is the bundled one |
| `host.onAcceptReply(fn)` | what Accept does with one of YOUR `reply` items: `fn(item)` returns the task id the reply is being drafted in, or `null`. Start the agent and return. `task`, `review_pr` and `other` items take the host's own path (a task is created and started, a PR review spawned) |

Nothing is fetched for a contribution point unless some extension registered it: the client reads
each extension's `slots` and asks for a slot only when one is there, the board's pills are one call,
and a badge is a number on the extensions list it already holds. A board without such an extension
pays nothing.

## Pages

A page is a list of **blocks**; the client draws them with its own widgets, so a page looks native
on every platform and the extension never touches the client. Six kinds:

```js
{ type: "markdown", body: "# Title\nAny GFM, mermaid fences included." }
{ type: "list", items: [{ title, subtitle?, badge?, actions?: [action] }] }
{ type: "form", fields: [{ name, label, type?, value?, options? }], submit: action }
{ type: "actions", actions: [action] }
```

```js
{ type: "table", columns: ["Channel", "Unread"], rows: [["#ops", "3"], ["#eng", "0"]] }
{ type: "web", url: "https://vault.example.com/" }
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

Pages are live: call `host.changed()` from a job or an event handler and the open page redraws.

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

## Dependencies

A JavaScript extension's `package.json` beside the manifest is installed with `npm install
--omit=dev` on install and on update, with the npm beside the runner's Node (`$STACKBOARD_NODE`, else
`node` on PATH; Node 22.5 or later, for `node:sqlite`). Pure-JS packages are safe anywhere; a native
addon has to build against that Node. A Go extension's dependencies are its `go.mod`, fetched by its
build.

## What an extension is trusted with

Everything. It runs as you, in a process the host spawns, with the board's database file and the
host's API on loopback — the same trust as the code you chose to clone, and the same model Home
Assistant's custom integrations use. There is no sandbox. Install from sources you would run on your
own machine, because you are.

## Writing one in Go

Set `"runtime": "go"` and `main` becomes the Go package to build, relative to the extension (default
`.`):

```
my-extension/
├── stackboard-extension.json   // "runtime": "go"
├── go.mod
└── main.go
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

The SDK is its own module (`extension/` in this repo, the standard library only). On install and on
update the host runs `go build -o <extensions dir>/.bin/<id> ./<main>` in the clone — through your
login shell, so a host started from the app finds `go` where a terminal does — and again at start if
the binary is missing. So **the machine running the host needs the Go toolchain**
([go.dev/dl](https://go.dev/dl)); without it, or when the build fails, the install fails with the
build's error. The binary is spawned directly and speaks the runner's protocol, so everything above
holds; the names are Go's:

| JavaScript | Go |
|---|---|
| `host.id`, `host.dir`, `host.log` | `h.ID()`, `h.Dir()`, `h.Logf(format, args…)` |
| `host.config()`, `host.setConfig(patch)`, `host.settings()` | `h.Config()`, `h.SetConfig(patch) error` (a `nil` value removes a key), `h.Settings()` — copies, decoded from the host's pushes |
| `host.db` | `h.DBPath()` — open it with your own SQLite driver (WAL, a busy timeout) |
| `host.events.on` / `onAny` | `h.On(name, fn) (off func())`, `"*"` for every event |
| `host.changed()`, `host.api(path, init)` | `h.Changed()`, `h.API(ctx, method, path, body, out) error` (JSON both ways; non-2xx is an error) |
| `host.page`, `host.route` | `h.Page(id, render)`, `h.Route(method, path, fn)` — `fn(ctx, extension.Request{Method, Path, Query, Body})` |
| `host.check`, `host.job`, `host.tool` | `h.Check(id, label, run)`, `h.Job(id, name, schedule, run)`, `h.Tool(name, description, input, handler)` |
| `host.notify`, `host.clearNotify` | `h.Notify(extension.Notification{Title, Type, Once, TaskID, Fix})`, `h.ClearNotify(type, once)` |
| `host.httpError(code, msg)` | `extension.HTTPError(code, msg)`, returned from a route or `OnConfig` |
| `host.preset`, `host.onDisable`, `host.onConfig`, `host.mcpServer` | `h.Preset(p)`, `h.OnDisable(fn)`, `h.OnConfig(fn)`, `h.MCPServer(fn)` — a `nil` server is none |

Where Go differs:

- **stdout is the protocol.** `Run` points `os.Stdout` at stderr, so a stray `fmt.Println` lands in
  the host log; a child process you hand `os.Stdout` writes there too.
- **Calls run concurrently**, each on its own goroutine (JavaScript's `async` calls interleave the
  same way): guard your own state. An event listener runs on the protocol's read loop, in order — a
  settings push or an event is seen before whatever the host sends after it — so hand slow work to a
  goroutine.
- **A panic** in a route, page, check, tool or job answers that call as an error, as a JavaScript
  throw does; in `register` it is the load error on the extension's card, with its stack. A job id
  the host would refuse panics there.
- **There is no cleanup function**: the process is killed after the unload. `OnDisable` is for
  taking back what setup installed; the unload waits for it to return.
- **Not in the Go SDK yet**: `slot`, `cards`, `badge`, `outbound`, `proposeActionItems`,
  `onAcceptReply`, `alerts`, `oneshot`. An extension that needs one is JavaScript for now (or
  reaches the host's `/api/v2` through `h.API`).

Test it with `go test ./...` — the register function is plain Go, and the SDK's `Run` is the only
part that needs a host.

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
installed extension that contributes its presets through `host.preset` — content the host does not
otherwise have, additive, never a gate.
What they do NOT own is the board's vocabulary: `task.jira_key` is the card's key whether or not
Jira exists (`SB-n` without it), epics group by `jira_parent_key`, "mine" filters by
`jira_assignee_email`. A replacement issue tracker fills those columns from its own system through
`host.api("/api/v2/tasks", …)` and `host.events.on("task.column_changed", …)` for the outbound
half. A replacement chat or mail feed registers a page for its inbox, a tool for the agent's reply
path, and proposes action items through `POST /api/v2/action-items`.

## Developing one locally

`POST /api/v2/extensions/installs` takes an absolute path, so a working copy on disk installs
without a push: `git clone`s it, which is also why it needs at least one commit. Edit, commit,
then **Update** on the Extensions page pulls, rebuilds a Go one, and reloads it. The host logs
`[ext:<id>]` lines, and a `register` that throws (or returns an error) puts its reason on the
extension's card rather than taking the host down.
