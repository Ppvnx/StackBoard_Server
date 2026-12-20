# Porting spec: agent-driver

The agent driver is how the host learns what a coding-agent session is doing and how it pushes that
session along, without ever parsing the terminal. It has five parts:

1. **Hooks.** Claude Code (and Codex, agy and pi, through their own adapters) POSTs each lifecycle
   event to `/api/agent-hooks/<event>`. That route is the board's main state machine.
   `/api/manager-hooks` and `/api/aux-hooks` are two smaller sinks for sessions that are not tasks.
2. **The `stackboard` MCP server** (stdio, one process per session). It gives the agent tools
   (`mark_*`, `pr`, `slack_post`, the outbound queues, the orchestrator `finish_*` / `report_*` tools,
   …). Every tool is a thin HTTP relay back into the host, mostly to `/api/agent-hooks/AgentState`
   and `/api/mcp/*`.
3. **One-shot LLM calls.** The Judge and every other single-turn agent go through the same three
   backends: an Anthropic `/v1/messages` POST, an OpenAI-compatible `/chat/completions` POST, or
   `claude -p`. Each call leaves a row in `oneshot_run`.
4. **The Manager pool.** These are ephemeral, worktree-less interactive `claude` PTYs, each fed one
   notification. They run in-process (not on the PTY daemon) and are recorded in `manager_run`.
5. **Harness adapters.** These write config and resume files for codex, agy and pi, and handle remote
   SSH sessions (reverse tunnel, runtime bundle) and cross-harness conversation handoff.

The PTY spawn itself, terminal streaming and the message queue belong to **pty-terminals**. This
subsystem provides the argv, env, settings files and hook semantics that subsystem consumes.

Throughout, "TS" means the current host and "Go" means the port.

---

## 1. Files in scope

Line counts are total lines, including comments. Comments are dense: about 30–45% of most files.

### Primary (named in scope)

| Path | Lines | Role |
|---|---:|---|
| `lib/hooks.ts` | 600 | Builds the per-session `--settings` file: the base hooks JSON plus the disabled-hook filter, the platform resolve, the env reset, the theme pin and the token-saving flags. Holds the `HOOKS` registry behind `GET /api/v2/hooks` and `buildResetEnv`. |
| `hooks/settings.json` | 162 | Full hook set for task sessions. Every event `curl`s `/api/agent-hooks/<event>?run=$STACKBOARD_RUN_ID`. |
| `hooks/manager-settings.json` | 59 | Manager sessions: the outbound guard (`?guard=1`) plus Stop/Bash/UserPromptSubmit to `/api/manager-hooks?manager=$STACKBOARD_MANAGER_ID`. |
| `hooks/aux-settings.json` | 79 | Aux panes: the guard plus activity events to `/api/aux-hooks?aux=$STACKBOARD_AUX_ID`. |
| `hooks/chat-settings.json` | 39 | Terminal-page chats: the guard plus UserPromptSubmit/SessionStart to `/api/aux-hooks?chat=$STACKBOARD_CHAT_ID`. |
| `app/api/agent-hooks/[event]/route.ts` | 1812 | **The state machine.** Run resolution, heartbeat, judge trigger, lane moves, notifications, /clear and /compact bookkeeping, the AgentState sink for `mark_*`, the outbound and doc-write guards. |
| `app/api/manager-hooks/[event]/route.ts` | 68 | Per-Manager busy/idle and session-id stamping. |
| `app/api/aux-hooks/[event]/route.ts` | 113 | Aux-pane activity dot and last prompt, chat last prompt, live Claude session id. |
| `app/api/mcp/{action-result,audit,blocked,design,pastebin,plan,pr-review,prd,review-round,slack,verify}/route.ts` | 984 total | HTTP side of the MCP tools (mostly orchestrator stage tools, plus the clipboard and `slack_post`). |
| `mcp-servers/agent-state/server.mjs` | 1960 | The local stdio MCP server (MCP SDK + zod). About 90% of it is tool descriptions the model reads. |
| `mcp-servers/agent-state/server.standalone.mjs` | 1434 | Dependency-free twin for **remote** (SSH) sessions: hand-rolled newline JSON-RPC. Same tools minus `share_file` and `generate_image`. |
| `lib/judge.ts` | 410 | Finds and parses the last user/assistant exchange in a transcript (Claude, local or over ssh). Dispatches to the codex, agy and pi readers. Builds the Judge's derived prompt inputs. |
| `lib/oneshot_agent.ts` | 236 | Generic one-shot runner: renders templates, keeps a 64-entry LRU, picks a backend, parses declared outputs, logs the call. |
| `lib/llm.ts` | 409 | `runOneShot` (free text) and `streamAgent` (`claude -p --output-format stream-json`, with progress events). |
| `lib/llm_backends.ts` | 421 | The three backends: `callViaApi`, `callViaOpenAi` (per-provider reasoning switches), `callViaCli`. |
| `lib/oneshot_log.ts` | 233 | The `oneshot_run` table: insert (capped at 2000 rows), list, `oneshotFailureStreak`, Langfuse trace. |
| `lib/concurrency.ts` | 374 | Per-run "working" heartbeat map, permission-parked set, the `concurrency_sample` table and stats. |
| `lib/manager.ts` | 843 | The Manager pool: spawn, paste (echo-gated Enter), queue, retire, preempt, hook callbacks. |
| `lib/manager_context.ts` | 247 | Pre-renders a task's context sections into the Manager kickoff prompt. |
| `lib/manager_run_log.ts` | 107 | The `manager_run` table (capped at 500 rows; a pruned row deletes its transcript). |
| `lib/auto_start.ts` | 406 | `wake()`, the shared "inject a prompt into a task session" path; Manager dispatch; `renderTemplate`. |
| `lib/codex.ts` | 661 | Codex profile TOML (hooks + carried hook trust), per-session `-c` argv, launch args, rollout reader for the judge, Langfuse turns. |
| `lib/agy.ts` | 674 | agy `.agents/` workspace config (hooks.json, settings.json, plugin with MCP + skills), launch args, transcript reader, `/usage` parser, workspace trust. |
| `lib/pi.ts` | 311 | pi launch args, per-run extension config files, session-file locator, transcript reader. |
| `lib/ssh.ts` | 654 | ssh ControlMaster wrapper, remote exec, preflight, key and tool install, the supervised reverse tunnel, worktree process sweep. |
| `lib/remote_runtime.ts` | 538 | Stages the runtime bundle on a remote host, the per-session settings push, file drops, remote trust and bypass seeding, remote resume resolution, the local Playwright MCP for remote sessions. |
| `lib/session_handoff.ts` | 260 | Cross-harness handoff, filesystem half: read any harness's session into `{role,text}[]` and write it as the target's native session. |

### Adjacent leaves (only these modules import them, so port them with this subsystem)

| Path | Lines | Role |
|---|---:|---|
| `lib/platform/hooks.mjs` | 175 | Per-platform hook command resolve. PreToolUse takes the **exec form** on every platform (fail closed); on win32 every command does. |
| `hooks/post-hook.mjs` | 152 | Exec-form report hook: drains stdin, POSTs, relays deny/block, retries on ECONNREFUSED. **Denies a PR-mutating Bash command locally when the host is unreachable.** |
| `hooks/agy-hook.mjs` | 445 | agy hook adapter. Maps agy events onto Claude's names, debounces context/model reports, applies the guard. |
| `hooks/pi-extension.mjs` | 390 | pi extension loaded with `-e`. **It must stay JavaScript**, because pi loads it in-process. |
| `hooks/statusline-command.sh` / `.mjs` | 654 / 273 | Statusline. POSTs `/api/runs/context` and `/api/runs/model` (pty-terminals routes). Keep as shipped files. |
| `hooks/langfuse/langfuse_hook.py` | — | Vendored Langfuse transcript hook, appended to Stop/SessionEnd when tracing is on. Keep as a file. |
| `lib/judgePrompt.ts` | 88 | `JUDGE_MANAGER_ADDENDUM` text. |
| `lib/oneshot_health.mjs` | 16 | `ONESHOT_FAIL_THRESHOLD = 3`. |
| `lib/manager_runs.ts` | 142 | Parses a Manager transcript for `GET /api/v2/manager-runs/{session}`; deletes transcripts. |
| `lib/manager_preempt.ts` | 113 | Kill-and-void of Managers when the user acts first or runs `/clear`; the `x-stackboard-manager` header check. |
| `lib/auto_start_gate.ts` | 83 | Per-task auto-start claim (15 s TTL), `isAutoStartBusy`. |
| `lib/codex_mcp.mjs` | 88 | TOML inline encoders and the `-c mcp_servers.<id>=…` argv builder. |
| `lib/session_handoff.mjs` | 288 | Pure handoff leaf: tail/flatten/unwrap/newSince, codex and pi readers, the pi handoff writer. |
| `lib/claude_to_codex.mjs` | 143 | Pure: Claude transcript entries → messages → Codex rollout rows. |
| `app/api/v2/{manager,manager-runs,oneshot-runs,hooks,ssh-hosts}/**/route.ts` | 336 total | The v2 surface (§2.3). |

Partly here: `lib/manager_decisions.ts` (158). `latestManagerRunPerActiveTask` and
`clearManagerDecisions` are called from here, but the decision log is written by the CLI routes in
tasks-workspaces.

---

## 2. HTTP surface

There are **26 route files and 29 method handlers**.

**Auth.** Every route sits behind the host token gate (realtime-cli-packaging). Requests from
loopback or the machine's own interface addresses pass with no token; anything else needs
`Authorization: Bearer`. **Remote SSH sessions reach the host through `ssh -R`, so their hooks and
MCP calls arrive from loopback. The Go gate must keep treating that traffic as local.** No route here
has auth of its own.

**Error shapes.**
- **Legacy hook and `/api/mcp/*` routes.** These return plain JSON (`NextResponse.json`). Errors are
  `{error:"…"}` with 400 or 404.
- **`/api/v2/*` routes.** These use the v2 kit: zod request/response validation, the standard v2
  error envelope, `invalidRequest` → 400, `notFound` → 404, `conflict` → 409. Schemas live in
  `lib/api_v2/schemas/{sessions,runs,config}.ts`.

### 2.1 Hook sinks (called by `curl` from inside agent sessions)

All three are `POST`, take a JSON body (Claude Code's hook payload) and **always answer 200**. A hook
must never fail a turn. Hook commands use `curl --max-time 10`.

#### `POST /api/agent-hooks/{event}`

Query parameters:
- `run=<digits>` is the managed run id stamped at spawn.
- `guard=1` marks a non-task session that only wants the outbound guard.

The events are Claude Code's: `PreToolUse`, `PostToolUse`, `Stop`, `StopFailure`, `Notification`,
`UserPromptSubmit`, `SessionStart`, `SessionEnd`, `PreCompact`, `PostCompact`, `SubagentStart`,
`SubagentStop`. There is also a synthetic **`AgentState`**, posted by the MCP `mark_*` tools with
body `{cwd, state, reason}`.

**Response contract.** The response is a byte contract, because the shell hooks `grep -F` it:
- **Default.** `{"ok":true}`. A PreToolUse adds `"decision":"allow"`: `{"ok":true,"decision":"allow"}`.
- **Deny (PreToolUse).** `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"…"}}`.
  The hook command relays stdout to Claude Code only when it contains `hookSpecificOutput`.
- **Block (PreCompact).** `{"decision":"block","reason":"StackBoard: …"}`. The hook relays it only
  when the output contains the literal `"decision":"block"`, **so the JSON must be compact.** Any
  space after the colon breaks the block.
- **Guard (`?guard=1`).** The deny shape, or `{"ok":true}` with no `decision` field.

**Processing order.** Order matters, because later steps read state that earlier ones wrote. Keep it.

1. **Parse.** Parse the body. On failure, return the default response.
2. **Normalize agy fields.**
   - `conversationId` → `session_id`.
   - `transcriptPath` → `transcript_path`.
   - `workspacePaths[0]` → `cwd`.
   - `lastUserInput` → `prompt`.
   - `toolCall.name == "run_command"` becomes `tool_name = "Bash"` with
     `tool_input.command = toolCall.args.CommandLine`.
   - `toolCall.name == "ask_question"` becomes `AskUserQuestion` with
     `tool_input.questions = args.questions`.
   - Any other `toolCall.name` is copied to `tool_name`.
3. **`?guard=1`.** If `event == PreToolUse` and `tool_name == Bash`, run
   `directPostDenyReason(command, guardedNow())`, where `guardedNow()` is the destinations whose
   bundled extension owning `guards` is still enabled. Return the deny or `{ok:true}`. **Never fall
   through to the cwd lookup.** A chat in a repo root would otherwise resolve to a worktree-less task
   and move it.
4. **Resolve the task and run.** With `?run=` pointing at an existing `agent_run`, use
   `task = getTask(run.task_id)` and `runId = run.id`. Otherwise use
   `task = getTaskByCwd(cwd)` and `runId = ptyManager.liveRunIdForTask(task)`. The cwd path is the
   legacy fallback. It is ambiguous when tasks share a repo root (`LIMIT 1`).
5. **Log and bail.** Append a JSON line to `~/.stackboard/logs/hooks.jsonl`. Rotate to `.1` when it
   passes 8 MB; the size is checked every 256 writes. With no task, return the default response.
6. **`SubagentStart` / `SubagentStop`.** Call `recordSubagent(task, …)` only when **both**
   `agent_id` and `agent_type` are present; Claude Code's internal agents send a typeless
   SubagentStop. The transcript path is `agent_transcript_path`, or one derived from the parent's
   path. Return. No heartbeat and no judge.
7. **Backend.** `backend = launcherKind(resolveLauncher(task.last_launched_with ?? task.launcher_name))`,
   one of `claude|codex|agy|pi`.
8. **Langfuse turn tracing** on Stop and SessionEnd for agy, pi and codex. This runs deferred and
   off the response path.
9. **Resume key.**
   - Claude uses `session_title`. Codex, agy and pi use `session_id` (or `conversationId`).
   - Codex SessionStart: remember the last session id per run in memory (map capped at 1000). If it
     changed, treat this as a `/clear` (`codexClearedConversation`).
   - SessionStart with `source=resume`, where the run has `cleared_at` set and `session_id` differs
     from the cleared stub's id: call `clearRunResetMarkers(run)`.
   - Stamp `agent_run.claude_session_id = session_id` when it differs. This applies to every role.
   - Stamp `task.claude_session_id = resumeKey` when it differs, **unless the run's role is
     transient** (`isTransientRole`). A Claude stamp (a `/rename`, or a first title) then sweeps the
     session's pool: `pty.SweepTitles(dirname(transcript_path), resumeKey, session_id)` (see 33).
10. **Heartbeat.** This runs when `runId != null` and the event is not lifecycle (SessionStart,
    SessionEnd, PreCompact, PostCompact).
    - Compute `turnEnded = Stop|StopFailure` and `stillWorking = !turnEnded || liveBg`. `liveBg`
      means any `background_tasks[]` entry whose status is not completed/killed/failed and whose
      type is not `monitor`.
    - `wasPermissionParked = awaitingPermission(runId)` — read **first**, because
      `markRunWorking` deletes the marker on every call.
    - `turnEdge = markRunWorking(runId, stillWorking)`.
    - `Notification` with `notification_type == permission_prompt`: call `markRunAwaitingPermission`.
    - If the card is **not** dispatcher-owned (not an orchestrator child, and `run.role == null`):
      - A permission prompt while `in_progress` triggers
        `autoTransition(awaiting_feedback, "permission prompt")`.
      - Else, if `wasPermissionParked`, this event is not a Notification, and the column is
        `awaiting_feedback`, move to `in_progress` ("permission answered"). A card parked there by
        anything else is left alone.
      - Re-read the task after either move; every later step reads `task.column_id`.
    - `touchRunActivity(run)`, then `markCacheActive(run, task)`.
    - If `turnEdge`, call `noteTurnEdge(task)` (priority refetch).
11. **Abort.** A `Stop` with `aborted:true` (pi Escape) returns `{ok:true}` here.
12. **Stop bookkeeping.**
    - `setRunBgTask(run, liveBg)`.
    - Claude only: `setRunCacheTtl(run, lastCacheTtl(transcript_path))`.
    - `noteTurnSucceeded(run)`.
13. **StopFailure.** Call `recoverFromStopFailure(task, run, error || "unknown")` (orchestrator retry
    and escalation).
14. **Goal and copilot.** `goalDriving = Stop && (isMeetingCopilotTask(task) || hasActiveUnmetGoal(transcript_path))`.
    On Stop for a copilot task, call `onMeetingCopilotStop`.
15. **Derived flags.**
    - `isOrchChild` is true when `parseOrchestrator(task.orchestrator).kind == "child"`.
    - `isOrchSession = isOrchChild || run.role != null`.
    - `managerWantsStop = Stop && !goalDriving && !liveBg && !isOrchSession && managerHandlesSessionStop(task)`.
16. **Idle Stop.** On `Stop && !liveBg && !goalDriving`:
    - Emit **`run.idle {runId, taskId}`**.
    - Unless `isOrchChild`, create notification `session_stopped` with title
      `"Session <name> Stopped"`, where name is `session_title || task.claude_session_id || jira_key || "Session"`.
      Keep the handle for step 26.
17. **PreToolUse Bash.**
    - Record the command in `tool_call` via `filterCommandForLog(cmd, settings.tool_logging.command_whitelist)`.
      A null result means nothing is logged.
    - Outbound-guard deny: return the deny.
    - If `settings.detect.review_command_patterns` (case-insensitive regex) matches and the column is
      not `in_review`, auto-move to `in_review`. Otherwise, if the testing patterns match, auto-move
      to `in_testing`.
18. **PreToolUse, any tool.** Matched on Bash and `mcp__.*`. Call
    `docWriteDenyReason(task, tool_name, tool_input, cwd)`. A non-null result returns the deny.
19. **PreToolUse AskUserQuestion.**
    - **First** call `setPendingQuestion(run, JSON(tool_input))` when `questions` is present.
    - **Then** create notification `ask_user_question`, "Session <name> Asked A Question". The
      notification wakes the Manager synchronously, and the Manager reads the pending question.
    - If the column is `in_progress`, auto-move to `awaiting_feedback`.
20. **`stageGated`.** True when the column is `in_review|pending_done|awaiting_user_action|awaiting_feedback`
    and the task is an orchestrator child.
21. **UserPromptSubmit.**
    - `settleBackgroundTasksFromPrompt(task, prompt)`.
    - If `consumeKickoffPrompt(run)` is true, this was a programmatic kickoff:
      `recordUserPrompt(displayOnly)` and return.
    - Otherwise:
      - `preemptManagersForUserAction(task)`.
      - If `recordUserPrompt(...)` returns true, `clearRunBgWait(run)`.
      - `clearRunResetMarkers`, `clearPendingQuestion`.
      - If `recordUserPrompt(...)` returned true (the user typed it), mark **every** unread notification
        of the task read (`markTaskNotificationsRead`, Go-only since 2026-12-16); otherwise (a harness
        notification, an Auto Start injection) resolve only `session_stopped, ask_user_question,
        compacted, session_crashed`.
      - If the column is not `in_progress`, not `stageGated` and the task is not the meeting copilot,
        move to `in_progress`.
22. **PostToolUse AskUserQuestion.** Preempt Managers, resolve the same four notification types,
    `clearPendingQuestion`, and make the same move to `in_progress`.
23. **PostToolUse doc write.** If `isDocWrite(tool_name, tool_input)`, record every URL from
    `docUrlsIn`, `googleDocUrls` and `confluenceWriteUrl` over input + output with
    `recordTaskDocument`.
24. **PostToolUse Bash.**
    - A `run_in_background` call with a `backgroundTaskId` triggers `recordBackgroundTaskStart`.
    - **PR backstop.** If the command did not fail, `prBashAction(cmd)` is non-null and the output
      contains `github.com/<o>/<r>/pull/<n>` URLs:
      - Call `attachPr(task, url, prActionAttach(action), run.role)` for each URL.
      - On `create`: apply the epic label and retarget onto the epic branch, both fire-and-forget.
      - A new owned PR triggers `launchReviewer(task)`.
    - Record every `actions/runs/<id>` URL in the output (only when the command did not fail).
    - Rebuild `gh run <id>` URLs from argv. Drop `--job/-j` ids and ids already seen. The repo comes
      from `-R`/`--repo`, else from `git -C <cwd> remote get-url origin` (2 s timeout). This runs even
      when the command failed.
    - If a foreground testing command finished while the card is `in_testing`, auto-move to
      `in_progress`.
25. **Stop reconciliation.**
    - When `background_tasks` is an **array**, call `reconcileBackgroundTasks`. **An absent field is
      not an empty list.**
    - Every harness's list arrives in Claude's shape. agy's hook reads it off the transcript, each entry
      with `started_at`; the sink drops one older than the run, since a resume reopens the transcript.
      Codex and Cursor send none, so the sink builds it from pids (`internal/hooks/bgpid.go`): Cursor's
      rows are recorded at postToolUse, and Codex's are the `<shell> -c` processes under the run's PTY
      leader. Every 15 s, `SweepBackgroundPids` completes a row whose process is gone. On the next tick it
      replays the run's parked Stop with an empty list, because Codex starts no turn when a terminal exits.
      pi has no background work, and OpenCode's (background subagents) is behind a flag StackBoard
      never sets.
    - `in_testing` and not goal-driving: if the agent self-declared `in_testing` (`judge_last_source == agent`),
      hold. Otherwise move to `in_progress` when no background testing command is live.
    - Orchestrator child with a run, `!liveBg` and `!goalDriving`: call `advanceIdleWorker(task, run)`.
26. **Judge.**
    - **When it runs:** `Stop && !goalDriving && !isOrchSession && !liveBg && judgeEnabledFor(task) && column == in_progress`.
      Then **await** `runSessionStopFlow({...ctx, remoteHost: primary workspace ssh_host})` (see §4).
    - **When the board has the Judge off instead:** the same predicate with a Default judge mode (not
      explicit Off) but the judge itself disabled. Then call
      `surfaceStop(task, "session stopped (judge off)", "auto")`, which parks the card in
      `awaiting_user_action`.
27. **`AgentState`.**
    - `state` must be one of `awaiting_user_action, awaiting_feedback, blocked, in_review, in_testing, pending_done, obsolete`.
      Anything else is a logged no-op.
    - `pending_done` with an open tracked PR becomes `in_review`, with the reason suffixed
      `" (overridden: open PR tracked)"`.
    - Different column: `recordJudgeVerdict(source "agent")`, then move with
      `why = reason` (`blocked` posts the reason to Jira). An orchestrator child moved to
      `awaiting_user_action` also gets an `auto_start` notification:
      `"<KEY> needs you: <reason[:200]>"`.
    - Same column: record the verdict only.
28. **PreCompact.**
    - If `isClaudeIdleCompaction(run, trigger)` and `idleCompactBlockReason(run, task)` returns a
      reason, return the block.
    - If the idle compaction is allowed and `settings.token_saving.auto_compact.notification` is
      false, call `markRunAutoCompactPending`.
    - Then resolve `session_stopped, ask_user_question, session_crashed`; `markRunCompacted(run)`;
      `reconcileQueueFlush(task)`.
29. **PostCompact** (with a run).
    - Unless `consumeAutoCompactPending(run)` returns true, create notification `compacted`,
      `"Session <task.claude_session_id || jira_key || Session> Compacted"`.
    - Emit **`run.compacted`**.
30. **Reset.** The reset source is SessionStart `source=clear|compact`, or the codex session-id
    change (counts as clear).
    - Both kinds: resolve the four notification types. With a run, also `resetRunContext`,
      `markCacheActive` and `nudgeRunMeta`.
    - **Compact:** `markRunCompacted` and emit `run.compacted`.
    - **Clear:**
      - `markRunCleared`, `clearLastUserPrompt`, `clearUserPromptsForTask`, `clearQueuedMessages`.
      - `killManagersForClearedTask`, `clearManagerDecisions`, `clearJudgeVerdict`,
        `setPastebin(task, "")`.
      - Not an orchestrator child, and the column is one of `in_progress/in_testing/awaiting_feedback/awaiting_user_action`:
        auto-move to `in_review` if an open PR is tracked, else to `pending_done`.
    - Then emit **`run.lifecycle {runId, taskId, status:"running"}`** and call `reconcileQueueFlush`.
    - If `restartOnClear(run.spawn_settings, settings, backend)`, call
      `ptyManager.restart(run, {freshTitle})`, then `markRunCleared(newRun)`.
31. **SessionStart `startup` with a run.** `takePendingAutoRename(run)`, then
    `renameAfterSettle(run, title, 2500)`.
32. **SessionStart `startup|resume` with a run.** `ptyManager.rerender(run)`. This is the width fix:
    a resize swallowed during TUI boot.
33. **Claude `/clear` with a title.**
    - Call `renameAfterSettle(run, title, 2500)`, unless restarting.
    - Backstop: `pty.SweepTitles(dirname(transcript_path), title, session_id)`, skipped for an SSH
      workspace. It appends `{"type":"custom-title","customTitle":"<title>-cleared-<YYYYMMDD:HHMMSS>","sessionId":uuid}`
      to every other `.jsonl` in that directory whose current title equals `title` without case, at any
      age. The same pass leaves every OTHER title there with one holder (exact spelling of the resumed
      title, then a conversation over a stub, then the newest), and never archives to a name the pool
      holds (`-2`, `-3`…; an already archived duplicate just gains the suffix).
34. **SessionEnd `reason=clear`**, Claude backend, task has a title, with a run: call
    `ptyManager.fenceForClearReinject(run)`.
35. **SessionEnd `reason=clear`** with `transcript_path` and `session_id`: if the file's basename
    uuid equals `session_id`, append the archived custom-title row to that transcript.
36. Return the default response.

#### `POST /api/manager-hooks/{event}?manager=<digits>`

- A missing or non-numeric `manager` returns `{ok:true}` and does nothing.
- On every request, `managerSession.markRun(id, session_id, transcript_path)` stamps
  `manager_run.claude_session_id`.
- `Stop` with no live background task calls `markIdle`, which resurfaces the notification if the
  Manager did not act, then drains the queue.
- `UserPromptSubmit` calls `markBusy`.
- Anything else calls `markHook` (heartbeat). The background-task test here is status-only; unlike
  agent-hooks there is no `monitor` exclusion.
- Always returns `{ok:true}`.

#### `POST /api/aux-hooks/{event}?aux=<id>` and `?chat=<id>`

The body is read as text, then JSON-picked field by field.

- **`?chat=<id>`.** Call `chatManager.setClaudeSessionId(id, session_id)`. On SessionStart with
  `source=clear`, clear the last prompt. Otherwise set the last prompt to `prompt`, dropping
  harness `<task-notification>` and subagent blocks (`isHarnessNotification`). Return.
- **`?aux=<id>`.**
  - Call `auxManager.setClaudeSessionId(id, session_id)`.
  - SessionStart only clears the prompt (on clear) and sets no activity.
  - UserPromptSubmit sets the last prompt.
  - Activity: `Stop` → `idle`; `PreToolUse`/`Notification` → `needs_input`; anything else →
    `working`.
- Always returns `{ok:true}`.

### 2.2 `/api/mcp/*` (retained machine endpoints, called only by the MCP server)

**Task resolution** comes in two variants. Preserve both.
- **(A) `resolveTask(req, bodyCwd)`**, used by pastebin, prd, design, plan and slack. A `?run=` that
  names an existing run wins. Otherwise use body `cwd`, else query `cwd`.
- **(B)**, used by action-result, audit, blocked, pr-review and verify. Use
  `getTask(getRun(run)?.task_id ?? -1)`; if that finds nothing, use **body** `cwd` only.

A miss returns `404 {error:"task not found"}` (except slack, which tolerates no task). A wrong method
returns 405. Go's method-pattern mux does this for free, and the retained-routes test expects it.

| Method + path | Body → response | Behaviour |
|---|---|---|
| `GET /api/mcp/pastebin?run&cwd` | → `{content}` | Task pastebin (the clipboard tools). |
| `POST /api/mcp/pastebin?run` | `{cwd, content:string}` → `{ok, content}` | Non-string content → 400. |
| `POST /api/mcp/slack?run&cwd` | `{cwd?, text, channel?, thread_ts?}` → `{ok, queued:true, id, channel, fireAt}` | **Plain 404 "Not Found"** if the slack extension is off and not setup-pending. Empty text → 400. A task linked to Slack threads may only reply into them (thread_ts → channel → oldest); a mismatch → 400 listing the allowed threads. Otherwise the channel is explicit, or `channelForRepo(primary repo)`; neither → 400. A `U…`/`W…` user id is opened as an IM. **Enqueues** into the Slack review buffer (`enqueueSlackSend`) and never posts directly. |
| `POST /api/mcp/prd?run` | `{cwd, prd?, deliverables?, phases?}` → `{ok, path}` | Finalizes the PRD file. The first finalize moves discovery → planning. Stores the outcome contract. Records an orchestrator event. Stops the epic's live session (`stop(live,false,{silent})`), may chain `startPlannerSession` after that PTY exits (mid-mission phase), and sets `auto_resume_suppressed`. |
| `POST /api/mcp/design?run` | `{cwd, design?, assets?}` → `{ok, path, assets}` | Commits the design doc. Sends notification `auto_start`, records an event, stops the session and suppresses auto-resume. |
| `POST /api/mcp/plan?run` | `{cwd, action:"create_subtask", feature_id, title, description?, verification?, depends_on?, delivers?, card_type?, taste_gate?}` → `{ok, jiraKey, featureId, unresolved, message}` | `create_subtask` calls `createChildCard`. |
| (same route) | `{action:"finalize", spec}` → `{ok, message}` | `finalizePlan`, stop the session, suppress auto-resume, `dispatchProject`, `startReadyPhase`. With no children → 400. Unknown action → 400. |
| `POST /api/mcp/review-round?run` | `{cwd, phases?}` → `{ok, done, round, changed, message}` | `applyRoadmap` (error → 400 without ending the round), then `finishReviewRound(task, run)`. |
| `POST /api/mcp/pr-review?run` | `{cwd, approved:bool, summary, reason?:"conflict"\|"blocked", skip_verification?, confidence?}` → `{ok, …}` | `finishPrReview`. A non-boolean `approved` → 400. |
| `POST /api/mcp/verify?run` | `{cwd, passed:bool, summary, evidence_paths?, confidence?}` → `{ok, …}` | `finishVerification`. |
| `POST /api/mcp/blocked?run` | `{cwd, type:"external_pr"\|"external_condition"\|"decision", label, pr_url?, probe?, question?}` → `{ok, …}` | `finishReportBlocked`. `external_pr` needs `pr_url`; `decision` needs `question`. |
| `POST /api/mcp/action-result?run` | `{cwd, summary}` → `{ok, …}` | `finishActionResult`. An empty summary → 400. |
| `POST /api/mcp/audit?run` | `{cwd, delivered:bool, report?}` → `{ok, …}` | `finishAudit`. |

Every handler except pastebin and slack is a thin adapter over orchestrator-flows functions.
Port the adapters here; the functions come from that subsystem.

### 2.3 `/api/v2/*`

| Method + path | Schema (request → response) | Notes |
|---|---|---|
| `GET /api/v2/manager` | → `managerPoolSchema` = `{items: managerSessionSchema[], max_concurrent, queued}` | `poolStatus()` prunes stuck-busy Managers as it reads and may emit `manager.pool_changed`. Session: `{id, launcher_name, started_at(ms), busy, claude_session_id?, task_id\|null}`. |
| `DELETE /api/v2/manager` | → `managerStoppedSchema` `{stopped:int}` | SIGTERMs every Manager and drops the queue. |
| `GET /api/v2/manager/{id}` | → `managerSessionSchema` | 404 when not in the pool. The `id` is parsed with JS `Number()` + `isInteger` (so `" 7 "` and `"1e3"` parse). Non-integer → 400. |
| `DELETE /api/v2/manager/{id}` | → `deletedSchema` `{deleted:true}` | 404 when absent. |
| `POST /api/v2/manager/{id}/messages` | `messageCreateSchema` `{text, submit=true}` → `okSchema` | Writes the text, then a separate `"\r"` when `submit` is set. **No echo gate.** Not live → 409. |
| `POST /api/v2/manager/{id}/resize` | `resizeSchema` `{cols, rows}` → `okSchema` | Clamped to at least 20×8. Not live → 409. |
| `GET /api/v2/manager-runs` | → `managerRunSummariesSchema` `{items:[{task_id, session_id, created_at(ms)}]}` | From `manager_decision` joined to `task`, where `manager_session_id` is not null and the task is not Done. Newest per task (`MAX(created_at)` with bare columns — SQLite semantics). |
| `GET /api/v2/manager-runs/history?limit` | → `managerRunHistorySchema` | `limit` is an integer 1..500 (default 200), else 400. Rows from `manager_run`, seconds → ms. |
| `GET /api/v2/manager-runs/{session}` | → `managerRunSchema` `{session_id, started_at, ended_at, messages[]}` | `session` must match `^[0-9a-fA-F-]{8,64}$`, else 404 (path-escape guard). Parses `~/.claude/projects/<encodeCwd(~/.stackboard/manager-cwd)>/<id>.jsonl`. Messages: user text (not `isMeta`), assistant text, and `tool_use` as `{kind:"tool", tool, detail}`. |
| `GET /api/v2/oneshot-runs?agent&task_id&limit` | `oneshotRunsQuery` → `oneshotRunsSchema` | Prunes on read. `started_at` ×1000; `ok`/`cached` → bool; `outputs` JSON-parsed. Token columns are **not** on the wire. |
| `GET /api/v2/hooks` | → `hooksSchema` `{items: hookSchema[]}` | The `HOOKS` registry plus each live command from `hooks/settings.json`, plus `enabled = id ∉ settings.disabled_hooks`. Read-only; toggling is `PATCH /api/v2/settings`. |
| `GET /api/v2/ssh-hosts/{host}` | → `sshHostSchema` `{ok, home?, tools{}, error?, needs_key?, missing?}` | **Always 200**; unreachable is `ok:false`. `host` is `decodeURIComponent`'d again (`pathSlug`) after the framework already decoded it; an empty host → 400. |
| `POST /api/v2/ssh-hosts/{host}/key` | `installSshKeyBody` `{password}` → `sshKeyInstallSchema` `{ok, error?}` | A missing password → 400. A refused password → 200 `ok:false`. The password is never stored. |
| `POST /api/v2/ssh-hosts/{host}/tools` | `{}` → `sshToolInstallSchema` `{ok, error?, installed[], notes?}` | Re-probes, then installs the missing `claude` and/or `gh`. |

There is no SSE, WebSocket or long-poll here. The Manager terminal stream rides the shared terminal
WebSocket (`lib/ws_terminal`, pty-terminals). Its source table reads
`managerSession.getBufferState(id)`, which returns `{data, offset, running}` in one call.

---

## 3. Data

### 3.1 Tables this subsystem owns

| Table | Defined | Columns | Write rules |
|---|---|---|---|
| `oneshot_run` | `lib/db.ts` (create) plus a migration adding the token columns | `id, agent_id, flow_id, task_id, started_at(s), duration_ms, ok(0/1), cached(0/1), reason, outputs(JSON text), launcher, model, input_tokens, cache_write_tokens, cache_read_tokens, output_tokens` | One row per call, **cache hits included** (`cached=1`, null tokens). After each insert, prune with `DELETE WHERE id <= MAX(id) - 2000`; reads prune too. A `runOneShot` text answer is stored as `{"text": text[:2000]}`. Emits `oneshot_run.created {id, agentId, taskId}`. Write failures are swallowed. |
| `manager_run` | `lib/db.ts` | `id, claude_session_id, launcher, started_at(s), ended_at, status('running'\|'completed'\|'failed'\|'killed'), task_id, notification_id` | Insert at spawn. `task_id`/`notification_id` are set at feed. The session id comes from the first hook. Close on PTY exit: `killed` when the pool retired it, else `completed` (exit 0) or `failed`. Prune to 500 rows; **a pruned row deletes its transcript file.** **Boot sweep in `db.ts`:** `running` → `killed`, because Manager PTYs do not survive a restart. |
| `concurrency_sample` | **Created lazily by `lib/concurrency.ts`** (`CREATE TABLE IF NOT EXISTS` plus an idempotent `ADD COLUMN working_count`), not in `db.ts` | `ts INTEGER PK (unix s), count, working_count` | Upsert with `count = MAX(count, excluded)` and `working_count = MAX(COALESCE(working_count,0), excluded)`. Rows older than 90 days are pruned, at most once an hour. The Go schema bootstrap must create it too. |

### 3.2 Tables and columns written through other subsystems' helpers

| Table / column | Writer reached from here |
|---|---|
| `agent_run.claude_session_id, last_activity_at, context_tokens (reset), compacted_at, cleared_at, bg_task_at, bg_wait_since, auto_compact_at, pending_question, cache_ttl, injected_pending_at` | `lib/runs.ts` setters, called by the agent-hooks route and `wake()` |
| `task.column_id` (via `moveTask`), `claude_session_id, judge_last_column/reason/at/source, last_user_prompt, pastebin, auto_resume_suppressed` | `lib/tasks.ts` |
| `tool_call` | `recordToolCall` (PreToolUse Bash) |
| `task_workflow_run` (INSERT OR IGNORE on (task_id,url)), `task_document`, `task_pr` / `task_tracking_pr` (`attachPr`) | PostToolUse |
| `user_prompt`, `injected_prompt` | UserPromptSubmit; `wake()` (`recordInjectedPrompt`) |
| `manager_decision` (delete on /clear; void on preempt) | `lib/manager_decisions.ts` |
| `background_task`, `subagent` | `lib/background_tasks.ts`, `lib/subagents.ts` |
| `notification` (+ action items) | `createNotification`, `markRead`/`markUnread`, `resolveTaskNotifications` |
| `slack_sent` | `enqueueSlackSend` (the `/api/mcp/slack` route) |

### 3.3 Settings paths read

All reads are fresh `getSettings()` calls. **This subsystem writes no settings.**

| Area | Paths |
|---|---|
| Session settings files | `disabled_hooks`, `theme`, `token_saving.clear_context_on_plan_accept`, `token_saving.auto_continue_at_usage_limit`, `token_saving.cross_session_messaging` (off = `crossSessionInbound: "refuse"` + a `ListAgents` deny) |
| Hooks route | `token_saving.auto_compact.notification`, `detect.review_command_patterns`, `detect.testing_command_patterns`, `tool_logging.command_whitelist` |
| Concurrency and Manager heartbeat | `concurrency.working_heartbeat_sec` (default 90) |
| Codex profile | `codex.web_search`, `codex.reasoning_summary`, `mcp.strict` |
| Launchers | `launchers[]` (`name, type, cmd, env, model, reset_local_env`), `providers`, `default_launcher`, `launcher_roles`, `extensions.disabled` (the harness and launcher gates) |
| Agents and flows | The `manager` builtin agent (`launcher_name, max_concurrent, system_prompt`, restraint fields), the Judge agent, the flows `session_stop`, `manager_notifications` (step `context` config: `transcript_tail_chars` 6000, `description_max_chars` 2000, `scratchpad_max_chars` 1500; step `manager.notification`) and `manager_session_handoff` |

### 3.4 Files on disk

| Location | What |
|---|---|
| Local, `~/.stackboard/…` (**hard-coded `homedir()`**, not the paths resolver) | `hooks-settings.json` and `hooks-settings-no-idle-compact.json` (task sessions; one file per idle-compaction value so concurrent spawns don't race); `manager-hooks-settings.json`, `chat-hooks-settings.json`, `aux-hooks-settings.json`; `logs/hooks.jsonl` (+`.1`); `manager-cwd/` (the Manager's own cwd, so it gets its own Claude memory namespace); `ssh/cm-%C.sock` (ControlMaster sockets). All written tmp + rename. |
| Local, beside the DB (`dirname(binDir())`) | `pi-runs/<runId>.json`, `pi-runs/<key>.json`, `pi-runs/<key>.prompt.md` (mode 0600; files older than 14 days pruned on each write); `handoffs/<runId>.json` (agy carry sidecar, never pruned). |
| Claude | Reads `~/.claude/settings.json` (env block for `buildResetEnv`). Reads and appends `~/.claude/projects/<cwd with / and . → ->/<uuid>.jsonl` (judge exchange, custom-title archive rows, handoff append or create). Manager transcripts live under the manager-cwd project dir. The SessionStart MDM-cleanup hook deletes `<sid>.jsonl` named in `/Library/Application Support/ClaudeCode/managed-settings.json` or `/etc/claude-code/managed-settings.json`. |
| Codex (`$CODEX_HOME`, default `~/.codex`) | Writes `stackboard.config.toml`. Reads `config.toml`. Reads and writes `sessions/YYYY/MM/DD/rollout-<local time>-<uuid>.jsonl` (judge reads; handoff writes). Symlinks `<cwd>/.agents/skills/stackboard/*`. |
| agy (`$AGY_HOME`, default `~/.gemini/antigravity-cli`) | Writes `<cwd>/.agents/{hooks.json, settings.json, system_prompt.txt, plugins/stackboard/{plugin.json, mcp_config.json, skills/…}}`. Reads `brain/<id>/.system_generated/logs/transcript.jsonl` and `conversations/<id>.db` (existence only). Writes `settings.json.trustedWorkspaces`. Cleans `~/.gemini/config/mcp_config.json`. Reads `~/.gemini/google_accounts.json`. |
| pi (`$PI_CODING_AGENT_DIR`, default `~/.pi/agent`) | `sessions/--<realpath with / \ : → ->--/<ISO ts>_<id>.jsonl` (judge reads; handoff writes). |
| Both codex and agy | `<cwd>/.agents/.gitignore`, appended with the generated entries. |
| Remote host (over ssh) | `~/.stackboard/agent-runtime/{hooks/…, lib/pr_actions.mjs, mcp-servers/agent-state/server.standalone.mjs, .bundle-hash, session-settings.json}`; `~/.claude/settings.json` (`skipDangerousModePermissionPrompt:true`); `~/.claude.json` (`projects[dir].hasTrustDialogAccepted`, `diffSidebarOpen:false`); `<cwd>/.stackboard-drops/*` plus a git `info/exclude` entry; appended custom-title rows when resuming remotely. |
| Temp | `$TMPDIR/stackboard-bundle-<hash>.tgz`, `$TMPDIR/stackboard-playwright-mcp.json`, `$TMPDIR/sb-drop-*`, plus a transient askpass helper during key install. |

### 3.5 Process memory (TS keeps these on `globalThis` to survive dev HMR; Go keeps them as plain package state)

| Owner | State |
|---|---|
| Concurrency | `workingRuns: map[runId]lastActivityMs`, `permissionParked: set[runId]` |
| agent-hooks route | Codex session id per run (cap 1000) |
| One-shot runner | LRU of 64 entries, key `agentId:fnv(system):fnv(user):maxTokens` |
| Manager pool | Sessions, queue, `nextId` (process-local, starts at 1), `lastBusy` |
| Manager preempt | Voided Manager ids (cap 500) |
| Auto-start gate | Claims, `taskId → ms` (15 s TTL) |
| SSH tunnel supervisor | Tunnels per `host::port` |
| Remote runtime caches | Bundle synced per host (hash), resolved remote node path, bypass-seeded hosts, remote `$HOME` |
| Local Playwright MCP | The child process and the host it maps to |

---

## 4. Background work

### Jobs and boot

| What | Where and when |
|---|---|
| **`builtin:concurrency-sample`** (cron, `* * * * *`, "Stats aggregator") | `recordSample()` → log `open=N working=M`. The cron engine is orchestrator-flows; the work is here. |
| Boot (`/api/internal/restore`) | `startConcurrencySampler()` takes one sample, guarded once per process. `installAutoStart()` subscribes to `manager.assigned`. |
| No sweepers | Heartbeat expiry is **lazy**: `workingRunIds()` prunes on read; `pruneStuck()` runs in the Manager drain, `poolStatus` and `isHandlingTask`. |

### Timers

| Timer | Value |
|---|---|
| Manager spawn settle before the first paste | 4 s |
| Echo poll (bounded to 16 000 chars of fresh output) | Every 250 ms, up to 45 s |
| Submit-confirm re-Enter | 15 s, once |
| `wake()` settle after a fresh PTY spawn | 4 s |
| Reverse-tunnel respawn backoff | 500 ms doubling to 30 s; reset after the tunnel stays up 5 s |
| Local Playwright MCP readiness poll | 200 ms, up to 30 s (blocking in TS) |
| Hook log size check | Every 256 writes |

### The judge chain (`runSessionStopFlow` in orchestrator-flows)

1. The route marshals `{task_id, cwd, launcher, transcript_path, remote_host, manager_enabled, has_live_background_task, notification_id/type/title}`.
2. The flow engine runs `session_stop`: `judge_inputs` → `extract_transcript` (calls this
   subsystem's `resolveExchange`) → Judge (`runOneshotAgent`) → `resolve_lane` (failure sink:
   `awaiting_user_action`) → gate → `judge.manager_resolvable` → Manager session.
3. **Judge agent.** It renders `JUDGE_SYSTEM_PROMPT + {manager_addendum}`, and the user template
   `Last user request:\n<user>\n{transcript_user}\n</user>\n\nAgent response (latest turn):\n<assistant>\n{transcript_assistant}\n</assistant>\n\n{testing_constraint}Output JSON only.`
4. **Outputs:** `column` (enum), `reason` (maxLen 1000, default `"judge: no reason"`),
   `manager_can_resolve` (optional boolean). Timeout 30 s. Launcher role `oneshot_medium`.

### Event bus

| Direction | Events |
|---|---|
| Emits | `run.idle`, `run.compacted`, `run.lifecycle`, `manager.assigned {managerId, notificationId, notificationTitle, freshSpawn}`, `manager.pool_changed {busy}` (only on change), `manager.task_active {taskId, active}`, `oneshot_run.created`, `notification.resolved {ids, unread, source:"manager"}` (**deferred to a microtask**, after the in-flight `notification.created` fan-out) |
| Indirect emits | `task.*`, `notification.*` through `createNotification` / `moveTask` / `setPastebin` / `clearQueuedMessages` |
| v2 stream mapping (`lib/api_v2/events.ts`, realtime) | `run.idle`/`run.compacted` → resource `run`; `manager.assigned`/`pool_changed` → `manager_session`; `manager.task_active` → `task`; `oneshot_run.created` → `oneshot_run` |
| Subscribes (this subsystem) | `manager.assigned`. When the `manager_notifications` flow's `manager` step has `notification` set, it creates an `auto_start` notification, `"Manager started|handling: <title>"`. |
| Consumers of this subsystem's events elsewhere | `message_queue` (`run.idle` → flush), `launcher_swap` (`run.idle`/`run.compacted`), `meet` (`run.compacted`), `notifications` (`oneshot_run.created` → `oneshotFailureStreak()` ≥ 3 → one unread `oneshot_failing` row via `once:"Agent LLM calls failing"`; `failures == 0` → `clearOnce`) |

---

## 5. External processes and APIs

Every local agent CLI spawn goes through pty-terminals' `buildLaunch(cmd, extraArgs, envOverrides)`.
It produces `bash -c 'export K=V; …; exec <cmd-with-first-word-swapped-for-the-session-hardlink> <shell-quoted args>'`,
and sets `DISABLE_AUTOUPDATER=1` when the hardlink is used.

### Interactive and one-shot `claude`

| Process | argv / env |
|---|---|
| **Manager PTY** (node-pty, in-process, `xterm-256color`, 120×32, cwd `~/.stackboard/manager-cwd`) | `<launcher.cmd> [remoteControlArgs] --settings <manager-hooks-settings.json> --add-dir <host cwd> [buildSessionRestraintArgs(managerAgent)]`. Env: `spawnProcessEnv(launcher) + stackboardLauncherEnv(launcher)` + `STACKBOARD_MANAGER_ID=<id>`, `TERM=xterm-256color`, `COLORTERM=truecolor`, `STACKBOARD_INJECT_ONLY=""`. **Claude launchers only**; any other harness throws `"the Manager pool is Claude-only — point the Manager agent at a Claude launcher in /agents"`. |
| **Judge and one-shot CLI fallback** (`callViaCli`; execFile, timeout `timeoutMs`, maxBuffer 1 MB, **stdin closed at once**, one retry on empty stdout) | `claude -p <user> --output-format json (--safe-mode --tools "" \| --bare) --system-prompt <system> --no-session-persistence --settings '{"env":{…}}'`. `--safe-mode --tools ""` is used when `type == claude-code`, there is no `ANTHROPIC_API_KEY`, and `CLAUDE_CODE_USE_BEDROCK != 1` (OAuth subscription). |
| **`runOneShot` CLI path** (`lib/llm.ts viaCli`) | Same as above, but **always `--bare`**. No retry; no cwd. |
| **`streamAgent`** (spawn, 120 s default, abortable) | `claude -p <user> --output-format stream-json --verbose --system-prompt <s> --no-session-persistence [--bare if ANTHROPIC_API_KEY] --settings <json> [--add-dir d…]`. NDJSON events: `assistant` content blocks → `{type:"text"}` / `{type:"tool", name, detail}`; `result.result` is the answer. |

**Env on every session** (set by pty-terminals' `stackboardLauncherEnv`; listed because the hook and
MCP contracts depend on it):
- `HOOK_BASE_URL` (`$STACKBOARD_HOOK_URL` or `http://localhost:$PORT|8442`)
- `STACKBOARD_RUN_ID`, `STACKBOARD_HOOKS_DIR`, `STACKBOARD_LAUNCHER_NAME`
- Per kind: `STACKBOARD_AUX_ID`, `STACKBOARD_CHAT_ID`, `STACKBOARD_ORCHESTRATOR=1` (registers the
  orchestrator tools), `STACKBOARD_PI_CONFIG`
- Launcher auth vars

**The `--settings` env block** (`sessionEnvOverrides`) always contains
`CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS="0"`, spread **last**. Before it: the launcher's reset env
(user-scope env keys blanked unless the launcher sets them) and the Langfuse env.

**Hook commands run inside sessions:** `cat | curl -sS --max-time 10 -X POST -H 'content-type: application/json' --data-binary @- "$HOOK_BASE_URL/api/…" … || true`.
- **Stop** retries while curl exits 7 (connection refused), once a second, up to 30 times.
- **PreToolUse** runs as exec form `node hooks/post-hook.mjs '<url template>'`.
- The **statusline** is `bash "$STACKBOARD_HOOKS_DIR/statusline-command.sh"`.

### Harness adapters (they produce argv; pty-terminals spawns)

**Codex**
- Argv: `<launcher.cmd> [codexMcpOverrides: -c mcp_servers.<id>={…}…] [-c mcp_servers.<id>.enabled=false…when mcp.strict] [-c developer_instructions="<system prompt>"] -p stackboard [--add-dir d…] [resume <id>]`.
- The stackboard stdio server's env is pinned with `STACKBOARD_RUN_ID` and `HOOK_BASE_URL`, because
  Codex sanitizes MCP child env.
- The profile is regenerated on every spawn, with carried `[hooks.state…]` tables appended.

**agy**
- Argv: `<cmd> [--add-dir d…] [--conversation <id>] [--settings <path>]`.
- Hooks: `.agents/hooks.json` runs `node "<hooks>/agy-hook.mjs" <Event> [tool] || echo '{"decision": "allow"}'`
  (or `echo "{}"`). Events are SessionStart, PreInvocation, Stop, PreToolUse
  (`run_command`, `ask_question`, `.*mcp.*`) and PostToolUse.
- Status: `agy -p "/usage"` output is parsed by `parseAgyUsageOutput`, but run by
  google-monitoring-extensions' usage snapshot.

**pi**
- Argv: `<cmd> --session-id <id> -e <hooks>/pi-extension.mjs [--append-system-prompt <file>] [--skill <dir>…]`.
- Env: `STACKBOARD_PI_CONFIG=<pi-runs/…json>`.

### git and ssh

| Process | argv |
|---|---|
| **git** | `git -C <cwd> remote get-url origin` (2 s), only for rebuilding `gh run` URLs. |
| **Common ssh options** (all ssh calls) | `-o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=3 -o ControlMaster=auto -o ControlPath=~/.stackboard/ssh/cm-%C.sock -o ControlPersist=300` |
| `runRemote` | `ssh <opts> <host> <command>`. Default timeout 30 s; 16 MB stdout. Errors are rewritten to `ssh <host> failed: <stderr>[ — key not installed … ssh-copy-id <host>]`. |
| `runRemoteLogin` | `exec "$SHELL" -lc '<cmd>'` (login PATH). |
| `readRemoteFileTail` | `tail -c <n> '<path>'` (20 s). |
| `remoteHome` | `printf %s "$HOME"`, cached. |
| Preflight | One login-shell round trip printing `TOOL:<name>:<path>` for claude, node, git, bash, curl, tar, jq, gh. Required: all but jq. |
| Key install | `ssh -o PubkeyAuthentication=no -o PreferredAuthentications=password,keyboard-interactive -o NumberOfPasswordPrompts=1 …` with `SSH_ASKPASS=<0700 temp script>`, `SSH_ASKPASS_REQUIRE=force` and `DISPLAY`. Appends `~/.ssh/*.pub` (ed25519 preferred) to `authorized_keys` with `umask 077` and `grep -qxF`. Then verifies with preflight. |
| Tool install | `curl -fsSL https://claude.ai/install.sh \| bash` (300 s). The `gh` tarball comes from the GitHub releases API into `~/.local/bin` (Linux only). Then local `gh auth token` → remote `gh auth login --with-token`. |
| **Reverse tunnel** (supervised child) | `ssh -N -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ServerAliveInterval=15 -o ServerAliveCountMax=3 -o ExitOnForwardFailure=yes -R <port>:localhost:<port> <host>`. Before each spawn: local `pkill -f "ssh.*-R <port>:localhost:<port> <host>"`. On every third consecutive exit 255: remote `pkill -f "^sshd(-session)?: $(id -un) *\$"`. Ports: the host port, plus 8931 for Playwright. |
| Runtime bundle | Local `tar -czf`, then `ssh … 'mkdir -p D && tar -C D -xzf - && printf %s <hash> > D/.bundle-hash'` with the tarball on stdin. Skipped when the remote `.bundle-hash` matches: sha256 over the sorted (rel + `\0` + content + `\0`), first 16 hex characters. |
| Session settings | `ssh … 'cat > <runtime>/session-settings.json'` |
| Remote node probe | Picks the highest node ≥ 18 among nvm installs, PATH and `/usr/local/bin`; prints `SBNODE:<path>`. |
| Remote seeding | `node -e '<script>'` over the login shell for bypass acceptance, folder trust and resume resolution (prints `SBRESUME:fresh\|resume`). |
| Worktree sweep and removal | Local, from lib/platform, or remote over ssh. Guarded to paths containing `/.stackboard/worktrees/`. Removal is detached, fire-and-forget `rm -rf`, under `ionice -c3` when available. |
| `ssh -G <host>` | Resolves the real hostname for the Playwright host-resolver rule. |
| **Local Playwright MCP** for remote sessions | `npx @playwright/mcp@latest --port 8931 --host 127.0.0.1 --config <tmp json>`, with env carrying the shared-login knobs. Readiness: `bash -c 'exec 3<>/dev/tcp/127.0.0.1/8931'`. |

### Remote HTTP APIs

| API | Details |
|---|---|
| **Anthropic-compatible** `POST <ANTHROPIC_BASE_URL>/v1/messages` | Headers `x-api-key`, `anthropic-version: 2023-06-01`. Body `{model, max_tokens, system, messages:[{role:"user",content}]}`. Two attempts, 500 ms apart, each with its own timeout. Retries only on 5xx, 429 or a network error. Text is the concatenated `content[].text`. |
| **OpenAI-compatible** `POST <OPENAI_BASE_URL or https://api.openai.com/v1>/chat/completions` | `Authorization: Bearer`. Body `{model, max_tokens, messages:[system,user], …provider switch}`; see §6 for the switches. |
| **Langfuse** | Through google-monitoring-extensions' `sendLangfuseTrace`: one generation per non-cached one-shot, session `task-<id>`. |
| **The host itself** (from the MCP server and hook scripts) | `GET /api/v2/extensions/tools?run=` (3 s, at MCP start), `POST /api/v2/extensions/{ext}/tools/{name}?run=`, `/api/agent-hooks/AgentState?run=`, `/api/mcp/*`, `/api/v2/{gmail/enqueue, pr-comments/enqueue, outbound, outbound/cancel, prs/track, prs/act, jira/propose, meet/suggestions, google-flow/images, files, action-items}`, `/api/runs/context`, `/api/runs/model`. |

### MCP tools → HTTP

Every tool adds `?run=$STACKBOARD_RUN_ID`, and `cwd` where noted. Chat sessions
(`STACKBOARD_CHAT_ID` set) register **only** `slack_post`, `email_post` and the extension tools, and
send no cwd. Tools owned by a disabled bundled extension are withdrawn (`disabled[]` from the
startup fetch). If the host cannot be reached at startup, the full static set registers.

| Tool(s) | HTTP |
|---|---|
| `mark_awaiting_user_action`, `mark_awaiting_feedback`, `mark_blocked`, `mark_in_review`, `mark_in_testing`, `mark_obsolete`, `mark_pending_done` | `POST /api/agent-hooks/AgentState` `{cwd, state, reason}`. A non-OK response gives an `isError` text: "… Continue anyway." |
| `read_from_stack_clipboard` / `write_to_stack_clipboard` | `GET` / `POST /api/mcp/pastebin` |
| `slack_post` | `POST /api/mcp/slack` |
| `email_post` | `POST /api/v2/gmail/enqueue` |
| `pr` | `POST /api/v2/prs/act` |
| `queue_pr_comment` | `POST /api/v2/pr-comments/enqueue` |
| `check_outbound_status` | `GET /api/v2/outbound` |
| `cancel_outbound` | `POST /api/v2/outbound/cancel` |
| `track_pr` | `POST /api/v2/prs/track` |
| `jira_propose` | `POST /api/v2/jira/propose` |
| `suggest_meet_questions` | `POST /api/v2/meet/suggestions` |
| `generate_image` (local server only) | `POST /api/v2/google-flow/images` |
| `share_file` (local server only) | `POST /api/v2/files` |
| `propose_action_items` | `POST /api/v2/action-items` |
| Orchestrator tools (only with `STACKBOARD_ORCHESTRATOR=1`): `finalize_prd`, `finalize_design`, `finish_review_round`, `create_subtask` and `finalize_plan` (both `/plan`), `report_pr_review`, `report_verification`, `report_blocked`, `report_action_result`, `finish_audit` | `/api/mcp/*` |
| Extension tools | `POST /api/v2/extensions/{ext}/tools/{name}` `{input, cwd}` → `{content, is_error?}` |

---

## 6. Invariants and traps the Go port must preserve

Each bullet names its source in brackets. CN = docs/claude-notes.md section.

### Hook contract

- **Structured state is never parsed from stdout.** It comes from hooks, `mark_*`, the judge and the
  poller. Do not add terminal scraping for state. [CN "Agent driver"]
- **A hook endpoint never fails a turn.** Always answer 200, even on bad JSON, an unknown task or an
  unknown state. [route; retired-routes test]
- **Response bytes are a grep contract.** `hookSpecificOutput` and the literal `"decision":"block"`
  must appear exactly, in **compact** JSON. Never pretty-print hook responses. [hooks/settings.json, post-hook.mjs]
- **PreToolUse fails CLOSED for PR writes; every other hook fails OPEN.** PreToolUse runs in exec
  form on every platform. When the host is unreachable or returns non-2xx with no verdict, the local
  helper classifies the Bash command with `prBashAction` and denies a PR-mutating one with
  `prHostDownDenyReason`. A real incident had a PR opened during a host restart and attached to no
  task. Everything else must keep failing open: "a board that stops moving because the host blinked
  is a far worse failure than a retried gh call". [platform/hooks.mjs, post-hook.mjs]
- **The local deny helper degrades, never dies.** If the PR-action table cannot load, it still
  reports and decides nothing locally. [post-hook.mjs]
- **Drain hook stdin to EOF asynchronously.** A sync read of a non-blocking pipe raised EAGAIN and
  posted an empty body about one run in three under load. The Go `stackboard hook post` must
  `io.ReadAll(os.Stdin)`. [post-hook.mjs]
- **The Stop hook retries only on connection refused** (curl exit 7, or ECONNREFUSED in exec form):
  up to 30 tries, 1 s apart. A refused request was never seen, so retrying cannot run the judge
  twice. A timeout (exit 28) must **not** retry. [test/stop-hook-retry, platform/hooks.mjs]
- **Claude honours one `--settings` argv.** The last one wins, with no deep merge. The env reset,
  hooks, theme and flags must all live in one file. Passing two silently dropped every hook. [hooks.ts]
- **A broken hooks toggle never strips a session of its hooks.** Any read, parse or write failure
  while building the settings file falls back to the committed base path. [hooks.ts]
- **Session settings files are written tmp + rename**, and the task file is split per
  idle-compaction value, because concurrent spawns disagree. [hooks.ts]
- **`skipDangerousModePermissionPrompt: true` goes in every spawned `--settings`**, never in the
  user's settings. The remote twin writes the remote `~/.claude/settings.json`. Otherwise a new user's
  first session sits on the bypass dialog, whose default is "No, exit". [hooks.ts, remote_runtime]
- **The theme is always pinned, dark included.** A user-scope light theme painted black-on-black in a
  dark terminal. **`autoContinueAtUsageLimit:false` is written only when the toggle is off;
  `showClearContextOnPlanAccept:true` only when on; `idleCompaction` both ways for task sessions
  only.** [hooks.ts]
- **Agent teams are off everywhere.** `CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS:"0"` is spread last in
  every `--settings` env, and every spawn site routes through `sessionEnvOverrides`. A teammate
  session escapes the PTY the board owns. [hooks.ts; test/agent-teams-off]
- **`buildResetEnv`** returns null unless `reset_local_env` is set. Otherwise every key in
  `~/.claude/settings.json.env` maps to the launcher's value or `""`. Without it a user-scope env
  block (for example a Bedrock flag) hijacks the launcher's auth and model, in every Claude surface
  including the one-shot CLI. [hooks.ts, llm_backends.ts; test/launcher-auth]
- **`filterHooksConfig` with an empty set is the identity**, and on POSIX the resolver is the
  identity except for PreToolUse's exec form. Tests pin the darwin commands byte-for-byte against the
  committed files. Ship `hooks/*.json` verbatim (`go:embed`) and only rewrite the PreToolUse entry. [hooks.ts, platform/hooks.mjs]

### Run resolution and heartbeat

- **Route by `?run=`, not cwd.** cwd collapses sibling sessions in a shared repo root onto one task.
  The cwd fallback stays for legacy sessions. [route]
- **`?guard=1` never falls through to task resolution.** [route]
- **"Working" is opened only by hooks.** PTY output may only **extend** an already-open heartbeat
  (`extendRunWorking`), and only when the stamp is at least 1 s old and still live. Idle TUI repaints
  (statusline, ghost suggestions) must never reopen it, or every idle session reads as working
  forever and every idle-gated sweep stalls. [concurrency.ts]
- **Heartbeat expiry is the load-bearing cleanup** (default 90 s). The Stop hook is best-effort.
  Lifecycle events (SessionStart, SessionEnd, Pre/PostCompact) must not touch the heartbeat: a manual
  `/compact` would otherwise re-arm the idle sweeps. [route, concurrency.ts]
- **StopFailure ends the turn like Stop.** Claude fires it instead of Stop on API errors. [route; HOOKS registry]
- **A live background task keeps the run working across Stop, but a `monitor` is not work.** Counting
  monitors held every artifact-publishing session "working" for good. [route]
- **Permission-prompt parking.** The run stays "working" for PTY writers, so a queued Enter cannot
  answer the dialog, but priority reads it as idle. The next hook clears it. The card parks in
  `awaiting_feedback` and un-parks on the next non-Notification hook, except dispatcher-owned cards.
  The marker is per run, so a parallel subagent's hook un-parks early (a known ceiling). [route, concurrency.ts]
- **Transition samples.** Every idle↔working flip writes a concurrency sample, with a per-second
  MAX on conflict. [concurrency.ts]

### Lane and notification rules

- **The judge never lands on `in_progress` or `done`.** Only a human drags to Done. [route]
- **Orchestrator sessions never see the judge or the Manager.** That covers a child card **or any
  run with a role**. Their columns belong to the dispatcher. [route]
- **`stageGated`.** No user-acted signal (UserPromptSubmit, AskUserQuestion answer) may move an
  orchestrator child out of `in_review/pending_done/awaiting_user_action/awaiting_feedback`. An
  auto-injected nudge arriving as a prompt once stranded a card. [route]
- **A programmatic kickoff is not the user.** `consumeKickoffPrompt` must be checked first. It
  records display-only and skips every typed-by-user side effect. [route]
- **The meeting copilot's column belongs to the host from join to Done.** UserPromptSubmit and the
  AskUserQuestion answer never move it, and its Stops count as goal-driving (no judge, no ping).
  [route]
- **`/goal` detection.** Scan the **whole** transcript as **bytes**, not decoded. Walk at most 50
  `"type":"goal_status"` matches backward. An unmet, non-failed last status means driving, unless
  `<local-command-stdout>Goal cleared:` appears after it. `stop_hook_active` is unreliable here.
  [route]
- **`setPendingQuestion` happens before the `ask_user_question` notification.** The notification
  wakes the Manager synchronously, and its prompt reads the question. [route]
- **`pending_done` with an open tracked PR is rerouted to `in_review`**, for both `mark_pending_done`
  and the `/clear` move. [route]
- **The judge-off sink.** An idle in-progress Stop with the board's judge off still parks in
  `awaiting_user_action`. A task whose Judge is explicitly Off is left alone; epics and keepers rely
  on that. [route; test/stop-judge-off]
- **`background_tasks` absent ≠ empty.** An older Claude Code, or a StopFailure, would otherwise read
  as "everything finished". [route]
- **The PostToolUse PR attach is a BACKSTOP** behind the PreToolUse deny. It uses the same
  classifier, ignores read commands (`gh pr list` prints unrelated URLs), and `attachPr` refuses
  owning for a read-only role. [route; test/pr-url-record]
- **Documents.** Record a document only when the tool call **changed** it; reads are not recorded.
  The URL comes from the tool's input plus its own response. [route; test/task-documents]
- **`/clear` archival.** Re-title the dying transcript only when its basename uuid equals the payload
  `session_id`. The SessionStart backstop archives other holders of the title, with a 7-day mtime
  cutoff. `--resume <title>` must resolve to exactly one transcript. [route]
- **Codex `/clear` is detected by a session-id change**, because Codex sends no `source=clear`
  reliably. The rename for a codex clear is anchored on the PTY banner (pty-terminals), **not** on
  SessionStart. SessionStart for codex arrives lazily on the next submit. [route; test/codex-hook-trust]
- **The rename fence.** `SessionEnd:clear` engages the fence and SessionStart owns its release. A
  `restart_for` respawn after `/clear` is **fresh, never `--resume`**, and carries `markRunCleared`.
  [route]
- **`PostCompact`, not SessionStart, announces compaction.** Claude Code 2.1.x compacts in place and
  never re-enters SessionStart. Emitting the ping from both would double it. An auto-compact the
  sweep started stays silent (`consumeAutoCompactPending`). [route]
- **Claude's own idle compaction is governed by StackBoard's auto-compact.** PreCompact may block it.
  A context-full auto-compact is never blocked. [route; test/claude-idle-compact]

### One-shot calls

- **Every consumer fails SAFE and retries on its next pass.** `oneshotFailureStreak()` is the shared
  down-signal. A standing fault is **one unread row** (`once` prefix match), and `clearOnce` on
  recovery is mandatory: the row that outlived an outage would otherwise swallow the next one.
  [CN "judge.ts and the one-shot calls"]
- **Every one-shot is logged, with its agent named.** Cache hits are logged with `cached=1`. A failed
  parse still records its usage, because the model answered and billed. Nothing calls an LLM backend
  except through the two runners. [oneshot_log.ts; test/agent-runs-logged]
- **The one-shot launcher resolves through `resolveOneshotLauncher`**, which picks the first
  API-typed launcher, never `default_launcher`. A CLI fallback under an OAuth seat with `--bare`
  failed every call with "Not logged in". [llm.ts]
- **`claude -p`: close stdin immediately.** Otherwise claude waits 3 s for piped data, which was the
  top timeout cause. Fold the stderr tail into timeout errors. [llm_backends.ts]
- **OpenAI-compatible reasoning switches in classifier mode.** Each is gated; a wrong field 400s on
  another provider.
  - OpenRouter: `reasoning:{enabled:false}`.
  - MiniMax (base URL): `thinking:{type:"disabled"}`.
  - Gemini (`generativelanguage.googleapis.com`): `reasoning_effort:"none"`.
  - Fireworks, matched on the base URL **or a model id starting with `fireworks/`**: the first
    attempt keeps reasoning, with `max_tokens + 1024` headroom. On `finish_reason=length` with no
    content, retry **once** with `reasoning_effort:"none"` at the caller's own budget.
  - Never add `response_format` json_schema beside `"none"`.
  - Any other provider: report the exhausted budget as `no answer within max_tokens=N (finish_reason=length[, R reasoning tokens])`.
  [llm_backends.ts; test/judge-reasoning-budget]
- **Usage normalization.** OpenAI counts cached tokens inside `prompt_tokens`. Store
  `input = prompt − cached` and `cache_read = cached`. [llm_backends.ts]
- **`parseOneshotOutputs`.**
  - No declared outputs means free-form text: `{text: raw.trim()}`.
  - Otherwise strip a leading `<think>…</think>`, then a ```json fence, and parse JSON.
  - Per key: missing → default, else drop if optional, else fail. Boolean → `String(v===true)`.
    Enum → must be in the list. String → clip to maxLen, then default if empty.
  [oneshot_agent.ts]
- **`renderTemplate` is sequential `replaceAll` in the values' insertion order.** A value containing
  `{other}` can be substituted by a later key, and unknown placeholders are left verbatim. **Go maps
  are unordered.** Pass an ordered slice of pairs. [auto_start.ts]
- **Transcript reads are tail reads.** Judge probes are 1 / 8 / 64 MB, then the whole file (local) or
  1 / 8 MB (ssh). Drop the partial first line when the read starts mid-file. Prefer the hook's
  `transcript_path` over the cwd scan: the scan picks a sibling worktree's project dir in multi-repo
  tasks. User text is capped at 4000 chars and assistant text at the last 8000. [judge.ts]

### Manager pool

- **One fresh Manager per notification**, never `/clear`-reused. At the cap, retire the **oldest
  idle** Manager; when all are busy, queue. [manager.ts]
- **A Manager's turn handles its notification only if it injected or answered** (`markActed`, via the
  `x-stackboard-manager` header on the queue and feedback routes). Every other ending (Stop with no
  action, heartbeat expiry, PTY death) calls `markUnread`. Preemption and `/clear` kill **without**
  resurfacing. [manager.ts, manager_preempt.ts]
- **The echo-gated Enter.**
  - Write the prompt, then poll the replay for the first 60 or last 60 non-whitespace characters, or
    `[Pasted text #N`, in output **after** the pre-paste offset (ANSI-stripped, whitespace-collapsed).
    Then write `"\r"` separately.
  - If no hook arrives within 15 s, re-send Enter once.
  - **Note:** the prompt is written raw (no bracketed-paste wrapper), even though the doc comment
    says "bracketed-paste". Keep the behaviour, not the comment.
  [manager.ts]
- **Manager PTYs are in-process and do not survive a host restart.** The boot sweep marks them
  `killed`. [db.ts, sessions schema]
- **The Manager's cwd is `~/.stackboard/manager-cwd`, with `--add-dir <host checkout>`**, so its Claude
  memory namespace stays separate. [manager.ts]
- **`STACKBOARD_INJECT_ONLY=""` is forced in the Manager env**, or an ambient value holds its
  injects unsent. [manager.ts]
- **`notification.resolved` from a Manager dispatch is deferred** until after the
  `notification.created` fan-out, or badges read one high. [auto_start.ts]
- **`isAutoStartBusy`.** A Manager busy on a task suppresses that task's per-task auto-start (CI, PR
  review, merge-blocked) until heartbeat expiry. [auto_start_gate.ts]
- **`wake()`.**
  - The cascade stands down for `ci_failure/pr_review/branch_conflicts` on a cascade-managed card.
  - `inject_only` never pastes over unsent composer text, and marks `injected_pending`.
  - Otherwise enqueue, and flush now if the run is not working or is parked on a background task.
  - Claim the task, record `injected_prompt`, and notify only on success.
  [auto_start.ts]

### Harnesses

- **Four harnesses, each a bundled extension.** `harnessEnabled(kind)` gates its launchers, and
  `launcherEnabled` is the one launcher predicate. Every crossing keeps the conversation. [CN "Harnesses"]
- **Codex: per-run values ride argv, never the shared profile.** Sessions launched together read the
  profile at boot, so a per-run value there went to the **last writer**. The stackboard MCP entry's
  env is pinned with the run id. [CN "ssh.ts / remote_runtime.ts / codex.ts"; codex.ts]
- **Codex hook trust.** Preserve the `[hooks.state…]` **tables only**, line-copied rather than TOML
  round-tripped. Slicing to EOF once duplicated a trailing table, and Codex died with
  `duplicate key`. **The trust digest covers the command text.** Changing `hookCurl` or the block
  order invalidates every user's trust: keep the Codex hook commands byte-identical, including the
  literal `$HOOK_BASE_URL` and `$STACKBOARD_RUN_ID`. The hook list must match Claude's, except the
  AskUserQuestion and Subagent groups. [codex.ts; test/codex-hook-trust]
- **The Codex status line** is `["context-used","current-dir","model-with-reasoning"]`, context
  first, because the line truncates. [codex.ts]
- **The Codex rollout filename is the resume key.** `rollout-<local YYYY-MM-DDTHH-MM-SS>-<uuid>.jsonl`
  under `sessions/YYYY/MM/DD`. A mismatch silently starts a fresh session. [CN; session_handoff.ts]
- **agy: never write a run id into a file**, and never put servers in the global `mcp_config.json`.
  The global file once carried one run id for every agy session. Hooks read
  `$STACKBOARD_RUN_ID`/`$HOOK_BASE_URL` from env. The plugin dir is rebuilt on every spawn, and
  skills are **copied** (agy skips symlinks and paths outside the workspace). A user's own global
  server of the same id wins. Delete a stale `system_prompt.txt`. [agy.ts]
- **agy global cleanup detection** matches `agent-state[\\/]server\.mjs$`. After the port, the
  stackboard server is the Go binary, so detection must recognize **both** forms, or old entries
  linger and new ones are not cleaned. [agy.ts]
- **pi.**
  - The resume key is minted by the host (`--session-id` both creates and resumes).
  - The prompt goes in a **file** (`--append-system-prompt <file>`).
  - pi has no `--add-dir`, so the other repos are named in the prompt.
  - Never pass `--no-extensions` or `--no-mcp`.
  - `piSessionDir` resolves the **realpath** (`/tmp` → `/private/tmp`).
  - Run config files are 0600 (they can carry tokens).
  - The extension posts events **one at a time, in order**, maps `agent_settled` (not `agent_end`) to
    Stop, and sends Escape as `Stop {aborted:true}`.
  [CN "Harnesses"; pi.ts]
- **The handoff.**
  - Read the previous leg into `{role, text}[]` and unwrap earlier handoff blocks, so a chain carries
    flat, once each.
  - Text targets carry the newest 120 000 characters.
  - → Claude: append only `newSince` to the last Claude session.
  - agy cannot be written: send the text as its system prompt, plus a sidecar
    `handoffs/<runId>.json`. Look the sidecar up only among runs of **that** agy conversation.
  - Read only the 4 MB tail of any file, because this runs inside `start()`.
  - The Codex `session_meta` requires `session_id/id/timestamp/cwd/originator/cli_version`.
  [CN "Harnesses", "ssh.ts / … / codex.ts"; session_handoff.ts]
- **The Manager pool is Claude-only**, and the codex and agy branches carry no Claude argv
  (`--settings`). [test/codex-launch-argv, agy-launch-argv]

### Remote SSH

- **The reverse tunnel is owned by the host**, not by a session: one per `host::port`, supervised
  with backoff. Reap orphaned local `ssh -R` clients before each spawn. On every third exit 255, kill
  remote forward-only `sshd: <user>` sessions. A zombie remote listener once wedged every remote
  session at SessionStart. [ssh.ts]
- **Every ssh call is BatchMode with ControlMaster multiplexing**, so a fleet of agents does not trip
  `MaxStartups`. A host that prompts fails fast with the `ssh-copy-id` hint. [ssh.ts]
- **Run remote tools through the login shell** (`exec "$SHELL" -lc`). PATH-installed tools like
  claude are invisible otherwise, and seeding silently fails. [ssh.ts, remote_runtime.ts]
- **The remote MCP server needs node ≥ 18.** Probe for it explicitly; v12 silently broke every tool.
  [remote_runtime.ts]
- **Worktree process sweeps act only under `/.stackboard/worktrees/`.** A real checkout, StackBoard's
  own included, must never be swept. Sweeps signal TERM then KILL the **same** PID set, never a
  rescan. [ssh.ts]
- **A remote session's judge reads the transcript over ssh**, using only the hook's
  `transcript_path`. There is no remote scan. [judge.ts]

### Go-specific traps (no TS equivalent)

- **Concurrency.** Node runs each hook's synchronous sections atomically, while Go handlers run
  concurrently. Serialize the agent-hooks handler **per task**, because two hooks of one run can
  interleave (parallel tools). **Release the lock across the awaited judge flow**, which can take
  about 2 × 30 s: holding it would make the next UserPromptSubmit's curl (`--max-time 10`) time out
  and drop the event. Also guard the pool, heartbeat maps, caches and tunnel table with mutexes.
- **Detached contexts.** curl gives up after 10 s, but the TS handler keeps running: the judge
  finishes and lanes still move. In Go, **do not derive side-effect work from `r.Context()`**, which
  is cancelled when the client disconnects. Use `context.WithoutCancel`.
- **JSON encoding.**
  - Use `SetEscapeHTML(false)` for everything written to disk. The hook commands are full of `>` and
    `&`. `>` is valid, but the byte-for-byte pins break.
  - Keep key order where files are compared (hooks JSON): use ordered structs or `json.RawMessage`
    passthrough, not `map[string]any`.
  - Hook responses must stay compact.
- **"chars" are UTF-16 code units in TS.** This affects every `.slice(n)` clip (4000/8000 exchange,
  `reason` maxLen 1000, 2000 output text, 120 000 handoff, 200-character error tails) and
  `String.length`. Go `len()` is bytes. Use a UTF-16-aware clip, or accept and document the drift.
  Never cut inside a UTF-8 sequence.
- **Regexes.** The user-supplied detect patterns are JS regexes compiled with the `i` flag; an
  invalid pattern is skipped. Go RE2 rejects backreferences and lookaround, so skip those patterns
  silently, as TS does for invalid ones.
- **JS `Number()` parsing for `{id}`.** Number-parse quirks in `sessionId` (`" 7 "`, `"1e3"`) are
  part of the current 400/404 behaviour. Replicate them, or knowingly tighten.
- **The hook-log rotation counter is per process**, which is harmless.

---

## 7. Node/TS dependencies → Go

| TS / Node | Used for | Go |
|---|---|---|
| `next/server` route handlers | HTTP | stdlib `net/http` (1.22 method patterns give the 405s) |
| zod schemas in `lib/api_v2/schemas/*` | v2 validation | Hand-written structs plus the shared v2 kit (core-data). The `oneshotRunsQuery` coercion is `strconv` with range checks. |
| `better-sqlite3` | Tables | `modernc.org/sqlite` via `database/sql`. Keep `MAX()` bare-column semantics (the SQLite engine handles it). |
| `node-pty` (Manager PTY) | Interactive Manager | `github.com/creack/pty` (`pty.StartWithSize`, `Setsize`). The SIGTERM and exit-code mapping must match. |
| `node:child_process` `execFile`/`execFileSync`/`spawn` | claude -p, ssh, git, tar, pkill, npx | stdlib `os/exec` with `CommandContext` timeouts. To close stdin, leave `cmd.Stdin` nil. Use `Setpgid` for detached sweeps. |
| global `fetch` + `AbortSignal.timeout` | LLM APIs; MCP and hook relays | stdlib `net/http` with `http.Client{Timeout}` |
| `@modelcontextprotocol/sdk` (McpServer, StdioServerTransport) + zod input shapes | Local MCP server | Official Go SDK `github.com/modelcontextprotocol/go-sdk/mcp` (stdio transport). Tool input schemas must come out as JSON Schema equal to zod's (descriptions, optional versus required); write them explicitly rather than trusting struct inference. |
| Hand-rolled JSON-RPC (`server.standalone.mjs`) | Remote MCP | **Keep shipping the JS file** (`go:embed`, extracted into the bundle), or cross-compile a Go agent binary per remote OS/arch. See §10. |
| `node:crypto` (`createHash sha256`, `randomUUID`) | Bundle hash; session ids | stdlib `crypto/sha256`; `github.com/google/uuid` or a few lines over `crypto/rand` |
| FNV-1a (hand-rolled) | One-shot cache key | stdlib `hash/fnv` (an in-memory key, so exact parity is irrelevant) |
| `node:fs` sync ops, tail reads, `readdirSync({recursive})` | Transcripts and config files | stdlib `os`, `io`, `path/filepath` (`WalkDir`), `ReadAt` for tails, `bytes.LastIndex` for the goal scan |
| `EventEmitter` (`eventBus`; the Manager's data/exit) | Events | The core-data bus package; per-session fan-out with channels |
| `setTimeout`/`setInterval`/`queueMicrotask` | Settle, echo poll, backoff, deferred resolve | `time.AfterFunc`, `time.Ticker`, goroutines. Emulate the microtask deferral by emitting after the synchronous fan-out returns. |
| `globalThis` singletons | HMR survival | Plain package-level state behind `sync.Mutex`; HMR does not exist in Go |
| TOML string escaping (`tomlStr`, hand-rolled) | Codex profile and `-c` argv | Port the ~30 lines as they are. **Do not** use a TOML library to re-emit the profile, because the trust tables must be byte-copied. |
| `JSON.stringify(x, null, 2)` | Settings and config files | `json.MarshalIndent(x, "", "  ")` with an `Encoder` that has `SetEscapeHTML(false)` |
| `renderBufferToText` (headless xterm) for the Manager context transcript | — | Owned by pty-terminals (a VT emulator in Go, e.g. `github.com/hinshun/vt10x` or the pty package's own) |
| Langfuse sender | Tracing | google-monitoring-extensions |

---

## 8. Dependencies on other subsystems

| Key | What agent-driver calls into it for |
|---|---|
| **core-data** | DB handle and migrations (`oneshot_run`, `manager_run`, the boot sweep, plus the lazily created `concurrency_sample` to fold in). Settings: `getSettings`, `resolveLauncher`, `resolveOneshotLauncher`, `resolveInteractiveLauncher`, `launcherKind`, `harnessEnabled`, `launcherEnabled`, `extensionEnabled`. The event bus. Notifications: `createNotification` (`once`), `markRead`/`markUnread`, `resolveTaskNotifications`, `unreadCount`, `clearOnce`. `paths.binDir` (the pi-runs and handoffs dirs). The v2 route kit and error envelope. |
| **tasks-workspaces** | `lib/tasks.ts`: `getTask`, `getTaskByCwd`, `moveTask`, `recordJudgeVerdict`, `clearJudgeVerdict`, `setClaudeSessionId`, `recordUserPrompt`, `clearLastUserPrompt`, `clearUserPromptsForTask`, `clearQueuedMessages`, `setPastebin`/`getPastebin`, `setAutoResumeSuppressed`, `docWriteDenyReason`, `isDocWrite`, `docUrlsIn`, `googleDocUrls`, `confluenceWriteUrl`, `recordTaskDocument`, `recordTaskWorkflowRun`, `judgeEnabledFor`, `decodeMode`, `managerHandlesSessionStop`, `managerContextCaps`, `resolvedFlow`, `enqueueMessage`, `recordInjectedPrompt`, `sessionTitleFor`, `sessionDisplayName`, `isHarnessNotification`, `epicLabelForTask`, `integrationBranchForTask`, `stackboardMcpServer`, `ResolvedMcpServer`. `lib/runs.ts`: every `agent_run` setter in §3.2, plus `getRun`, `latestRunForTask`, `isTransientRole`, `clearedSessionId`. Also `lib/repos.ts` `getRepo`; `lib/background_tasks.ts`; `lib/subagents.ts`; `lib/tool_calls.ts`; `lib/sessionResume.ts` (cleared-title helpers); `lib/memory.ts` `encodeCwd`; `lib/manager_decisions.ts` (CLI-written log); `lib/auto_compact.ts` (`idleCompactBlockReason`, `isClaudeIdleCompaction`, `lastCacheTtl`); `lib/cache_expiry.ts`; `lib/spawn_settings.ts`. |
| **pty-terminals** | `ptyManager`: `liveRunIdForTask`, `liveRunIds`, `start`, `restart`, `stop`, `write`, `hasPendingInput`, `renameAfterSettle`, `takePendingAutoRename`, `fenceForClearReinject`, `rerender`, `ensureSeeded`, `getBufferState`, `onceExited`. Also `buildLaunch`, `spawnProcessEnv`, `stackboardLauncherEnv`, `stripAnsiForScan`, `buildSessionRestraintArgs`, `remoteControlArgs`, `applyFullscreenEnv`; `lib/terminal_buffer` (`appendReplay`/`readReplay`); `lib/render_buffer`; `lib/message_queue` (`consumeKickoffPrompt`, `reconcileQueueFlush`, `flushQueuedMessages`, `parkedOnBgTask`); `auxManager`, `chatManager`. **Reverse dependency:** pty-terminals calls this subsystem's `markRunWorking`/`extendRunWorking`, `resolve*HooksConfigPath`, `buildResetEnv`, the codex/agy/pi config and argv builders, `transferSession`/`saveHandoffCarry`, `syncRemoteRuntime`/`ensureReverseTunnel`/`pushSessionSettings`/`ensureRemote*`/`resolveRemoteResume`/`ensureLocalPlaywrightMcp`, and `killWorktreeProcesses`. The WebSocket source table reads `managerSession.getBufferState`. |
| **realtime-cli-packaging** | v2 event mapping for the emitted events. The token gate (tunnel traffic stays "local"). The `stackboard` binary subcommands this subsystem needs (`hook post`, `hook agy`, `mcp agent-state`). Shipping the `hooks/` dir, `pi-extension.mjs`, the statusline and the standalone MCP JS (`go:embed` + extract). The process ledger and Activity Monitor (`managerSession.activity()`). The CLI the Manager drives (the `x-stackboard-manager` header, `STACKBOARD_INJECT_ONLY`). The statusline's `/api/runs/context|model` routes. |
| **github-outbound** | `lib/outbound_guard` (`directPostDenyReason`, `preToolUseDeny`, `OUTBOUND_GUARDS`); `lib/pr_actions.mjs` (`prBashAction`, `prActionAttach`, `prHostDownDenyReason` — also compiled into `stackboard hook post`); `attachPr`, `hasOpenTrackedPr` (tasks.ts); `applyPrLabel`; `retargetChildPr`. The endpoints the MCP tools relay to: `prs/act`, `prs/track`, `pr-comments/enqueue`, `outbound`, `outbound/cancel`. The poller consumes `isHandlingTask` and `workingRunIds`. |
| **orchestrator-flows** | `lib/orchestrator_dispatch` (`advanceIdleWorker`, `launchReviewer`, `noteTurnSucceeded`, `recoverFromStopFailure`, `finishActionResult`, `finishAudit`, `finishReportBlocked`, `finishPrReview`, `finishVerification`, `dispatchProject`); `lib/orchestrator` (`parseOrchestrator`, `createChildCard`, `finalizePlan`, `getProject`, `updateProject`, `read/writeProjectPrd`, `read/writeProjectDesign`, `applyRoadmap`, `normalizeDeliverables`, `recordOrchestratorEvent`, `isCascadeManagedCard`, `ensureProjectPrdPath`, `projectDesignPath`); `lib/orchestrator_resume` (`startReadyPhase`, `startPlannerSession`); `lib/review.finishReviewRound`; `lib/flows.runSessionStopFlow`; `lib/flow_engine` (calls `runOneshotAgent`, `runManagerSession`, `wake`); `lib/agents` (`resolveAgents`, `judgeLauncherName`, `AgentDef`/`OutputKey`, the Judge and Manager definitions and prompts); `lib/actions` (`surfaceStop`; its `extract_transcript` step calls `resolveExchange`); the cron registry (`builtin:concurrency-sample`); `lib/priority.noteTurnEdge`; `lib/action_items`. |
| **slack-jira-people** | `lib/jira.onColumnChange` (every transition); `lib/slack` (`channelForRepo`, `openImChannel`); `lib/slack_activity.linkedConversationsForKey`; `lib/slack_queue.enqueueSlackSend`; `lib/meet` (`isMeetingCopilotTask`, `onMeetingCopilotStop`). `runOneShot`/`runOneshotAgent` callers: `people_summary`, `jira_update_queue`, the slack routes. |
| **google-monitoring-extensions** | `lib/extensions` (`ownedEnabled("guards")`, `setupPending`, the extension tool list and relay routes); `lib/langfuse` (`langfuseClaudeEnv`, `langfuseHookGroup`, `sendLangfuseTrace`, `traceAgyTurns`, `tracePiTurns`, the `langfuse_codex` turn builder); `lib/status_checks` (the `oneshot` probe reads `oneshotFailureStreak`; harness probes); `lib/usage_snapshot` (`parseAgyUsageOutput`); `lib/playwright_login` (`playwrightSharedLoginEnv`); the gmail enqueue, google-flow images and files routes the MCP tools relay to. |

---

## 9. Tests

Run on the Go server: the suite boots one throwaway host (`conformance/host.go`) and drives it over
HTTP. Fixture sessions are an echoing shell PTY from `conformance/seed.go`; **no real `claude` is
ever spawned**. Many tests here are **source pins**: they `readFileSync` a TS file and regex it, or
import a `.mjs`/`.ts` module directly. Those do **not** carry over to the Go server as they are.
They must be re-pointed at Go sources or re-expressed as Go unit tests. The tables below separate the
two kinds.

### Black-box HTTP (become the Go conformance suite as they are)

They are Go now: `test/ask-user-unpark.test.mjs` is `conformance/ask_user_unpark_test.go`, `test/api-v2/runs.test.mjs` is
`conformance/api-v2/runs_test.go`, and so on.

| Test | What it asserts at the HTTP level |
|---|---|
| `test/api-v2/retired-routes.test.mjs` | Every retained route answers: `POST /api/{agent,aux,manager}-hooks/<ev>` with `{}` → 200; `DELETE` on each `/api/mcp/*` → **405**. **D7 flows:** `AgentState` moves the lane (`judge_last_source == "agent"`, reason recorded); an invalid state is a 200 no-op; the statusline routes record context and model. |
| `test/api-v2/sessions.test.mjs` | `GET /api/v2/manager` → `max_concurrent == agents.manager.max_concurrent ?? 1`; `DELETE` → `{stopped:0}`; unknown id → 404; `messages`/`resize` on a dead Manager → 409. `manager-runs` built from a seeded `manager_decision`; `manager-runs/history` lists seeded `manager_run` rows (`limit=0` → 400); `{session}` rejects non-uuid ids and missing transcripts with 404. |
| `test/api-v2/runs.test.mjs` | `GET /api/v2/oneshot-runs`: newest first, `limit`, `agent=`, `task_id=` filters, ms timestamps, booleans, parsed outputs, prune-on-read, `limit=0` → 400. |
| `test/api-v2/page-orphan-routes.test.mjs` | `GET /api/v2/hooks` folds the registry, the live command and the disabled list. `GET /api/v2/ssh-hosts/{unreachable}` → 200 `ok:false`. `POST …/tools` shape. `POST …/key` with no password → 400, with a wrong one → 200 `ok:false`. |
| `test/ask-user-unpark.test.mjs` | PostToolUse AskUserQuestion un-parks `awaiting_user_action` and `awaiting_feedback`, but not an orchestrator child. `Notification permission_prompt` parks, and the next hook un-parks; no un-park without a prior park. |
| `test/background-tasks.test.mjs` | PostToolUse `run_in_background` records the start; foreground is ignored; Stop's list adopts, finishes, keeps terminal statuses; a missing field is "no news"; a `<task-notification>` prompt settles; path-like ids rejected. Includes the v2 background-task routes and the kill route. |
| `test/stop-judge-off.test.mjs` | With the Judge agent off, a Default card's Stop parks in `awaiting_user_action`; an explicit-Off card stays `in_progress`. |
| `test/pr-url-record.test.mjs` | PostToolUse records the PR for `gh pr create` and for a curl POST to the pulls endpoint, and ignores a read. |
| `test/last-prompt.test.mjs` | UserPromptSubmit sets the last prompt (task and aux); `<task-notification>` and `<agent-message>` are ignored; kept through compact; dropped on `/clear` (`SessionStart source=clear`), for both `agent-hooks` and `aux-hooks`. |
| `test/subagents.test.mjs` | SubagentStart/Stop records and finishes; a typeless SubagentStop is ignored; the transcript route. |
| `test/task-documents.test.mjs` | Which PostToolUse calls record a document (writes only; Confluence REST/MCP/Google ids); the PreToolUse doc-write deny. |
| `test/claude-idle-compact.test.mjs` | PreCompact blocks idle compaction for a task whose Auto-compact is Off; never blocks a context-full one; Stop records the cache TTL; an allowed idle compaction posts no Compacted ping. |
| `test/stuck-bg-task-items.test.mjs` | Stop-driven `bg_wait_since` clock, the user-reply reset, a single action item (with the cron sweep). |
| `test/api-v2/priority.test.mjs` | Hook turn edges (`agent-hooks/*?run=`) feed the priority queue. |
| `test/api-v2/tasks.test.mjs` (around line 1550) | PreToolUse and StopFailure drive orchestrator recovery and lanes. |
| `test/pr-comment-queue.test.mjs` | The PreToolUse deny of direct `gh pr comment`/review for a task run **and** under `?guard=1`; also pins that every `hooks/*.json` routes Bash PreToolUse to `?guard=1` or `?run=`. |
| `test/api-v2/extensions.test.mjs` | `?guard=1` honours a switched-off extension's guard. |
| `test/api-v2/orchestrator.test.mjs`, `test/events-v2.test.mjs`, `test/helpers/fixtures.mjs` | Create cards through `POST /api/mcp/plan?run=` (`create_subtask`). |
| `test/ws-terminal.test.mjs` | `SessionEnd`/`SessionStart` hooks drive the rename fence and re-render nudge on a live PTY. |
| `test/blocked-lane.test.mjs` (HTTP half), `test/sessions-visibility.test.mjs`, `test/queue-timeout.test.mjs` | Indirect coverage of lane and verdict rules and of the queues the MCP tools enqueue into. |

### Unit tests and source pins (re-point at Go, or port as `_test.go`)

| Test | What it pins |
|---|---|
| `test/platform/hooks.test.mjs` | Resolver identity on darwin except PreToolUse's exec form; win32 rewrites with no bash, `cat` or `\|\| true`; no `/api/` report dropped. |
| `test/stop-hook-retry.test.mjs` | Runs the real Stop hook command and the exec form against a refused port; retries only on refusal. |
| `test/agent-teams-off.test.mjs` | The env block always carries `"0"`, spread last, at every spawn site. |
| `test/launcher-auth.test.mjs` | Token mirroring; the reset-env splice; the judge's `--safe-mode` keyed on the API key; one-shot launcher resolution. |
| `test/agent-runs-logged.test.mjs` | Every `runOneShot`/`streamAgent` names its agent; only the two runners reach the backends; an exact spawner and node-pty import list. |
| `test/judge-reasoning-budget.test.mjs` | The Fireworks, MiniMax, OpenRouter and Gemini switches; one fallback; no second fetch path in `llm.ts`. |
| `test/codex-hook-trust.test.mjs` | Trust tables carried before overwrite, tables only; no duplicate headers; the codex rename anchors; the status-line items. |
| `test/codex-mcp.test.mjs` | `-c` rendering, deference to the user's tables, strict mode, and that `lib/codex.ts` returns the overrides plus the system prompt as argv. |
| `test/codex-launch-argv.test.mjs`, `test/agy-launch-argv.test.mjs`, `test/chat-resume-argv.test.mjs`, `test/chat-stop-escalation.test.mjs` | Per-spawn-site argv rules; the Manager refuses non-Claude launchers. |
| `test/agy-backend.test.mjs` | `agyLaunchArgs`, `renderAgySettingsJson`/`renderAgyHooksJson` (no run id, MCP gate always on, disabled hooks), the workspace plugin. |
| `test/pi-backend.test.mjs` | `piLaunchArgs`, run config files (0600, beside the DB, 14-day prune), the active-branch transcript reader; **runs `hooks/pi-extension.mjs` for real** against a stub host (event order, hook switches). Still valid as is, because the extension stays JS. |
| `test/session-handoff.test.mjs`, `test/claude-to-codex.test.mjs` | Every ordered harness pair, the full chain claude→codex→agy→pi→claude with flat history, `newSince`, the codex `session_meta` header. |
| `test/mcp-server-loads.test.mjs`, `test/mcp-chat-tools.test.mjs` | The MCP server starts and exits 0 on stdin EOF; a chat session gets only task-free tools. Re-point these at `stackboard mcp agent-state` (the second uses the MCP client SDK over stdio, so it is effectively black-box). |
| `test/oneshot-health.test.mjs` | The `oneshot` status probe goes from ok to failing past the threshold (writes `oneshot_run` via sqlite, reads `/api/v2/status`). |
| `test/extension-manifests.test.mjs` | Every harness kind has an extension under its own id. |
| `test/langfuse-{codex,agy,pi}.test.mjs`, `test/gemini-credits.test.mjs` | Peripheral; owned by google-monitoring-extensions. |

**Coverage gaps worth closing in Go**, because nothing tests them black-box today:
- `/api/mcp/{prd,design,review-round,pr-review,verify,blocked,action-result,audit,slack,pastebin}`
  bodies and status codes (only `plan` is driven).
- The `/goal` suppression.
- The `/clear` lane move and the cleanup bundle.
- PostCompact ping suppression.
- The Manager pool lifecycle (no claude is spawned).
- The judge chain end to end (no LLM).
- The `GET /api/v2/manager-runs/{session}` happy path.

---

## 10. Proposed Go layout and port order

```
internal/hooks/          settings-file builder (embed hooks/*.json), HOOKS registry, buildResetEnv,
                         platform resolve; GET /api/v2/hooks
internal/hooksink/       POST /api/agent-hooks/{event}, /api/manager-hooks/{event}, /api/aux-hooks/{event}
                         (agent-hooks split by event into files; per-task mutex; detached ctx)
internal/concurrency/    working heartbeat, permission park, concurrency_sample table + stats
internal/oneshot/        backends (anthropic, openai, claude -p), runner + parse + LRU, runOneShot,
                         streamAgent, oneshot_run log + failure streak; GET /api/v2/oneshot-runs
internal/judge/          transcript exchange readers (claude/codex/agy/pi, local + ssh), derived inputs,
                         goal scan
internal/manager/        pool, paste/echo gate, run log, transcript parser, preempt/void, context
                         builder; /api/v2/manager*, /api/v2/manager-runs*
internal/autostart/      wake(), dispatchManagerForNotification, runManagerSession, claim gate, renderTemplate
internal/harness/codex/  profile TOML + trust carry, -c MCP argv, launch args, rollout reader
internal/harness/agy/    .agents writer, plugin, launch args, transcript reader, usage parser, trust
internal/harness/pi/     launch args, run-config files, session locator, reader
internal/handoff/        pure leaf (session_handoff.mjs + claude_to_codex.mjs) + fs half
internal/remote/         ssh exec/ControlMaster, preflight/install, tunnel supervisor, runtime bundle
                         (embed standalone MCP + hook scripts), seeding, drops, local Playwright MCP;
                         /api/v2/ssh-hosts*
internal/mcpserver/      `stackboard mcp agent-state` (official Go SDK, stdio); tool table with
                         verbatim titles/descriptions/schemas
internal/mcproutes/      /api/mcp/* adapters (thin; call orchestrator-flows / slack / tasks)
cmd/stackboard hook post|agy   subcommands replacing post-hook.mjs / agy-hook.mjs
```

### Port order inside the subsystem

The strangler proxies whatever is not yet ported.

1. **`internal/oneshot` (log + backends + runner).** No PTY, easy to test against a stub HTTP server;
   unblocks the judge for every caller. Then `GET /api/v2/oneshot-runs`.
2. **`internal/concurrency`.** A small, pure-ish leaf with no dependencies beyond the DB and live run
   ids, which pty-terminals needs early.
3. **`internal/hooks` + `GET /api/v2/hooks`**, then `cmd hook post` (embed the committed JSON; only
   PreToolUse switches its exec-form command from `node post-hook.mjs` to the Go binary).
4. **`internal/judge`** (exchange readers, goal scan), together with `internal/handoff`'s pure leaf;
   both are fixture-testable.
5. **`internal/hooksink`.** Start with aux-hooks and manager-hooks (tiny), then agent-hooks, event by
   event, in the §2.1 order. Cut over only once the black-box tests in §9 pass on Go. This is the
   biggest single risk: one file's ordering carries all the semantics.
6. **`internal/mcproutes`** (thin adapters), once their orchestrator, slack and tasks callees are
   ported or reachable.
7. **`internal/mcpserver`.** Byte-compare `tools/list` against the JS server's output before cutover.
   The descriptions are prompts.
8. **`internal/manager` + `internal/autostart`.** This needs pty-terminals' replay buffer, renderer
   and WebSocket source table.
9. **Harness adapters: codex, agy, pi.** Called from pty-terminals' spawn, so they land with that
   subsystem's `start()`.
10. **`internal/remote`** last: it needs real hosts to verify, and has the least test coverage.

### Decisions for the porter

- **Remote MCP and hooks.**
  - *Option A (lazy, recommended first):* keep `server.standalone.mjs`, `post-hook.mjs` and
    `pr_actions.mjs` as embedded JS in the remote bundle. The remote already must have node ≥ 18
    (preflight enforces it).
  - *Option B:* cross-compile `stackboard` for the remote's `uname -sm` and ship it instead. That
    drops the node requirement but needs per-arch artifacts and a bundle-hash scheme over binaries.
- **Local hook and MCP commands.** Local hook and MCP commands become `<abs path to stackboard> hook post …` and
  `stackboard mcp agent-state`. Keep every **curl** hook command byte-identical: Codex trust digests
  and test pins depend on them. Update agy's "did StackBoard write this global entry?" detector to
  recognize the new command too.
- **`pi-extension.mjs` stays JS.** So do the statusline shell script and the Langfuse Python hook. Go
  extracts the `hooks/` dir from `go:embed` to a stable path (for example beside the DB) and sets
  `STACKBOARD_HOOKS_DIR` to it.
- **The hard-coded `homedir()` paths** (`~/.stackboard/logs/hooks.jsonl` and the `*-settings.json`
  files) ignore the test host's isolated dirs today. Moving them under the paths resolver is a safe
  improvement. Flag it in the PR as a behaviour change rather than doing it silently.
