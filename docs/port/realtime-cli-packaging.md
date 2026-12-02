# Port spec: realtime-cli-packaging

The porting spec for the StackBoard host's **event bus and its two SSE streams, the `/api/v2` API
kit, the `stackboard` CLI, the supervisors and the restart/boot path, the host bundle and its
installers, and the black-box test harness**. It also maps the **client split**: what in
`flutter_client/` reads host source, and what moves to the client repo.

Read this before you write any of: `internal/bus`, `internal/realtime`, `internal/api`,
`internal/server`, `internal/supervisor`, `internal/ledger`, `internal/cli`, `internal/bundle`.

"TS" below means the existing TypeScript/Next.js host. "Legacy child" means the TS host running
behind the Go front door during the strangler phase.

---

## 1. Files in scope

| Path | Lines | Role |
|---|---:|---|
| `lib/events.ts` | 505 | The typed process-wide bus: 54 event names + payload types, `on/once/off/emit/onAny`, a 64-listener leak warning. |
| `app/api/events/stream/route.ts` | 163 | `GET /api/events/stream`: legacy SSE, every bus event verbatim, `?pty=1` adds the PTY firehose, re-seeds `nag.state` per connection. |
| `app/api/v2/events/route.ts` | 117 | `GET /api/v2/events`: resource-typed SSE. One shared bus listener while ≥1 client is connected. |
| `lib/api_v2/events.ts` | 175 | Bus event → v2 frame mapping (`MAP`, a complete record). Task-vs-card resolution. Per-frame schema check. |
| `lib/api_v2/schemas/events.ts` | 117 | `eventResource` enum (26 resources) and `v2EventSchema`. |
| `lib/api_v2/index.ts` | 159 | The route wrapper `route({body, response, handler})`, `ApiError`, the error shape, status map. |
| `lib/api_v2/primitives.ts` | 86 | `epochMs`, `id`, `slug`, `bool` (0/1→boolean), `collection`, `pagedCollection`, `pageParams`, `page()`. |
| `lib/api_v2/schemas/*.ts` | 7,204 (30 files) | The per-group wire contract. The groups belong to their subsystems, but the **mechanism** (glob discovery, the drift checks, the Dart generator reading them) is this subsystem's. |
| `lib/v2/{base,client,hub}.mjs` + `.d.mts` | ~320 | Client half: `v2Get/Post/Patch/Put/Delete(path, schema)`, `V2Error`, `createHub` (ref-counted SSE fan-out). Now used only by tests and one presenter. |
| `cli/stackboard.mjs` | 3,723 | The whole CLI: notifications, tokens, tasks, workflow, server lifecycle, setup wizard, dev verbs, Flutter passthrough. |
| `test/cli-v2/{cli.test.mjs,normalize.mjs,golden/*.txt}` | ~600 + 10 goldens | CLI output pinned byte-for-byte against goldens. |
| `scripts/serve-with-log.mjs` | 235 | Production supervisor: tees logs, spawns `next start` behind the token-gate preload, crash-respawn, restart trigger, ledger `host` row. |
| `scripts/dev-with-log.mjs` | 284 | Dev supervisor: same, plus an RSS watchdog and a Turbopack cache prune at boot. |
| `app/api/restart/route.ts` | 96 | `POST /api/restart` (legacy, retained for `curl`). |
| `app/api/v2/host/restart/route.ts` | 82 | `POST /api/v2/host/restart` with `dry_run`. |
| `lib/platform/restart.mjs` (+`.d.mts`) | 117 | Restart trigger: `SIGUSR2` on POSIX, named pipe on win32. Pure resolver plus listen/request helpers. |
| `instrumentation.ts` | 37 | Next boot hook: scrubs Claude nesting env, then POSTs `/api/internal/restore` after 1.5 s. |
| `app/api/internal/restore/route.ts` | 143 | Boot wiring: installs every bus subscriber, re-attaches daemon PTYs, syncs keepers, loads extensions. Idempotent. |
| `lib/claude_nesting_env.mjs` | ~75 | The env-var list scrubbed at boot and on every PTY spawn. |
| `lib/process_ledger.mjs` | 120 | Per-process JSON records under `processes/`. Prunes dead records on read. |
| `lib/paths.mjs` | 86 | `logsDir`, `certsDir`, `processesDir`, `authTokensPath`, `binDir`. Bundle-vs-checkout sniff via `bundle.json`. |
| `lib/build_dir.mjs` | 179 | `claimBuild` (one `next build` per tree, as a ledger row), `pruneTurbopackCache` (8 GB ceiling), `stageBuildDir` (build beside `.next`, swap on success). |
| `lib/platform/binaries.mjs` (part) | ~110 of 408 | `listenerPids`, `anyListenerPids`, `freePort`. Used by the supervisors and the CLI. |
| `scripts/bundle-host.mjs` | 393 | Stages `dist/host/`: pinned Node (checksum-verified), production build, runtime tree, `npm ci --omit=dev`, native rebuild, MCP load check, `bundle.json`. |
| `scripts/package-macos.mjs` | 465 | `.dmg`: Flutter release build + host bundle in `Contents/Resources/host`, inside-out signing, notarize, staple. |
| `scripts/install-cli.sh` | 99 | Renders the launcher template into `/usr/local/bin/stackboard`. |
| `packaging/macos/{stackboard-launcher,install.sh,host.entitlements}` | ~110 | Launcher template, DMG installer (download + replace app), allow-jit entitlement for Node. |
| `packaging/windows/{StackBoard.wxs,stackboard.cmd}` | ~195 | MSI config (unbuilt) + launcher. |
| `packaging/README.md`, `packaging/windows-deps-allow.txt` | 167 + few | Pipeline index; Windows dependency exemptions (client). |
| `install.sh` | 300 | One-curl dev install: prerequisites, clone, `stackboard install`, `start`, `setup`, offer to build the app. |
| `scripts/https-proxy.mjs` | 213 | Adjacent: the LAN TLS proxy on :8443. The harness boots it. Stamps `x-stackboard-remote`. |
| `scripts/host-gate.mjs` + `lib/host_auth.mjs` | 210 | Adjacent: the token gate preloaded into the worker. The Go front door must enforce it (§6). |
| `scripts/gate.mjs`, `scripts/free-port.mjs` | 375 | Mirror gate for worktrees; port freeing before boot. |
| `test/helpers/host.mjs` | 637 | Boots ONE isolated host per test run (temp DB/settings/socket/worktrees/ports), on-disk ownership protocol. |
| `test/helpers/seed.mjs` | 220 | Primitives: repo, task, column move, direct-SQLite rows, a live PTY spawned over the daemon socket. |
| `test/helpers/fixtures.mjs` | 462 | `seedFullFixture()` and per-area helpers, mostly over `/api/v2`. |

**Total in scope: ~10,200 TS/JS lines**, plus 7,204 lines of zod schema that act as the shared contract.

---

## 2. HTTP surface

This subsystem owns five routes, the strangler catch-all and static `public/`. Every route sits
behind the token gate (§6, "gate").

| Route | Request / response | Notable behaviour |
|---|---|---|
| `GET /api/events/stream[?pty=1]` | No body. `text/event-stream`. Frames: `event: <bus event name>` + `data: <payload JSON verbatim>`. | First frame is `event: ping` / `data: {"ready":true}`. Second is `event: nag.state` with the current nag state (`getNagState()`). After that, every bus emit via `onAny`. `pty.data` is sent **only** with `?pty=1`. A `: heartbeat\n\n` comment every 25 s. Headers: `content-type: text/event-stream; charset=utf-8`, `cache-control: no-store`, `connection: keep-alive`, `x-accel-buffering: no`. Each payload is serialized once per emit and the string is shared across connections. Retained because the CLI's `notifications watch` reads it (the `notification.created` frames). |
| `GET /api/v2/events` | No body. Frames: `event: <resource>` + `data: <v2EventSchema JSON>` = `{resource, id, change, project_id, event, data}`. | Same `ping` handshake and 25 s heartbeat. **No** `nag.state` seed. One shared bus listener exists only while ≥1 client is connected. Each frame is mapped, schema-checked and serialized once, then fanned out. `pty.data` and `size.challenge` are never sent. One bus event may produce 2 frames (§6). No `id:` or `retry:` fields, no Last-Event-ID replay: a client reconnects and refetches (the Flutter client's `V2Resync`, 75 s idle timeout). |
| `POST /api/restart` | No body. `200 {ok:true, message:"restarting StackBoard — back in a few seconds"}`, or `409 {ok:false, error:"no supervisor in the process tree — …"}` (legacy error shape, a plain string). | Responds first, then fires the trigger after **250 ms**. `GET` answers **405** (the retired-routes test probes it), and a probe must never restart the host. |
| `POST /api/v2/host/restart` | Body `restartHostBody` = `{dry_run?: boolean = false}`. Response `restartHostSchema` = `{trigger: "signal"\|"channel", supervised: boolean, restarting: boolean}`. | `dry_run` or no supervisor: `restarting:false`, and no error (`supervised:false` is an answer, not an error). Otherwise the trigger fires 250 ms after the response. The test host must answer `supervised:true`. The CLI's `restart` uses this route. |
| `POST /api/internal/restore` | No body. `200 {ok:true}`. | Boot wiring, **idempotent**. TS `instrumentation.ts` calls it once on boot. The harness's `SeedRun` (`conformance/seed.go`) calls it after every fixture PTY spawn so the host adopts a daemon session it did not spawn (`ptyManager.reattachAll()`). Extensions are loaded last and awaited before the response. |
| `* /*` (strangler) | Anything not ported goes to the legacy child. | Reverse proxy with SSE flush (`FlushInterval: -1`), WebSocket upgrade passthrough (`/api/{runs,aux-sessions,manager,chats,terminals}/<id>/ws`), and `x-stackboard-remote` set to the real peer (§6). |
| `GET /<public file>` | Static files from `public/`: `sounds/`, `app-icons/`, `meet-content.js`, `icon-*.png`, `app.icns`, `index.html`, `docs.html`, `docs-assets/`. | Next serves `public/` at the root. `/` itself is a 404 ("the host serves the API only"). Serve with `http.FileServer` over an embedded FS, or from the bundle dir. |

**Routes the CLI calls**: other subsystems own them, but this one must keep them working.

- **v2:**
  - `GET/POST /api/v2/auth/tokens`, `DELETE /api/v2/auth/tokens/{id}`
  - `GET/PATCH /api/v2/notifications` (PATCH intents: `{read_id}`, `{read_all:true}`, `{unread_id}`)
  - `GET/POST /api/v2/tasks`, `GET/PATCH /api/v2/tasks/{id}` (`{column_id, column_reason?}`)
  - `POST /api/v2/tasks/{id}/start`, `POST /api/v2/tasks/{id}/queue` (`{message, inject_only}`)
  - `GET/POST /api/v2/tasks/{id}/decisions`, `GET /api/v2/tasks/{id}/ci`
  - `GET /api/v2/runs?task_id=&limit=1`, `GET /api/v2/runs/{id}`, `GET /api/v2/runs/{id}/question`
  - `POST /api/v2/repos`
  - `GET/PATCH /api/v2/settings`, `GET /api/v2/extensions`, `PATCH /api/v2/extensions/{id}`
  - `GET /api/v2/status[?refresh=1|<ids>]`: the liveness probe, and it never probes without `refresh`
  - `GET /api/v2/setup/presets`, `POST /api/v2/setup/presets/{id}/apply`, `POST /api/v2/setup/presets/{id}/repos`
  - `POST /api/v2/launchers/setup-token`, `POST /api/v2/jira/connection-test`, `POST /api/v2/slack/connection-test`
  - `POST /api/v2/host/restart`
- **Legacy terminal transport:**
  - `GET /api/events/stream`
  - `GET /api/runs/{id}/buffer[?format=text]` → `{data|text, running}`
  - `POST /api/runs/{id}/feedback` → `{data}` raw keystrokes
- **Non-API:** `GET /slack/start` (the setup wizard opens it in a browser).

The CLI sends the `x-stackboard-manager: $STACKBOARD_MANAGER_ID` header on every `api()` call. `apiSoft()` does not send it.

---

## 3. Data

**SQLite.** This subsystem owns no tables. Its reads and writes:

- `toV2Events` reads `task` (`id`, `orchestrator` JSON blob, `jira_parent_key`, `jira_key`) to resolve
  task vs card (through `getTask`/`listTasks`, owned by tasks-workspaces).
- The **test harness writes SQLite directly while the host runs**. The Go host must tolerate external
  writers: WAL, a busy timeout, and no cache that hides rows inserted behind its back.
  - `seed.mjs`: `UPDATE task SET claude_session_id`
  - `seed.mjs`: `INSERT INTO notification (task_id, type, title, action_item_id)`
  - `seed.mjs`: `INSERT INTO action_item (kind, title, source, source_ref)`
  - `seed.mjs`: `INSERT INTO agent_run (task_id, status)`
  - `fixtures.mjs`: orchestrator project rows, and reads `task` read-only

  The schema (`lib/db.ts`) must be byte-compatible.

**Settings (`~/.stackboard/settings.json`, through `/api/v2/settings`).**

- The legacy SSE route reads `notifications.*` through `getNagState()` for the per-connection
  `nag.state` seed.
- The CLI reads these over HTTP, never from the file:
  - `jira.email`, `jira.*`
  - `terminal.prompt_cache_ttl_sec`: `task show` computes `cacheExpired` client-side as
    `last_activity_s && ttl>0 && now_s - last >= ttl`
  - `slack.user_token`
  - `providers[].env` (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL`), `providers[].type`
  - `launchers[]` (`name`, `provider`, `waterfall`, `judge_only`), `default_launcher`, `launcher_roles`
  - `parent_dir`, `branch_prefix`, `setup.preset`, `mcp`, `skills`
- The `setup` wizard writes these with `PATCH /api/v2/settings`: `providers`, `parent_dir`,
  `branch_prefix`, `jira{enabled,host,email,api_token,project_key}`, `slack.user_token`, and the
  harness re-point patch.
- `install.sh` checks whether `$STACKBOARD_SETTINGS` (default `~/.stackboard/settings.json`) exists
  **before** first boot, to tell a first install from a re-run.

**Files on disk.**

| Path | Writer | Format / rule |
|---|---|---|
| `<logsDir>/{dev,prod}-YYYYMMDD-HHMMSS.log` | supervisors | Local-time stamp. Keep the 5 newest per prefix. Banners `=== next start … ===`. `stackboard logs` tails the newest of `dev\|prod\|build` and rolls over to a newer file. |
| `<logsDir>/build-<stamp>.log`, `bounce-<stamp>.log` | CLI | Keep 5 each. The bounce log is written with **synchronous** writes, including the exit-handler trailer `=== stackboard <verb> exited code=N at … ===`. |
| `<logsDir>/https-standalone.log` | CLI (`start --https`) | TLS proxy output. |
| `<processesDir>/<kind>-<pid>.json` | supervisors, CLI, PTY daemon, build lock | `{kind, pid, started_at(ms), …}`, written tmp+rename. `kind` ∈ `host` (`worker_pid, port, mode:"prod"\|"dev", root`), `pty_daemon`, `build` (`root, reason, worker_pid`), `bounce` (`verb`, heartbeat-rewritten every 2 s). A record is pruned on read when **all** of `pid`/`worker_pid` are dead. |
| `<dir of DB>/auth-tokens.json` | token routes / CLI `token` | `{tokens:[{id,name,hash(sha256 hex),created_at}]}`, mode 0600, tmp+rename. Fail **closed** on unreadable. |
| `bundle.json` (bundle root) | bundler | `{name:"stackboard-host", node, platform, arch, commit, builtAt, source, nodeBin:"bin/StackBoard Server", entry:"cli/stackboard.mjs"}`. Its presence switches `logsDir`/`certsDir` to `~/.stackboard/`. The client reads `nodeBin` + `entry`. |
| `~/.stackboard/cache/node-v*.tar.gz` | bundler | Downloaded Node runtime (obsolete in Go). |
| `~/.stackboard/flutter-run{,-sim}.pid`, `.vmservice` | CLI `show --dev` | Client tooling (moves to client repo). |
| `.next/`, `.next-build/`, `.next-old/`, `.next-test/` | CLI build, harness | Next-only. Obsolete after cutover. Kept for the legacy child. |

Path resolution (`lib/paths.mjs`), which Go must reproduce exactly:

- `logsDir(root)` = `$STACKBOARD_LOGS` ‖ `<writableRoot>/logs`
- `certsDir` = `$STACKBOARD_CERTS` ‖ `<writableRoot>/certs`
- `writableRoot` = `~/.stackboard` if `<root>/bundle.json` exists, else `root`
- `processesDir` = `$STACKBOARD_PROCESSES` ‖ `dirname($STACKBOARD_DB ‖ ~/.stackboard/db.sqlite)/processes`
- `authTokensPath` = `dirname(DB)/auth-tokens.json`
- `binDir` = `dirname(DB)/bin`

**Env vars read in scope.**

- **Host and supervisors:**
  - Ports: `PORT` (8442), `HTTPS_PORT` (8443), `TARGET_PORT`
  - Paths: `STACKBOARD_LOGS`, `STACKBOARD_CERTS`, `STACKBOARD_PROCESSES`, `STACKBOARD_DB`
  - Legacy-only: `STACKBOARD_NEXT_RSS_LIMIT_MB` (14336; 0 disables), `STACKBOARD_TURBOPACK_CACHE_LIMIT_MB` (8192; 0 disables), `NEXT_DIST_DIR`
- **CLI:**
  - Connection: `STACKBOARD_URL`, `--url`
  - Session identity: `STACKBOARD_MANAGER_ID`, `STACKBOARD_INJECT_ONLY`
  - Output: `NO_COLOR`
  - `HOME`/`USERPROFILE`/`LOCALAPPDATA` (client app lookup)
  - `SESSION_ENV_KEYS`: stripped from the supervisor's env when the CLI starts a host from inside a session
- **Harness isolation** (§9): every `STACKBOARD_*` override must be honoured identically.

---

## 4. Background work

**In-process timers.**

| What | Where | Cadence |
|---|---|---|
| SSE heartbeat | both stream routes | 25 s per connection (`: heartbeat\n\n`) |
| Boot restore call | `instrumentation.ts` | once, 1.5 s after boot (`POST 127.0.0.1:$PORT/api/internal/restore`) |
| Meeting-task sweep | restore → `sweepMeetingTasks` | once, 45 s after restore |
| RSS watchdog (dev supervisor) | `dev-with-log.mjs` | 30 s; recycle after 2 consecutive reads over the limit. **Drop in Go.** Keep it only for a legacy `next dev` child. |
| Crash-respawn window | both supervisors | ≤3 unexpected deaths in 60 s, then give up |
| SIGKILL escalation | supervisors, CLI stop | 8 s after SIGTERM (supervisor). CLI: 6 s grace + 4 s kill. |
| Bounce heartbeat | CLI `bouncing()` | rewrite the ledger row every 2 s |
| `notifications watch` reconnect | CLI | 2 s after the stream closes or errors |
| `logs` rollover poll | CLI | 1 s |

**What restore wires** (the order is load-bearing, §6). Each step names the subsystem that owns the
function.

1. `pruneLegacySettingsFromDisk` (core-data)
2. `startConcurrencySampler` (agent-driver)
3. `pruneMissingRepos` (tasks-workspaces)
4. `installBuiltInTransitions` (github-outbound)
5. `installAutoStart` (agent-driver)
6. `installFlowEngine` (orchestrator-flows)
7. `installOrchestratorDispatch`, then `installOrchestratorMonitor` (orchestrator-flows)
8. `installMessageQueue` (agent-driver)
9. `installWaterfallFailover` (agent-driver)
10. `installNotifications` (agent-driver)
11. `setTimeout(sweepMeetingTasks, 45 s)` (google-monitoring-extensions)
12. Keychain login check → `createNotification(KEYCHAIN_ALERT)` on darwin when `sessionsNeedStoredLogin()`
13. `installTerminalWebSocket` (pty-terminals)
14. `startPollerOnce` (github-outbound)
15. `warmGhAccounts` (github-outbound)
16. `ptyManager.reattachAll()`, then for each task with `queued_messages` → `rearmStrandedQueueFlush`, then for each orchestrator project → `syncKeeperTask` (pty-terminals / agent-driver / orchestrator-flows)
17. `auxManager.reattachAll()` (pty-terminals)
18. `await loadExtensions()`, last (google-monitoring-extensions)

**Bus.** This subsystem *is* the bus. Below are the event names (54 in `StackboardEvents`), who emits each, and who subscribes
in-process. The SSE routes subscribe to everything through `onAny`, and so does `lib/extensions.ts`,
for its `host.on`.

| Event | Emitted by | In-process subscribers | v2 resource |
|---|---|---|---|
| `pr.merged` | poller | built_in_transitions, flow_engine, notifications, orchestrator_dispatch | `pr` (id = url) |
| `ci.failed_on_pr` | poller | flow_engine, notifications | `pr` (prUrl) |
| `pr.review_received` | poller | flow_engine | `pr` |
| `pr.merge_blocked` | poller | flow_engine | `pr` |
| `task.column_changed` `{taskId,column,from}` | tasks | notifications, orchestrator_dispatch | `task`\|`card` |
| `task.judge_updated`, `task.session_renamed`, `task.queue_changed{messages}`, `task.pastebin_changed{content}`, `task.background_tasks_changed`, `task.subagents_changed`, `task.queue_flushing{fireAt}` | tasks, message_queue, background_tasks, subagents | — | `task`\|`card` |
| `task.changed` | v2 task routes, jira*, launcher_swap, orchestrator, tasks | — | `task`\|`card` |
| `task.deleted` | tasks | — | `task`, change `deleted` |
| `folder.changed` | tasks | — | `folder` (null id) |
| `ci.snapshot_changed` `{taskId,kind,url}` | poller, tasks | — | `task`\|`card`, **plus** `pr` when `kind==="pr"` |
| `manager.decision`, `manager.decisions_cleared`, `manager.decisions_changed`, `manager.task_active` | manager_decisions, manager | — | `task`\|`card` |
| `manager.assigned` | manager | auto_start | `manager_session` (managerId) |
| `manager.pool_changed` | manager | — | `manager_session` (null) |
| `run.lifecycle` | pty, agent-hooks route | ws_terminal | `run` |
| `run.idle`, `run.compacted` | agent-hooks route | message_queue (idle), meet (compacted) | `run` |
| `run.meta_changed` | cache_expiry | — | `run` |
| `run.composer_changed`, `run.input_locked` | pty | message_queue, ws_terminal | `run` |
| `oneshot_run.created` | oneshot_log | notifications | `oneshot_run`, change `created` |
| `extension.changed` | extensions | — | `extension` |
| `aux.activity_changed` | aux_sessions | — | `aux_session` |
| `chat.changed` | chat | — | `chat` |
| `notification.created` | notifications | flow_engine | `notification`, change `created` |
| `notification.resurfaced` | notifications | — | `notification` |
| `notification.resolved`, `notification.read` | notifications, auto_start | — | `notification` (null) |
| `notification.silenced`, `nag.state` | notifications | — | `nag` (null) |
| `scheduled.changed` | scheduled | — | `scheduled` |
| `slack.queue_changed` | slack_activity | — | `slack_queue` |
| `pr_comment.queue_changed` | pr_comment_queue | — | `pr_comment_queue` |
| `jira_update.queue_changed` | jira_update_queue | — | `jira_update` (id = taskId) |
| `gmail.changed`, `gmail.queue_changed` | gmail, gmail_queue | — | `gmail`, `gmail_queue` |
| `action_item.changed` | notifications | — | `action_item` |
| `priority.changed` | priority | — | `priority` |
| `people.changed` | people_summary | — | `people` |
| `stats.dirty` | stats | — | `stats` |
| `usage.changed` | usage_snapshot | launcher_swap | `usage` |
| `status.changed` | status_checks | — | `status` (id = probe) |
| `meet.changed` | meet | — | `meet` |
| `auth.requests_changed` | sign_in_requests | — | `sign_in_request` |
| `pty.data` `{runId,data,offset}` | pty | ws_terminal | **none** (legacy stream with `?pty=1` only) |
| `size.challenge` | pty | — | **none** |

Payload casing is mixed and must be reproduced verbatim:

- Most payloads are camelCase (`taskId`).
- `notification.created` mixes snake_case and camelCase: `task_id`, `run_id`, `created_at` (unix
  **seconds**, straight from the row), `read_at`, `action_item_id`, but `orchestratorProjectId`,
  `toastSilent`, `toastSound`.
- The v2 frame's `data` carries the bus payload **verbatim**. So `data` keeps DB units (seconds),
  while the resource bodies use epoch ms.

---

## 5. External processes and APIs

**Supervisors.**

- **Worker spawn:**
  `node --import file://<root>/scripts/host-gate.mjs <root>/node_modules/next/dist/bin/next start -p $PORT [argv…]`.
  Dev uses `next dev`. `cwd` is the root, `env` is `process.env`, stdout and stderr are piped and teed.
- **RSS read (dev only):** `pgrep -P <child>`, then `ps -o rss= -p <pid>`.
- **`freePort`:** `lsof -ti :<port> -sTCP:LISTEN`, then SIGKILL each pid. On win32:
  `powershell.exe -NoProfile -NonInteractive -Command "(Get-NetTCPConnection -LocalPort <p> -State Listen -ErrorAction SilentlyContinue).OwningProcess"`.

**Restart routes** (POSIX). Walk up to 6 ancestors with `ps -o command= -p <pid>` and
`ps -o ppid= -p <pid>` until a command line contains `with-log.mjs`, then `kill -USR2 <supervisor>`.
On win32, connect to `\\.\pipe\stackboard-restart-<PORT>` and write `restart`.

**CLI.**

| Spawned | Argv shape | When |
|---|---|---|
| itself under nvm Node | `<~/.nvm/versions/node/vX/bin/node> <argv…>` | Odd or mismatched Node major. Obsolete in Go. |
| supervisor | `node scripts/{serve,dev}-with-log.mjs`, detached, stdio ignored, env minus `SESSION_ENV_KEYS`, `PORT` set | `start` |
| TLS proxy | `node scripts/https-proxy.mjs`, detached, output → `https-standalone.log` | `start --https`, or when it was up before a bounce |
| `next build` | `node node_modules/next/dist/bin/next build`, env `NEXT_DIST_DIR=.next-build` | `start`/`restart`/`update`/`rebuild` when stale or `--build` |
| `pgrep` | `pgrep -f with-log.mjs`, `pgrep -f pty-daemon.mjs`, `pgrep -f https-proxy.mjs`, `pgrep -f serve-with-log.mjs`, `pgrep -P <pid>` | supervisor and stale-tree discovery |
| `lsof` / powershell | listener probes (any port, or this port) | scoping supervisors to "ours" |
| `tail` | `tail -n N [-F] <log>` | `logs` |
| `git` | `git -C <root> rev-parse HEAD`, `git -C <root> pull --ff-only`, `git rev-parse --show-toplevel`, `git config --global user.email` | `update`, dev verbs, `setup` |
| `npm` (beside the CLI's node) | `npm install`, PATH prefixed with node's bin dir | `install`, `update` |
| python | `<python3> -c 'import PIL, numpy, scipy'`, `<python3> -m pip install [--user] pillow numpy scipy` | `install` (icon splitter deps) |
| `xcodebuild`, `sudo xcode-select --switch`, `sudo xcodebuild -runFirstLaunch` / `-license accept` | | `install` on macOS (client toolchain, which moves to the client repo) |
| `curl -fL`, `shasum -a 256`, `unzip -q` | Flutter SDK download, pinned sha256 | `install` (moves to client) |
| `flutter` | `pub get`, `build macos --release\|--debug`, `run -d <dev> --pid-file …`, `test …`, passthrough | `show`, `flutter` (move to client) |
| `xcrun simctl`, `osascript -e 'quit app "StackBoard"'`, `pkill -f StackBoard.app/Contents/MacOS/StackBoard`, `open -a <app>` | | `show` (move to client) |
| `rsync -a --delete <dist>/ <root>/` | | `rebuild` of an installed bundle |
| `bash scripts/flutter-gate.sh`, `bash scripts/check-*.sh`, `bash scripts/ios-release.sh` | | dev verbs (move to client) |
| `node scripts/{gate,bundle-host,package-macos}.mjs`, `node --test …`, `tsc --noEmit` | | dev verbs |
| `gh api user` | | `setup` identity defaults |
| `open` / `xdg-open <url>` | | `setup` (Slack connect page) |

**Bundler** (`bundle-host.mjs`).

- `fetch https://nodejs.org/dist/latest-v<major>.x/SHASUMS256.txt` and the tarball, sha256-verified.
- `tar -xzf`.
- `<bundled node> <npm-cli.js> ci --omit=dev`.
- `npm rebuild better-sqlite3` with `npm_config_build_from_source=true`, `bin/` first on PATH.
- Load check: `<node> mcp-servers/agent-state/*.mjs` with stdin closed. Exit 0 means it loaded.
- `git rev-parse HEAD`.

**Packaging**:

- `codesign` (inside-out, Mach-O found by magic bytes)
- `hdiutil`
- `xcrun notarytool submit --wait`
- `xcrun stapler staple`
- `spctl -a -vvv`

**`install.sh`**:

- Tools: `git`, `gh auth status`, `gh auth token`
- Clone: over SSH, falling back to token HTTPS with `gh auth git-credential` as this clone's credential helper
- Node via the nvm installer script
- Optional: `brew install jq`; `xcodebuild -version`
- Harness check: `command -v claude|codex|agy|pi` (at least one is required)

**Remote APIs called from scope.**

- The CLI's setup wizard can verify against:
  - an Anthropic-compatible `GET <base>/v1/models`, sending `x-api-key` and `anthropic-version: 2023-06-01`
  - an optional LLM gateway's `GET <base>/api/governance/virtual-keys/quota`, sending the `x-bf-vk` header
- The bundler calls `nodejs.org`.
- The installer calls `raw.githubusercontent.com` (nvm, its own bootstrap), GitHub releases (DMG),
  and `storage.googleapis.com` (Flutter SDK).

---

## 6. Invariants and traps the Go port MUST preserve

Each bullet ends with its source in brackets: CLAUDE.md, a section of `docs/claude-notes.md`
(*notes §…*), a source-file comment, or a test.

### Bus and SSE

- **One process-wide bus.** TS caches it on `globalThis` so dev HMR cannot fork it. Go uses a package
  singleton. [CLAUDE.md "globalThis-cached singletons (do not break)"]
- **Emit is synchronous**: typed listeners run inline before `emit` returns, in registration order,
  then the `onAny` listeners. A throwing `onAny` listener is swallowed. In Node, a throwing *typed*
  listener propagates out of `emit` and skips the listeners after it. Go should `recover` per
  listener (strictly safer) but keep the synchronous, ordered delivery: some emitters read state
  right after emitting. [`lib/events.ts`]
- **The v2 mapping is a COMPLETE record of bus events.** "A new bus event won't compile until it picks
  a stream." In Go, generate the event list and the mapping from one table, with a test that fails
  when an event has no row. `null` (not on the stream) is an explicit decision. [CLAUDE.md
  "Realtime"; `lib/api_v2/events.ts`]
- **PTY output is deliberately absent from `/api/v2/events`** (`pty.data`, `size.challenge` → no
  frame). It rides the terminal WebSocket, which carries the all-time byte `offset` a client needs to
  splice a reconnect. [notes §Realtime; test `events-v2` "leaves PTY output to the terminal
  WebSocket"]
- **The legacy stream excludes `pty.data` unless `?pty=1`.** [`events/stream/route.ts`]
- **The legacy stream sends `nag.state` once on every (re)connection.** Without it, a stop emitted
  while a client was reconnecting is lost and the nag sound loops forever. [`events/stream/route.ts`]
- **Both streams open with `event: ping` / `{"ready":true}`. Heartbeat comment every 25 s.** The
  Flutter client treats 75 s of silence as dead, so do not lengthen the heartbeat. [route files;
  `flutter_client/lib/api/events.dart`]
- **Disconnect cleanup is idempotent and runs on both cancel and abort.** Otherwise the `onAny`
  listener leaks on every disconnect and emits fan out to dead handlers. Warn when wildcard listeners
  exceed 64. In Go, unsubscribe on `r.Context().Done()` with a `sync.Once`. [route comments,
  `ANY_LISTENERS_MAX`]
- **Serialize once per emit and share the bytes across connections** (it matters for `pty.data`). The
  v2 route maps, validates and serializes once per emit, not once per client. [both routes]
- **A v2 frame that fails `v2EventSchema` is dropped and logged, never shipped and never thrown into
  the bus.** [`lib/api_v2/events.ts` `toV2Events`]
- **A card is a task on the bus.** A task whose `orchestrator` JSON has `kind:"child"` and a
  `jira_parent_key` naming an existing epic becomes `resource:"card"` with `project_id = epic.id`. An
  orphaned card reads as `task`. `task.deleted` always reads as `task` with `change:"deleted"`,
  because the row is gone. [`lib/api_v2/events.ts`; test "names an orchestrator card a card"]
- **`ci.snapshot_changed` with `kind:"pr"` produces TWO frames: `task` and `pr` (id = url).** Without
  the `pr` frame, a PR opened while a client runs never shows its chip until the client restarts.
  [same; test "fans a newly recorded PR out as BOTH"]
- **Payloads keep their exact JSON keys and units** (camelCase vs snake_case, seconds in bus
  payloads). Flutter patches in place from `data` for `task.queue_changed`,
  `manager.decisions_changed` and `notification.created`. [`docs/api_v2/events.md`]
- **Slow clients.** Node's `ReadableStream` buffers without bound. Go must not block the bus on a
  slow socket: use a bounded per-client channel and **close** the client when it overflows. Both
  clients recover: the v2 client resyncs, and the legacy terminal path refetches the buffer on an
  offset gap. (New Go behaviour; document it.)

### The `/api/v2` kit

- **One error shape:** `{"error":{"code","message","details"?}}`. Codes are a closed set:
  `invalid_request` 400, `unauthorized` 401 (gate only), `not_found` 404, `conflict` 409,
  `internal` 500. Anything not an `ApiError` becomes `internal` with the error's message.
  [`lib/api_v2/index.ts`]
- **Request bodies are validated exactly like responses.**
  - An absent or blank body reads as `{}`.
  - Unparseable JSON → 400 `"request body is not valid JSON"`.
  - A schema miss → 400 `"request body failed validation"` with
    `details: [{path:"a.b.0", message}]`.
  - Tests assert `details` is an array and that `details.some(d => d.path === "title")`. Paths are
    dot-joined, and array indices are numbers rendered as strings. Message text is free.
  [`index.ts`; tests in tasks/repos/runs/slack/config]
- **A response that fails its declared schema is a 500** `"response failed its declared schema"`,
  with the issues in `details`. The payload is never shipped. [`index.ts`]
- **The parse OUTPUT ships.** Schema defaults are filled in, `bool` turns 0/1 into true/false, and
  **unknown keys are stripped** (zod objects strip by default). In Go:
  - `.optional()` means a pointer with `omitempty`.
  - Required and nullable fields are emitted always, with **no** `omitempty`, so `0`, `false` and
    `""` still serialize.
  - Never rely on `omitempty` for a required field.
- **Every timestamp on the v2 wire is integer epoch MILLISECONDS**, never a formatted string, and no
  field is named for its display. These are the presentation checks. SQLite stores seconds; convert
  in presenters. [`primitives.ts`; `test/api-v2/conventions.test.mjs`]
- **Collections:** bounded ones are `{items:[…]}`. Paged ones are `{items, next_cursor: string|null}`
  with `limit` coerced 1..500 (default 100) and an opaque cursor. Fetch `limit+1` rows to know
  whether there is a next page. [`primitives.ts`]
- **A switched-off extension's routes are not there at all.** `apiWithdrawn(pathname)` → 404
  `"<path> not found"` before the handler runs. This must run inside the Go route wrapper.
  [`index.ts` → `lib/extensions.ts`]
- **Schemas live one file per group and are found by GLOB, with no shared index.** Keep one Go file
  per group, and generate the route manifest. [notes §api_v2]
- **Non-JSON exceptions exist:**
  - `GET /api/v2/events` (SSE)
  - `GET /api/v2/files/{id}/content` (bytes)
  - `GET /api/v2/meet/script` (JavaScript, plus an `OPTIONS` preflight)
  - `/api/v2/extensions/{id}/routes/[...path]` (extension passthrough, all methods)

  The wrapper needs a raw-handler escape hatch for these.
- **Client half:** a schema miss THROWS `V2Error("invalid_response")`, never an empty resolve. The
  server code is preserved. `network` means no answer at all. A non-v2 error body becomes `internal`
  with the status. [notes §v2; `lib/v2/client.mjs`; test `v2/client`]

### Server shell, gate and strangler

- **The token gate wraps the server before its first request**: no boot window in which a LAN request
  walks in. It wraps WebSocket upgrades too. In Go this is a middleware on the front door, so the
  boot window disappears. [`scripts/host-gate.mjs`]
- **Loopback or one of this machine's own interface addresses (re-read every 10 s) needs no token.
  Anything else needs `Authorization: Bearer <token>`, compared as sha256 with a constant-time
  compare against `auth-tokens.json`.** A missing or unreadable file means no tokens: fail closed.
  - PUBLIC routes:
    - `GET /api/v2/auth/hello`
    - `POST /api/v2/auth/requests`
    - `GET /api/v2/auth/requests/{[A-Za-z0-9_-]+}`
    - `GET /api/lan-https/cert`
  - The match is anchored and segment-exact.
  - A denied request gets 401 with `www-authenticate: Bearer` and the v2 error body. A denied
    upgrade gets a raw `HTTP/1.1 401 Unauthorized`.
  [`lib/host_auth.mjs`]
- **`x-forwarded-for` is spoofable and never read.** `x-stackboard-remote` is believed **only** from
  a loopback peer. The gate stamps `x-stackboard-client` on every request it admits, overwriting any
  inbound value. [CLAUDE.md; `host_auth.mjs`]
- **STRANGLER TRAP: proxying to the legacy child from loopback makes every LAN request look local to
  the TS gate.**
  - The Go proxy must apply the gate itself.
  - It must then **overwrite** `x-stackboard-remote` with the real peer address on every proxied
    request and WebSocket upgrade, deleting any inbound value.
  - It must bind the legacy child to `127.0.0.1` only (`next start -H 127.0.0.1`).
  - The `:8443` TLS proxy already does the same stamping. Its peer is loopback, so Go must pass
    *its* `x-stackboard-remote` through rather than replace it with `127.0.0.1`.
- **STRANGLER TRAP: the TS host bakes `PORT` into URLs it hands out**, and most of them reach
  processes that outlive it:
  - hook base URL (`lib/pty.ts`: `STACKBOARD_HOOK_URL ?? http://localhost:$PORT`)
  - Gmail OAuth redirect (`lib/gmail.ts`)
  - the SSH reverse tunnel (`lib/ssh.ts`)
  - extension host URL (`lib/extensions.ts`)
  - LAN cert URL (`lib/lanHttps.ts`)
  - the boot self-call (`instrumentation.ts`)

  So the legacy child runs with **`PORT=<public port>`** (every self-URL names Go's front door) and
  **binds `-p <legacy port>`**. That means spawning `next start` directly rather than through
  `serve-with-log.mjs`, which uses `PORT` for both. Set `STACKBOARD_HOOK_URL` explicitly too.
  `ws_terminal.findHttpServer` prefers the server on `PORT` and falls back to the first listening
  server, which is acceptable because there is only one.
- **The strangler proxy must stream.** Use `httputil.ReverseProxy` with `FlushInterval: -1` (it also
  flushes `text/event-stream` and unknown-length bodies on its own). Upgrades pass through. Use the
  `Rewrite` hook, not `Director`.
- **Unknown path → 404; a known path with the wrong method → 405.** Go 1.22 `ServeMux` method patterns
  give the 405 and `Allow` header. Unported paths fall through to the legacy child, which answers its
  own 404/405. [`test/api-v2/retired-routes.test.mjs`]
- **Scrub the Claude nesting env at boot**: delete `CLAUDECODE`, `CLAUDE_CODE_CHILD_SESSION`,
  `CLAUDE_CODE_SESSION_ID`, `CLAUDE_CODE_ENTRYPOINT`, `CLAUDE_CODE_SSE_PORT`, `CLAUDE_JOB_DIR`, and
  delete `AWS_PROFILE`/`AWS_REGION` **only when empty**. Inherited markers make every spawned
  `claude` think it is a nested child and never persist its transcript, which silently breaks
  resume. The PTY daemon strips the same list on every spawn. Keep **one** list. [`instrumentation.ts`,
  `lib/claude_nesting_env.mjs`; test `claude-nesting-env`]
- **A restart never auto-resumes conversations.** Restore *re-attaches* to live daemon PTYs; every
  `claude --resume` is an explicit user action, and pre-restart sessions show as dormant Resume
  entries. [CLAUDE.md runtime model]
- **Restore order:**
  - Every bus subscriber is installed **before** the poller's first diff, so its first events are
    heard.
  - Keepers are synced **after** `reattachAll`. Syncing before it spawns a duplicate keeper for every
    survivor.
  - Extensions load **last** and are awaited, so subscribers are wired before an extension's
    `register(host)`. A broken extension is its own row's `error`, never a failed boot.
  - The meeting sweep waits 45 s, so a call still in progress re-registers first.
  - Restore is idempotent, and is called repeatedly by tests.

  [`internal/restore/route.ts`]
- **Keychain guard:** on darwin, if this process cannot read the Claude Code keychain login and
  `sessionsNeedStoredLogin()`, file the `KEYCHAIN_ALERT` notification. The security context is
  inherited at spawn, so a Go binary started outside a login session has the same problem. [restore
  route; test `launcher-auth` greps the guard]

### Supervisor and restart

- **Respond first, signal after a 250 ms flush.** [both restart routes]
- **The trigger is `SIGUSR2` on POSIX, NOT `SIGHUP`**, because SIGHUP fires on terminal hangup and must
  still exit. On win32 it is the named pipe `\\.\pipe\stackboard-restart-<port>` (namespaced by
  port). The message must be exactly `restart` (trimmed), so a stray connection never bounces the
  host. A supervisor that cannot listen must still supervise. Platform decisions are pure functions
  taking the platform as an argument. In Go use build tags or a `goos` parameter, testable on macOS.
  [`lib/platform/restart.mjs`; test `platform/restart`]
- **SIGKILL 8 s after SIGTERM, guarded on "still running"**, never on a `killed` flag. A worker wedged
  on an open SSE stream releases the port but never exits. Without escalation the supervisor waits
  forever and survives `stop` as a headless zombie whose poller and dispatch duel with the next host.
  [supervisor comments]
- **Respawn on unexpected death, at most 3 in 60 s, then exit loudly.** An agent's
  `pkill -f next-server` once matched the host and silently dropped every hook until a manual
  restart. [supervisor comments]
- **Free the port before respawn**, because a dying worker can still hold it. [supervisors]
- **The SUPERVISOR is the host's identity.** The ledger `host` row has `pid` = supervisor and
  `worker_pid` following every respawn. `stop` signals the supervisor, and a host is signalled
  through its supervisor alone while it lives: signalling the worker too races `userQuit` and reads
  as a crash to respawn. [notes §process_ledger]
- **The PTY daemon is never a child of the restart.** `restart` and `stop` never touch it. The CLI's
  `processTree` must never descend into it: a `stop` right after a `start` once SIGKILLed every live
  session because the daemon's ppid was still the worker. [notes §PTY daemon; CLI `processTree`]
- **A prod supervisor refuses to start without a production build.** Obsolete for the Go worker; it
  still applies to the legacy child. [`serve-with-log.mjs`]

### CLI

- **The CLI drives the host over HTTP only and never touches SQLite.** Every call is `/api/v2` except
  the three terminal-transport routes. [CLAUDE.md "Commands"]
- **Output is byte-for-byte the goldens** (`test/cli-v2/golden/*.txt`, normalized for ids, relative
  times and temp paths), and `--help` pins the whole command surface.
  - New server subcommands (`serve`, `pty-daemon`, `mcp`, `hook`, `https-proxy`) **must be hidden
    from help**, or the golden breaks.
  - JS measures in UTF-16 code units (`truncate`, `padEnd`, the `…` and `—` glyphs). Use
    UTF-16/rune width, never byte length.
  - `help` width is `min(max(columns||80, 60), 100)`. Non-TTY means 80.
  - Colour is off when stdout is not a TTY or `NO_COLOR` is set.
  [`test/cli-v2/cli.test.mjs`]
- **Manager semantics.** Forward `x-stackboard-manager: $STACKBOARD_MANAGER_ID`.
  `STACKBOARD_INJECT_ONLY` or `--inject-only` pastes unsent. `task status` refuses `in_progress`,
  `done` and `backlog`. [cli-v2 Manager tests]
- **`--json` shapes:**
  - `task show` → `{task, latestRun, cacheExpired}`, with timestamps converted back to unix seconds
    and `judge_enabled` re-encoded as 0/1/2 from `judge_mode`.
  - `task list --json` → `{count, scope, filter:{column, doneSinceSec}, tasks:[lean projection]}`.
  - `notifications list --json` → `{notifications, unread}`.
  - The `inject` ack carries `injected:true` only when the paste landed.

  Pretty-print with 2-space indent and no HTML escaping (`SetEscapeHTML(false)`). [cli-v2 JSON tests]
- **`restart` returns only once the host has gone DOWN and answers AGAIN** (`waitForRecycle`: 12 s
  cap for down, 60 s for up). It holds its `bounce` ledger row throughout. A client launched into a
  row-less gap starts its own bundle, which displaces this host. That happened: a two-week-old bundle
  took the port. If the Go front door stays up while only the worker recycles, "down" is never
  observed. Give the CLI a boot identity to wait on instead, for example an
  `X-Stackboard-Boot` response header. [CLAUDE.md runtime model; CLI]
- **The bounce row is `processes/bounce-<pid>.json` with `{kind:"bounce", pid, started_at(ms), verb}`,
  rewritten every 2 s.** The client ignores a row older than 10 s. The bounce log is written with
  synchronous writes, including from the exit path. stdout/stderr EPIPE must not abort the bounce:
  a client that spawned the CLI and closed the pipe must not leave the host stopped. [notes
  §process_ledger; test `bounce-ledger`; `teeBounceLog`]
- **Staleness must persist before a supervisor is reaped.** Re-probe every 2 s for 20 s, and reap
  only a pid that stayed portless the whole time. A `restart` fired into another restart's recycle
  window once reaped the live supervisor. [CLI `cmdStart`; test `cli-dev-commands`]
- **Supervisor discovery is scoped to the process tree holding THIS port.** The test harness runs a
  supervisor from the same tree on another port, and a bare `pgrep` took it for the live one
  ("dev→prod" detours, killing the suite's host). In Go, prefer the ledger: a `host` row whose
  `port` matches. [CLI `supervisorPids`]
- **Port-free is not process-death.** Wait for the pids to be gone, SIGKILL stragglers, *then* wait
  for the port. [CLI `waitPidsGone`]
- **A bounce restores the TLS proxy it took down** (`httpsProxyWasUp`). The Slack OAuth redirect is
  pinned to `https://localhost:8443`. [CLI]
- **`stackboard test` inside a card worktree runs the mirrored gate.** Running the suite in place
  SIGTERMs the session about 20 s in. [CLAUDE.md; CLI `cmdDev`]
- **`flutter`, `bundle`, `package` and `ios-release` take raw argv past the verb**, because the flag
  parser swallowed their own flags. [CLI]
- **`help` hides entries tagged with an extension the host reports `enabled:false`.** An unknown or
  unreachable host means everything is on, with a 2 s timeout, so `help` works with the server down.
  [CLI `offExtensions`]
- **`task list` scopes to "mine"**, i.e. `jira.email`, unless `--all`. With Jira off it shows all,
  silently. [CLI]
- **`task answer` drives the TUI with timed keystrokes**: 150 ms between keys, 280 ms around typed
  text, arrows `ESC[A`/`ESC[B`, Tab to advance, CR to submit. [CLI `cmdTaskAnswer`]

### Build, bundle, packaging

- **One build at a time per tree.** The lock is a ledger row, so a SIGKILLed build leaves no stale lock.
  - The live build dir is never written into: build beside it and swap on success.
  - Turbopack cache ceiling: 8 GB.
  - All three still apply to the **legacy child** during the strangler and die with it.
  - **Go analogue:** build the new binary to a temp path and `rename` it over the old one. **Never
    write into a running Mach-O's inode on macOS**: the kernel kills a signed process whose pages
    change. On Windows, rename the running `.exe` aside first.
  [notes §"One next build", §"Turbopack's persistent cache ceiling", §"stackboard start runs the
  production build"]
- **An installed bundle is code-signed and never written into at runtime.** With `bundle.json`
  present, logs and certs go under `~/.stackboard/`. The ledger sits **beside the DB**, never under
  the writable root, so a bundle host and a checkout host sharing one DB see each other.
  [notes §paths.mjs, §process_ledger]
- **The bundle refuses to ship if a staged MCP server fails to load.** A broken stdio server silently
  strips every session of its StackBoard tools while the board looks healthy. Go equivalent: run
  `stackboard mcp` with stdin closed and expect exit 0, as a stage gate. [`bundle-host.mjs`
  `verifyMcpServers`]
- **No symlink in the bundle may point outside it**, because codesign refuses. Exclude
  non-production subtrees: shipping dev output tripled the app to 3 GB. [`bundle-host.mjs`
  `selfContain`]
- **The launcher names the bundled binary by absolute path and never resolves an interpreter from
  `PATH`.** Placeholders are single-quoted and shell-escaped. `exec … "$@"`. [`packaging/macos/stackboard-launcher`;
  test `cli-install`]
- **An update stops the old host before replacing the app.** The client is generated from the host's
  schemas, so an old host must not serve a new app. [`packaging/macos/install.sh`]
- **The macOS app is not sandboxed**: a sandboxed process cannot spawn the host. [CLAUDE.md]

### Harness

- **A test run never touches `~/.stackboard`.** Every path is redirected by env, and the worktrees
  root matters most: `gcOrphanWorktrees` reconciles that root against the host's (empty) DB, so a
  harness pointed at the real root deletes live checkouts. Go must honour every override listed in
  §9. [CLAUDE.md; `conformance/host.go`, once `test/helpers/host.mjs`]
- **Ready means migrated.** Readiness polls the DB-backed `GET /api/v2/tasks` until it answers 200,
  never a sleep, because seeds open the DB file directly. [`host.mjs` `httpReady`]
- **Fresh DB every boot, `-wal` and `-shm` included.** [`host.mjs`]
- **The test host is silent**: settings are seeded with `notifications.nag_enabled:false,
  notification_sound:"silent"`. [`host.mjs`]
- **Kill what you spawned when a boot fails**, or test daemons and proxies leak. [notes
  §process_ledger; `host.mjs`]
- **A fixture PTY's cwd is outside the checkout.** Stopping a session sweeps its cwd for processes,
  and a fixture rooted at a checkout that is itself a worktree kills the host and the runner. [`seed.mjs`]

---

## 7. Node/TS dependencies → Go

| Node / TS | Go |
|---|---|
| `node:events` EventEmitter + `onAny` | stdlib: a typed bus (`sync.RWMutex`, listener slices, `recover`) |
| `ReadableStream` SSE, `TextEncoder` | stdlib `net/http` + `http.ResponseController` (`Flush`, `SetWriteDeadline`) |
| `WeakMap` serialize-once cache | marshal once in the bus fan-out (`[]byte` shared) |
| zod schemas + `.safeParse` + `.transform` + `.default` | Go structs per group (the types) + **JSON Schema** as the shared contract. Validate request bodies with `github.com/santhosh-tekuri/jsonschema/v6`, mapping the instance location `/a/b/0` to `a.b.0`. Response validation runs in test/dev builds. Defaults go in constructors. |
| Next App Router (`app/api/**/route.ts`) | stdlib `net/http.ServeMux` (Go 1.22+ method and wildcard patterns) |
| strangler (none in TS) | stdlib `net/http/httputil.ReverseProxy` (`Rewrite`, `FlushInterval:-1`; upgrades built in) |
| `node --import host-gate.mjs` preload | stdlib middleware (`crypto/sha256`, `crypto/subtle`, `net.Interfaces`) |
| `child_process.spawn/spawnSync/execSync` | stdlib `os/exec` (+ `SysProcAttr{Setsid/Setpgid}` for detach, build-tagged) |
| `process.kill(pid, 0)`, signals | stdlib `syscall.Kill` / `os.FindProcess` + `os/signal` (unix). On Windows, `golang.org/x/sys/windows` `OpenProcess`. |
| win32 named pipe (`net` on `\\.\pipe\…`) | `github.com/Microsoft/go-winio` (`ListenPipe`/`DialPipe`), build-tagged. Unix: not needed (signal). |
| `ps`/`pgrep`/`lsof` walks | Prefer the ledger. For process trees, RSS and listeners use `github.com/shirou/gopsutil/v4` (`process`, `net.Connections`), or keep `lsof`/PowerShell via `os/exec` to stay dependency-free. |
| `fetch` | stdlib `net/http` |
| `readline/promises` (setup wizard, workflow) | stdlib `bufio` + `golang.org/x/term` (TTY detection, width, password-less prompts) |
| ANSI colour, `process.stdout.isTTY`, `columns` | `golang.org/x/term` (`IsTerminal`, `GetSize`) |
| `qrcode-terminal` | `github.com/mdp/qrterminal/v3` |
| `tail -F` | `os/exec tail` on POSIX, or a 1 s poll-and-seek loop in Go (needed for Windows) |
| `JSON.stringify(v, null, 2)` | stdlib `encoding/json` `Encoder` with `SetIndent("", "  ")` + `SetEscapeHTML(false)` |
| `JSON.parse` of payloads whose key order matters (`fromV2Task` spreads the server object) | `json.RawMessage` + patch, or an ordered-map decode, if `--json` key order must match (goldens don't pin it today) |
| `fs` (`renameSync`, `writeFileSync`, `readdirSync`) | stdlib `os`, `path/filepath`, `io/fs` |
| `crypto.createHash`, tarball download (bundler) | stdlib `crypto/sha256`, `archive/tar`, `compress/gzip`. The Node runtime download disappears at cutover. |
| `better-sqlite3` (harness seeds, card lookup) | `modernc.org/sqlite` (pure Go) |
| `ws` (events-v2 test reads the terminal socket) | `github.com/coder/websocket` (pty-terminals' choice) |
| `.mjs` + `.d.mts` sidecars | n/a: one language |
| `next build` / Turbopack / `.next` staging | `go build -trimpath -ldflags "-X main.commit=…"`. Embed assets with `embed`. |
| nvm re-exec guard | n/a (static binary) |

---

## 8. Dependencies on other subsystems

| Key | Crossing |
|---|---|
| **core-data** | The `lib/db.ts` schema: the harness writes `task`, `notification`, `action_item` and `agent_run` directly. Settings model: `getSettings`, `pruneLegacySettingsFromDisk`, and `/api/v2/settings` used by the CLI. `lib/paths.mjs` resolution (shared). DB opening (WAL, busy timeout, external writers). |
| **tasks-workspaces** | `getTask`, `listTasks` (memoized) and `parseOrchestrator` for card resolution. `pruneMissingRepos` at boot. `/api/v2/tasks*`, `/api/v2/repos` for the CLI. Most `task.*` emits. `STACKBOARD_WORKTREES` isolation. |
| **pty-terminals** | `ptyManager.reattachAll`, `auxManager.reattachAll`, `installTerminalWebSocket` (restore). `pty.data`, `size.challenge`, `run.*` emits. The terminal WS paths the proxy must upgrade. `GET /api/runs/{id}/buffer` and `POST /api/runs/{id}/feedback` (CLI). **The PTY daemon socket protocol the harness speaks directly**: newline-delimited JSON, request `{t:"spawn", key, file, args, cwd, env, cols, rows, meta:{taskId,cwd,remoteHost,fullscreen}}`, replies `{t:"spawned",key,pid}` / `{t:"exit",key,exitCode}`. The daemon's `pty_daemon` ledger row. `stackboard pty-daemon` subcommand. `lib/claude_nesting_env` list (shared). Process names (`bin/StackBoard Server`, the `StackBoard Sessions` hardlinks). |
| **agent-driver** | `installAutoStart`, `installMessageQueue`, `rearmStrandedQueueFlush`, `installWaterfallFailover`, `installNotifications`, `createNotification`, `getNagState`, `startConcurrencySampler`. The keychain guard (`readKeychainOAuthToken`, `sessionsNeedStoredLogin`). The agent-hooks route emits `run.idle`/`run.compacted`/`run.lifecycle`. Notification and Manager emits. CLI routes `/api/v2/notifications`, `/runs/{id}/question`, `/tasks/{id}/{queue,decisions,start}`. The `x-stackboard-manager` header semantics. `stackboard hook` and `stackboard mcp` subcommands (hidden). |
| **realtime-cli-packaging** | (self) |
| **github-outbound** | `installBuiltInTransitions`, `startPollerOnce`, `warmGhAccounts` (restore). `pr.*`, `ci.*` emits. `/api/v2/tasks/{id}/ci` (CLI `task pr`/`task ci`). |
| **orchestrator-flows** | `installFlowEngine`, `installOrchestratorDispatch`, `installOrchestratorMonitor`, `syncKeeperTask` (restore, after reattach). `scheduled.changed`. Card resolution reads the `orchestrator` blob shape. |
| **slack-jira-people** | `/slack/start` (setup), `/api/v2/{slack,jira}/connection-test`, `jira_update.*`, `slack.queue_changed`, `people.changed` emits. "Mine" in `task list` = `jira.email`. |
| **google-monitoring-extensions** | `loadExtensions` (last in restore). `apiWithdrawn` (route wrapper), `extensionEnabled`, `GET /api/v2/extensions` (CLI help gating). `sweepMeetingTasks`. `/api/v2/status` (the CLI's and `install.sh`'s liveness probe). `GET/DELETE /api/v2/processes` reads the ledger this subsystem writes. Auth tokens and sign-in requests (`/api/v2/auth/*`). The gate logic itself lives in the front door. |

---

## 9. Tests

**HTTP black-box: these become the Go server's conformance suite.**

| File | What it asserts at the HTTP level |
|---|---|
| `test/events-v2.test.mjs` | Opens `/api/v2/events` and `/api/events/stream?pty=1` together. Checks: 200 + `text/event-stream`; a `ping` handshake; a column move → `event: task` frame `{resource:"task", id, change:"updated", project_id:null, event:"task.column_changed"}`; the same move on an orchestrator card → `resource:"card"` + `project_id`; a recorded PR → both `task` and `pr` frames; the legacy stream carries the same change unchanged; PTY output appears on the legacy stream and the terminal WS, **never** on v2; no undeclared resource. |
| `test/api-v2/retired-routes.test.mjs` | Every retained legacy route still answers with the expected status: `/api/events/stream` 200, `POST /api/internal/restore` 200, `GET /api/restart` **405**. Every retired route 404s. The hook, MCP `mark_*` and statusline flows still move a real session's task. |
| `test/api-v2/config.test.mjs` § host/restart | `POST /api/v2/host/restart {dry_run:true}` → 200, `restarting:false`, `trigger ∈ {signal,channel}`, **`supervised:true`** under the harness supervisor. |
| `test/cli-v2/cli.test.mjs` (+ `normalize.mjs`, 10 goldens) | Runs the **real CLI** as a child process against the harness host (`--url`). Golden output for `help`, `task list`, `task show` (with and without a live run), `task create`, `task status` (show and move), `task inject`, `notifications list`, `notifications read`. JSON shapes. Manager header semantics: verdict banner, `in_testing` refusal, decision linking, `--inject-only` paste. The full notification→task→inject→lane→decision→read workflow. **Today it invokes `process.execPath <cli.mjs>`; switch it to `$STACKBOARD_BIN`.** |
| `test/smoke.test.mjs` | The harness host answers on the plain port and through TLS. It runs on a temp DB. It seeds a repo, task, move and live run. |
| `test/fixtures.test.mjs` | `seedFullFixture()` produces: a task in every column, a repo, a running run with a non-empty file tree and diff, a project with contract, cards and ledger that stays out of the build phase, a custom tab, an unread notification, a pending Slack send, a Toolbox placement. `seedOpenPr` is unavailable offline. Seeding twice is OK. |
| `test/v2/client.test.mjs` | Against the host: the v2 client parses `GET /api/v2/version`; a bad schema throws with issues; error codes are preserved; `network`; a POST/PATCH/DELETE round trip; `invalid_request` details; a `task` frame read from `/api/v2/events` via fetch. |
| `test/api-v2/priority.test.mjs`, `status-check-cache.test.mjs`, `api-v2/slack.test.mjs`, `api-v2/tasks.test.mjs` | Read `/api/v2/events` or `/api/events/stream` frames for their own events (`priority.changed`, `status.changed`, queue and task events). |
| `test/ws-terminal.test.mjs`, `test/api-v2/processes.test.mjs` | Restore re-attach (fixture replay via `/api/internal/restore`). Ledger read side over HTTP. |

**Static, white-box or source-grep: these need Go-native rewrites, not conformance.**

- **`test/api-v2/conventions.test.mjs`.** Three of the four mechanical checks:
  - route coverage: every `app/api/**/route.ts` outside v2 has a row in `docs/api_v2.md`'s table
  - fate: the tree is checked against each row's declared FATE, both ways
  - presentation: no display-named field, no string-typed timestamp

  These read TS files. Port them to read a **generated route manifest** (`stackboard dev routes
  --json`) and the JSON Schema contract.
- **`test/api-v2/completeness.test.mjs`.** The fourth check: every v2 route is requested by a
  committed test, and every coverage-table row resolves to a route that exists. It walks
  `app/api/v2/**` and should read the manifest instead.
- **`test/platform/restart.test.mjs`**:
  - the trigger resolves per platform
  - the pipe name is namespaced by port
  - the POSIX signal recycles
  - the win32 channel recycles on `restart` and ignores other bytes
  - a missing supervisor fails
  - "never reads `process.platform` inside lib/platform" (source grep)

  Port it as a Go unit test of the trigger package.
- **`test/bounce-ledger.test.mjs`**:
  - row filename and shape (`bounce-<pid>.json`, `verb`, `started_at` number, heartbeat rewrites,
    unregister removes)
  - the three verbs announce themselves (source grep)
  - a dying bounce leaves `bounce-<stamp>.log` with its trailer
  - a bounce survives EPIPE

  Port it as Go unit tests plus a process-level test.
- **`test/build_dir.test.mjs`.** Stage, commit and abort semantics, the build lock, the cache ceiling.
  Applies to the legacy child only, so delete it at cutover.
- **`test/host-bundle.test.mjs`.** `logsDir`/`certsDir` overrides and bundle sniff, the `bundle.json`
  fields, the staged `.next` exclusions. Port the paths and manifest parts to Go.
- **`test/cli-install.test.mjs`.** Launcher template ↔ installer placeholders, a real install into a
  temp dir, absolute quoted paths, refusing a non-bundle, removing a launcher that fails its probe,
  the README one-liner, the client's `cli_install.dart` directory, `logs` honouring the bundle's log
  dir.
- **`test/cli-dev-commands.test.mjs`.** Dev verbs dispatch through `process.execPath`; flutter goes
  through the CLI; stale reaping persists across a re-probe (source grep).
- **`test/test-host-isolation.test.mjs`.** `runKey`/`runPorts` derivation (10000 + (ppid % 10000)·2,
  TLS +1, never 8442/8443), and abandoned-run reaping.
- **`test/claude-nesting-env.test.mjs`.** The scrub list.
- **`test/windows-msi.test.mjs`, `test/package-macos.test.mjs`.** Payload paths ↔ docs, and every
  entitlement key carries a reason.
- **`test/dart-schema-drift.test.mjs`, `test/windows-deps-check.test.mjs`.** Client side (§11).
- **`test/pty-daemon-ledger.test.mjs`.** Owned by pty-terminals; uses this ledger format.

**Harness changes for the Go binary** (`test/helpers/host.mjs`; done, and the harness itself is Go now — `conformance/host.go`):

- **Boot `$STACKBOARD_BIN`** instead of the three node scripts:
  - `stackboard pty-daemon` replaces `scripts/pty-daemon.mjs`
  - `stackboard serve` replaces `scripts/dev-with-log.mjs`; it spawns the legacy child while the
    strangler lasts, via `STACKBOARD_LEGACY_ROOT=<ts checkout>`
  - `stackboard https-proxy` replaces `scripts/https-proxy.mjs`, with `HTTPS_PORT` and `TARGET_PORT`
- **`reapAbandonedRuns`** matches `ps` command lines on `https-proxy.mjs`, `dev-with-log.mjs` and
  `pty-daemon.mjs`. Match the Go subcommand argv instead.
- **Delete the Next-only parts:** `reapLeakedHost` (the Next dev lock), `pruneTurbopackCache`,
  `NEXT_DIST_DIR`, `scripts/free-port.mjs`.
- **Keep everything else:**
  - the ownership protocol: `host.json` O_EXCL, `clients/`, `closing`, `solo`
  - per-run ports and dirs
  - readiness on `/api/v2/tasks`
  - fresh DB
  - muted settings
  - kill-on-failed-boot
  - the env overrides, which Go must honour one-for-one: `PORT`, `STACKBOARD_DB`,
    `STACKBOARD_SETTINGS`, `STACKBOARD_PTY_SOCK`, `STACKBOARD_VAPID` (dead since Web Push went;
    harmless), `STACKBOARD_MEET_DIR`, `STACKBOARD_FCM`, `STACKBOARD_WORKTREES`,
    `STACKBOARD_EXTENSIONS`, `STACKBOARD_GFLOW`, `STACKBOARD_CLAUDE_PROJECTS`,
    `STACKBOARD_FORCED_BREAK_HID`, `STACKBOARD_LOGS` (`STACKBOARD_PROCESSES` follows the DB)
- **`BOOT_TIMEOUT_MS`** can drop from 300 s to about 15 s once no `next dev` compiles on demand.
- **`seed.mjs` keeps** its direct SQLite writes and its daemon socket client unchanged. It is the
  reason the schema and the daemon protocol are frozen.

---

## 10. Proposed Go layout and port order

```
cmd/stackboard/            main.go — subcommand dispatch (CLI verbs + hidden: serve, pty-daemon,
                           mcp, hook, https-proxy, dev …)
internal/paths/            logsDir, certsDir, processesDir, authTokensPath, binDir, bundle sniff
internal/ledger/           Register/Update/Unregister/Read(+prune), PidAlive, RecordPids
internal/platform/         listener probes, freePort, process tree; restart trigger
                           (trigger.go pure; signal_unix.go; pipe_windows.go)
internal/bus/              events.go (54 event consts + payload structs, exact JSON tags),
                           bus.go (On/Once/Off/Emit/OnAny, recover, leak warn)
internal/realtime/         sse.go (writer, ping, 25s heartbeat, bounded client chan),
                           legacy.go (/api/events/stream, ?pty, nag seed),
                           v2.go (mapping table + card resolution + frame validation + route),
                           bridge.go (strangler only: TS stream → bus, bus → TS emit shim)
internal/api/              errors.go (ApiError, codes, statuses, errorResponse),
                           route.go (generic Route[Body,Res], withdrawn check, empty body = {},
                           validate in, validate out in test builds), primitives.go
                           (EpochMs, Bool01, Collection[T], Paged[T], PageParams, Page()),
                           validate.go (JSON Schema → [{path,message}]),
                           contract/ (embedded schema/v2/*.json)
internal/server/           mux.go (registry → route manifest), proxy.go (strangler ReverseProxy +
                           x-stackboard-remote), gate.go (token gate middleware), static.go
                           (public/), boot.go (restore sequence, nesting-env scrub, boot id),
                           restart.go (/api/restart, /api/v2/host/restart), restore.go
internal/supervisor/       serve.go (log tee+rotate, worker spawn, crash guard, 8s grace,
                           ledger host row, restart trigger), legacy.go (TS child: next start
                           -H 127.0.0.1 -p <legacy>, PORT=<public>; dev RSS watchdog)
internal/cli/              client.go (api/apiSoft, manager header, base URL), wire.go (fromV2*),
                           format.go (relTime, UTF-16 truncate/pad, colour, help wrap),
                           notifications.go, token.go, task.go, answer.go, workflow.go,
                           lifecycle.go (start/stop/restart/rebuild/update/install/logs,
                           waitForRecycle), bounce.go, setup.go, show.go (open installed client)
internal/bundle/           stage.go (dist/host: binary + assets + bundle.json), selfcheck
internal/testhost/         `stackboard dev testhost --seed full --json` for the client repo (§11)
```

**Port order** (each step is shippable on its own behind the strangler):

1. **`paths`, `ledger`, `platform`**: small, pure, and shared by everything below. They come with
   their unit tests (bounce shape, prune-on-read, trigger resolution).
2. **`stackboard serve`: supervisor plus a strangler front door with ZERO routes ported.**
   - Bind `:8442` and apply the gate.
   - Reverse-proxy everything to the legacy child, started as `node --import host-gate.mjs next start
     -H 127.0.0.1 -p <legacy>` with `PORT=8442` and `STACKBOARD_HOOK_URL`.
   - Write the ledger `host` row (`pid` = supervisor, `worker_pid` = Go worker).
   - Implement log tee and rotation, the crash guard, and the SIGUSR2 / named-pipe trigger.
   - **Own both restart routes from day one.** The TS routes find their supervisor by a `ps` walk for
     `with-log.mjs`, which no longer exists.
   - `/api/internal/restore` runs Go's own idempotent steps, then forwards to the legacy child.

   **Milestone: the entire existing `test/` suite is green through the Go front door.** This proves
   the proxy, the gate stamping, SSE flushing and WebSocket upgrades before any domain code moves.
3. **API kit plus contract.**
   - Export the zod schemas once to `schema/v2/<group>.json`. zod 4 has `z.toJSONSchema(…, {io:"output"})`,
     but the 17 `.transform()`s need hand overrides.
   - Commit the export as the contract the server validates against and the client generates from.
   - Implement the error shape, the route wrapper and the primitives.
   - Generate the route manifest and port the four mechanical checks onto it.
4. **Bus plus both SSE routes plus the v2 mapping.** While emitters still live in TS, run the bridge:
   - TS→Go: subscribe to the legacy child's `/api/events/stream` (plus `?pty=1` only once Go owns
     the terminal WebSocket) and re-emit into the Go bus. The legacy stream is already a verbatim
     `onAny` dump.
   - Go→TS: a ~20-line TS shim, `POST /api/internal/emit {type,payload}`, so TS subscribers (poller
     transitions, flow engine, dispatch, notifications, message queue) hear Go-side changes.
   - Echo suppression: Go drops an incoming event whose `type`+payload fingerprint it emitted in the
     last few seconds.

   Until the first Go route mutates state, simply keep proxying both streams to TS instead.
5. **CLI in Go.**
   - The goldens must pass byte-for-byte.
   - Lifecycle verbs find the host through the ledger (port match) instead of `pgrep`/`ps`/`lsof`
     tree walks. Keep the 20 s staleness recheck and the never-touch-the-daemon rule.
   - Add the boot-id wait to `restart`.
   - `show`, `flutter`, `install`'s client half and `ios-release` move to the client repo. `show`
     here just opens the installed app.
6. **Harness switch** (`host.mjs` boots `$STACKBOARD_BIN`), plus `stackboard dev testhost` for the client.
7. **Bundle and packaging.**
   - `dist/host` = `bin/StackBoard Server` (the Go binary) + `hooks/`, `extensions/` manifests,
     `public/`, `chrome-extension/`, `packaging/macos`, + `bundle.json`.
   - While the legacy child lives, the bundle still ships Node and the TS host.
   - Rewrite `install.sh` to fetch a release binary.
   - `install-cli.sh` and the launcher stay, rendering the binary path.
   - `stackboard.cmd` execs `host\bin\stackboard.exe %*`.
8. **Cutover.**
   - Delete the legacy child, the bridge, Node in the bundle, `build_dir`, Turbopack pruning and the
     RSS watchdog.
   - Drop `allow-jit` from the entitlements: Go needs no JIT.
   - Ship the client update from §11 in the same release.

**Estimated Go for parity: ~9,000 lines**, plus about 1,500 lines of Go tests. Breakdown:

| Area | Lines |
|---|---:|
| CLI | ~3,500 |
| API kit, validation and contract | ~1,100 |
| Server shell, proxy, gate, static, boot | ~950 |
| Bus, SSE and v2 mapping | ~1,150 |
| Supervisor and legacy child | ~600 |
| testhost / fixture seeding | ~600 |
| Bundle | ~300 |
| Strangler bridge | ~250 |
| Ledger, paths and platform | ~350 |
| Restart routes | ~150 |

---

## 11. The client split (`flutter_client/` → the client repo)

**What reads host source today:**

| Client file | Reads | After the split |
|---|---|---|
| `flutter_client/tool/gen_models.mjs` (1,454 lines) | `lib/api_v2/schemas/*.ts` (zod source, with a hand-written parser that *executes* the 17 transforms to probe their output), `lib/api_v2/primitives.ts`, refs `lib/db.ts` | Generate from the server's published **JSON Schema contract** (`schema/v2/*.json`, pinned to a server release or a git submodule). The generator is rewritten to read JSON Schema; the transform probing goes away because the schemas describe output shapes. |
| `scripts/check-dart-schemas.sh` | regenerates the models and diffs them against `lib/api/models/` | Moves with the client and diffs against the pinned contract version. |
| `flutter_client/tool/m2_host.mjs` (435), `tool/capture_fixtures.mjs` (162) | `import ../../test/helpers/{host,seed,fixtures}.mjs`, which boot and seed an isolated host | Call a pinned server binary: `stackboard dev testhost --seed full --json` prints `{baseUrl, tlsUrl, …}` (what `m2_host.mjs --serve` prints today) and stays up until killed. Needs `internal/testhost` to port `seedFullFixture` to Go. |
| `scripts/check-shell-parity.sh` + `tool/check_shell_parity.mjs` | `lib/columns.ts`, `lib/theme.ts`, `lib/navItems.ts` | Compare against host-published constants: commit `contract/{columns,theme,nav}.json` in the server repo, generated from the Go source. `GET /api/v2/columns` already serves the columns. |
| `scripts/check-slack-emoji.sh` + `tool/gen_slack_emoji.mjs` | `lib/slackEmoji.ts` | The server publishes `contract/slack_emoji.json`. |
| `scripts/check-agent-parity.sh` + `tool/check_agent_parity.mjs` | `lib/agents.ts`, `docs/react-deprecation.md` | The server publishes the builtin agent list (`contract/agents.json`) or the check reads `GET /api/v2/agents` from the testhost. |
| `flutter_client/lib/desktop/host_service.dart` | `bundle.json` `nodeBin` + `entry`, run as `<nodeBin> <entry> start\|stop\|rebuild\|update --no-show [--https]`. Preflight `<nodeBin> -e "require('better-sqlite3');require('node-pty');process.stdout.write(process.version)"`, expecting an even-major `vNN`. `processes/bounce-*.json` (`verb`, `started_at`, mtime <10 s). | **Client change required at cutover.** `bundle.json` gains `"exec":"bin/StackBoard Server"`. The client runs `<exec> <verb>`, and preflight becomes `<exec> version --json`. During the strangler the bundle still ships Node, and `cli/stackboard.mjs` can be a 10-line shim that execs the Go binary, so old clients keep working. Ledger and bounce formats stay byte-identical. |
| `flutter_client/lib/desktop/cli_install.dart` | names `/usr/local/bin` (the same default as `install-cli.sh`) | Unchanged; `test/cli-install.test.mjs` cross-checks it, so that test needs both repos (or a pinned constant). |
| `scripts/package-macos.mjs`, `packaging/macos/install.sh` (DMG installer), `packaging/windows/*`, `packaging/windows-deps-allow.txt`, `scripts/ios-release.sh` | the Flutter build + `dist/host` | Move to the client repo. The server repo publishes a host artifact per OS/arch (`stackboard-host-<os>-<arch>.tar.gz`, i.e. `dist/host`), and client packaging embeds a pinned version into `Contents/Resources/host` and then signs and notarizes. |
| CLI `show [--dev\|--simulator]`, `flutter …`, `install`'s Xcode and Flutter SDK half, `FLUTTER_SHA256`, `~/.stackboard/flutter-run*.pid` | | Client repo tooling. The Go CLI keeps `show` as "open the installed client" (`clientAppCandidates`/`clientLaunchArgv` per platform). |
| `flutter shots` publish step (`tool/site_shots/publish.sh`) | writes `docs/docs-assets/`, `public/docs-assets/`, `docs/index.html` in the host tree | Decide where the public site lives. If it stays with the server, publish through a PR or artifact, not a cross-repo write. |

**Moves wholesale to the client repo root:**

- **Code:** all of `flutter_client/*`, `scripts/flutter-gate.sh`.
- **Shell checks:**
  - `scripts/check-agent-parity.sh`, `check-app-lifetime.sh`, `check-button-hierarchy.sh`
  - `check-colors.sh`, `check-dart-schemas.sh`, `check-email-html.sh`
  - `check-font-scale.sh`, `check-list-keepalive.sh`, `check-login-item.sh`
  - `check-no-idle-task.sh`, `check-no-webview.sh`, `check-one-terminal.sh`
  - `check-pet-macos.sh`, `check-shared-widgets.sh`, `check-shell-parity.sh`
  - `check-slack-emoji.sh`, `check-sub-tabs.sh`, `check-url-scheme.sh`, `check-windows-deps.sh`
- **Docs:** `docs/parity/`, `docs/flutter_design.md`, client docs (`docs/ios-testflight.md`,
  `docs/android-build.md`, `docs/windows-build.md`, `docs/push-setup.md`, `docs/macos-packaging.md`).
- **Tests:** `test/dart-schema-drift.test.mjs`, `test/windows-deps-check.test.mjs`, and the client
  check self-tests (`*-check.test.mjs` for list-keepalive, one-terminal, shared-widgets, email-html,
  no-webview, url-scheme, app-lifetime).

**Stays with the server:**

- `scripts/check-posix-guards.sh`: it guards `lib/platform/`. In Go it becomes a vet-style test that
  no `syscall.SIGUSR*` or POSIX-only API appears outside build-tagged files.
- `scripts/check-meet-script.sh`: `public/meet-content.js` is byte-identical to the
  `chrome-extension/` copy, and both are host assets.
- `install.sh` (dev install), `scripts/install-cli.sh`, `packaging/macos/stackboard-launcher`.
