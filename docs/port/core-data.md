# Port spec: core-data

The foundation every other subsystem stands on: the SQLite schema and its idempotent migrations, the
settings model (and the agent/flow registry folded into it), setup presets, the board's column model,
the host's writable paths, the token gate, the process ledger, and the platform-decision helpers.
Plus the thirteen `/api/v2` route groups that expose them.

This spec is written against the TypeScript host as of 2026-12-01. Where it says "TS" it means that
host. `lib/db.ts` is authoritative for the schema, `lib/settings.ts` for the settings model.

---

## 1. Files in scope

| Path | Lines | Role |
|---|---:|---|
| `lib/db.ts` | 2184 | Opens `db.sqlite` (WAL, pragmas), runs the idempotent schema + data migrations, cold-start sweep. Row types for task/folder/workspace. |
| `lib/settings.ts` | 4260 | The `Settings` type (~1300 lines), `DEFAULT_SETTINGS` (~620), `getSettings()` normaliser + legacy migrations (~1360), `updateSettings()` merge (~230), provider/launcher resolution incl. waterfall aliases (~340). |
| `lib/agents.ts` | 2976 | Agent + Flow framework: types, code builtins (`builtinAgents`, `builtinFlows`), `LOCKED_AGENT_FIELDS`, `mergeBuiltins`, `resolveAgents`/`resolveFlows`, role→launcher funnel, normalisers, one-time legacy migrations. Imports prompt text from `lib/judgePrompt.ts`, `lib/managerPrompt.ts`, `lib/orchestratorPrompts.ts` (814 lines of prompt strings). |
| `lib/presets.ts` | 312 | Setup presets: the generic `standard` preset + extension-contributed ones; by-identity merge apply; per-repo setup (clone/link/tint). |
| `lib/columns.ts` | 259 | The 10 board columns, `LIVE_COLUMNS`. The rest (board layout resolver, groups, folders) is React-era and has no host caller — do not port. |
| `lib/paths.mjs` (+`.d.mts`) | 86+29 | The ONE place writable dirs are resolved: logs, certs (bundle-aware), and the beside-the-DB paths (processes, auth tokens, bin). |
| `lib/host_auth.mjs` (+`.d.mts`) | 153+16 | Token gate decision (`allowRequest`), token file (mint/list/revoke/verify), client-address logic. |
| `scripts/host-gate.mjs` | 57 | `node --import` preload that wraps `http.createServer().emit` so every request AND upgrade passes the gate before Next sees it. |
| `lib/sign_in_requests.ts` | 119 | In-memory device sign-in requests (create, list, poll-with-secret, decide). |
| `lib/process_ledger.mjs` (+`.d.mts`) | 120+14 | One JSON file per long-lived process; register/update/unregister; read-and-prune-dead. |
| `lib/processes.ts` | 146 | `GET/DELETE /api/v2/processes` logic (self/connected flags, stop-by-hand), Activity Monitor read. |
| `lib/process_activity.mjs` | 176 | Pure: parse `ps`, CPU delta, tree build for the Activity Monitor. |
| `lib/platform/restart.mjs` | 103 | Restart trigger: SIGUSR2 on POSIX, named pipe on win32; supervisor-side install. |
| `lib/platform/daemon_socket.mjs` | 48 | PTY daemon address (unix socket vs per-user named pipe). |
| `lib/platform/memory_link.mjs` | 81 | Dir link kind (symlink vs junction) + 4-state link check. |
| `lib/platform/mkcert.mjs` | 68 | mkcert `rootCA.pem` location per platform. |
| `lib/platform/client_app.mjs` | 90 | Desktop client install locations, launch argv, browser-open argv, flutter-run signals. |
| `lib/platform/binaries.mjs` | 408 | Port-listener probes/kill, worktree cwd sweep script, background-task process-group terminate, python3 resolution, login shell, login-session liveness probe. |
| `lib/platform/hooks.mjs` | 175 | Per-platform rewrite of Claude Code hook commands (identity on POSIX except PreToolUse exec form). |
| `lib/api_v2/schemas/config.ts` | 1056 | Zod schemas: settings, launchers, providers, agents, flows, cron, scheduled, custom tabs, extras, installed tools, restart, presets, path helpers (`pathSlug`, `upsertById`). |
| `lib/api_v2/schemas/auth.ts` | 67 | Zod schemas for the auth group. |
| `lib/api_v2/schemas/version.ts` | 27 | Zod schema for version. |
| `lib/api_v2/schemas/processes.ts` | 132 | Zod schemas for processes + activity. |
| Route files (28) under `app/api/v2/{settings,setup,launchers,agents,columns,version,host,auth,processes,installed-tools,custom-tabs,extras,toolbox}` | 1112 | Thin handlers over the above. |
| Route helpers: `lib/setup_token.ts` 310, `lib/extras_install.ts` 117, `lib/extraCatalog.ts` 46, `lib/installed_tools.ts` 133, `lib/version.ts` 77, `app/api/v2/toolbox/_actions.ts` 80 | 763 | Domain logic the in-scope routes call and nothing else owns. |
| Settings-normaliser leaves: `lib/nav_placement.mjs` 65, `lib/cli_model.mjs` 42, `lib/pr_prompt_migration.mjs` 71, plus coercers in `lib/theme.ts`, `lib/sounds.ts`, `lib/toast.ts`, `lib/appIcons.ts` | ~600 | Pure helpers `getSettings()` calls. Port with it. |

Total in scope: ~15,200 TS/JS lines (excluding the prompt text files).

Related but owned elsewhere (named so nobody ports them twice): `lib/api_v2/index.ts` (the route kit,
already mirrored in `internal/api`), `lib/extensions.ts` (extension registry), `lib/repos.ts`
(`addRepo` etc.), `lib/process_name.mjs`, `lib/spawn_settings.ts`, the supervisors
`scripts/{serve,dev}-with-log.mjs`, `scripts/pty-daemon.mjs`, `scripts/https-proxy.mjs`, the legacy
`POST /api/restart` and `GET /api/lan-https/cert` routes.

---

## 2. HTTP surface

41 method+path pairs. Every route runs through the v2 kit: body parsed with the declared schema
(absent body = `{}`; failure = 400 `invalid_request` with `details: [{path, message}]`), handler,
then the RESPONSE parsed with the declared schema and the parse OUTPUT shipped (failure = 500
`internal`). Every route first checks `apiWithdrawn(pathname)` (a switched-off extension's routes
404) — owned by the extensions subsystem, but the Go route wrapper must call it.

Auth column: **local** = loopback or this machine's own interface address passes with nothing; any
other peer needs `Authorization: Bearer <token>` (see § 6 gate). **public** = open to anyone.

Schema names below are the zod exports in `lib/api_v2/schemas/<group>.ts`.

### settings

| Route | Body → Response | Auth | Notes |
|---|---|---|---|
| `GET /api/v2/settings` | — → `config.settingsSchema` | local | Whole model, returned whole. `?defaults` (presence, any value) returns `getDefaultSettings()` (a deep clone of `DEFAULT_SETTINGS`, NOT normalised) instead. Contains secrets (provider env keys, Slack tokens, Google client secret) in plaintext — that is why the gate matters. |
| `PATCH /api/v2/settings` | `config.updateSettingsBody` → `settingsSchema` | local | See § 6 "PATCH merge rules". Route deletes `body.google.refresh_token` and `body.google.account` before merging. Response is the merged object `updateSettings` built (NOT a fresh normalised re-read). Side effects: if a spawn-time setting changed (`spawnSettingsChanged`), `nudgeRunMeta(runId, taskId)` for every live run; if `notifications` or `away` was in the body, `syncNag()`. |

`settingsSchema` is a `looseObject`: every top-level key is pinned (theme, theme_colors, app_icon,
away, parent_dir, branch_prefix, providers, launchers, default_launcher, launcher_roles, custom_tabs,
agents, flows, disabled_hooks, nav_placement, nav_order, nav_bottom, sessions, ui, jira, detect,
tool_logging, github, concurrency, chat, terminal, queue, priority, people, token_saving, auto_close,
stuck_bg_task, worktree_gc, prompt_log, crash_guard, cron, asset_gen, meet, morning_warm, codex, agy,
gemini, slack, slack_conversation, google, gmail, notifications, toasts, mcp, skills, plugins, tools,
setup, extensions) and unknown top-level keys PASS THROUGH. Typed sub-schemas (strip unknown keys!):
`providerSchema` (id, name?, label, type∈{claude-code,codex,agy,pi,anthropic-api,openai-api}, env,
reset_local_env?, models?[{name,id}]), `launcherSchema` (name, provider?, cmd?, model?, judge_only?,
waterfall?), `launcherRolesSchema` (4 strings), `customTabSchema`, `agentSchema`, `flowSchema`.
All other groups are open `record<string, unknown>`. `updateSettingsBody` = `settingsSchema.partial()`
with `launcher_roles` re-declared partial (per-role PATCH).

### setup presets

| Route | Body → Response | Auth | Notes |
|---|---|---|---|
| `GET /api/v2/setup/presets` | — → `config.setupPresetsSchema` | local | `{items:[{id,label,description,hints{api_key_label,api_key_url\|null,api_key_help,slack_help},applied,checks[],extensions[],repos[{name,url,color,path,status∈registered\|on_disk\|missing,tinted}]}], active}`. `active` = `settings.setup.preset`. `repos` resolved against this machine on every read (`presetRepoStates`). |
| `POST /api/v2/setup/presets/{id}/apply` | (no body schema) → `settingsSchema` | local | 404 unknown id. Switches the preset's extensions on (installing ones not present), then by-identity merge → `updateSettings`. Idempotent. Answers settings as PATCH does. |
| `POST /api/v2/setup/presets/{id}/repos` | `config.setupPresetRepoBody` `{name, path?}` → `repos.repoSchema` | local | 404 unknown preset. Clones (up to 15 min, inside the request) unless `path` given or already on disk; registers; tints. Clone failure / non-checkout path = 400 with the message. Long-running request: the client spins. |

### launchers

| Route | Body → Response | Auth | Notes |
|---|---|---|---|
| `GET /api/v2/launchers` | — → `config.launchersSchema` | local | `{items: settings.launchers (AS STORED), default_launcher, off: {name → owning extension id}}`. `off` lists launchers whose provider's owning extension is disabled; for a waterfall, named after its first member's provider's extension; `""` when no owner. |
| `POST /api/v2/launchers` | `createLauncherBody` → `launcherSchema` | local | 409 duplicate name. 400 unknown provider — unless `waterfall` non-empty, in which case provider is dropped. Appends. |
| `GET /api/v2/launchers/{name}` | — → `launcherSchema` | local | `pathSlug` (decodeURIComponent + trim; empty = 400). 404 unknown. |
| `PATCH /api/v2/launchers/{name}` | `updateLauncherBody` → `launcherSchema` | local | Partial merge. 409 rename onto an existing name; 400 unknown provider. Non-empty `waterfall` drops `provider`. Rename moves `default_launcher` with it. Response is the merged row (pre-normalisation). |
| `DELETE /api/v2/launchers/{name}` | — → `deletedSchema` `{deleted:true}` | local | 409 if it is `default_launcher`. |
| `POST /api/v2/launchers/setup-token` | `setupTokenBody` (discriminated on `action`: `start` / `submit{session_id,code}` / `status{session_id}` / `cancel{session_id}`) → `setupTokenSchema` `{session_id,url,token,done,transcript}` (all keys always present, nullable) | local | Drives `claude setup-token` in a PTY. `start` waits up to 30s for the auth URL. `submit` waits up to 30s for the token; failure = 400 with `details: {transcript}`. `status` on unknown session = 404. `cancel` is idempotent (always `{done:true}`). Static sibling of `{name}`: a launcher literally named `setup-token` is unreachable by GET/PATCH/DELETE (Go 1.22 mux: literal beats wildcard — same behaviour). |

### agents

| Route | Body → Response | Auth | Notes |
|---|---|---|---|
| `GET /api/v2/agents` | — → `config.agentsSchema` `{items}` | local | RESOLVED set (code builtins merged with `settings.agents` overrides), filtered by `ownedEnabled("agents", id)`. |
| `POST /api/v2/agents` | `createAgentBody` (agentSchema minus builtin, partial, with required `id` slug + `name`) → `agentSchema` | local | 409 if id exists in the RESOLVED set. `upsertById(settings.agents, body)` then normalise (defaults: disabled, oneshot, no pin). 409 "did not survive normalisation" if the resolved read-back lacks it. |
| `GET /api/v2/agents/{id}` | — → `agentSchema` | local | 404 unknown or owning extension off. |
| `PATCH /api/v2/agents/{id}` | `updateAgentBody` → `agentSchema` | local | Merged over the RESOLVED agent, stored as a full override (only this entry is written). Locked fields are accepted then re-asserted on read. Clearing system_prompt/kickoff_template/user_template on a builtin restores the code default. |
| `DELETE /api/v2/agents/{id}` | — → `deletedSchema` | local | 409 on a builtin. |

### columns, version, host

| Route | Body → Response | Auth | Notes |
|---|---|---|---|
| `GET /api/v2/columns` | — → `tasks.columnsSchema` `{items:[{id, live}]}` | local | The 10 columns in workflow order: backlog, in_progress, awaiting_feedback, in_review, pending_done, awaiting_user_action, blocked, in_testing, done, obsolete. `live` ∈ {in_progress, in_testing, awaiting_feedback, awaiting_user_action}. No label/colour (client's). |
| `GET /api/v2/version` | — → `version.versionSchema` `{behind, upstream, comparable}` | local | Commits `HEAD..origin/master` in the host's own checkout; `git fetch` throttled to once per 3 min; any git failure = `comparable:false`, never an error. The test harness polls this route as its READINESS probe. |
| `POST /api/v2/host/restart` | `restartHostBody` `{dry_run=false}` → `restartHostSchema` `{trigger∈signal\|channel, supervised, restarting}` | local | Respond first, fire 250ms later. POSIX: find supervisor (walk `ps` parents ≤6 hops for a command containing `with-log.mjs`), send SIGUSR2. win32: connect to `\\.\pipe\stackboard-restart-<PORT>` and write `restart`. No supervisor = `supervised:false`, not an error. `dry_run` resolves without firing (the only testable path). |

### auth

| Route | Body → Response | Auth | Notes |
|---|---|---|---|
| `GET /api/v2/auth/hello` | — → `auth.authHelloSchema` `{app:"stackboard", name}` | **public** | `name` = `os.hostname()` with a trailing `.local` stripped. The client LAN-scans its /24 on :8442 with this. |
| `POST /api/v2/auth/requests` | `signInRequestBody` `{name (trim,1..80)}` → `signInRequestCreatedSchema` `{id, secret, expires_at(ms)}` | **public** | Address = the gate-stamped `x-stackboard-client` header, else `"unknown"`. Emits `auth.requests_changed`. |
| `GET /api/v2/auth/requests` | — → `pendingSignInsSchema` `{requests:[{id,name,address,created_at}]}` | local | Pending only. NOT public (a test asserts a remote peer gets 401). |
| `GET /api/v2/auth/requests/{id}?secret=` | — → `signInPollSchema` `{status∈pending\|approved\|denied, token?}` | **public** | 404 for unknown/expired/collected/wrong secret alike. Approved/denied answer is delivered ONCE then the request is deleted. |
| `POST /api/v2/auth/requests/{id}` | `signInDecisionBody` `{decision∈approve\|deny}` → `sessions.okSchema` `{ok:true}` | local | 409 if not pending. Approve mints a token named `<device name> (<address>)`. Emits `auth.requests_changed`. |
| `GET /api/v2/auth/tokens` | — → `authTokensSchema` `{tokens:[{id,name,created_at}]}` | local | Never the value or hash. |
| `POST /api/v2/auth/tokens` | `mintTokenBody` `{name (trim,1..120)}` → `mintedTokenSchema` `{id,name,created_at,token}` | local | The only time the plaintext exists. Used by `stackboard token mint`. |
| `DELETE /api/v2/auth/tokens/{id}` | — → `{ok:true}` | local | 404 unknown id. Locks the holder out on its next request. |

Also public through the gate (owned elsewhere): `GET /api/lan-https/cert`.

### processes

| Route | Body → Response | Auth | Notes |
|---|---|---|---|
| `GET /api/v2/processes` | — → `processes.processesSchema` `{hosts:[{kind:"host",pid,worker_pid,port,mode∈dev\|prod,root,started_at,self}], pty_daemons:[{kind:"pty_daemon",pid,sock,started_at,connected,sessions:[{key,pid,task_id\|null,cwd\|null,started_at}]}]}` | local | Reads the ledger on demand, pruning dead rows (unlink) as it reads. `self`: row pid == my ppid, or worker_pid == my pid or my ppid. `connected`: daemon pid == pid answering on the daemon socket (`daemonPid()`). Rows of kind `bounce`/`build` are ignored here. |
| `GET /api/v2/processes/activity` | — → `processActivitySchema` `{rows:[{pid,ppid,kind,name,command,cpu\|null,rss(bytes),depth,task_id\|null,label\|null,started_at\|null,self}], sampled_at, window_ms\|null, cpu_cores, total_mem}` | local | ONE `ps` scan per read; CPU = delta vs the previous read (module-level sample), null on first sighting. Polled by the client (the only polled page). No `ps` = empty rows, not 500. |
| `DELETE /api/v2/processes/{kind}/{pid}` | — → `stoppedProcessSchema` `{kind,pid,signalled[]}` | local | Unknown kind = 404; non-positive-integer pid = 400; pid not in ledger = 404 (never signal an arbitrary pid); this host / connected daemon = 409. Host: SIGTERM supervisor if alive, else the alive worker. |

### installed tools, custom tabs, extras, toolbox

| Route | Body → Response | Auth | Notes |
|---|---|---|---|
| `GET /api/v2/installed-tools` | — → `config.installedToolsSchema` `{mcp,plugins,skills: [{name,source}]}` | local | Read-only scan of the user's Claude Code config (see § 3 files read). |
| `GET /api/v2/custom-tabs` | — → `customTabsSchema` `{items}` | local | `settings.custom_tabs` as stored. |
| `POST /api/v2/custom-tabs` | `createCustomTabBody` `{id?, label, url, icon?}` → `customTabSchema` | local | `id` minted as `tab_` + first 8 chars of a UUID when absent; 409 duplicate. `icon` only kept when truthy. |
| `GET /api/v2/custom-tabs/{id}` | — → `customTabSchema` | local | 404. |
| `PATCH /api/v2/custom-tabs/{id}` | `updateCustomTabBody` → `customTabSchema` | local | Partial merge. |
| `DELETE /api/v2/custom-tabs/{id}` | — → `deletedSchema` | local | Removing the row is the whole operation. |
| `GET /api/v2/extras` | — → `extrasCatalogSchema` `{skills,plugins:[{repo,label,description,tags?}]}` | local | Static catalog (`lib/extraCatalog.ts`). |
| `POST /api/v2/extras/installs` | `installExtraBody` `{group∈skills\|plugins, url}` → `extraInstallSchema` `{id,label,source,kind:"dir",warning\|null}` | local | Clone or fast-forward into `~/.stackboard/<group>/<owner-repo>`; does NOT write settings. Any failure = 400. |
| `GET /api/v2/toolbox` | — → `insight.toolboxSchema` `{items:[{id∈kill-playwright\|kill-simulators, matched, supported}]}` | local | Counts what each kill would act on now. |
| `POST /api/v2/toolbox/kill-playwright` | `insight.killBody` `{dry_run=false}` → `killResultSchema` `{matched,killed}` | local | SIGKILL every process whose command has `--user-data-dir` AND matches `/playwright/i`. |
| `POST /api/v2/toolbox/kill-simulators` | same | local | `xcrun simctl shutdown all` + `killall Simulator`. |

No SSE, WebSocket or long-poll in this subsystem. The gate (§ 6) applies to every WebSocket upgrade
the host serves, though — including the terminals owned by pty-terminals.

---

## 3. Data

### 3.1 The database

`STACKBOARD_DB` else `~/.stackboard/db.sqlite`. `mkdir -p` its directory. Pragmas: `journal_mode=WAL`,
`foreign_keys=ON`, `busy_timeout=5000`, `cache_size=-64000`, `synchronous=NORMAL`,
`temp_store=MEMORY`. Then `migrate()` = `migrateSchema()` + the cold-start sweep (§ 4).
`PRAGMA user_version` is currently **5**.

core-data OWNS THE DDL for every table below; other subsystems own the rows. core-data itself writes
rows only in migrations. Port `migrateSchema` VERBATIM (same SQL strings, same order) — see § 6 for
why order matters. Timestamps are unix SECONDS (`unixepoch()`) unless marked ms. The v2 wire is
epoch ms; presenters (owned by each subsystem) convert, never the schema layer.

Final shape after all migrations (fresh DB and migrated DB converge on this):

| Table | Columns (final) | Constraints / indexes | Row owner |
|---|---|---|---|
| `repo` | id PK AI, name, path, default_base='main', remote_url, created_at, color, ssh_host, ci_ignore_checks (JSON array) | UNIQUE idx `idx_repo_host_path` ON (COALESCE(ssh_host,''), path). Column-level UNIQUE(path) removed by a one-time rebuild that ALSO runs on a fresh DB. | tasks-workspaces |
| `task` | id PK AI, title, description='', column_id='backlog', jira_key UNIQUE, created_at, updated_at, jira_assignee_account_id, jira_assignee_name, jira_assignee_email, claude_session_id, jira_issue_type, jira_parent_key, jira_in_sprint=0, judge_enabled=1 (tri-state 0 off/1 default/2 on), judge_last_column, judge_last_reason, judge_last_at, judge_last_source (judge\|agent\|auto\|manager\|user), first_in_progress_at, done_at, blocked_at, launcher_name, last_launched_with, auto_resume_suppressed=0, idle_closed=0, last_user_prompt, queued_messages (JSON), mcp_overrides (JSON), last_launched_mcp, extra_overrides (JSON), manager_enabled=1 (tri-state), auto_compact_enabled=1 (tri-state), slack_permalink, pastebin, github_label, integration_branch, archived=0, folder_id, orchestrator (JSON), seen_at | idx_task_column, idx_task_claude_session, UNIQUE idx_task_jira_key | tasks-workspaces (orchestrator blob: orchestrator-flows) |
| `folder` | id, name, color, position=0, created_at | | tasks-workspaces |
| `workspace` | id, task_id FK→task CASCADE, repo_id FK→repo RESTRICT, worktree_path, branch_name, base_branch='main', status='pending', use_worktree=1, is_primary=0, detached_ref | idx_workspace_task; UNIQUE idx_workspace_task_repo (only created when no duplicates exist) | tasks-workspaces |
| `agent_run` | id, task_id FK CASCADE, status='running', started_at, ended_at, exit_reason, cost_usd, duration_ms, last_activity_at, context_tokens, compacted_at, cleared_at, bg_task_at, bg_wait_since, token_saving_acted_at, auto_compact_at, injected_pending_at, pending_question (JSON), queued_compact_at, cache_ttl ('5m'\|'1h'), role, claude_session_id, spawn_settings (JSON) | idx_agent_run_task, idx_agent_run_started_at | agent-driver |
| `aux_session` | id, task_id FK CASCADE, kind (claude\|shell), label, cwd, remote_host, launcher_name, claude_session_id, status='running', activity='working', last_user_prompt, created_at, ended_at | idx_aux_session_task | pty-terminals |
| `task_pr` / `task_tracking_pr` / `task_workflow_run` | id, task_id FK CASCADE, url, created_at | UNIQUE(task_id,url); idx on task_id, url (pr tables), created_at (task_pr, workflow_run) | github-outbound |
| `task_document` | id, task_id FK CASCADE, url, title, permission='read', copy_of (FK→task_document SET NULL on fresh DBs only), created_at | UNIQUE(task_id,url), idx_task_document_task | tasks-workspaces |
| `task_dependency` | task_id FK CASCADE, depends_on_task_id FK CASCADE, created_at | PK(task_id, depends_on_task_id); idx on depends_on | orchestrator-flows |
| `user_prompt` | id, task_id FK CASCADE, prompt_text, created_at | idx created_at | agent-driver |
| `injected_prompt` | id, task_id FK CASCADE, source, created_at, consumed_at, prompt_text | idx created_at; PARTIAL idx_injected_prompt_unconsumed ON (task_id, created_at) WHERE consumed_at IS NULL | agent-driver |
| `pr_snapshot` | url PK, state, review_decision, merged_at, checked_at, pr_number, title, mergeable, checks_passed, checks_failed, checks_pending, failure_notified_at, last_review_handled_at (ISO TEXT), conflict_notified_at, merge_state_status, author, is_draft, reviews_json, comments_json, last_commit_at, labels_json, closed_at | | github-outbound |
| `pr_checked` | url PK, checked_at | | github-outbound |
| `run_snapshot` | url PK, status, conclusion, checked_at, event, name, workflow_name, created_at_iso | | github-outbound |
| `pr_comment` | id, task_id FK SET NULL, task_key, pr_url, body, path, line, side, action='comment', quote, thread_id, status='pending', fire_at, comment_url, error, created_at | idx created_at DESC | github-outbound |
| `pr_ask_review` | url PK, slack_url, channel, ts, channel_id, asked_at | | github-outbound |
| `reviewer_tag` | id, repo (lowercased owner/repo), login, tagged_at | idx (repo, tagged_at DESC) | github-outbound |
| `notification` | id, task_id FK CASCADE (nullable), run_id, type, title, created_at, read_at, action_item_id | idx created_at, idx read_at | slack-jira-people (notifications) |
| `fcm_device` | id, token UNIQUE, platform='unknown', label, created_at | | slack-jira-people (push) |
| `manager_decision` | id, task_id FK CASCADE, notification_id, summary, manager_session_id, created_at | idx task_id | agent-driver |
| `manager_run` | id, claude_session_id, launcher, started_at, ended_at, status='running', task_id, notification_id | | agent-driver |
| `oneshot_run` | id, agent_id, flow_id, task_id, started_at, duration_ms, ok, cached=0, reason, outputs (JSON), launcher, model, input_tokens, cache_write_tokens, cache_read_tokens, output_tokens | | agent-driver |
| `tool_call` | id, created_at, task_id (plain int, no FK — audit survives delete), run_id, session, cwd, tool, command | | agent-driver |
| `background_task` | id, task_id FK CASCADE, bg_id, type, status='running', command, description, output_path, created_at, updated_at | UNIQUE(task_id,bg_id), idx task_id | agent-driver |
| `subagent` | id, task_id FK CASCADE, agent_id, agent_type, status='running', transcript_path, created_at, updated_at | UNIQUE(task_id,agent_id) | agent-driver |
| `slack_activity` | id, dedup_key UNIQUE, kind, channel, channel_name, author, author_name, text='', permalink, ts, thread_ts, created_at, fetched_at, read_at, resolved_at, suggestion, jira_key, messages (JSON), proposed_ts | idx (read_at, created_at DESC) | slack-jira-people |
| `slack_sent` | id, task_id FK SET NULL, task_key, channel, channel_name, text, thread_ts, ts, permalink, status='sent', fire_at, error, created_at | idx created_at DESC | slack-jira-people |
| `slack_user` | id PK, name, avatar, email, is_bot, fetched_at | | slack-jira-people |
| `person_summary` | person_id PK, tier, headline='', items (JSON '[]'), sources (JSON '[]'), input_hash, generated_at | | slack-jira-people |
| `jira_update` | id, task_id FK CASCADE, jira_key, kind, body, context_hash, status='pending', fire_at, error, created_at | idx (task_id, status) | slack-jira-people |
| `action_item` | id, kind, title, detail='', source, source_ref, source_link, pr_url, repo_id FK SET NULL, status='pending', task_id FK SET NULL, created_at, resolved_at, pr_title, pr_author | idx (source, source_ref) | slack-jira-people (Focus/priority) |
| `action_item_link` | item_id FK CASCADE, source, source_ref | PK(item_id,source,source_ref); idx (source,source_ref) | slack-jira-people |
| `priority_rank` | ref PK, rank, reason='', ranked_at | | slack-jira-people |
| `priority_defer` | ref PK, at, until | | slack-jira-people |
| `priority_seen` | ref PK, row (JSON), gone_at (**ms**) | | slack-jira-people |
| `gmail_thread` | id, thread_id UNIQUE, history_id, subject, snippet, link, created_at, fetched_at, read_at, messages (JSON '[]'), proposed_ts | idx (created_at DESC, id DESC) | google-monitoring-extensions |
| `gmail_sent` | id, task_id FK SET NULL, thread_row_id, thread_id, in_reply_to, to_addr, subject, text, link, sent_message_id, status='pending', fire_at, error, created_at | idx (created_at DESC, id DESC) | google-monitoring-extensions |
| `scheduled_message` | id, task_id FK CASCADE, message, fire_at, status='pending', created_at, sent_at, error | idx (status, fire_at) | orchestrator-flows |
| `cron_job` | id, key UNIQUE, kind, name, schedule, command, enabled=1, created_at, last_status, last_started_at, last_ended_at, last_exit_code, last_log, prev_status, prev_started_at, prev_ended_at, prev_exit_code, prev_log | | orchestrator-flows |
| `cron_run` | id, job_id FK→cron_job CASCADE, status, started_at, ended_at, exit_code, log='' | idx (job_id, id DESC) | orchestrator-flows |
| `flow_trigger_state` | key PK, value | | orchestrator-flows |
| `orchestrator_event` | id, project_id FK→task CASCADE, task_id FK→task CASCADE, at, kind, summary='', data (JSON) | idx (project_id, id) | orchestrator-flows |
| `session_cost` | claude_session_id PK, path, cwd, scanned_bytes=0, last_request_id, started_at, ended_at, by_day (JSON '{}'), updated_at | idx cwd | google-monitoring-extensions (costs) |
| `alert_episode` | source, alert_id, started_at (**ms**), alert (JSON), ended_at (**ms**) | PK(source,alert_id,started_at); idx ended_at | google-monitoring-extensions |
| `note` | id, title='', body='', strokes (JSON '[]'), created_at (**ms**), updated_at (**ms**) | | tasks-workspaces (toolbox notes) |
| `review_file` | id, path UNIQUE, title='', note='', task_id, created_at (set by code, no default) | | tasks-workspaces (toolbox files) |
| `concurrency_sample` | ts PK, count, working_count | created LAZILY by `lib/concurrency.ts`, not `db.ts` | agent-driver |
| `ext_<id>_*` | — | each extension creates its own, prefixed | google-monitoring-extensions |

Dropped by migration (must stay dropped): `agent_event`, `feedback`, `push_subscription`; `todo` is
renamed in place to `scheduled_message` BEFORE the CREATE block, and `idx_todo_status_fire` dropped.

Data migrations inside `migrateSchema` (all idempotent; each must be reproduced exactly):

- `UPDATE task SET judge_last_source='judge' WHERE judge_last_source='judge_manager'` (every run).
- `first_in_progress_at` backfill = created_at for non-backlog rows (only when the column is added).
- `done_at` backfill for column_id='done' = COALESCE(max agent_run.ended_at, max task_pr.created_at, created_at) (only on add).
- `blocked_at` backfill = updated_at WHERE column_id='blocked' (only on add).
- `seen_at` added AND backfilled to `unixepoch()` INSIDE the same guard (outside it, every boot would clear the NEW badge).
- `review_pr_url` → `INSERT OR IGNORE INTO task_tracking_pr`, then DROP COLUMN (tolerate failure).
- `hidden_from_board` DROP COLUMN (tolerate failure).
- `task.key` present → full table rebuild without it (FK OFF during).
- `user_version` gates: <1 set judge_enabled=1 where 0; <2 rewrite column_id/judge_last_column 'blocked'→'awaiting_user_action'; <3 rewrite cron `@every Ns|m|h` schedules to cron (`intervalToCron`); <4 backfill task.slack_permalink from slack_activity by jira_key; <5 move `builtin:slack-activity` from `*/15 * * * *` to `* * * * *` if still on the old seed.
- `pr_comment.approve` → `action='approve'`, then DROP `approve`.
- `slack_sent` queue columns default old rows to `'sent'`.
- `task_pr.ask_review_*` → most recent per url into `pr_ask_review`, then drop the five columns.
- `agent_run.context_pct` DROP; `last_activity_at` backfill = COALESCE(ended_at, started_at).
- `repo.canonical_memory_dir` DROP; repo rebuild when the stored SQL matches `/path\s+TEXT\s+NOT\s+NULL\s+UNIQUE/i`.
- `notification.task_id` NOT NULL → rebuild nullable (FK OFF), THEN add `action_item_id`.
- `UPDATE notification SET type='session_stopped' WHERE type='session_ready'` (every run).
- `user_prompt.session_id` DROP.

### 3.2 Settings — `settings.json`

`STACKBOARD_SETTINGS` else `~/.stackboard/settings.json`. Pretty JSON (2-space indent, no trailing
newline), written with a plain `writeFileSync` (NOT atomic). Read paths: `getSettings()` caches by
(mtime, size) and trusts the cache for the rest of the current synchronous turn. Missing file →
write `DEFAULT_SETTINGS` and return it un-normalised. Unparseable file → throws (every caller 500s).

Writers in core-data: `updateSettings` (all PATCH/CRUD routes, preset apply), `getSettings` itself
(once, when the file has no `providers` key — persists the migrated shape), and
`pruneLegacySettingsFromDisk` at boot. Writers OUTSIDE core-data that call `updateSettings`:
`lib/colab.ts`, `lib/extensions.ts`, `lib/gmail.ts`, `lib/google_ai_studio.ts`, `lib/jira_sync.ts`
(a background job), `lib/morning_warm.ts`, `app/slack/connected/route.ts`, the flows routes.

External readers of the FILE (a format contract): `hooks/statusline-command.sh` (jq over
`.providers[].env`) and `hooks/statusline-command.mjs`.

Settings paths core-data routes read/write: the whole document. The sub-paths with route-level logic:
`providers`, `launchers`, `default_launcher`, `launcher_roles.*`, `agents`, `flows`, `custom_tabs`,
`setup.preset`, `parent_dir`, `jira`, `github`, `slack`(+`.activity`, `.channel_overrides`),
`priority.auto_resolve`, `mcp.servers`, `extensions.disabled`, `google.refresh_token`/`account`
(stripped from PATCH), `notifications`, `away`, and the spawn-time paths in `lib/spawn_settings.ts`
(terminal.remote_control, terminal.fullscreen, token_saving.cache_1h,
token_saving.clear_context_on_plan_accept, token_saving.auto_continue_at_usage_limit,
token_saving.afk_timeout_sec, codex.web_search, codex.reasoning_summary, agy.remote_control,
agy.fullscreen, agy.terminal_sandbox).

`DEFAULT_SETTINGS` contains machine-derived values: `parent_dir` = `~/dev`; `branch_prefix` =
OS username lowercased with non-alphanumerics removed (fallback `stackboard`);
`asset_gen.image_command` = `<cwd>/scripts/imagen.sh`; `asset_gen.split_command` =
`<python3> <cwd>/scripts/split_icons.py` (python3 resolved by probing, see binaries);
`notifications.fcm_service_account` = `STACKBOARD_FCM` else `~/.stackboard/fcm-service-account.json`.
Default providers: claude-sub (claude-code), claude-api (claude-code), anthropic-api, openai-api,
antigravity (agy), pi, codex. Default launchers: anthropic-opus/-fable/-sonnet, api-opus, api-sonnet,
api-haiku, waterfall-opus [anthropic-opus, api-opus], waterfall-fable [anthropic-fable],
gemini-flash, pi, codex. `default_launcher` = anthropic-opus. Roles: oneshot_easy=api-haiku,
oneshot_medium=api-sonnet, interactive_medium=waterfall-opus, interactive_hard=waterfall-fable.

### 3.3 Other files on disk

| File | Resolved by | Format / notes |
|---|---|---|
| `auth-tokens.json` beside the DB | `authTokensPath()` | `{"tokens":[{id (8 hex), name (≤120), hash (sha256 hex of the plaintext), created_at (ms)}]}` + `\n`, mode 0600, written via `<file>.<pid>.tmp` + rename. Plaintext = `sbt_` + base64url(32 random bytes). |
| `processes/<kind>-<pid>.json` beside the DB | `processesDir()` (`STACKBOARD_PROCESSES` override) | Compact JSON `{kind, pid, started_at (ms), ...record}`, tmp `<file>.<pid>.tmp` + rename. Kinds: `host` {worker_pid, port, mode, root}, `pty_daemon` {sock, sessions[]}, `bounce` {verb} (CLI, heartbeat rewrite every 2s), `build` {root, reason, worker_pid}. The desktop client reads `bounce-<pid>.json` directly (`verb`, `started_at`). |
| `bin/` beside the DB | `binDir()` | Session hardlinks (owned by `process_name.mjs`). |
| `logs/`, `certs/` | `logsDir(root)`, `certsDir(root)` | `STACKBOARD_LOGS` / `STACKBOARD_CERTS` override; else `~/.stackboard/{logs,certs}` when `<root>/bundle.json` exists (a bundle), else `<root>/{logs,certs}`. |
| `~/.stackboard/pty-daemon.sock` | `daemonSocket()` | win32: `\\.\pipe\stackboard-pty-daemon-<home basename>`. `STACKBOARD_PTY_SOCK` overrides at the call site. |
| `~/.stackboard/{skills,plugins}/<owner>-<repo>/` | `extras_install` | Shallow git clones. NOTE: resolved from `homedir()`, NOT beside the DB — the test harness does not isolate it. |
| `<parent_dir>/<repo name>` | presets | Clone destination for preset repos. |
| Read-only: `~/.claude.json` (mcpServers, projects[path].disabledMcpjsonServers), `~/.claude/mcp-needs-auth-cache.json`, `~/.claude/settings.json` (enabledPlugins), `~/.claude/skills/*`, and per registered repo `.mcp.json`, `.claude/settings.json`, `.claude/settings.local.json`, `.claude/skills/*` | `installed_tools` | Only enabled items returned; a plugin enabled globally is not repeated per repo. |
| Read: `<root>/bundle.json` | `paths.mjs` | Bundle marker. |

Every `~/.stackboard` path MUST stay env-overridable (`STACKBOARD_DB`, `STACKBOARD_SETTINGS`,
`STACKBOARD_LOGS`, `STACKBOARD_CERTS`, `STACKBOARD_PROCESSES`, `STACKBOARD_PTY_SOCK`, plus the ones
other subsystems own: `STACKBOARD_WORKTREES`, `STACKBOARD_EXTENSIONS`, `STACKBOARD_VAPID`,
`STACKBOARD_MEET_DIR`, `STACKBOARD_FCM`, `STACKBOARD_GFLOW`, `STACKBOARD_CLAUDE_PROJECTS`,
`STACKBOARD_FORCED_BREAK_HID`). The harness (`conformance/host.go`) sets all of them; a path the Go binary
resolves from `$HOME` instead touches the developer's real board during `go test`/the suite.

---

## 4. Background work

core-data has no cron jobs, pollers or bus subscriptions of its own. What it does run:

- **Cold start** (first DB open in a process): `migrateSchema`, then
  `UPDATE agent_run SET status='killed', ended_at=COALESCE(ended_at,unixepoch()), exit_reason=COALESCE(exit_reason,'stale-on-restart') WHERE status IN ('running','paused')`
  and `UPDATE manager_run SET status='killed', ended_at=COALESCE(ended_at,unixepoch()) WHERE status='running'`.
- **Boot** (`POST /api/internal/restore`, fired by `instrumentation.ts`): `pruneLegacySettingsFromDisk()`
  — if the file still has `judge`/`auto_start`, persist resolved agents/flows + `slack_conversation`
  and drop the legacy keys.
- **First settings read**: may write the file (missing, or no `providers`).
- **Lazy, on-call only** (no timers): sign-in request expiry sweep; setup-token session GC (on each
  `start`); ledger dead-row prune (on each read); own-interface-address cache refresh (10 s TTL);
  version `git fetch` throttle (3 min); Activity Monitor CPU sample (previous read).
- **Short timers**: host restart fires 250 ms after responding; setup-token URL timeout 30 s, token
  timeout 30 s, submit poll every 250 ms, session TTL 10 min.
- **Event bus emits**: `auth.requests_changed` `{}` on create / decide / expiry-sweep-dropped-any. The
  v2 events stream maps it to a whole-collection refetch of resource `sign_in_request`
  (`lib/api_v2/events.ts`). PATCH settings causes indirect emits: `nag.state` (via `syncNag`, owned by
  notifications) and run-meta frames (via `nudgeRunMeta`, owned by realtime/pty).
- **Subscriptions**: none.

---

## 5. External processes and APIs

| Spawned | argv | Env / options | Caller |
|---|---|---|---|
| `git` | `git -C <host root> fetch --quiet origin master` | timeout 8 s; `GIT_TERMINAL_PROMPT=0`, `GIT_SSH_COMMAND="ssh -o BatchMode=yes"` + inherited | version |
| `git` | `git -C <host root> rev-list --count HEAD..origin/master` | timeout 5 s; same env | version |
| `git` | `git clone --depth 1 -- <url> <dest>` or `git -C <dest> pull --ff-only` | timeout 120 s, 4 MB buffer; error = last 500 chars of stderr | extras install |
| `git` | `git clone <url> <dest>` | timeout 900 s | preset repo setup |
| `claude` | `claude setup-token` in a PTY, 4000 cols x 32 rows, name xterm-256color | inherited env + `BROWSER=echo`, `TERM=xterm-256color`; writes `<code>\r` (plain, NOT bracketed paste) | setup-token |
| `ps` | `ps -o command= -p <pid>`, `ps -o ppid= -p <pid>` (walk ≤6 hops) | sync | host restart (POSIX) |
| `ps` | `ps -ww -eo pid=,ppid=,rss=,time=,command=` | 8 MB buffer, 10 s timeout; failure = no rows | activity |
| `ps` | `ps -eo pid=,command=` | 10 s | toolbox playwright detection |
| `ps` | `ps -o pgid= -p <pids,…>` | | binaries `backgroundTaskGroups` |
| `xcrun` | `xcrun simctl list devices booted` (15 s); `xcrun simctl shutdown all` (60 s) | failure of `list` = `supported:false` | toolbox |
| `killall` | `killall Simulator` | exit 1 ignored | toolbox |
| `lsof` | `lsof -ti :<port> -sTCP:LISTEN`; `lsof -ti TCP -sTCP:LISTEN`; `lsof -t <path>` | exit 1 / ENOENT = none | binaries |
| `powershell.exe` | `-NoProfile -NonInteractive -Command "(Get-NetTCPConnection [-LocalPort N] -State Listen -ErrorAction SilentlyContinue).OwningProcess"` | win32 branch | binaries |
| `sh` | `sh -c "<worktreeSweepScript>"` (scan /proc cwd or `lsof -t -a -d cwd +D`, TERM, sleep 2, KILL) | POSIX only; also sent over ssh by others | binaries |
| `python3` / `/usr/bin/python3` (win: `python`, `py -3`) | `<interp> -c "import PIL, numpy, scipy"` | 20 s timeout, memoised per platform; TS runs it at MODULE LOAD (settings defaults) | binaries / settings defaults |
| `id` | `id -un` | 5 s; numeric answer = dead login session (darwin only) | binaries (PTY daemon watchdog) |
| `$SHELL` | `$SHELL -l` / `$SHELL -lc "<cmd>"` (default `/bin/zsh`); win32 `powershell.exe -NoLogo [-NonInteractive -Command …]` | | binaries (`loginShell`, `loginShellRun`) |
| `open` / `cmd` / `xdg-open` | `open -a <app>`; `open <url>`; `cmd /c start "" <url>`; `xdg-open <url>` | | client_app |
| signals | SIGUSR2 → supervisor (restart); SIGTERM → ledger rows; SIGKILL → playwright browsers; SIGKILL → port listeners (`freePort`); SIGTERM → `-pgid` (background task); signal 0 = liveness probe; SIGUSR1/SIGUSR2 → `flutter run --pid-file` | | various |
| named pipe | connect `\\.\pipe\stackboard-restart-<port>`, write `restart` | win32 | host restart |
| unix socket | `daemonPid()` asks the PTY daemon who it is | owned by pty-terminals | processes |

Remote APIs: none called directly. `git fetch`/`clone` reach the configured git remotes. Preset
apply can install an extension (git clone), via the extensions subsystem.

---

## 6. Invariants and traps the Go port MUST preserve

### Database

- **One DB handle per process; schema applied once; the sweep runs only on a true cold start.** TS
  caches the handle on `globalThis` so Next HMR never reopens the DB or re-runs the sweep ("every code
  edit would mark every live PTY as killed in the DB"). Go has no HMR, but the rule survives as: open
  once, migrate once, sweep once. *(CLAUDE.md "globalThis-cached singletons"; `lib/db.ts` header)*
- **STRANGLER TRAP: the cold-start sweep kills the other host's runs.** While the TS host owns PTY
  sessions, a Go process opening the same DB must NOT run the `agent_run`/`manager_run` sweep — it
  would mark every live session `killed`/`stale-on-restart` under the TS host. Gate the sweep behind
  "this process owns session lifecycle" (i.e. only after pty-terminals/agent-driver are ported).
  *(`lib/db.ts` `migrate()`)*
- **Both hosts migrate the same file during the strangler.** Port the DDL verbatim and never add a
  Go-only schema change before cutover; a column added on one side must land on both. Both run the
  same idempotent steps, guarded by `PRAGMA table_info` / `sqlite_master` probes.
- **Migration ORDER is load-bearing.** `notification.action_item_id` must be added AFTER the
  notification rebuild (the rebuild's column list omits it); `repo.ci_ignore_checks` AFTER the repo
  rebuild; `seen_at` backfill INSIDE its add-guard; `todo` renamed BEFORE the CREATE block. *(comments
  in `lib/db.ts`)*
- **Table rebuilds turn `foreign_keys` OFF and back ON around a `BEGIN…COMMIT`** so `DROP TABLE task`
  does not cascade and `DROP TABLE repo` does not trip `workspace`'s RESTRICT. In Go with
  `database/sql`, the PRAGMA and the transaction MUST run on the same `*sql.Conn` — a pooled
  connection would silently apply the PRAGMA elsewhere.
- **Connection pragmas are per-connection.** `busy_timeout`, `foreign_keys`, `synchronous`,
  `cache_size`, `temp_store` must be set on EVERY pooled connection (modernc DSN `_pragma=` params),
  not once. `journal_mode=WAL` persists in the file. Without `busy_timeout` the two hosts sharing the
  file get `SQLITE_BUSY`.
- **The fresh-DB path runs the repo rebuild too** (the CREATE still says `path … UNIQUE`). A Go port
  that "simplifies" fresh-DB DDL must still converge on the same final schema; easiest is verbatim.
- **`DROP COLUMN` failures are tolerated** (old SQLite) — keep the try/ignore.
- **Unique index on `workspace(task_id, repo_id)` is created only when no duplicate rows exist.**
- **Timestamp units**: DB seconds except `priority_seen.gone_at`, `note.*_at`, `alert_episode.*`,
  `review_file.created_at` (ms). The M1 bug: a schema-level ×1000 transform ran twice and rendered cron
  logs in the year 58613 — convert in exactly one place (the presenter). *(docs/api_v2/config.md § M1
  gap fixes)*
- **Every `~/.stackboard` path is env-overridable; the test host overrides all of them.** A test host
  resolving `WORKTREES_ROOT` from `$HOME` deleted live checkouts (worktree GC sees an empty DB, every
  dir is an orphan). *(claude-notes § tasks.ts… worktrees and their GC)*

### Paths

- `processesDir`, `authTokensPath`, `binDir` are **beside the DATABASE**, never under the writable
  root: a bundle host and a checkout host resolve different writable roots yet share one DB, and the
  processes that duel are exactly the ones sharing a DB; the harness's temp `STACKBOARD_DB` isolates
  them by the same rule. *(claude-notes § process_ledger; `lib/paths.mjs`)*
- `logs/` and `certs/` go to `~/.stackboard` for a **bundle** (detected by `<root>/bundle.json`) so a
  code-signed `.app` is never written into. *(claude-notes § paths.mjs)*

### Token gate

The five choices, each "a hole if undone" *(claude-notes § host_auth.mjs)*:

- **Gate before any handler exists.** TS uses a `--import` preload because Next queues requests
  before handlers exist. Go: wrap the TOP-LEVEL handler passed to `http.Server` (the strangler's
  front), so there is no boot window and no route can be registered around it.
- **Gate upgrades too.** TS wraps `emit` because `ws_terminal` replaces upgrade listeners. In Go an
  upgrade is an ordinary request through the same handler; make sure the gate wraps the proxy path and
  every Go-served WebSocket. Denied upgrade = 401 status (test asserts the status code).
- **Trust the socket, never `x-forwarded-for`.** `x-stackboard-remote` is believed ONLY when the TCP
  peer is loopback (the LAN TLS proxy forwards from loopback and overwrites it). On every request it
  lets through, the gate overwrites `x-stackboard-client` with the resolved client address.
- **Tokens in a file, fail closed.** Re-read when `(inode, mtime)` changes (every write is a rename, so
  a new inode even within one mtime tick). Unreadable/unparseable = no tokens. Writer and reader may be
  different processes (TS gate + Go during the strangler) — no shared cache.
- **Fail-closed, anchored, segment-exact public allowlist**: `GET ^/api/v2/auth/hello$`,
  `POST ^/api/v2/auth/requests$`, `GET ^/api/v2/auth/requests/[A-Za-z0-9_-]+$`,
  `GET ^/api/lan-https/cert$`. HEAD counts as GET. Matched against the RAW path (`req.url` up to `?`),
  never a decoded/cleaned one — in Go use `r.RequestURI`/`r.URL.EscapedPath()` and run the gate BEFORE
  `ServeMux` path cleaning, so `..`, `//` and `%2F` can never widen a rule.
- **Local = loopback (`::1`, `127.*`, `::ffff:127.*`) or any address on this machine's interfaces**
  (strip `::ffff:`; refresh every 10 s for DHCP). SSH remote sessions tunnel back via `ssh -R` and
  are therefore local.
- **Denied request** = 401, `content-type: application/json`, `www-authenticate: Bearer`, body
  `{"error":{"code":"unauthorized","message":"This StackBoard host needs a token for requests from another machine — sign in from the app, or run \`stackboard token mint\` on the host."}}`.
- **STRANGLER TRAP: the TS host behind the Go proxy sees every request from loopback.** It would treat
  every forwarded LAN request as the owner. The Go front must (a) run the full gate itself before
  forwarding, and (b) set `x-stackboard-remote` to the REAL peer on every forwarded request
  (overwriting any client-supplied value), exactly as `scripts/https-proxy.mjs` does — otherwise
  TS-served `POST /api/v2/auth/requests` records the wrong address. The current skeleton's
  loopback-only rule (`internal/server`) is the placeholder for this.
- The TS preload strips itself from `NODE_OPTIONS` so the PTY daemon and sessions do not inherit it.
  Go equivalent: nothing gate-specific may leak into child environments.

### Sign-in requests

- In memory only (a bounce means the device asks again). TTL 5 min; at most 5 pending (a flood evicts
  the oldest); one pending request per address (asking again replaces it). id = 16 hex chars, secret =
  base64url(24 bytes), name truncated to 80. Secret compared in constant time. 404 for wrong secret and
  unknown id alike. Token handed over exactly once, then the request is deleted. *(claude-notes §
  host_auth.mjs; `lib/sign_in_requests.ts`)*
- **STRANGLER TRAP**: clients learn of a new request only through `GET /api/v2/events`
  (`sign_in_request`). If Go owns the request map while TS owns the events stream, approval cards never
  appear. Port `auth/requests*` together with (or after) the v2 events stream; the gate and
  `auth/tokens` have no such coupling.

### Process ledger

- **Nothing is automatic**: no sweeper, no unattended kill. A dead row is pruned when READ (bookkeeping,
  not a kill). The only self-exit is a new PTY daemon that connect-probes and finds a live incumbent
  (pty-terminals). *(claude-notes § process_ledger)*
- **Never signal a pid the ledger does not hold**; 409 for this host and the connected daemon.
- **A host is signalled through its supervisor alone while it lives** — signalling the worker too races
  the supervisor's `userQuit` and reads as a crash to respawn. Only an orphaned worker is signalled
  directly.
- `pidAlive`: `kill(pid, 0)` succeeds OR fails with EPERM.
- A host row stands on supervisor AND worker pids; it is dead only when both are.
- Unparseable ledger files are skipped, not deleted (mid-rename, or someone else's). Ledger writes
  swallow errors — a read-only disk must never take a process down.
- **`bounce-<pid>.json` is a contract with the desktop client** (`verb`, `started_at` ms, rewritten
  every 2 s as a heartbeat; the client ignores a stale row). The Go CLI must write it identically.
  *(test/bounce-ledger.test.mjs)*
- `self` is decided from the process tree, never an env var. In Go, whatever replaces the
  supervisor/worker pair must still produce exactly one `self` host row with the right `pid`/`mode`
  (the conformance test asserts `mode` and that `pid` is the process the harness spawned).

### Activity Monitor

- **CPU is a DELTA, never `ps -o pcpu`** (a lifetime average reads flat forever). First sighting =
  `cpu: null`; `window_ms` null on the first read. RSS arrives in KiB, ships in bytes. Rows in tree
  order (roots sorted by kind order host, server, pty_daemon, session, client, child, then pid;
  children by pid); first tag wins; a tagged pid under a tagged ancestor is not a root. Client process
  regex `StackBoard\.app[\\/]Contents[\\/]MacOS[\\/]StackBoard|StackBoard\.exe`. Process names
  "StackBoard Server"/"StackBoard Sessions" are matched before basename (they contain a space).
  Chats, shells and Managers held in-process are tagged `session` with their manager's label.
  *(claude-notes § process_activity.mjs)*
- `ps time` parses `[DD-][HH:]MM:SS(.ss)`; unparseable lines are dropped.

### Platform

- **Every platform decision is a pure function TAKING the platform** — never one that reads the
  runtime platform itself — so both branches are testable on macOS. Go: pass `goos string` (not build
  tags) for decisions; build tags only for syscalls that do not compile cross-platform. *(claude-notes
  § platform/; `scripts/check-posix-guards.sh` fails the build on a POSIX-only construct outside it)*
- **Restart trigger is SIGUSR2, never SIGHUP** (SIGHUP is terminal hangup and must still exit). A
  channel connection alone is not a restart; the message `restart` is. Supervisor semantics: SIGTERM
  the worker, SIGKILL after 8 s, respawn; the PTY daemon is untouched. *(`lib/platform/restart.mjs`)*
- **Restart responds first, fires after 250 ms**, so the response flushes before the worker dies. A
  restart can wedge if an SSE connection blocks graceful shutdown (CLAUDE.md runtime notes) — in Go,
  bound `Server.Shutdown` with a context deadline.
- **Port-listener probes are LISTEN-only** (a bare `lsof -ti:PORT` matched browser tabs and SIGKILLed
  them). *(binaries.mjs)*
- **`terminateBackgroundTask` refuses pgid ≤ 1 and the host's own group, sends TERM not KILL.**
- **No cwd sweep and no background-task terminate on win32** — return null/[] honestly.
- **Login-session probe** (darwin `id -un` printing a bare number = the daemon outlived its login
  session; every child it spawns then fails DNS/keychain/user lookups). *(claude-notes § The PTY
  daemon's login-session watchdog)*
- **Hook commands are identity on POSIX except `PreToolUse`, which always uses exec form** so the
  outbound guard fails CLOSED when the host is unreachable (a `gh pr create` during a restart must not
  open an untracked PR). win32 rewrites every report hook to exec form and drops the MDM cleanup.
  The report-URL regexes are part of the contract with `hooks/*.json`. *(`lib/platform/hooks.mjs`)*
- Daemon socket: unix path vs per-user named pipe; only a filesystem socket needs mkdir/unlink prep.
- Memory link: probe with `lstat`, never `exists` (a link to a deleted target reads "missing" and then
  EEXISTs); compare paths case-insensitively with backslashes on win32 only.
- mkcert: darwin path ignores `XDG_DATA_HOME` deliberately; `MKCERT_ROOT` wins over everything.
- python3 resolution probes for PIL/numpy/scipy, PATH first then `/usr/bin/python3`; memoised. In Go
  do it LAZILY, not at startup (TS pays up to 20 s per candidate at module load).

### Settings model

- **`Settings` is validated by SHAPE on the wire; unknown top-level keys PASS THROUGH** both in the
  response (looseObject) and on PATCH (they are merged into the file and survive `getSettings` via the
  `...parsed` spread). A Go struct-only model would drop them. Use a raw document
  (`map[string]any` / ordered JSON) with typed views for the parts with logic. *(docs/api_v2/config.md
  § The settings model is validated by SHAPE)*
- **But typed sub-resources STRIP unknown keys in responses**: each entry of `providers`,
  `launchers`, `agents`, `flows`, `custom_tabs`, and `launcher_roles`. Reproduce (typed structs for
  those arrays).
- **PATCH merge rules are NOT uniformly "one level deep"** (the docs say they are; the code is the
  contract):
  - One level: jira, detect, concurrency, chat, terminal, queue, auto_close, stuck_bg_task,
    worktree_gc, prompt_log, crash_guard, cron, asset_gen, meet, morning_warm, launcher_roles, agy,
    slack_conversation, toasts, setup, sessions, ui.
  - Field-by-field with deeper merges: `token_saving` (5 scalars; `auto_compact` and `bg_task_check`
    merged one more level), `notifications` (one level, plus `categories` and `category_sounds` one
    more), `slack` (each field; `activity` field-by-field), `google` (4 fields), `gmail` (6 fields;
    `retention_days` clamped 1..365, `send_delay_minutes` 0..1440), `codex` (`cost` field-by-field with
    rates clamped 0..1000; `web_search` / `reasoning_summary` enum-guarded, invalid keeps current),
    `tool_logging` (command_whitelist), `github` (labels).
  - Normalised replacement: `mcp` (whole group through `normalizeMcp`), `skills`, `plugins`
    (`normalizeExtras`), `tools`, `nav_placement`, `extensions`, `agents`, `flows`.
  - Replaced wholesale: `providers`, `launchers`, `default_launcher`, `disabled_hooks`, `custom_tabs`,
    `nav_order`, `nav_bottom`, every scalar — AND, because `updateSettings` does not list them,
    `priority`, `people`, `gemini`, `theme_colors` (a PATCH of `{priority:{scores:…}}` replaces the
    whole `priority` group on disk; the next read re-fills defaults). Preserve for conformance or fix in
    both hosts knowingly.
- **PATCH answers the merged object, not a re-normalised read** (e.g. a launcher `cmd` containing
  `--model` is returned as sent; the next GET shows it lifted).
- **The `--model` lift happens on READ**: CLI launcher with a provider that has `models`, `cmd`
  containing `--model X` (codex: `-m X`) and no `model` → `model: X`, flag stripped from `cmd`.
  `resolveLauncher` re-injects it via `applyCliModel`. Pinned by a test. *(docs/api_v2/config.md §
  The --model lift)*
- **`getSettings` writes the migrated file once when `providers` is absent**, and strips legacy
  `judge`, `auto_start`, `ire` keys from the in-memory result (so the next write drops them).
- **Legacy shapes accepted on read**: flat launchers (split into providers by credential signature,
  `ANTHROPIC_DEFAULT_*` excluded from the signature), the pre-flatten single `launcher` key, legacy
  `triggers` (→ flows), `gmail` (→ `google` client fields), `nav_moved`/`toolbox_promoted` (→
  `nav_placement`), `detect.workflow_command_patterns`, `inject_only`/`honor_auto_start_inject_only`,
  extension id `gmail` → `google`, provider `models` as `string[]`. Template providers are re-added
  when their TYPE is missing (openai-api, agy + `gemini-flash` launcher, pi + `pi` launcher); agy
  model lists lose `claude*`/`gpt*` ids and a retired model id is rewritten. A legacy twin of the
  `api-sonnet` launcher (same provider + model) is deduplicated, repointing `default_launcher` and
  waterfall members (see the `contract`/`twin` block in `lib/settings.ts`).
- **Launcher NAMES are the contract** between presets and builtin agents (`api-sonnet`).
  **`resolveOneshotLauncher` falls back to the FIRST API-typed, enabled launcher** when the named one
  is missing or CLI-typed — never to `default_launcher` (a CLI): a one-shot on a CLI launcher
  cold-boots `claude -p` and hangs past any budget. *(claude-notes § presets.ts)*
- **`resolveInteractiveLauncher` throws** when no switched-on harness can run anything ("no agent
  harness is switched on…").
- **`launcher_roles`**: one-shot roles must name API launchers, interactive roles CLI launchers; an
  unknown name is NOT corrected on read (the resolvers degrade). PATCH is per role. *(claude-notes §
  settings.ts)*
- **Waterfall launchers** *(docs/api_v2/config.md § Waterfall launchers)*:
  - An alias: carries NO provider (dropped on create/patch when `waterfall` is non-empty; not
    force-filled on read).
  - Resolved on EVERY read to the first enabled member whose seat has budget, else the LAST member.
    Nothing is written when a seat runs out (so it comes back when the window resets).
  - Seat decided by the CREDENTIAL: API types → no seat; provider env `CLAUDE_CODE_OAUTH_TOKEN` →
    seat `provider:<id>`; `ANTHROPIC_API_KEY`/`ANTHROPIC_AUTH_TOKEN` → no seat; codex/agy/pi → no
    seat; else seat `default`.
  - Exhausted = the seat was READ (`available`) and its `session` OR `weekly` bucket utilization
    ≥ **95** (not 100 — the cap engages early and the reading lags). An unread seat / no snapshot =
    ignorance, never exhaustion. Scoped weeklies are not counted.
  - One level deep: a member that is itself a waterfall is skipped.
  - Reads the usage snapshot from process memory (`globalThis.__stackboardStatusUsageSnapshot`,
    owned by google-monitoring-extensions) — inject it as a function in Go.
- **`ui` is what the CLIENT arranged, stored server-side, never read by the host**; merged one key at
  a time. **`nav_placement` values validated, keys not.** *(docs/api_v2/config.md § ui, § Navigation)*
- **`extensionEnabled(id)` is the ONE predicate every seam reads** (`!settings.extensions.disabled.includes(id)`).
  *(CLAUDE.md extensions)*
- **Settings writes are not atomic and not locked** — `updateSettings` is a read-modify-write of the
  whole file. **STRANGLER TRAP**: with TS (including background writers such as `builtin:jira-sync`)
  and Go both writing, a write can be lost. Keep ONE writer process at a time: serve settings READS
  from Go early, but leave PATCH/CRUD proxied to TS until the in-process TS writers and the PATCH side
  effects (`syncNag`, `nudgeRunMeta`) have Go owners. When Go writes, use tmp+rename (TS's
  stat-based cache still notices) and `SetEscapeHTML(false)` (prompts contain `<`, `>`, `&`).
- Go's `encoding/json` sorts map keys; TS preserves insertion order. Harmless on the wire, but the first
  Go write reorders `settings.json`; compare with a canonicalising diff, never bytes.

### Agents and flows

- **Resolved is the only useful read**; `settings.agents` holds overrides only. A stored override
  REPLACES the builtin wholesale; the `builtin` tag is re-asserted from code; `LOCKED_AGENT_FIELDS`
  re-asserted (judge: mode, system_prompt, user_template, inputs, outputs; feature launchers:
  mode/inputs/outputs ± user_template). EMPTY `system_prompt`/`kickoff_template`/`user_template` on a
  builtin override = the code default ("give me the default back"). `launcher_name` is deliberately
  NOT in that list. *(docs/api_v2/config.md § Agents)*
- Kickoff self-heal: a builtin with an empty `kickoff_template` gets the code seed.
- **Role funnel (`withRoleLauncher`)**: `launcher_role` always present (null, not absent); a builtin's
  null role self-heals to the code role; an explicit `launcher_name` wins only if it DIFFERS from the
  builtin's own; else role → `settings.launcher_roles[role]`; else `""`. *(test
  api-v2/launcher-roles)*
- **PATCH writes only the edited agent** (the old /agents page froze every builtin at today's code).
- POST: id must be free across the RESOLVED set (reusing a builtin id would silently override it).
- `normalizeAgents` self-heals: judge inputs reset when they lack `manager_addendum`; manager inputs
  reset when they lack `notification_id`, and `{id}/{type}/{title}` placeholders rewritten to
  `{notification_id}` etc.
- `normalizeFlows`: drops `pr_merged` builtin overrides; migrates legacy trigger objects to one
  `wake_task` step; resets `session_stop` steps lacking `judge_inputs`; patches missing
  `extract_transcript.remote_host` mapping; prepends the `pr_feedback_triage` step on old `pr_review`
  overrides; renames notification mapping keys; `session_ready` → `session_stopped`; a flow with no
  steps or an unknown event is dropped.
- On read, persisted agent prompts get `gh pr …` → `pr` tool rewrites (`pr_prompt_migration.mjs`),
  and a `researcher` prompt naming `finish_research_round` is blanked (falls back to the builtin).
  Applied on read only, never written back for its own sake.
- **Quirk to know**: `normalizeAgents` does not carry `check_template`, so an overridden builtin loses
  its `check_template` in the resolved read. Preserve for conformance or fix in both.

### Presets

- **Applying is a by-identity MERGE, server-side**: providers by `id` (preset wins, but a non-empty
  env key matching `/_(KEY|TOKEN)$/` the install holds is KEPT), launchers by `name`, `mcp.servers` by
  `id` (entries the preset does not name stay, in place; new ones appended); `jira`/`github` one level;
  `slack` one level with `channel_overrides` and `activity` merged a level deeper; `launcher_roles` per
  role; `priority.auto_resolve` per kind; `parent_dir` and `default_launcher` ONLY while still the
  generic default; `setup.preset = id`. Idempotent. *(claude-notes § presets.ts)*
- **Apply writes settings and nothing else** (no clone) — except that it first switches the preset's
  extensions ON, installing any not present.
- **Repo matching**: by remote slug (`owner/repo`) FIRST, then by name or by the would-be clone path.
  Uses `repoIdentities()` (no `git branch` per repo — this runs on every GET).
- **One repo per call; the clone runs inside the request** (marked `ponytail:` in TS; upgrade path is
  a background job). A given `path` is never cloned into; it must be a git checkout.
- Only the generic `standard` preset is code; team presets come from extensions (`host.preset`) —
  a Go port needs the extensions subsystem to supply them.

### Smaller routes

- **version**: always compares against the RELEASE branch (`origin/master`), never the checkout's own
  upstream; `comparable:false` is distinct from `behind:0`. In the Go repo, `<root>` and the branch
  name are the Go server's own checkout/release branch — make both constants explicit. *(docs/api_v2/version.md)*
- **setup-token**: PTY must be wide (4000 cols) so the URL is not wrapped (unwrap anyway); strip ANSI
  incl. OSC hyperlinks ending in BEL or ST; prefer an `/oauth/authorize` URL; token regex
  `sk-ant-[a-z0-9]+-[A-Za-z0-9_\-]{20,}` matched after collapsing whitespace within the region cut at
  the "Store this token"/"Use this token"/"You won't be"/"export CLAUDE_CODE_OAUTH_TOKEN" sentinel;
  write the code with `\r`, NOT a bracketed paste; reject early on `OAuth error`/`Invalid code` in
  output after the code was sent; an early token-promise rejection must not crash the server (Go: no
  leaked goroutine or panic). Sessions are memory-only, never on disk.
- **extras install**: URL must match `owner/repo` (→ `https://github.com/<s>.git`) or
  `^(https?://|git@|ssh://|git://)\S+$`, passed as argv after `--` (no option injection); directory
  name is owner+repo (bare names collide); label from `.claude-plugin/plugin.json` `name`; `warning`
  when neither that manifest nor `skills/` nor `SKILL.md` exists.
- **toolbox**: detection unchanged from legacy (both `--user-data-dir` AND `playwright`, which spares
  the `@playwright/mcp` node servers); `dry_run` exists so tests never kill the developer's browsers.
- **custom tabs**: deleting the row is the whole operation (stale `custom:{id}` nav entries are
  ignored by the client).

### The conformance-suite trap

- **In TS, a 2xx from any v2 route IS a schema assertion** — the wrapper validates every response
  against its zod schema and 500s on a miss — and the completeness gate only checks that every route
  is CALLED (*claude-notes § api_v2/; test/api-v2/completeness.test.mjs*). The Go server has no zod,
  so the suite silently loses most of its assertions. Export JSON Schema from the zod schemas
  (`z.toJSONSchema`, zod 4.4 is in use), commit it, and validate every response in a test-only
  middleware (or in the harness). Same JSON Schema can validate request bodies in Go.
- Port collision to watch: the skeleton README runs the TS host on `:8443`, which is also the LAN
  TLS proxy's default port (`port + 1`, and the test harness's `tlsPort`).

---

## 7. Node/TS dependencies → Go

| Node / TS | Used for | Go |
|---|---|---|
| `better-sqlite3` (sync, one connection) | DB | `modernc.org/sqlite` via `database/sql`; pragmas in DSN (`_pragma=busy_timeout(5000)` etc.); `*sql.Conn` for migrations. Check the bundled SQLite is ≥ 3.38 (`unixepoch()`) and ≥ 3.35 (`DROP COLUMN`). |
| `zod` | request/response validation | hand-written decode + checks per body (bodies are small); JSON Schema exported from zod for test-time validation (`github.com/santhosh-tekuri/jsonschema/v6`, test-only). |
| `node:crypto` randomBytes / createHash / timingSafeEqual / randomUUID | tokens, secrets, ids | `crypto/rand`, `crypto/sha256`, `crypto/subtle.ConstantTimeCompare`, `encoding/base64.RawURLEncoding`, `encoding/hex`; UUID → 16 random bytes formatted (stdlib) |
| `fs` writeFileSync / renameSync / statSync (ino, mtimeMs) / readdirSync / unlinkSync / lstat / readlink | settings, tokens, ledger, links | `os`, `syscall.Stat_t` (inode on unix; mtime+size on windows), `os.Lstat`, `os.Readlink` |
| `os.networkInterfaces` / `os.hostname` / `os.cpus` / `os.totalmem` / `os.userInfo` / `os.homedir` | gate, hello, activity, defaults | `net.InterfaceAddrs`, `os.Hostname`, `runtime.NumCPU`, `golang.org/x/sys/unix` (`Sysctl hw.memsize` on darwin, `Sysinfo` on linux), `os/user.Current`, `os.UserHomeDir` |
| `child_process.execFile/execFileSync` with timeout/maxBuffer | git, ps, xcrun, lsof, python3, id | `os/exec` + `context.WithTimeout`; cap output with a limited writer |
| `node-pty` | `claude setup-token` | `github.com/creack/pty` (`pty.StartWithSize`, cols 4000 rows 32) |
| `process.kill(pid, sig)` / `process.getpgrp` | ledger, toolbox, restart, bg tasks | `syscall.Kill` (negative pid = group), `syscall.Getpgrp`; on windows `os.FindProcess(...).Kill()` |
| `net` named pipe / unix socket | restart channel, daemon socket | `net.Listen("unix")`; Windows named pipes need `github.com/Microsoft/go-winio` (stdlib has none) |
| `http.createServer` emit wrap (`--import` preload) | gate | `http.Handler` middleware around the top-level handler (stdlib) |
| `globalThis` singletons, `queueMicrotask` "trust for this turn" | DB handle, settings cache, sign-in map, setup-token map | package-level vars + `sync.Mutex`; settings cache keyed by (mtime, size), re-stat per call (one syscall; no "turn" concept) |
| `structuredClone`, `JSON.stringify(x,null,2)` | defaults clone, settings file | JSON round-trip deep copy; `json.Encoder` with `SetIndent("", "  ")` + `SetEscapeHTML(false)` |
| `setTimeout` | restart flush, setup-token timeouts | `time.AfterFunc`, `context` deadlines |
| `node:path` posix/win32 | platform helpers | `path` (posix) + hand-rolled win32 join/resolve for the pure functions (`path/filepath` follows the host OS, which defeats both-branch tests) |
| Next.js routing (static beats dynamic) | `/launchers/setup-token` vs `/{name}` | stdlib `http.ServeMux` (Go 1.22 patterns: most specific wins — same result) |
| `fetch`/`URL` parsing (`new URL(...)`) | Gemini provider host check, query params | `net/url` |

---

## 8. Dependencies on other subsystems

| Subsystem | What core-data calls into / what crosses |
|---|---|
| **tasks-workspaces** | presets: `addRepo`, `setRepoColor`, `repoIdentities`, `ownerRepoFromRemote` (`lib/repos.ts`); installed-tools: `listRepos`; preset repo route returns `repos.repoSchema`. Owns rows in repo/task/folder/workspace/task_document/note/review_file. |
| **pty-terminals** | processes: `daemonPid()` (asks the daemon over its socket); activity: `terminalManager.activity()`; setup-token needs a PTY (creack/pty); daemon socket path (`platform/daemon_socket`) is consumed by the daemon. PATCH settings: `ptyManager.liveRunIds()`. Owns `aux_session`. |
| **agent-driver** | PATCH settings: `spawnSettingsChanged` (`lib/spawn_settings.ts`), `getRun`; activity: `chatManager.activity()`, `managerSession.activity()`. Every spawn path reads `resolveLauncher`/`resolveInteractiveLauncher`/`resolveOneshotLauncher`, `resolveAgents`, `getSettings`. `platform/hooks.mjs` is consumed by `lib/hooks.ts` + `hooks/post-hook.mjs` (in Go, likely a `stackboard hook` subcommand — keep PreToolUse fail-closed). Owns agent_run, user_prompt, injected_prompt, manager_*, oneshot_run, tool_call, background_task, subagent, concurrency_sample. |
| **realtime-cli-packaging** | Event bus: core-data emits `auth.requests_changed` (v2 resource `sign_in_request`). PATCH settings: `nudgeRunMeta` (`lib/cache_expiry`). Supervisors write the `host` ledger row and install the restart trigger; the CLI writes `bounce` rows, calls `/api/v2/settings`, `/setup/presets`, `/auth/tokens`, `/host/restart`, `/launchers/setup-token`, `/columns`; `build_dir.mjs` writes `build` rows. `paths.mjs`, `platform/binaries.mjs`, `platform/client_app.mjs`, `platform/restart.mjs` are consumed by the CLI and supervisors. The route kit (`internal/api`) and the strangler front (`internal/server`) are shared. |
| **github-outbound** | Rows only (task_pr, pr_snapshot, pr_comment, …). Reads settings (`github.labels`, `slack.pr_comment_*`). |
| **orchestrator-flows** | `resolveFlows`/`normalizeFlows`/`builtinFlows` live in `lib/agents.ts` (core-data) but the `/api/v2/flows` routes, flow engine and cron are theirs. Orchestrator builtin agents + kickoff templates are defined here. Owns cron_*, scheduled_message, flow_trigger_state, orchestrator_event, task_dependency. |
| **slack-jira-people** | PATCH settings: `syncNag()` (`lib/notifications.ts`). Presets merge `jira`, `slack`, `priority.auto_resolve`. `SLACK_USER_SCOPES` lives in presets. Owns notification, fcm_device, slack_*, jira_update, action_item*, priority_*, person_summary. |
| **google-monitoring-extensions** | `ownedEnabled("agents", id)`, `apiWithdrawn(pathname)`, `extensionPresets()`, `getExtension`, `installExtension`, `setExtensionEnabled` (`lib/extensions.ts`); `extensionEnabled` reads `settings.extensions.disabled`. Waterfall resolution reads the usage snapshot (`lib/usage_snapshot.ts`). `isGeminiApiProvider` ↔ the `google-ai-studio` extension. Owns gmail_*, session_cost, alert_episode, `ext_<id>_*`. |

Inbound: `getSettings()` has 88 importing files, `getDb()` ~51, `resolveAgents`/`resolveFlows` ~30,
the launcher resolvers ~14, `extensionEnabled` ~31. The Go `settings` and `db` packages must
therefore be among the first ported and expose a small, stable API.

---

## 9. Tests

Black-box over HTTP (the conformance suite proper):

| File | What it asserts |
|---|---|
| `test/api-v2/auth.test.mjs` | Gate: local passes with no token; "remote" (simulated with `x-stackboard-remote` on loopback) gets 401 in the v2 error shape; wrong token 401; terminal WebSocket upgrade from remote refused with 401 BEFORE upgrading; hello is public; pending list is NOT public; full approve flow (request → pending → approve → poll returns token ONCE → token works remotely → second poll 404); deny flow; hand-minted token works until revoked. |
| `test/api-v2/config.test.mjs` (985 lines; config parts) | GET settings validates, carries every declared top-level key, passes an unknown key through; PATCH merges `ui` one key at a time, defaults + round-trips `token_saving.auto_continue_at_usage_limit` and `claude_diff_panel`, round-trips codex/agy knobs merging, keeps an http MCP server's `oauth` block through `normalizeMcp`, merges a group instead of replacing, rejects a schema miss; launchers list/create/edit/delete, `--model` lift, 409 duplicate / 400 unknown provider; presets list with hints + active, 404 unknown preset (apply and repos); setup-token: no-action body 400, unknown session 404, cancel idempotent; agents resolved set incl. kickoff templates, kickoff edit round-trip, user agent create/delete, builtin delete 409; custom tabs CRUD with minted id, duplicate 409; extras catalog; extras install rejects a bad source; installed-tools three groups with sources; host restart `dry_run`. (The same file also covers flows, cron, scheduled, morning-warm, lan-https — other subsystems.) Restores every mutation in `after`. |
| `test/api-v2/launcher-roles.test.mjs` | Four role defaults shipped; agent launcher resolved from role; moving a role moves every agent of it; explicit pin beats role; null role on a builtin heals; no duplicate of the `api-sonnet` contract launcher; interactive roles → CLI launchers, one-shot roles → API launchers. |
| `test/waterfall-launcher.test.mjs` | HTTP: alias round-trips ordered members with no provider; provider sent with a waterfall is dropped; pinned alias resolves to first member (via task resources); member that is a waterfall is skipped. Plus in-process TS assertions (seatless api-keyed provider, comes back when the window resets, fails over only on a read bucket, weekly counts, threshold below 100, unpinned task fails over) — those need Go unit-test equivalents. |
| `test/api-v2/processes.test.mjs` | Lists this host as `self` (mode `dev`, port, pid = spawned supervisor) and its daemon as `connected` (pid, sock); prunes a dead row and deletes its file; DELETE stops a stray host via its supervisor (signalled = [sup], SIGTERM), signals an orphaned worker directly, stops a stray daemon; 409 for self host and connected daemon; 404 for a live pid not in the ledger (untouched) and an unknown kind; 400 for a non-numeric pid; activity lists the host's own tree with CPU/memory; every row is a root or hangs off a row listed above it. Writes ledger rows by hand via `processesDir({STACKBOARD_DB})`. |
| `test/api-v2/version.test.mjs`, `test/api-v2/insight.test.mjs` (version + toolbox + columns parts) | Version: exactly `{behind, upstream, comparable}`, no `available`, legacy `/api/version` 404. Toolbox: GET lists both utilities; POST each with `dry_run: true` matches GET's count and kills 0; legacy route 404. Columns used to validate column ids. |
| `test/api-v2/tasks.test.mjs` (columns part) | `GET /api/v2/columns` returns the ten columns in workflow order with the right `live` flags. |
| `test/api-v2/extensions.test.mjs` (preset parts) | An extension-contributed preset is listed while the extension is on and gone when it is off; apply switches the preset's extensions on and installs one named by path; apply is a MERGE — gateway base URL repointed but the existing `ANTHROPIC_API_KEY` kept, preset launchers added and the install's own kept, `default_launcher` follows the preset only from the generic default, preset MCP server replaces the same-id default (never a second copy), jira/slack leaves land, a named role is set and an unnamed one kept, `priority.auto_resolve` merged, a still-default `parent_dir` follows, re-apply idempotent, a user-changed `parent_dir` survives; preset `checks`/`repos` listed, apply clones nothing, a checkout links with its tint. |
| `test/queue-timeout.test.mjs`, `test/smoke.test.mjs`, `test/fixtures.test.mjs` | Use `PATCH /api/v2/settings` as setup; exercise its merge semantics indirectly. Note the restore PATCHes in config/extensions tests send `priority: {auto_resolve}` — which, per the merge table in § 6, replaces the whole `priority` group on disk (defaults re-fill on read). |
| `test/api-v2/retired-routes.test.mjs` | Retained legacy interfaces answer (incl. `/api/restart`), retired paths 404. |

Static / TS-tree tests that must be re-expressed for Go (they read TS source, not HTTP):
`test/api-v2/conventions.test.mjs`, `test/api-v2/completeness.test.mjs` (every v2 route requested by
some test — needs a Go route-table dump instead of a walk of `app/api/v2`),
`test/platform/coverage.test.mjs` (every platform resolver tested on both branches).

In-process unit tests of TS modules (port as Go table-driven tests; the TS file stays as the oracle
while TS exists): `test/platform/{binaries,client_app,daemon_socket,hooks,memory_link,mkcert,restart}.test.mjs`,
`test/bounce-ledger.test.mjs`, `test/pty-daemon-ledger.test.mjs`, `test/process-activity.test.mjs`,
`test/nav-placement.test.mjs`, `test/pr-prompt-migration.test.mjs`, `test/launcher-auth.test.mjs`
(launcher env + `resolveOneshotLauncher` fallback), `test/test-host-isolation.test.mjs` (harness).

Harness facts the Go binary must satisfy (now `conformance/host.go`, which boots the binary itself): `test/helpers/host.mjs` spawned `node scripts/dev-with-log.mjs`
with `PORT` and every `STACKBOARD_*` override, writes a starter `settings.json`
(`{"notifications":{"nag_enabled":false,"notification_sound":"silent"}}` — so `getSettings` must
normalise a near-empty file), deletes the DB (+wal/shm) before boot, and polls
`GET /api/v2/version` for readiness. Switching the harness to the Go binary is a change to that one
helper.

Missing coverage worth adding before cutover (cheap, catches real regressions): a schema-dump test
(fresh DB and an old-shape DB both converge to the same `sqlite_master`, TS vs Go); a golden corpus
for `getSettings` (a dozen settings files incl. legacy shapes → normalised GET, TS vs Go, canonical
JSON diff); a PATCH-merge table test (one case per group in § 6, so the depth of every merge is
pinned rather than inferred).

---

## 10. Proposed Go layout and port order

Fits the existing skeleton (`cmd/stackboard`, `internal/server` = strangler front + `routes()`,
`internal/api` = v2 kit). Few packages; split only where a dependency boundary is real.

```
internal/paths/       paths.go          every STACKBOARD_* override + bundle sniff (DB, settings, logs,
                                        certs, processes, auth tokens, bin, pty sock, …) — the ONLY
                                        place $HOME is read
internal/db/          db.go             Open (pragmas via DSN), Migrate (verbatim DDL, own *sql.Conn),
                      schema.go         ColdStartSweep (separate, explicit, gated by the caller)
                      migrate_test.go   fresh + legacy fixtures → sqlite_master golden
internal/settings/    doc.go            raw ordered document + typed views (providers, launchers,
                      defaults.go       roles, custom_tabs, extensions, mcp)
                      normalize.go      Get(): legacy migrations, clamps, write-back-once
                      update.go         Update(patch): the per-group merge table in § 6
                      launchers.go      resolve / oneshot / interactive / waterfall (usage snapshot
                                        injected as a func)
internal/agents/      agents.go         types, builtins, merge/resolve, role funnel, normalise
                      flows.go          builtin flows + normaliseFlows (routes stay orchestrator-flows')
                      prompts/*.md      go:embed — generated once from the TS prompt modules
internal/presets/     presets.go        standard preset, apply merge, repo states, setup repo
internal/auth/        gate.go           middleware (+ stamps x-stackboard-client / -remote on proxy)
                      tokens.go         auth-tokens.json
                      signin.go         in-memory requests (+ event emit hook)
internal/ledger/      ledger.go         register/read/prune (also used by cmd: host, daemon, bounce)
                      processes.go      list/stop (self/connected)
                      activity.go       ps parse + tree
internal/platform/    restart.go daemon_socket.go memory_link.go mkcert.go client_app.go
                      binaries.go hooks.go   — pure funcs taking goos; *_test.go asserts both branches
internal/coredata/    routes.go         Register(mux): settings, setup, launchers, agents, columns,
                                        version, host, auth, processes, installed-tools, custom-tabs,
                                        extras, toolbox — thin handlers
                      setuptoken.go extras.go installedtools.go version.go toolbox.go
```

`columns` is ten constants and one set — put it in `internal/coredata` (or wherever tasks-workspaces
keeps column ids) rather than its own package. The React-era board-layout half of `lib/columns.ts`
is not ported.

Port order inside the subsystem (each step ships behind the strangler and keeps the suite green):

1. **`paths` + `db`** (no routes). Verify: schema golden vs a DB the TS host migrated; open a copy of
   a real long-lived DB and diff `sqlite_master`. Do NOT enable `ColdStartSweep` yet.
2. **`auth` gate + token file** — replaces the skeleton's loopback-only rule; the proxy stamps
   `x-stackboard-remote`. Then `GET /auth/hello`, `GET/POST /auth/tokens`, `DELETE /auth/tokens/{id}`.
   Verify: `auth.test.mjs` gate + token cases against the Go front.
3. **Static/simple reads**: `GET /columns`, `GET /version`, `GET /extras`, `GET /installed-tools`
   (needs a read of the repo table — direct SQL is fine), `GET /toolbox` + `dry_run` kills.
4. **`settings` read path + `agents` resolve**: `GET /settings` (+`?defaults`), `GET /launchers`,
   `GET /custom-tabs[/{id}]`, `GET /agents[/{id}]`, `GET /setup/presets` (standard only until the
   extensions subsystem can supply team presets — proxy until then if any extension preset is
   installed). Verify with the golden corpus + config/launcher-roles/waterfall tests.
5. **`ledger` + `/processes`** (+ activity; `daemonPid` needs the daemon socket protocol — a tiny
   client, or proxy until pty-terminals lands). Also the `bounce` row writer for the Go CLI.
6. **`platform`** helpers as other subsystems need them, each with its both-branch test.
7. **Settings writes** — `PATCH /settings`, launchers/agents/custom-tabs CRUD, preset apply — only once
   the TS in-process settings writers and the PATCH side effects have Go owners (single writer rule,
   § 6). Then `pruneLegacySettingsFromDisk` at Go boot.
8. **`auth/requests*`** together with (or after) the v2 events stream.
9. **Process-spawning routes**: setup-token (creack/pty), extras install, preset repos,
   `POST /host/restart` (after realtime-cli-packaging decides the Go supervisor/worker model — keep
   `supervised` and `self` semantics).
10. **`ColdStartSweep`** switched on in the Go host only when it owns session lifecycle (cutover of
    pty-terminals/agent-driver).

Estimated Go for parity: ~12,500 lines (settings ~4,000 incl. defaults and legacy migrations;
agents/flows ~2,500 plus embedded prompt text; db ~1,100 mostly SQL; routes + helpers ~1,700;
platform ~750; ledger/activity ~450; auth ~400; presets ~250; Go unit/golden tests ~1,300).
