# Port spec: github-outbound

Everything the host does to GitHub on its own (the PR/CI poller and the Auto Start rules it arms), the one
door an agent has to a pull request (the `pr` tool), the four **review buffers** an agent's outbound writes
park in (PR comments, plus the shared read/cancel surface over Slack, Jira and Gmail), the "an agent wrote
this" badge, and the **outbound guard** that denies the direct shell paths around all of it.

Source of truth is the TypeScript host. Paths below are relative to its checkout. Line counts are as of
this spec.

---

## 1. Files in scope

| Path | Lines | Role |
|---|---:|---|
| `lib/poller.ts` | 1632 | `tickPrs` / `tickRuns`: batched `gh` GraphQL/REST fetch, `pr_snapshot`/`run_snapshot` diffing, `pr.merged`, the three Auto Start arms (`ci_failure`, `pr_review`, `branch_conflicts`), the tracked-PR snapshot pass. `startPollerOnce` starts the cron loop. |
| `lib/ci-status.ts` | 164 | `buildCiStatus(taskId)`: a task's owned PRs + workflow runs read from the snapshots (no `gh`). Backs `GET /api/v2/tasks/{id}/ci`. |
| `lib/github_labels.ts` | 115 | `applyPrLabel` (add, create-if-missing, retry once), `ensurePrLabels` (bulk backfill). Best-effort, never throws. |
| `lib/gh_accounts.ts` | 174 | Multi-account `gh`: owner → token/login map, 1 h cache, async + sync accessors. |
| `lib/pr_actions.mjs` (+ `.d.mts` 31) | 253 | PURE leaf: the PR action vocabulary, owned/tracked split, role policy (queue/direct/deny), the Bash classifier `prBashAction`, deny strings. Imported by the host, by `hooks/post-hook.mjs` (no network) and `hooks/pi-extension.mjs`. |
| `lib/pr_act.ts` | 679 | `performPrAction`: the ONE implementation of every PR action (create, direct `gh`, queue, threads, track). |
| `lib/pr_comment_queue.ts` | 742 | The PR review buffer: `pr_comment` rows, enqueue, atomic claim + post through `gh`, approve/cancel (single and per-PR), sweep, lists, `pr_comment.queue_changed`. |
| `lib/outbound_status.ts` | 200 | One UNION over the four buffer tables (+ extension buffers): per-task, all-pending, resolved history; `outboundGroupKey`; readable rendering of `edit`/`resolve`/`reply` rows. |
| `lib/agent_suffix.ts` | 39 | `withAgentSuffix(body, suffix, me)`: the send-time badge, `{me}` filling. Used by all four buffers. |
| `lib/gmail_queue.ts` | 248 | The 4th buffer: `gmail_sent` rows, enqueue, atomic claim + send, approve/cancel, sweep, `gmail.queue_changed`. |
| `lib/outbound_guard.ts` | 272 | The ONE decision for which Bash commands are direct outbound paths (PR derived from `pr_actions`, Slack default-deny, Gmail send, Jira REST write, GitHub publish, self-approve routes) + the PreToolUse deny JSON. |
| `lib/pr_search.mjs` (+ `.d.mts` 33) | 155 | `fetchInvolvingPrs`: live `gh search prs` for "involves me", relation-tagged, 60 s cache. |
| `lib/pr_review_task.ts` | 269 | The read-only reviewer lifecycle: `startPrReview`, `recheckPrReview`, `parkReviewerAfterComment`, `openPrReviewTask`, `finishReviewTasksForPr`, `settleApprovedPr`. |
| `lib/self_review.ts` | 85 | Self-LGTM detection (regex from configured words; invalidated by a later commit). |
| `lib/api_v2/schemas/pr_comment.ts` | 158 | Zod: `prCommentSchema`, queue/bulk/group shapes, `prActRequestSchema`, `prActResultSchema`. |
| `lib/api_v2/schemas/outbound.ts` | 94 | Zod: `outboundItemSchema`, collections, `outboundCancelSchema`. |
| `lib/api_v2/schemas/integrations.ts` (PR part) | ~180 | `prSchema`, `involvingPrSchema`, `githubViewerSchema` (shared file; only the PR block is ours). |
| `app/api/v2/prs/**` | 394 | 7 route files + `present.ts` (snapshot → wire presenter, shared with `tasks/{id}/tracking-prs`). |
| `app/api/v2/pr-comments/**` | 289 | 7 route files + `shared.ts` (seconds → ms). |
| `app/api/v2/outbound/**` | 198 | 4 route files + `shared.ts` (`presentOutbound`, `resolveTask`). |
| `app/api/v2/github/viewer/route.ts` | 28 | Active `gh` login. |

Total in scope: ~6 230 TS/JS lines (roughly half of it comments).

Adjacent code that is NOT in this subsystem but is half of a contract described here:
`hooks/post-hook.mjs` (the hook transport; fails CLOSED on a PR write when the host is down),
`app/api/agent-hooks/[event]/route.ts` (calls the guard in PreToolUse, `?guard=1`, and the PostToolUse
backstop attach), `mcp-servers/agent-state/server*.mjs` (tool definitions `pr`, `queue_pr_comment`,
`track_pr`, `check_outbound_status`, `cancel_outbound`, `email_post`), `lib/tasks.ts` (`attachPr`,
`canonicalPrUrl`, the PR list queries), `lib/cron.ts` (the builtins that run the poller and sweeps).

---

## 2. HTTP surface

All routes go through the v2 route wrapper (`internal/api` in Go):

- Request body parsed as JSON (empty body reads as `{}`), validated; failure → `400 invalid_request`
  `"request body failed validation"` with `details` = issue list. Non-JSON → `400 "request body is not valid JSON"`.
- The response is validated against its schema and **the validated object is what is serialised** — zod
  strips unknown keys. So the wire carries exactly the schema's keys (e.g. `pr_comment.quote` and
  `thread_id` exist in the DB and in the row object but are NOT on the wire). A response that fails its
  schema is a `500 internal`.
- Errors: `{"error":{"code","message","details"?}}`; `invalid_request`→400, `not_found`→404, `conflict`→409.
- Auth: the host token gate (loopback needs nothing; any other address needs `Authorization: Bearer <token>`).
  There is NO per-route auth. The agent-facing `?run=` routes are reachable by any local process — the
  security boundary for "agents cannot approve their own sends" is the shell guard (§6), not the route.
- No route here streams; none is SSE/WebSocket/long-poll. Several shell out to `gh` synchronously and can
  take tens of seconds (`maxDuration = 180` on the group approve).
- Timestamps on the wire are epoch **milliseconds**; the tables store **seconds**. The conversion lives in
  the presenter, never in the schema (both clients parse with the schema; `s*1000` is not idempotent).

Caller resolution used by every agent-facing route ("resolve the calling task"):
`?run=<digits>` → `agent_run` row → its `task_id`; else `cwd` (body `cwd` first, then `?cwd=`) →
`getTaskByCwd`. Unresolvable → `400 "couldn't resolve the calling task"`. The **role** is
`run.role ?? latestRunForTask(task).role ?? null` — never anything the agent passes.
(`/outbound*` resolves slightly differently: `?run=` then `?cwd=` query only, no body `cwd`.)

### `/api/v2/prs`

| Route | Request | Response | Behaviour |
|---|---|---|---|
| `GET /api/v2/prs` | — | `prsSchema` = `{items: Pr[]}` | Snapshot-only (no `gh`). Owned rows (`task_pr` ⋈ `task` ⟕ `pr_ask_review`, `ORDER BY created_at DESC, id DESC`, `is_tracking:false`) then tracked rows (`task_tracking_pr`, same order, `is_tracking:true`, ask-review null). One row per (task, url). Joined to `pr_snapshot` ⟕ `pr_checked`. |
| `POST /api/v2/prs` | — | `prsSchema` | Runs cron builtins `builtin:pr-fetch` + `builtin:ci-fetch` NOW through the cron engine (records `cron_run` rows), then answers the GET list. Network-free when nothing is pollable. |
| `GET /api/v2/prs/involving[?force=1]` | — | `involvingPrsSchema` | Live `gh search prs` (see §5), cached 60 s per process; `force=1` bypasses. Each item gets `tracking_task_id` = newest `task_tracking_pr.task_id` for the url, else null. Any `gh` failure → `{items: []}`, never 500. |
| `POST /api/v2/prs/act?run=` | `prActRequestSchema` | `prActResultSchema` `{mode: queued\|done, id?, url?, message}` | The `pr` MCP tool. `performPrAction(task, role, {...body, cwd})`. `PrActError` → 400 with its message. May run `gh` (up to 60 s). |
| `POST /api/v2/prs/track?run=` | `{cwd?, url}` | `{tracked: true, task_id, url}` | DEPRECATED (`track_pr` tool). Canonicalise url (else 400 "not a GitHub PR url (expected …): <url>"), `attachPr(task, url, "tracked", null)`. Idempotent. |
| `POST /api/v2/prs/review` | `{url}` | `taskSchema` | `startPrReview(url)` (creates task, worktree detached at `pull/<n>/head`, tracks PR, starts the `pr_review` session). Any thrown Error → 400 with its message (not a PR url; repo not configured). |
| `POST /api/v2/prs/recheck` | `{url}` | `taskSchema` | `recheckPrReview(url)`; null → `400 "no open review session on <url>"`. |

`Pr` wire fields (`prSchema`): `url, task_id, task_title, jira_key, task_column, tracked_at(ms), is_tracking,
snapshotted (snapshot row exists), checked_at (ms of MAX(pr_checked.checked_at, pr_snapshot.checked_at), null
if not snapshotted), number, title, state, is_draft (is_draft==1), author, merged_at, closed_at,
last_commit_at (ISO→ms, null if unparseable), review_decision, mergeable, merge_state_status,
checks{passed,failed,pending} (0 default), labels[{name,color|null}], reviews[{author(login|null), state, body,
submitted_at(ms)}], comments[{author, body, created_at(ms)}], ask_review{posted, slack_url, channel, asked_at(ms)}`.
JSON columns that fail to parse decode as `[]`.

### `/api/v2/pr-comments` (the PR review buffer)

| Route | Request | Response | Behaviour |
|---|---|---|---|
| `GET /api/v2/pr-comments/queue` | — | `{items: PrComment[]}` | `status='pending' ORDER BY fire_at ASC, id ASC` (NULL `fire_at` sorts FIRST in SQLite ASC). Table-absent → `[]`. |
| `GET /api/v2/pr-comments/sent` | — | `{items: PrComment[]}` | `status != 'pending' ORDER BY id DESC LIMIT 50`. |
| `POST /api/v2/pr-comments/queue/{id}/approve` | — | `PrComment` | `pathId` (positive int, else 400 "invalid queued comment id: …"); unknown → 404 "queued comment N not found"; status not pending/failed → 409 "queued comment N is already <status>". `approvePrComment` (claims + posts via `gh`). If it posted, `tickPrs()` best-effort. Answers the row as it now stands (`sent` or `failed`+error). |
| `POST /api/v2/pr-comments/queue/{id}/cancel` | — | `PrComment` | Same 404/409; `cancelPrComment`. pending or failed → cancelled. |
| `POST /api/v2/pr-comments/queue/approve` | `{pr_url}` | `{applied, failed, cancelled:0, items}` | Approve every pending+failed row on that PR in `PR_GROUP_ORDER` (§6). `tickPrs()` once if any applied. `items` = that PR's pending+failed rows afterwards. |
| `POST /api/v2/pr-comments/queue/cancel` | `{pr_url}` | `{applied:0, failed:0, cancelled, items}` | Cancel each pending+failed row on the PR. |
| `POST /api/v2/pr-comments/enqueue?run=` | `{cwd?, pr_url?, body?, path?, line?(int), side?(RIGHT\|LEFT), action?(PR_ACTIONS of the queue), approve?(bool)}` | `{queued: true, id}` | DEPRECATED alias (`queue_pr_comment`). `action = body.action ?? (approve ? "approve" : "comment")`; delegates to `performPrAction` with `urlFieldName:"pr_url"`. If the result is not `queued` → 400 `"<action>" no longer queues — call the \`pr\` tool instead: pr(action: "<action>", …)`. |

`PrComment` wire fields: `id, task_id, task_key, pr_url, body, path, line, side, action, status, fire_at(ms|null),
comment_url, error, created_at(ms)`.

### `/api/v2/outbound` (the four buffers, both ends)

| Route | Request | Response | Behaviour |
|---|---|---|---|
| `GET /api/v2/outbound?run=` | — | `{items: OutboundItem[]}` | The `check_outbound_status` tool. Calling TASK's rows (all statuses), newest first, cap 50. |
| `GET /api/v2/outbound/pending` | — | same | Every task's pending rows, newest first, **uncapped** (Approvals tab, Focus rows). |
| `GET /api/v2/outbound/history` | — | same | Every decided row (sent/cancelled/failed), newest first, cap 100. |
| `POST /api/v2/outbound/cancel?run=` | `{kind, id}` | `OutboundItem` (status forced `cancelled`) | The `cancel_outbound` tool. Find (kind,id) among PENDING rows of the calling task (uncapped read). Not found: if in the task's capped history → 409 "that <kind> row is already <status>", else 404 "<kind> row <id> on this task not found". Cancel through that buffer's own cancel fn (slack/pr_comment/jira_update/gmail/extension). Cancel returned false (raced) → 409 "that <kind> row is no longer pending". There is deliberately **no approve** twin. |

`OutboundItem` wire: `kind (slack|pr_comment|jira_update|gmail|extension), extension? (only on extension rows —
host rows OMIT the key), id, task_id, action, group_key, target, body, status, fire_at(ms|null), error,
created_at(ms)`. `group_key` = `outboundGroupKey` (§6).

### `/api/v2/github`

| Route | Response | Behaviour |
|---|---|---|
| `GET /api/v2/github/viewer` | `{login: string\|null, logins: string[]}` | `login` = `ghAccountLogins()[0] ?? null` (the ACTIVE account); `logins` = the whole roster, active first — the PRs page treats every logged-in account as you (2026-12-09). Subprocess only on a cold cache. |

### Adjacent routes (owned elsewhere, but they are thin shells over this subsystem)

- `POST /api/v2/tasks/{id}/pr-act` — `performPrAction(task, "user", body)` (role `user` ⇒ everything direct),
  then `readyAfterLgtm` (a `comment` whose body matches the self-review regex on an OWNED draft PR also runs
  `ready`), then `tickPrs()` best-effort.
- `GET /api/v2/tasks/{id}/ci` — `buildCiStatus`; hides runs that are neither agent-dispatched
  (`workflow_dispatch`/`repository_dispatch`) nor non-success; ask-review fields only when Slack is enabled.
- `GET /api/v2/tasks/{id}/outbound` — `listTaskOutbound(taskId)` presented like `/outbound`.
- `POST /api/v2/tasks/{id}/reviewers` (→ `performPrAction` `edit` + `add_reviewer`), `…/github-label/backfill`
  (→ `ensurePrLabels`), `…/pr-diff` (uses `ghTokenForOwner`), `…/prs` and `…/tracking-prs` (→ `attachPr`).
- Gmail buffer routes (google subsystem): `POST /api/v2/gmail/enqueue?run=` (the `email_post` tool — names a
  THREAD row id, recipients/subject resolved host-side), `GET /api/v2/gmail/queue`, `GET /api/v2/gmail/sent`,
  `POST /api/v2/gmail/queue/{id}/{approve,cancel}` (pending only — see §6), and
  `POST /api/v2/gmail/threads/{id}/replies {text, send_now}` (the composer: enqueue + approve in one call).
- `POST /api/agent-hooks/PreToolUse[?run=|?guard=1]` (agent-driver) — answers `preToolUseDeny(reason)` or
  `{ok:true}` using `directPostDenyReason`.

---

## 3. Data

The schema is owned by core-data (`lib/db.ts`); during the strangler the TS host runs migrations and Go must
not. Tables this subsystem reads/writes:

| Table | Access | Columns that matter |
|---|---|---|
| `pr_snapshot` | **owns** (poller writes) | `url` PK, `state`, `review_decision`, `merged_at` (ISO), `checked_at` (s), `pr_number`, `title`, `mergeable`, `merge_state_status`, `checks_passed/failed/pending`, `author`, `is_draft` (1/0/NULL), `reviews_json`, `comments_json`, `labels_json`, `last_commit_at` (ISO), `closed_at` (ISO), dedup marks `failure_notified_at` (s), `conflict_notified_at` (s), `last_review_handled_at` (ISO TEXT). |
| `pr_checked` | **owns** | `url` PK, `checked_at` (s). Moved on every fetch; `pr_snapshot` is rewritten only when content differs. |
| `run_snapshot` | **owns** | `url` PK, `status`, `conclusion`, `checked_at` (s), `name`, `workflow_name`, `created_at_iso`, `event`. |
| `pr_comment` | **owns** | `id`, `task_id` (FK SET NULL), `task_key`, `pr_url`, `body`, `path`, `line`, `side`, `action` (default `comment`), `quote`, `thread_id`, `status` (pending\|sent\|cancelled\|failed), `fire_at` (s\|NULL), `comment_url`, `error`, `created_at` (s). Index `idx_pr_comment_feed(created_at DESC)`. |
| `gmail_sent` | **owns the queue logic** (table shared with google) | `id`, `task_id`, `thread_row_id`, `thread_id` (Gmail's), `in_reply_to`, `to_addr` (header form), `subject`, `text`, `link`, `sent_message_id`, `status`, `fire_at`, `error`, `created_at`. |
| `task_pr` / `task_tracking_pr` | written ONLY via `attachPr` (tasks-workspaces) | `(task_id, url)` UNIQUE each. Owned vs tracked (§6). |
| `task_workflow_run` | read (poller); written by agent-hooks | `task_id`, `url`, `created_at`. |
| `pr_ask_review` | read (Slack owns) | `url`, `slack_url`, `channel`, `asked_at`, `ts`, `channel_id`. |
| `slack_sent`, `jira_update` | read (UNION) + cancel through their owners | see `outbound_status` SQL. |
| `task`, `agent_run`, `repo` | read | `task.column_id`, `title`, `jira_key`, `archived`, `auto_resume_suppressed`; `agent_run.role`; `repo.remote_url`, `repo.ci_ignore_checks`. |
| `cron_job`, `cron_run` | via the cron engine (POST /api/v2/prs) | — |

Settings paths read (none written by this subsystem):

- `slack.pr_comment_on_timeout` (`hold`\|`post`\|`reject`, default `hold`), `slack.pr_comment_delay_minutes`
  (default 10), `slack.pr_comment_suffix` (default `"🤖 Reviewed by {me}"`), `slack.self_review_words`
  (default `["lgtm","self-review"]`).
- `gmail.send_on_timeout` (default `hold`), `gmail.send_delay_minutes` (10), `gmail.agent_reply_suffix`;
  `google.account` (the `{me}` for mail).
- Flows via `resolvedFlow(builtin)` over `settings.flows`/builtin defaults: `ci_failure.enabled`,
  `branch_conflicts.enabled`, `pr_review.enabled`, `pr_review.conditions.minBodyChars`,
  `pr_review.conditions.botAllowlist` (empty ⇒ the code default list).
- `settings.agents[]` (the `pr_review` builtin: `system_prompt`, `check_template`, kickoff template,
  launcher, MCP ids).
- Extension switches: `extensionEnabled("slack"|"google"|"jira")` (filters buffer rows),
  `ownedEnabled("guards", dest)` (which destinations the guard still guards).
- NOT read: `settings.away` (see trap in §6).

Files on disk: none of its own. `gh` keeps its own credentials (keyring / `gh` config dir) — the host only
reads them through `gh auth token`. Env overrides honoured indirectly: `STACKBOARD_DB`, `STACKBOARD_SETTINGS`.

---

## 4. Background work

| Job / timer | Cadence | What |
|---|---|---|
| `builtin:pr-fetch` | `* * * * *` (cron engine) | `tickPrs(log)` |
| `builtin:ci-fetch` | `* * * * *` | `tickRuns(log)` |
| `builtin:pr-comment-queue-sweep` | `* * * * *` | `sweepPrCommentQueue` — no-op under `hold`; else posts/cancels due rows |
| `builtin:gmail-queue-sweep` | `* * * * *` | `sweepGmailQueue` — same policy shape |
| `warmGhAccounts()` | once at boot (`/api/internal/restore`) | Fill the gh-accounts cache so the synchronous session-spawn path can pin `GH_TOKEN`. |
| `startPollerOnce()` | once at boot | Starts the self-rescheduling cron loop (first tick 5 s after boot; `sweepCron()` returns the next delay; never `setInterval`, so a slow tick cannot overlap itself). The loop belongs to the cron engine (orchestrator-flows); it only lives in `poller.ts` for history. |
| `pr_search` cache | 60 s TTL, per process | — |
| `gh_accounts` cache | 1 h TTL, in-flight de-duplicated | — |
| `ghSelfLogins` (poller) | cached for process life on success; 60 s back-off on failure | — |

`tickPrs` order (one call):
1. `planTrackedPrs` — tracked urls not owned by any task, `needsPoll`-filtered.
2. `sweepReviewedPrItems()` (action items; one `gh pr view` per pending `review_pr` item).
3. Owned candidates = `listAllPrs()` filtered by `needsPoll` (reads only `state, closed_at` for all rows; full
   snapshot rows only for candidates, in 500-url chunks).
4. ONE `bulkFetchPrs` over slim (tracked) + full (owned) urls — grouped per gh account, one GraphQL query per
   group.
5. `applyTrackedPrs` (snapshot only + reviewer settle transitions).
6. Per owned candidate: `writePrSnapshot`, `diffPr` (`pr.merged`), `ci.snapshot_changed` on any visible change,
   accumulate the three Auto Start arms.
7. Fire in fixed priority with `claimedThisTick`: `fireMergeBlocked` → `fireCiFailures` → `fireReviewAlerts`.

Event-bus emits (payloads are the contract with flow_engine, notifications and the v2 event mapper):

| Event | Payload | Emitted by | v2 frame |
|---|---|---|---|
| `ci.snapshot_changed` | `{taskId, kind: "pr"\|"run", url}` | poller, `attachPr`/`recordTaskPr` | task frame; kind `pr` ALSO `{resource:"pr", id:url}` |
| `pr.merged` | `{url, taskId, mergedAt, title}` | `diffPr` | `{resource:"pr", id:url}` |
| `ci.failed_on_pr` | `{runUrl, workflowName, taskId, prUrl, prTitle, jiraKey}` | `fireCiFailures` | `pr` frame |
| `pr.review_received` | `{taskId, prUrl, prTitle, jiraKey, feedback, reviewers, handledThrough}` | `fireReviewAlerts` | `pr` frame |
| `pr.merge_blocked` | `{taskId, prUrl, prTitle, jiraKey, reason: "conflicts"\|"behind"}` | `fireMergeBlocked` | `pr` frame |
| `pr_comment.queue_changed` | `{pending: count}` | every pr_comment state change | whole `pr_comment_queue` |
| `gmail.queue_changed` | `{pending: count}` | every gmail_sent state change | whole `gmail_queue` |

Subscriptions: none inside this subsystem. Consumers elsewhere: `flow_engine` (`ci.failed_on_pr`,
`pr.review_received` → runs the flow; on successful delivery calls back `markPrLastReviewHandled(prUrl,
handledThrough)`), `built_in_transitions` (`pr.merged` → card transition), notifications (`pr.merged` bell,
suppressed by `noteMergedHere`).

---

## 5. External processes and APIs

Every GitHub touch is the `gh` CLI (`execFile`, no shell). No direct HTTPS to GitHub. "GH_TOKEN" below means
`env = os.Environ() + GH_TOKEN=<token>` **only when** `ghTokenForOwner(owner)` returns non-null (i.e. the repo
owner is claimed by a NON-active account); otherwise the inherited env (plain `gh`, active account).

### gh accounts (`gh_accounts.ts`, 15 s timeout, 4 MB)

1. `gh api user --jq .login` → active login (failure tolerated).
2. `gh auth status` → read stdout+stderr from success OR failure; logins = unique matches of `account (\S+)`.
3. Order: active first, then the rest. For each login: `gh auth token --user <login>` (skip on failure/empty);
   `GH_TOKEN=<token> gh api user/orgs --paginate --jq .[].login` (failure tolerated).
4. Each account claims its own login + its orgs (lowercased), first claim wins (so the active account wins).

### Poller (`poller.ts`, 20 s timeout, 16 MB)

- PRs: `gh api graphql -f "query=query { pr0: repository(owner: \"o\", name: \"r\") { pullRequest(number: N) { <FIELDS> } } pr1: … }"`
  (owner/name are JSON-quoted literals; aliases `pr<i>`), one call per token group. FULL vs SLIM field sets:

  ```graphql
  # FULL (owned)
  number state title mergedAt closedAt reviewDecision mergeable mergeStateStatus isDraft
  author { login }
  labels(first: 20) { nodes { name color } }
  reviews(first: 50) { nodes { author { __typename login } state body submittedAt } }
  comments(first: 50) { nodes { author { __typename login } body createdAt } }
  reviewThreads(first: 50) { nodes { comments(first: 20) { nodes { author { __typename login } body path createdAt } } } }
  commits(last: 1) { nodes { commit { committedDate statusCheckRollup { contexts(first: 100) { nodes {
    __typename ... on CheckRun { name status conclusion } ... on StatusContext { context state } } } } } } }
  # SLIM (tracked)
  number state title mergedAt closedAt reviewDecision isDraft
  author { login }
  labels(first: 20) { nodes { name color } }
  commits(last: 1) { nodes { commit { committedDate } } }
  ```
  Any error (exit, timeout, bad JSON, no `data`) ⇒ that group returns nothing (silently).
- Runs: `gh api -X GET /repos/<o>/<r>/actions/runs -f created=>=<sinceISO> -F per_page=100 --jq '[.workflow_runs[] | {id, status, conclusion, name, event, created_at}]'`
  with GH_TOKEN for owner; one per repo, repos in parallel. `name` fills both `name` and `workflowName`.
- Self logins fallback: `gh api user --jq .login`.
- Indirectly (action items): `gh pr view <url> --json state,reviews` (15 s, GH_TOKEN).

### `pr` tool direct actions (`pr_act.ts`, 60 s timeout, 4 MB, GH_TOKEN by the PR's owner)

| Action | argv |
|---|---|
| create | `gh pr create --title T --body B [--base X] [--head Y] [--draft]`, **cwd = `createDir`**, GH_TOKEN by owner of the chosen repo's `remote_url`. URL = first match of `https?://github\.com/\S+/pull/\d+` in stdout, canonicalised. |
| comment | `gh pr comment <url> --body B` (top-level only) |
| approve | `gh pr review <url> --approve [--body B]` |
| request_changes | `gh pr review <url> --request-changes --body B` |
| edit | `gh pr edit <url> [--title T] [--body B] [--base X] [--add-label L] [--add-reviewer a,b]` |
| ready / draft / reopen | `gh pr ready <url>` / `gh pr ready <url> --undo` / `gh pr reopen <url>` |
| merge | `gh pr merge <url> --squash\|--merge\|--rebase` (default squash) |
| close | `gh pr close <url>` |
| threads (read) | `gh api graphql -f query=<Q> -F owner=o -F repo=r -F number=n` where Q reads `repository.pullRequest.reviewThreads(first:100){ nodes{ id isResolved isOutdated path line comments(first:1){ nodes{ author{ login } body } } } }` |

Epic side effects of a NEW create (fire-and-forget): `applyPrLabel` (below) and `retargetChildPr`
(orchestrator: ensures the epic branch with `git`, then `gh pr edit <url> --base <epic-branch>`, 15 s, **no
GH_TOKEN**).

### Queue sender (`pr_comment_queue.ts` `postPrComment`, **no timeout set**, default 1 MB buffer, GH_TOKEN by PR owner)

| Row action | argv |
|---|---|
| approve / request_changes | `gh api repos/o/r/pulls/n/reviews -f event=APPROVE\|REQUEST_CHANGES -f body=<badged> --jq .html_url` |
| reply | `gh api graphql -f 'query=mutation($id:ID!,$body:String!){ addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$id,body:$body}){ comment{ url } } }' -f id=<thread_id> -f body=<badged> --jq .data.addPullRequestReviewThreadReply.comment.url` |
| resolve | `gh api graphql -f 'query=mutation($id:ID!){ resolveReviewThread(input:{threadId:$id}){ thread{ isResolved } } }' -F id=<body trimmed>` |
| edit | `gh pr edit <url>` + flags from `editFields(body)` (as above) |
| ready / draft / reopen | `gh pr ready <url>` / `gh pr ready <url> --undo` / `gh pr reopen <url>` |
| close | `gh pr close <url> [--comment <body>]` |
| merge | `gh pr merge <url> --squash [--body <body>]` (always squash) |
| comment, top-level | `gh pr comment <url> --body <badged>` (stdout = comment url) |
| comment, inline | `gh pr view <url> --json headRefOid -q .headRefOid` → `gh api repos/o/r/pulls/n/comments -f body=<badged> -f commit_id=<sha> -f path=<path> -F line=<line> -f side=<side\|RIGHT> --jq .html_url`; on stderr containing `(HTTP 422)` → `gh pr comment <url> --body "On \`<path>:<line>\` (not in this PR's diff):\n\n<badged>"` |

`-f` (raw string) is deliberate for every body (a leading `@` must not become a file reference); `-F` only for
numbers and the resolve id.

### Labels (`github_labels.ts`, 15/20 s, GH_TOKEN by owner)

`gh pr edit <url> --add-label L`; on failure `gh label create L --repo o/r` (error swallowed) then retry the
add once. Backfill: `gh pr list --repo o/r --label L --state all --json url --limit 500` per repo (parallel),
then add only the missing.

### Involving (`pr_search.mjs`, 20 s, 8/4 MB, active account only — no GH_TOKEN)

`gh api user/teams --paginate --jq '.[] | "\(.organization.login)/\(.slug)"'`, then in parallel
`gh search prs <q> --state=open --json url,number,title,author,repository,isDraft,state,createdAt,updatedAt,labels --limit 100`
for `--author=@me`, `user-review-requested:@me` (NOT `--review-requested`, which includes team requests),
and `team-review-requested:<org/team>` per team. Each failure → `[]`.

### Other

- Gmail: `sendGmailReply` (google subsystem) → Gmail API `POST …/gmail/v1/users/me/messages/send`
  `{raw: base64url(MIME), threadId}` with the user's OAuth token. The only remote API besides GitHub.
- No `claude`, `git`, `ssh` spawned directly by this subsystem, except: `createDir` calls `listBranches(dir,
  ssh_host)` (tasks-workspaces; local `git` or over SSH for a remote repo); `startPrReview`/`recheckPrReview`
  start/wake a `claude` session through the PTY manager.

---

## 6. Invariants and traps the Go port MUST preserve

### The PR door (`pr_actions` + `pr_act`) — notes § "`pr_actions.mjs` + `pr_act.ts` — the `pr` tool"

- **One table, everything derived.** `PR_ACTIONS` = `create, edit, ready, draft, reopen, merge, close, comment,
  reply, approve, request_changes, track, threads, resolve`. The Bash deny is `prBashAction(cmd) != nil` — never
  a second list. A test asserts the deny set EQUALS the action set (minus `track`/`threads`, which have no shell
  spelling). The two drifted once and a merge ran free in Bash while being "queueable".
- **Owned vs tracked**: `create, edit, ready, draft, reopen, merge, close` ⇒ `owned` (`task_pr`, poller drives
  the column); everything else ⇒ `tracked`. `threads` attaches NOTHING (a listing is not a claim).
- **Policy matrix** `prActionPolicy(action, role)`:
  unknown → deny; `track`/`threads` → direct for every role; role `user` → direct for all;
  `pr_review` → `comment`/`reply`/`approve` queue, everything else deny;
  `pr_reviewer` → `create` deny, owning actions except `close` direct, rest queue;
  any other role (incl. null) → `create` direct, everything else queue.
- **Attachment is a PRECONDITION, not an observation.** Queue path: `attachPr` BEFORE the row is written.
  Direct path: attach right after `gh` succeeds, in the same request. Create: attach before answering; a
  create whose stdout has no PR url is an ERROR (never report a success the board has no record of). Root
  cause recorded: a PR created during a host restart was attached to nothing because the only writer was a
  fire-and-forget PostToolUse curl.
- **`attachPr` is the single writer** of `task_pr`/`task_tracking_pr`: canonicalise (`https://github.com/o/r/pull/N`,
  `http→https`, strip any suffix); a url is never in both tables for one task; owned PROMOTES (deletes the
  tracking row); a `pr_review` role NEVER owns (forced to tracked). Returns "row newly added" — create's
  one-shot side effects (label, retarget, `launchReviewer`) key off it. (notes § "PR↔task association is two tables")
- **Target resolution** (`resolveTargetUrl`): a named url must canonicalise; if the task TRACKS anything and
  the url is neither tracked nor owned and action ≠ `track` → refuse ("this task reviews X — it can't target
  another PR"). A task that only OWNS PRs may name an unrelated url (the redirect guard keys on tracked). No url
  ⇒ newest owned, else newest tracked, else error naming the field (`url`, or `pr_url` via the legacy alias).
- **`createDir`**: `repo` (name case-insensitive, or path, or worktree dir) must be one of the task's repos;
  else a `head` that exactly ONE checkout has as a branch; else `cwd`; else error. The MCP server's cwd never
  moves, so trusting cwd opened PRs in the wrong repo (nine refusals in one incident).
- **Threads**: `reply`/`resolve` require `thread`, verified against THIS PR's threads first (a node id names no
  repo — without the check an agent could resolve any thread in the org). `resolve` on an already-resolved
  thread is refused; `reply` to one is allowed. The row's `path`/`line`/`quote` come off the thread, never the
  agent. `quote` = `"@<author>: <body>"` (or just body if no author). `side` = RIGHT iff path.
- `reply` and `resolve` use GraphQL **because no REST spelling takes a thread id**; they are the only two
  GraphQL mutations `prBashAction` classifies (`(un)?resolveReviewThread`, `addPullRequestReviewThreadReply`).
  Every other `gh api graphql … mutation` hits the final GitHub-publish deny.
- Queued `edit` stores **JSON** in `body` (`{title?, body?, base?, add_label?, add_reviewer?}`), `resolve`
  stores the **thread id** in `body`. Readers render them (§ outbound); the sender parses them.
- `edit` with nothing to change is refused at queue time AND at send time (row can sit pending for days).
- After a direct `approve`: `settleApprovedPr(url)`; after a direct `merge`: `noteMergedHere(url)` (suppresses
  the duplicate "PR Merged" bell). Same after a queued row actually posts.
- Error messages from `PrActError` are returned to the agent verbatim — keep the wording (tests regex parts).
- The deprecated aliases (`queue_pr_comment`, `track_pr`) must keep working: an MCP client fetches its tool list
  once per session.

### The review buffer (`pr_comment_queue`) — notes § "`pr_comment_queue.ts`"

- **Rows are typed by what they DO** (`action`). Queueable set: `comment, reply, approve, request_changes, close,
  merge, resolve, edit, ready, draft, reopen`.
- Shape rules (`prActionShapeError`): comment/reply need a body; resolve needs a body (the id); everything else
  must have NO path; `request_changes` needs a body; `edit` needs ≥1 usable field. Inline needs BOTH path and
  line. `side` = LEFT only if explicitly LEFT, else RIGHT when inline, else null.
- **`fire_at`**: `hold` ⇒ NULL (approval-only; sweep skips; UI says "awaiting approval"). `post`/`reject` ⇒
  `now + max(0, round(delay*60))` seconds, delay = setting if finite else 10.
- **Atomic claim**: `UPDATE pr_comment SET status='sent', error=NULL WHERE id=? AND status IN ('pending','failed')`;
  0 changes ⇒ someone else has it, return false. Then post. Success ⇒ store `comment_url` and the BADGED body
  (or the relocated body). Failure ⇒ `status='failed', error=<stderr|message, trimmed, ≤500 chars>`. Emit
  `pr_comment.queue_changed` either way. A `failed` row may be re-approved (the retry) or cancelled.
- Trap: the row reads `sent` while `gh` runs; a crash mid-post leaves `sent` with no `comment_url`. Preserve
  (the claim-first order is what prevents double posts).
- **Badge at SEND time, never queue time** (`prBadgedBody`): only prose actions (`comment, reply, approve,
  request_changes`) are badged; `close`/`merge` bodies (close comment / squash message), `resolve` (id) and
  `edit` (JSON) stay bare. `{me}` = `@<ghLoginForOwner(owner)>` (only looked up if the suffix contains `{me}`).
- **Inline 422 relocation**: a GitHub `Validation Failed (HTTP 422)` on an inline anchor re-posts top-level as
  ``On `path:line` (not in this PR's diff):\n\n<body>`` rather than failing — the approved prose must land.
- Post-send side effects: comment/reply with a task ⇒ `parkReviewerAfterComment(task, url)` (pr_review task in
  `in_progress` → `blocked`, or `done` if the PR is already MERGED/CLOSED); approve ⇒ `settleApprovedPr`;
  merge ⇒ `noteMergedHere`. **Never at queue time** — a pending row can still be cancelled.
- **Per-PR group approve order** (`PR_GROUP_ORDER`): `reopen, edit, draft, ready, comment, reply, resolve,
  request_changes, approve, merge, close`, ties by id; unknown actions last. Each row still goes through the
  single approve (claim) so one refusal stops nothing after it.
- Sweep: `hold` ⇒ log "holding for approval" and return (also parks rows queued before the flip). Else due =
  `status='pending' AND fire_at <= now ORDER BY fire_at, id`; `reject` cancels, `post` sends.
- Approving through the route re-polls (`tickPrs`) so Focus signals read off `pr_snapshot` are not a minute stale.
- Stale note to ignore: the `pr_comment_queue` notes say "`gh pr merge` is deliberately still unguarded". It is
  guarded now (the classifier denies it); the Orchestrator's `pr_reviewer` merges through the tool's DIRECT path.

### The guard (`outbound_guard`) — notes § "`pr_comment_queue.ts`" + "`pr_actions.mjs`…"

- `directPostDenyReason(cmd, guarded)` order: PR (`prBashAction`) → Slack (if guarded) → Gmail send (if
  guarded) → Jira write (if guarded) → GitHub publish (issues/releases/gists/repos/graphql mutation) →
  self-approve routes. `guarded` defaults to ALL destinations (a caller that forgets fails shut).
  A destination whose bundled extension is switched off is NOT guarded (its queue tool is withdrawn, and a deny
  naming a missing tool is worse). PR/GitHub is always guarded. Self-approve paths are always denied.
- **Role-independent**: Bash is never the door for anyone; which actions the tool then allows is the tool's
  decision.
- **The kill guard runs first** (Go only, `internal/outbound/kill.go`, wired into the `OutboundDeny` seam): it
  denies `kill` in the same command as `lsof`/`pgrep`/`ps`/`pidof`/`fuser`, any `pkill` or `killall`, and
  `kill … -1`. A kill by the agent's own recorded pid passes. On 2026-12-09 a `$(lsof -t -d cwd +D dir)` loop
  sent SIGTERM to nearly every process on the user's Mac: lsof ORs its filters without `-a`.
- **Reads always pass**: `gh pr view/list/diff/checks`, `gh api … --jq` GETs, curl GETs. Reads surface urls from
  other repos; classifying them would mis-attribute PRs.
- **Slack is DEFAULT-DENY**: any `slack.com/api/<method>` not in the read allowlist, and any
  `hooks.slack.com/services/` URL. Read allowlist: `auth.test, bookmarks.list, conversations.history,
  conversations.info, conversations.list, conversations.members, conversations.open, conversations.replies,
  emoji.list, files.info, files.list, reactions.get, search.all, search.messages, team.info, usergroups.list,
  users.conversations, users.info, users.list, users.lookupByEmail, users.profile.get`.
- **Self-approve**: a write (method flag or `-d/--data…`) to any of: `/api/v2/<anything>/approve[-suffix]`,
  `/api/v2/prs/act`, `/api/v2/tasks/<n>/pr-act`, `/api/v2/tasks/<n>/jira-comments`,
  `/api/v2/tasks/<n>/ire-summary/jira-comment`, `/api/v2/slack/conversations/<x>/(replies|jira-issue)`,
  `/api/v2/gmail/threads/<x>/replies`. Host and port deliberately not matched (TLS proxy, 127.0.0.1, `$VAR`
  expansions are all the same door). A NEW bulk approve route inherits the deny via the `approve(-…)?` pattern.
- **Deny JSON shape**: `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":…}}`
  and **NO top-level `decision` key** — Claude Code rejects `"deny"` there, drops the whole reply as a
  non-blocking error and the command RUNS (every merge went past the buffer that way for a while).
  The allow answer is `{"ok":true}` and must never contain the string `hookSpecificOutput` (hook commands pipe
  through `grep -F hookSpecificOutput`).
- **Fail CLOSED only for PR writes when the host is unreachable**: the hook transport classifies locally (pure
  `prBashAction`, no network) and emits `prHostDownDenyReason`. Every other event/command fails open. In Go
  this means the classifier must be importable by the `stackboard hook` subcommand without opening the DB or
  settings, and the remote-runtime bundle must carry it (today it ships `lib/pr_actions.mjs` to SSH hosts).
- Codex sessions are NOT guarded (their hook discards stdout). agy and pi hooks read `hookSpecificOutput` too.
- **Go regexp has no lookahead** — see §7 for the rewrites. JS `\s` is wider than RE2's `\s`; acceptable.

### Outbound read side (`outbound_status`) — notes § "`outbound_status.ts` — the four buffers, both ends"

- One UNION, uniform row `(kind, id, task_id, action, target, body, status, fire_at, error, created_at)`:
  - slack: action `post` if `thread_ts IS NULL` else `reply`; target `COALESCE(channel_name, channel)`; body `text`.
  - pr_comment: action, target `pr_url`; body rendered:
    `resolve` ⇒ `CONCAT_WS('\n', path || COALESCE(':'||line,''), quote)` (NULL path drops the first part),
    falling back to `body` when that is empty; `reply` with `quote` ⇒
    `'Replying to ' || COALESCE(path || COALESCE(':'||line,''), 'the PR') || ' — ' || quote || '\n\n' || body`
    (that is an em dash); else `body`.
  - jira_update: action `kind`, target `jira_key`.
  - gmail: action `send` if `in_reply_to IS NULL` else `reply`; target `to_addr`; body `text`.
  - `ORDER BY created_at DESC, id DESC`; per-task read binds the task id to every arm, `LIMIT 50`; history
    `status != 'pending' LIMIT 100`; pending uncapped.
  - Then in code: drop rows whose bundled extension is off (`slack`→slack, `gmail`→google,
    `jira_update`→jira; PR rows always live); render `edit` rows as `Title: …` / description / `Base: …` /
    `Label: …` / `Reviewers: a, b` joined by blank lines; merge extension buffer rows and re-sort newest first.
  - Any SQL error (table absent mid-deploy) ⇒ `[]`, not 500. Known ceiling: extension filter runs after the
    history LIMIT, so that page can come up short.
- `outboundGroupKey`: jira_update ⇒ `task:<task_id>` (never the target — a `create` row's target is the epic);
  pr_comment ⇒ `pr:<pr_url>` (never the task — a task owns several PRs); slack/gmail/extension ⇒ null.
  The client groups by this key; do not let the client re-derive it.
- Approving is NEVER done through `/outbound`; each buffer's own route claims the row.
- A null `fire_at` is the fact an agent must read ("will NOT send on its own").

### The 4th buffer (`gmail_queue`) — notes § "`gmail_queue.ts` — following up by email"

- EVERY outbound mail is a row first (the composer's "Send now" = enqueue + approve in one call); there is
  exactly one code path to Gmail.
- Claim: `UPDATE … SET status='sent' WHERE id=? AND status='pending'` — **pending only**. Unlike PR comments, a
  `failed` gmail row cannot be re-approved or cancelled through the queue routes (asymmetry to preserve or fix
  deliberately, not by accident).
- Badge only when `task_id` is non-null (a task-less row is the user's own typing); `{me}` = `google.account`.
  On success store `sent_message_id` and the badged `text`, call `finishEmailReplyTask(task_id)` (closes an
  `email_reply` task — at SEND time, never queue time). Failure ⇒ `failed` + error message, draft intact.
- Pending list order `fire_at IS NULL, fire_at ASC, id ASC` (NULLs LAST — the opposite of the PR queue list).
  Sweep selects `fire_at IS NOT NULL AND fire_at <= now`.
- The email agent's tool names a THREAD row, never an address; recipients/subject are resolved host-side.

### The badge (`agent_suffix`) — notes § "`agent_suffix.ts` — the agent-wrote-this badge"

- Algorithm (must be byte-exact):
  `who = trim(me)`; `badge = trim(suffix.replace(/(\s*\bby)?\s*\{me\}/g, who ? (by ?? "") + " " + who : ""))`;
  empty badge ⇒ return body unchanged; `text = trimEnd(body)`; empty text ⇒ return badge (an empty-bodied
  approve's comment IS the badge); `text` already ends with badge ⇒ return ORIGINAL body; else
  `text + "\n\n" + badge`.
- No default names a person: the default is `🤖 Reviewed by {me}`; with nobody to name it becomes `🤖 Reviewed`.
  On GitHub `@login` is a real mention, so `{me}` must be the account the post goes out as
  (`ghLoginForOwner`: owner-matched account, else the first login).

### Poller — notes § "PR↔task association is two tables" + module comments

- **Tracked PRs never drive a task.** The tracked pass is snapshot-only, with ONE role-scoped exception:
  on a TRANSITION to MERGED/CLOSED, or of `reviewDecision` to APPROVED **with a previous snapshot present**,
  `finishReviewTasksForPr` closes tasks whose latest run role is `pr_review`. Fire on transition, never on
  state (a reviewer spawned on an already-approved PR was killed 15 s into reading the diff).
- **SLIM vs FULL fragments**: 100 full fragments in one GraphQL batch is an HTTP 504 (and the error is
  swallowed, so the pass would silently fetch nothing forever); 100 slim cost ~2 points. Tracked = slim; a url
  some task OWNS is left to the owned pass. Known ceiling: owned candidates are not chunked either — a board
  with ~100 open owned PRs per account would hit the same 504.
- `needsPoll`: no snapshot ⇒ poll; MERGED ⇒ never again; CLOSED ⇒ poll until `closed_at` is older than 30 days
  (NULL `closed_at` ⇒ poll to backfill); otherwise poll.
- **Write amplification**: always upsert `pr_checked`; rewrite `pr_snapshot` only when any of its 17 content
  fields differs from the row loaded at the start of the tick. The JSON columns are compared as strings, so Go
  must serialise `reviews_json`/`comments_json`/`labels_json` exactly like TS (key order and no HTML escaping,
  §7) or the TS and Go writers will flap-rewrite every row during the strangler.
  Shapes: reviews `[{author:{login,__typename}|null, state, body, submittedAt}]`, comments
  `[{author:{login,__typename}|null, body, createdAt}]`, labels `[{name, color}]`. Review-thread comments and
  the check rollup are NOT stored.
- `rollupChecks`: verdict = upper(conclusion ?? state ?? (status=="COMPLETED" ? "SUCCESS" : status) ?? "");
  SUCCESS ⇒ passed; FAILURE/TIMED_OUT/ACTION_REQUIRED/ERROR ⇒ failed; everything else (CANCELLED, NEUTRAL,
  SKIPPED, in progress) ⇒ pending. CANCELLED is deliberately not a failure (concurrency cancels flooded wakes).
  Checks named in the repo's `ci_ignore_checks` (exact, case-insensitive on `name`/`context`) are dropped first.
- `pr.merged` fires when `!wasMerged && isMerged` (`state == MERGED || merged_at` on each side). Note: a first
  snapshot (no `before`) of an already-merged PR DOES emit `pr.merged`. Preserve.
- `ci.snapshot_changed` on owned rows when state, review_decision, merged_at, any check count or
  merge_state_status changed; on tracked rows only when state changed; on runs when status/conclusion changed
  (fan out to every task that tracks the run).
- **Auto Start arms** (edge-triggered, dedup marks on `pr_snapshot`):
  - `ci_failure`: arm when failed > 0 and `failure_notified_at` NULL; clear the mark when failed == 0.
    Gates: rule enabled (else do NOT advance marks), column not in {awaiting_feedback, awaiting_user_action,
    blocked, done, obsolete} (missing task ⇒ blocked), not claimed this tick, `!isAutoStartBusy`, self logins
    resolvable (else skip the whole rule this tick — fail closed), PR attached to exactly one task
    (`task_pr` count), not self-reviewed (any logged-in account, `self_review_words`, invalidated by a later
    commit). Mark only the PR fired on. `runUrl`/`workflowName` from the newest failed tracked run (conclusion in
    failure, timed_out, cancelled, startup_failure — cancelled counts HERE), else empty.
  - `branch_conflicts`: arm on `mergeStateStatus` DIRTY ("conflicts") or BEHIND ("behind") with
    `conflict_notified_at` NULL; clear ONLY on a known, computed, non-blocked state — never on `""`/`UNKNOWN`
    (GitHub reports UNKNOWN while recomputing; clearing on it re-fired the rebase prompt endlessly).
  - `pr_review`: candidates have any review/comment/review-thread comment newer than
    `last_review_handled_at`. Gates as above plus `auto_resume_suppressed` (crash-loop parked) skip; no
    self-review gate. Items exclude: self (any login), automated actors (GraphQL `__typename` present and not
    `User`, unless the login — `[bot]` stripped, case-insensitive — is allowlisted; blank login ⇒ automated),
    APPROVED with empty body, body shorter than `minBodyChars` (CHANGES_REQUESTED exempt). Kinds:
    `changes requested`, lowercased review state, `comment`, `comment on <path>`. Feedback =
    `@author [kind]: <body truncated to 600 incl. "…">` sorted by time, joined by blank lines; reviewers
    comma-joined unique. No items but newer timestamps ⇒ advance the mark to highWater. Items ⇒ emit and do NOT
    advance (the flow advances it on successful delivery, via `handledThrough`). One PR per task per tick.
  - Priority per tick: merge-blocked → CI → review; a task claimed by a higher rule is skipped (still armed).
- `handledThrough`/marks are ISO strings in JS `toISOString()` form (`2006-01-02T15:04:05.000Z`, UTC, ms).
- The default pr_review bot allowlist in the TS source ships one team-specific bot login. In the public Go repo
  ship it EMPTY and let a setup preset supply it.
- Stale comment trap: `cron.ts`/`poller.ts` say the GitHub jobs pause while "Away" is on. They do not —
  `settings.away` only mutes sound/voice now. Do not port an Away gate.
- `ghAccountLoginsSync()` on a cold cache returns `[]` and kicks a refresh; every caller must read that as
  "cannot tell", never "not you". `ghTokenForOwnerSync` returns the owner-matched token EVEN for the active
  account (a session env wants an explicit token so a REMOTE `gh` matches too); the async `ghTokenForOwner`
  returns null for the active account.

### Reviewer lifecycle (`pr_review_task`) — notes § "`pr_comment_queue.ts`"

- The reviewer's worktree is detached at `pull/<n>/head` (fetched into `origin/pull/<n>/head`, never
  FETCH_HEAD) and re-synced on every provision; the PR is TRACKED, never owned.
- Only a task whose LATEST run role is `pr_review` is touched by `openPrReviewTask`, `recheckPrReview`,
  `parkReviewerAfterComment`, `finishReviewTasksForPr`. The PTY layer re-stamps a standing role on resume —
  without it these lookups stop recognising the task (second reviewer spawned, first never closed).
- Park in **Blocked**, not an Awaiting lane (the only person who can act is the PR author).
- `settleApprovedPr` is idempotent with the poller's later transition.

---

## 7. Node/TS dependencies → Go

| TS | Go |
|---|---|
| `child_process.execFile` + `promisify`, `timeout`, `maxBuffer`, `env` | `os/exec` + `context.WithTimeout`; cap captured output (16 MB poller, 4 MB tool, 1 MB default); `cmd.Env = append(os.Environ(), "GH_TOKEN="+tok)` only when a token applies. Read stderr separately (the 422 relocation inspects stderr; errors prefer stderr). |
| `better-sqlite3` (sync) | `database/sql` + `modernc.org/sqlite`. Needs SQLite ≥ 3.44 (`CONCAT_WS`), ≥ 3.38 (`unixepoch()`), row-value compare `(created_at,id) < (?,?)`. WAL + `busy_timeout`: tests and the TS host write the same file concurrently. |
| `zod` request/response schemas | Plain structs with explicit JSON tags; hand validation for the few rules (enums, int, min length). Do NOT `DisallowUnknownFields` on requests (zod strips unknown keys); do NOT emit keys outside the schema on responses. |
| `EventEmitter` bus (`lib/events.ts`) | The shared `internal/events` bus (realtime subsystem); typed payload structs with the exact JSON field names above. |
| module/`globalThis` caches (`gh_accounts`, `pr_search`, self logins) | package-level state + `sync.Mutex`; in-flight de-dup with `golang.org/x/sync/singleflight` (or a mutex-held pending call). |
| `Promise.all` (runs per repo, involving searches) | `sync.WaitGroup` / `errgroup`. |
| `Date.parse(iso)` / `toISOString()` | `time.Parse(time.RFC3339Nano, s)`; write `t.UTC().Format("2006-01-02T15:04:05.000Z")`. |
| `JSON.stringify` (snapshot JSON, edit payload, GraphQL string literals) | `encoding/json` with `Encoder.SetEscapeHTML(false)` and struct field order = TS key order (JS does not escape `<>&`; Go does by default). GraphQL owner/name literals: `json.Marshal(string)`. |
| JS regex with negative lookahead | RE2 has none. Every pattern here only needs a boolean test, so rewrite `X(?![/\w])` → `X(?:[^/\w]\|$)` and `X(?![\w-])` → `X(?:[^\w-]\|$)` (a full-NFA existence test is equivalent). `/i` → `(?i)` on exactly the patterns that have it (the method flag, Jira path). `matchAll` → `FindAllStringSubmatch`. The suffix `{me}` replacement with a callback → iterate `FindAllStringSubmatchIndex`. |
| `str.slice(0, n)` on error text | rune-safe truncation (JS slices UTF-16 units; Go byte slicing can split a rune and break JSON). |
| `Math.floor(Date.now()/1000)` / `unixepoch()` | `time.Now().Unix()` (keep `unixepoch()` in SQL where TS uses it). |
| `node:test` source-regex tests | Go table tests (see §9). |
| `fetch` (MCP server → host) | n/a here (MCP server is agent-driver); host side is `net/http`. |

---

## 8. Dependencies on other subsystems

- **core-data**: `getDb` and schema/migrations (all tables in §3), `getSettings` and the settings model,
  `canonicalPrUrl` (tiny, could move into this subsystem), repo model (`listRepos`, `getRepo`,
  `ownerRepoFromRemote`, `ciIgnoreChecksBySlug`).
- **tasks-workspaces**: `attachPr`, `recordTaskPr`, `trackPrToTask`, `listAllPrs`, `listAllTrackingPrs`,
  `listTaskPrs`, `listTrackingPrsForTask`, `trackingTaskIdsByUrl`, `listAllWorkflowRuns`,
  `listTaskWorkflowRuns`, `getTask`, `getTaskByCwd`, `moveTask`, `createTask`, `provisionTaskWorkspaces`
  (detached-ref worktree), `workspaceDir`, `listBranches` (git), `epicLabelForTask`,
  `integrationBranchForTask`, `ownsDraftPr`, `getAskReview`; `getRun`, `latestRunForTask` (runs).
- **pty-terminals**: `ptyManager.start/stop/liveRunIdForTask` (reviewer spawn/close); session spawn reads
  `ghTokenForOwnerSync` to pin `GH_TOKEN`.
- **agent-driver**: the PreToolUse handler and `?guard=1` route call `directPostDenyReason`/`preToolUseDeny`;
  the PostToolUse backstop calls `prBashAction` + `attachPr` + `applyPrLabel`; the hook transport
  (`post-hook.mjs` → `stackboard hook`) needs the pure classifier; MCP tool definitions (`pr`,
  `queue_pr_comment`, `track_pr`, `check_outbound_status`, `cancel_outbound`, `email_post`) and their
  `outboundLine` formatter; `isAutoStartBusy`, `wake`, `enqueueMessage`/`deliverKickoffNow`, `resolveAgents`,
  agent prompts; standing-role re-stamp in runs.
- **realtime-cli-packaging**: the event bus + v2 event mapping (`ci.snapshot_changed` → two frames,
  `pr_comment_queue`/`gmail_queue` whole-resource frames), the v2 route kit and token gate, the remote-runtime
  bundle that ships the classifier to SSH hosts.
- **orchestrator-flows**: the cron engine (`BUILTINS`, `runBuiltinsNow`, `sweepCron`), `resolvedFlow` /
  flow defs (`ci_failure`, `pr_review` incl. `minBodyChars`/`botAllowlist`, `branch_conflicts`), `flow_engine`
  subscribers and its `markPrLastReviewHandled` callback, `built_in_transitions` (`pr.merged`),
  `launchReviewer` and `retargetChildPr` (orchestrator), `PR_REVIEW_DEFAULTS`.
- **slack-jira-people**: `slack_sent` + `cancelSlackSend`, `jira_update` + `cancelJiraUpdate`,
  `pr_ask_review`/`prReviewThread`/`slackAppLink`/`slackTeamId` (ci-status), action items
  (`sweepReviewedPrItems`, `resolveReviewItemsForPr`, `reactToPrReviewAsks`), `noteMergedHere` +
  notifications, `lib/priority` (reads `listPendingOutbound`, `outboundGroupKey`, `ghAccountLoginsSync`).
- **google-monitoring-extensions**: `sendGmailReply`, `parseAddressList`/gmail MIME, `finishEmailReplyTask`,
  `getGmailThread`; extensions: `extensionEnabled`, `ownedEnabled("guards", …)`, `extensionOutboundRows`,
  `decideExtensionOutbound`, `apiWithdrawn`.

---

## 9. Tests

HTTP-level (run as-is against the Go server as conformance):

| File | Asserts |
|---|---|
| `test/pr-comment-queue.test.mjs` | Queue list (pending only, ms `fire_at`, inline anchor fields); sent list (resolved, newest first, never pending); single cancel (resolved row ⇒ 409, failed row cancellable and re-approvable, unknown id ⇒ 404); `pr(reply)` without thread ⇒ 400 naming `threads`; per-PR cancel touches only that PR, per-PR approve on an empty PR applies 0; `POST /prs/act` `track` attaches without acting, `comment` queues AND attaches first, owning action from `pr_review` refused by role, unknown action/empty create rejected, `create` honours `repo`, no-PR task told to name one and reviewer cannot be redirected; legacy enqueue (must name a PR then tracks it, approve top-level only incl. legacy flag, role matrix, partial anchor rejected); PreToolUse `?run=` denies `gh pr comment/review` and `gh api` writes with a reason matching `` /`pr` MCP tool/ `` and `/pr\(action: "/`, Slack ⇒ `/slack_post/`, Gmail ⇒ `/email_post/`, no top-level `decision`, reads pass; `?guard=1` same answers and `{ok:true}` otherwise; hook JSON files forward only `hookSpecificOutput`; `/prs/track` canonicalises + idempotent, 400 on non-PR url / unresolvable caller; `/prs/review` 400 on non-PR url and unconfigured repo; `/prs/recheck` 400 with no open session. Seeds rows directly with `better-sqlite3`. Never exercises an approve that posts (would dial GitHub). |
| `test/outbound-status.test.mjs` | `/outbound` reaches all four buffers newest first, null `fire_at` preserved, ms conversion, failed rows carry error, scoped to calling task, 400 when unpinnable, per-task route by id + 404 for unknown task; `/outbound/pending` lists every task's pending rows with `task_id`, excludes resolved, resolve row body = anchor + quote, reply row body = "Replying to …" + answer; history = exactly what pending left out; `/outbound/cancel` cancels in every buffer (row kept as log), 409 when no longer pending, cannot reach another task's row, 400 unpinnable, body validation. |
| `test/queue-timeout.test.mjs` | With `on_timeout=hold` a due row in each of the four tables stays pending after running each sweep (`runCron`); with `reject` all four become `cancelled`. Flips settings through `PATCH /api/v2/settings`. |
| `test/api-v2/integrations.test.mjs` (PR block) | `GET /prs` presents seeded `pr_snapshot` facts exactly (checked_at = later of snapshot/`pr_checked`, ISO→ms everywhere, reviews/comments flattened to login, ask_review as stored, un-snapshotted rows null/empty); `POST /prs` equals GET afterwards and is network-free on the fixtures (one MERGED, one non-github url); `/prs/involving[?force=1]` is a well-formed collection whatever `gh` returns. |
| `test/api-v2/tasks.test.mjs` (tracking block) | `/tasks/{id}/tracking-prs` attach/untrack; a tracked PR appears on `GET /prs` with `is_tracking:true`; `/tasks/{id}/ci` 404 for unknown task. |
| `test/api-v2/priority.test.mjs` | Reads `GET /github/viewer` login for "you" checks. |
| `test/api-v2/extensions.test.mjs` | Extension buffer rows appear in `/outbound/pending` and `/outbound/history`, vanish when cancelled or the extension is off. |
| `test/pr-url-record.test.mjs` | PostToolUse backstop records a PR created by curl POST to the pulls endpoint, ignores a GET, records a plain `gh pr create` (agent-driver route, our classifier). |
| `test/pr-review-thread.test.mjs` | Ask-review thread linking via the activity feed (ci-status/slack). |
| `test/events-v2.test.mjs` | `ci.snapshot_changed` kind `pr` also emits a `pr` frame. |
| `test/action-items.test.mjs` | `review_pr` items vs an open reviewer (`openPrReviewTask`). |

Source-level tests (import TS/MJS or regex the TS source) — they cannot test Go; port them as Go unit tests
and drop them from the conformance run:

- `test/pr-actions.test.mjs` — classifier table (gh verbs, REST spellings incl. optional `<n>/` in
  `/pulls/comments/<id>`, `/replies`, graphql mutations), owned/tracked split, the full policy matrix, every
  direct-capable action has a `directArgs` case, deny set == action set, Jira/self-approve/GitHub-publish/Slack
  deny and pass cases. **Port first, as `internal/guard` table tests.**
- `test/agent-suffix.test.mjs` — the seven badge cases.
- `test/self-review-lgtm.test.mjs` — self-review detection incl. commit invalidation and "no login ⇒ unknown".
- `test/pr-search.test.mjs` — `mergeInvolving` mapping, dedupe + relation union, team collection, sort
  (updated desc, url tie-break), tolerant of missing fields.
- `test/pr-poll-fragment.test.mjs`, `test/pr-review-bot-allowlist.test.mjs`, `test/pr-review-triage.test.mjs`
  — regex the poller/agents/flow-engine source (slim fragment fields, no costly connections in slim, allowlist
  applied in every author filter, poller emits and the flow decides).
- The "parks the reviewer" block at the end of `test/pr-comment-queue.test.mjs` also regexes source.

Gaps worth a Go test: the sender (`postPrComment`) for every action against a fake `gh` on `PATH` (argv
recording), the 422 relocation, the claim race, `writePrSnapshot` no-op rewrite, the three Auto Start arms.

---

## 10. Proposed Go layout and port order

```
internal/guard/      pure, no DB/settings imports — safe for `stackboard hook`
  pr_actions.go      PRActions, Attach, Policy, PolicyDenyReason, BashAction, BashDenyReason, HostDownDenyReason
  outbound.go        DirectPostDenyReason(cmd, guarded), the Slack/Gmail/Jira/GitHub/self-approve matchers, PreToolUseDeny
  suffix.go          WithAgentSuffix (a leaf every buffer imports without a cycle)
internal/gh/         Run(ctx, args, Opts{Dir, Token, Timeout, MaxOut}); accounts cache (TokenForOwner, TokenForOwnerSync,
                     LoginForOwner, Logins, LoginsSync, Warm, OwnerFromURL); PR url parsing; labels; involving search
internal/prs/        pr_act (PerformAction, createDir, threads), the pr_comment queue (enqueue/send/approve/cancel/sweep/lists),
                     reviewer lifecycle, self-review, HTTP handlers for /api/v2/prs*, /api/v2/pr-comments*, /api/v2/github/viewer
internal/poller/     TickPRs, TickRuns, snapshots, rollup, Auto Start arms, CI status builder
internal/outbound/   the UNION read, group key, edit/resolve/reply rendering, /api/v2/outbound* handlers (cancel dispatches to
                     each buffer's own Cancel func directly — no interface)
internal/gmail/      (google subsystem) gets the gmail_sent queue beside SendReply — its only outside dependency
```

`internal/guard` exists as its own package for one reason: the hook subcommand must classify a PR write with no
host, no DB and no network (fail-closed deny). Everything else is grouped by what changes together.

Port order inside the subsystem (each step independently shippable behind the strangler):

1. `internal/guard` + its table tests (port of `pr-actions`/`agent-suffix` tests). No routes; wire into the
   hook subcommand and, when agent-driver ports PreToolUse, into that handler.
2. `internal/gh` accounts + `GET /api/v2/github/viewer` (smallest live route; proves the gh runner).
3. Pure-DB reads: `GET /api/v2/prs` (presenter), `GET /api/v2/pr-comments/{queue,sent}`,
   `GET /api/v2/outbound{,/pending,/history}`, `GET /api/v2/tasks/{id}/outbound`. Safe during the strangler
   (reads of a shared WAL database).
4. Buffer writes: pr_comment approve/cancel (single + per-PR), `POST /api/v2/outbound/cancel`. Blocker: their
   `*.queue_changed` emits must reach the SSE stream — needs the realtime bus bridge (or the stream ported)
   first. The approve re-poll calls `tickPrs`; until the poller is in Go, trigger it via the upstream
   `POST /api/v2/prs` or skip it (one minute of staleness).
5. `POST /api/v2/prs/act`, `/pr-comments/enqueue`, `/prs/track`, `/tasks/{id}/pr-act` — needs tasks-workspaces
   (`attachPr`, workspaces, `listBranches`) and orchestrator hooks (`launchReviewer`, epic label/retarget).
6. Poller + `builtin:pr-fetch`/`ci-fetch`/`pr-comment-queue-sweep` (+ `GET /tasks/{id}/ci`) — move together
   with the cron engine (exactly ONE process may run these jobs; two would double every `gh` call and every
   Auto Start emit), with flow_engine's subscribers (in-process bus), and with notifications' in-memory
   `noteMergedHere` map (a merge performed in one process and observed by a poller in the other produces a
   duplicate "PR Merged" bell).
7. `GET /api/v2/prs/involving`, `POST /api/v2/prs/review`, `POST /api/v2/prs/recheck` — the last two need the
   PTY manager and agent definitions.
8. Gmail queue + `builtin:gmail-queue-sweep` with the google subsystem.

Estimated Go for parity (excluding tests): guard ~450, gh ~450, prs (act + queue + reviewer + handlers)
~1 700, poller + ci-status ~1 200, outbound ~350, gmail queue ~250, wiring ~200 → **~4 600 lines**, plus
~1 200 lines of Go tests to replace the source-level suites.

---

## Appendix: strings the agents (and tests) read — copy verbatim

```text
prBashDenyReason(a):
StackBoard blocks acting on a pull request from a shell command — this one would "<a>" it. Use the `pr` MCP tool instead: `pr(action: "<a>", …)`. It is the only door, and it is what attaches the PR to this task — a PR touched past it is invisible to the board. Actions: create, edit, ready, draft, reopen, merge, close, comment, reply, approve, request_changes, track, threads, resolve. Some are queued for the user to approve (the tool says which when you call it); the rest run immediately and answer with the result.

prHostDownDenyReason(a):
StackBoard is restarting, so this "<a>" cannot be recorded against the task right now. Wait a few seconds and call the `pr` MCP tool — `pr(action: "<a>", …)`. Do NOT work around this with a shell command: a pull request opened while the board is down is attached to nothing.

prPolicyDenyReason:
  unknown:            unknown action "<a>" — one of: create, edit, ready, draft, reopen, merge, close, comment, reply, approve, request_changes, track, threads, resolve
  pr_review:          a read-only PR reviewer may only "comment", "reply" and "approve" — "<a>" is refused. Decisions about someone's PR belong to its author and the user.
  pr_reviewer+create: the card's pull request belongs to its worker — a reviewer does not open one.
  otherwise:          "<a>" is not available to this session.

EMAIL_DENY_REASON:
StackBoard blocks sending mail directly (the Gmail API's messages.send) from agent sessions. Use the `email_post` MCP tool instead — it queues the reply for the user to approve on the Email page.

JIRA_DENY_REASON:
StackBoard blocks writing to Jira directly (the Jira REST API) from agent sessions. Use the `jira_propose` MCP tool instead — it queues a title, description, comment, epic, status or whole new ticket for the user to approve. A ticket StackBoard is working changes status by a column move on the board, not an API call.

GITHUB_DENY_REASON:
StackBoard blocks creating or editing GitHub issues, releases, gists and repos from an agent session — they are published the moment they exist and no one has reviewed them. There is no queue for these: file it with `propose_action_items` so the user can act on it, or ask the user directly. (Pull requests are different — the `pr` MCP tool is their door.)

SLACK_DENY_REASON:
StackBoard blocks reaching Slack directly from agent sessions — any Web API method a teammate would SEE (posting, reactions, files, canvases, pins, invites) and any incoming webhook. Reads are fine: conversations.history/replies/list/info, search.messages, users.info and the rest of the read methods all run. To say something, use the `slack_post` MCP tool — it queues the message for the user to approve on the Slack page.

selfApproveDenyReason(guarded):   tools = [slack_post if slack] + queue_pr_comment + [email_post if gmail] + [jira_propose if jira] + message_session + pr, each in backticks, ", "-joined
StackBoard blocks calling its own approval and send routes from an agent session. Those endpoints are the USER's click — approving your own queued message is the one shape that cannot be right. Queue it with the MCP tool (<tools>), say what you queued, and finish your turn; `check_outbound_status` tells you what the user decided.

INJECT_DENY_REASON (Go only, task sessions only — outbound.InjectDenyReasonFor via hooks' InjectDeny; `?guard=1` never asks it):
StackBoard blocks a task's agent from typing into another session — `stackboard task inject`/`answer`, a task's queue, or a terminal, chat or run's input route. A message to another task's agent goes through the `message_session` MCP tool: the user approves it, then it reaches that session once it is idle (`list_sessions` and `read_session` show who is doing what). Queue it, say what you queued, and finish your turn.
```

`hasWriteMethod` (Go) also counts `stackboard api <POST|PUT|PATCH|DELETE>` — the CLI reaches any route
with no curl flag, so it is a write for the self-approve and inject checks alike.

`pr` tool result messages (templates; `<A>` = action with its first `_` replaced by a space, `<where>` =
`path[:line]` or `the top-level thread`):

```text
create:   Opened <url> — attached to this task as an owned PR.
track:    Tracking <url> on this task.   |   <url> is already attached to this task.
direct:   Done — <A> on <url>.
queued:   Queued a PR <A> (id <id>) on <url> — it reaches GitHub once the user approves it in StackBoard's review queue. check_outbound_status says whether it was approved, cancelled or failed.
reply:    Queued a reply (id <id>) in the thread at <where> on <url> — it lands in that thread, under the comment it answers, once the user approves it in StackBoard's review queue. check_outbound_status says whether it was approved, cancelled or failed.
resolve:  Queued a resolve (id <id>) of <where> on <url> — the thread is marked resolved once the user approves it in StackBoard's review queue. check_outbound_status says whether it was approved, cancelled or failed.
threads:  "<url> has no review threads." | "All <n> review thread(s) on <url> are already resolved." | "<k> unresolved review thread(s) on <url> (<n-k> already resolved):\n- <id> — <where|(top level)>[ (outdated)] by <author|?>\n  <body ≤400 chars + …>…" followed by the reply/resolve instructions paragraph from lib/pr_act.ts threadsMessage.
```
