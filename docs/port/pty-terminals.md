# Port spec: pty-terminals

The live-terminal subsystem: every PTY the host owns (managed agent runs, a task's
secondary panes, ad-hoc chats, ad-hoc login shells), the detached PTY daemon that
keeps managed sessions alive across a host restart, the terminal WebSocket, the
queued-message writer that types into sessions, and the side tables fed by Claude
Code hooks about what a session has in flight (background tasks, subagents).

Source of truth while porting: the TypeScript host. This document is written so a
Go engineer can build parity without re-reading it, but where it and the TS disagree
the TS (and the conformance suite) wins.

Conventions used below:

- "chars" / "offset units" means **UTF-16 code units**, not bytes. Every field the
  TS calls `totalBytes`, `offset` or `MAX_REPLAY` is counted in JS string length.
  This is load-bearing (see section 6, "Offsets").
- `~/.stackboard` means the directory holding the database (`STACKBOARD_DB`'s
  parent); several paths follow the DB, not `$HOME`, so the test host can isolate them.

---

## 1. Files in scope

| Path | Lines | Role |
|---|---:|---|
| `lib/pty.ts` | 2733 | `PtyManager` singleton for managed runs (`agent_run`): launch building for 4 harnesses, daemon wiring, mirror/offset ingest, `pty.data` coalescing, re-attach, rename fences, composer model, reply dedup, stuck-error and crash detection, restart ladder, retire-resume; plus shared launch helpers (`buildLaunch`, `buildRemoteLaunch`, `stackboardLauncherEnv`, `spawnProcessEnv`, `applyFullscreenEnv`, `remoteControlArgs`, `mcpServersToJson`, `buildSessionRestraintArgs`, `ensureClaudeFolderTrust`, `pasteWrap`, `RESTORABLE_COLUMNS`). |
| `lib/pty_daemon.ts` | 407 | Daemon client: one socket connection per host process, `RemotePty` handle (node-pty-shaped), spawn-daemon-if-absent, reconnect backoff, request/response by `reqId`, retire collection. |
| `scripts/pty-daemon.mjs` | 420 | The detached PTY daemon: NDJSON over a Unix socket, owns node-pty children for managed runs and aux panes, rolling replay per session, process-ledger row, connect-probe handoff, macOS login-session watchdog and retire. |
| `lib/ws_terminal.ts` | 419 | Terminal WebSocket at `/api/<family>/<id>/ws` for five families via a `SOURCES` table; seed frame, offset splice, input fence frames. |
| `lib/aux_sessions.ts` | 711 | `AuxManager`: a task's secondary panes (`aux_session` table), `claude` or `shell`, daemon-backed under NEGATIVE keys, resumable, re-attached on boot. |
| `lib/chat.ts` | 494 | `ChatManager`: ad-hoc unmanaged Claude chats (and the BBot agent chat), in-process PTYs, in-memory only. |
| `lib/terminal.ts` | 219 | `TerminalManager`: ad-hoc login shells (local or `ssh -tt`), in-process, in-memory only. |
| `lib/terminal_buffer.ts` | 53 | Shared rolling replay (`MAX_REPLAY` = 256Ki chars, amortised 2x trim). |
| `lib/render_buffer.ts` | 90 | Replays a raw buffer through a headless xterm and returns screen text; labels dim "ghost autosuggestion" composer text. Used by `?format=text`. |
| `lib/message_queue.ts` | 440 | Queued messages: one staged message per idle turn, grace countdown, kickoff delivery, gates; the consumer of `pasteWrap` + `writeAndSubmit`. |
| `lib/background_tasks.ts` | 355 | `background_task` table: record/reconcile from hooks, log path discovery, tail read, terminate by process group. |
| `lib/subagents.ts` | 171 | `subagent` table: record from SubagentStart/Stop, transcript path derivation, transcript tail parse. |
| `lib/process_name.mjs` (+`.d.mts`) | 103+14 | Hardlink "StackBoard Sessions" per launcher command so Activity Monitor names sessions; `findOnPath`. |
| `lib/process_activity.mjs` (+`.d.mts`) | 176+24 | Pure builder of the Activity Monitor tree from `ps` text + ledger + in-process sessions; CPU as a delta. |
| `lib/retire_resume.mjs` (+`.d.mts`) | 32+17 | Pure predicate: which runs a daemon retire dropped come back. |
| `lib/claude_nesting_env.mjs` | 51 | Env vars stripped from every spawn so `claude` persists its transcript. |
| `lib/platform/daemon_socket.mjs` | 48 | Socket address resolver (Unix path / Windows named pipe). |
| `app/api/v2/_sessions.ts` | 142 | Shared helpers: id parsing, `?task_id=` filter, `auxView`, multipart `saveUploads`. |
| `app/api/v2/terminals/**` | ~140 | 5 route files. |
| `app/api/v2/chats/**` | ~150 | 5 route files. |
| `app/api/v2/aux-sessions/**` | ~220 | 7 route files. |
| `app/api/events/stream/route.ts` | 145 | Legacy SSE (carries `pty.data` with `?pty=1`). |
| `app/api/runs/[id]/buffer/route.ts` | 37 | Legacy one-shot replay (+ `?format=text`). |
| `app/api/runs/[id]/feedback/route.ts` | 38 | Legacy raw keystroke write. |
| `app/api/aux-hooks/[event]/route.ts` | 113 | Hook sink for aux panes (`?aux=`) and chat panes (`?chat=`). |
| `lib/api_v2/schemas/sessions.ts` | 452 | Zod wire schemas + presenters for terminals/chats/aux (and manager, owned elsewhere). |
| `app/api/v2/tasks/[id]/{background-tasks,subagents}/**` | ~190 | 5 route files reading the two side tables. |
| `app/api/v2/processes/activity/route.ts` | 20 | Activity Monitor read. |

Total in scope: ~8,600 TS/JS lines (roughly half is comments).

Adjacent, owned by other subsystems but thin wrappers over `PtyManager` that must move
with it: `app/api/v2/runs/[id]/{buffer,feedback,resize,stop,restart,uploads}`,
`app/api/v2/runs/restart-all`, `app/api/v2/tasks/[id]/queue{,/flush}`,
`app/api/internal/restore` (boot wiring), and `lib/manager.ts` (the fifth WS family).

---

## 2. HTTP surface

Auth for every route below: the host token gate (another subsystem) runs in front of
every request AND every WebSocket upgrade; loopback needs nothing, any other peer needs
`Authorization: Bearer <minted token>`. `x-forwarded-for` is never trusted. No route here
does its own auth.

v2 error envelope (`lib/api_v2`): `{"error":{"code","message","details?"}}` with
`invalid_request`=400, `not_found`=404, `conflict`=409, `internal`=500. `notFound(what)`
renders the message as `"<what> not found"`. A v2 response that fails its own schema is
a 500. Legacy routes use bare `{"error": "..."}`.

Path ids: `sessionId()` → 400 `"<what> id must be an integer, got \"x\""`.
`?task_id=` → 400 when present and not an integer.

### 2.1 Terminals (login shells) — `lib/terminal.ts`

| Route | Request | Response | Behaviour |
|---|---|---|---|
| `GET /api/v2/terminals[?task_id=N]` | — | `terminalsSchema` `{items:[terminalSchema]}` | All live shells; filter by task. Free-standing = `task_id: null` (client filters). |
| `POST /api/v2/terminals` | `terminalCreateSchema` `{repo_id?, task_id?, title?}` | `terminalSchema` | `task_id` resolves the task's PRIMARY workspace cwd server-side (`resolveTaskCwd`) and overrides `repo_id`. 400: neither given; task has no provisioned workspace; unknown repo; local path missing. |
| `POST /api/v2/terminals/{id}/messages` | `messageCreateSchema` `{text, submit=true}` | `okSchema` `{ok:true}` | Raw write of `text`, then `"\r"` if submit. 409 if not live. NOT echo-gated. |
| `POST /api/v2/terminals/{id}/resize` | `resizeSchema` `{cols, rows}` ints 1..1000 | `okSchema` | Clamp to min 20x8. 409 if not live. |
| `POST /api/v2/terminals/{id}/stop` | — | `okSchema` | SIGHUP (a login shell ignores SIGTERM). 404 if not live. Session leaves the list when the PTY exits. |
| `POST /api/v2/terminals/{id}/uploads` | multipart, `file` parts | `uploadSchema` `{paths:[abs]}` | Writes into `<cwd>/.stackboard-drops/`. 409 not live; 400 not multipart / no files. Passes NO remote host (a remote-repo shell's upload lands locally — pre-existing quirk; keep or fix deliberately). |

`terminalSchema`: `{id, repo_id, repo_name, cwd, task_id|null, title|null, started_at(ms)}`.

### 2.2 Chats (unmanaged Claude) — `lib/chat.ts`

| Route | Request | Response | Behaviour |
|---|---|---|---|
| `GET /api/v2/chats[?task_id=N]` | — | `chatsSchema` | All live chats. |
| `POST /api/v2/chats` | `chatCreateSchema` `{repo_id?, task_id?, title?, launcher_name?, agent?: "bbot", resume?}` | `chatSchema` | See 2.2.1. 400 on: none of repo/task/agent; disabled agent ("… is turned off on the Agents page"); agent with non-Claude launcher; unknown repo; missing path. Zod rejects any other `agent`. |
| `POST /api/v2/chats/{id}/messages` | `messageCreateSchema` | `okSchema` | Raw write + `"\r"`. 409 not live. |
| `POST /api/v2/chats/{id}/resize` | `resizeSchema` | `okSchema` | 409 not live. |
| `POST /api/v2/chats/{id}/stop` | — | `okSchema` | SIGTERM, then raw `kill(pid, SIGKILL)` after 3000 ms if still in the map. 404 not live. |
| `POST /api/v2/chats/{id}/uploads` | multipart | `uploadSchema` | Local only. 409 not live. |

`chatSchema` = terminal fields with `repo_id|null`, `repo_name|null` (null only for an
agent chat) plus `agent|null`, `launcher_name`, `claude_session_id|null`,
`last_user_prompt|null`.

#### 2.2.1 Chat spawn rules
- Launcher: `launcher_name` || agent's `launcher_name` || default interactive launcher.
- Id is minted BEFORE spawn (a `chat_session` row, AUTOINCREMENT — never reused); env carries `STACKBOARD_CHAT_ID`.
- Agent chat (`bbot`): cwd = `~/.stackboard/bbot_chat` (created), never a checkout — a
  released bundle's `source` is the CI runner's checkout. Session NAME `BBot-chat`. Claude-only. Folder pre-trusted. Appends the
  agent's `system_prompt` via `--append-system-prompt` and its restraints
  (`buildSessionRestraintArgs`). Title defaults to the agent's name.
- Claude argv: `[--remote-control] --settings <chat-hooks file> [--mcp-config <json with only the stackboard server>] ( --resume <uuid> | --resume BBot-chat | --session-id <new uuid> [--name BBot-chat] ) [agent extras]`.
  `--resume <uuid>` only when `<pool>/<uuid>.jsonl` exists; agent name-resume only when
  `resolveLocalResume(cwd, name) === "resume"`.
- Codex: no argv at all from us. agy: `--conversation <id>` only if that session exists.
  pi: `--session-id <id>` (resume id if its file exists, else new) + guard config.
- Exit: delete from map, emit internal `exit`, THEN bus `chat.changed {id}`.

### 2.3 Aux sessions (task secondary panes) — `lib/aux_sessions.ts`

| Route | Request | Response | Behaviour |
|---|---|---|---|
| `GET /api/v2/aux-sessions[?task_id=N]` | — | `auxSessionsSchema` | ALL rows (running and dormant), with in-memory `live`, `crashed`. |
| `POST /api/v2/aux-sessions` | `auxSessionCreateSchema` `{task_id, kind: claude\|shell, label (trimmed, min 1), launcher_name?}` | `auxSessionSchema` | Inserts row (`status='running'`), spawns on daemon. `claude` pane's launcher = body override ‖ task's `launcher_name`. 400: no provisioned workspace; remote repo ("secondary sessions aren't supported on remote repos yet"); missing path. |
| `GET /api/v2/aux-sessions/{id}` | — | `auxSessionSchema` | 404 unknown. |
| `DELETE /api/v2/aux-sessions/{id}` | — | `deletedSchema` `{deleted:true}` | 404 unknown; kills PTY (SIGHUP shell / SIGTERM claude) and deletes row. |
| `POST /api/v2/aux-sessions/{id}/messages` | `messageCreateSchema` | `okSchema` | 409 if dormant. |
| `POST /api/v2/aux-sessions/{id}/resize` | `resizeSchema` | `okSchema` | 409 if dormant. |
| `POST /api/v2/aux-sessions/{id}/resume` | — | `auxSessionSchema` | 404 unknown; if live → no-op; if daemon still holds key `-id` → re-attach; else spawn fresh, `activity='working'`; row `status='running'`. 400 on spawn failure. |
| `POST /api/v2/aux-sessions/{id}/stop` | — | `okSchema` | 404 unknown; kill but KEEP row; row flips to `stopped` on exit (not synchronously). Not-live → set `stopped`, still ok. |
| `POST /api/v2/aux-sessions/{id}/uploads` | multipart | `uploadSchema` | cwd = live cwd ‖ row cwd (works on a dormant pane); remote host from live ‖ row. |

`auxSessionSchema`: row columns + `live`, `crashed`; `created_at`/`ended_at` converted
from stored SECONDS to ms in the presenter (do it once, never in a re-parsed schema).

### 2.4 Terminal WebSocket — `lib/ws_terminal.ts`

`GET /api/{runs|aux-sessions|manager|chats|terminals}/{id}/ws` (HTTP Upgrade).
Path regex: `^/api/(runs|aux-sessions|manager|chats|terminals)/(\d+)/ws(?:[?#]|$)`.
Served on the main port (so the LAN TLS proxy forwards it); an unknown or dead id still
upgrades and gets a seed with `running:false` (never a 404). No ping/heartbeat frames.
Text frames, one JSON object each.

Server → client:
```
{t:"buffer", key, data, offset, running, cols, rows, fullscreen, scrollSensitivity, input_locked, lock_reason}
{t:"data",   key, data, offset}
{t:"lock",   key, locked, reason}          // runs only
{t:"exit",   key, status}                  // then server closes
```
Client → server: `{t:"input", data}` and `{t:"resize", cols, rows}` (numbers). Malformed
JSON / unknown `t` ignored.

Attach algorithm (must be reproduced exactly):
1. Subscribe to the source's output + exit FIRST; chunks arriving before the seed go to
   a queue.
2. Register close/error cleanup (before any await).
3. `ensure(id)` (runs only: `ptyManager.ensureSeeded`, which may wait up to 30 s on the daemon).
4. Read `state(id)` ONCE (data + offset atomically) and send the `buffer` frame.
   Defaults when state is null: `data:"", offset:0, running:false, cols:80, rows:24,
   fullscreen:false, scrollSensitivity:1, input_locked:false, lock_reason:""`.
5. `sent = offset`; drain queue through `forward`.
6. If the socket did not close during step 3, subscribe to lock changes (runs only) —
   synchronously after the seed so no lock event is lost.
7. `forward(chunk)`: `offset = chunk.offset ?? sent`; drop if `offset+len <= sent`;
   trim the head if `offset < sent`; `sent = offset+len`; send `data`.

Sources:

| family | state | offsets on chunks | exit status | write | resize |
|---|---|---|---|---|---|
| `runs` | `ptyManager.getBufferState` (never null; dead-buffer or default 120x24) | daemon offsets via bus `pty.data` (may overlap) | `run.lifecycle` status ≠ running → `"exited"`/`"killed"` | `ptyManager.write(id, data, fromUser=true)` | `ptyManager.resize` (no lease) |
| `aux-sessions` | `auxManager.getBufferState` (+fullscreen) | null (pre-deduped, contiguous) | `"stopped"` | raw | clamp 20x8 |
| `manager` | `managerSession.getBufferState` | null | `"stopped"` | raw | — |
| `chats` | `chatManager.getBufferState` (+fullscreen) | null | `"stopped"` | raw | clamp 20x8 |
| `terminals` | `terminalManager.getBufferState` | null | `"stopped"` | raw | clamp 20x8 |

### 2.5 Legacy terminal transport (the CLI's three non-v2 calls)

| Route | Behaviour |
|---|---|
| `GET /api/events/stream[?pty=1]` | SSE, `text/event-stream; charset=utf-8`, `cache-control: no-store`, `connection: keep-alive`, `x-accel-buffering: no`. First `event: ping` `{"ready":true}`, then `event: nag.state` (current nag state), then every bus event as `event: <type>\ndata: <json>\n\n`; `pty.data` only with `?pty=1`. `: heartbeat\n\n` every 25 s. Payload JSON serialized once per emit and shared across connections. Shared with realtime-cli-packaging (the bus owner). |
| `GET /api/runs/{id}/buffer[?format=text]` | 400 `{error:"bad run id"}` if not finite. `ensureSeeded`, then the raw `getBufferState` object (camelCase: `data, offset, running, inputLocked, lockReason, cols, rows, bottomPaddingRows, scrollSensitivity, fullscreen`). Unknown run → empty state (200). `format=text` → `{runId, running, text}` via the VT renderer at the state's cols/rows. The test suite polls this route for readiness. |
| `POST /api/runs/{id}/feedback` | Body `{data:string}` else 400 `{error:"data required"}`. 409 `{error:"manager preempted by user"}` when `x-stackboard-manager: <n>` names a Manager the user preempted (`isVoidedManagerRequest`, agent-driver). `ptyManager.write(runId, data, fromUser=true)`; 409 `{error:"run not active"}`. Header `x-stackboard-manager: <n>` → `managerSession.markActed(n)`. 200 `{ok:true}`. |

### 2.6 Adjacent routes that must move with PtyManager

| Route | Schema | Behaviour |
|---|---|---|
| `GET /api/v2/runs/{id}/buffer` | `runBufferSchema` `{data, offset, running, input_locked, cols, rows, fullscreen}` | Same state as legacy minus settings values; unknown id → empty, not 404. |
| `POST /api/v2/runs/{id}/feedback` | `feedbackBody {text, submit}` → `acknowledged` | 409 if `isStopping`; submit → `writeAndSubmit` (echo-gated Enter), else `write(fromUser=true)`; 409 no live session. |
| `POST /api/v2/runs/{id}/resize` | `resizeBody` → `acknowledged` | plain resize; 409. |
| `POST /api/v2/runs/{id}/stop` | `stopBody {hard}` → `acknowledged` | sets `task.auto_resume_suppressed=1`, `stop(id, hard, {silent:true})`; 409. |
| `POST /api/v2/runs/{id}/restart` | → `runSchema` (NEW run) | `ptyManager.restart`; clears `auto_resume_suppressed`; 404. |
| `POST /api/v2/runs/{id}/uploads` | → `uploadsSchema` | `saveUploads(cwd, req, remoteHost)`. |
| `GET /api/v2/tasks/{id}/background-tasks` | `taskBackgroundTasksSchema` | rows newest first; `has_log = output_path != null`; `finished`; ms timestamps; monitor+running served as `watching`. |
| `GET /api/v2/tasks/{id}/background-tasks/log?bg=` | `backgroundTaskLogSchema {bg_id, content, truncated, size}` | 256 KiB tail (seek). 400 no `bg`; 404 no row / no path / unreadable. |
| `POST /api/v2/tasks/{id}/background-tasks/terminate` | `backgroundTaskTerminateBody {bg_id}` → `backgroundTaskTerminatedSchema {outcome, task}` | outcomes `signalled` / `already_finished`; `unsupported` → 400. |
| `GET /api/v2/tasks/{id}/subagents` | `taskSubagentsSchema` | newest first; `description`/`model` from live meta file; `has_transcript` = live exists check. |
| `GET /api/v2/tasks/{id}/subagents/transcript?agent=` | `subagentTranscriptSchema {agent_id, entries, truncated}` | 400 no `agent`; 404. |
| `GET /api/v2/processes/activity` | `processActivitySchema {rows, sampled_at, window_ms, cpu_cores, total_mem}` | one `ps` per call; polled by the client. |
| `POST /api/aux-hooks/{event}[?aux=N\|?chat=N]` | raw hook JSON body | always `{ok:true}`; see 4.3. |
| `POST /api/v2/tasks/{id}/queue`, `DELETE …/queue`, `GET …/queue`, `POST …/queue/flush` | tasks schemas | call `reconcileQueueFlush` / `deliverKickoffNow` / `pendingFlushAt` / `flushQueuedMessages`. |
| `POST /api/internal/restore` | — | boot: install WS, message queue, `reattachAll` (runs then rearm queues, keepers), `auxManager.reattachAll`. The test harness calls it to make the host adopt a daemon session it seeded. |

---

## 3. Data

### 3.1 Tables owned

`aux_session` (`lib/db.ts`):
```
id PK AUTOINCREMENT, task_id → task(id) ON DELETE CASCADE, kind TEXT ('claude'|'shell'),
label TEXT, cwd TEXT, remote_host TEXT NULL, launcher_name TEXT NULL,
claude_session_id TEXT NULL, status TEXT DEFAULT 'running' ('running'|'stopped'),
activity TEXT DEFAULT 'working' ('working'|'idle'|'needs_input'),
last_user_prompt TEXT NULL, created_at INT DEFAULT unixepoch(), ended_at INT NULL
INDEX idx_aux_session_task(task_id)
```
Writes: insert on create; `status` + `ended_at = CASE stopped THEN unixepoch() ELSE NULL`;
`claude_session_id` (minted at spawn, re-stamped from hooks); `activity`;
`last_user_prompt` (trimmed, capped 2000 chars, NULL on `/clear`); delete on remove.
`activity`/`last_user_prompt` were added by `ALTER TABLE` backfills — same schema, no migration.

`background_task`:
```
id PK, task_id → task CASCADE, bg_id TEXT, type TEXT NULL, status TEXT DEFAULT 'running',
command TEXT NULL, description TEXT NULL, output_path TEXT NULL,
created_at, updated_at (unixepoch), UNIQUE(task_id, bg_id), INDEX on task_id
```
Upsert: `type/command/description = COALESCE(excluded, existing)`, `status = excluded`,
`output_path = COALESCE(existing, excluded)` (keep once known), `updated_at = unixepoch()`.

`subagent`:
```
id PK, task_id → task CASCADE, agent_id TEXT, agent_type TEXT NULL,
status TEXT DEFAULT 'running' ('running'|'completed'), transcript_path TEXT NULL,
created_at, updated_at, UNIQUE(task_id, agent_id)
```

### 3.2 Tables written but owned elsewhere
- `agent_run` (tasks-workspaces/agent-driver): `createRun` per spawn (role, `spawn_settings` snapshot, resume-inherited `last_activity_at`/`cleared_at`); `setRunStatus(running|completed|failed|killed, exit_reason 'signal:N'|'exit:N', duration_ms)` on exit — which also settles background tasks and subagents for the task; `reviveRun` on re-attach. Boot sweep in `lib/db.ts` marks every `running|paused` row `killed`/`stale-on-restart` on a COLD start only; re-attach revives survivors.
- `task`: `idle_closed` (cleared on any spawn; set by the crash breaker), `last_launched_with`, `last_launched_mcp`, `claude_session_id` (cross-harness handoff), `auto_resume_suppressed` (v2 stop/restart), `column_id` + judge verdict (stuck-error parking), `queued_messages` (message queue, via tasks.ts helpers).
- `agent_run` read by the queue: `pending_question`, `bg_task_at`, `last_activity_at`, `queued_compact_at`, `compacted_at`, `cleared_at`, `context_tokens`.
- `notification` via `createNotification` (types used: `session_crashed`).

### 3.3 Settings paths read (never written here)
`terminal.fullscreen`, `terminal.scrollback_rows`, `terminal.bottom_padding_rows`,
`terminal.scroll_sensitivity`, `terminal.remote_control`; `agy.fullscreen`,
`agy.remote_control`, `agy.terminal_sandbox`; `token_saving.afk_timeout_sec`,
`token_saving.cache_1h`, `token_saving.claude_diff_panel`,
`token_saving.clear_context_on_plan_accept`, `token_saving.auto_continue_at_usage_limit`,
`token_saving.auto_compact.context_threshold`; `crash_guard.max_restarts`;
`mcp.stackboard`, `mcp.strict`, `mcp.servers`; `skills.entries`, `plugins.entries`;
`jira.host`, `jira.email`, `jira.api_token`; `theme`; `disabled_hooks`;
`queue.prompt_delay_sec`; launchers + `launcher_roles` (via `resolveInteractiveLauncher`);
agents (`resolveAgents`, for BBot). `terminal.workspace` is client-owned; the host never reads it.

### 3.4 Files on disk

| Path | R/W | Notes |
|---|---|---|
| `$STACKBOARD_PTY_SOCK` ‖ `~/.stackboard/pty-daemon.sock` (Windows: `\\.\pipe\stackboard-pty-daemon-<user>`) | daemon listens | Note: default is under `$HOME`, not beside the DB. |
| `<logsDir>/pty-daemon.log` | append | daemon stdout/stderr (`STACKBOARD_LOGS` ‖ writable root `/logs`). |
| `<processesDir>/pty_daemon-<pid>.json` | write | ledger row `{kind:"pty_daemon", pid, started_at, sock, sessions:[{key,pid,task_id,cwd,started_at}]}`; tmp+rename; rewritten on every spawn/exit; unlinked on exit. `processesDir` = `STACKBOARD_PROCESSES` ‖ `<dir of STACKBOARD_DB>/processes`. |
| `<dir of DB>/bin/<cmd>/StackBoard Sessions` | hardlink | one per launcher command word. |
| `~/.claude.json` | read+write | folder trust `projects.<dir>.hasTrustDialogAccepted=true`, `diffSidebarOpen=false`. |
| `~/.claude/projects/<cwd with / and . → ->/<uuid>.jsonl` | read (exists) | Claude transcript pool; resume decisions. |
| `~/.stackboard/{hooks-settings,hooks-settings-no-idle-compact,aux-hooks-settings,chat-hooks-settings}.json` | via hooks.ts | generated `--settings` files (agent-driver writes them). |
| `<realpath /tmp>/claude-<uid>/<cwd non-alnum→->/<session>/tasks/<bg_id>.output` | read | background task logs; session segment SCANNED. |
| `<parent transcript minus .jsonl>/subagents/agent-<id>.jsonl` + `.meta.json` | read | subagent transcript + `{description, model}`. |
| `<cwd>/.stackboard-drops/<name>[-N]` | write | uploads. Plus append `.stackboard-drops/` to `git rev-parse --git-path info/exclude`. |
| `~/.stackboard/bbot_chat` | mkdir | BBot Chat's cwd. |
| `<host cwd>/bundle.json` | read | `source` for BBot's cwd. |
| `<host cwd>/hooks` | path | `STACKBOARD_HOOKS_DIR` default. |

---

## 4. Background work

### 4.1 Timers and loops

| Where | What | Value |
|---|---|---|
| PtyManager ingest | coalesce `pty.data` emit | flush after 16 ms or when pending ≥ 64 Ki chars |
| PtyManager start (claude, fresh) | first-start fence backstop | 30 s; releases only if the pending auto-rename was never consumed |
| `fenceForClearReinject` | post-`/clear` fence backstop | 30 s |
| `runRenameSequence` | settle delay then poll buffer every 250 ms | settle = caller's (2500 ms from hooks, 250 ms after Codex composer); echo wait 45 s; apply wait 10 s |
| `writeAndSubmit` | echo wait before Enter | 45 s, then blind Enter |
| `renameOnCodexComposer` | wait for `Ask Codex to do anything` | 30 s |
| `restart` ladder | SIGTERM → SIGKILL (pty + raw) → evict | 3 s / 6 s |
| `onceExited` | fallback | 8 s default |
| crash breaker window | consecutive-crash counting | 5 min |
| reply dedup window | CPR/DA duplicates | 200 ms |
| Codex banner gates | ignore banner after boot / after resize | 15 s / 3 s |
| dead buffers | crash replay retention | max 20 entries, process lifetime |
| daemon client | reconnect backoff | 100 ms doubling to 2 s; daemon spawned once per cycle on ECONNREFUSED/ENOENT |
| daemon client requests | timeouts | `list` 5 s, `replay` 30 s |
| daemon watchdog | `id -un` probe | every `STACKBOARD_LOGIN_PROBE_MS` ‖ 60 s; retire after 3 consecutive failures post-first-success |
| daemon retire | tick 50 ms; SIGKILL survivors at 3 s; exit at empty or 6 s | |
| chat stop | raw SIGKILL | 3 s, timer unref'd |
| message queue | settle floor 400 ms; delayed flush `max(400, prompt_delay_sec*1000)`; `deliverWhen` polls every 500 ms for ≤ 90 s | |
| legacy SSE | heartbeat comment | 25 s |

No builtin cron job is owned here. Callers from other subsystems drive: the session sweep
(`lib/auto_compact` `sweepSessions`, ~30 s) calls `rearmStrandedQueueFlush`; the idle
auto-close sweep calls `ptyManager.stop(id, false, {silent:true})` and `hasViewer`.

### 4.2 Event bus

Emitted:
- `run.lifecycle {runId, taskId, status: running|exited|killed}` — on start, on re-attach (running), on exit.
- `pty.data {runId, data, offset}` — coalesced; offset = first char.
- `run.composer_changed {runId, taskId, hasText}` — only when has-text flips.
- `run.input_locked {runId, taskId, locked, reason}`.
- `size.challenge {runId, exceptViewerId?}` — from the now-dead size-lease code; drop or keep inert.
- `task.queue_flushing {taskId, fireAt|null}`.
- `aux.activity_changed {id, taskId, activity}` — also used as "pane changed" for last-prompt edits.
- `chat.changed {id}` — last prompt, session id rotation, exit.
- `task.background_tasks_changed {taskId}`, `task.subagents_changed {taskId}`.

v2 events stream mapping (realtime subsystem): `run.lifecycle|composer_changed|input_locked`
→ resource `run`; `aux.activity_changed` → `aux_session`; `chat.changed` → `chat`;
`task.*` → `task`; `pty.data` and `size.challenge` are deliberately NOT on `/api/v2/events`.

Subscribed:
- message queue: `run.idle` → reconcile; `run.composer_changed` → reconcile;
  `run.input_locked` (unlock only) → reconcile.
- WS: `pty.data`, `run.lifecycle`, `run.input_locked` (runs); manager emitters for the others.
- PtyManager internal emitter `exit {runId, exitCode, signal, status}` (restart, `onceExited`).

### 4.3 Hook-driven writers (calls arrive from agent-driver's hook routes)
- Agent hooks → `recordBackgroundTaskStart` (PostToolUse Bash with `run_in_background` + `backgroundTaskId`), `reconcileBackgroundTasks` (Stop with `background_tasks[]` present — a MISSING field is not an empty list), `settleBackgroundTasksFromPrompt` (UserPromptSubmit `<task-notification>` blocks), `recordSubagent` (SubagentStart/Stop; typed agents only — the early return lives in the hooks route), `takePendingAutoRename` + `renameAfterSettle(…, 2500)` (SessionStart `startup`), `rerender` (SessionStart `startup|resume`), `renameAfterSettle` (SessionStart `clear`), `fenceForClearReinject` (SessionEnd `clear`, Claude, task has `claude_session_id`), `consumeKickoffPrompt`, `reconcileQueueFlush`.
- `/api/aux-hooks/{event}`: body read once as text; `session_id` re-stamps the pane's
  session id. `?chat=N`: `setClaudeSessionId`; SessionStart `source=clear` → clear last
  prompt; else `setLastPrompt(prompt)` (harness notifications ignored). `?aux=N`: re-stamp;
  SessionStart → clear prompt on `clear`, return; UserPromptSubmit → `setLastPrompt`;
  activity: Stop→idle, PreToolUse|Notification→needs_input, else working.

---

## 5. External processes and APIs

No remote HTTP API is called directly by this subsystem (GH tokens come from the
github subsystem's cache; remote-host prep is agent-driver's ssh/remote-runtime helpers).

### 5.1 Managed run launch (`PtyManager.start`)

Spawned by the DAEMON as `bash -c "<line>"` where
`<line> = export K='v'; …; exec <launcher cmd with leading word replaced by the hardlink> <shell-quoted args>`.
`shellQuote`: `''` for empty; bare if `^[A-Za-z0-9_\-./:=@,+]+$`; else single-quoted with `'\''`.

Claude argv (in order): `[--remote-control]` `--settings <hooks file>` `--mcp-config <json>`
`[--append-system-prompt <STACKBOARD_SYSTEM_PROMPT if mcp.stackboard>\n\n<caller prompt>]`
`[--strict-mcp-config]` `[--plugin-dir d]*` `[--plugin-url u]*` `[--add-dir d]*` `[--resume <title>]`.
- `--resume` only if `resolveLocalResume(cwd, title) === "resume"` (heals the pool's duplicate titles, `pty.SweepTitles`); else fresh with the title queued for auto-rename.
- `--mcp-config` JSON: `{"mcpServers":{id:{type:"http",url,headers?,oauth?} | {command,args,env?}}}`; resolved task servers + `extraMcpIds` + extension servers, deduped by id.
- Folder trust seeded for cwd + add-dirs before spawn.

Codex: `writeCodexProfile(...)` args (MCP + prompt on argv, `-p stackboard`) + `codexLaunchArgs({addDirs, resume})`; resume only if the rollout exists. agy: `agyLaunchArgs({addDirs, resume, settingsPath: <cwd>/.agents/settings.json})` + workspace config write. pi: `piLaunchArgs({sessionId, extensionPath, promptFile, skillPaths})` `[--tui-mode regular]` `[--name <title>]`. (Builders live in agent-driver; this subsystem calls them.)

Remote (Claude only): `ssh <ControlMaster opts> -tt <host> 'exec "$SHELL" -lc <quoted "cd <cwd> || { echo …; exit 1; }; <line>">'` with the local spawn cwd = host cwd.

Spawn geometry: cols 120; rows 24 if fullscreen else `terminal.scrollback_rows || 24`.
Daemon meta: `{taskId, cwd, remoteHost, fullscreen}`.

Env exported in the launch line (`launcherEnv`):
`<launcher.env>`, `HOOK_BASE_URL` (= `STACKBOARD_HOOK_URL` ‖ `http://localhost:$PORT|8442`),
`STACKBOARD_HOOKS_DIR` (host cwd `/hooks`, or the remote runtime's), `STACKBOARD_LAUNCHER_NAME`,
`CLAUDE_CODE_ENABLE_TODO_TOOLS=1`, `ANTHROPIC_AUTH_TOKEN` (copied from launcher's
`CLAUDE_CODE_OAUTH_TOKEN` when absent), `ENABLE_PROMPT_CACHING_1H=1` +
`ENABLE_PROMPT_CACHING_1H_BEDROCK=1` (if `cache_1h`), `JIRA_API_TOKEN/JIRA_EMAIL/JIRA_HOST`
(host stripped of trailing `/`; only when all three set), `STACKBOARD_ORCHESTRATOR=1`
(project epic or `orchestratorTools`), `CLAUDE_AFK_TIMEOUT_MS` (`afk_timeout_sec*1000`, 0 →
`2147483647`), `GH_TOKEN` (owner-matched account for the primary repo, if resolvable),
`STACKBOARD_RUN_ID`, `CC_LANGFUSE_TRACE_TAGS`, `STACKBOARD_PI_CONFIG` (+ langfuse env for pi),
`STACKBOARD_REMOTE_CONTROL=1`, `DISABLE_AUTOUPDATER=1` (only when exec'd via the hardlink).
Remote adds fullscreen vars + `COLORTERM` to the exports.

Spawn env (process env, local): `spawnProcessEnv(launcher)` (ambient env; if
`launcher.reset_local_env`, delete `CLAUDE_CODE_OAUTH_TOKEN`, `ANTHROPIC_AUTH_TOKEN`,
`ANTHROPIC_API_KEY`) + launcherEnv-at-that-moment + `TERM=xterm-256color`,
`COLORTERM=truecolor`; delete `NODE_ENV`; Claude: fullscreen on →
`CLAUDE_CODE_NO_FLICKER=1`, `CLAUDE_CODE_ALT_SCREEN_FULL_REPAINT=1`; off →
`CLAUDE_CODE_DISABLE_ALTERNATE_SCREEN=1`. The daemon then strips nesting vars and forces
`TERM` via node-pty's `name`.

Note the TS ordering quirk: the spawn `env` object is built BEFORE `STACKBOARD_RUN_ID` etc.
are set, so those reach the process only through the `export` line. In Go, put them in both.

### 5.2 Other spawns

| Who | Command | Notes |
|---|---|---|
| daemon | `fork/exec` of each spawn message's `file args` with `cwd`, `env`, `cols`, `rows` | `TERM=xterm-256color`; controlling tty, own session. |
| daemon client | `<host executable> scripts/pty-daemon.mjs` detached, stdio → `pty-daemon.log`, env + `STACKBOARD_PTY_SOCK` | Go: `os.Executable()` `pty-daemon` subcommand, `Setsid`, released. |
| daemon watchdog | `id -un` (darwin only), 5 s timeout | numeric output / error = dead session. |
| aux `shell` | `$SHELL -l` ‖ `/bin/zsh -l` (Windows `powershell.exe -NoLogo`) | via daemon key `-id`, rows 32, env + TERM/COLORTERM. |
| aux `claude` | `bash -c` line: `[--remote-control] --settings <aux hooks file> (--resume <uuid> \| --session-id <new>)`; codex bare; agy `[--remote-control] [--conversation id]`; pi guard config | env `STACKBOARD_AUX_ID`; rows 24 fullscreen / 32. |
| chat | daemon PTY under key `-(1<<40) - id`, `bash -c` line (see 2.2.1) | rows 24 fullscreen / 32. |
| terminal local | `loginShell()` in-process, cwd checked to exist | 120x32. |
| terminal remote | `ssh <opts> -tt <host> 'cd <q cwd> \|\| { echo …; exit 1; }; exec "${SHELL:-/bin/bash}" -l'` | in-process. |
| stop | `killWorktreeProcesses(cwd, host)` detached sweep (only paths containing `/.stackboard/worktrees/`) | skipped with `keepWorktreeProcesses`. |
| activity | `ps -ww -eo pid=,ppid=,rss=,time=,command=` (10 s timeout, 8 MiB buffer) | failure → no rows. |
| bg terminate | `lsof -t <log>` → `ps -o pgid= -p <pids>` → `kill(-pgid, SIGTERM)` | skip pgid ≤ 1 and the host's own group; Windows unsupported. |
| uploads | `git -C <cwd> rev-parse --git-path info/exclude` | best effort. |
| remote prep | `sshPreflight`, `ensureReverseTunnel` (+ Playwright port), `syncRemoteRuntime`, `pushSessionSettings`, `resolveRemoteResume`, `ensureRemoteBypassAccepted`, `ensureRemoteFolderTrust`, `ensureLocalPlaywrightMcp`, `pushDroppedFiles` | agent-driver helpers. |

### 5.3 Daemon wire protocol (keep byte-compatible)

Newline-delimited JSON over the socket. Frames are written whole; the reader splits on `\n`.

client → daemon:
```
{t:"spawn",  key, file, args, cwd, env, cols, rows, meta}
{t:"write",  key, data}
{t:"resize", key, cols, rows}          // daemon clamps to ≥2 x ≥1, records cols|0, rows|0
{t:"kill",   key, signal?}             // signal NAME, default "SIGTERM"
{t:"list",   reqId}
{t:"replay", key, reqId}
```
daemon → client(s):
```
{t:"spawned",  key, pid}                               // broadcast
{t:"data",     key, data, offset}                      // broadcast; offset = first char
{t:"exit",     key, exitCode, signal}                  // broadcast; session removed first
{t:"retire",   reason}                                 // broadcast
{t:"sessions", reqId, pid, sessions:[{key,pid,cols,rows,totalBytes,meta}]}   // requester only
{t:"buffer",   reqId, key, data, totalBytes, alive}    // requester only; data ≤ 256Ki chars
```
Duplicate spawn key → ignored (logged). Spawn failure → broadcast `exit {exitCode:1}`
(no `signal` key). Broadcast is skipped when no client is connected (the replay buffer is
still appended). Keys: positive = `agent_run.id`, negative = `-aux_session.id`.

---

## 6. Invariants and traps the Go port MUST preserve

Realtime / transport (source: `docs/claude-notes.md#realtime`, `lib/ws_terminal.ts`)
- **The seed's `fullscreen` flag must not be undone.** It is what makes a Claude terminal scrollable at all: the TUI's mouse-reporting enables are emitted once at init, far outside the 256 KiB replay, so the client re-asserts them locally only when told. Source of truth per session: the value recorded at spawn and carried in daemon `meta` (re-attach keeps it; aux falls back to `kind==claude && terminal.fullscreen` only when meta lacks it).
- **Never claim fullscreen for a shell or an unmanaged-family session that does not track it** — a client asserting mouse reporting on a login shell types escape reports onto the command line.
- **The three wheel/alt-screen fixes are client-side and depend on the host keeping bytes raw**: the host must never strip or rewrite `?1049h` etc.; offsets and replay carry host bytes verbatim (the client strips its emulator copy only).
- `scrollSensitivity` (Settings → Terminal) rides the seed.
- `CLAUDE_CODE_ALT_SCREEN_FULL_REPAINT=1` with fullscreen: a client reconstructing from the last 256 KiB must not replay a stale row as blank.
- **Offsets**: all-time position in UTF-16 code units, minted by the daemon; `data` offset = first char; `buffer` offset = just past last char, covering `[offset-len, offset)`. Replay and offset are read in ONE call. Subscribe before snapshot. A reconnect must splice gap-free (the suite reassembles and compares).
- Go strings are UTF-8: count with `utf16` length, slice by UTF-16 index, and decode PTY bytes with a boundary-safe UTF-8 decoder (carry partial trailing sequences, replace invalid bytes with U+FFFD, as Node does). A slice that splits a surrogate pair emits a lone surrogate in JS; emitting U+FFFD instead preserves the length (1 unit), so offsets stay consistent.
- `MAX_REPLAY` = 262144 chars; buffer may grow to 2x before trimming back to the cap; reads return at most the cap.
- PTY output is deliberately absent from `/api/v2/events`; it rides the WebSocket (and legacy SSE `?pty=1`).
- WS lives on the main port and must keep working through the LAN TLS proxy (which forwards `upgrade`).
- `ensureSeeded` before any `runs` seed or buffer read: a re-attach whose seed failed (`needsSeed`) retries once; only overwrite while `totalBytes == 0`, else it would rewind client dedup.

Paste and submit (source: `#ptyts--ptymanager-and-the-paste-wrap`)
- **A queued message over 1000 UTF-8 BYTES is written as a bracketed paste** (`ESC[200~…ESC[201~`): the tty hands the TUI ≤ 1022 bytes per read and a busy composer keeps only the LAST read (measured: tail-only delivery in most plain trials, zero losses wrapped). Size-gated so one-read slash commands keep typed semantics.
- `writeAndSubmit`: write `pasteWrap(text)`, then send `\r` only after the buffer (after the pre-write high-water mark, whitespace-collapsed, ANSI-stripped) shows the head/tail 60 chars, or 16-char head/tail if ≥ 8, or `[Pasted text #N`; blind Enter after 45 s.
- The four unmanaged families write text + `\r` as two plain writes (no gate) — parity, not an oversight.

Rename fences (source: `lib/pty.ts`, agent-hooks)
- Fresh Claude start: register pending auto-rename and LOCK input ("Naming session…") from spawn; the SessionStart `startup` hook consumes it and calls `renameAfterSettle(…, 2500)`; 30 s backstop unlocks only if never consumed.
- Codex fresh start: anchor on the composer paint (`/Ask Codex to do anything/i`), never on SessionStart (lazy thread → deadlock).
- `runRenameSequence`: type `/rename <title>` via the RAW handle (bypasses fence); wait for whitespace-collapsed echo; on timeout send `\x15` (kill line) and skip; send `\r`; wait for OSC 0 containing the title OR `session renamed to <title>` (Codex); always unlock.
- `/clear` (Claude): SessionEnd `clear` → `fenceForClearReinject` ("Renaming session…", 30 s backstop); SessionStart `clear` → `renameAfterSettle` claims the fence.
- Codex `/clear` detection from the banner `>_ OpenAI Codex (v`: ignore within 15 s of start, within 3 s of a resize (SIGWINCH replays scrollback), and while locked.
- Fence state rides the seed (`input_locked`, `lock_reason`) and live `lock` frames — runs only.
- `cleanup()` always unlocks so a PTY dying mid-rename cannot leave mirrors disabled.

Input path
- `dedupReplies`: N mirrors each answer the TUI's terminal queries; forward the first CPR (`ESC[?…R`) and DA (`ESC[?…c` / `ESC[>…c`) per 200 ms, strip repeats.
- Composer model from user keystrokes: bracketed-paste newlines kept, alt/shift+Enter = newline, CSI incl. SGR mouse reports (`<` must be in the param class `[0-?]`) dropped, SS3 and ESC-x dropped, CR/LF clears, DEL/BS deletes, ^U/^C clear. Emit `run.composer_changed` only on has-text flips. System writes never touch it.
- `isStopping` (between `stop()` and exit) refuses queue writes: a dying PTY must not swallow a successor's kickoff.

Exit and crash (source: `lib/pty.ts`)
- Exit classification: signal 9/15, or exit code 137/143 with no signal → `killed`; 0 → `completed`; else `failed`. Flush pending output BEFORE the lifecycle emit.
- `silentStops` suppress the crash notification for deliberate kills.
- Crash breaker parks via `task.idle_closed=1`, NOT `auto_resume_suppressed` (which would hide the session from the Sessions view). Budget `crash_guard.max_restarts`; 0 parks on first crash; window 5 min; clean/killed exit resets.
- Failed runs keep a dead buffer (≤ 20) so the crash output still replays.
- Stuck-but-alive detection on the 4000-char ANSI-stripped tail, cheap-gated on the chunk containing `login` or `API Error`: auth = `/please\s+run\s+\/login/i` AND `/invalid api key|oauth|api error/i`; else `/API Error:\s*\d{3}/i` (400 → "likely context too long"). Once per run. Parks to `awaiting_user_action` (judge verdict `auto`, Jira column sync) only from `in_progress`/`in_testing`.
- Restart: idempotent per old runId (share the in-flight promise); if pid already dead evict; else SIGTERM, 3 s SIGKILL via handle AND raw `kill`, 6 s evict; respawn `--resume task.claude_session_id` or fresh with `freshTitle`.

Daemon (source: `#the-pty-daemons-login-session-watchdog`, `#process_ledgermjs--processests--the-process-ledger`)
- **Probe the socket before touching it**: connect → live → exit 0; ECONNREFUSED → stale inode → unlink then listen; ENOENT → listen. Unlinking a bound path does not make `listen` fail on POSIX — an incumbent would be stranded. EADDRINUSE stays as backstop. Named pipes: no unlink/mkdir.
- **Retire on login-session death** (darwin): three strikes after a seen-alive probe; broadcast `retire`; SIGTERM all; SIGKILL survivors after 3 s so every `exit` frame still goes out (Claude's TUI traps SIGTERM; a missing frame left a frozen, keystroke-eating terminal); exit when empty or 6 s; unlink socket. Born into a dead session: stay up, log once, keep probing.
- Client side: exits between `retire` and close are collected; on the replacement daemon's connect, `resumeRetired(runIds)`. **The only exception to "the server never resumes a conversation by itself."** `retireResumeTitle`: not archived, no `orchestrator` meta, not `auto_resume_suppressed`, role absent or `worker`, column in `in_progress`/`in_testing`, title = `task.claude_session_id ‖ run.claude_session_id`. One notification names what came back and how many stayed stopped.
- Strip Claude nesting vars from the daemon's own env and EVERY spawn env: `CLAUDECODE`, `CLAUDE_CODE_CHILD_SESSION`, `CLAUDE_CODE_SESSION_ID`, `CLAUDE_CODE_ENTRYPOINT`, `CLAUDE_CODE_SSE_PORT`, `CLAUDE_JOB_DIR`; delete `AWS_PROFILE`/`AWS_REGION` only when empty. Otherwise `claude` thinks it is nested and never persists its transcript (resume silently breaks).
- `restart` of the host never touches the daemon; SIGTERM/SIGINT to the daemon exits without killing children explicitly (closing the masters hangs them up) — that is the one path that drops sessions.
- Ledger row rewritten on every spawn/exit, never by a timer; no sweeper anywhere.
- Re-attach (`reattachAll`): skip negative keys, skip sessions without meta, skip ones already held; `reviveRun`; park frames until the replay seed lands (30 s timeout), then drain offset-deduped; emit `run.lifecycle running`. Never spawns or `--resume`s.
- `STACKBOARD_LOGIN_PROBE_MS` exists for the test only.

Launch (source: `#process_namemjs--what-activity-monitor-calls-us`, `lib/pty.ts`)
- Exec sessions through a HARDLINK named `StackBoard Sessions`, ONE DIRECTORY PER LAUNCHER COMMAND (`<binDir>/<basename of word, non [\w.-] → _>/`): a shared link re-pointed by another harness turned live Claude sessions' bundled grep into the wrong binary. Refresh every spawn via link-to-temp + rename; skip if same dev+inode; fall back to the real path on any error (EXDEV, unwritable) or if the target starts with `#!`. Resolve symlinks first. Names ≤ 31 chars.
- `DISABLE_AUTOUPDATER=1` only when the hardlink is used (claude would otherwise run the wrong updater). Remote launches never use the link.
- `NODE_ENV` deleted from every session env (inherited production mode breaks `npm ci` devDependencies in worktrees).
- `ensureClaudeFolderTrust`: read fresh, set only the keys, write nothing if unchanged, tmp (`<path>.sb-trust.<pid>.tmp`) + rename; skip if `~/.claude.json` missing/unparseable; `diffSidebarOpen=false` unless `claude_diff_panel`.
- `--remote-control` goes FIRST in argv (its optional NAME would eat the next word).
- Two `--settings` do not merge (last wins) → env-reset is spliced into the one hooks file; a second `--append-system-prompt` overrides — concatenate into one.
- Cross-harness launcher swap: compare the previous launcher's kind; carry the conversation via `transferSession` (agent-driver) or drop the stale key (`task.claude_session_id = NULL`) and start fresh with the task's title. Only stamp `last_launched_with` when the spawn ran under the task's own launcher.
- Never hand Claude argv (`--settings`, `--session-id`) to a Codex launcher; aux/chat Codex panes launch bare.
- Resume by uuid only when `<pool>/<uuid>.jsonl` exists (`--resume` on an unknown id pops a picker); otherwise mint and pin `--session-id`.
- Session id rotation: hooks re-stamp the live `session_id` (aux writes the row; chat fans out `chat.changed` because the client holds the only durable copy).
- Fullscreen spawns at 24 rows; tall grid at `scrollback_rows||24`; cols 120. Resize clamps to ≥ 20 cols, ≥ 8 rows.
- `rerender`: nudge cols-1 then back (two SIGWINCHs) on SessionStart `startup|resume`; no-op at ≤ 20 cols. Re-sending the same size is not a SIGWINCH.
- `stop()` sweeps worktree processes unless `keepWorktreeProcesses` (a successor spawned into the same worktree would be killed by the delayed sweep). Guard is "path contains `/.stackboard/worktrees/`" — test fixtures deliberately use a cwd outside the checkout.

Unmanaged families (source: `lib/aux_sessions.ts`, `lib/chat.ts`, `lib/terminal.ts`, `#the-terminal-page--…`)
- Terminals and Managers are in-process PTYs: they DIE with the host and their ids are a process-local counter starting at 1. Chats (2026-12-20) live on the daemon like a run, each with a `chat_session` row: a host restart or upgrade re-attaches the same process (`chat.ReattachAll`, `Start` waits for it at boot); a row the daemon lost (a reboot) is dropped — an agent chat started again on its own launcher, resuming its conversation, a Terminal page chat re-opened by the client from its stored uuid.
- Aux panes live on the daemon under key `-id` (never collide with run ids); boot re-attaches rows the daemon still holds and flips every other `running` row to `stopped`.
- Shell stop = SIGHUP; Claude = SIGTERM. `expectStop` marks deliberate kills so exit 129 (128+1) is not a crash. Aux crash = not expected, no signal (exit > 128 counts as a signal), exit ≠ 0 → `crashed` (in-memory).
- Chat exit emits `chat.changed` AFTER removing the session, so the refetch no longer lists it.
- Chat stop escalates to SIGKILL by raw pid after 3 s (node-pty's kill no-ops when the leader detached).
- Aux create/resume on a remote repo throws; aux cwd always resolved server-side.

Message queue (source: `lib/message_queue.ts`)
- One HEAD message per idle (`run.idle`), each its own turn; pop BEFORE writing, prepend back on a failed write.
- `canSendNow`: live, not stopping, not input-locked, (not working OR parked on a bg task OR head starts with `/`), no `pending_question`, no typed-but-unsent composer text. Re-checked at fire time.
- `canSendKickoffNow`: same minus the working heartbeat (a booting TUI's repaints keep it warm).
- `parkedOnBgTask`: `last_activity_at - bg_task_at <= 1` (seconds).
- Kickoff marker: the next UserPromptSubmit is the programmatic kickoff → hooks skip the → in_progress move (`markKickoff:false` for Manager injects).
- Prune a stale auto `/compact` (exact prompt string) unless still warranted (parked column, not compacted/cleared, context ≥ threshold).
- Pending timers live on a process-global map; listeners installed once.

Background tasks and subagents (source: `#background_tasksts`, `#subagentsts`)
- Claude Code has NO background-task hook: start = PostToolUse Bash; completion = absence from Stop's list; run end settles all; a Stop without the field is NOT an empty list.
- A `monitor` reported `running` is SERVED as `watching` (stored verbatim).
- Log dir session segment is SCANNED (resumed/cleared sessions adopt an older id's dir). `bg_id` must match `^[A-Za-z0-9_-]+$`. Tail by seeking, never reading the whole file.
- Reconcile emits only when served fields changed (every `task` frame makes clients refetch a large task list).
- Terminate signals the process GROUP holding the log open; three outcomes; never pgid ≤ 1 or the host's group.
- Subagent transcript: `<parent minus .jsonl>/subagents/agent-<id>.jsonl` (SubagentStop's `agent_transcript_path` wins); `has_transcript` live; meta read live; 4 MiB tail, drop first partial line when clipped, last 400 entries, each text clipped at 4000 chars + `…`.

Process activity (source: `#process_activitymjs--the-activity-monitor`)
- CPU % is a DELTA of `ps -o time` against the previous read (first sighting → null), one decimal, % of one core; RSS KiB → bytes; tree order with depth; roots by kind order `host, server, pty_daemon, session, client, child`; in-process sessions tagged `session` with their label; the answering host tagged `server`/`self` even without a ledger row; desktop client by path regex.

Dead code to decide on
- `resizeClaim` / `releaseSize` / `size.challenge` (multi-viewer size lease) has no caller since the web UI was deleted; `hasViewer()` therefore always returns false (auto-compact and idle-close read it). Port `hasViewer` as false or drop both sides together.

---

## 7. Node/TS dependencies → Go

| Node/TS | Use | Go |
|---|---|---|
| `node-pty` | spawn/resize/kill/onData/onExit | `github.com/creack/pty` (`StartWithSize`, `Setsize`); kill via `syscall.Kill(pid, sig)` (pid, not group); exit via `ProcessState`/`syscall.WaitStatus` (report `signal` when signaled, else `exitCode`); set `TERM=xterm-256color` explicitly. |
| node-pty UTF-8 decoding | strings from bytes | stdlib `unicode/utf8` boundary-safe decoder (hold back incomplete tail). |
| JS string length (UTF-16) | offsets | stdlib `unicode/utf16` (count runes > 0xFFFF as 2). |
| `ws` | WebSocket server | `github.com/coder/websocket` (or gorilla/websocket). |
| `net` Unix socket / named pipe | daemon transport | stdlib `net` (`unix`); Windows pipe: `github.com/Microsoft/go-winio` if Windows is in scope. |
| NDJSON framing | daemon | stdlib `bufio.Reader.ReadBytes('\n')` (lines can exceed 1 MiB; do not use a default `Scanner`). |
| `EventEmitter` bus | events | the realtime subsystem's Go bus. |
| `@xterm/headless` | `?format=text` + ghost suggestion | `github.com/charmbracelet/x/vt` (needs faint/dim cell attr) or `github.com/hinshun/vt10x`. |
| `better-sqlite3` | tables | `modernc.org/sqlite` (core-data). |
| `zod` | request/response validation | hand-written structs + validation (or the project's chosen validator); keep error envelope. |
| `crypto.randomUUID` | session ids | stdlib `crypto/rand` + format, or `github.com/google/uuid`. |
| `fs.linkSync/renameSync/realpathSync/statSync` | hardlinks | stdlib `os.Link`, `os.Rename`, `filepath.EvalSymlinks`, `syscall.Stat_t` (dev/ino). |
| `child_process.spawn(detached)` | daemon spawn, sweeps | stdlib `os/exec` + `SysProcAttr{Setsid:true}` + `Process.Release()`. |
| `execFileSync` (`id`, `ps`, `lsof`, `git`) | probes | stdlib `os/exec` with `context.WithTimeout`. |
| `process.kill(pid, 0)` | liveness | `syscall.Kill(pid, 0)` (ESRCH = gone). |
| `Request.formData()` | uploads | stdlib `mime/multipart` / `r.ParseMultipartForm`. |
| `setTimeout`/`setInterval` | timers | stdlib `time.AfterFunc`, `time.Ticker`. |
| `globalThis` singletons / HMR backfills | dev reload | not needed — plain package-level singletons; drop `syncTitle` stub and prototype re-pointing. |
| `process._getActiveHandles` upgrade hijack | WS install | not needed — register the path on the Go mux; the strangler reverse-proxies other upgrades (stdlib `httputil.ReverseProxy` handles `Upgrade`). |
| `os.cpus().length`, `os.totalmem()` | activity | `runtime.NumCPU()`; `golang.org/x/sys/unix` `SysctlUint64("hw.memsize")` on darwin. |
| SSE `ReadableStream` | legacy stream | stdlib `net/http` + `http.Flusher`. |

---

## 8. Dependencies on other subsystems

- **core-data**: `getDb` (all three owned tables), `getSettings`/`resolveInteractiveLauncher`/`resolveLauncher`/`launcherKind`, `paths` (`binDir`, `logsDir`, `processesDir`), `createNotification` (`session_crashed`).
- **tasks-workspaces**: `getTask`, `workspacesWithRepo`, `workspaceDir`, `resolveTaskCwd`, `getRepo`, `sessionTitleFor`, `sessionDisplayName`, `setIdleClosed`, `setTaskLastLaunched(Mcp)`, `setClaudeSessionId`, `setAutoResumeSuppressed`, `moveTask`, `recordJudgeVerdict`, `mcpSignatureFor`, `resolveTaskMcpServers`, `resolveTaskExtras`, `stackboardMcpServer`, `toResolvedMcpServer`, queue storage (`getQueuedMessages`, `removeQueuedMessage`, `prependQueuedMessages`), `isHarnessNotification`; runs: `createRun`, `getRun`, `latestRunForTask`, `listRunsForTask`, `reviveRun`, `setRunStatus`, `isStandingRole`, `isTransientRole`, `clearQueuedCompact`; `spawnSnapshot`.
- **agent-driver**: hook routes (callers of rename/fence/rerender/bg/subagent/queue functions), `hooks.ts` (`buildResetEnv`, `resolve{Session,Aux,Chat}HooksConfigPath`), harness builders (`codex.ts`, `agy.ts`, `pi.ts`), `session_handoff` (`transferSession`, `saveHandoffCarry`), `sessionResume` (`poolDirForCwd`, `resolveLocalResume`), `ssh.ts`/`remote_runtime.ts`, `concurrency` (`markRunWorking`, `extendRunWorking`, `workingRunIds`), `auto_compact.idleCompactBlockReason`, `agents.resolveAgents`, `manager.ts` (WS `manager` family; `markActed`; `isVoidedManagerRequest`), `oneshot`/`llm` (consume `buildLaunch`, `spawnProcessEnv`, `stackboardLauncherEnv`), `launcher_swap`, `claude_oauth`.
- **realtime-cli-packaging**: event bus (`emit`/`on`/`onAny`), v2 events mapping, process ledger (`registerProcess`, `listProcesses`), token gate in front of HTTP + upgrade, TLS proxy forwarding upgrades, `/api/internal/restore` boot sequencing, CLI (uses legacy buffer/feedback/stream), test harness.
- **github-outbound**: `ghTokenForOwnerSync`, `ownerFromGithubUrl` (GH_TOKEN pinning).
- **orchestrator-flows**: callers of `start` (with `role`, `launcherName`, `appendSystemPrompt`, `orchestratorTools`, `extraMcpIds`), `stop(…, {keepWorktreeProcesses})`, `onceExited`, `liveRunIdForTask`, `deliverKickoffNow`; reads `task.orchestrator` JSON in start and retire-resume.
- **slack-jira-people**: `onColumnChange` (stuck-error parking); `settings.jira` exported to sessions.
- **google-monitoring-extensions**: `extensionMcpServers(kind)`, `langfuseTaskTags`, `langfuseClaudeEnv`.
- Inbound call volume: `ptyManager` is called from ~55 files across subsystems (most used: `liveRunIdForTask` ×52, `stop` ×30, `start` ×19, `getBufferState` ×14).

---

## 9. Tests

The suite is `go test` against one throwaway host (`conformance/host.go`: temp
`STACKBOARD_DB`, `STACKBOARD_SETTINGS`, `STACKBOARD_PTY_SOCK`, `STACKBOARD_LOGS`, …).
`conformance/seed.go` `SeedRun` INSERTs an `agent_run`, spawns a fixture PTY by
speaking the DAEMON PROTOCOL directly on `STACKBOARD_PTY_SOCK` (`/bin/sh -c 'printf
STACKBOARD_TEST_PTY_READY; exec cat'`, meta `{taskId, cwd, remoteHost:null,
fullscreen:false}`), then `POST /api/internal/restore` so the host adopts it. So the Go
side must keep: the daemon protocol, `STACKBOARD_PTY_SOCK`, and restore-triggered re-attach.

HTTP / WebSocket black-box (directly usable as conformance):
- `test/ws-terminal.test.mjs` (now `conformance/ws_terminal_test.go`) — runs family: seed frame carries replay; input echoes; resize accepted; offsets monotonic; drop + reconnect reassembles byte-for-byte vs `/api/runs/{id}/buffer`; works through the TLS proxy; input fence (`SessionEnd` clear hook → `lock` frame; late attach seeds `input_locked:true` with same reason); aux family (seed, input, contiguous offsets, reconnect splice, stopped pane still upgrades with `running:false`); terminals family (same); SessionStart `resume` → `rerender` delivers a SIGWINCH and returns to the real width.
- `test/api-v2/sessions.test.mjs` — terminals create/list/stop, message, task-scoped cwd + filter, 400s (no repo/task, non-integer id, bad resize); aux list-all, create live, last prompt via aux hook, list/get agree, message, 409 dormant, resume then stop, delete, 400 no workspace, 400 blank label; chats list shape, 400s, `bbot` builtin, 404 stop / 409 message when not live; manager pool (owned elsewhere).
- `test/api-v2/runs.test.mjs` — v2 buffer equals legacy buffer byte-for-byte; covers `[offset-len, offset)`; unknown run → empty; settings fields dropped; feedback delivers / 409; resize / 409; uploads; restart mints new run / 404; launcher swap; restart fresh on `/clear` with changed spawn settings; stop parks + 409.
- `test/paste-wrap.test.mjs` — via queue + `queue/flush` into a raw-mode `cat`: >1000-byte message wrapped verbatim in markers; short one not.
- `test/background-tasks.test.mjs` — hook-driven recording, adoption, completion by absence, missing field = no news, terminal status kept, path-like id refused, `<task-notification>` settle, terminate (real process group), already-finished, unsupported/404, log route 200/404/400, monitor → `watching`, watch does not hold `working`, session end settles.
- `test/subagents.test.mjs` — record at start with derived path, finish at stop, transcript parse, typeless SubagentStop ignored, swept transcript reported gone, 404.
- `test/last-prompt.test.mjs` — aux pane bar via `/api/aux-hooks` (prompt, harness notifications ignored, `/clear` drops); partly source pins for the chat seam.
- `test/events-v2.test.mjs`, `test/smoke.test.mjs`, `test/cli-v2/cli.test.mjs`, `test/api-v2/tasks.test.mjs`, `test/api-v2/processes.test.mjs` — touch `/api/events/stream`, legacy buffer/feedback (CLI goldens), activity route.

Daemon-process tests (spawn `node scripts/pty-daemon.mjs` directly — need a harness switch, e.g. an env var naming the daemon command, to run the Go `stackboard pty-daemon`):
- `test/pty-daemon-handoff.test.mjs` — live incumbent → newcomer exits; stale inode unlinked; absent socket bound.
- `test/pty-daemon-retire.test.mjs` (darwin) — fake `id` on PATH: retire frame + exit per session + exit 0; SIGTERM-trapping child SIGKILLed and its exit frame still sent; born-dead stays up and logs once.
- `test/pty-daemon-ledger.test.mjs` — registers on listen, names itself on `list`, spawn/exit rewrite sessions, unregisters on SIGTERM.

Pure-module unit tests (import `.mjs`/`.ts` directly — re-express as Go unit tests):
`test/process-name.test.mjs`, `test/process-activity.test.mjs`, `test/retire-resume.test.mjs`,
`test/platform/daemon_socket.test.mjs`, `test/platform/binaries.test.mjs` (probe parsers),
`test/ghost-suggestion.test.mjs` (`render_buffer.ts`), `test/spawn-settings.test.mjs`.

Source pins (grep `lib/*.ts` text; NOT portable as conformance — re-pin the same rules as Go unit tests on the launch builder):
`test/chat-stop-escalation.test.mjs`, `test/chat-resume-argv.test.mjs`,
`test/launcher-auth.test.mjs`, `test/todo-tools-env.test.mjs`, `test/jira-session-env.test.mjs`,
`test/codex-launch-argv.test.mjs`, `test/agy-launch-argv.test.mjs`, `test/agent-teams-off.test.mjs`,
`test/codex-hook-trust.test.mjs`. Recommended: a Go table test `launch_test.go` asserting
argv/env for each (harness × family × fullscreen × resume) combination, which covers all of them.

---

## 10. Proposed Go layout and port order

```
internal/termbuf     rolling replay + UTF-16 offset math + boundary-safe UTF-8 decoder (shared by all)
internal/ptyd        daemon: wire types, server (`stackboard pty-daemon`), client (RemotePty, reconnect,
                     spawn-if-absent, retire collection), socket handoff, watchdog, ledger row
internal/launch      buildLaunch/buildRemoteLaunch, shellQuote use, launcher env, spawn env, fullscreen env,
                     remote-control args, mcp-config JSON, restraint args, folder trust, pasteWrap,
                     process-name hardlink (procname.go), nesting-env strip
internal/runpty      PtyManager (managed runs): start, wire/ingest/coalesce, reattach, fences/rename,
                     composer, reply dedup, stuck/crash detection, restart, retire-resume, buffer state,
                     dead buffers
internal/panes       aux (DB-backed, daemon keys -id), chat (in-process), terminal (in-process)
internal/wsterm      WebSocket endpoint + source table
internal/msgqueue    queued-message delivery
internal/bgwork      background_task + subagent tables, log/transcript tails, terminate
internal/procinfo    Activity Monitor builder + ps runner
internal/vtrender    ?format=text renderer + ghost-suggestion label
internal/httpapi     handlers for sections 2.1–2.6 (or per-package Register(mux))
```
Skipped on purpose: a `Source` interface hierarchy beyond the five-row table, and the size
lease (dead). Add either only if a caller appears.

Port order (each step gated by the tests named):
1. `termbuf` with unit tests for UTF-16 counting, surrogate splits, 2x trim, decoder carry.
2. `ptyd` daemon, protocol byte-compatible with the existing TS client. It can replace
   `scripts/pty-daemon.mjs` under the TS host before anything else moves (point the TS
   client's spawn at the Go binary). Gate: the three `pty-daemon-*` tests (harness switch)
   + `ws-terminal` + `paste-wrap` still green against the TS host on the Go daemon.
3. `launch` + `procinfo` + `vtrender` as pure libraries with Go unit tests (replaces the source pins).
4. `panes`: terminals and chats (in-process, self-contained) → strangler routes
   `/api/v2/{terminals,chats}/**`, `/api/{terminals,chats}/{id}/ws`, and `/api/aux-hooks?chat=`
   to Go. Gate: sessions + ws-terminal terminals family.
5. `panes`: aux sessions as a SECOND daemon client (negative keys only). Requires removing
   `auxManager.reattachAll()` from the TS restore route in the same change, or both hosts
   adopt the same PTY. Route `/api/v2/aux-sessions/**`, `/api/aux-sessions/{id}/ws`,
   `/api/aux-hooks?aux=`. Gate: sessions + ws-terminal aux family.
6. `bgwork` + `procinfo` routes (read-mostly; writers are called from the hooks route, so
   either expose them over an internal endpoint to the TS hooks route or move with agent-driver).
7. `runpty` + `msgqueue` + `wsterm` runs family + legacy buffer/feedback/stream + v2 runs
   terminal routes — LAST and together with agent-driver's hook routes: `PtyManager` is an
   in-process singleton called from ~55 files (hooks, orchestrator, queue, auto-start),
   and its fences/composer/queue state cannot be split across two processes. Gate: the
   whole list in section 9.

Strangler notes: the Go front can route the WS upgrade per family (reverse-proxying the rest
to TS); positive/negative daemon keys let two hosts share one daemon only while each adopts
strictly its own sign; `/api/internal/restore` must trigger re-attach on whichever host owns
a family.
