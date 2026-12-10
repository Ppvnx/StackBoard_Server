# Port spec — `slack-jira-people`

The Slack feed and send queue, the Connect-Slack OAuth hop, the two-way Jira mirror and its
update queue, the notification hub (with nag loop and FCM push), and the People view.

Source of truth: the TypeScript host (`lib/`, `app/`). This document is written so a Go engineer
can port the subsystem without re-reading the TS; where a sentence says "verbatim", copy the
string/SQL exactly — tests or other subsystems depend on it.

Conventions used below:

- **secs** = unix epoch seconds (what every table stores, `unixepoch()`); **ms** = epoch
  milliseconds (what every `/api/v2` wire timestamp is). The ×1000 happens in a *presenter*,
  never in a schema.
- v2 error shape (core-data's kit): `{"error":{"code","message","details?"}}` with codes
  `invalid_request`→400, `not_found`→404, `conflict`→409, `internal`→500.
- `route()` (the v2 wrapper) ships the zod **parse output** of the response schema, so unknown
  keys are **stripped** (e.g. a camelCase `orchestratorProjectId` on a row never reaches the
  wire). In Go: explicit wire structs, never `map[string]any` passthrough of DB rows.

---

## 1. Files in scope

| Path | Lines | Role |
|---|---:|---|
| `lib/slack.ts` | 926 | Slack Web API client: `slackFetch` (paced), post/permalink/reaction/workflow-webhook, `auth.test` identity caches, `search.messages`, `conversations.{replies,history,open}`, `usergroups.list`, `users.info` (+ `slack_user` disk cache), `emoji.list`, teammate resolution, link helpers, message templating. |
| `lib/slack_rate.mjs` (+`.d.mts`) | 69 | Pure pacing math: per-method rate table, `claimSlot`, `backoff`, `methodOf`, `RETRY_429=4`. |
| `lib/slack_oauth_nonce.mjs` (+`.d.mts`) | 59 | Pure leaf: host-owned OAuth nonce, 10-min TTL, consumed on MATCH only. |
| `lib/slack_activity.ts` | 1841 | The Activity feed: `fetchActivity` (the every-minute incremental pass), Block-Kit/rich-text flattening, `upsertThread` resurfacing, `slack.message` flow-trigger sweep, feed/linked/sent-log queries, `refetchThread`, `addThreadByLink`, link builders. |
| `lib/slack_queue.ts` | 173 | Send queue (review buffer) over `slack_sent`: enqueue / approve / cancel / sweep, badge at send time. |
| `lib/slackEmoji.ts` | 1981 | GENERATED static `:shortcode:`→Unicode table. **No server code imports it**; the Flutter generator (`flutter_client/tool/gen_slack_emoji.mjs`) and `scripts/check-slack-emoji.sh` read it as source. |
| `app/slack/start/route.ts` | 36 | `GET /slack/start` — mint nonce, 302 to OAuth broker. |
| `app/slack/connected/route.ts` | 110 | `GET` serves the fragment-reading page; `POST` verifies nonce and writes tokens. |
| `app/api/slack/oauth/callback/route.ts` | 35 | `GET /api/slack/oauth/callback` — 302 bounce to broker callback. |
| `app/api/v2/slack/**` (18 route files + `shared.ts`) | ~1,000 | The 19 Slack v2 method-routes; `shared.ts` = presenters, `slackConflict`, `suggestSlackTitle`. |
| `lib/jira.ts` | 1014 | Jira Cloud REST v3 + Agile + Greenhopper + Confluence client; ADF helpers; column/title/parent mirror hooks (`onColumnChange`, `onTitleChange`, `onParentChange`). |
| `lib/jira_sync.ts` | 338 | `runJiraSyncPass` (full / incremental mirror pass) and `runJiraSyncCron` cadence. |
| `lib/jira_update_queue.ts` | 609 | Jira update queue (review buffer #3): 7 kinds, propose (one-shot), queue (agent door), apply, approve/cancel/sweep, bulk approve. |
| `lib/blocked_comment.ts` | 26 | Pure: Blocked-lane Jira comment body from reason + template. |
| `app/api/v2/jira/**`, `app/api/v2/jira-updates/**` | ~430 | Jira and jira-update routes + `jira-updates/shared.ts` presenter. |
| `lib/notifications.ts` | 902 | Notification hub: `createNotification` (gates, dedup, tx with action item, events, push grace), read/unread/resolve, nag loop state + timers, bus subscribers. |
| `lib/notify_once.mjs` (+`.d.mts`) | 36 | Pure: `alreadySaid(rows, prefix)` — the `once` rule. |
| `lib/notification_item.mjs` (+`.d.mts`) | 43 | Pure: which notifications are filed as an `other` action item. |
| `lib/fcm.ts` | 176 | FCM sender (firebase-admin, dynamically imported, inert without creds) + `fcm_device` CRUD. |
| `lib/push_delivery.mjs` (+`.d.mts`) | 127 | Pure: payload builder, FCM data stringify, dead-token codes, fan-out with injected transport, `stillUnread`. |
| `app/api/v2/notifications/**`, `app/api/v2/nag/route.ts` | ~300 | Hub list/patch, test fire, devices, nag state. |
| `lib/people.ts` | 715 | People view: reads Jira mirror / `slack_activity` / `pr_snapshot` / meeting transcripts, one live Slack call, merge, bot filtering, scoring; 5-min cache. |
| `lib/people_merge.mjs` (+`.d.mts`) | 242 | Pure: name normalisation, union-find identity merge, name ranking, closeness, load, epic roll-up. |
| `lib/people_summary.ts` | 534 | Summary pass: collect 5 local sources per person, tier, budget, hash, ask the `people_summary` agent, store with citations. |
| `lib/people_summary_pure.mjs` (+`.d.mts`) | 138 | Pure: tiers, budgets, refs, content hash, prompt render, citation-enforcing parser. |
| `app/api/v2/people/route.ts` | 29 | `GET /api/v2/people`. |
| `lib/api_v2/schemas/slack.ts` | 436 | Wire schemas for the Slack group (+ `pathId`, composite cursor helpers). |
| `lib/api_v2/schemas/jira_update.ts` | 147 | Wire schemas for jira updates / propose / epics / bulk. |
| `lib/api_v2/schemas/people.ts` | 148 | Wire schemas for people. |
| `lib/api_v2/schemas/integrations.ts` (Jira + notifications part, ~300 of 665) | ~300 | `jiraIssueSchema`… `notificationSchema`, `fcm*`, `nagStateSchema`. |

Adjacent files that are pure Slack/Jira logic but listed under other subsystems (port them
*with* this package, or coordinate): `app/api/mcp/slack/route.ts` (180, the `slack_post` MCP
door), `lib/slack_reply_task.ts` (140), `lib/slack_reask.mjs` (57, used by action items),
`app/api/v2/tasks/[id]/{slack-threads,jira-updates/**,jira-comments,jira.ts}`.

**Total TS/JS in scope ≈ 12,900 lines**, of which 1,981 are generated emoji data and roughly
40–50% of the rest is comments.

---

## 2. HTTP surface

All routes sit behind the host's global token gate (loopback free; another machine needs
`Authorization: Bearer <minted token>`) — there is no per-route auth. Agent sessions are
additionally refused at the **shell** (the `outbound_guard` hook, github-outbound subsystem)
from curling `…/approve`, `slack/conversations/{id}/{replies,jira-issue}` and similar: **keep
these paths byte-identical**, the guard pattern-matches them.

**Extension gating.** Slack and Jira are *bundled extensions*. When an extension is disabled
(and not parked on a setup step), every route under its `owns.api` prefixes answers v2
`404 not_found` (route wrapper → `apiWithdrawn(pathname)`):
- `slack` owns `/api/v2/slack`, `/api/v2/tasks/*/slack-threads`, `/api/v2/tasks/*/review-request`, `/api/v2/jira/slack-link-backfill`.
- `jira` owns `/api/v2/jira`, `/api/v2/jira-updates`, `/api/v2/tasks/*/jira-updates`, `/api/v2/tasks/*/jira-comments`, `/api/v2/people`.
- The three OAuth routes and `/api/mcp/slack` do the check by hand and answer a **plain-text**
  `404 Not Found` (not the v2 shape).
- Notifications/nag are never gated.

### 2a. Slack — `/api/v2/slack` (19 method-routes)

Schemas are in `lib/api_v2/schemas/slack.ts`. `SlackConversation` and `SlackSent` field lists
are in §3.

| # | Route | Request | Response | Notes |
|---|---|---|---|---|
| 1 | `GET /api/v2/slack/conversations` | `?limit` 1–500 (def 100), `?cursor`, `?linked=1\|true\|0\|false` | `slackConversationsPageSchema` `{items, next_cursor}` | Newest first, `ORDER BY created_at DESC, id DESC`, fetch `limit+1`. Cursor = `"<created_at secs>.<id>"` (`lastIndexOf(".")`); bad cursor/limit → 400. `linked=1`: `listLinkedActivity()` (all rows with `jira_key NOT NULL`, returns `[]` if slack ext off) filtered in memory by `(created_at,id) < cursor`. |
| 2 | `GET /api/v2/slack/conversations/{id}` | — | `slackConversationSchema` | Non-numeric id → 400 `invalid slack conversation id: "<raw>"`; missing → 404. |
| 3 | `PATCH /api/v2/slack/conversations/{id}` | `{read?: bool, resolved?: bool, task_id?: id\|null, action_item_id?: id}` | conversation | Only sent fields change. `task_id:null` → best-effort `removeSlackLinkCommentFromIssue(jira_key, permalink)` (skip `SB-`), then `jira_key=NULL`. `task_id:N` → 404 if no task; set `jira_key=task.jira_key` unless (`action_item_id` given AND row already has a key); close action item(s) (`closeTaskItem` / `closeTaskItemsForConversation`); if row has permalink: `backfillTaskSlackPermalink`, best-effort `commentSlackLinkOnIssue` (skip `SB-`). Jira errors swallowed. |
| 4 | `POST /api/v2/slack/conversations/read-all` | — | `{marked_read: int}` | `UPDATE … SET read_at=now WHERE read_at IS NULL`, count. |
| 5 | `POST /api/v2/slack/conversations/refresh` | `?limit` | page (same as #1, unfiltered) | Runs `builtin:slack-activity` **through the cron engine** (`runBuiltinsNow`) — recorded on the Cron page, never stacks on a running tick (a running pass ⇒ answer with the feed as it stands). Failed run → 500 `internal` with the cron log's `[cron] error: <msg>` line (else last non-empty line, else `refresh failed`). |
| 6 | `POST /api/v2/slack/conversations/{id}/refetch` | — | conversation | `refetchThread`: thread → `conversations.replies`; DM → `conversations.history(max(2,dm_count))`. Any throw → 409 (`slack rejected the call: <code>` for `SlackApiError`). Missing → 404. |
| 7 | `POST /api/v2/slack/conversations/{id}/replies` | `{text: string (trimmed, min 1), queued?: bool = false}` | `replyResultSchema` `{queued, queued_send, message, permalink}` | Target is ALWAYS the row's own `channel` + `thread_ts` (DM: no thread). `queued:true` → `enqueueSlackSend({task_key: row.jira_key, channel, channel_name, text, thread_ts})`, return the row presented. Else `postMessage`; `{ok:false}` → 409 with the error text; on success `appendMessage` (author = own uid, name/avatar from `users.info`), `recordSent` (task_id NULL), return `message` (snake-cased) + permalink. |
| 8 | `POST /api/v2/slack/conversations/{id}/reply-suggestion` | — | `{reply}` | `streamAgent` with agent `slack_suggest` (user = template with `{slack_context}` → `buildItemContext(row)`), cwd `~/.stackboard/slack-suggest-cwd` (mkdir -p; fallback process cwd), timeout `agent.timeout_sec ?? 120`. **Aborts the child when the client disconnects** (`req.signal`). Error → 500. Caches `suggestion = JSON {"reply": text}`. |
| 9 | `POST /api/v2/slack/conversations/{id}/link-suggestion` | — | `{task_id, task_key, title}` (all nullable) | Delegates to action items' `suggestTaskLink(buildItemContext(row))`. Links nothing. Throw → 500. |
| 10 | `POST /api/v2/slack/conversations/{id}/title-suggestion` | — | `{title}` | `suggestSlackTitle` (§5); files nothing. |
| 11 | `POST /api/v2/slack/conversations/{id}/jira-issue` | `{repo_id?: id\|null, parent_key?: str\|null, auto_start?: bool=false, title?: str\|null, action_item_id?: id, link_jira?: bool=true}` | `{task_key, title, task_id: id\|null, auto_started}` | "Create task". See §2f for the full sequence. `createIssue` throwing → **409** (any error, via `slackConflict`). Local `createTask` failing when there is no Jira key → 400. |
| 12 | `GET /api/v2/slack/queue` | — | `{items: SlackSent[]}` | `status='pending' ORDER BY fire_at ASC, id ASC` (NULL `fire_at` sorts first in SQLite). Whole, not paged. |
| 13 | `POST /api/v2/slack/queue/{id}/approve` | — | `SlackSent` (row re-read) | 404 unknown; 409 `queued send <id> is already <status>` if not pending; then `approveSlackSend`. The row is read back (it distinguishes `sent` vs `failed`). |
| 14 | `POST /api/v2/slack/queue/{id}/cancel` | — | `SlackSent` | Same 404/409; `cancelSlackSend`. Row is kept (`cancelled`). |
| 15 | `GET /api/v2/slack/sent` | `?limit` (def 100, max 500), `?cursor` | `slackSentPageSchema` | `ORDER BY created_at DESC, id DESC`, composite cursor. Returns `[]` if the table is missing. |
| 16 | `GET /api/v2/slack/connection` | — | `{user_token_configured, bot_token_configured, team_id, user_id}` | Booleans from `settings.slack.*_token.trim() != ""` (raw setting, NOT gated on the extension). Ids from cached `auth.test` (null with no/unusable token). **Tokens never on the wire.** |
| 17 | `POST /api/v2/slack/connection-test` | `{user_token: string (trim, min 1)}` | `{user_name, user_id, team_name, team_id, url}` (nullable) | Raw `POST https://slack.com/api/auth.test` with the body's token (unpaced, never stored). Network error / non-JSON → 500; `ok:false` → 409 `slack rejected the token: <error>`. |
| 18 | `GET /api/v2/slack/users` | — | `{items: [{id, name}]}` | `listGroupTeammates()` (10-min cache). Any throw → 409. |
| 19 | `GET /api/v2/slack/emoji` | — | `{items: [{name, url}]}` | `customEmoji()`; `{}` on any failure → empty list (normal). |

### 2b. Connect Slack — the only routes outside `/api` (plus the legacy callback)

Deleting either `/slack/*` route 404s every Connect Slack button (client and `stackboard setup`).

| # | Route | Behaviour |
|---|---|---|
| 20 | `GET /slack/start` | 404 text unless slack ext enabled or `setupPending("slack")`. `base = settings.slack.oauth_broker_url.trim()` minus trailing `/`; empty → `503 {"error":"slack oauth_broker_url not configured (Settings → Slack)"}`. Else `302` to `<base>/slack/oauth/start?return_port=<port of the request URL, default "8442">&state=<mintSlackOauthNonce()>`. The broker accepts **only** `return_port` (a `return_url` gets `400 return_port must be numeric`). |
| 21 | `GET /slack/connected` | Same 404 gate. Serves a static HTML page (`content-type: text/html; charset=utf-8`, `cache-control: no-store`) whose script reads `location.hash` params, **immediately `history.replaceState` to strip the fragment** (tokens), shows `error` if present, else POSTs `{state, user_token, bot_token, team}` as JSON to the same path and renders the result. Copy the page verbatim. |
| 22 | `POST /slack/connected` | 404 gate checked **before** the nonce (a refused POST leaves the nonce unspent). Bad JSON → `400 {"error":"expected a JSON body"}`. `consumeSlackOauthNonce(state.trim())` false → `400 {"error":"Could not verify this connection. Start again from Connect Slack."}`. Empty `user_token` → `400 {"error":"no user token"}`. Else `updateSettings({slack: {...current slack, user_token, bot_token: (body.bot_token ?? "").trim()}})` → `{"ok":true,"team":<team or null>}`. Plain JSON errors (not v2 shape). |
| 23 | `GET /api/slack/oauth/callback` | Same 404 / 503 gates (503 message without the "(Settings → Slack)" suffix). `302` to `<base>/slack/oauth/callback` carrying every incoming query param verbatim (`code`, `state`, or `error`). Registered with Slack as an https localhost URL; the TLS proxy (realtime-cli-packaging) terminates and forwards here. |

### 2c. Jira — `/api/v2/jira` (8 method-routes)

Every Jira error here is **400 `invalid_request`** (unconfigured, unknown key, refused creds);
tests regex the message for `/jira not configured/i` and `/required/i`.

| # | Route | Request | Response | Notes |
|---|---|---|---|---|
| 24 | `GET /api/v2/jira/issues?key=` | `key` required (trimmed) | `jiraIssueSchema` `{key, summary, description, status_name, status_category, issue_type, parent_key, assignee_account_id, assignee_name, assignee_email}` | Live `fetchIssue`; ADF description flattened to text. Missing key → 400 `query parameter \`key\` is required`. |
| 25 | `POST /api/v2/jira/issues` | `{summary (trim,min1), description = "", issue_type?, parent_key?}` | `{key}` | `createIssue`; `parent_key` dropped when `issue_type == "Epic"`. Self-assigns, adds to active sprint. |
| 26 | `POST /api/v2/jira/sync` | — | `{total, created, updated, archived}` | One FULL `runJiraSyncPass()`; `archived` ← pass's `removed`. Missing host/email/token/project → 400 `Jira host, email, api_token, and project_key are all required`. Note: this route does **not** check `jira.enabled` (only the cron does). |
| 27 | `POST /api/v2/jira/connection-test` | `{host, email, api_token, project_key?}` (creds in body, never persisted) | `{account_id, name, email\|null, statuses: [{id, name, category}], status_error\|null}` | `/myself` failure → 400. Status read failure → **200** with `status_error`. No project → `statuses: []`. |
| 28 | `GET /api/v2/jira/slack-link-backfill` | — | `{items: [{task_id, task_title, jira_key, slack_permalink}]}` | Non-archived tasks with both `jira_key` and `slack_permalink` (DB only; works with Jira unconfigured). |
| 29 | `POST /api/v2/jira/slack-link-backfill` | — | `{items: [{jira_key, outcome: "added"\|"skipped"\|"error", error}]}` | `appendSlackLinkToIssue` per candidate; per-row error, never fails the pass. |
| 30 | `GET /api/v2/jira/epics` | — | `{items: [{key, summary}]}` | `SELECT jira_key AS key, title AS summary FROM task WHERE jira_issue_type='Epic' AND jira_key != '' AND jira_key NOT LIKE 'SB-%' ORDER BY jira_key` — archived INCLUDED. DB only. |
| 31 | `POST /api/v2/jira/propose?run=<id>[&cwd=]` | `{cwd?, kind, body (min1), parent?, jira_key?}` | `{queued: true, duplicate, id, kind, jira_key}` | The `jira_propose` MCP tool's door. See §2f. All refusals → 400. |

### 2d. Jira update queue — `/api/v2/jira-updates` (3)

`JiraUpdate` wire = row minus `context_hash`, `fire_at`/`created_at` ×1000.

| # | Route | Request | Response | Notes |
|---|---|---|---|---|
| 32 | `POST /api/v2/jira-updates/{id}/approve` | — | `JiraUpdate` (re-read) | 404 unknown (`queued Jira update <id>`); 409 unless status ∈ {pending, failed}; `approveJiraUpdate`. |
| 33 | `POST /api/v2/jira-updates/{id}/cancel` | — | `JiraUpdate` | Same gates; `cancelJiraUpdate`. |
| 34 | `POST /api/v2/jira-updates/approve-closed` | `{days: int 1..3650, reason?: ≤500, preview?: bool}` | `{tickets, rows, applied, failed, preview}` | `preview` → counts from `closedJiraUpdateCandidates(days)`, writes nothing. Otherwise reason required (400 `a bulk approval needs a reason — it is the only record behind it`). `rows` is counted BEFORE applying. Long-running (TS `maxDuration=300`): give this handler a ≥5 min write timeout. |

### 2e. Notifications, devices, nag, people (8)

| # | Route | Request | Response | Notes |
|---|---|---|---|---|
| 35 | `GET /api/v2/notifications` | `?limit` 1–500 (def 50), `?task_id` positive int | `{items: Notification[], unread}` | `ORDER BY id DESC LIMIT ?` (optional `WHERE task_id=?`). `unread` is the **whole hub's** count even when filtered. Calls `installNotifications()` (idempotent). No cursor — deliberately. |
| 36 | `PATCH /api/v2/notifications` | exactly one of `{read_all: true}`, `{read_id}`, `{read_task_id}`, `{unread_id}` | `{unread}` | Zero or 2+ intents → 400. Precedence in handler: read_all, read_task_id, read_id, unread_id. |
| 37 | `POST /api/v2/notifications/test` | `{type?: NotificationType, taskId?: positive int}` (note camelCase `taskId`) | `Notification` + `fcm: {configured, reason, results: [{device_id, token_tail, ok, error, pruned}]}` | Unknown task → 404. Title: `Test Notification — This Is What StackBoard Alerts Look Like` (or `Test Notification (<type>) — …`). `createNotification({…, deliverNow:true})`; null (muted category) → 409 `the <type> notification category is muted, so nothing was written or sent`. Then `await deliverPush(row)` (skips the grace window). Unknown `type` → 400. |
| 38 | `GET /api/v2/notifications/devices` | — | `{items: [{id, token_tail, platform, label, created_at}]}` | `token_tail` = last 12 chars. Token NEVER returned whole. `ORDER BY created_at DESC, id DESC`. |
| 39 | `POST /api/v2/notifications/devices` | `{token (min1), platform?: str\|null, label?: str\|null}` | device | Upsert on token (`platform` default `"unknown"`). |
| 40 | `DELETE /api/v2/notifications/devices` | JSON body, exactly one of `{id}` / `{token}` | `{deleted: true}` | By id: unknown → 404 `fcm device`. By token: idempotent. A DELETE **with a body** — make sure the Go mux reads it. |
| 41 | `GET /api/v2/nag` | — | `{playing, sound, background_only}` | Desired loop state computed fresh (§4). |
| 42 | `GET /api/v2/people` | `?refresh=1` | `peopleSchema` `{me, people, sources: {jira, slack, github, meetings}, summarizing}` | Derived view cached 5 min; `tier`/`summary` read fresh. `refresh=1` rebuilds the view and **starts** a summary pass without awaiting it (direct agent call, not a flow), answering `summarizing: true`. |

### 2f. The two long handlers, step by step

**`POST …/conversations/{id}/jira-issue`** (route #11):
1. 404 if no row. `repoIds = [repo_id]` if number. `epicKey = parent_key.trim() || nil`.
2. `forItem = action_item_id ? getActionItem(id) : nil`; `description = forItem ? briefFor(forItem) : buildItemContext(row)`.
3. `title = body.title.trim() || forItem.title || suggestSlackTitle(row, description)`.
4. `jiraDescription = settings.jira.created_task_description_template.replaceAll("{slack_conversation}", description)`.
5. If `link_jira`: `createIssue({summary: title, description: jiraDescription, parentKey: epicKey, slackPermalink: row.permalink})` → key (any error → 409).
6. Mirror locally (in a try): defaults `assigneeEmail = settings.jira.email || null`, `parentKey = epicKey`; if key: best-effort `fetchIssue(key)` to fill assignee/type/parent/summary/description. `createTask({title, description, repoIds, jiraKey: key ?? undefined (→ local SB-n), assignee*, issueType, parentKey, slackPermalink})`; `key = task.jira_key`; `setPastebin(task.id, taskDescription)` if non-blank; close action item(s). On failure: if no key → 400, else swallow (next sync imports).
7. `setJiraKey(row.id, key)` unless (`forItem` AND row already has a key).
8. `auto_start && taskId && repoIds` → fire-and-forget goroutine: `provisionTaskWorkspaces`, `moveTask(→in_progress)`, `onColumnChange(…, "in_progress")`, `wake({rule:"slack_conversation", taskId, autoRestartPty:true, prompt: settings.slack_conversation.prompt_template.replaceAll("{slack_conversation}", description), reason:"investigate Slack conversation", injectOnly, notify})`. `auto_started` is optimistic.
9. Respond `{task_key: key, title, task_id, auto_started}`.

**`POST /api/v2/jira/propose`** (route #31):
1. Task = `getTask(getRun(?run).task_id)` if `?run` is digits, else `getTaskByCwd(body.cwd ?? ?cwd)`. None → 400 `no calling task — this tool runs inside a task session`. The task is NEVER taken from the body.
2. `named = jira_key.trim()`; if set and not `^[A-Z][A-Z0-9_]*-\d+$` → 400 `<key> is not a Jira issue key`.
3. `jiraKey = kind=="create" ? parent.trim() : kind=="bulk_approve" ? (task.jira_key ?? "task-<id>") : (named || task.jira_key || "")`. Empty → 400 (`a new issue needs \`parent\` — the epic key to file it under` / `this task is not attached to a Jira issue — name one in \`jira_key\``).
4. kind ∉ {create, bulk_approve} and key starts `SB-` → 400 `<key> is a local SB- key, not a real Jira issue`.
5. `queueJiraUpdate` (§4/§6 rules); its Error → 400 with the message.

### 2g. Adjacent routes implemented by this subsystem's code, owned by other route groups

| Route | Owner | Calls into |
|---|---|---|
| `POST /api/mcp/slack?run=&cwd=` (the `slack_post` MCP tool) | agent-driver (`/api/mcp/*`) | `linkedConversationsForKey`, `channelForRepo`, `openImChannel`, `enqueueSlackSend`. Body `{cwd?, text, channel?, thread_ts?}`; legacy JSON `{error}` 400s; reply `{ok:true, queued:true, id, channel, fireAt}` (**fireAt = epoch secs**, camelCase). A task linked to Slack may only reply to one of its linked threads (default: the OLDEST). Bare user id `U…/W…` → `conversations.open` to a DM channel. |
| `GET/POST /api/v2/tasks/{id}/slack-threads` | tasks-workspaces | `addThreadByLink`, `linkedConversationsForKey`, `commentSlackLinkOnIssue`, presenters. |
| `GET/POST /api/v2/tasks/{id}/jira-updates`, `POST …/jira-updates/{approve,cancel}`, `GET/POST /api/v2/tasks/{id}/jira-comments` | tasks-workspaces | `proposeJiraUpdates`, `queueJiraUpdate`, `listTaskJiraUpdates`, `approveTaskJiraUpdates` (→ `{applied, failed, cancelled:0, items}`), `cancelTaskJiraUpdates`, `fetchComments`, `commentAdfOnIssue`. |
| `POST /api/v2/outbound/cancel`, `GET /api/v2/outbound*` | github-outbound | `cancelSlackSend`, `cancelJiraUpdate`; UNIONs `slack_sent` and `jira_update`. |
| `POST /api/v2/tasks/{id}/review-request` (ask for review) | github-outbound (`lib/review_request.ts`, `review_cc.ts`) | `postMessage`, `triggerWorkflow`, `renderMessage`, `renderAskReviewComment`, `channelForRepo`, `slackAppLink`, `slackTeamId`, `recordSent`. |

---

## 3. Data

### 3a. Tables this subsystem owns (DDL is in `lib/db.ts`, authoritative)

**`slack_activity`** — one row per tracked conversation.
`id PK AUTOINCREMENT, dedup_key TEXT NOT NULL UNIQUE, kind TEXT NOT NULL, channel TEXT NOT NULL, channel_name, author, author_name, text TEXT NOT NULL DEFAULT '', permalink, ts TEXT NOT NULL, thread_ts, created_at INT NOT NULL DEFAULT unixepoch(), fetched_at INT NOT NULL DEFAULT unixepoch(), read_at INT, resolved_at INT, suggestion TEXT, jira_key TEXT, messages TEXT, proposed_ts TEXT`; index `(read_at, created_at DESC)`.
- `dedup_key`: `"<channel>:<thread_ts>"` for threads (kinds `mention|participating|channel`), `"dm:<channel>"` for DMs.
- `created_at` = the NEWEST message's moment (secs, `floor(Number(ts))`), not insert time.
- `jira_key` is really the linked **task key** (may be a local `SB-n`). Linked rows survive retention.
- `messages` = JSON array, **camelCase**, read by other subsystems (action items, people, IRE summary): `[{"author": str|null, "authorName": str|null, "authorAvatar": str|null, "text": str, "ts": str, "attachments"?: [{"color": str|null, "text": str}], "reacted"?: true}]` — `attachments` omitted when empty, `reacted` only when true. Keep key names and omission rules.
- `suggestion` = JSON `{"reply": "<text>"}`.
- `proposed_ts` is written by action items (the proposer watermark), not by this subsystem.

**`slack_sent`** — the outbound log AND the send queue.
`id PK, task_id INT REFERENCES task(id) ON DELETE SET NULL, task_key, channel NOT NULL, channel_name, text NOT NULL, thread_ts, ts, permalink, status TEXT NOT NULL DEFAULT 'sent' (pending|sent|cancelled|failed), fire_at INT (secs; NULL = approval-only or resolved), error TEXT, created_at`; index `(created_at DESC)`.

**`slack_user`** — on-disk `users.info` cache. `id TEXT PK, name, avatar, email, is_bot INT (NULL unknown), fetched_at`. TTL 7 days on read. Only written when `name` or `is_bot` is known.

**`jira_update`** — Jira update queue.
`id PK, task_id INT NOT NULL REFERENCES task(id) ON DELETE CASCADE, jira_key TEXT NOT NULL, kind TEXT NOT NULL, body TEXT NOT NULL, context_hash TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending', fire_at INT, error TEXT, created_at`; index `(task_id, status)`. Kinds (ordered — the order is semantic, see approve-by-ticket): `title, description, comment, parent, status, create, bulk_approve`. For `create`, `jira_key` = the parent EPIC; for `bulk_approve`, `jira_key` = task key or `task-<id>`.

**`notification`** — the hub, never pruned.
`id PK, task_id INT REFERENCES task(id) ON DELETE CASCADE, run_id INT, type TEXT NOT NULL, title TEXT NOT NULL, created_at, read_at INT, action_item_id INT (no FK)`.
Types: `session_stopped, ask_user_question, session_crashed, pr_merged, ci_failed, auto_start, morning_warm, compacted, research_round (legacy), action_items, oneshot_failing, memecho (legacy), extension, extension_setup, bulk_approved, test`. Legacy values must stay readable (rows are schema-validated on the way out).

**`fcm_device`** — `id PK, token TEXT NOT NULL UNIQUE, platform TEXT NOT NULL DEFAULT 'unknown', label, created_at`.

**`person_summary`** — `person_id TEXT PK, tier TEXT NOT NULL, headline TEXT NOT NULL DEFAULT '', items TEXT NOT NULL DEFAULT '[]', sources TEXT NOT NULL DEFAULT '[]', input_hash TEXT NOT NULL, generated_at`. `items` JSON = `[{title, summary, evidence: [{kind, where, who, text, link, at(ms)}]}]`; `sources` JSON = `["ticket","slack",…]`. A row with `items == []` is a bookmark (asked, nothing citable) — never served as a summary.

### 3b. Tables it writes but does not own

- **`task`** (tasks-workspaces owns): the Jira sync INSERTs `(title, description, column_id ∈ {done, backlog}, jira_key, jira_assignee_account_id, jira_assignee_name, jira_assignee_email, jira_issue_type, jira_parent_key, jira_in_sprint)` — `seen_at` deliberately omitted so it is NULL (the NEW badge) — and UPDATEs the same fields + `updated_at=unixepoch()` (never `column_id`), `jira_in_sprint` (bulk clear on full pass; set to 1 in `onColumnChange`), `archived`. `jira_update` apply writes title/description/parent via tasks' setters.
- **`action_item`**: `createNotification` INSERTs `(kind='other', title, detail, source='notification', source_ref=<notification id>, source_link)`; `markUnread` re-opens (`status='pending', resolved_at=NULL`); `closeNotificationItems` closes (`status='done'`).
- **`flow_trigger_state`**: key `slack:<channel>` = newest Slack ts offered to `slack.message` flows (via `getFlowState`/`setFlowState`).

### 3c. Tables it reads

`task` (incl. archived, `orchestrator` JSON blob `kind`), `repo.remote_url` (org suffixes), `pr_snapshot (url, title, author, state, reviews_json, comments_json, checked_at)`, `gmail_thread (subject, link, messages, fetched_at)`, `action_item (status, source, kind, source_ref)` for hot-tier ordering, `agent_run` (via `getRun`, `latestRunForTask`).

### 3d. Settings (`settings.json`, read fresh on every call — tests PATCH and expect immediate effect)

- `slack.user_token`, `slack.bot_token` (WRITTEN by `POST /slack/connected`), `slack.oauth_broker_url`, `slack.default_channel`, `slack.channel_overrides{repo→channel}`, `slack.agent_post_suffix` (default `🤖 Reviewed by {me}`), `slack.send_delay_minutes` (10), `slack.send_on_timeout` (`hold`|`post`|`reject`, default `hold`), `slack.created_task_reply_template` (client renders it), `slack.message_template` / `reask_message_template` / `ask_review_comment_template` / `review_workflows` (review-request callers), `slack.activity.{dm_count:5, fetch_days:7, retention_days:10, exclude_app_dms:true, usergroup_whitelist:[], usergroup_blacklist:[], channels:[]}`.
- `slack_conversation.{inject_only, notification, prompt_template}`.
- `jira.{enabled, host, email, api_token, project_key, board_id (WRITTEN by the full sync when discovered), status_map{column→Jira status name}, linked_task_comment_template ("Also linked to {slack_link}"), created_task_description_template ("{slack_conversation}\n\nSlack thread: {slack_link}"), agent_comment_suffix, blocked_comment_template ("Blocked due to: {reason}"), update_delay_minutes (10), update_on_timeout (hold), update_on_done (true)}`.
- `notifications.{mac_enabled, notification_sound, nag_enabled, nag_sound, nag_quiet_seconds (30), nag_delay_seconds (10), nag_max_seconds (null), nag_background_only, push_delay_seconds (5), fcm_service_account (default $STACKBOARD_FCM or ~/.stackboard/fcm-service-account.json), categories{type→bool}, category_sounds{type→sound}}`, plus top-level `away`.
- `people.{individual: [person id], grouped: [person id]}`.
- `extensions.disabled` (via `extensionEnabled("slack"|"jira"|"google")`), `flows` (watched `slack.message` channels via `resolveFlows`), agents (`resolveAgents`: `slack_suggest`, `slack_title`, `slack_link`, `jira_update`, `people_summary`), launchers.

### 3e. Files under `~/.stackboard` (or env overrides)

| Path | Access | Notes |
|---|---|---|
| `db.sqlite` (`STACKBOARD_DB`) | rw | WAL; tests write rows into it directly with another SQLite handle. |
| `settings.json` (`STACKBOARD_SETTINGS`) | rw | Two writers here (Slack tokens, Jira board_id). |
| `fcm-service-account.json` (`STACKBOARD_FCM` / setting) | r | Secret; never returned, never committed. Re-checked on every send until the SDK initialises once. |
| `meet/*.md` (`STACKBOARD_MEET_DIR`) | r | Meet transcripts; date read from the file STEM `-YYYY-MM-DDTHH-MM-SS`; lines `**Speaker**: text`, `**You**` = the user; line 1 `# <title> — <date>`. |
| `slack-suggest-cwd/` | mkdir | Empty scratch cwd for the reply-suggestion agent. |

---

## 4. Background work

### 4a. Builtin cron jobs (cron engine is orchestrator-flows; this subsystem supplies `run(log)`)

| Key | Seed schedule | Run | Owner ext |
|---|---|---|---|
| `builtin:slack-activity` | `* * * * *` | `fetchActivity(log)` — throws if no user id (failed run shows the hint) | slack |
| `builtin:slack-queue-sweep` | `* * * * *` | `sweepSlackQueue(log)` | slack |
| `builtin:jira-sync` | `*/5 * * * *` | `runJiraSyncCron(log)` | jira |
| `builtin:jira-update-queue-sweep` | `* * * * *` | `sweepJiraUpdateQueue(log)` | jira |
| `builtin:people-summary` | `0 */3 * * *` | `summarizePeople({viaFlow: true, log})` | jira |

The cron's `running` guard skips a tick when a pass overruns (a quiet Slack minute is ~40 s
paced). `ensureBuiltins` seeds a schedule on first insert only.

**`fetchActivity` — one pass, in order** (all limits verbatim):
0. `uid = slackUserId()` or throw `slack user_token not configured (set it in Settings)`. `repollCap = min(150, max(15, round(15 × minutesSinceLastPass)))` (first pass: 150). Windows: `fetchDays = max(1, floor(fetch_days) || 7)`, `retentionDays = max(1, floor(retention_days) || 30)`, `dmCount = max(0, floor(dm_count))`, `after = ISO date of now − (fetchDays+1) days`.
1. **Retention**: `DELETE FROM slack_activity WHERE created_at < ? AND jira_key IS NULL` (retentionCutoff).
2. **Discovery** (`SEARCH_COUNT=100`, page 1): `search.messages "<@uid> after:<date>"` (skip matches authored by uid; `missing_scope` → throw `slack token is missing the search:read scope — re-authorize the Slack app to enable the activity feed`) → kind `mention`; for each tracked usergroup (`(member ∪ whitelist) − blacklist` by normalised handle, from `usergroups.list`; failure ⇒ none): `search.messages "<groupId> after:<date>"`, keep matches whose text matches `<(?:!subteam\^|@)<id>(?:\|[^>]*)?>` (case-insensitive) and not authored by uid → `mention`; `search.messages "from:me after:<date>"` keeping threaded C/G-channel matches → `participating`; per watched channel (normalised, deduped) `search.messages "in:#<name> after:<date>"` keeping matches whose `channel.name` normalises equal → `channel`. First insertion wins the kind (so mention > participating > channel). Skip `mpdm-` channels here. Thread root from `thread_ts`, else the permalink's `?thread_ts=`, else `ts`. Per thread track `maxTs`; skip the `conversations.replies` (limit 50) if `knownTs[dedup_key] >= maxTs` (`knownTs` = stored `created_at`). Fallback when replies fails: the matched message alone.
3. **Late-reply re-poll**: verbatim
   ```sql
   SELECT channel, thread_ts, channel_name, kind FROM slack_activity a
    WHERE kind IN ('mention','participating','channel') AND thread_ts IS NOT NULL AND created_at >= ?
    ORDER BY EXISTS (SELECT 1 FROM action_item i WHERE i.status='pending' AND i.source='slack'
                       AND CAST(i.source_ref AS INTEGER) = a.id) DESC, fetched_at ASC
    LIMIT ?   -- retentionCutoff, repollCap
   ```
   skip ones discovered this pass and `mpdm-` names; failures `continue`; permalink passed as null (kept).
4. **DMs** (if `dmCount > 0`): hot DMs = `kind='dm'` rows with a pending `source='slack' AND kind='reply'` item (same CAST join), `ORDER BY fetched_at ASC LIMIT 10`. Candidates: `search.messages "is:dm after:<date>"` paged (≤10 pages of 100); per page take each conversation's FIRST (newest) match if `hot` or `ts > dmSeenTs[id]`; stop when a page added nothing or came back short. Per candidate: `conversations.history(id, max(2, dmCount))` (failure: count + log `dms: <id> history failed (…)`, continue); `dmSeenTs[id] = max(searchTs, newest history ts)`; `exclude_app_dms && latest.bot_id` → `DELETE … WHERE dedup_key='dm:<id>'`; no `latest.user` → skip; `mine = latest.user == uid` and no existing row → skip (never CREATE a row for a DM answered by the user); `latest.ts < fetchCutoff` → skip. Fold thread replies for every parent carrying `latest_reply` (`conversations.replies`, merge by ts, sort). Label: 1:1 = other person's name (`users.info`); group DM = `mpdm-a--b--c-1` → `"a, b, c"`, and **delete stale thread-keyed rows** `WHERE channel=? AND kind IN ('mention','participating') AND jira_key IS NULL`. Upsert `{dedup_key:"dm:<id>", kind:"dm", thread_ts:NULL, permalink:NULL, created_at: latest ts, latest_is_mine: mine}`.
5. **Upsert all** (`upsertThread`, §6) → inserted keys + touched keys.
6. Best-effort: action items' `proposeFromSlackActivity(touchedIds, insertedIds, log)`, then `sweepRepliedSlackItems()` (every pass), then `sweepSlackFlowTriggers(log)`.

**`sweepSlackFlowTriggers`**: channels = enabled flows with `event == "slack.message"` and a `conditions.slackChannel`, deduped. Per channel: `conversations.history(channel, 50)`; first sight (no `slack:<channel>` state) ⇒ seed cursor `max(now, newest ts)` and fire NOTHING. Else fold replies of parents whose `latest_reply > cursor`; fresh = ts > cursor, oldest first; for each call `runFlowsForEvent("slack.message", {channel, message: matchableText, thread: "<user>: <text>" lines, permalink: slack://… or "<channel>:<ts>", author, ts})`; **stop after the first message that fired** a flow; always advance the cursor to `max(maxTs, cursor)`.

**`runJiraSyncCron`**: skip (logged) unless `jira.enabled` and host/email/token/project set. Full pass if `now − lastFullPassAt ≥ 1h` (0 after boot ⇒ first pass is full), else incremental with `sinceMinutes=15`. Non-OK → throw (so `lastFullPassAt` is not advanced and the full pass retries next tick). Log `full|incremental(15m) seen= created= updated= archived=`.

**Queue sweeps** (`sweepSlackQueue`, `sweepJiraUpdateQueue`): `hold` → log `holding for approval`, return (also parks rows queued earlier with a `fire_at`). Else select `status='pending' AND fire_at <= now ORDER BY fire_at, id`; `reject` → cancel each (`rejected N`); `post` → send/apply each (`sent N, failed M` / `applied N, failed M`).

### 4b. In-process timers

- **Push grace**: `createNotification` → `schedulePush(row)`: `push_delay_seconds <= 0` → deliver now; else a one-shot timer (unref'd; lost on restart) that re-reads `read_at` and delivers only if still unread (`stillUnread`).
- **Nag hold timer**: `syncNag` reschedules itself after `holdRemainingMs` (max of start-delay remainder and post-read quiet remainder).
- **Nag max timer**: when playing and `nag_max_seconds > 0`, a timer emits `nag.state {playing:false}` at the cap.

### 4c. Event bus

Emits (payloads verbatim — the legacy SSE `/api/events/stream` ships them raw; `/api/v2/events` maps them to resource frames):

| Event | Payload | v2 resource |
|---|---|---|
| `slack.queue_changed` | `{pending}` (count of `slack_sent` pending) | whole `slack_queue` |
| `jira_update.queue_changed` | `{taskId, pending}` (that task's pending count) | `jira_update` id=taskId |
| `notification.created` | full row (secs) + `action_item_id`, `orchestratorProjectId`, `unread`, `toast` (=`mac_enabled`), `toastSilent` (=`away`), `toastSound` (category override else `notification_sound`) | `notification` id, change=created |
| `notification.read` | `{ids, unread}` — markRead/markAllRead, only on a real change | whole `notification` |
| `notification.resolved` | `{ids, unread}` — server-side resolution | whole `notification` |
| `notification.resurfaced` | `{id, unread}` | `notification` id |
| `notification.silenced` | `{seconds}` | whole `nag` |
| `nag.state` | `{playing, sound, backgroundOnly}` | whole `nag` |
| `action_item.changed` | `{pending}` (all pending items) | whole `action_item` |
| `people.changed` | `{}` — when a summary pass starts AND ends | whole `people` |
| `task.changed` | `{taskId}` — jira-sync creations (after commit), `onColumnChange` setting `jira_in_sprint`, an applied non-comment/non-create `jira_update` | (tasks) |

Subscribes (`installNotifications`, installed once per process; called from boot restore AND every `GET /api/v2/notifications`):
- `pr.merged {taskId, url, title}` → skip if task missing, an orchestrator **child** card, or `mergedHere.delete(url)` was true; else `pr_merged` `PR Merged: <title || sessionTitle>`.
- `task.column_changed {taskId, column}` → `done|obsolete` ⇒ `markTaskNotificationsRead(taskId)`.
- `ci.failed_on_pr {taskId, workflowName, prTitle, prUrl}` → `ci_failed` `CI <wf> Failed On <owner/repo#n | prTitle | sessionTitle>`.
- `oneshot_run.created` → `oneshotFailureStreak()`; `< ONESHOT_FAIL_THRESHOLD` ⇒ if 0 failures `clearOnce("oneshot_failing","Agent LLM calls failing")`; else `createNotification({type:"oneshot_failing", once:"Agent LLM calls failing", title:"Agent LLM calls failing — <n> in a row (<agentId>: <reason[:120]>)"})`.

### 4d. In-memory state (single process; see §6 "strangler" trap)

Slack pace map (method → last claimed slot ms); `dmSeenTs` and `lastPassAt` (fetch pass); caches keyed by token: team id, `{userId, handle}`, teammates (10-min TTL), subteam map, custom emoji, per-process `users.info` map; OAuth nonce `{value, at}`; Jira `cachedMyself` (process lifetime — never invalidated), sprint field id per host, active sprint id (60 s), `lastFullPassAt`; people index (5 min) and running summary pass; `mergedHere` (url → ms, 1 h TTL); FCM messaging handle + warned-once flag; nag `startedAt` + two timers.

---

## 5. External processes and remote APIs

**No CLI is spawned directly by this subsystem.** Model calls go through agent-driver:
- `streamAgent` (reply-suggestion) spawns the launcher's `claude` as `claude -p <user> --output-format stream-json --verbose --system-prompt <system> --no-session-persistence [--bare] --settings '{"env":…}'` in `~/.stackboard/slack-suggest-cwd` with the launcher env.
- `runOneShot` (`slack_title`, `jira_update`, `slack_link`) and `runOneshotAgent` / `runBuiltinFlow("people_summary")` — API-typed launcher (Anthropic Messages API) or `claude -p --bare --output-format json`. The people test points an `anthropic-api` provider at a local stand-in server.
- `ghAccountLoginsSync()` (people "me" GitHub login) is github-outbound's cached `gh` call.

**Slack Web API** (`https://slack.com/api/<method>`, user token as `Authorization: Bearer xoxp-…`, every call through `slackFetch`):

| Method | Verb / params | Rate (calls/min) |
|---|---|---|
| `auth.test` | POST | 100 |
| `chat.postMessage` | POST JSON `{channel, text, unfurl_links:true, thread_ts?, reply_broadcast?}` | 60 |
| `chat.getPermalink` | GET `?channel&message_ts` (best-effort after a post) | 50 |
| `conversations.open` | POST JSON `{users}` (needs `im:write`) | 50 |
| `conversations.history` | GET `?channel&limit` | 50 |
| `conversations.replies` | GET `?channel&ts&limit` | 50 |
| `reactions.add` | POST JSON `{channel, timestamp, name}`; `already_reacted` is success | 50 |
| `search.messages` | POST `?query&count&page&sort=timestamp&sort_dir=desc` (needs `search:read`) | 20 |
| `usergroups.list` | GET `?include_users=true&include_disabled=false` | 20 |
| `emoji.list` | GET; resolve `alias:` chains (depth ≤5), keep only `http(s)` URLs | 20 |
| `users.info` | GET `?user` → name = profile.display_name ‖ profile.real_name ‖ real_name ‖ name; avatar = image_72 ‖ image_48; email lowercased; `is_bot` | 100 |
| (any other) | — | 20 (default) |

Also: **Slack workflow webhooks** (`hooks.slack.com/triggers/…`, POST JSON, no token — the URL is the credential; still through `slackFetch` for 429 backoff) and the **OAuth broker** at `settings.slack.oauth_broker_url` (`/slack/oauth/start`, `/slack/oauth/callback`; it holds the client secret and returns tokens in the URL fragment of `http://localhost:<return_port>/slack/connected`). `POST …/connection-test` and the status probe (google-monitoring-extensions) call `auth.test` UNPACED with raw fetch.

**Jira Cloud** (`settings.jira.host`, `Authorization: Basic base64(email:api_token)`, `content-type`/`accept: application/json`; non-2xx → error `jira <status>: <first 300 chars of body>`):
- `GET /rest/api/3/myself`; `GET /rest/api/3/field` (find custom `com.pyxis.greenhopper.jira:gh-sprint`); `GET /rest/api/3/project/{key}/statuses` (dedupe by name, sort by name, `category = statusCategory.name ‖ key`).
- `GET /rest/api/3/search/jql?jql&fields=summary,description,status,assignee,issuetype,parent[,<sprintField>]&maxResults=100[&nextPageToken]` — ≤20 pages; stop on `isLast` or no token. JQL verbatim: full `project = "<KEY>" AND ((sprint in openSprints() AND sprint not in futureSprints()) OR assignee = currentUser()) ORDER BY updated DESC`; incremental `project = "<KEY>" AND updated >= "-<ceil(min)>m" ORDER BY updated DESC`. `inSprint` = any sprint entry with `state == "active"`.
- `GET/PUT /rest/api/3/issue/{key}` (`?fields=summary,description,status,assignee,issuetype,parent`, `?fields=status`, `?fields=description`; PUT `fields.summary` / `fields.description` (ADF doc) / `fields.parent {key}|null`); `POST /rest/api/3/issue` (`project.key, summary, description ADF, issuetype.name ("Task" default), parent?, assignee.accountId = myself`).
- `GET/POST /rest/api/3/issue/{key}/transitions`; `GET/POST /rest/api/3/issue/{key}/comment?maxResults=100`; `DELETE /rest/api/3/issue/{key}/comment/{id}`.
- Agile: `GET /rest/agile/1.0/board?projectKeyOrId=<k>[&type=scrum]`, `GET /rest/agile/1.0/board/{id}/sprint?state=active` (raw fetch; non-2xx ⇒ "no sprint"), `POST /rest/agile/1.0/sprint/{id}/issue {issues:[key]}`; Greenhopper `GET /rest/greenhopper/1.0/xboard/work/allData.json?rapidViewId=<board>&selectedProjectKey=<k>` (board-visible keys, honours "days in done").
- Confluence (same host/auth; used by tasks-workspaces via `fetchConfluenceTitle`, `copyConfluencePage`, `jiraSiteHost`): `GET /wiki/api/v2/pages/{id}[?body-format=storage]`, `GET /wiki/rest/api/content/{id}`, `POST /wiki/api/v2/pages {spaceId, status:"draft", title:"Copy of …", body:{representation:"storage", value}}` → url `_links.base + (_links.editui ‖ webui)`.

**FCM**: firebase-admin `sendEachForMulticast({tokens, data: <all-string map>, notification: {title}, android: {priority: "high"}, apns: {payload: {aps: {sound: "default"}}}})` under app name `stackboard`, credentials from the service-account JSON (OAuth2 → `fcm.googleapis.com` HTTP v1).

---

## 6. Invariants and traps the Go port MUST preserve

Slack — pacing and the feed (`docs/claude-notes.md` § Integrations, notifications and the two push channels; `lib/slack_rate.mjs`; `lib/slack_activity.ts`):
- **"Every Slack request is paced"** through one `slackFetch`; the slot is claimed **before** the caller waits (`earliest = last + 60000/perMin; state = max(now, earliest); wait = max(0, earliest − now)`), so two concurrent callers take distinct slots; no idle credit is banked. [slack_rate.mjs]
- On 429: push the **method's whole queue** to `now + retry-after×1000` (missing/garbage header ⇒ 1 s), sleep that + 250 ms, retry up to 4 times, then hand the 429 back. [slack_rate.mjs]
- Pacing failures used to be **silent**: a bare `catch { continue }` turned 429s into "idle DM". The DM step's history failures must be COUNTED and logged (`N unreadable`). [notes]
- **DM candidates come from `search.messages "is:dm after:<date>"`, never `conversations.list`** (418 DMs ⇒ 429 at call ~270, stale tail every run). Page until a page is short or adds nothing; 10-page runaway guard. [notes]
- Incremental every-minute pass: `knownTs` skip, `dmSeenTs` skip (empty after boot ⇒ full walk), re-poll budget is per **minute** (15/min scaled by time since last pass, cap 150), **hot first** (pending action item) out of the same cap. [notes]
- **A DM whose newest message is the user's own refreshes the row it already has** (`latest_is_mine: true`, no resurface) but never creates one; otherwise "I already answered" stays pending forever. [notes]
- **"An EMOJI is a reply"**: a stored message gets `reacted: true` when the user's own id is in any `reactions[].users`; DMs with a pending `reply` item are re-read every pass regardless of `dmSeenTs` (≤10, stalest first) because a reaction is never indexed. [notes]
- Group mentions search the subteam **id** and must use the full `fetch_days` window (a current-day scope dropped every ping that landed while the host slept). [slack_activity.ts]
- Group DMs (`mpdm-`) are owned by the DM path only: skipped by discovery and re-poll; the DM upsert deletes their stale thread-keyed `mention|participating` rows (`jira_key IS NULL`). Order matters: step 3 must not resurrect what step 4 deleted. [slack_activity.ts]
- Retention never deletes a linked row (`jira_key IS NULL` guard). [slack_activity.ts]
- `upsertThread`: `INSERT OR IGNORE`; on conflict UPDATE text, `permalink = COALESCE(?, permalink)`, channel_name, author, author_name, thread_ts, messages, `fetched_at=unixepoch()`, and **clear `read_at` and `resolved_at` only when `NOT latest_is_mine AND new created_at > OLD created_at`**, then set `created_at`. Then `healThreadDuplicates` (mention rows only): delete other `kind='mention'` rows in the same channel whose key-ts is one of this thread's message ts. [slack_activity.ts]
- Message flattening rules: a BOT's `rich_text` body REPLACES `text` (human rich_text is not flattened — it would double); section/header blocks appended; attachments → `{color, text}` from pretext / `*<title_link|title>*` / text / blocks / `*field*\nvalue`, fallback `fallback`, empty dropped; mentions rewritten `<@U…>`→`<@U…|Name>`, `<!subteam^S…>`→`<!subteam^S…|@handle>`. [slack_activity.ts]
- `ts` / `thread_ts` are **opaque strings** on the wire and in queries — never normalise them to numbers. [docs/api_v2/slack.md]
- Composite cursor `"<created_at secs>.<id>"` with `ORDER BY created_at DESC, id DESC` (also for `linked=1`): `created_at` ties are routine. Test seeds three rows sharing one second. [docs/api_v2/slack.md]
- Error mapping: Slack rejection (no token, scope, bad channel) → **409 conflict**; Slack unreachable / non-JSON → 500; feed refresh failure → 500; missing row → 404. [docs/api_v2/slack.md]
- Empty user token (or slack ext disabled) short-circuits every Slack call BEFORE any network I/O — the conformance suite relies on this to exercise unhappy paths with no Slack (`postMessage → {ok:false,"slack user_token not configured"}`, `listGroupTeammates → not_configured`, ids → null). Nothing is cached on an empty token. [test/api-v2/slack.test.mjs]
- `escapeSlackText` for `{pr_title}`/`{jira_title}`: HTML-escape `& < >` and insert U+200B after the opening colon of `:word:` so Slack does not emoji-ify it. [slack.ts]
- `prReviewThread`: the PR URL must be followed by a non-digit (`…/pull/75` ⊂ `…/pull/751`). [slack_activity.ts]

Slack send queue and badge (§ Integrations; `agent_suffix` notes):
- **"Nothing AI-generated leaves on a timer by default"**: `send_on_timeout=hold` ⇒ `fire_at = NULL`, sweep returns immediately. `post|reject` ⇒ `fire_at = now + max(0, round(delay×60))` (non-finite delay ⇒ 10; a legit 0 is kept). [slack_queue.ts]
- Atomic claim `UPDATE … SET status='sent' WHERE id=? AND status='pending'` BEFORE posting (approve racing the sweep cannot double-post); failure flips to `failed` + `error`. [slack_queue.ts]
- The agent badge is appended **at SEND time, never at queue time**; `{me}` = `@<auth.test user handle>`, stored as typed — `PostMessage` links it (and every other `@handle`: member, usergroup, @here/@channel/@everyone) to Slack's `<@U…>`/`<!…>` form on the way out (`Client.Mentions`); asked of Slack only when the suffix contains `{me}`; with no handle the placeholder and its "by" are dropped (`withAgentSuffix`). A `slack_reply` task's message stays bare. On success the stored `text` becomes the badged text. [slack_queue.ts, notes § agent_suffix]
- Every state change emits `slack.queue_changed {pending}` (badge + Send page ride it). Manual sends skip the queue but are `recordSent` (also emits). [notes]

Connect Slack (§ The React deletion; `lib/slack_oauth_nonce.mjs`):
- The nonce is **host-owned**; it must not move to the client (debug and release app builds use different preference domains and several installs claim the URL scheme). [notes]
- **"The nonce is consumed on a MATCH only"** — burning it on a mismatch lets any local page kill a handshake in flight. 10-min TTL; expired ⇒ cleared + false; empty state never matches; minting abandons the previous attempt. (The comment in `connected/route.ts` saying "consumed whatever the answer" is stale; the leaf is authoritative.) [slack_oauth_nonce.mjs]
- The withdrawn-extension 404 is checked before the nonce. The connected page strips the fragment from history before doing anything. A POST without `bot_token` **clears** the stored bot token (the merge writes `""`) — preserve or consciously fix in both. [connected/route.ts]

Jira mirror (§ Integrations; `lib/jira.ts`, `lib/jira_sync.ts`):
- **`SB-` keys are local-only and never round-trip to Jira** — every hook, link comment, propose and backfill checks it. [jira.ts]
- `onColumnChange`: transition only if the current status differs (several columns map to one status — no "In Progress → In Progress" history noise); a status_map name the workflow lacks logs the offered transitions; **one comment, only for `blocked` with a non-empty reason AND template**; any non-backlog move ⇒ ensure issue in the active sprint and set `jira_in_sprint=1` (never cleared by moving back); `done` + `update_on_done` ⇒ `proposeJiraUpdates` (still behind the queue). Every Jira failure swallowed — the board move already happened. [jira.ts, blocked_comment.ts]
- `onTitleChange` / `onParentChange` THROW on Jira failure (caller surfaces it); a local `SB-` parent stays local. [jira.ts]
- **Scope is the active sprint + the user's own tickets** on a full pass; the incremental pass stays project-wide (only way to see a ticket LEAVE scope) and files a NEW card only when `inSprint` or assigned to `myself` (null myself ⇒ sprint only). `ORDER BY updated DESC` is required for stable paging. [notes, jira.ts]
- Cadence: full pass hourly + first pass after boot, otherwise `updated >= "-15m"` (window wider than the 5-min cadence on purpose). **Only a completed pass advances `lastFullPassAt`.** [jira_sync.ts]
- Full pass clears `jira_in_sprint` for `<project>-%` and re-sets per issue **inside the same transaction** (no reader sees the flag drop); a closed sprint does not touch `updated`, so only this clears it. [jira_sync.ts]
- **Jira's authority over an existing card's column is one-way**: done-category ⇒ pull to `done` (or `obsolete` when the status name equals `status_map.obsolete`) from ANY column; a card in `done` whose ticket reopened ⇒ `backlog`; nothing else is re-derived (the 9→5 status map is lossy). Moves go through `moveTask` AFTER the transaction, then `preemptManagersForUserAction`, then on `done` stop the live PTY silently. The Jira mirror itself is skipped for these moves. [jira_sync.ts]
- Events after commit; only creations are announced (`task.changed`), not updates. [jira_sync.ts]
- **The archive sweep runs on a full pass only** (it infers "gone" from a key's absence). Never archive a WORKED card (`in_progress`, `in_testing`, or a live PTY) — restore one that is archived; skip orchestrator-managed `SB-` rows (`WHERE jira_key NOT LIKE 'SB-%' OR orchestrator IS NULL`); archive = deprovision worktrees (best-effort) + `archived=1`, never delete (keeps `done_at` for stats); un-archive when back on the board. A failed board fetch leaves everything alone. [jira_sync.ts]
- `getMyself` is cached for the process lifetime (a credential change needs a restart today). [jira.ts]

Jira update queue (§ `jira_update_queue.ts`):
- The ONE door an agent reaches Jira through; **seven kinds**. `parent` (body = epic key) and `create` (row's `jira_key` = epic) are validated against `knownEpicKeys()` (Epic rows, archived included, `SB-` excluded) **at queue time AND again at apply**. [notes]
- `status` only for a ticket no card is WORKING (`column_id NOT IN ('backlog','obsolete','done')` on any card with that key, archived included) — checked at queue AND apply; no local column written. [notes]
- `create` writes no local card (the next sync files it — writing one would race). `bulk_approve` writes nothing to Jira; body line 1 must carry a positive day count, reason required; approving it re-resolves the set at approve time via `approveClosedJiraUpdates`; it is excluded from candidates so an ask can never approve itself; result `failed>0 && applied==0` ⇒ row fails. [jira_update_queue.ts]
- Dedup by `context_hash` among rows with `status != 'cancelled'` (propose: sha256 of the rendered context; queue: sha256 of `kind:jiraKey:body`) ⇒ `unchanged`/`duplicate`. Proposals equal to the current title/description are dropped. [jira_update_queue.ts]
- Claim `status IN ('pending','failed') → 'sent', error=NULL, fire_at=NULL`; failure ⇒ `failed` + error (≤500 chars); a `failed` row is retryable and stays listed. A `false` from the client = "Jira is not configured" (never a silent success). [jira_update_queue.ts]
- Title/description/parent mirror the local task **only when the row's issue is the asking task's own key**. Comment badge at apply time with `myself.displayName`; stored body rewritten to the badged text. [jira_update_queue.ts]
- Per-ticket approve applies rows in `JIRA_UPDATE_KINDS` order then id; closed-ness for bulk is `task.done_at <= now − days` in `done|obsolete`, **never `updated_at`** (the sync rewrites it every pass). Bulk success files a `bulk_approved` notification with the reason. [jira_update_queue.ts]

Notifications (`lib/notifications.ts`; notes § Integrations; `docs/api_v2/integrations.md`):
- Gate order in `createNotification`: (1) **category gate** — `categories[type] === false` ⇒ return null: no row, no SSE, no push (`test` bypasses; types without a toggle are always on); (2) **`once`** — among UNREAD rows of the same type, `title.startsWith(prefix)` (never SQL `LIKE`: `_`/`%` are not wildcards) ⇒ return that row; (3) **30-s dedup** on `(type, IFNULL(task_id,-1), IFNULL(run_id,-1), title)` with `created_at > unixepoch() − 30` (`test` bypasses) ⇒ return the existing row. [notifications.ts, notify_once.mjs]
- **"A standing fault is ONE UNREAD ROW … `clearOnce` is not optional"**: the producer must mark the row read when the condition clears, or it swallows the next outage. `clearOnce` reads, never deletes. [CLAUDE.md, notifications.ts]
- Insert the notification and (for a card-less, item-less, non-`test` row) its `other` action item **in one transaction, before any emit**; then `emitActionItemsChanged` if filed. [notifications.ts, notification_item.mjs]
- `orchestratorProjectId` is computed on read (task's `orchestrator` JSON `kind == "project"` ⇒ the task id) and must ride every exit: event, push payload, API. [notifications.ts]
- Every notification event carries the **authoritative** post-change `unread` count (clients set, not bump). `notification.read` (user action) is NOT `notification.resolved` (server decision → "Resolved N" toast). `markUnread` emits `notification.resurfaced`, NOT `notification.created` (which drives Manager dispatch — would loop). Emit only on a real change. [docs/api_v2/integrations.md, notifications.ts]
- Reading anywhere closes the card-less item (`closeNotificationItems`); resolving an item reads its announcement (`readNotificationsForResolvedItems`, run inside every `emitActionItemsChanged`); `markUnread` re-opens the item. [notifications.ts]
- Push: **grace window** then still-unread re-check; `POST …/test` alone passes `deliverNow` and delivers inline (else the phone buzzes twice). Policy gates are untouched by delivery. [notifications.ts]
- **`fcm.ts` is inert without credentials — never a fake success**: no file ⇒ don't even load the SDK, warn once per process, answer `{configured:false, reason:"no Firebase service account at <path>"}` (or `"the Firebase service account at <path> could not be loaded"`); the file is re-checked each send until init succeeds; the initialised client is cached (repointing needs a restart). Test asserts `reason` matches `/service account/i`. [notes, fcm.ts]
- Dead-token pruning ONLY on `messaging/registration-token-not-registered` and `messaging/invalid-registration-token`; a transport that throws fails every token and prunes nothing; no devices ⇒ `{configured:true, reason:"no device is registered", results:[]}`; missing positional answer ⇒ `messaging/no-response`. FCM `data` values are all strings, null ⇒ `""`. Payload keys: `id, title, type, taskId, orchestratorProjectId, actionItemId` (one builder). [push_delivery.mjs]
- The hub is never pruned; `?task_id` is a SQL filter (a client-side scan of the newest N rows would silently stop working). [docs/api_v2/integrations.md]
- `pr.merged` for a merge this host performed (`noteMergedHere`, 1-h TTL, taken on read) and for orchestrator child cards must not notify. [notifications.ts]
- Nag: `playing = !away && nag_enabled && unread>0`, then held while the OLDEST unread is younger than `nag_delay_seconds` or the last read is within `nag_quiet_seconds`; reading (with rows still unread, nag on, not away, quiet>0) emits `notification.silenced`. [notifications.ts]

People (`docs/api_v2/people.md`; CLAUDE.md `people.ts` entry):
- **"No roster, no sync job"** — read sideways off local rows plus ONE live call (Slack user groups, ids only via `groupTeammateIds`). [CLAUDE.md]
- **"The merge unions over shared identifiers … and nothing fuzzier — a false JOIN is worse than a split."** Keys: `email:`, `slack:`, `gh:`, `jira:`, `name:<normalised>` where normalise = lowercase, email ⇒ local part, strip non-alnum, strip a trailing org suffix (from repo remotes `-<owner>`, never typed); the GitHub login and an email's local part are extra `name:` keys. The user is seeded FIRST with all identifiers. [people_merge.mjs]
- Naming: a full name (contains whitespace) beats a handle; among equals lower `NAME_RANK` wins (`slack 0, meet 1, jira 2, github 3`). A Slack record whose name is still the bare `U…` id must adopt a later row's name. [people_merge.mjs, people.ts]
- **"Bots are dropped by `users.info.is_bot`, BEFORE scoring"**: GitHub-only identities are dropped when any other source answered (corroboration); `users.info` is asked only about Slack-only uncorroborated people; an unresolvable author is KEPT. Logins ending `[bot]` or typed `Bot` never count. [people.ts]
- Closeness: per-channel share of the busiest non-me person × weights `{slack 40, github 30, meetings 20, jira 10}`, rounded; `close = !me && score >= 20`; `why` = "N Slack threads", "N pull requests", "N meetings", "N shared epics" (singular at 1). Load: active = assigned, not archived, not done/obsolete, not Epic, `updated_at` within 30 days; labels `free(0) light(≤2) steady(≤5) busy(≤9) heavy`. Keep only `is_me || closeness>0 || team || active>0`. Sort closeness desc then name. [people_merge.mjs, people.ts]
- Summaries fetch nothing; window 14 days; tickets selected by sprint / in-flight / `done_at` in window, never `updated_at`. Every item must cite refs it was handed; parser drops unknown refs, then ref-less items, then item-less people; one JSON object per line. Hash = content only (`sha1` of `kind\0where\0text\1` per item, `where` prefixed `<personId>|`). Failed call ⇒ last summary and hash stand; asked-but-nothing-citable ⇒ update tier + hash only; person with nothing recent ⇒ row deleted. Individual calls 3 in parallel; the group call caps at 80 people. Cron goes through the flow; a click calls the agent directly ("a run started by a CLICK is not and must not become" a flow). Concurrent callers share the running pass. [people_summary.ts, people_summary_pure.mjs, CLAUDE.md]
- `slack_user` is a cache, never a source of truth: best-effort read and write, TTL 7 days, a failed lookup is never stored. [people.md, slack.ts]

Cross-cutting:
- **Wire timestamps are ms, storage is secs; convert in the presenter only.** Exception to preserve deliberately: `Person.last_seen` is served in **secs** (no presenter converts it, although the schema calls it epochMs). Keep the bug for conformance and file it, or fix client + host together. `POST /api/mcp/slack`'s `fireAt` is also secs. [schemas/people.ts, people route]
- **Tokens never on the wire**: Slack tokens only as booleans, FCM tokens only as a 12-char tail, Jira token never echoed. [docs/api_v2]
- **Strangler**: in-memory state forces some routes to move as a unit — `/slack/start` + `/slack/connected` (nonce), every Slack caller (pacing is per process; two processes double the effective rate — the 429 backoff is the only safety net), each cron job must run in exactly ONE process (disable it in TS when Go takes it), the nag timers + push grace + `installNotifications` subscribers must live in the process that owns the event bus clients listen on. Tests write rows straight into SQLite from another handle, so never cache DB rows beyond the documented caches (people 5 min — tests use `?refresh=1`).
- The `globalThis` singleton rule (HMR) disappears in Go: plain package-level state behind a mutex, created once.

---

## 7. Node/TS dependencies → Go

| TS / Node | Go |
|---|---|
| `better-sqlite3` (sync, `db.transaction`) | `modernc.org/sqlite` via `database/sql`; `BeginTx` for the multi-statement writes (createNotification, jira sync); `unixepoch()` needs SQLite ≥ 3.38 (modernc bundles newer). |
| global `fetch`, `URL`, `URLSearchParams` | `net/http` (one shared `http.Client` with timeouts), `net/url`. |
| `node:crypto` `createHash('sha256'/'sha1')`, `randomUUID` | `crypto/sha256`, `crypto/sha1`, `crypto/rand` + `encoding/hex` (nonce = 32 hex chars). |
| `Buffer.from(...).toString('base64')` | `encoding/base64`. |
| `firebase-admin` (dynamic import) | Prefer `golang.org/x/oauth2/google` (`google.JWTConfigFromJSON(..., "https://www.googleapis.com/auth/firebase.messaging")`) + `net/http` POST to `https://fcm.googleapis.com/v1/projects/<project_id>/messages:send`, one request per token (that is what the JS multicast does). Map v1 `errorCode` → the JS SDK's strings so `results[].error` and pruning stay identical: `UNREGISTERED` → `messaging/registration-token-not-registered`, `INVALID_ARGUMENT` → `messaging/invalid-argument`, `QUOTA_EXCEEDED` → `messaging/message-rate-exceeded`, `UNAVAILABLE` → `messaging/server-unavailable`, `INTERNAL` → `messaging/internal-error`, `SENDER_ID_MISMATCH` → `messaging/mismatched-credential`, `THIRD_PARTY_AUTH_ERROR` → `messaging/third-party-auth-error`. (Alternative: `firebase.google.com/go/v4/messaging`, a much larger dependency tree.) |
| `eventBus` (`EventEmitter`, sync listeners) | realtime-cli-packaging's Go bus. `createNotification`'s dedup relies on listeners running synchronously; keep emit synchronous or keep the dedup. |
| `setTimeout` / `.unref()` / `queueMicrotask` | `time.AfterFunc` (+ `Stop`); no unref needed. |
| `globalThis.__sb*` caches | package-level vars + `sync.Mutex`; `singleflight` (golang.org/x/sync) for the coalesced people pass is optional — a mutex-guarded "running" channel is enough. |
| `zod` request/response schemas | hand-written request structs + validation; response structs with exact JSON tags (strip-unknown is automatic with structs). Pointers for nullable fields; `omitempty` only where TS omits keys (stored `messages`: `attachments`, `reacted`). |
| `JSON.parse/stringify` of stored JSON columns | `encoding/json`; preserve key order of stored `messages` objects (struct field order `author, authorName, authorAvatar, text, ts, attachments, reacted`). |
| `node:fs` (`existsSync`, `readdirSync`, `readFileSync`, `mkdirSync`) | `os` (`Stat`, `ReadDir`, `ReadFile`, `MkdirAll`). |
| JS `RegExp` | `regexp` (RE2). **No lookahead**: `prReviewThread`'s `(?![0-9])` → check the byte after the match by hand. `/m` → `(?m)`. |
| `String.localeCompare` (name sorts, status sort) | `golang.org/x/text/collate` for exact parity, or `strings.ToLower` compare (order of accented names may differ — acceptable unless a test pins it). |
| `Number(ts)`, `Math.floor`, `Math.round` | `strconv.ParseFloat`, `math.Floor`, `math.Round` (identical for the positive values used). |
| `new Date().toISOString().slice(0,10)` | `time.Now().UTC().Format("2006-01-02")`. |
| `AbortSignal` (`req.signal` → kill the agent child) | `r.Context()` passed to the agent-driver call. |
| Next route handlers / `NextResponse.redirect` | stdlib `net/http` mux (Go 1.22 patterns), `http.Redirect(w, r, url, 302)`. |

---

## 8. Dependencies on other subsystems

| Key | What this subsystem crosses into |
|---|---|
| **core-data** | `getDb` (all tables above), `getSettings` / `updateSettings` (one-level merge), v2 kit (`route`, error helpers, `page`, `collection`/`pagedCollection`, `pageParams`, `epochMs`), `markdownToAdf` (lib/markdown), `resolveCategorySound` / `DEFAULT_SOUND` (lib/sounds). |
| **tasks-workspaces** | `getTask`, `getTaskByCwd`, `listTasks`, `createTask` (allocates `SB-n`), `moveTask`, `provisionTaskWorkspaces`, `deprovisionTaskWorkspaces`, `setPastebin`, `backfillTaskSlackPermalink`, `taskIdsByJiraKey` (includes archived), `invalidateTaskCache`, `setTaskTitle` / `setTaskDescription` / `setTaskParentKey`, `sessionTitleFor`, `getRun` / `latestRunForTask` (runs), `buildTaskContext` (ireSummary), `COLUMN_BY_ID`. **Inbound**: tasks call `onColumnChange` / `onTitleChange` / `onParentChange`, `fetchIssue`, `getMyself`, `copyConfluencePage`, `fetchConfluenceTitle`, `jiraSiteHost`; own the task-scoped slack-threads / jira-updates / jira-comments routes. |
| **pty-terminals** | `ptyManager.liveRunIdForTask`, `ptyManager.stop(runId, false, {silent:true})` (jira sync). **Inbound**: `lib/pty.ts` calls `onColumnChange` and `createNotification` (session_stopped/crashed/compacted…). |
| **agent-driver** | `runOneShot`, `streamAgent`, `runOneshotAgent`, `parseOneshotOutputs`, `resolveAgents`, `judgeLauncherName`, `oneshotFailureStreak` + `ONESHOT_FAIL_THRESHOLD`, `wake` (auto_start), `preemptManagersForUserAction`, `isSlackReplyTask` / `finishSlackReplyTask` (slack_reply_task). Owns `/api/mcp/slack` (slack_post) and the MCP server that maps `slack_post` / `jira_propose` to those URLs. **Inbound**: agent-hooks call `resolveTaskNotifications`, `onColumnChange`; `auto_start` calls `markRead` / `unreadCount` and emits `notification.resolved{source:"manager"}`; Manager dispatch subscribes to `notification.created`. |
| **realtime-cli-packaging** | the event bus (all emits/subscriptions in §4c), `/api/events/stream` and `/api/v2/events` mapping, the TLS proxy in front of `/api/slack/oauth/callback`, `stackboard notifications …` CLI (golden `notifications-list.txt`). |
| **github-outbound** | `withAgentSuffix` (agent_suffix), `outbound_guard` (denies agents the approve/replies/jira-issue routes and direct Slack/Jira writes), `outbound_status` (UNIONs `slack_sent` + `jira_update`; calls `cancelSlackSend` / `cancelJiraUpdate`), `ghAccountLoginsSync`, `pr_snapshot` table. **Inbound**: `review_request` / `review_cc` use `postMessage`, `triggerWorkflow`, templating, `recordSent`; `ci-status` uses `prReviewThread`, `toSlackLink`, `slackAppLink`, `slackTeamId`; `reviewers` uses `listGroupTeammates`; `pr_act` / `pr_comment_queue` call `noteMergedHere`, `createNotification`. |
| **orchestrator-flows** | cron engine (`runBuiltinsNow`, builtin job registry), `runFlowsForEvent("slack.message")`, `getFlowState` / `setFlowState`, `resolveFlows`, `runBuiltinFlow("people_summary")`, action items (`proposeFromSlackActivity`, `sweepRepliedSlackItems`, `suggestTaskLink`, `closeTaskItem`, `closeTaskItemsForConversation`, `briefFor`, `getActionItem`; they write `slack_activity.proposed_ts` and read `buildItemContext`, `parseMessages`, `getActivityItem`, `mentionUsergroupHandles`, `addReaction`, `slackUserId`), priority (reads `notification`). **Inbound**: orchestrator calls `createIssue`, `fetchIssue`, `createNotification`. |
| **google-monitoring-extensions** | `extensionEnabled`, `setupPending`, `apiWithdrawn` (extensions); `meetDirPath` (meet transcripts); `gmail_thread` rows (people summary, gated on `google`). **Inbound**: extensions call `createNotification` / `clearOnce` (types `extension`, `extension_setup`); `alerts`/`grafana` notify; status probes `slack` / `jira` hit `auth.test` / `myself` themselves. |

---

## 9. Tests

**HTTP conformance (run unchanged against the Go server)** — all boot the shared harness host
and seed rows straight into its SQLite:

| File | What it asserts over HTTP |
|---|---|
| `test/api-v2/slack.test.mjs` | Feed newest-first with full transcript; `channel` kind served; timestamps are ms; content equals stored rows; paging without overlap/gaps across a shared `created_at` (plain and `?linked=1`); malformed cursor / out-of-range limit → 400; GET one / 404 / non-numeric 400; PATCH read/unread, resolved, partial, link/unlink, 404 unknown task, bad body; read-all count; queued reply parks + emits `slack.queue_changed` (observed on `/api/events/stream`); immediate reply with no token → 409; empty text 400 / unknown 404; queue pending-only, soonest first; cancel/approve emit and 409/404; sent log all states + paging; connection reports unconfigured as fact; connection-test with no token 400; users → 409; refresh failure → 500. |
| `test/api-v2/integrations.test.mjs` (jira / notifications / nag / devices parts) | Jira: missing key 400; unconfigured → 400 `/jira not configured/i` on GET and POST; create body validation with zod `details`; sync without creds → 400 `/required/i`; connection-test validation; backfill preview from DB (exact candidate object) and empty run. Notifications: test fire returns row + `fcm` (`configured:false`, reason `/service account/i`, `results:[]`), no camelCase leakage, ms timestamps; list contains the written row byte-for-byte; `?limit` and `limit=0` 400; read / resurface / read_task / read_all; exactly-one-intent 400s; unknown taskId 404; unknown type 400. Nag keys exactly `background_only, playing, sound`, values from settings. Devices: register/list never returns the token, delete by token idempotent, unknown id 404. |
| `test/api-v2/people.test.mjs` | Roll-up to epics; load excludes done/stale; Jira name + GitHub login merge to one card; machine accounts dropped; Slack name beats Jira's; `sources`; ordering with the user excluded; summaries via a stand-in `anthropic-api` provider: sprint people individually + one group call, re-ask only on change, `settings.people` moves people between tiers, an invented ref never reaches the page, `summarizing` true then false. |
| `test/jira-update-queue.test.mjs` | Lists (incl. local key); refuses propose for local key / unconfigured Jira before any model call; approve with no Jira lands `failed` "not configured", retry/cancel; 404s; `/jira/epics` only epics; propose: non-epic parent refused, parent queued, `jira_key` retargets, create needs epic + summary, status move rules, per-ticket approve in kind order, per-ticket cancel, refused outside a session; `approve-closed` preview/reason/recent-ticket rules; `bulk_approve` rows: validation, never own candidate, approving runs the sweep and reports failure honestly. |
| `test/queue-timeout.test.mjs` | Via `PATCH /api/v2/settings` + running `builtin:slack-queue-sweep` / `builtin:jira-update-queue-sweep` through `/api/v2/cron-jobs/{id}/run`: `hold` keeps overdue rows pending; `reject` cancels them. |
| `test/done-resolves-notifications.test.mjs` | A task reaching done/obsolete reads its unread notifications; other tasks untouched. |
| `test/priority-notification-fold.test.mjs` | A notification with an `action_item_id` folds into the item and is read when the item is answered. |
| `test/blocked-lane.test.mjs` | `blockedCommentBody` rules + `PATCH /api/v2/tasks/{id}` Blocked moves (tasks route, Jira hook untouched with no Jira). |
| `test/outbound-status.test.mjs` | The four-buffer UNION (`slack_sent`, `jira_update`) — ms `fire_at`, null fire_at, cancel through each buffer's own cancel. |
| `test/events-v2.test.mjs` | Every bus event (incl. `slack.queue_changed`, `jira_update.queue_changed`, `notification.*`, `nag.state`, `people.changed`) maps to a v2 resource. |
| `test/cli-v2/cli.test.mjs` + `golden/notifications-list.txt` | `stackboard notifications list` output against `/api/v2/notifications`. |

**Pure-leaf / SQL-mirror tests (import `.mjs` leaves or hold their own copy of the SQL; they never
touch the server — re-express as Go unit tests next to the port):**
`test/slack-rate.test.mjs` (slot spacing, concurrent claimers, per-method budgets, no banked
credit, 429 back-off, 1 s fallback), `test/slack-oauth-nonce.test.mjs` (once-only, foreign nonce
refused, wrong guess does not kill, empty never matches, newest attempt wins),
`test/slack-repoll-order.test.mjs` + `test/slack-emoji-reply.test.mjs` (hot-tier ORDER BY,
reaction answers, hot DM bound), `test/jira-sync-candidates.test.mjs` (archive candidate SQL,
working cards never archived, JQL shapes, incremental scope, archive only on full pass, column
pull rules), `test/people-merge.test.mjs`, `test/people-summary.test.mjs`,
`test/push/delivery.test.mjs` (payload, data stringify, prune codes, fan-out),
`test/notify-once.test.mjs`, `test/notification-item.test.mjs`, `test/slack-reask.test.mjs`
(action items' leaf). `test/slack-emoji-drift.test.mjs` runs `scripts/check-slack-emoji.sh` on
`lib/slackEmoji.ts` vs the Dart table — it stays with wherever that file lives.

---

## 10. Proposed Go layout and port order

```
internal/slack/        client.go    slackFetch + pace table/claim/backoff (pure funcs at top), token gate, caches
                       api.go       postMessage, permalink, reactions, workflow trigger, search, replies, history,
                                    usergroups, users.info (+slack_user), emoji, teammates, auth.test identity
                       oauth.go     nonce + GET /slack/start, GET|POST /slack/connected, GET /api/slack/oauth/callback
                       feed.go      fetchActivity, refetch, addThreadByLink, flow-trigger sweep
                       flatten.go   blocks / rich_text / attachments / mention rewrite (pure)
                       store.go     slack_activity + slack_sent queries, upsertThread, heal, cursor
                       queue.go     enqueue / sendQueuedRow / approve / cancel / sweep
                       http.go      the 19 v2 handlers + presenters
internal/jira/         client.go    jiraFetch, issues, transitions, comments, agile, greenhopper, confluence, ADF helpers
                       hooks.go     onColumnChange / onTitleChange / onParentChange (exported for tasks)
                       sync.go      runJiraSyncPass + cron cadence
                       updates.go   jira_update queue (propose, queue, apply, approve/cancel/sweep, bulk)
                       http.go      jira + jira-updates handlers
internal/notify/       hub.go       createNotification, read/unread/resolve/clearOnce, item fold, bus subscribers
                       nag.go       desired state + timers
                       push.go      payload/fanout/dead-token (pure) + grace timer + FCM v1 sender + fcm_device
                       http.go      notifications, test, devices, nag handlers
internal/people/       merge.go     normalise/merge/score/load/roll-up (pure)
                       summarypure.go  tiers/budget/refs/hash/render/parse (pure)
                       view.go      the reads + bot filter + 5-min cache
                       summary.go   the pass + person_summary store
                       http.go      GET /api/v2/people
```

`internal/notify` has no dependency on slack/jira and is imported by ~15 packages — keep it a
leaf (it needs only db, settings, bus, and a narrow task lookup for `orchestratorProjectId` /
`sessionTitleFor`). `lib/slackEmoji.ts` is not ported (no server consumer); decide whether it
stays in the TS repo for the Flutter generator or moves to `data/` here with the generator
repointed.

Suggested order (each step lands with its conformance tests turned on against Go and the TS
route disabled behind the strangler):

1. **`internal/notify`** — everyone calls `createNotification`; port the pure push leaf + its Go
   tests first, then hub + nag + FCM, then routes #35–41. Move the bus subscribers and nag timers
   in the same step as the process that owns the event stream.
2. **`internal/slack` client + identity** — pacing (+ Go version of `slack-rate` tests), caches,
   `slack_user`; routes #16–19; then the OAuth trio #20–23 together (nonce).
3. **Slack store + queue** — feed reads #1–4, #12–15, replies #7, queue sweep job; `/api/mcp/slack`
   should move here too (it is only `enqueueSlackSend`).
4. **`internal/jira` client + hooks** — routes #24, #25, #27–30; export the hooks for tasks.
5. **Jira update queue** — #31–34 and the sweep job (tests: `jira-update-queue`, `queue-timeout`).
6. **Jira sync** — #26 and `builtin:jira-sync` (Go unit tests mirroring `jira-sync-candidates`);
   needs tasks' `moveTask` / deprovision and pty's stop.
7. **Slack fetch pass** — `fetchActivity`, refetch #6, refresh #5, flow-trigger sweep,
   `builtin:slack-activity` (Go unit tests for flattening, upsert resurfacing, repoll ordering).
   Turn the TS job off the same day.
8. **LLM-backed Slack routes** — #8–11 (need agent-driver's one-shot/stream ports).
9. **People** — pure leaves + tests, view, summary pass, #42, `builtin:people-summary`.
