# Port spec — `google-monitoring-extensions`

The extension system (registry, bundled manifests, installed ESM extensions and every `host.*`
seam), the Google integrations on the user's own OAuth client (Email feed, Drive naming, Docs
MCP credentials, Colab MCP, Google AI Studio, Google Flow), the Meet copilot, Monitoring
(Alerts + Grafana, Costs, Status probes, the usage snapshot), Langfuse tracing, the review-file
share, Mermaid rendering, the Jira ADF emitter, the headless approval browser, the shared
Playwright login, plus two small bundled-extension backends (Forced Break, LAN HTTPS info).

Source of truth: the TypeScript host (`lib/`, `app/`). This document is written so a Go engineer
can port the subsystem without re-reading the TS; where a sentence says "verbatim", copy the
string / SQL / regex exactly — a test, the native client or another subsystem depends on it.

Conventions (same as the sibling specs):

- **secs** = unix epoch seconds; **ms** = epoch milliseconds. Every `/api/v2` wire timestamp is
  ms. Tables in this subsystem are MIXED: `gmail_thread`, `session_cost` store secs;
  `alert_episode` and `review_file` store **ms**. The ×1000 happens in a presenter, never twice.
- v2 error shape (core-data kit): `{"error":{"code","message","details?"}}`; `invalid_request`→400,
  `not_found`→404, `conflict`→409, `internal`→500.
- `route()` (the v2 wrapper) ships the zod **parse output** of the response schema, so unknown
  keys are stripped (e.g. a stored Gmail message's `message_id`/`reply_to` never reach the wire).
  In Go: explicit wire structs.
- "beside the DB" = `dirname($STACKBOARD_DB || ~/.stackboard/db.sqlite)`. "install dir" = the
  host's code root (`process.cwd()` in TS — the checkout or the staged bundle).

---

## 1. Files in scope

| Path | Lines | Role |
|---|---:|---|
| `lib/extensions.ts` | 1552 | The extension system: manifest parse/validate, two roots (bundled `extensions/`, installed `~/.stackboard/extensions`), discovery, `default_enabled`/`setup` gates, the `ExtensionHost` object, the registry and every reader the host calls (`ownedEnabled`, `apiWithdrawn`, jobs, checks, tools, pages, slots, cards, outbound, alerts, presets, MCP servers), install/update/remove via git + npm. |
| `extensions/*/stackboard-extension.json` | 538 (15 files) | The 15 BUNDLED manifests (no `main`, only `owns`): `agy`, `claude`, `claude-platform`, `codex`, `colab`, `forced-break`, `google`, `google-ai-studio`, `google-flow`, `google-meet`, `grafana`, `jira`, `langfuse`, `pi`, `slack`. Ship them byte-identical. |
| `docs/extensions.md` | 251 | Extension author guide — the public contract of `host.*`. Keep it true. |
| `lib/gmail.ts` | 688 | Google OAuth (consent URL, code exchange, refresh, revoke), Gmail REST (list/get/send), Drive name + copy, the Google Docs MCP env + `auth` run, `gmail_thread` store, `fetchGmail` (the cron pass) and `fetchGmailQuery` (manual backfill). |
| `lib/gmail_mime.mjs` (+`.d.mts`) | 301 | Pure: base64url, headers, address lists, MIME body walk, regex `htmlToText`, `parseThread`, `buildThreadContext`, `senderTriggersActionItems`, RFC 2047 header words, `replySubject`, `replyRecipients`, `buildReplyMime`. |
| `lib/email_reply_task.ts` | 108 | Spawn the `email_reply` agent on a thread (task + kickoff + PTY) and close its task after the send. |
| `lib/meet.ts` | 964 | The Meet copilot: one in-memory meeting, caption ingest (replace/twin-fold), heartbeat lapse, transcript `.md`/`.json` persistence, extension hello + autostart marker, copilot task spawn/resume, settled-caption injection (one message in flight), suggestions, call-end wind-down + compaction, boot sweep, Meet CORS. |
| `public/meet-content.js` | 342 | Browser caption script (bookmarklet loader target + MV3 content script). **Not ported** — served as an asset with `__HOST__` substituted; byte-identical to `chrome-extension/content.js`. |
| `lib/alerts.ts` | 205 | Alert sources (builtin Grafana + extension `host.alerts`), 15 s bounded read, coercion + brief, `alert_episode` history, `watchAlerts` (the cron pass → action items + notifications). |
| `lib/grafana.ts` | 204 | Grafana Alertmanager read (token + gate cookie, manual redirects), lapsed-session standing fault, probe, Connect (mint a Viewer service-account token in the signed-in browser tab). |
| `lib/claude_cost.ts` | 466 | Rate table + `rateKey`, token math, incremental byte-offset scan of Claude Code transcripts into `session_cost` (requestId dedup). |
| `lib/costs.ts` | 692 | The Costs report: attribution (session → aux → manager → worktree → task key → repo → path), windows, every breakdown; `syncRunCosts` (stamps `agent_run.cost_usd`); `geminiSpendSince`. |
| `lib/usage_snapshot.ts` | 2116 | The usage snapshot behind `GET /api/v2/status/usage`: Claude seats (keychain/provider/remote-ssh OAuth tokens → Anthropic OAuth usage + profile), an LLM gateway's virtual-key budgets, MiniMax token-plan, agy `/usage`, Google AI Studio spend report (Pub/Sub), Codex usage + local rollout cost tracking, Colab balance, Flow credits, Claude Platform spend. Caches, in-flight dedupe, backoff. |
| `lib/gemini_credits.mjs` (+`.d.mts`) | ~95 | Pure: the Google AI Studio gauge seat from Google's report + StackBoard's own estimate. |
| `lib/status_checks.ts` | 656 | The Status probes (jira, gh, slack, aws, claude, codex/agy/pi, oneshot, git, langfuse, grafana, colab, google-flow, claude-platform, stackboard-mcp, extension probes), `checkIds`, per-probe coalescing, the cached round, `status.changed`. |
| `lib/status_flip.mjs` (+`.d.mts`) | ~25 | Pure: which verdicts flipped. |
| `lib/langfuse.ts` | 298 | Langfuse config, Claude hook group (keys in the command), probe, OTLP/JSON trace encoder + chunked sender. |
| `lib/langfuse_codex.mjs`, `lib/langfuse_agy.mjs`, `lib/langfuse_pi.mjs` (+`.d.mts`) | 202 / 161 / 160 | Pure: a Codex rollout / agy transcript / pi session file → `LfTrace[]` (one per turn, deterministic keys). |
| `lib/langfuse_agy_send.ts`, `lib/langfuse_pi_send.ts` | 50 / 36 | Read the transcript after a turn and send only the new turns (per-conversation watermark in memory). |
| `lib/colab.ts` | 272 | Colab Connect (OAuth on the board's client, `colab:` state, held request), credential file, MCP row, probe, headless balance scrape. |
| `lib/colab_mcp.mjs` (+`.d.mts`) + `mcp-servers/colab/server.mjs` | 102 + 29 | Token refresh from the ADC file, JSON-RPC POST to the hosted Colab MCP, reply shaping; the stdio bridge every session runs. |
| `lib/google_ai_studio.ts` | 502 | Connect: with the user's gcloud login, create/pick project, link billing, enable APIs, Gemini-only API key, Pub/Sub spend-report topic+subscription+IAM, budget (+ optional spend cap), list models, write the provider + `settings.gemini`. |
| `lib/google_flow.ts` | 219 | gflow-cli wrapper: install (uv), login, credits (probe + gauge), serialized image generation. |
| `lib/claude_platform.ts` + `lib/claude_platform_cost.mjs` | 48 + 27 | Admin-key month-to-date spend (gauge + probe). |
| `lib/review_files.ts` | 143 | Tools › Files: `review_file` link store, kind sniffing, one review action item per pending share, sweep, delete. |
| `lib/markdown.ts` | 275 | Tiny Markdown subset parser; **`markdownToAdf` is the only live export** (Jira comments / updates). `markdownToHtml` / `mrkdwnToHtml` have no callers. |
| `lib/mermaid.ts` + `scripts/mermaid-render.mjs` | 144 + 475 | Mermaid → SVG in a child process (jsdom + mermaid + geometry shim + CSS inlining), 200-entry cache. |
| `lib/sso_browser.mjs` (+`.d.mts`) | 716 + 55 | Raw-CDP Chrome driver: `findChrome`, profile-lock reclaim, owner file, `evaluateAfterSignIn` (Colab, Grafana), `approveInBrowser` (only tests + an installed extension's own copy use it now), cookie carry helpers. |
| `lib/playwright_login.mjs` (+`.d.mts`) + `scripts/playwright-shared-login.cjs` | 67 + 84 | Env knobs that give every agent Playwright MCP one shared storage-state file; the `.cjs` is the init-page hook that runs INSIDE the Playwright MCP (ship as an asset). |
| `lib/forced_break.ts` | 149 | Forced Break clock (bundled `forced-break` extension): work/break state, HID idle via `ioreg`, held by a live Meet call or recent typing, persisted. |
| `lib/lanHttps.ts` | 94 | LAN HTTPS info: leaf cert SAN → private IP, URLs, trust anchor (mkcert root or leaf). |
| `app/api/v2/{gmail,google,meet,alerts,grafana,costs,status,colab,google-ai-studio,google-flow,files,extensions,mermaid,lan-https,forced-break}/**`, `app/api/google/oauth/callback`, `app/api/lan-https/cert` | 1797 (56 files) | The HTTP surface (§2). |
| `lib/api_v2/schemas/{gmail,alerts,costs,colab,google_ai_studio,google_flow,files,extensions,mermaid,forced_break}.ts` + the Meet block of `integrations.ts` (L535–665), the status/usage block of `insight.ts` (L160–398), `lanHttpsSchema` in `config.ts` | ~1270 | Wire schemas. |

Adjacent, owned elsewhere but implemented against this code: `lib/gmail_queue.ts` + `gmail_sent`
(github-outbound — the 4th review buffer; its routes live under `/api/v2/gmail`, listed in §2),
`lib/action_items.ts` `proposeFromGmail` / `sweepRepliedGmailItems` (orchestrator-flows),
`hooks/langfuse/langfuse_hook.py` (3714 lines, vendored Python, run by `uv`; ship as-is),
`chrome-extension/` (MV3 extension, shipped as a directory for "load unpacked").

**Total TS/JS in scope ≈ 15,700 lines** (12,656 lib/scripts/assets + 1,797 routes + ~1,270
schemas), of which ~900 are browser/sidecar JS kept as assets (`meet-content.js`,
`mermaid-render.mjs`, `playwright-shared-login.cjs`) and roughly 40–50% of the rest is comments.

---

## 2. HTTP surface

All routes sit behind the host's global token gate (loopback free; another machine needs a minted
Bearer token) — no per-route auth. **66 method-routes.**

**Extension gating (applies to everything below).** `route()` first asks
`apiWithdrawn(pathname)`: a path matching any `owns.api` prefix of a **bundled** extension that is
switched off **and not parked on its setup step** answers v2 `404 not_found`. Raw handlers (the
meet script + OPTIONS preflights, the extension catch-all, `files/{id}/content`, the Google OAuth
callback, `lan-https/cert`) do NOT go through `route()`; the OAuth callback gates by hand. Owners
in this group: `google` → `/api/v2/gmail`, `/api/v2/google/mcp-auth`; `google-meet` →
`/api/v2/meet/{script,extension,autostart}`; `colab` → `/api/v2/colab`; `grafana` →
`/api/v2/grafana`; `google-ai-studio` → `/api/v2/google-ai-studio`; `google-flow` →
`/api/v2/google-flow`; `forced-break` → `/api/v2/forced-break`. (Quirk: `GET /api/v2/meet/script`
is a raw handler, so it is NOT withdrawn when `google-meet` is off; no test pins either way.)

**Body parsing.** `route()` reads the body as text regardless of `content-type`; empty → `{}`;
bad JSON → 400 `request body is not valid JSON`. The Meet caption script's `pagehide` beacon
sends `content-type: text/plain` — the transcript route must accept it.

### 2a. Gmail — `/api/v2/gmail` (15) + Google (2)

Presenters (`app/api/v2/gmail/shared.ts`): `presentThread` → `gmailThreadSchema` with
`created_at`/`fetched_at`/`read_at` ×1000 and `messages` = parsed JSON (wire message =
`{id, from, to, cc, subject, date(ms), snippet, text, html, unread, mine}`); `presentSentMail` →
`gmailSentSchema` with `fire_at`/`created_at` ×1000. `gmailConflict(err)` maps `GmailApiError`
to **409** with a hint: `not_connected` → "Gmail is not connected — connect it on Settings →
Google"; `not_configured` → "set the Google OAuth client id and secret on Settings → Google
first"; `invalid_grant` → "Google no longer accepts the stored token — reconnect on Settings →
Google"; else `gmail rejected the call: <msg>`. Cursor = `"<created_at secs>.<id>"`
(`rowCursor`/`parseRowCursor`, shared with Slack); paging = fetch `limit+1`, `next_cursor` from
the last kept row. `pageParams`: `limit` 1..500 default 100, `cursor?`. `pathId` → 400
`invalid <what> id: "<raw>"`.

| # | Route | Req → Resp schema | Behaviour |
|---|---|---|---|
| 1 | `GET /api/v2/gmail/connection` | → `gmailConnectionSchema {configured, connected, account, query, redirect_uri}` | `configured` = client id+secret non-blank; `connected` = refresh token non-blank; `redirect_uri` = `http://localhost:<PORT>/api/google/oauth/callback` (PORT env, default 8442). |
| 2 | `DELETE /api/v2/gmail/connection` | → same | Best-effort `POST oauth2.googleapis.com/revoke?token=<refresh>`; clear token cache; write `google.refresh_token=""`, `google.account=""`; emit `gmail.changed`. Idempotent. |
| 3 | `POST /api/v2/gmail/connection/url` | → `gmailConnectUrlSchema {url}` | Mint consent URL (§5); 409 via `gmailConflict` when not configured. |
| 4 | `GET /api/v2/gmail/threads?limit&cursor&ids` | → `gmailThreadsPageSchema` | `ids=1,2,3` (regex `^\d+(,\d+)*$`, max 500) → just those rows newest first, `next_cursor:null`. Else `(created_at,id) < cursor` ORDER BY `created_at DESC, id DESC`. Bad query → 400 `bad query parameters`. |
| 5 | `POST /api/v2/gmail/threads/fetch` | `fetchGmailThreadsBody {query (trimmed, min 1)}` → page | `fetchGmailQuery`: every match up to 500, NO proposals, bumps `fetched_at` of unchanged rows; answers those rows, `next_cursor:null`. Disconnected → 409. |
| 6 | `POST /api/v2/gmail/threads/refresh?limit` | → page | Disconnected → 409 (not_connected hint). Else runs `builtin:gmail-fetch` now through the cron engine (`runBuiltinsNow`); a failed run → **500** with the last `[cron] error:` line (prefix stripped) or the last log line; then first page. |
| 7 | `POST /api/v2/gmail/threads/read-all` | → `{marked_read: int}` | `UPDATE … SET read_at=now WHERE read_at IS NULL`; emit `gmail.changed` if n>0. |
| 8 | `GET /api/v2/gmail/threads/{id}` | → `gmailThreadSchema` | 404 `email thread <id>`. |
| 9 | `PATCH /api/v2/gmail/threads/{id}` | `updateGmailThreadBody {read?}` → thread | `read_at = read ? now : NULL`; emit `gmail.changed`. |
| 10 | `POST /api/v2/gmail/threads/{id}/replies` | `createGmailReplyBody {text (min 1), send_now?}` → `gmailReplyResultSchema {queued_send, sent}` | The composer. Answering message = newest message with `!mine`, else the last. `to = replyRecipients(answering)` (Reply-To else From); none → 400 `that thread has no address to reply to`. `enqueueGmailReply({thread_row_id, thread_id, in_reply_to: answering.message_id, to_addr: formatAddress list ", "-joined, subject: replySubject(subject), text, link})`; `send_now` → `approveGmailSend` in the same call. |
| 11 | `POST /api/v2/gmail/enqueue?run=&cwd=` | `{cwd?, thread: int\|string, text (min 1)}` → `{queued: bool, to: string}` | The `email_post` MCP tool's door. Task = run's task (`?run=` digits) else `getTaskByCwd(body.cwd ?? ?cwd)`. Unknown thread → 400 `no email thread <x> — pass the id the kickoff names`. Same recipient rule; enqueues with `task_id`. **Names a THREAD, never an address.** |
| 12 | `GET /api/v2/gmail/queue` | → `gmailQueueSchema {items}` | Pending sends (github-outbound `listPendingGmailSends`). |
| 13 | `GET /api/v2/gmail/sent?limit&cursor` | → `gmailSentPageSchema` | All rows, composite cursor. |
| 14 | `POST /api/v2/gmail/queue/{id}/approve` | → `gmailSentSchema` | 404 unknown; 409 `queued reply <id> is already <status>` unless pending; `approveGmailSend`; answers the re-read row (a Gmail refusal is recorded on the row, not thrown — test). |
| 15 | `POST /api/v2/gmail/queue/{id}/cancel` | → `gmailSentSchema` | Same guards; `cancelGmailSend`. |
| 16 | `POST /api/v2/google/mcp-auth` | → `googleMcpAuthResult {ok, output}` | Find `settings.mcp.servers[id="google-docs"]`; none/no command → 409 (not_configured "no google-docs MCP server is set up"); env = row env + `googleDocsMcpEnv` fills; missing id/secret → 409. Runs `<command> <args…> auth` through the login shell, 5 min; `{ok:true, output: stdout+stderr trimmed ≤1000}` or `{ok:false, output}` (never throws for a failed command). |
| 17 | `GET /api/google/oauth/callback?code&state&error` | → `text/html` page | NOT v2. `owner = state.startsWith("colab:") ? "colab" : "google"`; owner off and not setup-pending → plain `404 Not Found`. Colab state → `completeColabOAuth` → 200 "Colab connected" / 400 "Colab was not connected". Gmail: `error` → 400 `Google answered: <error>`; no code → 400; `completeGmailOAuth(code, state)` → 200 "Gmail connected" ("StackBoard can now read <account>. You can close this tab — the Email page refreshes on its own.") / 400 with the error message. Page = `<!doctype html><meta charset="utf-8"><title>T</title><body style="font:15px system-ui;margin:48px auto;max-width:520px;color:#222"><h1 style="font-size:20px">T</h1><p>B</p></body>`, `&<>` escaped. |

### 2b. Meet — `/api/v2/meet` (11)

CORS (`meetCors` / `meetPreflight`) applies to `transcript`, `extension`, `script` ONLY and ONLY
for `Origin: https://meet.google.com`: the response gets `access-control-allow-origin:
https://meet.google.com`, `vary: origin`. `OPTIONS` from that origin → 204 with
`access-control-allow-methods: GET, POST`, `allow-headers: content-type`,
`access-control-allow-private-network: true`, `max-age: 600`; any other origin → **403**, empty.

| # | Route | Req → Resp | Behaviour |
|---|---|---|---|
| 18 | `GET /api/v2/meet` | → `meetStateSchema` | Current or last meeting: `in_call, id, code, title, since, lines (ordered by first-seen at, each with sent = !dirty), suggestions, suggested_at, suggestion_history, agent_task_id, extension_seen_at, extension_path (<install dir>/chrome-extension), autostart`. |
| 19 | `POST /api/v2/meet/transcript` (+OPTIONS) | `meetTranscriptBodySchema {code, lines:[{id,speaker,text}], title?, left?, analyze?}` → `meetTranscriptAckSchema {ok:true, pending:[ids]}` | Code must match `^[a-z0-9]{1,24}(?:-[a-z0-9]{1,24}){0,5}$` else 400 `code must be a room code: lowercase letters, digits and dashes` (any room code — Zoom-shaped accepted). `ingestMeetLines` (§6). `pending` = the dirty set (caption ids the copilot has not taken in). |
| 20 | `POST /api/v2/meet/extension` (+OPTIONS) | → `meetAckSchema {ok:true}` | The Chrome extension's / bookmarklet's hello: `markExtensionSeen`. |
| 21 | `POST /api/v2/meet/autostart` | `meetAutoStartBodySchema {ok, hint? (≤300, nullable)}` → ack | The desktop pet's verdict on driving Chrome: `markAutoStart(ok, hint)`. |
| 22 | `GET /api/v2/meet/script` (+OPTIONS) | → `text/javascript; charset=utf-8`, `cache-control: no-store` | `public/meet-content.js` with every `__HOST__` replaced by the request origin (scheme://host[:port] of the URL the client used). Embed the file. |
| 23 | `POST /api/v2/meet/suggestions?run=` | `meetSuggestionsBodySchema {questions:[{text, why}]}` → ack | The `suggest_meet_questions` MCP tool. Run unresolvable → 400 `couldn't resolve the calling session (?run=<id>)`; `setMeetSuggestions(run.task_id, …)` false → 400 `this session is not the current call's meeting copilot`. |
| 24 | `GET /api/v2/meet/meetings` | → `meetMeetingsSchema {items:[{id, code, title, since, ended_at, line_count, idea_count, live}]}` | Every `<stem>.json` in the meet dir whose stem matches STEM (§3e) + the live meeting (from memory), newest `since` first. |
| 25 | `GET /api/v2/meet/meetings/{id}` | → `meetMeetingSchema {id, code, title, since, ended_at, live, lines, suggestion_history}` | Live one from memory, else the record file; invalid stem / unreadable → 404 `meeting <id>`. |

### 2c. Monitoring — alerts, grafana, costs, status (5)

| # | Route | Req → Resp | Behaviour |
|---|---|---|---|
| 26 | `GET /api/v2/alerts` | → `alertsSchema {items, sources:[{id,name,error}], history:[{alert, ended_at}]}` | `listAlerts`: sources = builtin Grafana (if `grafana` enabled) + every live extension's `host.alerts`; each read bounded 15 s, a throw/timeout/non-array is that source's `error` (200 overall); items sorted by `started_at` desc (null as 0); writes `alert_episode` (§3a); history = last 200 ended episodes. **Every read is a write.** |
| 27 | `POST /api/v2/grafana/connect` | `grafanaConnectBody {url? matching ^https?://[^\s/]+(/\S*)?$}` → `{ok, detail}` | Bad URL → 400 before any window. `connectGrafana` (§5): opens a headful Chrome, can take up to 10 min; failures are `ok:false`, not HTTP errors. |
| 28 | `GET /api/v2/costs?window=&refresh=` | → `costsSchema` | `window` ∈ today/7d/30d/all, anything else → 7d (no 400). If Claude harness on AND (`refresh=1` OR last scan > 60 s ago — module-level timestamp) → `scanTranscripts()` + `syncRunCosts()`, errors swallowed. Answers `costReport(window)` (§6 "Costs"). |
| 29 | `GET /api/v2/status?refresh=` | → `statusSchema {checked_at, items:[{id, ok, detail, hint}]}` | **A plain read never probes.** `refresh=1` → probe all `checkIds()`; `refresh=a,b` → probe those ids only. Answer = the WHOLE cached round, ids = `checkIds() ∪ ids probed now`, in that order, missing ones skipped; `checked_at` null ⇒ `items: []`. No `label` on the wire. The CLI and `install.sh` use a plain read as liveness probe — keep it cheap. |
| 30 | `GET /api/v2/status/usage?refresh=1\|force` | → `statusUsageSchema` | Serves the in-memory snapshot. Rebuilds (`refreshUsageSnapshot`) when `refresh=1`, `refresh=force` (also clears the per-token seat cache), OR no snapshot exists yet (first read after boot; unforced; no in-flight dedupe). Converts every vendor timestamp to ms here (§6). Empty shape when still none: `snapshot_at:null, seats:[], bifrost:[], codex:null, minimax:[], antigravity:[], gemini:[], colab:null, google_flow:null, claude_platform:null`. |

### 2d. Google connectors — colab, google-ai-studio, google-flow (5)

| # | Route | Req → Resp | Behaviour |
|---|---|---|---|
| 31 | `POST /api/v2/colab/connect` | → `colabConnectResult {ok, detail}` | The `colab` setup action. **Holds the request** until the OAuth callback lands or 3 min (§6). No Google client → immediate `ok:false` "Colab signs in through your Google OAuth client — add it on Settings → Google first." |
| 32 | `GET /api/v2/google-ai-studio/options?account=` | → `aiStudioOptionsSchema` | Extension off → 409. gcloud missing → `available:false, reason`; no logins → `available:false`. `account` not a gcloud login → 400 (never swap an unknown login for another account). Pick = asked ?? remembered `gemini.gcloud_account` ?? ACTIVE ?? first. Lists billing accounts + ACTIVE projects (sorted by name). |
| 33 | `POST /api/v2/google-ai-studio/connect` | `aiStudioConnectBody {account, billing_account, project\|null, monthly_budget>0, spend_cap}` → `aiStudioConnectResult {project, billing_account, currency, provider_id, models, spend_report, steps}` | Off → 409. Regex validation BEFORE any step: account `^[\w.+-]+@[\w-]+(\.[\w-]+)+$`, billing `^[0-9A-F]{6}-[0-9A-F]{6}-[0-9A-F]{6}$`, project `^[a-z][a-z0-9-]{4,28}[a-z0-9]$`, budget > 0 → 400. A failing step → `invalid_request` (Google 4xx) or `internal` (5xx/other) with message `<Step name>: <msg>` and `details: {done: steps}`. |
| 34 | `POST /api/v2/google-flow/login` | → `googleFlowLoginResult {ok, detail}` | The `google-flow` setup action (§5). |
| 35 | `POST /api/v2/google-flow/images?run=` | `googleFlowImageBody {prompt (min1), path?, aspect? 1:1\|16:9\|9:16\|4:3\|3:4, model? nano2\|nano-pro\|nano2-lite\|imagen4, cwd (min1)}` → `{ok, path, detail}` | The `generate_image` MCP tool. Extension off → `{ok:false, path:null, detail:"the Google Flow extension is off — turn it on under Extensions"}` without running gflow (note: the route is ALSO 404 via `owns.api` when off; the inline check is belt-and-braces). On success `shareReviewFile({path, note: prompt, task_id of ?run})`; a share failure never fails the tool. |

### 2e. Files, mermaid, lan-https, forced-break (9)

| # | Route | Req → Resp | Behaviour |
|---|---|---|---|
| 36 | `GET /api/v2/files` | → `reviewFilesSchema {items}` | Newest share first (`created_at DESC, id DESC`). `size` null once gone from disk. |
| 37 | `POST /api/v2/files?run=` | `shareFileBody {path, cwd?, title?, note?}` → `reviewFileSchema` | The `share_file` MCP tool. Relative path resolves against `cwd` (else host cwd). Not a file → 400 with the error text. Upsert on path (re-share keeps id, refreshes title/note/created_at, keeps old task_id if none given). Files ONE action item + notification unless one is already pending for that file. |
| 38 | `DELETE /api/v2/files/{id}` | → `{deleted:true}` | Dismisses pending review items for it; 404 when no row. |
| 39 | `GET /api/v2/files/{id}/content` | → raw bytes, `application/octet-stream`, `no-store` | Raw handler; 404 (v2 shape) if no row or file gone. |
| 40 | `POST /api/v2/mermaid` | `renderMermaidBody {source: 1..20000}` → `mermaidSchema {svg, cached}` | Invalid diagram (renderer `kind:"source"` or timeout) → 400 with message; renderer fault → 500 generic, stderr never forwarded. |
| 41 | `GET /api/v2/lan-https` | → `lanHttpsSchema {ip, port, app_url, cert_url, root_ca_ready}` | §5. No QR fields. |
| 42 | `GET /api/lan-https/cert` | → cert bytes | NOT v2, public through the gate (core-data). Anchor = mkcert root CA if present (`mkcert-rootCA.crt`) else `<certs dir>/lan.pem` (`stackboard-lan.crt`); `application/x-x509-ca-cert`, `content-disposition: attachment; filename="…"`. None → `404 text/plain` "No LAN certificate found — start the HTTPS proxy (see PUSH_SETUP.md)."; unreadable → 404 "Certificate file could not be read." |
| 43 | `GET /api/v2/forced-break` | → `forcedBreakState {on_break, idle, elapsed_ms, break_left_ms, held: meeting\|typing\|null, work_ms, break_ms}` | `forcedBreakState()` (§6). |
| 44 | `POST /api/v2/forced-break` | `forcedBreakBody {event: typing\|end_break}` → same | Unknown event → 400. |

### 2f. Extensions — `/api/v2/extensions` (19 method-routes)

Wire record (`toExtension`, `extensionSchema`): `{id, name, version, description, category,
bundled, enabled, dir, source_url, error, pages, settings, config, owns:{settings_sections,
mcp_tools, jobs, checks, harnesses, guards}, cors_origins, slots, badges, tools, setup,
setup_pending}`. `owns.agents/flows/flow_events/api` are HOST-SIDE ONLY (stripped by the
schema). Static segments (`installs`, `cards`, `tools`, `slots`) are reserved ahead of `{id}`.

| # | Route | Req → Resp | Behaviour |
|---|---|---|---|
| 45 | `GET /api/v2/extensions` | → `{items: extension[]}` | Bundled + installed, on and off (discovered from disk even before boot load). |
| 46 | `POST /api/v2/extensions/installs` | `{url (trimmed, min1)}` → extension | `owner/repo`, git URL, `file://`, or existing absolute path. Bad → 400 `expected a git URL, owner/repo, or a local path`; git failure → 400 `git: <tail ≤500>`; manifest/id-taken/npm failure → 400 (fresh clone removed). |
| 47 | `GET /api/v2/extensions/cards?tasks=1,2` | → `{items:[{extension, task_id, badge, tooltip}]}` | Non-digit ids dropped; none → `[]` without calling anyone. ONE render call per extension with the full list. |
| 48 | `GET /api/v2/extensions/tools?run=` | → `{items:[{extension,name,description,input}], disabled:[names]}` | Called once at startup by every agent-state MCP server. `run` → that run's task → `toolsOffFor(task)` (task Tools dialog, then repo default, then global `settings.tools.defaults`). `disabled` = owned tools of disabled bundled extensions + owned tools the task switched off; `items` = live installed extensions' `host.tool`s minus the task's off set. |
| 49 | `GET /api/v2/extensions/slots/{slot}?task_id=&…` | → `{items:[{extension, blocks}]}` | Only `task` is a slot (else 400 `unknown slot <s>`). Whole query handed through; `task_id` digits → number else null. A render throw becomes one markdown block `_<Name>: <message>_`. |
| 50–52 | `GET` / `PATCH` / `DELETE /api/v2/extensions/{id}` | PATCH `updateExtensionBody {enabled?, config?}` | GET 404 unknown. PATCH: `config` merged one level deep (null deletes a key) through `setExtensionConfig` (extension's `onConfig` may refuse → 400, nothing stored); then if `enabled` differs → `setExtensionEnabled` (409 `<id> has setup to finish first` when enabling a setup-pending one) + an unforced, unawaited `refreshUsageSnapshot()`. DELETE → `{deleted:true}`; 409 for bundled ("a bundled extension can be disabled, not removed"); 404 unknown. |
| 53 | `POST /api/v2/extensions/{id}/update` | → extension | 409 bundled ("a bundled extension updates with the host"); `git -C dir pull --ff-only` (400 on failure); npm install; reload. |
| 54 | `POST /api/v2/extensions/{id}/setup` | → extension | Stamp `setup_done[id] = setup.version`; unpark ONLY if the step parked it; load; clear the `extension_setup` notification (`clearOnce`, title prefix); emit `extension.changed`. 404 unknown, 409 `<id> declares no setup`. It does NOT perform the step (the client runs `setup.action` first; this is also "Already done"). |
| 55 | `GET /api/v2/extensions/{id}/pages/{page}?…` | → `{blocks}` | 404 `page <id>/<page>` when not live or the manifest doesn't declare it; declared but no render → `[{type:"markdown", body:"_<Name> declares this page but registered no content for it._"}]`. Whole query handed through. |
| 56 | `POST /api/v2/extensions/{id}/tools/{name}?run=` | `{input?, cwd?}` → `{content, is_error}` | Relay target of the agent-state MCP server. Not live / unknown → 404 `tool <id>/<name>`; handler throw → `{content: message, is_error:true}` (200). |
| 57–58 | `POST /api/v2/extensions/{id}/outbound/{ref}/{approve\|cancel}` | → `{ok:true}` | `ref` must be digits (400 `ref must be the row's numeric id`); no buffer → 404; emits `extension.changed` after. (`POST /api/v2/outbound/cancel`, github-outbound, also calls `decideExtensionOutbound`.) |
| 59–63 | `GET\|POST\|PATCH\|DELETE\|OPTIONS /api/v2/extensions/{id}/routes/{...path}` | free-form JSON | The ONE v2 route not built from `route()`. Body text → JSON if non-blank (bad JSON → 400); handler = `routes["<METHOD> <path>"]` of a live extension (else 404 `<METHOD> <id>/routes/<path>`); answer `JSON(result ?? {})`; `ExtensionHttpError` → v2 error shape. CORS per manifest `cors_origins` (exact origin match): response gets `access-control-allow-origin: <origin>`, `vary: origin`; OPTIONS from a listed origin → 204 with methods `GET, POST, PATCH, DELETE`, headers `content-type`, `allow-private-network: true`, `max-age: 600`; else 403. |

Row numbers are references (a row may carry several methods). Method count: gmail 15, google 2, meet 11 (incl. 3 OPTIONS), monitoring 5, connectors 5, files/
mermaid/lan/forced-break 9, extensions 19 (incl. 5 catch-all methods) = **66**.

### 2g. The long handlers, step by step

**`ingestMeetLines(code, lines, {left, title, analyze})`** — see §6 Meet for the state machine.

**`completeGmailOAuth(code, nonce)`**: take and CLEAR the pending nonce first (consumed on any
attempt); mismatch/expired → `bad_state` "this sign-in was not started from StackBoard, or it
expired"; exchange code (form POST to token URL: code, client_id, client_secret, redirect_uri,
`grant_type=authorization_code`); no refresh token → `no_refresh_token`; cache access token
(expiry = `expires_in − 60 s`); `GET /profile` with that token → `emailAddress`; write
`settings.google.{refresh_token, account}`; emit `gmail.changed`; return account.

**`fetchGmail(log)`** (cron, every minute): not connected → log `gmail: not connected — nothing
to fetch`, return 0 (never a failed run). `GET /threads?q=<gmail.query>&maxResults=50` →
`storeThreads` (per thread: skip if stored `history_id` equals; else `GET /threads/<id>?format=full`
→ `parseThread(full, account)`; skip empty; `created_at = floor(newest.date/1000)`; UPDATE sets
read_at by `CASE WHEN newMail THEN NULL WHEN anyUnread THEN read_at ELSE COALESCE(read_at, now)`
where newMail = a message id not seen before and not mine; INSERT sets `read_at = anyUnread ?
NULL : now`) → prune `DELETE FROM gmail_thread WHERE fetched_at < now − retention_days·86400` →
log `gmail: N listed, X new, Y updated, Z pruned` → emit `gmail.changed` if anything moved →
`proposeFromGmail(touched, inserted, log)` (errors logged, not thrown) →
`sweepRepliedGmailItems()` (errors logged).

**`aiStudioConnect`** steps (each idempotent, each named for the error message): Create project
(`POST cloudresourcemanager v3/projects {projectId: "stackboard-ai-studio-<6 hex>", displayName:
"StackBoard AI Studio"}` + poll op ≤2 min) when `project` null → Read project (number) → Link
billing (skip if already) → Enable APIs (`serviceusage …/services:batchEnable` generativelanguage,
apikeys, pubsub, billingbudgets, cloudbilling; poll) → API key (find displayName `StackBoard
(Google AI Studio)` else create restricted to `generativelanguage.googleapis.com`; read
`keyString`; quota project header = project) → Spend report topic (`PUT topics/stackboard-ai-studio`,
`PUT subscriptions/stackboard-ai-studio {ackDeadlineSeconds:30, messageRetentionDuration:"604800s"}`,
409 = exists; IAM: add `serviceAccount:billing-budget-alert@system.gserviceaccount.com` as
`roles/pubsub.publisher`) → Read billing account (currency) → Read budgets → Spend report budget
(`StackBoard spend report · <p>`, filter projects=[`projects/<number>`], `EXCLUDE_ALL_CREDITS`,
MONTH, threshold 1.0, notificationsRule → topic, schema 1.0; PATCH `amount,notificationsRule` if a
matching no-services no-spendCap budget exists and differs) → Spend cap (optional: find "Gemini
API" service id; create `StackBoard spend cap · <p>` with thresholds 0.5/0.8/1.0, project-level
recipients, `spendCap.inputState: CONFIGURED`) → List models (`generativelanguage v1beta/models
?pageSize=1000` with `x-goog-api-key`; keep `generateContent`-capable; `{name: displayName, id}`)
→ write provider (existing `isGeminiApiProvider` provider gets new key + models; else add
`{id:"google-ai-studio", label:"Google AI Studio", type:"openai-api", env:{OPENAI_BASE_URL:
"https://generativelanguage.googleapis.com/v1beta/openai", OPENAI_API_KEY}, models}`) and
`settings.gemini {gcloud_account, project, billing_account, spend_report: subscription}`.
Every Google call: 60 s timeout; a 403 whose message matches `/has not been used|is disabled/i`
is retried every 5 s up to 18 times (API enablement propagation).

---

## 3. Data

### 3a. Tables this subsystem owns (DDL in `lib/db.ts` is authoritative)

| Table | Columns | Notes |
|---|---|---|
| `gmail_thread` | `id PK AI, thread_id TEXT UNIQUE NOT NULL, history_id, subject='', snippet='', link='', created_at secs (= newest message), fetched_at secs, read_at secs NULL=unread, messages TEXT JSON '[]', proposed_ts TEXT` | idx `(created_at DESC, id DESC)`. `messages` = `parseThread` output incl. `message_id`, `reply_to` (stripped on the wire). `proposed_ts` is the action-item proposer's watermark (written by orchestrator-flows' `proposeFromGmail`, seconds-as-string). |
| `session_cost` | `claude_session_id PK, path, cwd, scanned_bytes=0, last_request_id, started_at secs, ended_at secs, by_day TEXT JSON '{}' ({day:{model:Tokens}}), updated_at` | idx `cwd`. TOKENS only — dollars are computed on read. |
| `alert_episode` | `source, alert_id, started_at ms (0 = unknown), alert TEXT JSON, ended_at ms NULL=firing` | PK `(source, alert_id, started_at)`; idx `ended_at`. |
| `review_file` | `id PK AI, path UNIQUE, title='', note='', task_id, created_at ms (set by code, no default)` | Core-data lists rows as tasks-workspaces'; the code is here. |
| `ext_<id>_*` | anything | Each installed extension creates its own tables through `host.db`; they survive disable and uninstall. |

### 3b. Tables it writes but does not own

- `agent_run.cost_usd` — `syncRunCosts`: `UPDATE agent_run SET cost_usd=? WHERE id=? AND cost_usd IS NOT ?` for every run joined to a `session_cost` row (one transaction).
- `gmail_sent` — through github-outbound's `enqueueGmailReply` / approve / cancel.
- `action_item`, `notification` — through `proposeActionItems`, `createNotification`, `clearOnce`, `resolveActionItem` (alerts, grafana lapse, review files, extensions, setup parking).
- `task` (+ workspaces, queued messages, runs) — Meet copilot and email-reply spawns (`createTask`, `provisionTaskWorkspaces`, `moveTask`, `enqueueMessage`, `clearQueuedMessages`, `ptyManager.start/stop`, `markRunAutoCompactPending`).
- `cron_job` rows for `ext:<id>:<job>` — the cron engine seeds/prunes them from `extensionJobs()`.

### 3c. Tables it reads

`agent_run` (sid → task/role), `aux_session`, `manager_run`, `workspace` ⋈ `repo` (worktree →
task/repo), `task` (jira_key, title, column), `repo` (name, path), `oneshot_run` (one-shot token
usage, `agent_id`, `started_at` secs), `action_item` (pending review items by `source_link`).

### 3d. Settings (read fresh on every call — tests PATCH and expect immediate effect)

| Path | Read by | Written by |
|---|---|---|
| `google.{client_id, client_secret, refresh_token, account}` | gmail, colab, Docs MCP env | `completeGmailOAuth`, `disconnectGmail` (`refresh_token`, `account` only). `client_secret` + `refresh_token` are secret paths (settings layer). A settings PATCH from the client must never write the token (test). |
| `gmail.{query, retention_days, action_items_from}` | fetch, proposer | client |
| `meet.{enabled, suggest_every_sec (20), repo_ids, max_suggestion_chars (80)}` | meet | client (Meetings screen) |
| `gemini.{gcloud_account, project, billing_account, spend_report}` | usage snapshot, AI Studio options | `aiStudioConnect` |
| `providers`, `launchers`, `default_launcher`, `launcher_roles.{interactive_medium, interactive_hard, oneshot_easy, oneshot_medium}` | usage (tokens, gateway, minimax, agy presence), status (harness cmd, AWS_PROFILE), `host.oneshot` | `aiStudioConnect` (providers) |
| `mcp.servers` | Docs MCP auth (`google-docs` row), Colab row | `ensureColabRow` (adds `{id:"colab", label:"Colab", enabled:true, transport:"stdio", command:"node", args:["mcp-servers/colab/server.mjs"]}` only if no `colab` row) |
| `extensions.{disabled, defaulted, setup_done, config}` | everything that gates | `patchExtensions` (ALWAYS writes the whole group — see §6) |
| `extensions.config.grafana.{url, token, cookie, ignore}`, `.langfuse.{url, public_key, secret_key, user_id}`, `.claude-platform.{admin_key}`, `.forced-break.{work_minutes, break_minutes}`, `.colab.max_units`, `.google-flow.max_credits` | those modules (`max_*` are client-only) | `connectGrafana` (url, token, cookie) |
| `codex.cost.enabled` | Codex cost tracking | — |
| `jira.{host, email, api_token}`, `slack.user_token` | jira/slack probes; meet identity (`jira.email`) | — |
| `tools.defaults` + task `tool_overrides.tools` | `/extensions/tools` via tasks' `toolsOffFor` | — |

### 3e. Files on disk

| Path | Owner | Notes |
|---|---|---|
| `~/.stackboard/meet/` (`STACKBOARD_MEET_DIR`) | meet | `<id>.md` (human transcript + `## Tips`), `<id>.json` (record), `extension.json` (`{seen_at, autostart:{at,ok,hint}}`). Meeting id STEM regex (verbatim): `^[a-z0-9]{1,24}(?:-[a-z0-9]{1,24}){0,5}-\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}$`. Read by people/people_summary (`meetDirPath`) and action items (`meetTranscriptPathFor`). |
| `~/.stackboard/extensions/<owner-repo>/` (`STACKBOARD_EXTENSIONS`) | extensions | Installed clones. **The test host MUST override it** (the suite installs into and `rm -rf`s from it). |
| beside DB: `colab-credentials.json` (0600, ADC `authorized_user` `{type, client_id, client_secret, refresh_token}`), `colab-browser/`, `grafana-browser/` (Chrome profiles, each with `.stackboard-chrome.json` owner file and Chrome's `Singleton*`), `sso-cookies.json` (approveInBrowser only), `gemini-spend-report.json` (`{cost, budget, currency, intervalStartMs, at}`), `forced-break.json` (`{work_start, break_start, seen_at, active_at}`), `playwright-storage-state.json` (0600, `STACKBOARD_PLAYWRIGHT_STATE`) | various | The "beside the DB" rule keeps a test host away from the real login state. |
| `<certs dir>/lan.pem`, mkcert `rootCA.pem` | lan-https | certs dir from `lib/paths.mjs` (`STACKBOARD_CERTS`). |
| Read-only: `~/.claude/projects/*/*.jsonl` (`STACKBOARD_CLAUDE_PROJECTS`), `~/.claude/.credentials.json`, `~/.codex/{auth.json, cloud-config-bundle-cache.json, sessions/**}` (`CODEX_HOME`), `~/.aws/config`, pi agent dir `auth.json`/`models.json`, agy/pi transcripts | costs, usage, status, langfuse | |
| Install-dir assets the Go binary must ship (embed or stage): `public/meet-content.js`, `chrome-extension/`, `extensions/*/stackboard-extension.json`, `scripts/mermaid-render.mjs` (+ its npm deps) or a replacement, `scripts/playwright-shared-login.cjs`, `hooks/langfuse/langfuse_hook.py`, the colab bridge (becomes a Go subcommand), `mcp-servers/agent-state/server.mjs` (the `stackboard-mcp` probe spawns it — becomes `stackboard mcp`) | | Paths appear in wire fields (`extension_path`, extension `dir`) and in spawned argv. |

### 3f. In-memory state (single process — see §6 "strangler")

Gmail `{token, nonce}`; Colab `{pending, reading, balanceError}` + bridge token cache; the Meet
meeting + extension marker cache + winding map; the status round + per-probe in-flight map; the
usage snapshot + per-vendor caches (seat 10 min, profile 30 min, last-good 3 h, gateway/minimax/
agy/codex 2 min, failure TTLs); Flow credits in-flight + the gflow serial queue; mermaid cache
(200); costs route `lastScan`; extension registry (records, registrations, badges); langfuse
agy/pi watermarks; forced-break clock + last typing + last persist.

---

## 4. Background work

### 4a. Builtin cron jobs (the engine is orchestrator-flows; this subsystem supplies `run(log)`)

| Key | Schedule | Run | Owner seam |
|---|---|---|---|
| `builtin:gmail-fetch` | `* * * * *` | `fetchGmail(log)` | `google` |
| `builtin:gmail-queue-sweep` | `* * * * *` | `sweepGmailQueue` (github-outbound) | `google` |
| `builtin:alerts-watch` | `* * * * *` | `watchAlerts(log)`: `listAlerts()`; log each source error `<name>: <error>`; per firing alert `proposeActionItems({source:"extension", source_ref:"<source>:alert:<id>:<started_at??0>", source_link:url, items:[{kind:"task", title:"Investigate: <title>", detail:"Please investigate the following alert:\n\n<brief>"}]})` — a returned row (new) → `createNotification({type:"action_items", title:"Alert firing: <title>[ — <summary>]", actionItemId})`; log `N firing across M source(s); K new` | — |
| `builtin:cost-scan` | `*/5 * * * *` | `scanTranscripts()` + `syncRunCosts()`; log `files= rescanned= bytes= ms= runs_priced=` | `claude` |
| `builtin:usage-refresh` | `*/10 * * * *` | `refreshUsageSnapshot()` (never forced); log counts | — |
| `builtin:mcp-health` | `*/5 * * * *` | `refreshStatusChecks(["stackboard-mcp"])` then standing `session_crashed` notification / `clearOnce` (orchestrator-flows writes the notification half) | — |
| `builtin:session-sweep` | `*/30 * * * * *` | includes `sweepGoneReviewFiles` | — |
| `ext:<id>:<job>` | per `host.job` | the extension's `run(log)` | installed ext |

`extensionJobs()` returns `{key:"ext:<id>:<job>", name:"<Extension name>: <job name>",
initialSchedule: () => spec.schedule (5-field, or 6 with leading seconds), run}` for live
extensions; `jobEnabled(key)` = `ownedEnabled("jobs", key)`; the cron prune spares `ext:` rows
until `extensionsLoaded()` is true.

### 4b. Boot

- `loadExtensions()` runs **LAST** in `/api/internal/restore` and is awaited: `discover()` →
  `gateOnDefault()` → `gateOnSetup()` → activate every enabled, error-free record with a `main` →
  `registry.loaded = true` → read installed origins (`git remote get-url origin`).
- `setTimeout(sweepMeetingTasks, 45 s)` in the restore path (closes copilot tasks a restart
  stranded; a beat after heartbeat + lapse so a live call re-adopts first).
- Usage snapshot is empty after a bounce until the first `GET /status/usage` (which builds it) or
  the next `*/10` tick.

### 4c. In-process timers

Meet: per-meeting end timer (30.5 s after the last post), inject timer
(`max(0, injectedAt + suggest_every_sec·1000 − now)`, re-armed every 4 s while busy/unsettled),
notify throttle (2 s), busy cap (120 s), wind-down timer per copilot task (300 s). Colab Connect
3-min settle timer. Langfuse agy send delayed 1.5 s after the hook; pi on `setImmediate`. Forced
Break has no timer (clients poll the route); it persists on change or every 60 s.

### 4d. Event bus

| Event | Payload | Emitted when | v2 stream |
|---|---|---|---|
| `gmail.changed` | `{}` | OAuth done, disconnect, read/unread/read-all, fetch moved/pruned rows | whole `gmail` |
| `meet.changed` | `{}` | call start/end, title change, suggestions, first extension hello, autostart verdict change, captions (throttled 2 s), lines turning "sent" | whole `meet` |
| `usage.changed` | `{}` | every `refreshUsageSnapshot` | whole `usage` |
| `status.changed` | `{id, ok}` | per probe whose `ok` flipped (or first-ever verdict) | `status`/id |
| `extension.changed` | `{id}` | `host.changed()`, a badge CHANGE, config set, switch, setup stamped, install/update/uninstall, outbound decision | `extension`/id |

Subscriptions: `run.compacted` (`{taskId, …}`) — meet stops a winding copilot's session.
`host.events.on/onAny` lets an extension subscribe to ANY bus event (`lib/events.ts` is the list).

---

## 5. External processes and remote APIs

"login shell" = `loginShellRun(platform, cmd, env)`: POSIX `$SHELL -lc "<cmd>"`; win32
PowerShell `-NonInteractive -Command <cmd>` — needed because a host launched from the .app has
launchd's PATH (no Homebrew, no `~/.local/bin`).

### 5a. Processes

| Process | argv / env | Timeout | Who |
|---|---|---|---|
| `git` | `clone --depth 1 -- <url> <dest>`; `-C <dest> pull --ff-only`; `-C <dir> remote get-url origin`. argv only, never a shell string. | 120 s, 4 MB | extensions |
| `npm` (beside the host's node binary, else PATH) | `install --omit=dev --no-audit --no-fund`, cwd = extension dir, only if `package.json` exists | 300 s | extensions |
| `node <runner>` | **new in Go**: the out-of-process extension runner (§7b) | — | extensions |
| Chrome / Chromium / Edge (first existing of `/Applications/Google Chrome.app/…/Google Chrome`, `/Applications/Chromium.app/…/Chromium`, `/Applications/Microsoft Edge.app/…/Microsoft Edge`, `/usr/bin/google-chrome`, `/usr/bin/chromium`) | `--remote-debugging-port=<9400+rand(400)> --user-data-dir=<profile> --no-first-run --no-default-browser-check --remote-allow-origins=* [--headless=new] <url>`, detached (own process group), stdio ignored | up to 10 min headful (Grafana), 3 min (Colab Connect), 30 s headless (Colab balance) | browser |
| `open <url>` / `cmd /c start "" <url>` / `xdg-open <url>` | consent URL when no Chrome | — | colab |
| login shell: `<google-docs command> <args…> auth` | env = process env + row env + `GOOGLE_CLIENT_ID/SECRET` fills | 5 min | gmail |
| login shell: `gcloud auth list --format=json`, `gcloud auth print-access-token --account=<acct>` | | 30 s / 15 s | AI Studio, usage |
| login shell: `command -v gflow` (win32 `(Get-Command gflow).Source`); `uv tool install gflow-cli` (only if `STACKBOARD_GFLOW` unset) | | 30 s / 5 min | flow |
| `gflow auth login --browser chrome` | | 5 min | flow |
| `gflow credits user --json` | env + `GFLOW_CLI_HEADLESS=1 GFLOW_CLI_UPDATE_CHECK=0`; in-flight shared | 45 s | flow (probe + gauge) |
| `gflow image t2i --aspect <a> --out-file <abs> --json [--model <m>] -- <prompt>` | serialized globally (one at a time) | 4 min, 8 MB | flow |
| `agy -p /usage` | cwd = tmpdir; env minus `STACKBOARD_RUN_ID`, `STACKBOARD_PI_CONFIG`, `CLAUDECODE` | 20 s | usage |
| `ssh <ControlMaster opts> <host> 'cat "$HOME/.claude/.credentials.json" 2>/dev/null \|\| security find-generic-password -a "$USER" -s "Claude Code-credentials" -w 2>/dev/null \|\| true'` | per distinct `repo.ssh_host` | 10 s | usage |
| `security find-generic-password -s "Claude Code-credentials" -w` (darwin; args from `keychainLoginArgs`) then `~/.claude/.credentials.json` | | 5 s | usage |
| `gh api rate_limit --jq '"\(.rate.remaining)/\(.rate.limit)"'` | | 5 s | status |
| `aws sts get-caller-identity --output json [--profile <p>]` (p = default launcher env `AWS_PROFILE` or first SSO profile in `~/.aws/config`) | | 8 s | status |
| `<claude bin> --version`; `<claude bin> --effort __probe__` (only if the launcher cmd has `--effort X`) | bin = first word of the claude harness cmd | 5 s | status |
| login shell: `'<bin>' --version`, `'<bin>' login status` (codex) | codex/agy/pi | 10 s | status |
| `git --version` | | 3 s | status |
| `node mcp-servers/agent-state/server.mjs` (stdin ignored, exit 0 = ok, stderr non-stack lines as hint) → Go: `os.Executable() mcp` | | 8 s SIGKILL | status |
| login shell: `command -v uv >/dev/null 2>&1 && echo uv \|\| (python3 -c "import langfuse" 2>/dev/null && echo python3)` | | 8 s | langfuse probe |
| `git config --global user.name` / `user.email` | | sync | meet kickoff identity |
| `ioreg -c IOHIDSystem -r -d 1 -k HIDIdleTime` (darwin, unless `STACKBOARD_FORCED_BREAK_HID=0`) | parse `"HIDIdleTime" = <ns>` | 2 s | forced-break |
| `node scripts/mermaid-render.mjs` | stdin `{"source"}`, stdout one JSON line `{ok, svg}` / `{ok:false, kind:"source"\|"renderer", message}` | 30 s SIGKILL | mermaid |
| `claude` interactive sessions (meet copilot role `meeting`, email reply role `email_reply`) | via pty-terminals `ptyManager.start(taskId, {resumeTitle?, autoTitle, appendSystemPrompt, extraMcpIds, launcherName, role})` | — | meet, email |
| Langfuse transcript hook (in the Claude `--settings` file, Stop + SessionEnd, non-win32): `export LANGFUSE_BASE_URL='…' LANGFUSE_PUBLIC_KEY='…' LANGFUSE_SECRET_KEY='…' LANGFUSE_USER_ID='…' LANGFUSE_FLUSH_AT=10; S="$STACKBOARD_HOOKS_DIR/langfuse/langfuse_hook.py"; if command -v uv >/dev/null 2>&1; then exec uv run --quiet --script "$S"; else exec python3 "$S"; fi` (single-quote escaped `'\''`) | session env gets only `STACKBOARD_TRACING=langfuse` | — | langfuse (wired by agent-driver's `hooks.ts`) |
| Colab stdio bridge (per session MCP): `{id:"colab", transport:"stdio", command:"node", args:[<install>/mcp-servers/colab/server.mjs], env:{COLAB_CREDENTIALS:<path>}}` → Go: `stackboard mcp-colab` (or similar) | | — | colab (resolved by tasks' `toResolvedMcpServer`) |
| Playwright MCP env (added by tasks' `toResolvedMcpServer` for the `playwright` row): `PLAYWRIGHT_MCP_ISOLATED=1`, `PLAYWRIGHT_MCP_STORAGE_STATE=<state file>`, `PLAYWRIGHT_MCP_INIT_PAGE=<install>/scripts/playwright-shared-login.cjs` — unless the row's args/env match `^(--(user-data-dir\|cdp-endpoint\|endpoint\|extension\|isolated\|storage-state\|config\|init-page)(=\|$)\|PLAYWRIGHT_MCP_(USER_DATA_DIR\|CDP_ENDPOINT\|EXTENSION\|ISOLATED\|STORAGE_STATE\|CONFIG\|INIT_PAGE)$)`; creates `{"cookies":[],"origins":[]}\n` 0600 if missing | | — | playwright login |

### 5b. Remote APIs

| Service | Endpoints | Auth / notes |
|---|---|---|
| Google OAuth | `https://accounts.google.com/o/oauth2/v2/auth` (consent: `client_id, redirect_uri, response_type=code, scope, access_type=offline, prompt=consent, state`); `https://oauth2.googleapis.com/token` (form; code exchange + `refresh_token` grant); `https://oauth2.googleapis.com/revoke?token=` | Gmail scope (verbatim, space-joined): `gmail.readonly gmail.send drive.readonly drive.file` under `https://www.googleapis.com/auth/`. Colab: `https://www.googleapis.com/auth/colaboratory openid email`, state `colab:<32 hex>`. Error body `{error, error_description}` → `GmailApiError(code=error\|http_<status>)`. |
| Gmail | `https://gmail.googleapis.com/gmail/v1/users/me` + `/profile`, `/threads?q&maxResults&pageToken`, `/threads/<id>?format=full`, `POST /messages/send {raw: base64url(mime), threadId}` | Bearer; on 401 (when using the cached token) drop the cache and retry ONCE; error `{error:{status,message}}` → `GmailApiError(status\|http_<n>)`. |
| Drive v3 | `GET https://www.googleapis.com/drive/v3/files/<id>?fields=name&supportsAllDrives=true` (null on any failure); `POST …/files/<id>/copy?supportsAllDrives=true&fields=id {name}` | 401/403 on copy → `GmailApiError("scope", "…Re-run Connect on Settings → Google: the stored consent predates the Drive scopes…")`. |
| Hosted Colab MCP | `POST https://colaboratory.googleapis.com/mcp` JSON-RPC, `accept: application/json, text/event-stream` | Bearer from the ADC refresh (token cached until 2 min before expiry, keyed by file CONTENT; scope must include `auth/colaboratory`). No `x-goog-user-project`. No client timeout (`execute_code` ≤600 s). Probe calls `tools/call get_subscription`. |
| Colab signup page | `https://colab.research.google.com/signup` scraped in Chrome: walk shadow roots for `You currently have ([\d.,]+) compute units` | Session from the Connect window's profile. |
| Grafana | `GET <url>/api/alertmanager/grafana/api/v2/alerts?active=true&silenced=false&inhibited=false` with `authorization: Bearer <glsa token>`, `accept: application/json`, `cookie: <gate cookies>`; **no redirect following**; 10 s | In the signed-in tab (page JS): `GET /api/user` → `GET /api/serviceaccounts/search?perpage=100&query=StackBoard` → create `{name:"StackBoard", role:"Viewer"}` if absent → `POST /api/serviceaccounts/<id>/tokens {name:"stackboard-<ms>"}` → `{token: key}`. |
| Google Cloud (AI Studio) | cloudresourcemanager v1/v3, cloudbilling v1 (`billingAccounts`, `projects/<p>/billingInfo`, `services?pageSize=5000`), serviceusage v1, apikeys v2, pubsub v1, billingbudgets v1, generativelanguage v1beta `models` | Bearer = `gcloud auth print-access-token --account`; `x-goog-user-project: <project>` on apikeys/pubsub/budget calls. Usage snapshot: `POST pubsub v1/<subscription>:pull {maxMessages:100, returnImmediately:true}` then `:acknowledge {ackIds}`, 15 s. |
| Anthropic OAuth (seats) | `GET https://api.anthropic.com/api/oauth/usage`, `GET …/api/oauth/profile` | headers verbatim: `authorization: Bearer <token>`, `anthropic-beta: oauth-2025-04-20`, `User-Agent: claude-code/2.1.259`; 10 s. Rate-limited PER ACCOUNT — honour `retry-after`. |
| Anthropic Admin (Claude Platform) | `GET https://api.anthropic.com/v1/organizations/analytics/cost?starting_at=<UTC month start ISO>` | `x-api-key`, `anthropic-version: 2023-06-01`, `anthropic-beta: analytics-usage-cost-2026-08-24`; 8 s; `sum(data[].cost.amount)/100` USD; 0 in the month's first hour. |
| LLM gateway budgets | `GET <provider ANTHROPIC_BASE_URL origin>/api/governance/virtual-keys/quota` with `x-bf-vk: <ANTHROPIC_API_KEY>` (only providers whose base URL matches `/bifrost/i`) | dedup by url+key; launchers sharing a key listed together. |
| MiniMax | `GET <base origin>/v1/token_plan/remains`, Bearer key | only hosts matching `(^\|\.)minimaxi?\.(io\|com)$`. |
| ChatGPT (Codex usage) | `GET https://chatgpt.com/backend-api/api/codex/usage` then `/wham/usage` | Bearer from `~/.codex/auth.json` (`auth_mode:"chatgpt"`), `ChatGPT-Account-Id` from tokens or `cloud-config-bundle-cache.json`; 10 s. |
| Langfuse | probe `GET <host>/api/public/projects` (Basic `pk:sk`; 403 = ingestion-only key = OK); traces `POST <host>/api/public/otel/v1/traces` (OTLP/JSON, `x-langfuse-ingestion-version: 4`, 15 s, fire-and-forget) | |
| Jira / Slack (probes only) | `GET <jira host>/rest/api/3/myself` Basic; `POST https://slack.com/api/auth.test` Bearer (UNPACED raw fetch) | 8 s |

---

## 6. Invariants and traps the Go port MUST preserve

### Extensions (`docs/claude-notes.md` § "extensions.ts — the extension system", `lib/extensions.ts`, `docs/extensions.md`)

- **Enabled is the default.** `settings.extensions.disabled` is an opt-OUT list; `extensionEnabled(id) = !disabled.includes(id)` is the ONE predicate every seam reads. (A board predating extensions must run exactly as before.)
- **`settings.extensions` is replaced WHOLE by `updateSettings`** — every writer goes through one `patchExtensions(patch)` that re-reads the group and carries the members it is not changing. "Three callers spelled the carry by hand, which is exactly how a fourth member gets dropped."
- **`default_enabled:false` parks ONCE**: on discover, an id not yet in `defaulted` is added to both `disabled` and `defaulted`; a user who switches it on afterwards keeps it on. `setExtensionEnabled` also adds a still-default-pending id to `defaulted` ("a switch IS the user's choice").
- **A first-run `setup` is mandatory by ONE list entry**: pending = `setup_done[id] !== setup.version`; `gateOnSetup` parks pending ids in `disabled`; the switch 409s while pending; `POST …/setup` stamps and unparks ONLY if the step parked it ("a Setup button is not a second power switch"). Notify (`extension_setup`, title `"<Name> needs one setup step before it can run — finish it on the Extensions page."`, `fix.link` = the action path when it is a bodiless POST, else `/extensions`) ONLY when `setup_done[id]` existed (the user had finished an older version) — a never-set-up bundled step must not nag a fresh install.
- **The wire agrees with the gate during the boot window**: `enabled = extensionEnabled && !setupPending && !defaultPending` (reads are served before `loadExtensions` finishes; `ensureDiscovered` self-discovers manifests when the registry is empty and not loaded).
- **`apiWithdrawn`**: bundled extensions only; skip an enabled one OR a setup-pending one (its setup button must not 404); prefix match by path SEGMENTS, `*` = exactly one segment, prefix may be shorter than the path.
- **Off means never built (2026-11-25)**: no placeholder, no hint; data and settings stay so a re-enable is lossless. `owns.agents/flows/flow_events/api` are host-side only (never on the wire); `owns.guards` IS on the wire.
- **`ownedEnabled(kind, name)`**: true unless a BUNDLED extension owns `name` under `kind` and is off. `jobEnabled`, `checkEnabled` are this. Consumed by cron, status, agents/flows routes, agent-hooks' guard set (`ownedEnabled("guards", …)`), outbound guard.
- **An extension owns CODE, never configuration** — there is no `owns.presets`; `host.preset` is additive content for installed extensions only (`test/extension-manifests.test.mjs` pins it).
- **Discovery**: bundled root wins an id; a second claimant stays listed under `<id>@<n>` with `error: id "<id>" is already taken by <dir>`; an unreadable manifest still gets a row under the sanitized dir name (or `broken`) with `error: manifest: <reason>`; a live record's registrations survive a re-discover when its dir is unchanged.
- **Manifest validation** (verbatim rules): id `^[a-z][a-z0-9_-]{0,63}$`; name required; `main` relative, no `..`, no leading `/`, and the resolved entry must stay inside the dir; page ids same regex, placement ∈ sidebar/toolbox/hidden (default sidebar); field type ∈ text/secret/number/bool/select (default text), `options` only for select, `default` string/number/bool else null; `setup` needs a title, `action.path` must start `/api/v2/`, method ∈ GET/POST/PATCH/DELETE (default POST), version default 1; `cors_origins` filtered by `^https?://[^\s/]+$`; `default_enabled = raw !== false`.
- **`activate` is idempotent** (`active` flag) — an install racing the boot load must not register twice. A `register` that throws puts its stack on the record's `error` and is deactivated; the host keeps running.
- **Deactivate withdraws everything**: call the `register` return value (cleanup), unsubscribe every bus listener, clear jobs/routes/pages/tools/checks/slots/cards/badges/outbound/onAcceptReply/alerts/presets/onDisable/onConfig/mcpServer.
- **`onDisable` runs on switch-OFF and uninstall only — never on update or reload**, is NOT awaited (an uninstall can take a minute), and switching off forgets `setup_done[id]` so the step is asked again on the way back.
- **`onConfig(next, prev)` runs before anything is stored**; a throw refuses the Save (400, nothing written). It runs for `host.setConfig` too.
- **Install**: `owner/repo` → `https://github.com/<owner>/<repo>.git`; `https?://|git@|ssh://|git://|file://` pass through; an existing absolute path passes; dir name = last two path parts joined `-`, `[^\w.-]`→`-`; an existing `.git` → `pull --ff-only` instead of clone; a failure after a FRESH clone removes it; id already installed from another dir → 400. A reinstall comes up enabled (uninstall dropped the id from `disabled`); uninstall keeps `config`.
- **Contribution points cost nothing unless registered**: `slots` on the wire (`task`, `cards`, `outbound`) is what the client gates on; cards are ONE call per board; `host.badge` raises a frame only on a CHANGE (floor, ≥0; 0 deletes).
- **Extension tools**: a running session keeps the tool list it started with (the MCP server fetches once). Probe ids are namespaced `<ext>:<probe>` and the Check carries the namespaced id (else the round drops it); a throwing probe → `{ok:false, detail: message}`.
- **`decideExtensionOutbound`** emits `extension.changed` after; `extensionOutboundRows()` is synchronous in TS and feeds the outbound UNION and priority candidates (one pass).
- **`acceptExtensionReply(item)`**: the extension id is `source_ref` up to the first `:`; no hook → null (accepted with no task).
- **Setup action success is not the HTTP status alone**: a 200 carrying `ok:false` (top level or any item) is a failure the client will not stamp — every host route used as a `setup.action` (`/colab/connect`, `/grafana/connect`, `/google-flow/login`) must keep answering `{ok, detail}` with 200.
- **`test/api-v2/extensions.test.mjs` runs SOLO** (`startHost({solo:true})`) — switching extensions withdraws routes other files call.
- **A PATCH that flips the switch refreshes the usage snapshot unforced** — or a gauge lingers until the next tick.

### Gmail (§ "gmail.ts — the Email feed")

- **Feed and trigger are two fields on purpose**: `gmail.query` (Gmail search syntax; default `in:inbox newer_than:7d -category:promotions -category:social`) decides the feed; `gmail.action_items_from` (comma-separated substrings of the sender address, default `docs.google.com`, blank = every thread) decides what reaches the one-shot — and only a message that is NOT the user's own counts.
- **Read state is LOCAL**: mirrored from the `UNREAD` label on fetch, a new message from someone else re-opens, never written back to Gmail.
- **Incremental**: one `threads.list` per pass (maxResults 50); `threads.get` only when `historyId` moved; prune by `fetched_at` so a manual backfill (`fetchGmailQuery`, up to 500, `keepUnchanged` bumps `fetched_at`) is not deleted by the next pass; manual fetch never proposes.
- **Not connected ⇒ the cron job is a quiet logged no-op**; the Refresh route answers 409 ("a click deserves an answer where a schedule does not").
- **OAuth**: `access_type=offline` + `prompt=consent` (a reconnect after revocation still gets a refresh token); nonce = 16 random bytes hex, 10-min TTL, single use, CLEARED before comparison; no broker — the secret is local and the host exchanges the code itself.
- **A new scope arrives only on a fresh consent, never a refresh** — Drive copy's 401/403 says "Re-run Connect".
- **`googleDocsMcpEnv(own)`** fills `GOOGLE_CLIENT_ID`/`GOOGLE_CLIENT_SECRET` only where the row's own env leaves them blank, and returns `{}` while `google` is off.
- **`accessToken()` reads `not_connected` while `google` is off** (off makes every Gmail call inert).
- **A Gmail-sourced `reply` item is a real reply**: Accept spawns the `email_reply` agent on the THREAD (`startEmailReply`); it must never route into the Slack reply path (that resolves a `slack_activity` id and would find the wrong conversation).
- **Reply MIME** (verbatim): headers `From`, `To` (", "-joined `formatAddress`), `Subject` (RFC 2047 `=?UTF-8?B?…?=` only when non-ASCII; CR/LF folded to space), `In-Reply-To` + `References` = the answered `Message-Id` when known, `MIME-Version: 1.0`, `Content-Type: text/plain; charset="UTF-8"`, `Content-Transfer-Encoding: base64`; CRLF line ends; body = text with `\n`→`\r\n`, base64, wrapped at 76 chars. `formatAddress` quotes a display name containing `",;:<>@` (unless encoded), escaping `"`. `replySubject`: blank → `Re:`; existing `/^re\s*:/i` kept; else `Re: <s>`. Reply, not reply-all.
- **`parseThread`**: first `text/plain` + first `text/html` in the MIME tree (attachments skipped by filename, nested multipart walked), `text = plain ?? htmlToText(html)` (regex pass; links keep their target in brackets); `date` = `internalDate` ms; `mine` = From email equals the account (lower-cased); subject = first non-empty message subject; snippet = last message's (entities decoded); link = `https://mail.google.com/mail/u/0/#all/<threadId>` (verbatim). Base64url decoding must tolerate missing padding.
- **`buildThreadContext`**: `Subject: <s or (no subject)>`, then per message a blank line, `[n] ` (when numbered), `<name or email>[ (you)] · <ISO>:`, body clipped to 4000 chars + `…`.
- **The callback is a plain legacy route answering an HTML page** (a person closes it); it gates by hand (404 while the owner is off and not setup-pending).

### Email reply task (`lib/email_reply_task.ts`)

- Task: `title`, description `Email reply — <subject or (no subject)>`, the chosen repo as a worktree-LESS repo; kickoff from `EMAIL_REPLY_KICKOFF_TEMPLATE` (overridable via `kickoffTemplateFor("email_reply", …)`) with `{title, detail, thread_id (row id as string), link, recipients, subject, conversation (numbered context)}`; queue cleared then the kickoff enqueued; no repo → return without spawning. With a repo: provision, move to `in_progress`, start PTY role `email_reply` with the agent's system prompt / MCP ids / launcher, `deliverKickoffNow`.
- `finishEmailReplyTask(taskId)` (called by gmail_queue after a send): move to `done` only if not done/obsolete AND the latest run's role is `email_reply`.

### Meet (§ "meet.ts — the Google Meet copilot")

- **One in-memory meeting** — an INSTANCE: `id = <code>-YYYY-MM-DDTHH-MM-SS` (LOCAL time of start). A new instance starts when there is none, the code differs, or the current one is not live (a daily standup reuses its link; a heartbeat with no live call starts a new one on the same code). Ending the previous live one on a switch: set `ended_at`, persist, end its agent.
- **Live** = `endedAt === null && now − lastSeen < 30 000 ms`. Every post resets a 30.5 s end timer. **`left: true` ends the call at once and NEVER starts one** (returns `[]`).
- **Block id REPLACES** (Meet refines a caption in place); first-seen `at` is kept on replace; empty text ignored; same text no-op. **Twin fold**: an unseen id whose same-speaker same-text line arrived <5 s ago is aliased onto the first (two script copies numbering the same blocks) — aliases also apply to later refinements.
- **Title**: `undoubleTitle` (a string that is exactly two copies of a half → the half), trimmed, ≤120 chars; equal to the code → unnamed.
- **Persist whole on every growth / end / suggestion**: `<id>.md` (`# Meet <title (code) or code> — <local datetime>`, one `**Speaker**: text` per line, then `## Tips` with `- <hh:mm:ss> — text _(why)_`) and `<id>.json` (`{id, code, title, since, ended_at, lines (with sent), suggestion_history}`). Write failures are logged, never thrown.
- **`meet.changed`**: immediately on call start, end, title change, suggestions, autostart verdict change, first-ever hello; captions throttled to one per 2 s.
- **Extension hello**: `markExtensionSeen` writes the marker at most once an hour; emits only on the very first hello. The autostart verdict writes every time, emits only on change; `hint` stored only when `ok` false.
- **Copilot spawn** (through the `meeting_copilot` flow on call start — `runBuiltinFlow("meeting_copilot", null, {code})` → action `start_meeting_copilot` → `startMeetingCopilot(code)`): only if `meet.enabled`, a chosen repo exists (`repo_ids[0]`), and the `meeting` agent is not disabled. **Off / no repo ⇒ transcript only, no agent** — which is also what keeps the test harness from spawning `claude`.
- **The copilot task is the ROOM's, for good**: found by description `Meeting copilot for https://meet.google.com/<code>` (verbatim) and column ≠ obsolete, else created (title `Meet <code>`, worktree-less in the primary repo); moved to `in_progress`; kickoff (`MEETING_KICKOFF_TEMPLATE` via `kickoffTemplateFor("meeting", …)`) with `{user_name (git), user_email (jira.email else git), github_logins, repo_name, extra_memory_dirs (other repos' canonical project memory dirs, comma-joined), code, transcript_path, max_chars, rejoin}`; a live run is reused, else a new PTY with `resumeTitle = task.claude_session_id`; `deliverKickoffNow(…, {markKickoff: !existing})`; the copilot is BUSY from the spawn (reading memory) until its first Stop.
- **ONE message in flight, ever**: inject only when not busy (busy expires after 120 s) and the task's queue is empty; otherwise re-check in 4 s. A batch = dirty lines whose last touch is ≥4 s old (SETTLED) — or everything dirty when forced; nothing settled → re-check in 4 s. The batch clears those ids from `dirty`, emits `meet.changed`, marks busy, and sends (enqueue + `deliverKickoffNow` if a live run, else `reconcileQueueFlush`). The message text (verbatim from `lib/meet.ts` `injectCaptions`) lists the lines, the last 8 suggestions already made ("do not repeat"), and asks for ONLY `suggest_meet_questions`, ≤3 items, text under `max_suggestion_chars`.
- **`analyze: true`** forces one turn NOW with everything unseen, settled or not, even with nothing new; inert without a copilot.
- **`onMeetingCopilotStop(taskId)`** (agent-hooks Stop handler): clears busy, re-schedules if dirty, and flushes the task's queue to a live run (a goal-driven run gets no `run.idle`).
- **`isMeetingCopilotTask(taskId)`** = current live meeting's agent task OR in the winding map; agent-hooks folds it into `goalDriving` (no judge, no session-stopped ping, no in_testing revert, no column move on prompt).
- **Suggestions**: accepted only from the current meeting's own `agentTaskId`; first 3 non-empty trimmed items; drop any whose normalized text (lower-case, whitespace collapsed, trailing `.?!…` stripped) was already shown this call; `text` clipped to `max` chars, `why` to `2·max` (clip = `slice(0, max−1).trimEnd() + "…"`); all repeats → keep what is showing and answer OK; a non-empty fresh set is pushed to history and persisted.
- **Call end** (`left` or lapse): idempotent on `endedAt`; persist; `meet.changed`; end the agent: `agentTaskId = null` (no more suggestions), task → `done` AT ONCE, register in the winding map (300 s timer → stop the session silently), enqueue the action-items ask (verbatim `actionItemsAsk`, names the repo list) then `/compact The call <code> of <local datetime> just ended. Keep, for the next meeting of this room: …` (verbatim), `markRunAutoCompactPending(runId)` (no "Compacted" ping), deliver. `run.compacted` for a winding task stops its session (silent, no notification).
- **`sweepMeetingTasks`** (45 s after boot): every non-done/obsolete task whose description starts with the copilot prefix and is not a live copilot → stop its run silently, move to `done`.
- **CORS + Private Network Access for `https://meet.google.com` only** (Meet's CSP has no connect-src; localhost is a trustworthy origin; the bookmarklet fetches the host from the page context).
- **`public/meet-content.js` and `chrome-extension/content.js` are ONE script** (`scripts/check-meet-script.sh`); the script guards one instance per page on a `data-stackboard-meet` DOM attribute; 10 s heartbeat; `pagehide` beacon `text/plain`.

### Alerts / Grafana (§ wire `docs/api_v2/alerts.md`)

- Each source is bounded at 15 s; a throw, timeout or non-array answer is that source's `error`, never a failed response. Coercion: rows without a string/number `id` dropped; `title` default `Alert`; `severity`/`url` non-empty string or null; `summary` string or ""; labels/annotations keep only string values; `started_at` finite number rounded, else null.
- **`brief`** (verbatim shape): line 1 `[<severity>] <title>[ — <summary>]`; line 2 `Source: <source name>[ · firing since <ISO>]`; `Labels: k=v, …` excluding `alertname`/`severity`; each annotation except `summary` as `k: v`; `Link: <url>`.
- **History**: an episode is upserted on every read of a source that ANSWERED (re-listing re-opens it: `ended_at = NULL`); an open episode absent from a good read ends at `now`; a FAILED read never ends anything; ended episodes older than 30 days are deleted; all in one transaction.
- **alerts-watch files ONE item + ONE notification per firing episode** (dedup is `proposeActionItems`' per-ref title dedup on ref `<source>:alert:<id>:<started_at>`).
- **Grafana**: `redirect: manual` — a 3xx means the SSO gate in front of Grafana lapsed; 3xx/401/403 → standing fault `createNotification({type:"action_items", title:"Grafana's sign-in has lapsed — StackBoard is not reading <url>'s alerts.", once:"Grafana's sign-in has lapsed", fix:{title:"Sign in to Grafana again", detail, link:"/api/v2/grafana/connect"}})` and a thrown source error; a good read `clearOnce("action_items", LAPSED)`. Drop labels/annotations starting `__`; `id = fingerprint` (rows without one dropped); `title = labels.alertname || "Grafana alert"`; `severity = labels.severity || labels.priority || null`; `summary = annotations.summary || annotations.description || ""`; `ignore` = comma-separated `k=v` pairs filtered out. Not configured → `not signed in — press Sign in on the Grafana card (Extensions)`.
- **Connect**: headful sign-in on the `grafana-browser` profile; the page JS answers null until the tab is on the Grafana origin AND `/api/user` answers JSON; cookies for `<origin>/` minus `grafana_*` are kept as `config.cookie` (`"a=1; b=2"`, null when none) — the gate's session, carried on every read.

### Costs (§ "claude_cost.ts + costs.ts — what the fleet spent", wire `docs/api_v2/costs.md`)

- **Dedup by `requestId`** (fallback `uuid`): one API response is written as one transcript line PER CONTENT BLOCK, each repeating the same usage — a naive sum nearly doubles the bill. The row remembers `last_request_id` so a byte-offset resume cannot re-count a response that straddles the offset.
- Incremental by byte offset; unchanged size → skip; a file that SHRANK → rescan from 0 with fresh `by_day` and no seed. Only lines containing `"usage"` are parsed (others only to find `cwd`, lines <4096 chars); only `type:"assistant"` with `message.usage` count. Split lines on `\n` bytes across chunk boundaries (lines can be megabytes — no 64 KB scanner).
- Tokens: `input_tokens`, `cache_read_input_tokens`, `output_tokens`; cache writes = `cache_creation.ephemeral_1h_input_tokens` / `_5m_` when either present, else `cache_creation_input_tokens` as 5m; `turns += 1`. Day = LOCAL calendar day of `timestamp` (`unknown` if none). `started_at` keeps the first value ever; `ended_at` the latest.
- **TOKENS ONLY are stored; dollars are derived on read at LIST price**: `RATES` table verbatim from `lib/claude_cost.ts`; cache read = explicit `cache_read` rate when present, else 0.1× input; cache write 5m = 1.25× input, 1h = 2× input; unknown model = $0 and its tokens count as `unpriced_tokens`.
- **`rateKey`**: lower-case; strip through the last `/`; strip `global.|us.|eu.|apac.` then `anthropic.`; strip `-v\d+:\d+$` and `:\d+$`; strip an 8-digit date suffix; exact hit wins, else the LONGEST key `k` with `m === k || m.startsWith(k + "-")` — this is what keeps `gemini-3.5-flash-lite` off `gemini-3.5-flash`'s rate.
- **Attribution order**: `agent_run` sid (standing role → `service`, else `session`) → `aux_session` sid (`aux`) → `manager_run` sid (`manager`) → cwd = a worktree path (`session`) → cwd = `~/.stackboard/manager-cwd` (`manager`) → cwd under `WORKTREES_ROOT` whose first segment is a task `jira_key` (`session`) → cwd inside a registered repo checkout (`local`, label = repo name) → `other` (label = the cwd PATH). Repo: exact worktree → `WORKTREES_ROOT/<key>/<repo>` → `(manager pool)` → longest containing repo path → the cwd itself (`by_repo[].path = id starts with / or ~`). One-shots: repo `(headless)`, kind `oneshot`, by `agent_id`.
- Transcript listing skips a symlinked project dir whose target is inside the root (counted once); only `*.jsonl` regular files; id = file name minus extension.
- Windows: today/7d/30d = local-day start `days−1` days back; `all` = none. **`by_day` covers EVERY day from the window start (or first dated day) through max(today, last day), billed or not** (test). `basis: "anthropic_list_price"`. All breakdowns sorted by cost desc (`by_agent` then by calls). `by_task` rows for deleted tasks: key `#<id>`, title `(deleted task)`.
- **Claude harness off** → session spend dropped (one-shot spend kept) and the route does not scan.
- `geminiSpendSince(fromMs)` = list-price USD of `oneshot_run` rows since then whose `rateKey` starts `gemini-`.

### Usage snapshot (§ wire `docs/api_v2/insight.md`, comments in `lib/usage_snapshot.ts`)

- **One place reads upstream**: the `usage-refresh` cron (every 10 min, matching the 10-min seat cache — a 2-min tick kept seats pinned at HTTP 429) and `?refresh=`; every other read serves memory. **The cron never forces**; `force` (user button) clears the seat cache.
- Seat fetch: per token, in-flight deduped; success cached 10 min with `goodAt`; failure TTL = `clamp(retry-after·1000, 30 s, 2 h)`; within 3 h of the last good result a failure re-serves the LAST GOOD buckets ("stale-but-good rather than blanking"). 401 → reason `token expired — run \`claude\` to refresh, then retry`. Buckets: `five_hour→session "Current session"` (always present, 0 if absent), `seven_day→weekly "Weekly · all models"`, `seven_day_opus`, `seven_day_sonnet`, plus any other `seven_day_<model>` whose utilization exceeds the weekly one, plus `limits[]` of kind `weekly_scoped` with a model display name (ids `weekly_<model lowercase underscores>`, deduped); zero-utilization-no-reset non-session buckets dropped.
- Seat targets: keychain token (Claude harness on), then each provider's `env.CLAUDE_CODE_OAUTH_TOKEN` (deduped by token), then remote hosts over ssh. Profile (30-min cache) gives email + tier; **a seat is dropped only when the profile POSITIVELY says the subscription is dead** (`^(canceled|cancelled|expired|inactive|unpaid)$`); dedup by email, else by session reset time; unavailable seats are filtered out of the final list.
- agy quota only when an agy provider/launcher exists AND the agy harness is on; 2-min cache, 30-s failure fallback seat `antigravity:default` with reason `could not read agy quota: …`. Codex only when the codex harness is on; local transcripts alone still produce a usage block.
- **Gemini spend report**: read the saved report, pull ≤100 messages, keep the newest by `publishTime` (delivery order is not publish order), **write the file BEFORE acknowledging** ("an acked report that never reached disk is a figure lost for good"), any failure falls back to the last report. Subscription regex `^projects/[a-z][a-z0-9-]{4,29}/subscriptions/[A-Za-z][\w.~+%-]{2,254}$`. The gauge (`geminiCreditSeat`): Google's report counts only if its interval starts within [month start − 1 day, next month); label `"<cost> of <budget>"` in Google's currency (en-US currency formatting), detail `Google <time or "Mon D, time"> [+ ~$x since]`; without a report `~$x this month` / `estimate · waiting for Google's first report`; utilization capped at 100; `resetsAt` = next month start.
- **Every vendor timestamp becomes epoch ms at the route boundary** (ISO via parse; Codex `YYYY-MM-DD` day keys → local day start; unparseable days dropped). No date strings anywhere on the wire (`assertDomainOnly` test). `showPacing` is not on the wire.
- Colab balance: at most one headless read at a time; a failed read sets the probe's `balanceError` (cleared by a fresh OAuth callback) — unless the failure is "a sign-in window is already open"; "no sign-in within …" maps to "the sidebar can't read your compute units — the Google sign-in in StackBoard's Colab browser has lapsed".

### Status (§ wire `docs/api_v2/insight.md`)

- **A plain read never probes** (probing would put `gh api` and `aws sts` in the path of every test run). `refresh` NAMES probes; the answer is always the whole cached round.
- `checkIds()` = builtin ids (verbatim order: `jira, gh, slack, aws, claude, oneshot, git, langfuse, grafana, colab, google-flow, claude-platform, stackboard-mcp`) filtered by `checkEnabled`, + harness probes (`codex, agy, pi`) only for a harness IN USE (the default launcher's or an interactive role's, harness on, check enabled), + every live extension probe id. A withdrawn probe NEVER runs, even when named.
- Per-probe in-flight coalescing; the round merges into the previous one (`{id, ok, detail, hint|null}`); `status.changed` only when `ok` flipped or the id was never probed (`flippedChecks`) — a moved `detail` with the same verdict says nothing.
- Probe texts are the client's facts (`detail`/`hint` strings — keep the TS wording; the client keys on `id`). Notable: `stackboard-mcp` ok detail `server starts — sessions get mark_*, pr, slack_post`; the `oneshot` probe fails at `ONESHOT_FAIL_THRESHOLD` consecutive failures with the hint chosen by `/missing\b.*API_KEY/`.
- Extension probes have NO timeout in TS (only the builtins bound themselves) — consider adding one; it changes nothing observable for well-behaved probes.

### Langfuse (§ CLAUDE.md `langfuse.ts`)

- **Keys ride the hook COMMAND, never the session env** — the session env gets only `STACKBOARD_TRACING=langfuse` (the statusline shows `[T]`). No hook on win32. Config incomplete or extension off → no tracing, spawns exactly as before.
- Deterministic ids so re-processing REPLACES traces: traceId = first 16 bytes hex of `sha256("trace:"+key)`; spanId = first 8 bytes of `sha256("span:"+traceKey+":"+obsKey)`.
- Attributes (verbatim keys): `langfuse.observation.{type,input,output,model.name,usage_details,level,status_message,metadata.<k>}`, `gen_ai.request.model`, `langfuse.trace.{name,tags}`, `langfuse.session.id`, `langfuse.user.id`, and on the root span `langfuse.trace.{input,output}`; resource `service.name`; scope `stackboard`; kind 1; ERROR level → `status {code:2, message}`; times in ns as strings, end ≥ start; integers as `intValue` strings; strings/objects JSON-stringified and clipped at 20 000 chars with `… [truncated N chars]`.
- Requests split so each body's spans total ≤700 000 bytes. Tags = given + task `jira_key` + task repo names. `userId` default = `user_id` setting else the OS login name.
- agy/pi senders keep a per-conversation watermark (last step / entry id) in memory and send only newer turns; agy prefers `transcript_full.jsonl` beside the transcript.

### Colab (§ "colab.ts — the hosted Colab MCP")

- **Separate token from the Email feed's** — the `colaboratory` scope ALONE (+openid email) so neither consent narrows the other; the board's OAuth client's project meters the calls, so NO `x-goog-user-project`.
- **Connect holds the request** until the callback settles it or 3 min; a newer Connect settles the older with "a newer Connect replaced this one"; with Chrome it opens the consent page in the dedicated profile and the same window then reads the balance (`evaluateAfterSignIn`; on success it triggers an unforced usage refresh; a window failure settles the request with its detail); without Chrome it opens the system browser.
- Callback: state must equal `colab:<pending nonce>`; refresh token required; granted scope must include the Colab scope; write the credential 0600; `ensureColabRow()` (never over a user's own `colab` row); clear `balanceError`.
- **It IS a Settings → MCP row but resolves to the bridge** (tasks' `toResolvedMcpServer`: `colab` → the bridge; withheld while the extension is off). A plain http row cannot work: the token lives an hour, a session lives for days.
- **Bridge**: one JSON-RPC message per stdin line; requests run concurrently; POST with a fresh token; a REQUEST (has `id` + string `method`) ALWAYS gets one line back carrying its id — the server's JSON when it has an `id`, else `{"jsonrpc":"2.0","id":…,"error":{"code":-32603,"message":"Colab MCP answered HTTP <status>: <first 500 chars>"}}`; auth/network errors → the same error shape with the message; notifications get nothing. Silence would hang the tool call.

### Approval browser (§ "sso_browser.mjs")

- **Raw CDP over a websocket — never Playwright** (~500 MB into the bundle). Methods used: `Target.getTargets`, `Target.attachToTarget {flatten:true}`, `Runtime.evaluate {returnByValue, awaitPromise}`, `Network.getCookies {urls}`, `Browser.close`. Poll every 2 s; a navigation mid-evaluate is not an error; no page target / dead socket = "the sign-in window was closed".
- **`reclaimProfile`** before every launch: a `SingletonLock` symlink `<host>-<pid>` whose pid is dead or host differs → remove `SingletonLock`/`SingletonCookie`/`SingletonSocket` (`cleared`); held by OUR recorded headless Chrome, or our headful one older than 10 min → SIGKILL + clear (`killed`); anything else alive → `busy` ("a sign-in window is already open (pid N) — finish it, or quit that Chrome with ⌘Q"). EPERM on `kill(pid,0)` = alive. The owner file `{pid, headful, startedAt}` is written at spawn.
- Always tear down: `Browser.close` (3 s), wait for exit (8 s), then SIGKILL the whole process GROUP (`-pid`).

### Shared Playwright login (§ "playwright_login.mjs")

- Env, not args (composes with user args and the remote `--config`; precedence CLI > env > file). A user steering the profile is left alone (`isolated` + `userDataDir` is a hard error in the MCP). The state file lives beside the DB (test host isolation), 0600, pre-created. The `.cjs` hook (merge cookies by domain+path+name, localStorage per origin, drop expired, tmp+rename, never throw, a FUNCTION carrying `.default` and `.mergeStorageState`) runs inside the MCP's Node — ship it unchanged.

### Google Flow

- Images are made ONE AT A TIME (global promise chain; a failure does not break the chain); `--` precedes the prompt; output path = `resolve(cwd, path || "flow-image-<ms>.png")`; gflow logs JSON lines — the human-readable detail is the last non-`{` line, ≤300 chars. `STACKBOARD_GFLOW` pins the binary (missing file = not installed; nothing is auto-installed when pinned — the test relies on it).

### Review files (wire `docs/api_v2/files.md`)

- A LINK, never a copy. Kind: extension sets (markdown `.md .markdown .mdx`; image `.png .jpg .jpeg .gif .webp .bmp .svg`; audio `.mp3 .wav .m4a .aac .flac .ogg .opus .aiff`), else sniff the first 8 KB: any NUL byte → `other`, else `text`; unreadable → `other`.
- One pending review item per file (`createNotification({type:"action_items", title:"Review <title or name>[ — from <task title>]", fix:{title:"Review <label>", detail: note + "\n\n" + path, link:"/tools?tab=files&file=<id>"}})`) — the link string is the dedup key (`action_item.source_link`) and the sweep parses it. Delete dismisses pending items; the 30-s session sweep dismisses items whose file is gone.

### Forced Break

- Clock rules (verbatim from `forcedBreakState`): work/break minutes from config (`>0` else defaults 30/5; ≥1 ms); `active_at = max(active_at, HID input time, event ? now : 0, inMeetCall() ? now : 0)`; a break ends on `end_break` or after `break_ms`; while not on break, no input for `break_ms` (or not seen for `break_ms`) resets work; work starts at the first recent input; a due break is HELD by a live Meet call (`meeting`) or a `typing` event in the last 10 s (`typing`); persisted on any state change or every 60 s. **Depends on `inMeetCall()` in-process.**

### Mermaid (§ "The React deletion", `scripts/mermaid-render.mjs` header)

- Rendering stays out of the server process (mermaid needs browser globals). Output contract pinned by `test/api-v2/mermaid.test.mjs`: pure SVG, NO `<foreignObject>` (flutter_svg cannot draw it; `htmlLabels:false`), labels positioned in absolute px (no `em`), long labels wrapped into lines keeping the space at each wrap, theme CSS resolved into attributes, outputs larger than a 64 KB pipe buffer intact, invalid source → 400 with the message, renderer stderr never forwarded. Cache: sha256(source) → svg, FIFO-evict at 200, `cached:true` on a hit.

### Strangler-specific traps

- **In-memory state couples routes and jobs; move them together**: (a) `POST /gmail/connection/url` + `POST /colab/connect` + `GET /api/google/oauth/callback` (one callback serves both nonces); (b) `/api/v2/status` + `builtin:mcp-health` (+ every caller of `refreshStatusChecks`); (c) `/api/v2/status/usage` + `builtin:usage-refresh` + `PATCH /extensions/{id}` (refresh) + settings' synchronous snapshot read (`seatHasSessionBudget` in `lib/settings.ts`, which drives waterfall failover — a seat missing from the snapshot is IGNORANCE, not exhaustion) + Colab Connect's refresh; (d) ALL Meet routes + the `meeting_copilot` flow action + agent-hooks' Stop/UserPromptSubmit/AskUser branches (`isMeetingCopilotTask`, `onMeetingCopilotStop`) + `run.compacted` + `sweepMeetingTasks` + `/api/v2/action-items` (`meetingForCopilot`) + Forced Break (`inMeetCall`) — if Meet moves before agent-hooks, the TS Stop handler reads an empty meeting and runs the judge on every copilot turn; (e) the extension registry (installed extensions' registrations) is read by cron, status, outbound, action items, presets, pty spawn (`extensionMcpServers`), the agent-state MCP server and the route wrapper.
- **Stateless gates can be computed in either process**: `extensionEnabled`, `ownedEnabled`, `apiWithdrawn`, `setupPending` need only the bundled manifests + `settings.json`; the Go front can gate its own routes from day one without owning the registry.

---

## 7. Node/TS dependencies → Go

### 7a. Library map

| Node / TS | Used for | Go |
|---|---|---|
| `better-sqlite3` (via core-data `getDb`) | all tables; `host.db` | modernc.org/sqlite (core-data handle). `host.db` → see 7b. |
| `fetch` / `AbortSignal.timeout` | every remote API | stdlib `net/http` + `context.WithTimeout`; `redirect:"manual"` → `CheckRedirect: func(...) error { return http.ErrUseLastResponse }`. |
| `node:https` request (no headers timeout) | Colab MCP POST ≤600 s | stdlib `net/http` client with no `Timeout` (or 11 min). |
| `child_process.execFile` / `spawn` (detached) | every CLI, Chrome | stdlib `os/exec` + `exec.CommandContext`; Chrome: `SysProcAttr{Setpgid:true}` and `syscall.Kill(-pid, SIGKILL)`; output caps (`maxBuffer`) via a limited writer. |
| `loginShellRun` | gcloud/gflow/uv/harness CLIs | port the 5-line helper (core-data `platform/binaries`) |
| `ws` (CDP client) | approval browser | the websocket package the terminals use (e.g. `github.com/coder/websocket`); ~6 CDP methods hand-rolled. `chromedp` is an option but heavy for this. |
| `crypto.randomBytes`, `createHash` | nonces, mermaid key, langfuse ids | stdlib `crypto/rand`, `crypto/sha256`, `encoding/hex` |
| `Buffer` base64 / base64url | Gmail bodies, raw send, Pub/Sub data | stdlib `encoding/base64` (decode Gmail bodies tolerant of padding: try `RawURLEncoding` after trimming `=`) |
| `X509Certificate.subjectAltName` | LAN IP from the leaf cert | stdlib `crypto/x509` (`cert.IPAddresses`) |
| `readline`, `createReadStream` | JSONL scans (transcripts, rollouts) | stdlib `bufio.Reader` (`ReadSlice`/`ReadBytes`) with byte-offset accounting — NOT `bufio.Scanner` defaults (64 KB line cap) |
| `fs` promises, `realpath`, `stat` | listings | stdlib `os`, `path/filepath` (`EvalSymlinks`) |
| `Intl.NumberFormat(en-US, currency)` | Gemini gauge label | `golang.org/x/text/currency` (+ `x/text/message`) or a small symbol table; Go unit test mirrors `test/gemini-credits.test.mjs` (any currency). |
| `toLocaleString`/`toLocaleTimeString` | meeting stem, `.md` header/tips, compact message, gauge detail | stdlib `time` in `time.Local` (stem format must match the STEM regex exactly; the human strings are not test-pinned) |
| `os.userInfo().username` | Langfuse user id | stdlib `os/user` |
| `zod` schemas | validation + response stripping | explicit structs + the core-data validator; `default(…)` fields → zero/explicit defaults |
| `EventEmitter` bus | emits / `host.events` | core bus (realtime-cli-packaging) |
| `globalThis` singletons | HMR survival | plain package-level state (no HMR in Go) |
| `jsdom` + `mermaid` (+ geometry shim) | `/api/v2/mermaid` | **no Go equivalent.** Option A (parity, least work): keep `scripts/mermaid-render.mjs` + its npm deps as a sidecar the Go host spawns with `node` (the extension runner already requires Node). Option B: render in headless Chrome over the CDP client above with a bundled `mermaid.min.js`, then reproduce the post-processing (CSS inlining, em→px, no foreignObject) in Go — risky against the pinned tests. Recommend A until Node can be dropped. |
| `git`/`npm` via exec | extension install | `os/exec` (unchanged argv). npm: beside the bundled Node, else PATH. |
| ESM dynamic `import()` with `?t=` cache-bust | loading installed extensions | **out-of-process Node runner** (7b). |
| `@playwright/mcp` init-page `.cjs` | shared login write-back | ship the `.cjs` file unchanged (it runs inside the MCP's Node). |
| Python `langfuse_hook.py` | Claude transcript tracing | ship unchanged under the hooks dir. |

### 7b. The extension runtime: in-process ESM → out-of-process runner (every `host.*` method)

Installed extensions are ESM JavaScript repos that call a SYNCHRONOUS, in-process API. The Go
host must run them in a Node child process ("runner") and reproduce `ExtensionHost` over RPC.
Requirements fixed by the conformance suite: `test/api-v2/extensions.test.mjs` installs a fixture
extension from a local git repo and exercises page, slot, cards, routes, badge, outbound,
`proposeActionItems`, `onAcceptReply`, notify/clearNotify, `onConfig`, `onDisable`, `oneshot`,
`preset`, `changed`, `httpError`, tool, job, check, alerts, `host.db` (CREATE TABLE + sync
queries) and a returned cleanup function.

**Shape (recommended):** one runner process PER ACTIVE INSTALLED EXTENSION (bundled ones have no
`main` → no runner). A process per extension makes unload real (kill it — Node has no module
unloading, which is why TS cache-busts with `?t=`), isolates crashes, and makes `update` a
restart. Transport: newline-delimited JSON-RPC 2.0 over the child's stdin/stdout (stderr → host
log prefixed `[ext:<id>]`), **bidirectional and strictly ordered on one channel** (so a settings
push sent before a call is seen before it). The runner is a small embedded `.mjs` (~600–800 lines
JS) written to a temp/install dir and run with the bundle's Node.

**Lifecycle messages (host → runner):**

| Message | Semantics |
|---|---|
| `init {id, dir, main, manifest, settings, port, dbPath}` | runner opens its OWN `better-sqlite3` handle on `dbPath` (WAL; set a busy timeout; host side too), imports `pathToFileURL(resolve(dir, main))`, calls `mod.register ?? mod.default` with the proxy host; a non-function export → error `"<main> must export register(host)"`; a throw → reply `{error: stack}` (host stores it on the record, keeps running). A function returned from `register` is remembered as the cleanup. |
| `unload` | call the cleanup (errors logged), then exit; host kills after a grace period. |
| `settings {…}` | push the whole settings object after EVERY settings write (any subsystem) — backs the synchronous `config()`/`settings()`. |
| `event {name, payload}` | only for names the extension subscribed to (or all, for `onAny`). |

**Registrations (runner → host notifications; allowed at ANY time, not only during `register` —
the fixture calls `host.preset` and `host.badge` from routes):**

| `host.*` | Wire | Host behaviour |
|---|---|---|
| `id`, `dir` | given in `init` | — |
| `log(msg)` | `log {msg}` | `[ext:<id>] msg` to the host log |
| `page(pageId, render)` | `reg.page {pageId}` | host calls `call.page {pageId, query}` → `ExtensionBlock[]` |
| `route(method, path, fn)` | `reg.route {method, path}` (path stripped of leading `/`) | host calls `call.route {method, path, query, body}` → JSON or `{httpError:{code,message}}` |
| `job({id, name, schedule, run})` | `reg.job {id, name, schedule}` (id must match the id regex, else throw in the runner) | key `ext:<id>:<job>`, name `<Ext name>: <name>`; cron calls `call.job {id}`; the runner streams `job.log {runToken, msg}` and answers done/error |
| `tool({name, description, input, handler})` | `reg.tool {name, description, input}` | host calls `call.tool {name, input, ctx:{runId, cwd}}` → string; a throw → `{content: message, is_error:true}` |
| `check({id, label, run})` | `reg.check {id, label}` | host calls `call.check {id}` → `{ok, detail, hint?}`; throw → `ok:false, detail: message`; the host namespaces `<ext>:<id>` (add a host-side timeout) |
| `slot("task", render)` | `reg.slot {slot}` | `call.slot {slot, ctx:{task_id, query}}` → blocks; throw → one markdown error block |
| `cards(render)` | `reg.cards` | `call.cards {taskIds}` → `{[taskId]: {badge, tooltip?}}`; throw → logged, skipped |
| `badge(pageId, count)` | `badge {pageId, count}` | floor, ≥0, store; emit `extension.changed` only on a change |
| `outbound({list, approve, cancel})` | `reg.outbound` | `call.outbound.list` → rows (TS: synchronous — Go blocks on the RPC with a short timeout, ~1–2 s, and treats a timeout like a throw: logged, no rows); `call.outbound.approve/cancel {id}`; host emits `extension.changed` after |
| `proposeActionItems({ref, link, items})` | request → host | `proposeActionItems({source:"extension", source_ref:"<id>:<ref>", source_link: link ?? null, items})` → `ActionItemRow[]` |
| `onAcceptReply(fn)` | `reg.onAcceptReply` | `call.acceptReply {item}` → task id or null (TS synchronous; Accept waits on it) |
| `alerts(list)` | `reg.alerts` | `call.alerts` → rows; host bounds at 15 s and coerces |
| `oneshot({name, system, user, role?, maxTokens?, timeoutMs?, taskId?})` | request → host | `runOneShot({system, user, maxTokens, timeoutMs, launcherName: settings.launcher_roles[role ?? "oneshot_easy"], agentId:"ext:<id>:<name>", taskId})` → `{text}` or `{error}` (a host with no model answers an error, not a hang — test) |
| `preset(preset)` | `reg.preset {preset}` | stored by `preset.id`; listed by core-data's presets while the extension is live |
| `onDisable(fn)` | `reg.onDisable` | on switch-off / uninstall the host sends `call.disable` fire-and-forget BEFORE unloading (not on update/reload) |
| `onConfig(fn)` | `reg.onConfig` | before storing a Save, host sends `call.configWillChange {next, prev}` → ok or `{httpError}` → 400 |
| `mcpServer(fn)` | `reg.mcpServer` | at every session spawn `call.mcpServer {harness}` → `{id, transport:"stdio", command, args, env?}` / `{id, transport:"http", url, headers?}` / null (synchronous in TS; spawn waits — short timeout, a throw/timeout costs only that server) |
| `config()` | local | read the pushed settings mirror `extensions.config[id] ?? {}` (live: a Save is pushed before the next call on the ordered channel) |
| `setConfig(patch)` | request → host | runner runs its own `onConfig` locally first (TS calls it for self-writes too; a throw propagates to the caller), then `setConfig {patch, hooked:true}`; host merges (null deletes), stores via `patchExtensions`, emits `extension.changed`, pushes settings |
| `settings()` | local | the mirror |
| `db` | local | the runner's own better-sqlite3 handle on the same file. Convention: tables prefixed `ext_<id>_`. |
| `events.on(name, fn)` / `events.onAny(fn)` | `subscribe {names \| "*"}` / `unsubscribe` | host forwards matching bus events; all unsubscribed on unload |
| `changed()` | `changed` | emit `extension.changed {id}` |
| `notify({title, type="action_items", taskId=null, once?, fix?})` | `notify {…}` | `createNotification({type, title, taskId, once, fix})` |
| `clearNotify(type, once)` | `clearNotify {type, once}` | `clearOnce(type, once)` |
| `api(path, init)` | local HTTP | the runner fetches `http://127.0.0.1:<PORT><path>` itself (loopback passes the token gate); JSON-parse when possible; non-2xx throws `"<METHOD> <path> → <status>: <first 300 chars>"` |
| `httpError(code, message)` | local | constructs a tagged error `{code ∈ invalid_request\|not_found\|conflict, message}` serialized in route/tool/onConfig replies; the host renders the v2 error shape |

What the host derives from those registrations (the TS `Loaded` record): `slots` on the wire
(`task` keys + `cards` + `outbound`), `badges`, `tools` (owned names + registered names),
`extensionJobs()`, `extensionChecks()`, `extensionAlertSources()`, `extensionPresets()`,
`extensionOutboundRows()`, `extensionMcpServers(harness)` (TS calls it regardless of `live` —
only `extensionEnabled`), `renderExtension{Page,Slot,Cards}`, `callExtension{Route,Tool}`,
`decideExtensionOutbound`, `acceptExtensionReply`. A runner crash → mark the record errored,
drop its registrations, emit `extension.changed`; restart on the next enable/update.

---

## 8. Dependencies on other subsystems

| Subsystem | What this one crosses into |
|---|---|
| **core-data** | `lib/db.ts` handle + DDL for every table in §3; `lib/settings.ts` (`getSettings`, `updateSettings` — group merge semantics; `extensionEnabled`, `harnessEnabled`, `launcherKind`, `resolveLauncher`, `isCliProviderType`, `isGeminiApiProvider`; secret paths for `google.*`); `lib/agents.ts` (`resolveAgents`, `agentMcpIds`; builtin agents `meeting`, `email_reply`, `gmail_actions`; the `meeting_copilot` flow + `start_meeting_copilot` action definitions); `lib/presets.ts` consumes `extensionPresets`, `getExtension`, `installExtension`, `setExtensionEnabled`; the v2 kit (`route`, `ApiError`, `errorResponse`, `page`, `pathId`, `pageParams`, cursors); `lib/platform/{binaries (loginShellRun), client_app (browserOpenArgv), mkcert}`, `lib/paths.mjs` (`certsDir`). Inbound: `apiWithdrawn` in the route wrapper; agents/flows routes call `ownedEnabled`. |
| **tasks-workspaces** | `createTask`, `getTask`, `getTaskByCwd`, `listTasks`, `moveTask`, `provisionTaskWorkspaces`, `enqueueMessage`, `clearQueuedMessages`, `getQueuedMessages`, `sessionTitleFor`, `workspacesWithRepo`, `toolsOffFor`; `listRepos`; `getRun`, `latestRunForTask`, `markRunAutoCompactPending`, `isStandingRole`; `WORKTREES_ROOT`; `canonicalProjectDirFor`. Inbound: `toResolvedMcpServer` calls `colabMcpServer`, `playwrightSharedLoginEnv`, `googleDocsMcpEnv`; task documents call `fetchDriveName`, `copyDriveFile`. |
| **pty-terminals** | `ptyManager.start/stop/liveRunIdForTask`; `deliverKickoffNow`, `reconcileQueueFlush` (message queue). Inbound: spawn calls `extensionMcpServers(kind)`, `langfuseClaudeEnv`, `langfuseTaskTags`. |
| **agent-driver** | `runOneShot` (`host.oneshot`), `oneshotFailureStreak` + `ONESHOT_FAIL_THRESHOLD` (oneshot probe), `parseAgyUsageOutput`/`readAgyActiveAccount`/`agyTranscriptPath`, `piAgentDir`, `readKeychainOAuthToken`, `sshControlOpts`; the agent-state MCP server (relays `share_file`, `generate_image`, `suggest_meet_questions`, `email_post`, extension tools; fetches `/extensions/tools`). Inbound: agent-hooks route calls `isMeetingCopilotTask`, `onMeetingCopilotStop`, `traceAgyTurns`, `tracePiTurns`, `ownedEnabled("guards")`; `lib/hooks.ts` calls `langfuseHookGroup`; codex/oneshot_log call `sendLangfuseTrace`. |
| **realtime-cli-packaging** | the event bus (emits in §4d, `host.events`); `/api/internal/restore` calls `loadExtensions()` last and schedules `sweepMeetingTasks`; the process ledger; bundle staging of the assets in §3e (`chrome-extension/`, `extensions/`, scripts, hooks); the CLI's `stackboard help` reads `GET /api/v2/extensions` (2 s, unknown = on); `/api/v2/status` as liveness probe. |
| **github-outbound** | `lib/gmail_queue.ts` (`enqueueGmailReply`, `approveGmailSend`, `cancelGmailSend`, `getGmailSentRow`, `listPendingGmailSends`, `listGmailSent`, `sweepGmailQueue`) — it calls back `sendGmailReply` and `finishEmailReplyTask`; `outbound_status` UNION consumes `extensionOutboundRows`; `/api/v2/outbound/cancel` calls `decideExtensionOutbound`; outbound guard reads `owns.guards`; `ghAccountLogins` (meet identity). |
| **orchestrator-flows** | cron engine (`allBuiltins`, `runBuiltinsNow`, prune; consumes `extensionJobs`, `jobEnabled`, `extensionsLoaded`); `lib/action_items.ts` (`proposeActionItems`, `proposeFromGmail`, `sweepRepliedGmailItems`, `resolveActionItem`; calls `startEmailReply`, `acceptExtensionReply`, `meetTranscriptPathFor`, `fetchGmail`); `runBuiltinFlow` + the actions runtime (`start_meeting_copilot` → `startMeetingCopilot`); `renderKickoff`, `kickoffTemplateFor`, `MEETING_KICKOFF_TEMPLATE`, `EMAIL_REPLY_KICKOFF_TEMPLATE`; `/api/v2/action-items` calls `meetingForCopilot`. |
| **slack-jira-people** | `createNotification`, `clearOnce` (types `action_items`, `extension_setup`, `extension`, `session_crashed`); Jira consumes `markdownToAdf`; People/people_summary read the meet dir (`meetDirPath`) and `gmail_thread`; the `slack`/`jira` probes live here but hit `auth.test` / `myself`; `jiraConfigured` ANDs `extensionEnabled("jira")`. |

---

## 9. Tests

All HTTP tests boot ONE throwaway host via the harness (`conformance/host.go`, once `test/helpers/host.mjs`) (temp DB/settings; env
overrides `STACKBOARD_MEET_DIR`, `STACKBOARD_EXTENSIONS`, `STACKBOARD_GFLOW` (a missing path),
`STACKBOARD_CLAUDE_PROJECTS`, `STACKBOARD_FORCED_BREAK_HID=0`, `STACKBOARD_DB`, `STACKBOARD_WORKTREES`
…). The Go server must honour every one of those env vars.

| File | Asserts (HTTP level unless noted) |
|---|---|
| `test/api-v2/extensions.test.mjs` (957, SOLO) | Bundled: listed as bundled+enabled with their `owns`; google-meet has no pages and the transcript route takes a Zoom-shaped code (400 on `../etc`); every owned job of an enabled bundled extension is a seeded cron row; Slack off withdraws its cron rows, `slack_post` (in `tools.disabled`), the named `slack` probe, `/api/v2/slack/connection` (404), the Slack guard (PreToolUse `{ok:true}`), its agents/flows/triggers — and on restores all; Jira off → `/jira/connection-test` 404 (no network); DELETE/update of a bundled → 409. Installed fixture: install by path comes up enabled; default-off switched on stays on across reload; page with query; `slots`; slot + cards batched (odd ids only); alerts stamped with the extension id and coerced (id-less dropped, numeric id → string, non-string labels dropped); badge frame only on change; CORS for the manifest origin only (403 otherwise); outbound rows on Approvals/Focus and decided through the host; action items under `extension` source and Accept of a reply reaches the hook; standing fault ONCE + action item, both cleared; one-shot errors (no hang); presets (switch team extensions on, install by path, contributed preset listed, MERGE keeps secrets, probes/repos listed, apply clones nothing); routes incl. `httpError` → v2 shape; tool listed + called (`echo:<text>:<runId>`); job seeded + run on demand (`ticked` log); probe beside builtins; `onConfig` refusal → 400 nothing stored; `onDisable` on off, not on reload; config stored + read live; off withdraws page/routes/tool/job/probe; on restores with config; update from origin reloads; uninstall removes clone + row; setup step parks until done and an update re-raises it; a broken `register` installs with its error on the row; a bad manifest does not install. |
| `test/extension-manifests.test.mjs` (unit, reads sources) | 15 bundled manifests named for their dirs; no `owns.presets`; each withdraws ≥1 seam (google-meet exempt by name); no `main`; owned cron keys exist in `lib/cron.ts`; probe ids exist in `lib/status_checks.ts`; harness ids = `AgentKind`; default install has a launcher per harness; agents/flows/triggers exist and `owns.api` routes exist; MCP tools registered through `tool()`; guards exist with their queue tool; setup actions are real host routes; `verify` names owned probes; settings sections + nav routes exist. **Port note:** it reads TS source files — keep it pointed at the TS tree or rewrite against Go sources. |
| `test/api-v2/gmail.test.mjs` (421) | Connection: unconfigured/disconnected + redirect URI; connect URL 409 naming Settings → Google; mcp-auth 409 likewise; URL carries the scope list and a state nonce once a client is set; a settings PATCH never writes the token; forged-state callback writes nothing; disconnect idempotent; manual fetch 409 + needs a query; refresh 409. Feed: `?ids=` newest first one page; ms timestamps + whole transcript; paging through a `created_at` tie without repeats/drops; 404 thread; PATCH read/unread + read-all. A Gmail-sourced action item listed with source; `task` accept carries the thread as its brief. Queue: composer queues to the newest non-mine message; cancel once then 409; a Gmail refusal recorded on the row; `send_now`; `email_post` (`/gmail/enqueue`) by thread id, unknown → 400. |
| `test/gmail-mime.test.mjs`, `test/gmail-replied-sweep.test.mjs` (unit) | MIME walk, htmlToText, addresses, RFC 2047, reply MIME, context; replied-sweep timing rules (seconds). → Go unit tests. |
| `test/api-v2/meet.test.mjs` (283) | Unseen until hello; autostart verdict on state + survives in the marker; heartbeat starts the call; title de-doubled, code-only title = unnamed; re-sent block id replaces; `analyze` inert without a copilot; room name carried; a second script's copy folded (refinements too); `left` ends at once and never starts one; CORS + PNA preflight for Meet only; script served with this host baked in; knobs under `settings.meet`; suggestions only from the current copilot (400 otherwise); bad code 400. |
| `test/api-v2/alerts.test.mjs` (248) | No Grafana source while off; reads firing alerts with token + gate cookie and maps them (mock Grafana); lapsed gate → one notification whose button signs in, cleared by the next good read; rejected token = source error (200); history ends only on a good read and re-opens; alerts-watch files ONE item + ONE notification per episode; probe counts firing; connect refuses non-http(s) before any window; withdrawn while off. |
| `test/api-v2/costs.test.mjs` (60) | Every day in the window present, billed or not (seeded transcripts under `STACKBOARD_CLAUDE_PROJECTS`). |
| `test/api-v2/insight.test.mjs` (status/usage part) | Plain status read never probes, keys `checked_at, items`, items keys exactly `detail, hint, id, ok`, no label; `?refresh=git` probes only git (ok) and drops nothing else; usage: exact key set, `colab/google_flow/claude_platform` null, arrays always arrays, no snapshot ⇒ empty seats + null codex, no `showPacing`, no vendor date strings. |
| `test/status-check-cache.test.mjs`, `test/status-flip.test.mjs` | Probed verdict cached for plain reads; no event on the same verdict; flip rules (unit). |
| `test/usage-rate-limit.test.mjs`, `test/codex-usage.test.mjs`, `test/gemini-credits.test.mjs`, `test/claude-platform-cost.test.mjs` (unit; the first two re-implement pinned logic) | retry-after honoured, stale-good served; Codex window parsing + plan type; cancelled seat dropped only on positive evidence (local + remote); gauge rules + currencies; month-to-date spend math + first-hour zero + error passthrough. → Go unit tests. |
| `test/api-v2/colab.test.mjs` (46), `test/colab-bridge.test.mjs` | Connect without a client explains; Connect is the setup action and the step gates it; a Colab-state callback nobody waits on writes nothing; bridge answers every request (error without credential), `colabReply` shaping, per-platform opener argv. |
| `test/api-v2/google-ai-studio.test.mjs` (164) | Unknown login never swapped; budget 0 refused; malformed values refused before any step; switch off disables every launcher on a Gemini API provider (only those) and 404s its routes. |
| `test/api-v2/google-flow.test.mjs` (61) | Login without gflow fails and installs nothing (pinned binary); login is the setup action; images refused while off without running gflow; no prompt → 400. |
| `test/api-v2/files.test.mjs` (125) | Link + bytes + re-share in place + delete; text vs binary sniff; ONE notification + item per pending share, removal dismisses; session sweep closes the item when the file is gone; not offered to SSH sessions (standalone MCP twin has no `share_file`); non-file 400. |
| `test/api-v2/mermaid.test.mjs` (221) | SVG render; exact fields; correct diagram; px labels; wrapped labels; no foreignObject; theme CSS → attributes; cache hit + keyed on source; >64 KB intact; invalid → v2 400; no stderr leak; empty source 400. |
| `test/api-v2/forced-break.test.mjs` (131) | Withdrawn while off (default); waits for first input, starts a due break, ends on `end_break`, held while typing; idle after a break's length; manifest defaults when unsaved; unknown event 400. |
| `test/api-v2/config.test.mjs` (lan-https part) | URLs only, no QR keys; `app_url` https, `cert_url` http when an IP exists. |
| `test/langfuse-{codex,agy,pi}.test.mjs`, `test/playwright-shared-login.test.mjs`, `test/sso-browser.test.mjs` (unit; sso-browser needs a local Chrome for some cases) | Trace builders; seed location/injection/user-owned skip + merge + atomic write + closing context; clicker flows, lock reclaim, cookie params, dead browser fails fast, sign-in-form-needs-human. → Go unit tests for the parts ported to Go; the `.cjs` test stays JS. |
| `test/email-html-check.test.mjs` | Client fence (`scripts/check-email-html.sh`) — not server code. |

---

## 10. Proposed Go layout and port order

```
internal/ext/            manifest.go   parse/validate (pure) + the 15 embedded bundled manifests
                         gates.go      extensionEnabled, ownedEnabled, apiWithdrawn, setupPending,
                                       defaultPending, gateOnDefault/gateOnSetup, patchExtensions
                         registry.go   discover, records, toRecord, readers (jobs/checks/tools/pages/
                                       slots/cards/outbound/alerts/presets/mcpServers/accept)
                         install.go    normalize URL, dir name, git clone/pull, npm, remove, reload
                         runner.go     Node child per extension, JSON-RPC both ways (§7b)
                         runner.mjs    (embedded) the JS side of the shim
                         http.go       the 19 extension method-routes
internal/google/         oauth.go      shared client: consent URL, nonce, token exchange/refresh/revoke,
                                       the /api/google/oauth/callback page (gmail + colab states)
internal/gmail/          mime.go       pure port of gmail_mime.mjs (+ Go unit tests)
                         client.go     Gmail/Drive REST, 401-retry, send, Docs MCP env + auth run
                         store.go      gmail_thread queries, storeThreads, fetch + fetchQuery
                         replytask.go  startEmailReply / finishEmailReplyTask
                         http.go       15 gmail routes + /google/mcp-auth
internal/meet/           meet.go       state machine, timers, persistence, copilot spawn/inject/end
                         http.go       11 routes, Meet CORS, embedded meet-content.js
internal/browser/        cdp.go        findChrome, reclaimProfile, evaluateAfterSignIn (+approve if needed)
                         playwright.go playwrightSharedLoginEnv (+ ship the .cjs)
internal/alerts/         alerts.go, grafana.go, http.go (+ builtin:alerts-watch run)
internal/costs/          rates.go (pure), scan.go, report.go, http.go (+ builtin:cost-scan run)
internal/usage/          snapshot.go, seats.go, gateway.go, minimax.go, agy.go, gemini.go (+ pure gauge),
                         codex.go, codexcost.go, claudeplatform.go, http.go (+ builtin:usage-refresh)
internal/status/         probes.go, round.go (cache, coalesce, flip), http.go
internal/langfuse/       otlp.go, codex.go, agy.go, pi.go, probe.go, hook.go (command string)
internal/colab/          connect.go, probe.go, balance.go; cmd: `stackboard mcp-colab` bridge
internal/aistudio/       connect.go, options.go, http.go
internal/gflow/          gflow.go, http.go
internal/files/          files.go, http.go
internal/mermaid/        mermaid.go (sidecar spawn + cache), http.go
internal/adf/            markdownToAdf (+ parser) — only live export of lib/markdown.ts
internal/forcedbreak/    clock.go, http.go
internal/lanhttps/       lanhttps.go, http.go (both routes)
```

Deliberately not ported: `markdownToHtml` / `mrkdwnToHtml` (no callers), `approveInBrowser`
(no core caller since the SSO keeper moved into an installed extension that carries its own
copy — port only if a Go caller appears), `public/meet-content.js` / `chrome-extension/` /
`playwright-shared-login.cjs` / `langfuse_hook.py` / `mermaid-render.mjs` (assets).

Suggested order (each step lands with its conformance file switched to Go and the TS route
disabled behind the strangler; respect the state groups in §6 "Strangler-specific traps"):

1. **Stateless gates** (`internal/ext/manifest.go` + `gates.go`): the Go route wrapper needs
   `apiWithdrawn` from day one; it reads only embedded manifests + `settings.json`.
2. **Pure leaves with Go unit tests**: gmail MIME, costs `rateKey`/`costOf`, gemini gauge,
   status flip, langfuse OTLP encoder + the three trace builders, ADF emitter (hand to
   slack-jira-people), Claude Platform cost math.
3. **Read-only routes with no shared state**: files (+ sweep hook), lan-https (both), costs (+
   `builtin:cost-scan`), mermaid (sidecar). Tests: `files`, `costs`, `mermaid`, lan-https part.
4. **Status + usage, together with their cron jobs** (`mcp-health`, `usage-refresh`) and the
   probe/gauge halves of langfuse, grafana, colab, gflow, claude-platform. Tests: insight
   status/usage, `status-check-cache`.
5. **Langfuse sender + hook command** — needed when agent-driver/pty move spawns to Go.
6. **Google OAuth + Gmail + Colab Connect** as one group (shared callback + nonces), plus
   `builtin:gmail-fetch`, Docs MCP auth, Drive helpers, email reply task, and the colab bridge
   subcommand. Tests: `gmail`, `colab`, `colab-bridge` (Go twin).
7. **Approval browser + Grafana Connect + Alerts** (+ `builtin:alerts-watch`). Test: `alerts`.
8. **Google AI Studio, Google Flow**. Tests: `google-ai-studio`, `google-flow`.
9. **Meet + Forced Break**, in the same release as (or after) agent-hooks' Stop/UserPromptSubmit
   handlers, the `meeting_copilot` flow action and `/api/v2/action-items`. Tests: `meet`,
   `forced-break`.
10. **Extension runtime** (registry + runner + the 19 routes), last: every other subsystem reads
    the registry, so it moves when cron, status, outbound, action items, presets and the PTY
    spawn path are Go. Test: `extensions` (SOLO) and `extension-manifests` (retarget).

Estimated Go for parity: **~13,500 lines** (excluding tests and the ~700-line embedded JS
runner): extensions ~2,000 + gmail/google ~1,550 + meet ~800 + alerts/grafana ~450 + browser
~450 + colab ~400 + AI Studio ~550 + gflow ~250 + costs ~800 + usage ~1,600 + status ~600 +
langfuse ~1,000 + files ~200 + ADF ~200 + mermaid ~150 + forced-break/lan ~280 + HTTP
handlers/wire structs ~1,800 + misc ~400.
