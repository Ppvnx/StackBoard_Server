# Porting spec — `orchestrator-flows`

The Orchestrator (autonomous project delivery), the Agent+Flow engine's runtime half, the cron engine,
scheduled messages, the priority queue + groomer, action items, Morning Warm, the nag read and the Forced
Break clock.

Source of truth is the TypeScript host (`lib/`, `app/api/`). Where this spec and a TS comment or doc disagree,
the **code** won; where a narrative doc disagreed with the code it is called out (§6 "doc drift").

Conventions used below: "seconds" = SQLite `unixepoch()` integer seconds (the `lib/` convention);
"ms" = epoch milliseconds (the `/api/v2` wire convention). `KEY` = a task's `jira_key`.

---

## 1. Files in scope

### Core modules

| Path | Lines | Role |
|---|---:|---|
| `lib/orchestrator.ts` | 3082 | Data layer: project/child JSON blobs on `task.orchestrator`, DAG edges, delivery ledger, project CRUD, keeper task, feature branch, file-canonical PRD/design/mission/spec docs (local + SSH, git publish-to-base), phases/roadmap, kickoff rendering, `createChildCard`, `finalizePlan`, caps constants, `describeChildState`. |
| `lib/orchestrator_dispatch.ts` | 2077 | The zero-human cascade: ready-card selection, serial dispatch queue, worker/reviewer/verifier/auditor launches, gate-report handlers (`finish*`), typed blockers + sweep, stall detection, nudges, StopFailure recovery, building-project sweep, bus subscriptions. |
| `lib/orchestrator_resume.ts` | 636 | Stage-session starters (discovery/designer/planner), stage-aware `resumeProject`, two-pass Resume with recheck, the 5-min monitor, stranded re-notify, `startReadyPhase` (parallel phases). |
| `lib/review.ts` | 210 | Multi-round PRD peer review: fresh reviewer per round, content-hash change detection, chain/stop. |
| `lib/orchestratorPrompts.ts` | 660 | Default system prompts + kickoff templates for every builtin session agent (orchestrator roles, keeper, researcher, meeting copilot, Slack/email reply, read-only PR reviewer). Pure strings. |
| `lib/cron.ts` | 938 | Cron engine: `cron_job`/`cron_run` CRUD, builtin job registry (~25 jobs that call into every subsystem), runner with log capture, scheduler tick. |
| `lib/cron_expr.ts` | 183 | Pure 5/6-field cron parser: `cronDue`, `firesSubMinute`, `validateCron`, `nextRuns`. |
| `lib/scheduled.ts` | 209 | Scheduled messages: stage, cancel, list, deliver via Auto Start `wake()`. |
| `lib/flow_engine.ts` | 501 | Generic flow runner: step execution, gates, mappings, chaining, bus listeners, `schedule.fired` sweep. |
| `lib/flows.ts` | 140 | Off-bus seams: `runBuiltinFlow` (job-fired flows) and `runSessionStopFlow` (Stop hook → Judge chain). |
| `lib/flow_state.ts` | 31 | `flow_trigger_state` key/value cursors. |
| `lib/flow_match.mjs` | 29 | Pure `slack.message` match (channel + case-insensitive regex). |
| `lib/morning_warm.ts` | 374 | Morning Warm: claude.ai cloud routines CRUD over the remote trigger API. |
| `lib/priority.ts` | 1647 | Priority queue: candidate SQL + rule table, fold of notifications, `listPriority`, defer/dismiss, "recently processed", the groomer. |
| `lib/action_items.ts` | 1357 | Action items: propose (dedup/link/re-ask), accept dispatch, resolve/reopen, Slack/Gmail producers, self-closing sweeps, stuck-background-task items, AI link suggestion. |
| `lib/forced_break.ts` | 149 | Forced Break work/break clock (extension-owned). |

### HTTP layer in scope

| Path | Lines | Role |
|---|---:|---|
| `app/api/v2/projects/**` (17 route files) | ~900 | Orchestrator v2 surface. |
| `app/api/v2/projects/present.ts`, `stage.ts` | ~250 | Row→wire mappers; shared stage-session guards. |
| `app/api/v2/cards/[id]/blockers/**` | 97 | Typed-blocker file/clear. |
| `app/api/v2/{flows,cron-jobs,scheduled,priority,action-items,morning-warm,nag,forced-break}/**` | ~770 | Remaining v2 groups (+ `cron-jobs/present.ts`, `action-items/shared.ts`). |
| `lib/api_v2/schemas/orchestrator.ts`, `priority.ts`, `action_items.ts`, `forced_break.ts` | 776 | zod wire schemas. |
| `lib/api_v2/schemas/config.ts` (flows/cron/scheduled/morning-warm part, ~L280–700) | ~300 | zod wire schemas. |

### Adjacent code the port must take with it (not in the brief's list, but nothing works without it)

| Path | Lines | Why |
|---|---:|---|
| `app/api/mcp/{prd,design,review-round,plan,pr-review,verify,action-result,blocked,audit}/route.ts` | 755 | The stage agents' machine interface: every `finalize_*` / `report_*` / `finish_*` / `create_subtask` MCP tool lands here and calls straight into this subsystem. |
| `lib/actions.ts` | 397 | The flow ACTION runtime (`wake_task`, `start_task`, `resolve_lane`, `extract_transcript`, `judge_inputs`, `build_task_context`, `start_meeting_copilot`). `start_task` is pure flows. |
| `lib/agents.ts` (flow half: types ~L560–830, `builtinFlows` ~L1617–2000, `resolveFlows`/merge/normalize/legacy migration) | ~900 of 2976 | Flow registry (`FLOW_EVENTS`, builtin flow defs, settings-override merge). The agent half belongs to agent-driver. |
| `lib/epic_branch.ts` | 71 | `ensureEpicBranch` (create feature branch on origin), `retargetChildPr`. |

**Total TS in scope ≈ 15,200 lines** (12,223 lib + 1,920 routes/helpers + ~1,076 schemas); adjacent ≈ 2,100 more.
Roughly 40% of the lib lines are comments recording invariants — §6 distils them.

---

## 2. HTTP surface

All `/api/v2/*` routes go through the v2 route wrapper (core-data's `lib/api_v2`): request body validated
against the named zod schema (→ `invalid_request` 400), response validated against the response schema,
errors in the v2 error envelope (`not_found` 404, `conflict` 409, `invalid_request` 400, `internal` 500).
**Auth:** no per-route auth. The host token gate applies globally (loopback free; any other client needs
`Authorization: Bearer <minted token>`). None of these routes stream: no SSE, no WebSocket, no long-poll,
no redirects. Live updates reach clients through `GET /api/v2/events` resources (§4).

Schema names below are exports of `lib/api_v2/schemas/<group>.ts`.

### 2.1 Projects (group `orchestrator`) — 21 routes

| Route | Request → Response | Notes |
|---|---|---|
| `GET /api/v2/projects` | → `projectsSchema` (`{items: projectSummarySchema[]}`) | Sort: live first, archived (`status=done` or `stopped`) last, then `updated_at` desc. `has_prd` from the blob only (never reads files). `done_count` = cards in `done`∪`obsolete`. `updated_at` seconds→ms. |
| `POST /api/v2/projects` | `createProjectBody` `{title?, jira_key?, goal?, repo_ids?}` (one of title/jira_key) → `projectSchema` | `createProject`. Jira key must resolve to an Epic not already on the board, else 400 with the lib message. Side effects: epic task created (`judge_enabled=0, manager_enabled=0`), workspaces from `repo_ids` (first = primary), `integration_branch` defaulted to `epic/<slug(KEY)>`, branch ensured on origin, keeper synced. |
| `GET /api/v2/projects/{id}` | → `projectSchema` | 400 non-integer id; 404 if the task is not a project. `live_run_id`/`keeper_run_id` from the live PTY map, NOT `agent_run`. PRD materialised from file. Caps `review_max_attempts`/`verify_max_attempts` = 3. |
| `PATCH /api/v2/projects/{id}` | `projectPatchBody` `{prd?, spec?, goal?, status?, repo_ids?, integration_branch?}` → `projectSchema` | `prd` FIRST: writes+commits the repo file and publishes to base (400 when no provisioned worktree). `integration_branch`: `setEpicIntegrationBranch` → `applyFeatureBranchToCards` → `resumeProject`, in that order (`""` clears). Rest merged into the blob. |
| `DELETE /api/v2/projects/{id}` | → `deletedSchema` | Stops every card session then the epic's, `deleteTask` each (worktrees torn down, edges cascade). |
| `POST /api/v2/projects/{id}/dissolve` | → `dissolvedSchema` `{dissolved:true, card_ids}` | Stop sessions, delete keeper task, drop DAG edges, NULL the blob on epic+cards (one tx), emit `task.changed` per task. Ledger rows stay. Project GET 404s afterwards. |
| `POST /api/v2/projects/{id}/repos` | `attachRepoBody` `{repo_id}` \| `{new_repo_path}` → `projectSchema` | `new_repo_path`: `git init -b main` + empty commit if not a repo, then `addRepo`. Inserts a `pending` primary-if-first workspace with base = feature branch. 400 on any lib throw. |
| `PATCH /api/v2/projects/{id}/repos` | `primaryRepoBody` `{primary_workspace_id}` → `projectSchema` | 400 if the workspace is not attached to the epic. |
| `POST /api/v2/projects/{id}/resume` | → `resumeSchema` `{actions: string[], recheck: bool}` | Re-arms an `exhausted` audit HERE (round = `AUDIT_MAX_ROUNDS-1`, status idle), then `syncKeeperTask`, then `resumeProjectWithRecheck` (nudge-first pass now + hard recheck after heartbeat+60s). Idempotent; `actions: []` on a healthy (or stopped) project. |
| `POST /api/v2/projects/{id}/stop` | `stopBody` `{stopped}` → `stoppedSchema` `{stopped, actions}` | `true`: set flag, stop card sessions then the epic's (silent). `false`: clear flag, `actions = resumeProject(id)`. |
| `POST /api/v2/projects/{id}/phases` | `startPhaseBody` `{phase?}` → `phaseStartedSchema` `{run_id, already_running:false, phase, mode:"plan"\|"draft"}` | 409: not phased; a session is live on the epic; no startable phase. `mode=plan` when the phase PRD file exists (status→planning unless another phase is building), else discovery drafting. |
| `POST /api/v2/projects/{id}/discovery` | → `sessionStartedSchema` `{run_id, already_running}` | Guards (`stage.ts`): 409 no workspace; live epic session ⇒ `{run_id: live, already_running:true}`. |
| `POST /api/v2/projects/{id}/plan` | → `sessionStartedSchema` | Same guards + 409 when PRD is empty. **Replans from scratch** (deletes the active phase's cards). |
| `POST /api/v2/projects/{id}/review` | → `sessionStartedSchema` | Same guards + needs PRD. Starts review round 1. |
| `GET /api/v2/projects/{id}/design` | → `projectDocSchema` `{path\|null, content\|null}` | Read on demand, never inlined. |
| `POST /api/v2/projects/{id}/design` | → `sessionStartedSchema` | Same guards + needs PRD. Starts the Designer. |
| `GET /api/v2/projects/{id}/mission` | → `projectDocSchema` | |
| `POST /api/v2/projects/{id}/mission` | `docBody` `{content}` → `docWrittenSchema` `{path}` | 409 no mission path and no PRD path; 400 on write failure (no repo/worktree, path outside `docs/prds/`). |
| `GET /api/v2/projects/{id}/phases/{phase}/doc?kind=prd\|design\|spec` | → `projectDocSchema` | `kind` defaults `prd`; 400 other kinds; 404 if the phase has no `prdPath`. design/spec paths derived from the phase PRD. |
| `POST /api/v2/projects/{id}/phases/{phase}/doc?kind=…` | `docBody` → `docWrittenSchema` | `kind` stays in the query on POST too. |
| `GET /api/v2/projects/{id}/events?limit=&cursor=` | → `orchestratorEventsSchema` (paged: `{items, next_cursor}`) | Ledger newest first. `limit` 1–500 default 100; cursor = last row id (fetch `limit+1` to decide `next_cursor`); 400 bad cursor. `kind` is an OPEN string on the wire. |

### 2.2 Cards (group `orchestrator`) — 2 routes

| Route | Request → Response | Notes |
|---|---|---|
| `POST /api/v2/cards/{id}/blockers` | `fileBlockerBody` `{type: external_pr\|external_condition\|decision, label, pr_url?, probe?, question?}` (field required per type) → `blockerFiledSchema` `{message}` | 409 not a cascade card. Same lib call as the `report_blocked` tool but with **no run to stop**. Card → `backlog`, ledger `blocked`, decision ⇒ notification. |
| `PATCH /api/v2/cards/{id}/blockers/{index}` | `clearBlockerBody` `{cleared:true, answer?}` → `{message}` | `index` = position in the card's blocker array (cleared ones included). 404 missing index; 409 already cleared / not a card. All cleared ⇒ `dispatchProject`. |

### 2.3 Flows (group `config`) — 6 routes

| Route | Request → Response | Notes |
|---|---|---|
| `GET /api/v2/flows` | → `flowsSchema` `{items: flowSchema[], events, actions}` | Resolved flows (code builtins merged with `settings.flows` overrides), minus any owned by a disabled extension (`owns.flows`) or bound to a disabled extension's trigger (`owns.flow_events`). `events` = `FLOW_EVENTS` (filtered the same way); `actions` = action catalog. |
| `POST /api/v2/flows` | `createFlowBody` (steps ≥1) → `flowSchema` | 409 id exists, or the flow did not survive normalisation. Writes `settings.flows`. |
| `GET /api/v2/flows/{id}` | → `flowSchema` | 404 unknown or extension-owned-and-off. |
| `PATCH /api/v2/flows/{id}` | `updateFlowBody` → `flowSchema` | Stores the MERGED flow whole in `settings.flows` (freezes a builtin's chain). |
| `DELETE /api/v2/flows/{id}` | → `deletedSchema` | Removes the override; builtin with no override ⇒ 409. |
| `POST /api/v2/flows/{id}/run` | → `flowRunSchema` `{ran, steps: {stepId: {key: string}}}` | Runs NOW, bypassing conditions, honouring `enabled` (`{ran:false, steps:{}}` when off). Entry values `{cadence, fired_at: "<unix seconds>"}`. **Synchronous**: awaits the whole chain (one-shot LLM calls, session spawns). |

### 2.4 Cron jobs (group `config`) — 6 routes

| Route | Request → Response | Notes |
|---|---|---|
| `GET /api/v2/cron-jobs` | → `cronJobsSchema` | Builtins first (`ORDER BY kind, id`), each with `runs` limited to `settings.cron.keep_runs`. Seconds→ms in the presenter (`toCronJob`). Runs `ensureBuiltins`. |
| `POST /api/v2/cron-jobs` | `createCronJobBody` `{name ≤100, schedule, command}` → `cronJobSchema` | Only `command` jobs; key `custom:<uuid>`; 400 `invalid schedule: <parser message>`. |
| `GET /api/v2/cron-jobs/{id}` | → `cronJobSchema` | |
| `PATCH /api/v2/cron-jobs/{id}` | `updateCronJobBody` → `cronJobSchema` | `schedule`/`enabled` on any job; `name`/`command` silently ignored on builtins. 400 bad schedule. |
| `DELETE /api/v2/cron-jobs/{id}` | → `deletedSchema` | Builtin ⇒ 409. |
| `POST /api/v2/cron-jobs/{id}/run` | → `cronRunStartedSchema` `{started:true}` | Fire-and-forget; bypasses schedule AND the Away switch. 404 unknown; 409 already running. |

### 2.5 Scheduled messages (group `config`) — 3 routes

| Route | Request → Response | Notes |
|---|---|---|
| `GET /api/v2/scheduled` | → `scheduledMessagesSchema` | Pending soonest-first, then rows created in the last 24h newest-resolved-first; joined with `task.title` and `task.claude_session_id`. Seconds→ms (`fire_at`, `created_at`, `sent_at`) in the handler. |
| `POST /api/v2/scheduled` | `createScheduledBody` `{task_id, message, fire_at (ms)}` → `scheduledMessageSchema` | 404 no task; 409 with message `task is closed` / `epics cannot be scheduled` / `task is not assigned to you`. `fire_at` floored to seconds on store. |
| `DELETE /api/v2/scheduled/{id}` | → `deletedSchema` | 404 when not pending (already delivered/cancelled). |

### 2.6 Priority (group `priority`) — 2 routes

| Route | Request → Response | Notes |
|---|---|---|
| `GET /api/v2/priority` | → `prioritySchema` `{items, rules, recent}` | Never calls a model. **Has a write side effect**: `noteProcessed` diffs against `priority_seen`. `since`/`ranked_at` seconds→ms; `recent[].processed_at` already ms. |
| `POST /api/v2/priority/defer` | `priorityDeferBody` `{kind, ref_id, deferred, dismiss_hours? (0–720)}` → `prioritySchema` | Writes/deletes `priority_defer`, emits `priority.changed`, answers the whole new queue. Unknown refs accepted. **Latent TS bug:** the body has no `extension`, so a `kind:"extension"` row is stored as `extension:<id>` while its live ref is `extension:<ext>:<id>` — deferring it is a silent no-op. Decide whether Go fixes it (add `extension`) or matches it. |

### 2.7 Action items (group `action_items`) — 9 routes

| Route | Request → Response | Notes |
|---|---|---|
| `GET /api/v2/action-items` | → `actionItemsSchema` | Pending newest-first, then 30 most recently resolved; each with `links` from `action_item_link`. `created_at`/`resolved_at` seconds→ms. |
| `POST /api/v2/action-items?run=<runId>` | `actionItemsProposeBody` `{items:[{kind,title,detail?,pr_url?,repo?}]}` → `actionItemsSchema` | The `propose_action_items` MCP tool's door. 400 when `run` cannot be resolved. If the run's task is the live meeting copilot's: source `meet`, ref = meeting id, and a hub notification (`notifyProposed`); else source `session`, ref = task id. |
| `PATCH /api/v2/action-items/{id}` | `actionItemPatchBody` `{kind?, task_id?}` → `actionItemSchema` | 404 / 409 not pending / 400 neither field. `task_id` ⇒ `closeTaskItem` (stamps `accepted`). |
| `POST /api/v2/action-items/{id}/accept` | `actionItemAcceptBody` `{repo_id?: number\|null}` → `actionItemSchema` | 404 / 409 not pending / 400 lib throw (row stays pending). May spawn a session (see §6). |
| `POST /api/v2/action-items/{id}/done` | → `actionItemSchema` | 404 / 409 not pending. |
| `POST /api/v2/action-items/{id}/dismiss` | → `actionItemSchema` | 404 / 409. |
| `POST /api/v2/action-items/{id}/undone` | → `actionItemSchema` | 409 unless status is `done`. |
| `POST /api/v2/action-items/{id}/undismiss` | → `actionItemSchema` | 409 unless status is `dismissed`. |
| `POST /api/v2/action-items/{id}/link-suggestion` | → `linkSuggestionSchema` (group `slack`) `{task_id, task_key, title}` | One-shot `slack_link` agent over `briefFor(row)`; `internal` on model failure; ids not in the offered list are discarded. |

### 2.8 Morning Warm (group `config`) — 5 routes

| Route | Request → Response | Notes |
|---|---|---|
| `GET /api/v2/morning-warm/routines` | → `morningWarmSchema` `{items: warmRoutineSchema[], trigger_ids}` | Live remote fetch per stored id; a per-id failure becomes that row's `error`. Empty `trigger_ids` ⇒ no remote call. |
| `POST /api/v2/morning-warm/routines` | `createWarmRoutineBody` (discriminated on `action`: `bootstrap` \| `add {time HH:MM, weekdays_only=true}` \| `connect {trigger_id}`) → `morningWarmSchema` | Remote failures ⇒ `internal` carrying the upstream message. |
| `GET /api/v2/morning-warm/routines/{id}` | → `warmRoutineSchema` | 404 if not connected locally even if it exists remotely. |
| `PATCH /api/v2/morning-warm/routines/{id}` | `updateWarmRoutineBody` `{enabled?, time?, weekdays_only?, prompt?}` → `warmRoutineSchema` | |
| `DELETE /api/v2/morning-warm/routines/{id}` | → `deletedSchema` | Remote delete best-effort; local disconnect always. |

### 2.9 Nag + Forced Break — 3 routes

| Route | Request → Response | Notes |
|---|---|---|
| `GET /api/v2/nag` | → `nagStateSchema` (group `integrations`) `{playing, sound, background_only}` | Thin read of `getNagState()` (state machine lives in `lib/notifications.ts`). Exists because `nag.state` bus events are not replayed on connect. |
| `GET /api/v2/forced-break` | → `forcedBreakState` | Owned by the `forced-break` extension (`owns.api`): 404 while it is off (default off). Each call may spawn `ioreg`. |
| `POST /api/v2/forced-break` | `forcedBreakBody` `{event: typing\|end_break}` → `forcedBreakState` | 400 unknown event. |

**v2 route count: 57.**

### 2.10 Machine interface (not v2; port with this subsystem) — 9 routes

Called by the agent-state MCP server (agent-driver) from inside a session. Request: `POST /api/mcp/<name>?run=<runId>`,
JSON body `{cwd, ...tool args}`. Caller task = `getRun(run).task_id`, else `getTaskByCwd(cwd)`. Plain JSON, NOT the
v2 envelope: `404 {error:"task not found"}`, `400 {error:"<tool> needs …"}`, success `200 {ok:true, ...result}`.

| Route | Tool(s) | Calls |
|---|---|---|
| `/api/mcp/prd` | `finalize_prd(phases?, deliverables?)` | Adopt the agent-written PRD file (fresh read), roadmap merge (`applyRoadmap`), contract normalise; discovery→planning on first finalize only; per-phase contract snapshot; ledger `prd_finalized`. Rejects a roadmap whose mission doc / contract-bearing phase PRD file is missing. |
| `/api/mcp/design` | `finalize_design(assets?)` | Design doc commit + `safeAssetRels` + publish; ledger `design_finalized`. |
| `/api/mcp/review-round` | `finish_review_round(phases?)` | `finishReviewRound`. |
| `/api/mcp/plan` | `create_subtask` / `finalize_plan` (`action` field) | `createChildCard` / `finalizePlan` (+ `startReadyPhase`). |
| `/api/mcp/pr-review` | `report_pr_review(approved, summary, reason?, skip_verification?, confidence?)` | `finishPrReview`. |
| `/api/mcp/verify` | `report_verification(passed, summary, …)` | `finishVerification`. |
| `/api/mcp/action-result` | `report_action_result` | `finishActionResult` (action cards → `pending_done`). |
| `/api/mcp/blocked` | `report_blocked(type, label, …)` | `finishReportBlocked` (stops the calling run). |
| `/api/mcp/audit` | `finish_audit(delivered, report)` | `finishAudit`. |

Tools are only registered in a session whose env has `STACKBOARD_ORCHESTRATOR=1` (set by the PTY layer for a
project epic, or for any session started with `orchestratorTools: true`).

---

## 3. Data

### 3.1 Tables owned (DDL in `lib/db.ts`, authoritative; Go must open the same file without migrating)

| Table | Columns | Notes |
|---|---|---|
| `task.orchestrator` (column) | `TEXT` JSON, NULL on non-orchestrated tasks | `ProjectMeta` on an epic, `ChildMeta` on a card (shapes below). Added via `ALTER TABLE task ADD COLUMN orchestrator TEXT`. Every write also sets `task.updated_at = unixepoch()` and invalidates the task cache. |
| `task_dependency` | `task_id`, `depends_on_task_id` (both FK→task ON DELETE CASCADE), `created_at` seconds; PK(task_id, depends_on_task_id); index on `depends_on_task_id` | DAG edges. `INSERT OR IGNORE`, self-edges ignored. |
| `orchestrator_event` | `id` AUTOINCREMENT, `project_id` FK, `task_id` FK (= project when project-level), `at` seconds, `kind`, `summary` (≤4000 chars on write), `data` JSON\|NULL; index `(project_id, id)` | Append-only ledger. |
| `cron_job` | `id`, `key` UNIQUE (`builtin:*`, `ext:*`, `custom:<uuid>`), `kind` (`builtin`\|`command`), `name`, `schedule`, `command`, `enabled` 0/1, `created_at`, `last_status`, `last_started_at`, `last_ended_at`, `last_exit_code`, plus dead legacy `last_log`, `prev_*` | Never read/write the dead columns (select an explicit column list). |
| `cron_run` | `id`, `job_id` FK CASCADE, `status`, `started_at`, `ended_at`, `exit_code`, `log` NOT NULL DEFAULT '' | Pruned to `settings.cron.keep_runs` at each run start. |
| `scheduled_message` | `id`, `task_id` FK CASCADE, `message`, `fire_at` seconds, `status` (`pending\|sent\|failed\|cancelled`), `created_at`, `sent_at`, `error` | |
| `flow_trigger_state` | `key` PK, `value` TEXT | Keys: `slack:<channelId>` (newest Slack ts offered), `schedule:<flowId>` (last fire, seconds), `flow_task:<flowId>:<stepId>` (task id `start_task` last started). |
| `action_item` | `id`, `kind`, `title`, `detail` DEFAULT '', `source`, `source_ref`, `source_link`, `pr_url`, `repo_id` FK SET NULL, `status` DEFAULT 'pending', `task_id` FK SET NULL, `created_at`, `resolved_at`, `pr_title`, `pr_author` (late `ALTER`s); index `(source, source_ref)` | `kind ∈ task\|review_pr\|reply\|other`; `source ∈ meet\|slack\|session\|gmail\|extension\|notification`. |
| `action_item_link` | `item_id` FK CASCADE, `source`, `source_ref`; PK(item_id, source, source_ref); index `(source, source_ref)` | Sources folded into an existing item. |
| `priority_rank` | `ref` PK (`<kind>:<id>` or `extension:<ext>:<id>`), `rank`, `reason`, `ranked_at` seconds | Rewritten whole each groom pass. |
| `priority_defer` | `ref` PK, `at` seconds, `until` seconds\|NULL | `until` set = dismissed window; NULL = "later" (for an hour from `at`). |
| `priority_seen` | `ref` PK, `row` JSON, `gone_at` **ms**\|NULL | "Recently processed"; only newest 3 gone rows kept. |

`ProjectMeta` JSON (key spelling is the contract — the TS host reads the same rows during the strangler):

```
{kind:"project", status:"discovery|planning|building|review|done", goal, prdPath, prd:"" (ALWAYS stored empty),
 spec, designPath, contract:[{id,statement,acceptance,demo}], repoIds:[int],
 phases?:[{id,title,outcome,status:"queued|active|done",dependsOn?:[id],contract?:[…],prdPath?,startedAt?,doneAt?}],
 missionPath?, review?:{round,maxRounds,status:"running|done",baselineHash,endReason?:"solid|max_rounds"},
 audit?:{round,maxRounds,status:"running|idle|exhausted",phase?}, stopped?:bool, keeperTaskId?:int}
```

`ChildMeta` JSON (note `feature_id` is snake_case, everything else camelCase):

```
{kind:"child", feature_id, verification, cardType?:"asset|action|human" (absent = code), delivers?:[Did],
 tasteGate?:true, phase?, blockers?:[{type,label,prUrl?,probe?,question?,answer?,createdAt,clearedAt?,lastChecked?}],
 verifyAttempts?, reviewAttempts?, prApproved?, prApprovedAt? (seconds), skipVerify?, respawns?, escalated?, parkReason?}
```

TS writes with `JSON.stringify`, which drops `undefined` keys; "clear a counter" is written as `undefined` (key
removed). Readers treat missing == 0/false/"". Go: parse leniently (unknown keys kept round-trip — use a struct
plus a retained `map[string]json.RawMessage` or read-modify-write on raw maps), write with `omitempty`.

### 3.2 Tables written/read across subsystems

- **Writes:** `task` (create epic/cards/keeper/flow cards, `moveTask`, `judge_enabled=0, manager_enabled=0`,
  `integration_branch`), `workspace` (insert on attach; `base_branch` rewrite on branch switch), `repo` (`addRepo`),
  `task_pr` (`recordTaskPr` when adopting an untracked PR), `notification` (via `createNotification`),
  `slack_activity.proposed_ts` / `gmail_thread.proposed_ts` (the producers' watermarks — owned by those subsystems).
- **Reads:** `agent_run` (role, `pending_question`, `bg_task_at`, `bg_wait_since`, `started_at`, `cleared_at`,
  newest running row per task), `pr_snapshot` (state, merged_at, review/merge state, check counts, reviews/comments
  JSON), `task_pr` / `task_tracking_pr`, `pr_ask_review`, `background_task`, `notification`, `repo`.

### 3.3 Settings (`~/.stackboard/settings.json`, read via `getSettings`, written via `updateSettings`)

| Path | R/W | By |
|---|---|---|
| `flows` | R/W | flow routes; engine resolves `builtinFlows ⊕ settings.flows` |
| `agents` (+ `launcher_roles`, `mcp.servers`) | R | every session/one-shot launch: system prompt, `kickoff_template`, launcher, `enabled`, MCP set |
| `cron.keep_runs` (20) | R | cron |
| `worktree_gc.keep_days`, `prompt_log.keep_days`, `token_saving.auto_compact.enabled`, `token_saving.bg_task_check.enabled` | R | cron builtins / first-insert seed |
| `priority.{scores, auto_resolve, review_stale_hours, blocked_recheck_hours, dismiss_hours, quick_posts, reviewer_weights, urgent_words}` | R | priority, action_items (`auto_resolve`) |
| `jira.email` | R | "mine" filter (priority, `canScheduleFor`) |
| `slack.self_review_words` | R | priority `needs_lgtm` |
| `stuck_bg_task.minutes` (30) | R | stuck-bg action items |
| `asset_gen.{image_command, split_command}` | R | designer kickoff (absolute paths injected) |
| `morning_warm.trigger_ids` | R/W | morning warm |
| `extensions.config["forced-break"].{work_minutes, break_minutes}` | R | forced break (defaults 30 / 5) |
| `notifications.{nag_sound, nag_background_only, nag_max_seconds}` | R | nag (via notifications) |

### 3.4 Files on disk

- `~/.stackboard/forced-break.json` (beside the DB): the Forced Break clock `{work_start, break_start, seen_at, active_at}` (ms).
- Project docs live **in the project's repos**, not under `~/.stackboard`: `docs/prds/<slug(KEY)>-<slug(title)>.md`
  (PRD), `.design.md`, `.spec.md`, `.mission.md` beside it; phase PRDs `<base>.<phaseId>.md`; mission-wide design
  `<base>.design.md`. Written in the epic's provisioned worktree under `~/.stackboard/worktrees/<KEY>/<repo>` (or the
  remote equivalent over SSH).
- Temp git index: `mkdtemp(tmpdir()/sb-publish-*)/index` during publish-to-base (removed after).

---

## 4. Background work

### 4.1 Boot ordering (TS: `instrumentation.ts` → `POST /api/internal/restore`)

`installBuiltInTransitions → installAutoStart → installFlowEngine → installOrchestratorDispatch →
installOrchestratorMonitor → installMessageQueue → … → startPollerOnce` (cron loop), then
`ptyManager.reattachAll().then(→ re-arm stranded queues → syncKeeperTask for every project)`. Listeners must be
installed **before** the first poller diff; keepers synced **after** re-attach (else a duplicate keeper per survivor).
Every installer is idempotent (globalThis guard in TS; `sync.Once` in Go).

### 4.2 Cron engine

- Loop: self-rescheduling timer started 5 s after boot. `sweepCron()` kicks every enabled, due, not-running job
  fire-and-forget and returns the next delay: **1 s** if any enabled job is sub-minute (6-field with >1 second
  value), else **15 s**. A throw falls back to 15 s.
- Due = `cronDue(schedule, last_started_at, now)`: scan integer seconds in `(max(last+1, now-90), now]` for a match.
  Max catch-up 90 s (no replay after downtime). Local time zone.
- `runJob`: skip if key in the in-memory `running` set; tx {insert `cron_run` running; set job `last_status='running'`,
  `last_started_at`, clear `last_ended_at/last_exit_code`; prune runs to `keep_runs`}; run; tx {persist log; set run
  status/ended_at/exit_code; set job summary}. Log buffer persisted at most every 500 ms, final write forced, tail-capped
  at 64 KiB, `"(no output)\n"` if empty. Builtin throw ⇒ `failed`, exit_code NULL; builtin ok ⇒ exit 0.
- Command jobs: `/bin/sh -c <command>`, cwd = server cwd, inherited env, stdin closed, stdout+stderr into the log,
  **5 min** timeout ⇒ SIGKILL; spawn error ⇒ 127; killed by signal ⇒ 137; non-zero ⇒ `failed`.
- `ensureBuiltins` (memoised on the key set + "extensions loaded" flag): `INSERT … ON CONFLICT(key) DO UPDATE SET
  name` (schedule/enabled seeded on FIRST insert only), then delete `kind='builtin'` rows whose key is no longer
  registered — sparing `ext:%` rows until extensions have loaded.
- `runBuiltinsNow(keys)` (Slack/PRs/Gmail "Refresh" routes): run to completion through the same engine.

Builtin registry (key · initial schedule · what it calls · owner subsystem):

| Key | Schedule | Calls | Owner |
|---|---|---|---|
| `builtin:pr-fetch` | `* * * * *` | `tickPrs` (self-gates on Away) | github-outbound |
| `builtin:ci-fetch` | `* * * * *` | `tickRuns` | github-outbound |
| `builtin:session-sweep` | `*/30 * * * * *` | `sweepSessions`, `sweepStuckBackgroundTaskItems`, `sweepGoneReviewFiles` | agent-driver / this / google-monitoring-extensions |
| `builtin:auto-compact` | `*/30 * * * * *` (enabled from `token_saving.auto_compact.enabled`) | `sweepAutoCompact` | agent-driver |
| `builtin:bg-task-check` | `*/30 * * * * *` (enabled from `token_saving.bg_task_check.enabled`) | `sweepBgTaskCheck` | agent-driver |
| `builtin:concurrency-sample` | `* * * * *` | `recordSample` | pty-terminals |
| `builtin:worktree-gc` | `17 * * * *` | `gcDoneWorktrees`, `gcOrphanWorktrees` (`keep_days<0` = off) | tasks-workspaces |
| `builtin:prompt-log-gc` | `23 4 * * *` | `pruneUserPrompts` + `PRAGMA optimize` | tasks-workspaces / core-data |
| `builtin:scheduled-sweep` | `* * * * *` | `sweepScheduled` | **this** |
| `builtin:slack-queue-sweep`, `pr-comment-queue-sweep`, `gmail-queue-sweep`, `jira-update-queue-sweep` | `* * * * *` | the four review-buffer sweeps | github-outbound / slack-jira-people / google-monitoring-extensions |
| `builtin:alerts-watch` | `* * * * *` | `watchAlerts` | google-monitoring-extensions |
| `builtin:jira-sync` | `*/5 * * * *` | `runJiraSyncCron` | slack-jira-people |
| `builtin:groom` | `*/5 * * * *` | `groom` | **this** |
| `builtin:people-summary` | `0 */3 * * *` | `summarizePeople` (lazy import) | slack-jira-people |
| `builtin:cost-scan` | `*/5 * * * *` | `scanTranscripts`, `syncRunCosts` | google-monitoring-extensions |
| `builtin:usage-refresh` | `*/10 * * * *` | `refreshUsageSnapshot` | google-monitoring-extensions |
| `builtin:slack-activity` | `* * * * *` | `fetchActivity` (also drives `slack.message` flows + Slack action-item producer) | slack-jira-people |
| `builtin:gmail-fetch` | `* * * * *` | `fetchGmail` (drives Gmail producer + sweep) | google-monitoring-extensions |
| `builtin:flow-schedules` | `* * * * *` | `sweepScheduledFlows` | **this** |
| `builtin:keychain-health` | `*/5 * * * *` (enabled on darwin only) | `security` probe; edge-triggered `KEYCHAIN_ALERT` / `clearOnce` | agent-driver |
| `builtin:mcp-health` | `*/5 * * * *` | `refreshStatusChecks(["stackboard-mcp"])` (lazy import); `session_crashed` notification with `once`, `clearOnce` on recovery | google-monitoring-extensions |
| `ext:*` | per extension | `host.job()` registrations | google-monitoring-extensions |

A builtin is listed only while `jobEnabled(key)` (a disabled extension's `owns.jobs` drops it).

### 4.3 Orchestrator loops and listeners

- **Dispatch listeners** (`installOrchestratorDispatch`): `pr.merged` and `task.column_changed`, each handler pushed
  onto a **serial queue** (each job on its own macrotask). On terminal column or merge → `onCleared` (un-park a
  blocked-merge card straight to `pending_done`, else `dispatchProject`); `in_review` → reset-if-unpark + `launchReviewer`;
  `pending_done` → reset-if-unpark + `launchVerifier`; `in_progress` from a parked column → reset + re-dispatch.
- **Monitor** (`installOrchestratorMonitor`): every **5 min** (unref'd): for EVERY project `syncKeeperTask`; for
  cascade-active ones `sweepCardBlockers` (async, fire-and-forget) and `resumeProjectWithRecheck`; non-nudge actions →
  ledger `recovered` (never a notification); stranded projects re-notified at most every **6 h** (in-memory map).
- **Resume recheck**: one `setTimeout(workingHeartbeatMs() + 60 s)` per project (deduped), hard `resumeProject`,
  results → ledger `recovered`.
- **Nudge cleanup**: 95 s after a nudge, remove it from the queue if undelivered.
- **Hook-driven entry points** (called from the agent-hooks route, agent-driver): `Stop` → `noteTurnSucceeded`,
  `advanceIdleWorker`; `StopFailure` → `recoverFromStopFailure`; PostToolUse `gh pr create` → `recordTaskPr` →
  `launchReviewer` + `retargetChildPr`; Stop on in_progress (non-goal, judge on) → `runSessionStopFlow`.

### 4.4 Flow engine

- Bus listeners (one per event, reading the live registry each fire): `ci.failed_on_pr`, `pr.review_received`
  (then `markPrLastReviewHandled` iff the `pr_review` builtin's result is ok), `pr.merge_blocked`, `pr.merged`,
  `notification.created`.
- Off-bus triggers: `session.stopped` (Stop hook), `slack.message` (`sweepSlackFlowTriggers` in slack-activity, per-channel
  cursor), `schedule.fired` (`builtin:flow-schedules`, per-flow cursor), and the five job triggers via
  `runBuiltinFlow`: `slack_actions` (Slack producer), `gmail_actions` (Gmail producer), `groom`, `people_summary`,
  `meeting_copilot`.

### 4.5 Bus events

- **Emits:** `priority.changed {ranked}` (groom, defer, `noteTurnEdge`), `scheduled.changed {}`,
  `action_item.changed {pending}` (via `emitActionItemsChanged` in notifications), `task.changed {taskId}` (dissolve),
  `nag.state` (notifications). Indirectly every `moveTask` emits `task.column_changed`; `createNotification` emits
  `notification.created`. Ledger appends emit **nothing** (clients refetch on `card`/`task` frames).
- **Subscribes:** `pr.merged`, `task.column_changed`, `ci.failed_on_pr`, `pr.review_received`, `pr.merge_blocked`,
  `notification.created`.
- `GET /api/v2/events` resources fed by this subsystem: `priority`, `action_item`, `scheduled`, `nag`, and `card`
  (a task event on an orchestrator child is resolved to resource `card` with `project_id` — realtime needs
  `parseOrchestrator` for that).

---

## 5. External processes and remote APIs

All `gh` calls set `GH_TOKEN` to the repo-owner-matched account's token when one resolves (`ghTokenForOwner*`), else
inherit env. All exec calls are argv arrays (no shell) except where noted.

| Process | argv shape | Where | Timeout |
|---|---|---|---|
| `gh` | `pr edit <url> --base <branch>` (cwd repo) | retarget open card PRs on branch switch | 20 s |
| `gh` | `pr list --head <branch> --state open --json url` (cwd repo) | adopt an untracked PR (local repos only) | 15 s |
| `gh` | `pr list --head <feature> --base <default> --state open --json url --jq .[0].url`, then `pr create --base <default> --head <feature> --title "<KEY>: <title>" --body <text>` | integration PR after a passing audit | 20 s / 30 s |
| `gh` | `pr view <url> --json state,mergedAt` | `external_pr` blocker sweep | 15 s |
| `gh` | `api repos/<owner>/<repo>/branches/<base>/protection --silent` | protected-branch probe before publish-to-base (200 ⇒ protected; any error ⇒ not) | none |
| `gh` | `pr view <url> --json author,title` | action items: own-PR filter + title/author | 15 s |
| `gh` | `pr view <url> --json state,reviews` | `sweepReviewedPrItems` | 15 s |
| `git` | `init -b main <path>`; `-C <path> commit --allow-empty -m "Initial commit"` | attach a new repo | — |
| `git` | `-C <dir> add -- <rel>`; `-C <dir> commit -m <msg> -- <rel>` (errors swallowed) | commit PRD/design/spec/mission | — |
| `git` | publish-to-base plumbing in `<dir>`: `fetch origin <base>` (errors ignored); `rev-parse refs/remotes/origin/<base>`; with `GIT_INDEX_FILE=<tmp>`: `read-tree <tip>`, `hash-object -w -- <rel>`, `update-index --add --cacheinfo 100644,<blob>,<rel>`, `write-tree`; `rev-parse <tip>^{tree}` (skip if equal); `commit-tree <tree> -p <tip> -m <msg>`; `push origin <commit>:refs/heads/<base>` | land docs on the default branch without touching a checkout | — |
| `git` | `-C <repo> ls-remote --heads origin <branch>`; `-C <repo> push origin origin/<base>:refs/heads/<branch>` (after `fetchOrigin`) | `ensureEpicBranch` | — |
| `ssh` (via `runRemote`, pty-terminals/tasks) | remote shell strings: `cat <abs>`; `mkdir -p <dir> && printf %s <b64> \| base64 -d > <abs>`; `git -C <dir> add/commit …`; the publish plumbing as ONE multi-line script with exit codes 3/9 | SSH-remote project repos | 10 s cached PRD read, else 30 s default |
| `bash` | `-lc <probe>` (cwd = card worktree; local repos only) | `external_condition` blockers (exit 0 = cleared) | 30 s |
| `/bin/sh` | `-c <command>` | cron command jobs | 5 min |
| `security` | `keychainLoginArgs()` (find the Claude Code login item, secret discarded) | `builtin:keychain-health`, darwin | 10 s |
| `ioreg` | `-c IOHIDSystem -r -d 1 -k HIDIdleTime` | Forced Break HID idle (darwin; off with `STACKBOARD_FORCED_BREAK_HID=0`) | 2 s |
| `claude` (interactive) | never spawned here directly: always `ptyManager.start(taskId, {autoTitle, resumeTitle?, appendSystemPrompt, orchestratorTools?, extraMcpIds, launcherName?, role})` then `deliverKickoffNow` | every stage/worker/keeper/flow session | — |

Session spawn table (role · task · title · notes):

| Role | Task | `autoTitle` | Fresh/resume | `orchestratorTools` |
|---|---|---|---|---|
| `discovery` | epic | `<title>` | resume only mid-interview when `claude_session_id == base title`; refine = fresh | epic ⇒ implicit |
| `reviewer` | epic | `<title>-review-r<N>` | always fresh | epic |
| `designer` | epic | `<title>-design` | fresh | epic |
| `planner` | epic | `<title>-plan` | always fresh | epic |
| `auditor` | epic | `<title>-audit` | fresh | epic |
| `worker` | card | `<title>` | bounce = fresh; crash respawn = `resumeTitle = claude_session_id` | true |
| `pr_reviewer` | card | `<title>-review` | fresh | true |
| `verifier` | card | `<title>-verify` | fresh | true |
| `keeper` | keeper task (repo root, no worktree) | `<title>` | resume same conversation | no |
| `researcher` | flow `start_task` card | `<title>` | fresh | true |

`<title>` = `sessionTitleFor(task)`. Env `STACKBOARD_ORCHESTRATOR=1` is set by the PTY layer.

LLM calls (agent-driver's one-shot runner, never a CLI from here): `runOneshotAgent` via flows (`groomer`,
`slack_actions`, `gmail_actions`, `pr_feedback_triage`, Judge), `runOneShot` for `slack_link` (`suggestTaskLink`).

Remote API — **Morning Warm** (undocumented Claude Code trigger API, pinned beta):

- Base `https://api.anthropic.com`; headers `authorization: Bearer <local Claude Code OAuth token from the OS keychain>`,
  `anthropic-version: 2023-06-01`, `anthropic-beta: oauth-2025-04-20,ccr-triggers-2026-01-30`
  (environments: `oauth-2025-04-20,ccr-byoc-2025-07-29`), `x-organization-uuid: <org uuid from local login>`,
  `content-type: application/json`; 20 s timeout.
- `GET /v1/code/triggers/{id}` (bare trigger), `POST /v1/code/triggers` (create; response wraps `{trigger}`),
  `POST /v1/code/triggers/{id}` (update), `DELETE /v1/code/triggers/{id}`, `GET /v1/environment_providers` (bootstrap).
- 401 ⇒ "login expired" message; non-2xx ⇒ `trigger API <status>: <first 200 chars>`. Bootstrap defaults: times
  07:00 and 12:05 local, a small model, prompt `Reply with just: ok`. Local `HH:MM` → UTC 5-field cron using TODAY's
  offset (`weekdays_only` ⇒ dow `1-5`).

---

## 6. Invariants and traps the Go port MUST preserve

Source tags: **[N§Orch]** = `docs/claude-notes.md` § Orchestrator; **[O]** = `docs/orchestrator.md`;
**[A]** = `docs/api_v2/orchestrator.md`; **[P]** = `docs/api_v2/priority.md` / notes § priority.ts;
**[AI]** = `docs/api_v2/action_items.md` / notes § action_items.ts; **[F]** = `docs/api_v2/config.md` § Flows /
notes § cron.ts/flows.ts; code file names where the rule lives only in code.

### Cascade gating and the feature branch

- `isCascadeActive = status ∈ {building, review} && !stopped` gates EVERY cascade entry point (dispatch, sweep, reviewer/verifier launch, Auto Start stand-down, blocker sweep). One flag halts the fleet. [O]
- "Zero-human by construction" during Building: parking a card in `awaiting_user_action` with a stored `parkReason` is the only escalation; dragging back resets counters. [N§Orch]
- A project delivers as ONE merge: cards are cut from the feature branch (`epic/<slug(KEY)>` default; `createChildCard` passes it as each workspace's `baseBranch`), PR into it, and are verified against it; **no prompt may say "the default branch"** — kickoffs render `{base_branch}` from `kickoffBaseBranch` (feature branch → repo `default_base` → `"main"`). [N§Orch]
- `finalizePlan` must `ensureProjectFeatureBranch` BEFORE the first `git worktree add`. A passing audit opens the single feature→default PR and **never merges it**. [N§Orch]
- Switching `integration_branch` is stop sessions → repoint `workspace.base_branch` (resetting each card's `respawns`) → `gh pr edit --base` → resume, **resume LAST** (resuming first relaunches against the old base). [A]
- `renderKickoff`: `{var}` substitution leaves an unknown `{var}` VERBATIM; `{#flag}…{/flag}` / `{^flag}…{/flag}` blocks resolved in up to 10 passes so nested blocks work; collapse 3+ newlines; trim. Templates are user-editable (`agents[].kickoff_template` overrides the code default). [orchestrator.ts]

### Dispatch, gates and caps

- Ready = not terminal (`done`/`obsolete`), not live (PTY live OR `pendingLaunch`), not waiting (`in_review`, `pending_done`, or a parked column), no uncleared blocker, all deps terminal. Cap `MAX_PARALLEL_WORKERS = 3` is PROJECT-wide and dealt **round-robin, least-busy phase first** (a plain scan starved sibling phases). [orchestrator_dispatch.ts `selectReadyCards`]
- Dispatch triggers run on a **serial queue**, one job per tick, so a merge burst cannot recurse into one synchronous provisioning storm and starve HTTP. `pendingLaunch` counts a queued-but-unspawned worker as live (prevents duplicate workers). [orchestrator_dispatch.ts]
- `human` cards never get a worker: ready ⇒ `awaiting_user_action` + ledger `your_turn` + notification. [O]
- Parked columns (`awaiting_user_action`, `awaiting_feedback`) are left entirely alone by dispatch and sweep but still block dependents and the audit. [orchestrator_dispatch.ts]
- Caps: `PR_REVIEW_MAX_ATTEMPTS = 3`, `VERIFY_MAX_ATTEMPTS = 3`, `AUDIT_MAX_ROUNDS = 3`, `RESPAWN_MAX_ATTEMPTS = 2`, `PRD_REVIEW_MAX_ROUNDS = 3`, `STOP_FAILURE_MAX_NUDGES = 5`. Raised 2→3 deliberately. [orchestrator.ts]
- `report_pr_review(reason="conflict")` does NOT consume a review attempt; `reason="blocked"` sets `prApproved` and parks; the later `pr.merged` un-parks straight to `pending_done`. [O], [orchestrator_dispatch.ts]
- **Done stays behind the poller's merge confirmation**: approval sets `prApproved` + `prApprovedAt`; the sweep's "approved but stuck in review" repair waits `APPROVED_POLLER_GRACE_SEC = 180`; `skipVerify` is honoured only once the card reaches `pending_done`. Otherwise a failed merge cascades dependents. [O]
- Verification is **serialized per project**; "busy" is read from the runs table (newest running `agent_run` row with role `verifier`), NOT the PTY map — `stop()` is async and the map lags. [O], [orchestrator_dispatch.ts]
- Bounce (gate report) = FRESH worker + respawn budget reset + `prApproved/skipVerify` cleared; crash-recovery respawn = RESUME the worker's own conversation and spend the respawn budget (park when exceeded). Verify bounce adds the Verifier's MCP set to the worker. [O design note]
- `launchStageAgent` duplicate guard: newest running row already in this role and (younger than `STAGE_BOOT_GRACE_MS = 60 s` or not stalled) ⇒ skip. Always `clearQueuedMessages` before enqueuing the kickoff (a stranded kickoff once steered a fresh verifier into PR review). Stop the old session with `keepWorktreeProcesses` (else the cwd sweep kills the newborn agent). [orchestrator_dispatch.ts]
- Provisioning failure must PARK with git's own `fatal:/error:` line (`gitFailureReason`; "no space left on device" ⇒ the disk-full sentence), never return silently. [orchestrator_dispatch.ts]
- `launchReviewer` defers when no PR is recorded yet (the `in_review` move fires on the create INTENT); `adoptUntrackedPr` asks GitHub (`gh pr list --head`) before concluding "no PR". [orchestrator_dispatch.ts]
- `advanceIdleWorker`: only the card's own live `worker` run, card `in_progress`, not an `action` card, empty message queue, an open tracked PR ⇒ move to `in_review`. Without it a bounced worker wedges forever. [orchestrator_dispatch.ts]
- Un-park reset happens only on a move OUT of a parked column (gated on `from`) on an `escalated` card, to `in_progress`, `in_review` or `pending_done`; an agent-initiated park (no `escalated`) dragged to `in_progress` routes by `prApproved`. Cascade-internal moves must never loosen caps. [test/orchestrator/unpark-budget]
- Audit "exhausted" notifies ONCE; only the explicit Resume ROUTE grants another round (`round = max-1`), never `resumeProject` (the monitor calls it). A wedged auditor's round is REFUNDED. [A], [orchestrator_resume.ts]
- `finishAudit`: delivered && all scope cards terminal ⇒ phased: `completeActivePhase` (status → `discovery` when nothing else active; → `building` + dispatch when siblings active); unphased/last phase: status `done`, epic → `done` column, integration PR, notification. Otherwise status `building`, audit idle, dispatch the gap cards. [orchestrator_dispatch.ts]

### Stall detection and recovery

- `stalledRun` is FALSE when: the run is in the working set (90 s hook/PTY heartbeat); the process has been up < `RESTART_HEARTBEAT_GRACE_MS = 2 min` (heartbeat is in-memory; a restart zeroes it — this caused a mass-park epidemic); the run is < 60 s old; `bg_task_at` is set (a background job is running — an auditor's deploy was killed once); a question is pending. In Go, "process uptime" = time since the `serve` process started. [test/orchestrator/stall-after-restart]
- Two-pass Resume: pass 1 nudges stalled-but-live sessions in place (exact `NUDGE_PROMPT` text, delivered via `deliverKickoffNow` so the column does not move); the recheck at heartbeat+60 s hard-relaunches. [O]
- Self-repair is SILENT: monitor/recheck repairs land on the ledger as `recovered`, never as notifications; "nudged" actions are not even recorded. `parkCard`, decision blockers, phase/project completion still notify. [N§Orch]
- The monitor only drives build phases; discovery/planning/design stay manual (an automatic planner relaunch is a destructive REPLAN). `resumeProject`: stopped ⇒ nothing; phase gate ⇒ nothing; discovery relaunch only dead/stalled with workspaces; review round relaunch waits `onceExited`; a live Designer is never killed; planner relaunch only when cards already exist. [orchestrator_resume.ts]
- StopFailure recovery only for orchestrator sessions; `authentication_failed`, `oauth_org_not_allowed`, `billing_error` escalate immediately; counts are in-memory per run and reset on a clean Stop. [O]
- Keeper sync runs OUTSIDE the `isCascadeActive` gate (it must cover pre-build and post-build); keeper runs in the repo ROOT, `/goal` kickoff, resumes its own conversation, judge/manager off, stands down (stop + move to `done`) when project is `done` or `stopped`. [N§Orch]
- Stranded projects (nothing live, every non-terminal card waiting on the human) are re-notified at most every 6 h. [orchestrator_resume.ts]

### Documents (file-canonical)

- PRD/design/mission/spec are FILES in the repo; the blob stores only paths and always `prd: ""`. Writes are confined to the PROVISIONED epic worktree — before provisioning `resolveTaskRepo` points at the user's real checkout, and writing there commits into their repo. [O], [orchestrator.ts]
- Remote (SSH) PRD reads are cached 15 s with a 10 s timeout (a hung ssh froze every route); correctness readers (`finalize_prd`, review-round diff) pass `fresh`. Local reads uncached. [orchestrator.ts]
- Publish-to-base is best-effort and skipped when the base branch is protected (a direct admin push raises a branch-protection override alert). [orchestrator.ts]
- `safeAssetRels` rejects absolute, `..` and non-existent paths from agent-supplied `assets`. [N§Orch]
- Phases: at most ONE card-less active phase (draft→plan shares the epic's single session); `otherPhaseBuilding` prevents setting `status: planning` under a building sibling; `startReadyPhase` (after `finalize_plan`) must treat a merely-stopping planner as free (`isStopping`); a (re)plan deletes only the ACTIVE phase's cards; phase feature ids are prefixed (`M2-F0`). [O], [test/orchestrator/parallel-phases]
- PRD review: sha1 of the TRIMMED corpus (phased = master + every phase PRD joined with `"\n\u0000\n"`); changed and rounds remain ⇒ next fresh round after the old PTY exits; else done (`solid`/`max_rounds`), `setAutoResumeSuppressed`, notification. [review.ts]

### Ledger, listing, wire

- `recordOrchestratorEvent` never throws (observability must not break the cascade). Cursor paging on monotonic ids. [A]
- Cleared blockers stay on the wire: `{index}` is the array position writes address. [A]
- `listProjects`: live first, archived last (a bulk touch of done epics once buried the running project). `hasPrd` never reads files. [test/orchestrator/project-order]
- `createChildCard` files a Jira child only when the epic key is not a local `SB-` key; deps resolve only to EXISTING siblings and unresolved ids are returned (the planner creates in dependency order). [orchestrator.ts]
- Wire timestamps are ms; `lib/` and the DB are seconds. The TS orchestrator and priority schemas convert with a non-idempotent zod transform (a known bug on client re-parse) — Go just emits ms. [F M1-F13]

### Flows

- **Every agent run the fleet starts on its own is a flow; a run started by a CLICK is not and must not become one** (`jira_update`, `pr_review` button, Slack helpers, accepted `reply`). [F]
- Job-fired flows go through `runBuiltinFlow`, which resolves by `builtin` tag and returns null when the flow is missing or DISABLED (`runResolvedFlow` bypasses filtering by contract). Callers treat null as a failed call: fail safe, retry next pass. Their trigger is fixed whatever the event dropdown says. [F]
- Gates read the PREVIOUS step's output: `{key}` truthy, `{key, equals}`, `{key, not_equals}` (passes on a missing key — fail-OPEN). Failed gate stops the chain unless `optional`. A failed step stops unless `optional`. A DISABLED agent step halts the flow even past `optional`, unless `skip_if_disabled` (a filter step). A gate stopping the chain is a decision (`ok=true`), not a failure. [F], [flow_engine.ts]
- Mapping sources: `event.<field>`, `<stepId>.<key>`, `literal:<text>`, `template:<text>` (rendered over event fields + all step outputs, later outputs win). Step id defaults to `step<i>`. Agent with no declared outputs ⇒ raw answer as `text`. [flow_engine.ts]
- Emit-event steps re-run matching flows, depth-capped at 4; `session.stopped` is never emitted by a step. [flow_engine.ts]
- `pr_review` dedup mark advances only when the `pr_review` BUILTIN completed ok (incl. a triage gate stop), never because a user flow on the same event succeeded. [flow_engine.ts]
- Polled triggers: a first sighting stamps the cursor and fires NOTHING; the schedule cursor is stamped BEFORE running (a throwing flow waits out its cadence). Slack cursor per CHANNEL, schedule cursor per FLOW. [F]
- `flowMatchesSlackMessage`: channel must equal when set; regex is case-insensitive over the flattened message; an unparseable regex matches NOTHING. [flow_match.mjs]
- `start_task`: one live session per STEP (`flow_task:<flow>:<step>` guard); `jira_key` config reuses that key's card; enqueue brief FIRST then `/goal`; `clearQueuedMessages` on a reused card; spawn failure leaves the card (no rollback); role always `researcher`. [actions.ts]
- PATCH of a builtin flow stores the merged flow whole (freezes it from code updates); DELETE removes the override; DELETE of an un-overridden builtin is 409; `steps` required non-empty on create. [F]
- `manager_notifications` builtin additionally applies `managerHandlesNotification` and excludes `session_stopped`. [flow_engine.ts]

### Cron and scheduled messages

- No overlap per job (in-memory running set covers scheduled tick, Run-now and `runBuiltinsNow`). Run-now ⇒ 409 when running. [F]
- Seed schedule/enabled on first insert only; user edits never clobbered; orphan builtin rows pruned but `ext:` rows spared until extensions load (else run history wiped every boot). [cron.ts]
- Sub-minute detection sizes the tick even while that job is running. Invalid schedules are rejected on write (400) and skipped in the loop. [cron.ts]
- Cron matching is LOCAL time; dom/dow: both restricted ⇒ OR, one `*` ⇒ the other governs; dow 7 = 0. [cron_expr.ts]
- Scheduled delivery flips rows to `sent` BEFORE `wake()` (wake can take ~4 s; next tick would double-fire); multiple due messages per task are joined with `"\n\n"` into one prompt; `wake({rule:"scheduled", autoRestartPty:true, injectOnly:false, notify:true})`; failure ⇒ `failed` + error. Not Away-gated. [scheduled.ts]
- `canScheduleFor`: not done/obsolete, not an Epic, assignee email == `jira.email` (case-insensitive) unless no email configured. 409, not 403. [F]

### Priority queue

- The static score is the FLOOR, never decoration: unranked rows sort by score desc, then `since` asc; `rank: null` until a pass lands. [P]
- Groom calls the model only when the PLATE changed (`[ref, reason, score, unread]` per row — never ages; in-memory `lastPlate`). Disabled groomer ⇒ clear ranks. <2 candidates ⇒ clear. No/unparseable answer ⇒ KEEP the last ranking. `parseOrder` accepts only known refs, deduped. Candidate lines carry `ask:` (detail, ≤400 chars) which never ships on the wire. [P], [priority.ts]
- Defer: deferred rows sort under everything, in send-down order (`ORDER BY at, rowid`) so repeated "later" walks the queue; dismiss = hidden until `until`; a "later" lapses an hour after `at`, and a lapsed later or past dismissal is simply not read (the row is back on its signal, not deferred); nothing sweeps expired rows; one row per ref. [P]
- `reason` never contains a number or duration. `signal` is the rule id a client binds to; unknown signals must not break clients. [P]
- Only the user's own tickets: `jira.email` match, `SB-` keys count as mine, unassigned excluded, no identity configured ⇒ no filter. Cards of `stopped` or `done` projects excluded (a filter, not a column move). [P]
- Notification fold is a GUARANTEE: unread on a card folds into (and forces) that card's row (`unread` signal, never the lane's sentence); one announcing an action item folds into that item (+5); one with neither is its own `notification` row. [P]
- An approval is not permission to merge (`pr_approved` needs `mergeStateStatus ∉ {DIRTY, BEHIND, BLOCKED, UNSTABLE}`); `merge_checks` (78) = approved, nothing failed, every pending check a Terrateam/Atlantis apply (`checks_pending_apply`); no catch-all `merge_blocked` row (removed 2026-12-17); `REVIEW_REQUIRED` = undecided; unknown gh login ⇒ neither LGTM rule fires; UNKNOWN/null merge state is not blocked. [P]
- The lane is never the signal: `prs_merged` reads PRs (none open, ≥1 merged). `actionablePr` picks the PR the row is about. [P]
- `review_pr` items score 30 unless the ask matches `priority.urgent_words` ⇒ 100 with its own sentence. `peer_review` 15 (under backlog would be unreachable) — and a card it wins is dropped from the queue (waiting on a teammate, not you) until `review_stale` fires. [P]
- `noteProcessed` keeps the newest 3 gone rows; `gone_at` is **ms** (unlike every other column); a returning row leaves `recent`. [priority.ts]

### Action items

- No auto-accept timer. `priority.auto_resolve` (empty by default) resolves a kind at PROPOSAL time, per row, best-effort (a throwing accept leaves it pending); auto-resolved rows are not announced. [AI]
- Dedup: title (case-insensitive) within `(source, source_ref)` (+ optional `dedupe_ref_like`); a `pr_url` is proposed over ONCE across sources — except a `dismissed` row never suppresses, and a re-ask after a settled row's `resolved_at` creates a new row carrying the old `task_id`; a folded proposal becomes an `action_item_link`. `review_pr` with no url ⇒ `other`. A `review_pr` on the user's own PR (gh author ∈ logged-in accounts) is dropped; unknown keeps it. An ALERT folds the same way (Go-only, `action_item.alert_key`, added lazily by `db.EnsureActionItemAlertKey`): every firing of one alert rule — a bot-started Slack thread's root post minus its per-firing links, or a Monitoring › Alerts id — is ONE item while open, `task`/`other` only; rows from before the column are keyed by the next Slack pass, newest first, older duplicates folded in and dismissed. [AI]
- Accept: `task` ⇒ create task (brief = pastebin) and, with a repo, provision → `in_progress` → `wake(rule:"action_item")` in the background; `review_pr` ⇒ recheck the open reviewer else `startPrReview`; `reply` ⇒ a SESSION (`startSlackReply` / `startEmailReply` / extension hook) — the item's `detail` is the ASK, never a message to send; `other` ⇒ tick. `accepted` has no undo. [AI]
- `closeTaskItem` (one item, pane) vs `closeTaskItemsForConversation` (whole thread, Slack page) — the altitude of the click decides which rows close. [AI]
- Resolving any item reads its announcing notification (`emitActionItemsChanged` → `readNotificationsForResolvedItems`). [AI]
- Gmail replied-sweep compares item `created_at` (SECONDS) against Gmail ms — forgetting ×1000 closes unanswered items. [AI]
- Slack producer: ≤10 one-shots per pass; ask once per NEW message (watermark stamped on the model's reply; failed call retries). [AI]

### Morning Warm, nag, Forced Break

- Morning Warm stores only trigger ids; every verb answers the freshly fetched collection; "add" clones the first routine (one routine per time); per-id errors become row `error`; DELETE disconnects even if the remote delete fails. [F]
- Forced Break clock is process state persisted to `forced-break.json` on change or every 60 s; a due break is held while a Meet call is live or a keystroke arrived < 10 s ago; idle for a break's length resets the timer. [forced_break.ts]

### Doc drift (code is authoritative)

- Stuck-background-task item `source_ref` is `<task>:bg:<wait_since>` in code (docs say `<task>:bg:<bg_id>`).
- `docs/orchestrator.md` still says "no watchdog" in places; the 5-min monitor exists.
- `lib/cron.ts` header mentions an Away gate; the gate lives inside `tickPrs`/`tickRuns`, not the engine.

---

## 7. Node/TS dependencies → Go

| Node/TS | Go |
|---|---|
| `better-sqlite3` (`getDb`, sync statements, `db.transaction`) | `modernc.org/sqlite` via `database/sql`; `BEGIN IMMEDIATE` tx helper from core-data |
| `node:child_process` `execFile` / `execFileSync` / `spawn` | `os/exec` with `exec.CommandContext` + timeouts; `cmd.Env` for `GH_TOKEN`/`GIT_INDEX_FILE` |
| Node `EventEmitter` bus (synchronous emit) | the shared `internal/bus` (realtime); dispatch handlers must only ENQUEUE, never run inline |
| `setImmediate` serial queue | one goroutine draining a buffered channel (preserves order, one pass at a time) |
| `setInterval` / `setTimeout(...).unref()` | `time.Ticker`, `time.AfterFunc` (stopped on shutdown) |
| `globalThis.__*` singletons (running set, `pendingLaunch`, `stopFailureCounts`, `strandedNotifiedAt`, `pendingRechecks`, `lastPlate`, `remotePrdCache`, keychain edge, Forced Break clock) | package-level vars behind `sync.Mutex`; `sync.Once` installers |
| zod schemas + route wrapper | structs with `json` tags + validation helpers from core-data's v2 kit |
| `JSON.parse`/`stringify` of blobs | `encoding/json`; `omitempty`; `json.RawMessage` for open `data` |
| `node:crypto` `createHash("sha1")`, `randomUUID` | `crypto/sha1`; `crypto/rand` (16 bytes, v4 bits) |
| `fetch` + `AbortSignal.timeout` | `net/http` client with `Timeout` |
| JS `RegExp(pattern, "i")` (user `textRegex`, urgent words) | `regexp` with `(?i)` — **RE2 has no lookaround/backrefs**: a pattern valid in JS may fail to compile in Go and, per the rule, match nothing. Surface compile errors on flow write. |
| `Date` local-time arithmetic | `time.Local`; note JS months are 0-based, `getDay()` 0=Sunday matches `time.Weekday` |
| `fs` / `path` / `os.tmpdir` / `mkdtemp` | `os`, `path/filepath` (local), `path` (remote POSIX), `os.MkdirTemp` |
| `Buffer.from(...).toString("base64")` | `encoding/base64` |
| `process.uptime()` | `time.Since(processStart)` |
| `process.platform` | `runtime.GOOS` |
| Kickoff/system prompt string constants | `embed.FS` text files under `internal/orchestrator/prompts/`, byte-identical |

---

## 8. Dependencies on other subsystems

| Key | What it crosses into |
|---|---|
| **core-data** | `lib/db.ts` handle + schema (all tables in §3 are declared there); `lib/settings.ts` (`getSettings`/`updateSettings`, every path in §3.3); `lib/api_v2` kit (route wrapper, errors, `page`, `pageParams`, primitives, `upsertById`, `pathId`, `pathSlug`). |
| **tasks-workspaces** | `lib/tasks.ts`: `createTask`, `getTask`, `listTasks` (memoised 50 ms), `listTasksByParentKey`, `moveTask` (emits `task.column_changed`), `deleteTask`, `provisionTaskWorkspaces`, `enqueueMessage`/`clearQueuedMessages`/`getQueuedMessages`/`removeQueuedMessage`, `sessionTitleFor`, `setEpicIntegrationBranch`, `integrationBranchForTask`, `invalidateTaskCache`, `listTaskPrs`, `recordTaskPr`, `hasOpenTrackedPr`, `setPrimaryWorkspace`, `setPastebin`, `setAutoResumeSuppressed`, `taskIdsByJiraKey`, `getTaskByCwd`, worktree/prompt GC; `lib/repos.ts` (`getRepo`, `addRepo`, `listRepos`, `ownerRepoFromRemote`); `lib/task_git.ts` `resolveTaskRepo`; `lib/git.ts` `fetchOrigin`; `lib/epic_branch.ts`. Tables `task`, `workspace`, `repo`, `task_pr`. The v2 `tasks/{id}` PATCH and `tasks/{id}/dependencies` routes call back into `addDependency`/`removeDependency`/`dependenciesOf`/`applyFeatureBranchToCards`/`resumeProject`; `tasks/present.ts` reads `parseOrchestrator`/`VERIFY_MAX_ATTEMPTS`. |
| **pty-terminals** | `ptyManager.start/stop/liveRunIdForTask/onceExited/isStopping/reattachAll`; `lib/message_queue.ts` `deliverKickoffNow`/`rearmStrandedQueueFlush`; `lib/concurrency.ts` `workingRunIds`/`workingHeartbeatMs`/`recordSample`/`awaitingPermission`; `lib/runs.ts` `getRun`/`runningRunForTask` (`agent_run`); `lib/ssh.ts` `runRemote`/`shellQuote`. |
| **agent-driver** | `lib/agents.ts` (`resolveAgents`, `agentMcpIds`, `resolveFlows`, `builtinFlows`, `FLOW_EVENTS`, `resolveActions` — recommend moving the flow half here); `lib/auto_start.ts` `wake`/`runManagerSession`/`renderTemplate` and `isAutoStartBusy`; `lib/actions.ts` (Judge/Manager actions); `lib/oneshot_agent.ts`/`lib/llm.ts` one-shots; the agent-hooks route (Stop/StopFailure/PostToolUse entry points, §4.3); the agent-state MCP server → `/api/mcp/*` and `propose_action_items`; `lib/auto_compact.ts` sweeps; `lib/claude_oauth.ts` (keychain token, org uuid, `KEYCHAIN_ALERT`, `sessionsNeedStoredLogin`); Auto Start stands down on `isCascadeManagedCard`. |
| **github-outbound** | `lib/poller.ts` (`tickPrs`, `tickRuns`, `markPrLastReviewHandled`, emits `pr.merged`/`ci.failed_on_pr`/`pr.review_received`/`pr.merge_blocked`; the cron loop's host `startPoller` lives here today); `lib/gh_accounts.ts`; `lib/self_review.ts`; `lib/pr_review_task.ts` (`startPrReview`, `recheckPrReview`, `openPrReviewTask`; uses `renderKickoff` + prompts from here); the four buffer sweeps; `lib/outbound_status.ts` `listPendingOutbound`; `pr_snapshot`, `pr_ask_review`, `task_tracking_pr`. |
| **slack-jira-people** | `lib/jira.ts` `fetchIssue`/`createIssue`; `runJiraSyncCron`; `lib/slack_activity.ts` (`fetchActivity`, `sweepSlackFlowTriggers`, calls `proposeFromSlackActivity`/`sweepRepliedSlackItems`; uses `flow_state`); `lib/slack.ts` `addReaction`/`slackUserId`; `lib/slack_reply_task.ts`; `lib/people_summary.ts` (via `runBuiltinFlow`); `lib/notifications.ts` (`createNotification`, `clearOnce`, `emitActionItemsChanged`, `getNagState`, notification fold). |
| **google-monitoring-extensions** | `lib/gmail.ts` (`fetchGmail` → `proposeFromGmail`/`sweepRepliedGmailItems`, `getGmailThread`), `gmail_mime.mjs`, `lib/email_reply_task.ts`; `lib/meet.ts` (`meetingForCopilot`, `inMeetCall`, `meetTranscriptPathFor`; uses prompts/kickoff); `lib/extensions.ts` (`jobEnabled`, `extensionJobs`, `extensionsLoaded`, `ownedEnabled`, `extensionEnabled`, `acceptExtensionReply`, `host.proposeActionItems`); `lib/alerts.ts` (`watchAlerts`, proposes items); `lib/status_checks.ts`; `lib/usage_snapshot.ts`; `lib/claude_cost.ts`/`costs.ts`; `lib/review_files.ts` (`sweepGoneReviewFiles`, `resolveActionItem`). |
| **realtime-cli-packaging** | the event bus + `GET /api/v2/events` mapping (`card` resource resolution uses `parseOrchestrator`); the restore boot path ordering; the CLI's v2 calls for these groups (`test/cli-v2/` goldens). |

---

## 9. Tests

| File | Kind | What it asserts |
|---|---|---|
| `test/api-v2/orchestrator.test.mjs` | HTTP (test host) | Create project in `discovery`; title-or-jira_key required; list with card counts + ms timestamp; 404 non-project, 400 non-numeric id; PATCH goal/status leaves others; design/mission read as `{path:null, content:null}`; stage start 409 with no repo; phase gate 409 on non-phased; stop/unstop; resume idempotent `{actions:[]}`; contract + roadmap rendered after discovery-style finalize; attach repo recorded; cards carry every state-matrix input (seeded via `/api/mcp/plan create_subtask`); file blocker + ledger row; per-type required fields 400; decision answer recorded on the ledger; parked card dragged back via `PATCH /api/v2/tasks/{id}` resets budgets + `resumed` row; ledger pages stable/non-overlapping; bad cursor 400; dissolve keeps cards and 404s the project. Waits by polling to a deadline (serial dispatch queue + 50 ms task memo). |
| `test/api-v2/priority.test.mjs` | HTTP | Collection shape; parked card listed, working card not; agent question outranks backlog; no ranking before groomer; ms timestamps; no numbers in `reason`; routine vs urgent review asks; `signal` agrees with rule sentence/score; PR lifecycle order; `prs_merged`; working-lane cards never asked to sign off; cleared session `idle`; `session_idle`/`session_forgotten`; background job keeps a card off; mid-turn hiding; `priority` stream frame on a forgotten-card reply. |
| `test/priority-notification-fold.test.mjs` | HTTP | An announcement with an action item folds into the item's row and is read once the item is answered. |
| `test/priority-recent.test.mjs` | HTTP | "Recently processed" lists rows that left the queue, newest three; a returning row drops out. |
| `test/action-items.test.mjs` | HTTP | Propose hook: unresolvable run 400; session proposals filed against the task, repo names resolved, url-less `review_pr` → `other`; title dedup; PR proposed once across sources; folded source LINKED; re-ask after a closed round re-proposes with the earlier task; open reviewer stamped; predating ask still folds; dismissed-only row does not suppress. List ordering. Accept: repo-less task → board task + pastebin, nothing spawns; reply → task with thread staged, nothing sent; message-keyed Slack ref resolves; gone conversation stays pending with reason; `other` tick then 409. Kind change; `task_id` patch closes as accepted; empty patch 400; link-suggestion 404. |
| `test/stuck-bg-task-items.test.mjs` | HTTP | Stuck background task items: none on a fresh wait; one item per card naming every long task; nudge's Stop keeps the clock; user reply closes and restarts the clock; closes when the card leaves working columns; threshold is `settings.stuck_bg_task.minutes`. |
| `test/api-v2/config.test.mjs` (`/api/v2/flows`, `/cron-jobs`, `/scheduled`, `/morning-warm/routines`) | HTTP | Flows: collection with `events`+`actions` catalogs, create/patch/delete round trip, empty `steps` 400, run disabled → `{ran:false}`, run enabled → `{ran:true}`, unknown run 404, builtin delete 409. Cron: create/patch/disable, invalid schedule 400 on POST and PATCH, run-now `{started:true}` then `last_status` settles, builtin delete 409, custom delete. Scheduled: create (far-future), list, delete, second delete 404, eligibility 409. Morning warm: empty collection with no remote call, body validation 400s, unconnected id 404. |
| `test/api-v2/integrations.test.mjs` (nag block) | HTTP | `GET /api/v2/nag` has exactly `background_only`, `playing`, `sound`. |
| `test/api-v2/forced-break.test.mjs` | HTTP | 404 while the extension is off; break lifecycle (start on input, due break, `end_break`, typing hold); idle reset; manifest defaults; unknown event 400. |
| `test/ask-user-unpark.test.mjs` | HTTP | Answering a question un-parks ordinary cards but leaves an orchestrator child in the stage its dispatcher owns. |
| `test/events-v2.test.mjs`, `test/cli-v2/cli.test.mjs` | HTTP | Resource coverage incl. `priority`, `action_item`, `scheduled`; CLI golden output for these groups. |
| `test/cron-expr.test.mjs` | unit (imports `lib/cron_expr.ts`) | 5-field due once/minute deduped on last start; `*/30` seconds fires at :00/:30 only; hourly not due mid-hour. **Rewrite as Go table tests.** |
| `test/flow-match.test.mjs` | unit (imports `lib/flow_match.mjs`) | No conditions fire; own channel only; case-insensitive anywhere; bad regex matches nothing; both conditions must hold. **Rewrite in Go.** |
| `test/orchestrator/feature-branch.test.mjs`, `keeper.test.mjs`, `parallel-phases.test.mjs`, `project-order.test.mjs`, `stall-after-restart.test.mjs`, `unpark-budget.test.mjs` | **source-grep** over the TS files | Pin the invariants in §6 (no "default branch" in prompts, `{base_branch}` supplied, cards cut from feature branch, branch ensured before dispatch, keeper `/goal`/repo-root/stand-down/respawn, `startReadyPhase` + `isStopping`, live-first project order, uptime grace in `stalledRun`, un-park reset scope). **They cannot run against Go** — re-express each as a Go unit test on the equivalent function (e.g. `selectReadyCards`, `stalledRun` with an injectable clock, `listProjects` ordering, prompt-template scan of the embedded files). |

Not covered at HTTP level (spawns agents or calls remote services): actual worker/reviewer/verifier launches,
`finish*` gate transitions, monitor ticks, groomer ranking, Morning Warm writes, accept paths that spawn. The TS
`demo*` self-checks (`demoSelectReadyCards`, `demoDescribeChildState`, `demoGitFailureReason`,
`demoStopFailureAction`, `demoMissionPhases`) are the spec for those pure functions — port them as Go tests.

---

## 10. Proposed Go layout and port order

```
internal/cronexpr/        parse, Due, FiresSubMinute, Validate, NextRuns            (pure)
internal/cron/            cron_job/cron_run store, runner, scheduler loop, Register(Builtin)
                          — builtins are REGISTERED by their owning packages from main (removes the TS import cycle)
internal/scheduled/       scheduled_message store, Sweep (registers builtin:scheduled-sweep)
internal/flows/           FlowDef/Step types, FLOW_EVENTS, builtin defs, Resolve (code ⊕ settings.flows),
                          engine (exec, gates, mappings, chaining), bus listeners, RunBuiltin, schedule sweep,
                          flow_trigger_state, slack match; action registry map[string]ActionFunc (start_task here;
                          judge/manager actions registered by agent-driver)
internal/orchestrator/    model.go (blobs, parse/write), ledger.go, deps.go, project.go (CRUD, keeper,
                          feature branch, dissolve), docs.go (file-canonical + git publish + SSH + cache),
                          phases.go, kickoff.go + prompts/*.md (embed), dispatch.go (queue, select, launches),
                          gates.go (finish*), blockers.go, stall.go (stalledRun, nudge, StopFailure),
                          resume.go, monitor.go, review.go
internal/priority/        candidates + rule table, List, Defer, NoteProcessed, Groom
internal/actionitems/     Propose, Accept, Resolve/Reopen, producers, sweeps, SuggestTaskLink
internal/morningwarm/     trigger API client + Routines CRUD
internal/forcedbreak/     clock + file persistence + HID probe
internal/api/v2/…         one handlers file per group (projects, cards, flows, cronjobs, scheduled, priority,
                          actionitems, morningwarm, nag, forcedbreak) + internal/api/mcp/ for the 9 machine routes
```

### Port order (inside the subsystem)

The cascade is driven by **in-process, synchronous** bus events (`moveTask` → `task.column_changed`, poller →
`pr.merged`, hooks → `advanceIdleWorker`). It cannot straddle two processes, and every background loop here must
run in exactly ONE process (two schedulers = duplicate workers, double-sent scheduled prompts, double groom calls).
So the order is: pure code, then reads, then bus-free writes, then the background half as one cutover.

1. **Pure functions + Go tests** (no behaviour change): `cronexpr`, `flowMatchesSlackMessage`, `renderKickoff` +
   embedded prompts, `selectReadyCards`, `describeChildState`, `gitFailureReason`, `stopFailureAction`, priority
   `parseOrder`/`refOf`/rule table, blob parse/write round-trip against real rows. Replace the source-grep tests here.
2. **Read-only routes** behind the strangler (same DB, TS keeps all loops): `GET /projects`, `GET /projects/{id}`,
   `GET …/events`, doc GETs (needs the SSH read path + 15 s cache), `GET /cron-jobs[/{id}]` (careful: `ensureBuiltins`
   writes — skip it in Go until cron moves), `GET /scheduled`, `GET /flows[/{id}]`, `GET /action-items`, `GET /nag`.
   `GET /priority` writes `priority_seen` — fine as long as only one process serves it.
3. **Writes with no bus/PTY side effects**, once realtime's bus + `GET /api/v2/events` are served by Go (otherwise
   events emitted by Go never reach clients still on the TS stream): `POST/DELETE /scheduled`, `POST /priority/defer`,
   flows CRUD (settings writes), cron CRUD (not run-now), action-item `done/dismiss/undone/undismiss/PATCH`,
   Morning Warm (remote-only), Forced Break GET+POST **together** (its clock is process state + a file).
4. **Background cutover, as one unit**, after tasks-workspaces, pty-terminals and the agent-hooks route are in Go:
   cron engine + every builtin registration, `builtin:groom`, scheduled sweep, flow engine listeners + schedule sweep,
   orchestrator dispatch listeners, monitor, keeper sync on boot, StopFailure/idle-worker hooks, `/api/mcp/*`, then
   the remaining write routes (stage starts, stop/resume, phases, repos, PATCH/DELETE/dissolve, blockers, accept,
   run-now, flow run, propose). The TS side needs a switch to stop its own poller/monitor/listeners at that moment.
5. Delete the TS paths; the conformance suite (§9 HTTP files) must pass with no upstream.
