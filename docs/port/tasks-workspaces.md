# Port spec — tasks-workspaces

The board's core model: **tasks** (cards), their **workspaces** (one repo each, usually an isolated git
worktree), **repos**, **folders**, **agent runs** (the row per spawned session), the **PR↔task association**
(owned vs tracked), task **documents**, the per-task **message queue / pastebin / tool overrides**, and the
**worktree lifecycle** (provision → realign → deprovision → GC). Plus the small read surfaces that hang off
the same tables (notes, todos, states, stats, user-prompts, tool-calls).

The TypeScript host is the reference. This document is written so the port can be done without re-reading
it; where a rule is subtle the source is named so a reviewer can check it. "TS" below means the TypeScript
host in the original repo; paths are relative to that repo's root.

Conventions used throughout:

- **Seconds vs milliseconds.** Every table here stamps `unixepoch()` (SECONDS) **except `note`, which stores
  epoch MILLISECONDS** (`Date.now()`). The v2 wire is always epoch milliseconds. Conversion happens in the
  presenter, never in the schema.
- **Wire shapes are exact.** The TS route wrapper parses every response through its zod schema and ships the
  parse OUTPUT — undeclared keys are stripped, `0/1` becomes `false/true`, `optionalText` absent becomes
  `null` (key present). A Go struct must emit exactly the declared keys, never `omitempty` on a nullable
  field, and booleans as JSON booleans.
- **Error shape** is the one in `internal/api` (`{"error":{"code","message","details"?}}`; 400/401/404/409/500).

---

## 1. Files in scope

| Path (TS repo) | Lines | Role |
|---|---:|---|
| `lib/tasks.ts` | 3368 | Task CRUD + memoised board read, column moves, folders, PR association (`attachPr`, `task_pr`/`task_tracking_pr`), workflow runs, user-prompt log + injection matching, message queue, pastebin, per-task MCP/skill/plugin/tool overrides + launch signature, documents + the doc-write deny gate, verdict banner, epic label / integration branch, Jira-key adoption, workspace attach/provision/deprovision, worktree GC (done + orphan), workspace path inspection |
| `lib/runs.ts` | 622 | `agent_run` row store: create (role inheritance, carried-forward activity), status transitions, hook-stamped markers (activity, context tokens, compact/clear, bg task, pending question, cache TTL), listing/paging |
| `lib/repos.ts` | 354 | Repo registry: hydrate (`current_branch` via git), add (local or ssh), identity rewrite, delete, prune-missing-at-boot, local + remote scan, CI-ignore list, `owner/repo` slug parsing |
| `lib/git.ts` | 631 | `WORKTREES_ROOT`, path/branch derivation, all git subprocess wrappers (local or over ssh): fetch, worktree add/move/remove/prune, detached PR worktree, branch ops, local-change capture, changed files + diff text |
| `lib/repo_sync.ts` | 296 | "Sync with Remote": follow an upstream repo rename (dir, worktrees, Claude project dir, remote URL, default branch) |
| `lib/memory.ts` | 263 | Claude project-dir links: `encodeCwd`, canonical per-repo dir, worktree→canonical symlink (local + ssh), rename/migrate (needed by provisioning and repo sync) |
| `lib/platform/memory_link.mjs` | ~100 | Symlink vs Windows junction choice + 4-state link inspection |
| `lib/platform/binaries.mjs` (part) | ~40 | `worktreeSweepScript` / `localWorktreeSweep`: kill processes whose cwd is inside a worktree |
| `lib/ssh.ts` (part) | ~250 of 654 | `runRemote`, `runRemoteAsync`, `remoteExists`, `remoteHome` (cached), `remoteWorktreesRoot`, `shellQuote`, ssh ControlMaster opts, `killWorktreeProcesses`, `removeWorktreeDirs` |
| `lib/task_git.ts` | 100 | Files/Diff context: which workspace dir, which base (PR base via `gh`, else repo default) |
| `lib/columns.ts` (part) | ~60 of 259 | `COLUMN_IDS` (10 statuses), `LIVE_COLUMNS` |
| `lib/notes.ts` | 68 | Notes page store (title, body, strokes JSON) |
| `lib/stats.ts` | 426 | Stats page aggregates (8 s TTL, 32-entry LRU per "me" email) |
| `lib/concurrency.ts` | 374 | Open/working session sampling (`concurrency_sample`), working-heartbeat map |
| `lib/scheduled.ts` | 209 | Todos = `scheduled_message` rows, eligibility, minute sweep |
| `lib/tool_calls.ts` | 227 | `tool_call` log read/write, lazy prune |
| `app/api/v2/tasks/**` | 40 route files + `present.ts` (142), `[id]/shared.ts` (106), `[id]/jira.ts` (29), `[id]/slack_post.ts` (42) | Task + task-detail routes |
| `app/api/v2/runs/**` | 11 route files + `shared.ts` (176) | Run routes, `startSessionForTask`, `presentRun` |
| `app/api/v2/{repos,workspaces,folders,cards,notes,todos,states,stats,user-prompts,tool-calls}/**` | 24 route files + `workspaces/lookup.ts` | The rest of the surface |
| `app/api/v2/_sessions.ts` (part) | ~90 | `saveUploads` (multipart → `<cwd>/.stackboard-drops/`) |
| `app/api/runs/{context,model,[id]/feedback,[id]/buffer}/route.ts` | 4 files | Retained legacy machine routes (statusline hook, CLI) |
| `lib/api_v2/schemas/tasks.ts` | 970 | Wire schemas: task, workspace, detail resources, bodies |
| `lib/api_v2/schemas/runs.ts` | 293 | run, buffer, question, tool-call, bodies |
| `lib/api_v2/schemas/repos.ts` | 260 | repo, folder, workspace (strict status enum), bodies, `pathId` |
| `lib/api_v2/schemas/notes.ts` | 45 | note + stroke |
| `lib/api_v2/schemas/sessions.ts` | 452 | Shared with **pty-terminals** (terminals/chats/aux/manager). Only `uploadSchema`/`okSchema` matter here |

Total TS in scope ≈ **14,700 lines** (lib ≈ 7,900 incl. the partial modules; routes ≈ 4,300; schemas ≈ 2,000;
roughly half of all of it is comments).

**Unreferenced exports — do not port unless a caller appears:** `resyncWorktreeToBase` (git.ts),
`listWorkspaceRepos` / `normalizeScope` (task_git.ts), `getTasksByIds` (tasks.ts; also omits
`repo_ssh_host`), `launcherChangeFor` (tasks.ts; only named in comments).

---

## 2. HTTP surface

104 method handlers across 75 route files. **Auth:** every route sits behind the host token gate (loopback
needs nothing; any other client must send `Authorization: Bearer <token>`); none of these is on the gate's
PUBLIC list. The Go front is loopback-only until the gate is ported. No route here is SSE or WebSocket; live
terminal bytes ride the per-run WebSocket owned by **pty-terminals**, live resource changes ride
`GET /api/v2/events` owned by **realtime-cli-packaging**.

**Manager identity header.** `x-stackboard-manager: <digits>` marks the caller as a Manager PTY (the
`stackboard` CLI stamps it). Routes that read it: `PATCH /api/v2/tasks/{id}`, `POST …/decisions`,
`POST …/queue`, legacy `POST /api/runs/{id}/feedback`. A Manager the user has preempted is in an in-memory
"voided" set (agent-driver, `lib/manager_preempt.ts`); its writes answer **409 "manager preempted by user"**.
The check must run before any await/IO so a concurrent preempt cannot slip between check and write.

**Path ids.** Task routes: `Number(id)` must be an integer else **400** (`task id must be an integer, got
"…"`), unknown → **404** `task N not found`. Repos/folders/workspaces/notes use `pathId` = positive int, else
400 `invalid <what> id: "<raw>"`.

### 2.1 Tasks — board (`schemas/tasks.ts`)

| Route | Request → Response | Notes |
|---|---|---|
| `GET /api/v2/tasks` | `?archived=1` → `tasksSchema` | `listTasks()` (archived=0, id ASC) or the archived complement. `depends_on` from ONE `task_dependency` scan, `agent` from ONE "latest run role per task" query. |
| `POST /api/v2/tasks` | `taskCreateSchema` → `taskSchema` | Resolves the Jira "me" identity (`getMyself`, falls back to `settings.jira.email`, skipped when unset) and stamps assignee. `is_epic` → issue type `Epic`, else `parent_epic_key` → parent. Any `createTask` throw → **400**. Emits `task.changed`. Response `depends_on: []`. |
| `GET /api/v2/tasks/{id}` | → `taskSchema` | Archived tasks are still served by id. `agent` = latest run's role. |
| `PATCH /api/v2/tasks/{id}` | `taskPatchSchema` → `taskSchema` | Partial. **Order matters** (non-atomic, earlier writes stick on a later failure): title (+ await Jira mirror) → `seen` → `claude_session_id` → `parent_key` (+ await Jira) → `github_label` (must be in `settings.github.labels`, else 400) → `integration_branch` (set, then `applyFeatureBranchToCards`, then `resumeProject` — in that order) → `adopt_jira_key` (any throw → 400) → `tool_overrides` → `launcher_name` (must exist AND be interactive, else 400) → judge/manager/auto_compact modes → **`column_id` LAST**. Column move side effects in §6.6. Always emits `task.changed`. |
| `DELETE /api/v2/tasks/{id}` | → `deletedSchema` | Stops the live run first (hard, silent), then `deleteTask` (force-deprovision worktrees, `DELETE FROM task`, cascades). 404 if absent. Emits `task.deleted`. Does NOT touch Jira (next sync re-creates a Jira-tracked card). |
| `POST /api/v2/tasks/{id}/duplicate` | → `taskSchema` | New backlog task; see `duplicateTask` §6.7. Emits `task.changed` for the copy. No edges copied. |
| `POST /api/v2/tasks/{id}/dependencies` | `dependencyCreateSchema` → `dependenciesSchema` | Self-edge → 400; either endpoint missing → 404 (checked BEFORE the `INSERT OR IGNORE`). Idempotent. Emits `task.changed`. |
| `DELETE /api/v2/tasks/{id}/dependencies/{dependsOnTaskId}` | → `dependenciesSchema` | Both ids integers else 400; task must exist. Idempotent. Emits `task.changed`. |

Adjacent, same schema group, not in the assigned list: `GET /api/v2/columns` → `columnsSchema` (10 ids in
`COLUMNS` order, `live` = in `LIVE_COLUMNS`; no label/colour, no `epics` pseudo-lane). Port it with this group.

### 2.2 Tasks — detail

Many of these are **thin wrappers**: this subsystem owns path parsing, the task lookup, validation and the
presenter; the behaviour lives in the named dependency (§8). Port the wrapper when the dependency is in Go;
until then leave the route on the TS upstream.

| Route | Request → Response | Notes / owner of the behaviour |
|---|---|---|
| `GET …/files` | `gitQuery` (`repo_id?`, `base?`, `scope=branch\|working`, `path?`) → `taskFilesSchema` | `files` = `git ls-files`, `changed` = §5 diff parse. Base resolution: explicit `?base=` > the task's PR base for that repo (`gh pr view --json baseRefName`) > `repo.default_base` > `workspace.base_branch` > `"main"` — **never** the worktree cut-point by default. No workspace → 404 `a workspace on task N`. |
| `GET …/diff` | `gitQuery` → `taskDiffSchema` | Same context; unified diff verbatim; `?path=` narrows; untracked file in working scope → `diff --no-index /dev/null <file>` (local only). |
| `GET …/workspace-paths` | → `workspacePathsSchema` | Per workspace: live `git branch --show-current` + project-dir link state (`symlink_correct\|symlink_wrong\|real_dir\|missing\|no_worktree`). One ssh round trip per remote workspace. |
| `GET …/ci` | → `taskCiSchema` | Reads `pr_snapshot`/run snapshots only, never `gh` (github-outbound `buildCiStatus`). Drops runs that succeeded AND were not `workflow_dispatch`/`repository_dispatch`. Ask-review fields zeroed when the `slack` extension is off. |
| `POST …/prs` | `taskPrCreateSchema` → `taskPrsSchema` | `canonicalPrUrl` else 400; **`recordTaskPr` directly** (not `attachPr`; see §6.4). Idempotent. Emits `ci.snapshot_changed` on a new row (no `task.changed`). |
| `DELETE …/prs?url=` | → `taskPrsSchema` | `?url=` required (400). Refused (400 "not a duplicate…") unless another task also owns that url — never orphans a PR. |
| `GET / POST / DELETE …/tracking-prs` | `taskPrCreateSchema` / `?url=` → `prsSchema` (integrations group, `is_tracking: true`) | `trackPrToTask` / `untrackPrFromTask`. No sibling guard (many tasks may track one PR). Presenter `app/api/v2/prs/present.ts` (github-outbound). |
| `POST …/pr-act` | `prActRequestSchema` → `prActResultSchema` (pr_comment group) | github-outbound `performPrAction(task, "user", body)`; then if the action is a `comment` whose body matches `slack.self_review_words` AND the task OWNS the PR AND it is a draft → also `ready`. Then **awaits one `tickPrs()`** before answering (best-effort). `PrActError` → 400. |
| `GET …/pr-diff?url=` | → `prDiffSchema` | URL must be one the task owns or tracks (else 400). `gh pr diff`; on 406/"too large" falls back to the paginated files API and re-assembles headers. Cut at 400,000 chars → `truncated`. |
| `GET …/review-suggestions?url=` | → `reviewSuggestionsSchema` | Same owns-or-tracks rule. github-outbound `suggestReviewers`. |
| `POST …/reviewers` | `addReviewersSchema` → `addReviewersResultSchema` | Owns-or-tracks; dedupe/trim logins (strip `@`); `performPrAction(edit, add_reviewer)`; record `reviewer_tag`; cc matched Slack users into the review thread (best-effort). |
| `POST …/review-request` | `reviewRequestSchema` → `slackPostSchema` | slack-jira-people `askReview`; its 404/400/other → 404/400/500. |
| `POST …/review-request/cc` | `reviewCcSchema` → `slackPostSchema` | `user_id` must match `^[UW][A-Z0-9]+$` (400) — interpolated into message text. slack-jira-people `ccReview`. |
| `GET …/slack-threads` | → `taskSlackThreadsSchema` (slack group) | Linked conversations for the task's Jira key. |
| `POST …/slack-threads` | `slackThreadCreateSchema` → `slackThreadSchema` | Link must parse as a Slack archive link (400 before any network). On success backfill `slack_permalink` (only if NULL) and, for a non-`SB-` key, best-effort Jira comment. `SlackApiError` → 400, else 500. |
| `GET / POST …/jira-comments` | → `jiraCommentsSchema` / `jiraCommentCreateSchema` → `jiraCommentPostedSchema` | Local `SB-*` key → 400. Live Jira read (nothing mirrored). Post = Markdown → ADF. Jira unconfigured on post → 400. |
| `GET / POST …/ire-summary` | → `ireSummarySchema` | Epic only (400 otherwise). POST starts/joins a DETACHED job (minutes; one LLM call per child + a synthesis agent); GET polls; result lands in the epic's pastebin + `task.pastebin_changed`. |
| `POST …/ire-summary/jira-comment` | → `jiraCommentPostedSchema` | Epic + real Jira key; posts the stored pastebin; empty → 400. |
| `GET / POST …/jira-updates`, `POST …/jira-updates/{approve,cancel}` | jira_update group schemas | slack-jira-people `jira_update_queue`. POST: verbatim `{kind, body}` queues without a model call; otherwise a one-shot proposal (≤120 s). |
| `GET …/outbound` | → `outboundStatusSchema` | github-outbound `listTaskOutbound` (all four buffers for the task). |
| `POST …/github-label/backfill` | → `labelBackfillSchema` | Epic must have a label (400). URLs = deduped owned PRs of every child (`jira_parent_key = epic.jira_key`). github-outbound `ensurePrLabels`. |
| `POST …/integration-pr` | → `integrationPrSchema` | orchestrator-flows `openTaskIntegrationPr`; per-repo partial results. |
| `GET / POST …/decisions` | → `managerDecisionsSchema` / `managerDecisionCreateSchema` → `managerDecisionSchema` | Manager header → manager session id; preempt refusal; also stamps the verdict banner with the task's CURRENT column, source `manager`. |
| `GET …/queue` | → `taskQueueSchema` | `flush_fire_at` from agent-driver `pendingFlushAt`. |
| `POST …/queue` | `queueMessageSchema` → `taskQueuedSchema` | Manager message gets a fixed prefix unless it starts with `/`. `inject_only` → paste unsent into the live composer (`markInjectedPending`), else fall through to the queue. Manager-issued → `deliverKickoffNow(markKickoff:false)`; otherwise `reconcileQueueFlush`. |
| `DELETE …/queue?index=` | → `taskQueueSchema` | No index = clear all; bad index → 400; re-arms flush. |
| `POST …/queue/flush` | → `queueFlushSchema` | Empty → 400; no live run → 409; unsent composer text → 409; else deferred flush (returns the queue as accepted). |
| `GET / PUT …/pastebin` | → `taskPastebinSchema` / `pastebinWriteSchema` | PUT stores ≤100,000 chars (echoes what was kept). Emits `task.pastebin_changed`. |
| `GET / POST / DELETE …/documents` | → `taskDocumentsSchema`; POST `taskDocumentCreateSchema`; DELETE `?url=` | GET resolves missing titles once (Confluence via Jira creds, Google via Drive) and caches them in the row. POST: `canonicalDocUrl` else 400. DELETE canonicalises the url first. |
| `PATCH …/documents/{docId}` | `taskDocumentPermissionSchema` → `taskDocumentsSchema` | `read`/`write`; unknown doc → 404. |
| `POST …/documents/{docId}/copy` | → `taskDocumentCopySchema` | Confluence page → DRAFT copy; Google file → "Copy of …"; else **409** with a reason. Copy row lands `write`, `copy_of = source.id` (upsert on `(task_id,url)`). |
| `GET …/background-tasks`, `GET …/background-tasks/log?bg=`, `POST …/background-tasks/terminate` | task group schemas | agent-driver `lib/background_tasks.ts`. Log = 256 KiB tail. Terminate: `unsupported` → 400. |
| `GET …/subagents`, `GET …/subagents/transcript?agent=` | task group schemas | agent-driver `lib/subagents.ts`. `has_transcript` is a live stat. Transcript = 4 MB tail, last 400 steps. |
| `POST …/start` | `taskStartSchema` → `runSchema` | `startSessionForTask` §6.8 (shared with `POST /api/v2/runs`). |

### 2.3 Runs (`schemas/runs.ts`)

| Route | Request → Response | Notes |
|---|---|---|
| `GET /api/v2/runs` | `runsQuery` (`task_id?`, `status?`, `role?` = a `runRole` or `any`, `limit` 1..500 def 100, `cursor` = id) → `runsPageSchema` | id DESC, `WHERE id < cursor`, fetch `limit+1`; `next_cursor` = last id as string or null. Unknown role → 400. |
| `POST /api/v2/runs` | `startRunBody` (`task_id`, `resume_run_id?`) → `runSchema` | `startSessionForTask` (no prompt). |
| `GET /api/v2/runs/{id}` | → `runSchema` | Bad id → 400, missing → 404. |
| `GET /api/v2/runs/{id}/buffer` | → `runBufferSchema` | pty-terminals: `ensureSeeded` then buffer state. **Unknown run → empty buffer, not 404.** |
| `GET /api/v2/runs/{id}/question` | → `runQuestionSchema` | `agent_run.pending_question` JSON, passed through loosely (unknown fields kept). Corrupt JSON → `{question:null}`. |
| `POST /api/v2/runs/{id}/feedback` | `feedbackBody` (`text`, `submit=true`) → `{ok:true}` | Stopping → 409; `submit` → write-and-submit (Enter after echo); else plain write. No live PTY → 409. |
| `POST /api/v2/runs/{id}/resize` | `resizeBody` (1..1000 each) → `{ok:true}` | No live PTY → 409. Plain resize (no size lease). |
| `POST /api/v2/runs/{id}/stop` | `stopBody` (`hard=false`) → `{ok:true}` | Sets `auto_resume_suppressed=1` FIRST, then stop (silent). No live PTY → 409. Row flips to `killed` on PTY exit, not here. |
| `POST /api/v2/runs/{id}/restart` | → `runSchema` (the NEW run) | Restart resumes the conversation, mints a new run id; clears `auto_resume_suppressed`. No live PTY → 404. |
| `POST /api/v2/runs/{id}/launcher-swap` | `launcherSwapBody` (`stop\|compact`) → `{mode}` | Fire-and-forget (restart now, or wait-idle → `/compact` → restart). Not live → 404. |
| `POST /api/v2/runs/{id}/uploads` | multipart, ≥1 `file` part → `uploadSchema {paths}` | Not JSON. Writes to `<cwd>/.stackboard-drops/<name>` (collision → `-1`, `-2`…, `/`→`_`), appends `.stackboard-drops/` to the repo's `info/exclude` (never `.gitignore`); remote session → shipped over ssh. No live cwd → 409. |
| `POST /api/v2/runs/restart-all` | → `restartAllSchema` | Every live run restarted IN PARALLEL; per-entry error, never fails the request. |

`runSchema` = the row's declared fields only (strip `bg_task_at`, `token_saving_acted_at`, … — a test asserts
the exact field set) + derived `session_id_shared` (another live run of a DIFFERENT task with the same
`claude_session_id`), `restart_for` (spawn-settings drift, empty unless live), `session` (`cwd`,
`remote_host`, `launcher` = task's `last_launched_with`, `stopping`) or null when no PTY is bound.

### 2.4 Repos, workspaces, folders (`schemas/repos.ts`)

| Route | Request → Response | Notes |
|---|---|---|
| `GET /api/v2/repos` | → `reposSchema` | name ASC; `current_branch` = one `git branch --show-current` per LOCAL repo (null for ssh repos). |
| `POST /api/v2/repos` | `createRepoBody` (`path`, `ssh_host?`) → `repoSchema` | Idempotent on `(path, COALESCE(ssh_host,''))` → 200 either way; re-read through `getRepo` so both paths return the hydrated shape. Not a git repo → 400. |
| `POST /api/v2/repos/scan` | `scanReposBody` (`parent_dir`, `ssh_host?`) → `repoScanSchema` | Local dir must exist (400 otherwise); walk depth 4 (remote: one `find`, depth 6); skip dot-dirs and `node_modules .next dist build .cache Library`; stop descending at a `.git`. |
| `GET /api/v2/repos/{id}` | → `repoSchema` | |
| `PATCH /api/v2/repos/{id}` | `updateRepoBody` (`color?` = `#rrggbb` or null, `ci_ignore_checks?`) → `repoSchema` | Absent key = untouched; malformed colour = 400 (does NOT clear). |
| `DELETE /api/v2/repos/{id}` | → `deletedSchema` | FK `ON DELETE RESTRICT` from `workspace` → **409** "repo still has task workspaces attached". Checkout on disk untouched. |
| `GET /api/v2/repos/{id}/branches` | → `repoBranchesSchema` (`items` local, `remote_items` = `git branch -r` verbatim incl. `origin/HEAD`, `current_branch`) | ssh-aware (unlike the repo resource). |
| `POST /api/v2/repos/{id}/sync` | no body → `repoSyncSchema` | §6.10. ssh repo → 400; any throw → 400. |
| `GET /api/v2/workspaces` | `?task_id=` → `workspacesSchema` | Read via `listTasks()` → **archived tasks' workspaces are invisible**. Unknown task → 404. |
| `POST /api/v2/workspaces` | `createWorkspaceBody` → `workspaceSchema` | Task/repo must exist (404). `attachRepoToTask` (idempotent: existing row returned; `createBranch` throws → 400) → elect primary if none → **`provisionTaskWorkspaces` eagerly**; failure → 400 with the git message (row stays, status `failed`). |
| `GET /api/v2/workspaces/{id}` | → `workspaceSchema` | |
| `PATCH /api/v2/workspaces/{id}` | `{is_primary: true}` → `workspaceSchema` | Demotes the incumbent in one transaction. |
| `DELETE /api/v2/workspaces/{id}` | → `deletedSchema` | Drops the row; re-elects `workspaces[0]` as primary if needed. **Worktree on disk is NOT removed** (GC reclaims). |
| `GET / POST /api/v2/folders` | → `foldersSchema` / `createFolderBody` → `folderSchema` | `position ASC, id ASC`; create appends at `max(position)+1`. Emits `folder.changed`. |
| `GET / PATCH / DELETE /api/v2/folders/{id}` | `updateFolderBody` partial | Unknown → 404 checked BEFORE the update. Delete releases tasks (`folder_id = NULL`) in one transaction; `column_id` untouched (no Jira transition). |

Note the two workspace schemas differ: the tasks group's `workspaceSchema` has `status: string` and
`base_branch: string|null`; the repos group's has `status` ∈ `pending|created|failed|removed` and
`base_branch: string`. Both are on the wire today.

### 2.5 Cards (orchestrator blockers — behaviour is orchestrator-flows)

| Route | Request → Response | Notes |
|---|---|---|
| `POST /api/v2/cards/{id}/blockers` | `fileBlockerBody` → `blockerFiledSchema` (orchestrator group) | Not a cascade card → 409. `finishReportBlocked(card, blocker, null)` — never stops a run. |
| `PATCH /api/v2/cards/{id}/blockers/{index}` | `clearBlockerBody` → `blockerFiledSchema` | Index = position INCLUDING cleared blockers. Missing → 404, already cleared → 409. |

### 2.6 Notes, todos, states, stats, logs

| Route | Request → Response | Notes |
|---|---|---|
| `GET / POST /api/v2/notes` | → `notesSchema` / `createNoteBody` → `noteSchema` | `updated_at DESC, id DESC`. `strokes` stored as JSON text. Timestamps already ms in the table. |
| `PATCH / DELETE /api/v2/notes/{id}` | `updateNoteBody` → `noteSchema` / `deletedSchema` | Merge of present fields. 404 when missing. |
| `GET / POST /api/v2/todos` | → `todosSchema` / `createTodoBody` → `todoSchema` (insight group) | `fire_at` ms on the wire, seconds in `scheduled_message`. Eligibility `canScheduleFor` → 409 with reason "task is closed" / "epics can't be scheduled" / "task is not assigned to you". Response joins `task_title`, `session_id`. |
| `DELETE /api/v2/todos/{id}` | → `cancelledSchema` | Only a `pending` row; otherwise 404. |
| `GET /api/v2/states` | → `statesSchema` | Static catalogue of 10 automatic transitions; only `review_command` / `testing_command` carry live `settings.detect.*_patterns`. Copy the descriptions verbatim. |
| `GET /api/v2/stats` | → `statsSchema` | `getStats(settings.jira.email)`; daily keys = epoch-ms of LOCAL midnight; spans ms. |
| `GET /api/v2/stats/concurrency` | `?range=1h\|6h\|24h\|7d\|30d` (def 24h) → `concurrencySchema` | Unknown range → 400 with `details.allowed`. Lazily starts the sampler. |
| `GET /api/v2/user-prompts` | `userPromptsQuery` → `userPromptsPageSchema` (+ `total`) | Only rows with text; optional `task_id` scopes page AND total. |
| `GET /api/v2/tool-calls` | `toolCallsQuery` → `toolCallsPageSchema` (+ `total`) | **A GET that deletes**: prunes (30 days, 50k rows) before reading. |

### 2.7 Legacy machine routes (retained; not v2-shaped)

| Route | Body → Response | Notes |
|---|---|---|
| `POST /api/runs/context?run=<id>` | `{cwd?, tokens}` → always `{ok:true}` | Statusline hook. Run = `?run=` if it exists, else task by `cwd` → its live run. Writes `context_tokens` (rounded, ≥0) + `run.meta_changed` nudge. Bad JSON / non-number → `{ok:true}`. |
| `POST /api/runs/model?run=<id>` | `{cwd?, modelId?, modelName?}` → `{ok:true}` | Same routing; `maybeAdoptModelLauncher` (pty-terminals `launcher_swap`). |
| `POST /api/runs/{id}/feedback` | `{data}` → `{ok:true}` / 400 `{error}` / 409 `{error}` | RAW keystrokes. Voided Manager → 409. Marks the Manager "acted" when the header is present. Legacy error body is `{error: string}`, NOT the v2 shape. |
| `GET /api/runs/{id}/buffer` | `?format=text` → `{runId, running, text}`; else raw buffer state | Text rendering replays the stream through a headless terminal emulator (pty-terminals). Bad id → 400 `{error}`. |

---

## 3. Data

All in the shared SQLite DB (`STACKBOARD_DB`, default `~/.stackboard/db.sqlite`, WAL, `foreign_keys=ON`,
`busy_timeout=5000`). **Schema is owned by core-data** (`lib/db.ts` is authoritative); this subsystem reads
and writes the tables below and must not migrate them.

### 3.1 Tables owned (written) here

**`task`** — `id` PK AI; `title`; `description` (`''`); `column_id` (`'backlog'`; one of the 10 COLUMN_IDS);
`jira_key` UNIQUE (`SB-<n>` for local tasks); `created_at`, `updated_at` (s); `jira_assignee_account_id`,
`jira_assignee_name`, `jira_assignee_email`; `claude_session_id` (the agent's resume key — a NAME under
Claude, a UUID under other harnesses; indexed); `jira_issue_type` (`Epic` = container); `jira_parent_key`;
`jira_in_sprint` 0/1 (Jira sync writes it); `judge_enabled`, `manager_enabled`, `auto_compact_enabled`
(tri-state ints: **1 = default, 2 = on, 0 = off**, column default 1); `judge_last_column`,
`judge_last_reason`, `judge_last_at` (s), `judge_last_source` (`judge|agent|auto|manager|user`);
`first_in_progress_at`, `done_at`, `blocked_at` (s); `launcher_name`, `last_launched_with`,
`last_launched_mcp` (signature string); `auto_resume_suppressed` 0/1; `idle_closed` 0/1; `last_user_prompt`
(≤2000 chars); `queued_messages` (JSON string array, NULL when empty); `mcp_overrides` (JSON
`{id:bool}`, NULL when empty); `extra_overrides` (JSON `{skills?,plugins?,tools?}`, NULL when empty);
`slack_permalink`; `pastebin` (≤100,000 chars, NULL when empty); `github_label`, `integration_branch`
(epic-only); `archived` 0/1; `folder_id` (no FK — cleared explicitly); `orchestrator` (JSON blob owned by
orchestrator-flows); `seen_at` (s; NULL only for mirror-filed tickets). Index `idx_task_column`.

**`workspace`** — `id`; `task_id` → task CASCADE; `repo_id` → repo **RESTRICT**; `worktree_path`;
`branch_name`; `base_branch` (`'main'`); `status` (`pending|created|failed|removed`); `use_worktree` (1);
`is_primary` (0); `detached_ref` (e.g. `pull/<n>/head`, NULL normally). Unique `(task_id, repo_id)` (laid
down only when the data already satisfies it). Index `idx_workspace_task`.

**`repo`** — `id`; `name` (= basename of path); `path`; `default_base` (`'main'`); `remote_url`;
`ci_ignore_checks` (JSON array or NULL); `color`; `ssh_host` (NULL = local); `created_at`. Unique index
`idx_repo_host_path` on `(COALESCE(ssh_host,''), path)`.

**`folder`** — `id`, `name`, `color`, `position`, `created_at`.

**`agent_run`** — `id`; `task_id` CASCADE; `status` (`running|paused|completed|failed|killed`);
`started_at`, `ended_at` (s); `exit_reason`; `cost_usd`; `duration_ms`; `last_activity_at`;
`context_tokens`; `compacted_at`; `cleared_at`; `bg_task_at`; `bg_wait_since`; `token_saving_acted_at`;
`auto_compact_at`; `injected_pending_at`; `pending_question` (JSON); `queued_compact_at`; `cache_ttl`
(`5m|1h`); `role` (RunRole or NULL); `claude_session_id` (transcript id); `spawn_settings` (JSON).
Indexes on `task_id`, `started_at`. **No index on `status` or `claude_session_id`.**

**`task_pr`** (owned PRs) / **`task_tracking_pr`** (tracked PRs) — `id`, `task_id` CASCADE, `url`,
`created_at`, `UNIQUE(task_id,url)`; indexes on `task_id` and `url`.

**`task_workflow_run`** — same shape for GitHub Actions run URLs.

**`task_document`** — `id`, `task_id` CASCADE, `url` (canonical), `title` (resolved once), `permission`
(`read` default | `write`), `copy_of` → task_document SET NULL, `created_at`, `UNIQUE(task_id,url)`.

**`user_prompt`** — `id`, `task_id` CASCADE, `prompt_text` (≤2000; NULL on old rows), `created_at`
(indexed). **`injected_prompt`** — `id`, `task_id`, `source`, `prompt_text`, `created_at`, `consumed_at`.

**`task_dependency`** — PK `(task_id, depends_on_task_id)`, both CASCADE (helpers live in orchestrator-flows
but the routes are here).

**`note`** — `id`, `title`, `body`, `strokes` (JSON text `[{color,width,points[]}]`), `created_at`,
`updated_at` (**ms**).

**`scheduled_message`** (todos) — `id`, `task_id` CASCADE, `message`, `fire_at` (s), `status`
(`pending|sent|failed|cancelled`), `created_at`, `sent_at`, `error`.

**`tool_call`** (read + prune here; inserted by agent-driver's PreToolUse hook) — `id`, `created_at`,
`task_id`, `run_id`, `session`, `cwd`, `tool`, `command`.

**`concurrency_sample`** — `ts` PK (s), `count`, `working_count`; created lazily by `lib/concurrency.ts`
(the one table created outside `lib/db.ts`).

### 3.2 Tables read (owned elsewhere)

`pr_snapshot` (`url`, `state`, `merged_at`, `is_draft`, `pr_number`, `title`, …) and `pr_ask_review` —
github-outbound; `manager_decision` — agent-driver; `background_task`, `subagent` — agent-driver;
`aux_session` — pty-terminals (listed only because it cascades from `task`).

### 3.3 Settings (`STACKBOARD_SETTINGS`, settings model owned by core-data) — read only

`branch_prefix` (default = OS username stripped to `[a-z0-9]`, else `stackboard`), `worktree_gc.keep_days`
(3; `-1` disables), `prompt_log.keep_days` (30; `-1` disables), `jira.email`, `jira.host`,
`github.labels[]`, `launchers[]` (+ interactive check, default-launcher/waterfall resolution for
`launcher_resolved`), `mcp.{strict,stackboard,servers[]}` (with `enabled`, `repo_defaults{repoId:bool}`),
`skills.entries[]` / `plugins.entries[]` (`id`, `kind dir|url`, `source`, `enabled`, `repo_defaults`),
`tools.defaults{name:{enabled,repo_defaults}}`, `slack.self_review_words`, `detect.review_command_patterns`,
`detect.testing_command_patterns`, agents/flows (judge/manager gating: `session_stop`,
`manager_notifications`, `manager_session_handoff` flows), `concurrency.working_heartbeat_sec`,
`priority.reviewer_weights`. Nothing in this subsystem writes settings.

### 3.4 Files on disk

- `WORKTREES_ROOT` = `$STACKBOARD_WORKTREES` or `~/.stackboard/worktrees`; a worktree is
  `<root>/<slug(jira_key)>/<repo.name>`. Remote repos mirror it under `<remote $HOME>/.stackboard/worktrees`.
- `~/.claude/projects/<encodeCwd(repo.path)>/` (+ `memory/`) — canonical per-repo Claude project dir;
  `~/.claude/projects/<encodeCwd(worktree)>` — a symlink (Windows: junction) to it. Same layout on a remote
  host under its `$HOME`. **Always `$HOME`, not `STACKBOARD_CLAUDE_PROJECTS`** (a test asserts the link under
  the real home).
- `<cwd>/.stackboard-drops/` — uploads; `.stackboard-drops/` line appended to the repo's `info/exclude`.
- `~/.stackboard/ssh/cm-%C.sock` — ssh ControlMaster sockets (owned by the ssh layer).
- Background-task logs and subagent transcripts are READ (agent-driver resolves paths).

---

## 4. Background work

| What | Schedule | Behaviour |
|---|---|---|
| `builtin:worktree-gc` | cron `17 * * * *` | If `keep_days < 0` log "disabled" and stop. Phase 1 `gcDoneWorktrees`: tasks in `done`/`obsolete` with a non-removed workspace that has a path, `COALESCE(done_at, updated_at) < now - keep_days*86400`, and **no `agent_run` with status `running`**; oldest first; **25 per pass**; `deprovisionTaskWorkspaces(id, force=true)`; one failure never stops the pass. Phase 2 `gcOrphanWorktrees`: keep = `dirname(worktree_path)` of every non-removed workspace; for the local root and every distinct repo `ssh_host` (`ls -1` over ssh, 15 s), each child dir not in keep is an orphan; first 25 per host: kill processes, detached `rm -rf`. Logs counts and deferrals. |
| `builtin:prompt-log-gc` | cron `23 4 * * *` | `keep_days < 0` → disabled. `DELETE FROM user_prompt WHERE created_at < now - max(0,keep)*86400`, then `PRAGMA optimize`. |
| `builtin:scheduled-sweep` | cron `* * * * *` | Due `scheduled_message` rows grouped by task; mark `sent` BEFORE delivery; join messages with `\n\n`; agent-driver `wake({rule:"scheduled", autoRestartPty:true, injectOnly:false, notify:true})`; failure → `failed` + error. |
| `builtin:concurrency-sample` | cron `* * * * *` | Records open/working counts; samples older than 90 days pruned hourly. `GET …/stats/concurrency` also lazily starts the sampler. |
| Boot | once | `pruneMissingRepos()` (from the restore route): drop LOCAL repos whose `<path>/.git` vanished AND have no workspaces (warn otherwise). The `agent_run` "running → killed, stale-on-restart" sweep is core-data's cold-start migration, not here. |
| Lazy | on use | `tool_call` prune every 200 inserts and on every read; stats cache TTL 8 s (LRU 32 keyed by lower-cased email); `listTasks` memo 50 ms; `remoteHome(host)` cached for process life. |
| Detached children | fire-and-forget | `killWorktreeProcesses` (`sh -c <sweep>` or `ssh … <sweep>`), `removeWorktreeDirs` (`rm -rf` under `ionice -c3` when present), remote `git worktree remove` over ssh. Never awaited, failures swallowed. |

**Event-bus emits** (names/payloads are the contract the v2 event stream maps to resources):

| Event | Payload | Emitted by |
|---|---|---|
| `task.column_changed` | `{taskId, column, from}` | `moveTask`, only when a row changed |
| `task.changed` | `{taskId}` | create/duplicate/PATCH/dependency routes; `markTaskSeen` (first time only); document record (new row only), permission change, copy, remove (always) |
| `task.deleted` | `{taskId}` | `deleteTask` |
| `task.session_renamed` | `{taskId, sessionId}` | `setClaudeSessionId` |
| `task.judge_updated` | `{taskId, column, reason, source, at}` (all null on clear) | `recordJudgeVerdict`, `clearManagerVerdict` (only if a manager verdict existed), `clearJudgeVerdict` (only if any existed) |
| `task.queue_changed` | `{taskId, messages}` | every queue write |
| `task.pastebin_changed` | `{taskId, content}` | `setPastebin` |
| `ci.snapshot_changed` | `{taskId, kind:"pr"\|"run", url}` | `recordTaskPr` (new), `removeTaskPr` (deleted), `attachPr` tracked (new), `recordTaskWorkflowRun` (new) |
| `folder.changed` | `{}` | create, update (only if a field was sent), delete |
| `stats.dirty` | `{}` | **every** `invalidateTaskCache()` call (it calls the stats invalidator) plus PR/prompt writes |
| `scheduled.changed` | `{}` | todo writes |

Subscriptions **in** this subsystem: none. Subscribers to its events elsewhere: `task.column_changed` →
notifications (slack-jira-people/agent-driver) and orchestrator dispatch.

---

## 5. External processes and APIs

No `claude`/`codex` spawn happens here (pty-terminals). Everything below is `exec` with an argv array
(never a shell) locally, or one shell-quoted command line over ssh.

**ssh** (every remote op): `ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=10
-o ServerAliveInterval=15 -o ServerAliveCountMax=3 -o ControlMaster=auto -o
ControlPath=~/.stackboard/ssh/cm-%C.sock -o ControlPersist=300 <host> '<cmd>'`; default timeout 30 s,
16 MB stdout cap; stderr folded into the error. Remote git = `git -C <quoted path> <quoted args…>`.
`shellQuote`: `''` for empty; bare when `^[A-Za-z0-9_\-./:=@,+]+$`; else single-quoted with `'\''`.

**git** — `git -C <dir> …` (timeouts: none unless stated):

| Purpose | argv |
|---|---|
| default branch | `symbolic-ref refs/remotes/<remote>/HEAD` → strip prefix; else `rev-parse --verify main`, then `master`; else `"main"` |
| remote url | `remote get-url origin` |
| current branch | `branch --show-current` (empty → null; errors → null) |
| fetch | `fetch origin` (120 s, output ignored, best-effort) |
| worktree add, branch exists | `worktree add <path> <branch>` (300 s) |
| worktree add, new branch | `worktree add <path> -b <branch> origin/<base>` (300 s); on failure: if a valid worktree now exists → done; clear partial; if branch now exists → plain add; else `worktree add <path> -b <branch> <base>` |
| branch exists | `rev-parse --verify refs/heads/<branch>` |
| clear partial | `rm -rf <path>` then `worktree prune` |
| detached PR worktree | `fetch origin +refs/<ref>:refs/remotes/origin/<ref>` (120 s, best-effort); existing → `-C <worktree> checkout --detach -f origin/<ref>`; else `worktree add --detach <path> origin/<ref>` (300 s) |
| release branch from root | `status --porcelain` (must be empty) then `checkout <base>` |
| move | `worktree move <old> <new>`; `branch -m <old> <new>` (only if old exists and new does not) |
| remove | `worktree remove [--force] <path>` (local errors ignored; remote detached) |
| branches | `branch --format=%(refname:short)`; `branch -r --format=…`; `branch -a --format=…` (drop `HEAD`, strip `origin/`, dedupe, sort) |
| create branch in ROOT | `checkout -b <name> origin/<base>`, fallback `checkout -b <name> <base>` (this switches the user's own checkout) |
| capture local changes | `rev-parse --abbrev-ref HEAD`; `status --porcelain`; `rev-parse --verify refs/remotes/origin/<base>`; `rev-list --count origin/<base>..HEAD`; `push origin <base>`; `add -A`; `commit -m "wip: capture local changes before orchestrator spawn"` |
| diff | base ref = first of `origin/<base>`, `<base>` passing `rev-parse --verify --quiet <ref>^{commit}`; branch scope `diff --numstat <ref>...HEAD` + `diff --name-status <ref>...HEAD`; working scope same vs `HEAD` + `ls-files --others --exclude-standard`; text `diff <ref>...HEAD [-- file]` / `diff HEAD [-- file]`; untracked single file → `diff --no-index -- /dev/null <file>` (non-zero exit: take stdout) |
| file list | `ls-files` |
| uploads | `rev-parse --git-path info/exclude` |
| repo sync | `remote`; `remote get-url <r>`; `worktree repair`; `remote set-url <r> <url>`; `fetch <r> --prune`; `remote set-head <r> -a`; `checkout <detected>`; `merge --ff-only <r>/<detected>` (all 120 s) |

**sh** — process sweep (POSIX, also what runs remotely):
`WT=<q>; scan(){ if [ -d /proc ]; then for d in /proc/[0-9]*; do c=$(readlink "$d/cwd" 2>/dev/null)||continue;
case "$c" in "$WT"|"$WT"/*) echo "${d#/proc/}";; esac; done; else lsof -t -a -d cwd +D "$WT" 2>/dev/null;
fi; }; p=$(scan|tr "\n" " "); [ -n "$p" ]&&{ kill -TERM $p 2>/dev/null; sleep 2; kill -KILL $p 2>/dev/null; };
exit 0` — only when the path contains `/.stackboard/worktrees/`; no-op on Windows. Orphan removal:
`command -v ionice >/dev/null 2>&1 && exec ionice -c3 rm -rf <dirs…>; rm -rf <dirs…>` (same path guard).

**Remote shell snippets**: `mkdir -p <dir>`; `test -e <path>` (15 s); `printf %s "$HOME"`; `ls -1 <root>`
(15 s, async); `find <dir> -maxdepth 6 \( -name node_modules -o … \) -prune -o -name .git -print` (60 s);
the project-dir link script (`mkdir -p "$C/memory"`; readlink check → `ln -sfn`; migrate a real dir entry by
entry, canonical wins; `rmdir` + `ln -s`); link inspection
(`if [ -L W ]; then echo L; readlink W; elif [ -e W ]; then echo D; else echo M; fi`).

**gh** (env: inherit + `GH_TOKEN=<token for the PR/repo owner>` from github-outbound `ghTokenForOwner`, omitted
when none): `gh api repos/<owner>/<name> --jq .full_name` (20 s; follows a rename redirect);
`gh pr view <url> --json baseRefName` (15 s, 1 MB); `gh pr diff <url>` (60 s, 8 MB);
`gh api --paginate repos/<o>/<r>/pulls/<n>/files?per_page=100` (120 s, 64 MB).

**Remote APIs (through other subsystems)**: Jira REST (issue fetch for adoption, comments, column/title/parent
mirrors), Confluence (page title, draft copy) — slack-jira-people; Google Drive (file name, copy) —
google-monitoring-extensions; Slack (review threads, linking) — slack-jira-people; GitHub via `gh` —
github-outbound.

---

## 6. Invariants and traps the Go port MUST preserve

### 6.1 Worktrees root and GC

- **`WORKTREES_ROOT` is env-overridable and computed in exactly ONE place.** "a test host that resolves it
  from `$HOME` would delete every live session's checkout" — the orphan GC reconciles that root against the
  host's (empty, temp) DB, so every real worktree reads as an orphan. (claude-notes § tasks.ts/…/git.ts —
  worktrees and their GC; `test/worktrees-root.test.mjs`.)
- **Worktrees must be garbage-collected**: they once filled the disk (hundreds of GB) and every new card's
  `git worktree add` died on ENOSPC and parked itself on the user. Batch 25 per pass. (same section)
- **A failed removal still marks the row `removed`** (remote removal is fire-and-forget), so phase 2 must
  re-list the disk rather than trust the DB. (same section)
- **The orphan sweep's race assumption breaks in Go.** TS relies on provisioning writing the workspace row
  synchronously on the single event loop, so the directory listing cannot interleave with a provision. Go
  must take a lock shared by provisioning and the orphan listing (or re-check the keep-set immediately before
  each `rm`). (`gcOrphanWorktrees` comment)
- GC skips any task with an `agent_run` in status `running` (not `paused`); deprovision during GC is
  `force=true` ("a dirty finished worktree still goes").
- Every destructive helper refuses a path not containing `/.stackboard/worktrees/`. Keep that guard.

### 6.2 Provisioning (`provisionTaskWorkspaces`)

Per workspace, in order:
1. Optional `captureSource` (orchestrator spawns): commit + push the source checkout's local changes, ONLY when
   it is on the base branch; log the outcome, never throw.
2. `use_worktree = 0` → set `worktree_path = NULL, status = 'created'` (if not already) and continue.
3. If the row has a path and branch: **realign** to the key-derived path/branch (best-effort; a live session
   locking it keeps the old path this run).
4. Path = stored path ?? `worktreePathFor(key, repo.name, host)`; branch = stored ?? `branchNameFor(prefix,
   key)` = `slug(prefix)/slug(key)`.
5. **Branch already checked out in the repo root**: if not detached, no worktree exists, and `git branch
   --show-current` of the root equals the branch → try `releaseBranchFromRoot` (clean tree only); success →
   continue normally; failure → run in the repo root: `worktree_path = NULL, branch_name = branch, status =
   'created'` and continue. (claude-notes; `test/worktree-branch-in-root.test.mjs`)
6. Detached ref → `syncDetachedWorktree` on **every** provision (reviewer reads the PR's current tip), row
   `(path, NULL branch, 'created')`.
7. Otherwise create the worktree unless status is `created` AND a path is stored AND `<path>/.git` exists.
   "Trusting the status alone launched the agent into a non-existent cwd" — always verify on disk.
8. Always (re)ensure the project-dir link (remote: best-effort, warn only).
9. Any error → row `(path, branch or NULL if detached, 'failed')`, invalidate caches, **rethrow** (callers
   surface it; the workspaces route turns it into a 400).

`createWorktree` only bails early when `<path>/.git` exists; a bare dir is a leftover from an interrupted add
and is cleared (+ `worktree prune`). Over ssh a "failed" add may have actually succeeded — re-check state
before retrying. Worktree add has a 5-minute ceiling (a 30 s default once killed a big remote checkout
mid-flight, stranding a session in `$HOME`).

### 6.3 Workspace directory resolution

- **`workspaceDir(w, repoPath)` = worktree path when `use_worktree && worktree_path`, else the repo root.**
  A workspace that fell back to the root is `use_worktree = 1, worktree_path = NULL`; four readers once
  inlined the ternary differently and silently dropped that repo from the agent's `--add-dir` list. One
  function. (`workspaceDir` comment)
- `resolveTaskCwd` picks the first workspace (primary first) whose dir resolves; null → caller refuses to
  spawn rather than drop a session into `$HOME`.

### 6.4 PR association (two tables)

- **`task_pr` = OWNS (the poller drives the column off it); `task_tracking_pr` = TRACKS (the poller never
  drives it).** (claude-notes § PR↔task association is two tables)
- **`attachPr` is the one chokepoint**: canonicalise; `tracked` intent, or role `pr_review`, → insert into
  tracking only if not already owned; `owned` → insert into `task_pr` and DELETE the tracking row (promotion).
  "a url in both tables shows up twice"; "a `pr_review` run never owns". Returns true only for a new row.
- **`canonicalPrUrl`**: trim, match `^https?://github\.com/[^/\s]+/[^/\s]+/pull/\d+` case-insensitively,
  force `https:`. Everything else is null. Every writer must agree or one PR lands twice.
- Note the TS asymmetries to preserve (or fix deliberately, with a test): `POST …/prs` calls `recordTaskPr`
  directly (does not demote a tracking row); `trackPrToTask` does not check `task_pr` (a url can end up in
  both tables through the task page). `trackPrToTask` falls back to the raw url when not canonicalisable.
- `hasOpenTrackedPr` / `openPrCountByTask`: a PR with **no snapshot counts as open** (conservative).
- `DELETE …/prs` must never orphan a PR (sibling guard).

### 6.5 Documents and the doc-write gate

- **"An agent may write Confluence DRAFTS, never PUBLISH"** — `docWriteDenyReason` runs at PreToolUse on
  every tool (called by agent-driver's hooks route and by the codex/agy launchers). Port it as a pure function
  with the exact deny strings (`CONFLUENCE_DRAFT_DENY_REASON` and the "already has" message). (claude-notes §
  tasks.ts …)
- `isDocWrite`: doc-surface tool (`/atlassian|confluence|notion|google.?(?:docs|sheets|slides)/i` on the
  tool name) is a write UNLESS a word of its last `__` segment (split on non-letters and camelCase) is in
  `{get,read,list,search,find,fetch,describe,export,download,query,view,info}`; a Bash `command` is a write
  when it has `-X/--request POST|PUT|PATCH|DELETE` or `-d/--data(-raw|-binary|-urlencode)`.
- Draft detection reads the curl `--data @file` body from the session cwd. Identity is by ID (`docKeys`:
  url, `confluence:<id>`, `google:<fileId>`) because one page has two stored url forms; a grant on one row
  frees the PAGE.
- `docUrlsIn` must drop `/wiki/spaces/…` urls with no content id (a space's page list) — storing one made
  every later create "name" it and get refused.
- `canonicalDocUrl`: http(s) only; strip `?`/`#`, trailing `/`, `http:`→`https:`; Google editor urls cut at
  the doc id.
- Permission changes are a user action. The TS comment claims the shell guard refuses agent calls to
  `PATCH …/documents/{id}`, but the guard's route list (`lib/outbound_guard.ts` `HOST_WRITE_PATHS`) does not
  include it — verify before relying on it.

### 6.6 Column moves (`moveTask` + the PATCH side effects)

- `moveTask`: sets `column_id`, `updated_at`; `first_in_progress_at` only if NULL and target is
  `in_progress`; `done_at` stamped on ENTRY into done/obsolete from a non-terminal column, cleared on exit;
  **`blocked_at` re-stamped on EVERY entry into `blocked`** (a blocked→blocked re-affirm restarts the
  recheck clock), cleared on leaving; a non-terminal move clears `archived` ("a task that MOVES is a task on
  the board"). Emits only when a row changed.
- PATCH column side effects: a Manager may not set `in_testing` without a live background task (409); a
  NON-manager move **preempts** Managers on the task; a Manager move stamps the verdict (source `manager`,
  reason default "lane set by manager"); a non-manager move into `blocked` with a reason stamps it (source
  `user`); `done` stops the live run (soft, silent); Jira mirror `onColumnChange` fire-and-forget.
- The Awaiting group is THREE lanes; only `blocked` carries a reason. (claude-notes)

### 6.7 Creation, duplication, adoption, deletion

- `createTask`: dedupe repo ids preserving order (first = primary); **all `createBranch` git calls run
  BEFORE the DB transaction** (never hold the write lock across git, never orphan a branch on rollback);
  `jira_key` = given or `nextLocalKey` = `SB-<max(N)+1>` over `GLOB 'SB-[0-9]*'` computed INSIDE the
  transaction; `seen_at = unixepoch()` (only the Jira mirror leaves it NULL); workspaces inserted `pending`.
- `duplicateTask`: title = base (trailing number stripped) + next free number across ALL tasks; copies
  description, repos/use_worktree/base_branch, assignee, issue type, parent, then judge/manager/auto_compact
  modes, launcher, both override JSONs, folder. Never copies runs, sessions, worktrees, orchestrator blob,
  edges.
- `adoptJiraKey`: only from `SB-*`; target must not be `SB-*`; fetch the issue first (canonical key casing);
  an existing card with that key is ABSORBED (deleted) only if it has no `orchestrator` blob, no run, no owned
  and no tracked PR — else refuse; **move worktrees/branches BEFORE touching rows** (a refused `git worktree
  move` must leave both rows intact); delete the shell **after** the moves and **before** the key update
  (`jira_key` is UNIQUE). Remote branch names are never renamed. (`test/jira-adopt-absorb.test.mjs`)
- `deleteTask`: force-deprovision first (best-effort), then delete the row; children go by `ON DELETE
  CASCADE` — **requires `foreign_keys=ON` on every pooled connection**.
- Repo DELETE's 409 likewise depends on FK enforcement.

### 6.8 Starting a session (`startSessionForTask`)

PTY manager is the source of truth: a live PTY → revive its row if mis-swept, then **409**; a `running`
row with no PTY → mark `killed` (`stale-no-pty`) so the task is not locked out; no workspaces → 400;
provision; if the column is not in pty's `RESTORABLE_COLUMNS` → move to `in_progress` (+ Jira mirror);
clear `auto_resume_suppressed`; `resume_run_id` must belong to the task (404) and have a `claude_session_id`
(400), resuming with its role; else resume by `task.claude_session_id`, or first start with auto-title
`slug("<key> <title>")`. A `prompt` is queued ONLY after the spawn succeeded, then `deliverKickoffNow`.
**Restart never auto-resumes** — resumes are explicit actions.

### 6.9 Runs

- `createRun`: a resume inherits the previous run's `last_activity_at` and `cleared_at`; a fresh start has
  NULL activity. A role-less spawn **inherits the latest non-transient role** (transient =
  `reviewer, designer, planner, pr_reviewer, verifier, auditor`); standing roles (`keeper, meeting,
  pr_review, slack_reply, email_reply`) are re-stamped by pty.
- `setRunStatus` to a terminal status settles the task's background tasks and subagents (no Stop follows an
  exit).
- `session_id_shared`: TS caches the live-run set keyed on `total_changes():data_version`, which is
  per-connection — invalid under a Go connection pool. Compute the live set once per response instead (the
  scan is unindexed; runs pages are up to 500 rows).

### 6.10 Repo sync (`syncRepoWithRemote`)

- **"The new name is read from the remote, never typed."** Local repos only. (claude-notes § repo_sync.ts)
- Order: resolve remote (`origin` else first); identity via `gh api` (null on any failure = "no rename");
  rename dir (refuse if target exists) → `worktree repair` → rewrite remote URL keeping ssh/https form →
  move the canonical Claude project dir (merge, canonical wins) → move each task worktree (per-worktree
  best-effort; a gone worktree just has its stored path rewritten) → fetch --prune → `remote set-head -a` →
  checkout the detected default; **adopt the detected branch only once checkout succeeded** (offline
  detection guesses main/master) → ff-only merge → one `setRepoIdentity` write. Warnings collected, never
  fatal after the rename landed.

### 6.11 Prompts, queue, overrides, signature

- `recordUserPrompt`: drop `<task-notification>` and `<agent-message ` prompts entirely; write
  `last_user_prompt` (≤2000) for everything else; orchestrator kickoff = display-only; an injected prompt is
  claimed (exact text, within 5 minutes, oldest first, atomic `UPDATE … RETURNING`) and then NOT counted.
- Queue is a SET: re-queueing moves the message to the end; `prependQueuedMessages` (failed flush) puts the
  batch first and wins over duplicates. NULL column when empty.
- Tool overrides: `null` DROPS an override (different from `false`); empty maps collapse the column to NULL.
  Resolution per entry = per-task override ?? `repo_defaults[primaryRepoId]` ?? global `enabled`; extension
  tools default ON. MCP rows named after a disabled extension never launch; `colab` launches the extension's
  bridge; `playwright` and `google-docs` get extra env.
- **`mcpSignatureFor` is compared byte-for-byte with the client's own recomputation**
  (`flutter_client/lib/ui/tool_overrides.dart`): exactly `JSON.stringify` of
  `{strict, stackboard, ids[sorted], skills?[sorted], plugins?[sorted], tools_off?[sorted]}` with the optional
  keys present only when non-empty, in that key order, no whitespace. In Go use an ordered struct with
  `omitempty` slices and an encoder with `SetEscapeHTML(false)` (and trim the trailing newline); never a map.
  The signature excludes the MCP server command, so moving the built-in server from `node server.mjs` to a
  `stackboard mcp` subcommand does not invalidate anyone's prompt cache.
- `sessionDisplayName`: the stored key for Claude sessions; non-Claude harnesses store a UUID, so derive the
  title instead.

### 6.12 Caching and memo semantics

- `listTasks` is memoised for 50 ms and EVERY write calls `invalidateTaskCache()`, which also invalidates
  stats and emits `stats.dirty`. If Go keeps a memo, every write path must invalidate it; the cheap option is
  no memo plus one query with a JOIN.
- `getTask` must serve archived tasks by id even though the board list excludes them.
- Repo hydration spawns one git per local repo on every list — bound the concurrency, keep the semantics.

### 6.13 Strangler-specific

- **Writes made by Go are invisible to the TS event bus.** Until realtime is in Go, a Go `moveTask` emits
  nothing the client sees, and the TS-side subscribers (`task.column_changed` → notifications, orchestrator
  dispatch) never fire. Do not port write routes ahead of the event bus unless a bridge exists (none today:
  `app/api/internal/` has only `restore`).
- **Routes that touch the PTY manager** (runs/*, `…/start`, `…/queue*`, task DELETE, PATCH `column_id:
  done`) cannot leave TS until pty-terminals is ported; the PTY state lives in the TS process.
- TS's response validation IS the schema test ("a 2xx from a v2 route IS the schema assertion"). Go has no
  such wrapper, so a black-box suite can pass with a malformed response. Generate JSON Schema from the zod
  groups (the repo already generates Dart models from them) and validate responses in a test-mode middleware.

---

## 7. Node/TS dependencies → Go

| TS | Go |
|---|---|
| `better-sqlite3` (sync, one connection, `globalThis`-cached) | `modernc.org/sqlite` via `database/sql`; DSN pragmas `journal_mode(WAL)`, `foreign_keys(1)`, `busy_timeout(5000)`, `synchronous(NORMAL)` applied per connection |
| `db.transaction(fn)()` | `db.BeginTx` + deferred rollback |
| `INSERT … RETURNING`, `unixepoch()`, `GLOB`, `pragma_data_version` | supported by modernc (SQLite ≥ 3.35) — keep the SQL verbatim |
| `child_process.execFileSync` / `execFile` | `os/exec` with `exec.CommandContext` + `context.WithTimeout`; capture stdout/stderr separately |
| `spawn(…, {detached:true, stdio:"ignore"}).unref()` | `exec.Command` + `SysProcAttr{Setsid:true}` (POSIX), `cmd.Start()` then `go cmd.Wait()` to reap |
| `fs.*Sync` (`existsSync`, `lstatSync`, `readlinkSync`, `symlinkSync`, `renameSync`, `rmSync`) | `os.Stat`/`os.Lstat`/`os.Readlink`/`os.Symlink`/`os.Rename`/`os.RemoveAll` |
| Windows junction (`symlinkSync(…, "junction")`) | `golang.org/x/sys/windows` reparse point, or shell out `cmd /c mklink /J` behind a `runtime.GOOS` file (keep the "platform as an argument" pattern) |
| `path.posix` / `path.win32` compare | `path/filepath` + `strings.EqualFold` on Windows |
| `os.homedir()`, `os.userInfo()` | `os.UserHomeDir()`, `os/user.Current()` |
| `zod` request/response schemas | `encoding/json` structs + explicit validation; JSON Schema validation in tests via `github.com/santhosh-tekuri/jsonschema/v6` (only new dependency suggested) |
| `JSON.stringify` | `json.NewEncoder` with `SetEscapeHTML(false)`; ordered structs |
| `Request.formData()` | `r.ParseMultipartForm` / `r.MultipartReader()` |
| `URL.searchParams` | `r.URL.Query()` |
| `EventEmitter` bus | the realtime subsystem's Go bus (stdlib channels/`sync`) |
| JS `RegExp` | `regexp` (RE2, no lookaround). Every pattern in scope ports as-is except the `(?=[A-Z])` lookahead in `isDocWrite`'s word split — reimplement as a manual camelCase splitter |
| `BigInt` (Confluence tiny link) | `math/big` or `uint64` (page ids fit) + `base64.RawURLEncoding` |
| `Date.parse` of ISO strings | `time.Parse(time.RFC3339Nano, …)` |
| Local-midnight bucketing (`new Date("YYYY-MM-DDT00:00:00")`) | `time.Date(y,m,d,0,0,0,0,time.Local)` |
| ssh (`ssh` binary + ControlMaster) | keep shelling out to `ssh` (`os/exec`); do NOT switch to `x/crypto/ssh` (loses `~/.ssh/config` aliases and the shared master) |

---

## 8. Dependencies on other subsystems

| Key | What this subsystem calls / reads |
|---|---|
| **core-data** | DB handle + pragmas + schema/migrations (`lib/db.ts`), settings model (`getSettings`, `resolveLauncher`, `resolveInteractiveLauncher`, `isInteractiveLauncher`, `launcherKind`, `extensionEnabled`), agents/flows resolution (`resolveAgents`, `resolveFlows`), the v2 kit (error shape, paging), the host token gate, `lib/columns.ts` constants |
| **pty-terminals** | `ptyManager.{liveRunIdForTask, start, stop, restart, write, writeAndSubmit, resize, isRunning, isStopping, getCwd, getRemoteHost, hasPendingInput, ensureSeeded, getBufferState, liveRunIds}`, `RESTORABLE_COLUMNS`, `restartFor(spawn_settings)`, `compactAndRestart`, `maybeAdoptModelLauncher`, headless buffer→text render, `pushDroppedFiles` (remote uploads). Calls back into here: `provisionTaskWorkspaces`, `workspacesWithRepo`, `workspaceDir`, `createRun`, `setRunStatus`, `setTaskLastLaunched(_Mcp)`, `resolveTaskMcpServers`, `resolveTaskExtras`, `mcpSignatureFor`, `setClaudeSessionId`, `setIdleClosed`, `moveTask`, `recordJudgeVerdict` |
| **agent-driver** | Hooks route calls `attachPr`, `recordTaskDocument`, `docWriteDenyReason`, `isDocWrite`, `docUrlsIn`, `googleDocUrls`, `confluenceWriteUrl`, `recordUserPrompt`, `recordTaskWorkflowRun`, `getTaskByCwd`, `moveTask`, run marker setters, `setPastebin`, `clearLastUserPrompt`, `clearUserPromptsForTask`, `clearQueuedMessages`, `clearJudgeVerdict`, judge/manager gating helpers. This subsystem calls: `message_queue` (`pendingFlushAt`, `reconcileQueueFlush`, `flushQueuedMessages`, `deliverKickoffNow`), `markInjectedPending`, `managerSession.{runMeta, markActed}`, `manager_preempt` (`isVoidedManagerRequest`, `preemptManagersForUserAction`), `manager_decisions`, `background_tasks`, `subagents`, `auto_start.wake` (todos sweep), `cache_expiry.nudgeRunMeta`, `concurrency` working map, `tool_calls` insert side |
| **realtime-cli-packaging** | Event bus + `GET /api/v2/events` mapping of every event in §4; the CLI drives these routes (incl. legacy `feedback`/`buffer`) and stamps `x-stackboard-manager`; cron scheduler that runs the four builtins; boot `restore` calling `pruneMissingRepos` |
| **github-outbound** | `ghTokenForOwner`, `ownerFromGithubUrl`, `buildCiStatus`, `performPrAction`/`PrActError`, `tickPrs`, `suggestReviewers`, `recordReviewerTags`, `ensurePrLabels`, `buildSelfReviewRegex`, `listTaskOutbound` + presenter, `app/api/v2/prs/present.ts`; reads `pr_snapshot`. It calls back: `attachPr`, `canonicalPrUrl`, `listAllPrs`, `listAllTrackingPrs`, `listAllWorkflowRuns`, `listTaskPrs`, `listTrackingPrsForTask`, `epicLabelForTask`, `integrationBranchForTask`, `trackingTaskIdsByUrl`, `ciIgnoreChecksBySlug` |
| **orchestrator-flows** | `dependencyMap`, `dependenciesOf`, `addDependency`, `removeDependency`, `parseOrchestrator`, `VERIFY_MAX_ATTEMPTS`, `applyFeatureBranchToCards`, `resumeProject`, `getChildMeta`, `finishReportBlocked`, `clearCardBlocker`, `openTaskIntegrationPr`, IRE summary job. It calls back: `createTask`, `deleteTask`, `provisionTaskWorkspaces({captureSource})`, `moveTask`, queue ops, `recordTaskPr`, `hasOpenTrackedPr`, `setEpicIntegrationBranch`, `addRepo` |
| **slack-jira-people** | `getMyself`, `fetchIssue`, `onColumnChange`/`onTitleChange`/`onParentChange`, `fetchComments`, `commentAdfOnIssue`, `commentSlackLinkOnIssue`, `markdownToAdf`, `jiraSiteHost`, `fetchConfluenceTitle`, `copyConfluencePage`, `jira_update_queue`, `askReview`, `ccReview`, `parseArchiveLink`, `addThreadByLink`, `linkedConversationsForKey`. It calls back: `deprovisionTaskWorkspaces`, `moveTask`, `invalidateTaskCache`, `taskIdsByJiraKey`, `backfillTaskSlackPermalink`, `createTask` (Slack → issue) |
| **google-monitoring-extensions** | `copyDriveFile`, `fetchDriveName`, `googleDocsMcpEnv` (Gmail/Drive OAuth), `colabMcpServer`, `playwrightSharedLoginEnv` |

---

## 9. Tests (black-box over HTTP unless noted)

| File | What it asserts |
|---|---|
| `test/api-v2/tasks.test.mjs` (≈90 cases) | Board list/item schema-valid; columns/workspaces/edges carried; timestamps are ms; no presentation fields; 404/400 id handling; `GET /api/v2/columns` = 10 ids, no label/colour/epics; create local key, body validation 400, unknown repo 400; PATCH partial, column move, `seen` one-way + `seen_at` on create, bad column 400; dependencies add/idempotent/self 400/missing 404/remove; duplicate (no edges); realtime emits incl. `task.column_changed`; delete; files/diff (base = repo default not cut-point, `?base=` honoured, byte-identical to `git diff`, `?path=`, untracked in working scope, bad scope 400, no-workspace 404); queue (empty, add, order, set semantics, empty 400, index remove/bad index 400/clear, flush empty 400, flush without session 409, 404s); pastebin round trip; PRs (normalise, idempotent, non-PR 400, sibling guard, `?url=` required, un-polled CI = nulls); tracked PRs (many tasks, `is_tracking`); decisions (verdict stamp, newest first, empty 400); launcher pin/clear/unknown 400; pr-diff refusals; reviewer suggestions/learning/refusals; start (404, no repo 400, foreign resume 400/404, refused start leaves nothing queued, live session 409 via both routes); live flush incl. mid-turn and slash-command, inject-only, held behind composer text; epic surfaces (IRE idle, non-epic 400, local-key Jira 400, label backfill, integration PR 400/404); Slack writes (list, bad link 400, untracked PR 400, bad user id 400); user-prompts paging + total, bad limit 400; legacy task routes retired |
| `test/api-v2/runs.test.mjs` | Run list incl. live + historical, **exact declared field set**, ms timestamps, status/role filters, paging cursor, bad query 400; item 404/400; buffer byte-identical to legacy + offset range + unknown run → empty; question null/passthrough/corrupt → null; tool-calls paging + total; lifecycle: start, second start 409, feedback reaches the PTY, 409s, resize, upload lands under cwd, restart mints new run, launcher swap, restart-fresh on `/clear` under changed spawn settings, stop parks the session |
| `test/api-v2/repos.test.mjs` | Repo list fields, ms `created_at`, legacy retired; register/idempotent/not-a-repo 400/body validation; item 404/400; scan missing dir 400 vs empty 200; PATCH colour + CI list, partial, null clears, malformed 400; branches; **sync renames to the remote's name and fast-forwards** (offline fixture); folders round trip + blank name 400; workspaces attach/visible on task/idempotent/list+filter/item/404s; deregister blocked by workspace (409) then allowed |
| `test/api-v2/notes.test.mjs` | Round trip text + strokes; stroke without colour 400 |
| `test/api-v2/insight.test.mjs` | Stats surface, totals, by-column ids, windows/previous, daily buckets sum, ms day keys, no date strings; concurrency window/default/400/no titles; states catalogue + live patterns; todos round trip, ms↔s, blank/unknown 400, cancel twice 404, bad id 400 |
| `test/api-v2/tool-overrides-tools.test.mjs` | `tool_overrides.tools` map round trip and default |
| `test/api-v2/completeness.test.mjs`, `conventions.test.mjs` | STATIC over the TS tree (every v2 route requested by a test; docs coverage table; no presentation fields in schemas). Must be re-targeted at the Go route table or kept running against the TS docs |
| `test/task-documents.test.mjs` | PostToolUse document recording rules; manual attach/remove; every row `read`; deny on change via curl and MCP; reads allowed; publish-create denied; draft create allowed (all spellings, `--data @file`); editing own draft allowed; Google create allowed; PATCH grant/revoke frees the PAGE across spellings; 404 PATCH; copy refusals (409) |
| `test/worktree-branch-in-root.test.mjs` | Root parked on the task branch is switched back to base and the worktree owns the branch; dirty root → run in root |
| `test/pr-review-worktree.test.mjs` | `POST /api/v2/workspaces` provisions a detached worktree at `pull/1/head`, refreshes to the current tip, lays the memory symlink under `$HOME/.claude/projects` |
| `test/worktrees-root.test.mjs` | STATIC: root env override, single computation site, harness redirects it — rewrite for Go (grep the Go source) |
| `test/jira-adopt-absorb.test.mjs` | Mirrors the absorbable-shell SQL in an in-memory DB |
| `test/pr-url-record.test.mjs`, `test/last-prompt.test.mjs`, `test/blocked-lane.test.mjs`, `test/ask-user-unpark.test.mjs`, `test/sessions-visibility.test.mjs`, `test/background-tasks.test.mjs`, `test/subagents.test.mjs` | Exercise this subsystem's tables through agent-driver's hooks route (PR capture gate, last-prompt rules, blocked reason + Jira comment, answer un-parks, session visibility inputs on the wire, bg tasks, subagents) |
| `test/events-v2.test.mjs`, `test/cli-v2/cli.test.mjs`, `test/smoke.test.mjs`, `test/fixtures.test.mjs` | Event mapping of task writes; CLI goldens over these routes; boot smoke |

Harness facts that bind the port: the harness (`conformance/host.go`, once `test/helpers/host.mjs`) boots ONE throwaway host with
`STACKBOARD_DB`, `STACKBOARD_SETTINGS`, `STACKBOARD_WORKTREES`, `STACKBOARD_PTY_SOCK`, … pointed into a temp
dir; some helpers (`seed.go` `SetClaudeSessionID`, notifications) write the SQLite file directly — so the Go
host must tolerate external writers (WAL + busy timeout, and no in-memory cache that outlives a request
without invalidation).

---

## 10. Proposed Go layout and port order

```
internal/
  gitx/          git + ssh exec wrappers (local/remote), shellQuote, ControlMaster opts, remoteHome cache,
                 slugify, worktree add/move/remove/prune/detached, branch ops, diff parse, capture changes
  memlink/       encodeCwd, canonical/worktree project dirs, link/inspect/migrate/rename (local + remote),
                 symlink vs junction behind GOOS files
  repos/         repo store + hydrate, add/scan (local + remote), identity, prune-missing, CI ignore, sync
  tasks/         task store (list/get/create/duplicate/delete/move), folders, verdicts, modes, epic fields,
                 queue, pastebin, user-prompt log, overrides + signature, PR association, workflow runs,
                 documents + docwrite gate (pure), adoption
  workspaces/    attach/detach/primary, provision/realign/deprovision, workspaceDir, path inspection,
                 GC (done + orphan) with the provision/GC lock
  runs/          agent_run store + role rules + markers + listing
  boardmisc/     notes, todos (scheduled_message + sweep), stats, concurrency, tool-call reads, states catalogue
  api/v2/tasks…  HTTP handlers + presenters (one file per route group), wire structs mirroring the zod groups
```

One package per noun; no interfaces until a second implementation exists (the one candidate is "remote vs
local" in `gitx`, which is a `host string` parameter in TS and should stay one).

**Suggested order** (each step leaves the TS upstream serving everything not yet ported):

1. **Pure leaves + tests**: `slugify`, `branchNameFor`, `worktreePathFor` (local), `encodeCwd`,
   `canonicalPrUrl`, `canonicalDocUrl`, `docUrlsIn`, `googleDocUrls`, `confluenceWriteUrl`, `isDocWrite`,
   `docWriteDenyReason` (DB read only), `mcpSignatureFor` (golden-test against the client's function),
   `parseDiff`, tri-state encode/decode, `ownerRepoFromRemote`, `shellQuote`.
2. **Stores, read side**: `repos`, `tasks` (list/get/archived), `runs` (list/get), folders, notes. Port the
   read routes: `GET /api/v2/{tasks,tasks/{id},repos,repos/{id},folders,folders/{id},workspaces,
   workspaces/{id},runs,runs/{id},runs/{id}/question,notes,user-prompts,tool-calls,states,columns}` and
   `GET …/{pastebin,tracking-prs,workspace-paths,files,diff}` once `gitx` is in (files/diff also need
   github-outbound's `ghTokenForOwner` for the PR-base lookup; `…/queue` needs agent-driver's
   `pendingFlushAt`, `…/decisions` its decision store, `…/documents` the title resolvers — later).
   Add response JSON-Schema validation in tests here.
3. **`gitx` + `memlink` + `workspaces`** with the GC (as a function first; the cron hook comes with the
   scheduler). Exercise via `test/worktree-branch-in-root`, `pr-review-worktree`, `repos` sync.
4. **Write routes that need no PTY and no cross-subsystem behaviour** — only after the event bus is in Go
   (§6.13): repos POST/PATCH/DELETE/scan/sync, folders, notes, workspaces POST/PATCH/DELETE, task POST,
   duplicate, dependencies, prs/tracking-prs/documents, pastebin PUT, PATCH fields except `column_id: done`,
   `integration_branch`, `adopt_jira_key`.
5. **With pty-terminals**: `startSessionForTask` (`…/start`, `POST /api/v2/runs`), all `runs/{id}/*`,
   restart-all, task DELETE, queue routes, PATCH `column_id`, legacy `/api/runs/*`.
6. **With the owning subsystem**, the wrappers: ci/pr-act/pr-diff/reviewers/review-suggestions/outbound/
   label backfill (github-outbound); jira-*/slack-*/review-request* (slack-jira-people); integration-pr,
   ire-summary, cards blockers, `integration_branch`, `adopt_jira_key` (orchestrator-flows +
   slack-jira-people); background-tasks/subagents/decisions (agent-driver); todos sweep, stats/concurrency.
7. **Cron builtins** (`worktree-gc`, `prompt-log-gc`, `scheduled-sweep`, `concurrency-sample`) and the boot
   `pruneMissingRepos` once the scheduler and boot path are in Go.
