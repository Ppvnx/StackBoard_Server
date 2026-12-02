# Conformance baseline

The conformance suite is the TypeScript host's own `test/` tree (171 test files, scrubbed of company
and personal names). `helpers/host.mjs` boots the host under test: by default the Go binary built from
this repo, or the TypeScript host when `STACKBOARD_CONFORMANCE_TS=<checkout>` is set. This file records
where each target stood on **2026-12-01**. Cutover is the day the Go column matches the TypeScript one
with no upstream.

| | tests | pass | fail |
|---|---|---|---|
| TypeScript, `stackboard gate` (its own `test/`, on its gate mirror) | 2070 | 2068 | 2 |
| TypeScript, `run.sh` with `STACKBOARD_CONFORMANCE_TS` (this tree, on a mirror) | 2070 | 2061 | 9 |
| Go, `run.sh` (this repo at `main` c2073c1: `serve` answers only `/api/v2/healthz`) | 1192 | 37 | 1155 |

- **The TypeScript runs agree.** The scrubbed copy runs the same 2070 tests as the gate. Every
  TypeScript failure was SQLite `database is locked` under full-suite load, and the failing test moved
  between runs. The gate failed one test in `api-v2/priority.test.mjs` and one in
  `api-v2/retired-routes.test.mjs`. This run failed one in `cli-v2/cli.test.mjs` and eight in
  `api-v2/orchestrator.test.mjs`: a `before` hook hit the lock, so its eight tests were cancelled. Rerun
  on their own, with `api-v2/processes.test.mjs`, those four files pass 138 of 138.
- **The TypeScript source** was the checkout at `294ab55a` plus its uncommitted working tree, which is
  the tree the gate mirrors. That tree included uncommitted edits to `ask-user-unpark.test.mjs` and
  `build_dir.test.mjs`, and this copy carries them.
- **Fail counts include cancelled tests.** Node lists them separately, but a test cancelled by a failed
  hook is a test that did not pass.
- **The Go total is smaller than the TypeScript total.** A file that dies at load counts as one failure,
  however many tests it holds. The Go column is therefore a count of failing files as much as of tests.

## Wave 1 merged

`main` with contract, db, shell (paths, ledger, auth gate, supervisor), realtime, settings (+ presets,
columns), agents and this harness merged and wired into `stackboard serve` (2026-12-01). Run with
`STACKBOARD_BIN=<built binary> conformance/run.sh` and the tally reporter.

| | tests | pass | fail |
|---|---|---|---|
| TypeScript, `run.sh` with `STACKBOARD_CONFORMANCE_TS` (baseline above) | 2070 | 2061 | 9 |
| Go, `run.sh`, Wave 1 merged, no upstream | 1192 | 37 | 1155 |

- **Unchanged from `c2073c1`, and expected.** Readiness is `GET /api/v2/tasks` answering 200 (migrated,
  not just listening), and the task routes are not in Wave 1, so every host file still fails at boot.
  The 37 passes are the same vacuous ones listed below.
- **Diagnostic only (not the baseline):** with readiness pointed at `/api/v2/healthz` in a scratch copy
  of the harness, the Wave 1 files score `api-v2/launcher-roles` 7/7, `api-v2/processes` 7/9,
  `api-v2/auth` 6/9, `api-v2/config` 25/47, `events-v2` 0/7. Every failure there traced to a route or
  subcommand outside Wave 1 (`GET /api/v2/version`, `POST /api/v2/repos`, `/flows`, `/cron-jobs`,
  `/scheduled`, `/custom-tabs`, `/extras`, `/lan-https`, `/installed-tools`,
  `POST /api/v2/launchers/setup-token`, `stackboard pty-daemon`), plus one harness expectation: the
  TypeScript test host runs its dev supervisor, so `processes` expects `mode: "dev"`; the Go host
  reports `prod`.

## Wave 2 merged

`main` with core-rest (version, custom tabs, extras, toolbox + setup-token, the https proxy, the v2 query
primitives), tasks-core (tasks, folders, notes, insight), workspaces-git (git, repos, worktrees, PR
association, runs) and pty (the PTY daemon, the managed-run manager and message queue, the terminal
WebSocket, shells, chats, aux panes, background tasks, subagents, restore) merged and wired into
`stackboard serve` (2026-12-02). Standalone, no upstream: the Go host owns sessions, runs
`db.ColdStartSweep` once at boot and re-attaches the daemon's sessions. Run with a prebuilt binary,
default concurrency, the spec and tally reporters.

| | tests | pass | fail |
|---|---|---|---|
| TypeScript, `run.sh` with `STACKBOARD_CONFORMANCE_TS` (baseline above) | 2070 | 2061 | 9 |
| Go, `run.sh`, Wave 1 merged, no upstream | 1192 | 37 | 1155 |
| Go, `run.sh`, Wave 2 merged, no upstream | 1191 | 390 | 801 |

| kind | files | TypeScript pass / fail | Go Wave 2 pass / fail |
|---|---|---|---|
| host | 51 | 814 / 8 | 335 / 487 |
| host+src | 11 | 133 / 1 | 9 / 68 |
| white-box | 109 | 1114 / 0 | 46 / 246 |

- **The boot works now.** Readiness (`GET /api/v2/tasks`) answers, so every host file runs its tests
  instead of dying at boot. That moved the host column from 0 to 335 passing.
- **At TypeScript parity (every test passes):** `api-v2/auth`, `api-v2/launcher-roles`,
  `api-v2/notes`, `api-v2/processes`, `api-v2/repos`, `api-v2/version`, `agy-gemini-only`,
  `paste-wrap`, `pr-review-worktree`, `sessions-visibility`, `smoke` and the three `pty-daemon-*`
  files.
- **Almost every remaining host failure is a 404 on a route another subsystem owns.** The biggest
  single gap is `POST /api/agent-hooks/<event>` (agent-driver). It feeds `ws-terminal`,
  `background-tasks`, `subagents`, `task-documents`, `last-prompt`, `ask-user-unpark`,
  `stop-judge-off`, `stuck-bg-task-items`, `claude-idle-compact` and `pr-url-record`. After it come
  `/api/v2/priority`, `/action-items`, `/notifications` and the Manager pool (agent-driver),
  `/api/v2/projects` (orchestrator-flows, which `events-v2` and `fixtures` seed in their `before`
  hooks), `/extensions`, `/status`, `/gmail`, `/meet`, `/mermaid` (google-monitoring-extensions),
  `/slack`, `/people`, `/jira` (slack-jira-people) and `/tasks/{id}/ci`, the PR routes and the
  outbound queues (github-outbound).
- **White-box files** still fail at load, as designed: they import or read TypeScript sources. Where
  a port pinned a rule as a Go test instead, the note names it. The white-box passes rose from 37
  to 46: the `pty-daemon-*` files now drive `stackboard pty-daemon`.
- **Flakiness.** One run with four files in parallel scored `api-v2/tasks` 0 / 108 (a boot that did
  not come up in time); every rerun, alone or in parallel, scored 84 / 24.

### Per file, Wave 2

| file | kind | TypeScript pass / fail | Go Wave 1 | Go Wave 2 | still failing because |
|---|---|---|---|---|---|
| `action-items.test.mjs` | host | 28 / 0 | 0 / 28 | 0 / 28 | `/api/v2/action-items` (agent-driver) |
| `agent-runs-logged.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 |  |
| `agent-suffix.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 |  |
| `agent-teams-off.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `agy-backend.test.mjs` | white-box | 34 / 0 | 0 / 1 | 0 / 1 |  |
| `agy-gemini-only.test.mjs` | host | 1 / 0 | 0 / 1 | 1 / 0 |  |
| `agy-launch-argv.test.mjs` | white-box | 4 / 0 | 0 / 4 | 0 / 4 |  |
| `api-v2/alerts.test.mjs` | host | 9 / 0 | 0 / 10 | 1 / 8 | `/api/v2/alerts`, the grafana extension (google-monitoring-extensions) |
| `api-v2/auth.test.mjs` | host | 9 / 0 | 0 / 9 | 9 / 0 |  |
| `api-v2/colab.test.mjs` | host | 3 / 0 | 0 / 3 | 0 / 3 | the colab extension routes (google-monitoring-extensions) |
| `api-v2/completeness.test.mjs` | white-box | 14 / 0 | 4 / 3 | 4 / 3 | walks `app/api/**` (absent); Go twin in `internal/api/conventions_test.go` |
| `api-v2/config.test.mjs` | host | 47 / 0 | 0 / 47 | 32 / 15 | `/flows`, `/cron-jobs`, `/scheduled`, `/morning-warm`, `/lan-https` (orchestrator-flows, realtime-cli-packaging) |
| `api-v2/conventions.test.mjs` | white-box | 14 / 0 | 5 / 2 | 5 / 2 | walks `app/api/**` (absent); Go twin in `internal/api/conventions_test.go` |
| `api-v2/costs.test.mjs` | host | 1 / 0 | 0 / 1 | 0 / 1 | `/api/v2/costs` (google-monitoring-extensions) |
| `api-v2/extensions.test.mjs` | host | 35 / 0 | 0 / 35 | 0 / 35 | `/api/v2/extensions` (google-monitoring-extensions) |
| `api-v2/files.test.mjs` | host+src | 6 / 0 | 0 / 7 | 0 / 6 | `/api/v2/files` (google-monitoring-extensions); 1 test reads the MCP server source |
| `api-v2/forced-break.test.mjs` | host+src | 5 / 0 | 0 / 6 | 1 / 4 | the forced-break extension routes; reads its manifest |
| `api-v2/gmail.test.mjs` | host | 20 / 0 | 0 / 20 | 0 / 20 | `/api/v2/gmail/*` (google-monitoring-extensions) |
| `api-v2/google-ai-studio.test.mjs` | host | 5 / 0 | 0 / 5 | 1 / 4 | `/api/v2/google-ai-studio/*` |
| `api-v2/google-flow.test.mjs` | host | 4 / 0 | 0 / 4 | 0 / 4 | `/api/v2/google-flow/*` |
| `api-v2/insight.test.mjs` | host | 34 / 0 | 0 / 34 | 31 / 3 | `/api/v2/status`, `/status/usage` (google-monitoring-extensions) |
| `api-v2/integrations.test.mjs` | host | 37 / 0 | 0 / 37 | 1 / 36 | `/notifications/test`, Jira/Slack/GitHub integration routes (agent-driver, slack-jira-people, github-outbound) |
| `api-v2/launcher-roles.test.mjs` | host | 7 / 0 | 0 / 7 | 7 / 0 |  |
| `api-v2/meet.test.mjs` | host | 14 / 0 | 0 / 14 | 1 / 13 | `/api/v2/meet/*` (google-monitoring-extensions) |
| `api-v2/mermaid.test.mjs` | host | 13 / 0 | 0 / 13 | 2 / 11 | `/api/v2/mermaid` (google-monitoring-extensions) |
| `api-v2/notes.test.mjs` | host | 2 / 0 | 0 / 2 | 2 / 0 |  |
| `api-v2/orchestrator.test.mjs` | host | 13 / 8 | 0 / 21 | 0 / 21 | `/api/v2/projects` (orchestrator-flows) |
| `api-v2/page-orphan-routes.test.mjs` | host | 7 / 0 | 0 / 7 | 1 / 6 | `/github/viewer`, `/hooks`, `/slack/emoji`, `/ssh-hosts/{host}` (github-outbound, agent-driver, slack-jira-people) |
| `api-v2/people.test.mjs` | host | 10 / 0 | 0 / 10 | 0 / 10 | `/api/v2/people` (slack-jira-people) |
| `api-v2/priority.test.mjs` | host | 50 / 0 | 0 / 50 | 0 / 50 | `/api/v2/priority` (agent-driver) |
| `api-v2/processes.test.mjs` | host | 9 / 0 | 0 / 9 | 9 / 0 |  |
| `api-v2/repos.test.mjs` | host | 36 / 0 | 0 / 36 | 36 / 0 |  |
| `api-v2/retired-routes.test.mjs` | host+src | 34 / 0 | 0 / 1 | 0 / 1 | reads `docs/api_v2.md` (the route table) |
| `api-v2/runs.test.mjs` | host | 40 / 0 | 0 / 40 | 35 / 5 | `/api/v2/oneshot-runs` (4, agent-driver); one `/clear` respawn driven through `POST /api/agent-hooks/<event>` (agent-driver) |
| `api-v2/sessions.test.mjs` | host | 36 / 0 | 0 / 36 | 30 / 6 | the Manager pool, `/api/v2/manager*` (agent-driver) |
| `api-v2/slack.test.mjs` | host | 37 / 0 | 0 / 37 | 0 / 37 | `/api/v2/slack/*` (slack-jira-people) |
| `api-v2/tasks.test.mjs` | host | 108 / 0 | 0 / 108 | 84 / 24 | `/tasks/{id}/ci`, `GET /prs`, `pr-diff`, `review-suggestions` (github-outbound); the epic surfaces and Slack writes (slack-jira-people); one mid-turn flush waits on the Stop hook |
| `api-v2/tool-overrides-tools.test.mjs` | host | 8 / 0 | 0 / 8 | 0 / 8 | `/api/v2/extensions` |
| `api-v2/version.test.mjs` | host | 6 / 0 | 0 / 6 | 6 / 0 |  |
| `app-lifetime-check.test.mjs` | white-box | 6 / 0 | 0 / 6 | 0 / 6 |  |
| `ask-user-unpark.test.mjs` | host | 5 / 0 | 0 / 5 | 1 / 4 | `POST /api/agent-hooks/<event>` (agent-driver) |
| `background-tasks.test.mjs` | host+src | 18 / 0 | 0 / 18 | 2 / 16 | `POST /api/agent-hooks/<event>` (agent-driver); 1 test reads `lib/auto_compact.ts` |
| `blocked-lane.test.mjs` | host+src | 7 / 0 | 0 / 1 | 0 / 1 | imports `lib/blocked_comment.ts` (whole file) |
| `bounce-ledger.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `build_dir.test.mjs` | white-box | 13 / 0 | 0 / 1 | 0 / 1 |  |
| `chat-resume-argv.test.mjs` | white-box | 17 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/chat` |
| `chat-stop-escalation.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/chat` |
| `claude-idle-compact.test.mjs` | host | 4 / 0 | 0 / 4 | 2 / 2 | `POST /api/agent-hooks/<event>` (agent-driver) |
| `claude-nesting-env.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/platform` |
| `claude-platform-cost.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `claude-to-codex.test.mjs` | white-box | 12 / 0 | 0 / 1 | 0 / 1 |  |
| `cli-dev-commands.test.mjs` | white-box | 12 / 0 | 0 / 1 | 0 / 1 |  |
| `cli-install.test.mjs` | white-box | 16 / 0 | 0 / 12 | 0 / 12 |  |
| `cli-v2/cli.test.mjs` | host+src | 23 / 1 | 0 / 24 | 0 / 24 | `/notifications/test` in its seed (agent-driver); the CLI is not ported |
| `codeowners.test.mjs` | white-box | 23 / 0 | 0 / 1 | 0 / 1 |  |
| `codex-hook-trust.test.mjs` | white-box | 13 / 0 | 0 / 5 | 0 / 5 |  |
| `codex-launch-argv.test.mjs` | white-box | 5 / 0 | 0 / 5 | 0 / 5 |  |
| `codex-mcp.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 |  |
| `codex-usage.test.mjs` | white-box | 5 / 0 | 0 / 2 | 0 / 2 |  |
| `colab-bridge.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 |  |
| `confluence-url.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `cron-expr.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 |  |
| `dart-schema-drift.test.mjs` | white-box | 5 / 0 | 0 / 5 | 0 / 5 |  |
| `done-resolves-notifications.test.mjs` | host | 2 / 0 | 0 / 2 | 0 / 2 | `/api/v2/notifications` (agent-driver) |
| `email-html-check.test.mjs` | white-box | 5 / 0 | 0 / 5 | 0 / 5 |  |
| `events-v2.test.mjs` | host+src | 7 / 0 | 0 / 7 | 0 / 7 | its `before` seeds `POST /api/v2/projects` (orchestrator-flows) |
| `extension-manifests.test.mjs` | white-box | 14 / 0 | 0 / 1 | 0 / 1 |  |
| `fixtures.test.mjs` | host | 15 / 0 | 0 / 15 | 0 / 15 | `seedFullFixture` needs `POST /api/v2/projects` (orchestrator-flows) |
| `flow-match.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 |  |
| `flutter-pin.test.mjs` | white-box | 11 / 0 | 1 / 7 | 1 / 7 |  |
| `gemini-credits.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 |  |
| `ghost-suggestion.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 | imports TS; golden-tested in `internal/pty` (render) |
| `gmail-mime.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 |  |
| `gmail-replied-sweep.test.mjs` | white-box | 4 / 0 | 4 / 0 | 4 / 0 |  |
| `host-bundle.test.mjs` | white-box | 14 / 0 | 0 / 1 | 0 / 1 |  |
| `ios-push-entitlement.test.mjs` | white-box | 4 / 0 | 0 / 4 | 0 / 4 |  |
| `jira-adopt-absorb.test.mjs` | white-box | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `jira-session-env.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 |  |
| `jira-sync-candidates.test.mjs` | white-box | 8 / 0 | 8 / 0 | 8 / 0 |  |
| `jira-update-queue.test.mjs` | host | 22 / 0 | 0 / 22 | 1 / 21 | `/api/v2/jira/*`, `/jira-updates` (slack-jira-people) |
| `judge-reasoning-budget.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `langfuse-agy.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `langfuse-codex.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 |  |
| `langfuse-pi.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `last-prompt.test.mjs` | host+src | 14 / 0 | 0 / 12 | 6 / 6 | `POST /api/agent-hooks/<event>` (agent-driver) for the managed run; reads `lib/chat.ts` and the hooks settings |
| `launcher-auth.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 | reads TS sources (agent-driver owns spawn env) |
| `list-keepalive-check.test.mjs` | white-box | 3 / 0 | 0 / 3 | 0 / 3 |  |
| `mcp-chat-tools.test.mjs` | white-box | 2 / 0 | 0 / 1 | 0 / 1 |  |
| `mcp-server-loads.test.mjs` | white-box | 2 / 0 | 0 / 1 | 0 / 1 |  |
| `nav-placement.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 |  |
| `no-webview-check.test.mjs` | white-box | 10 / 0 | 0 / 10 | 0 / 10 |  |
| `notification-item.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `notify-once.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 |  |
| `one-terminal-check.test.mjs` | white-box | 7 / 0 | 0 / 7 | 0 / 7 |  |
| `oneshot-health.test.mjs` | host+src | 1 / 0 | 0 / 1 | 0 / 1 | imports `lib/oneshot_health.mjs` (whole file) |
| `orchestrator/feature-branch.test.mjs` | white-box | 9 / 0 | 0 / 1 | 0 / 1 |  |
| `orchestrator/keeper.test.mjs` | white-box | 11 / 0 | 0 / 1 | 0 / 1 |  |
| `orchestrator/parallel-phases.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 |  |
| `orchestrator/project-order.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 |  |
| `orchestrator/stall-after-restart.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `orchestrator/unpark-budget.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `outbound-status.test.mjs` | host | 18 / 0 | 0 / 18 | 0 / 18 | the four outbound buffers (github-outbound, slack-jira-people) |
| `package-macos.test.mjs` | white-box | 14 / 0 | 0 / 1 | 0 / 1 |  |
| `parity/evidence-m2.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 |  |
| `parity/evidence.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 |  |
| `paste-wrap.test.mjs` | host | 2 / 0 | 0 / 2 | 2 / 0 |  |
| `people-merge.test.mjs` | white-box | 11 / 0 | 0 / 1 | 0 / 1 |  |
| `people-summary.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 |  |
| `pi-backend.test.mjs` | white-box | 13 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/binaries.test.mjs` | white-box | 61 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/client_app.test.mjs` | white-box | 11 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/coverage.test.mjs` | white-box | 64 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/daemon_socket.test.mjs` | white-box | 12 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/hooks.test.mjs` | white-box | 67 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/memory_link.test.mjs` | white-box | 17 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/mkcert.test.mjs` | white-box | 12 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/restart.test.mjs` | white-box | 13 / 0 | 0 / 1 | 0 / 1 |  |
| `playwright-shared-login.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-actions.test.mjs` | white-box | 75 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-comment-queue.test.mjs` | host | 31 / 0 | 0 / 31 | 0 / 31 | the PR comment queue (github-outbound) |
| `pr-poll-fragment.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-prompt-migration.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-review-bot-allowlist.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-review-thread.test.mjs` | host | 1 / 0 | 0 / 1 | 0 / 1 | `/tasks/{id}/ci` (github-outbound) |
| `pr-review-triage.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-review-worktree.test.mjs` | host | 2 / 0 | 0 / 2 | 2 / 0 |  |
| `pr-search.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-url-record.test.mjs` | host | 3 / 0 | 0 / 3 | 0 / 3 | `POST /api/agent-hooks/<event>` (agent-driver) and `/tasks/{id}/ci` |
| `priority-notification-fold.test.mjs` | host | 2 / 0 | 0 / 2 | 0 / 2 | `/api/v2/priority` |
| `priority-recent.test.mjs` | host | 2 / 0 | 0 / 2 | 0 / 2 | `/api/v2/priority` |
| `process-activity.test.mjs` | white-box | 14 / 0 | 0 / 1 | 0 / 1 |  |
| `process-name.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/procname` |
| `pty-daemon-handoff.test.mjs` | white-box | 3 / 0 | 0 / 3 | 3 / 0 |  |
| `pty-daemon-ledger.test.mjs` | white-box | 3 / 0 | 0 / 1 | 3 / 0 |  |
| `pty-daemon-retire.test.mjs` | white-box | 3 / 0 | 0 / 3 | 3 / 0 |  |
| `push/delivery.test.mjs` | white-box | 17 / 0 | 0 / 1 | 0 / 1 |  |
| `queue-timeout.test.mjs` | host | 2 / 0 | 0 / 2 | 0 / 2 | `/api/v2/cron-jobs` (orchestrator-flows) |
| `retire-resume.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/pty` |
| `review-workflow.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 |  |
| `self-review-lgtm.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 |  |
| `session-handoff.test.mjs` | white-box | 28 / 0 | 0 / 1 | 0 / 1 |  |
| `sessions-visibility.test.mjs` | host | 1 / 0 | 0 / 1 | 1 / 0 |  |
| `shared-widgets-check.test.mjs` | white-box | 37 / 0 | 0 / 37 | 0 / 37 |  |
| `slack-emoji-drift.test.mjs` | white-box | 4 / 0 | 0 / 4 | 0 / 4 |  |
| `slack-emoji-reply.test.mjs` | white-box | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `slack-oauth-nonce.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 |  |
| `slack-rate.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 |  |
| `slack-reask.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 |  |
| `slack-repoll-order.test.mjs` | white-box | 4 / 0 | 4 / 0 | 4 / 0 |  |
| `smoke.test.mjs` | host | 4 / 0 | 0 / 4 | 4 / 0 |  |
| `spawn-settings.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 |  |
| `sso-browser.test.mjs` | white-box | 11 / 0 | 0 / 1 | 0 / 1 |  |
| `status-check-cache.test.mjs` | host | 2 / 0 | 0 / 2 | 0 / 2 | `/api/v2/status` |
| `status-flip.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 |  |
| `stop-hook-retry.test.mjs` | white-box | 2 / 0 | 0 / 1 | 0 / 1 |  |
| `stop-judge-off.test.mjs` | host | 3 / 0 | 0 / 3 | 0 / 3 | `POST /api/agent-hooks/<event>` (agent-driver) |
| `stuck-bg-task-items.test.mjs` | host | 6 / 0 | 0 / 6 | 0 / 6 | `POST /api/agent-hooks/<event>` (agent-driver) |
| `subagents.test.mjs` | host | 6 / 0 | 0 / 6 | 2 / 4 | `POST /api/agent-hooks/<event>` (agent-driver) |
| `task-documents.test.mjs` | host | 35 / 0 | 0 / 35 | 16 / 19 | `POST /api/agent-hooks/<event>` (agent-driver) (PostToolUse records the documents) |
| `test-host-isolation.test.mjs` | white-box | 5 / 0 | 4 / 1 | 4 / 1 |  |
| `todo-tools-env.test.mjs` | white-box | 2 / 0 | 0 / 1 | 0 / 1 |  |
| `url-scheme-check.test.mjs` | white-box | 17 / 0 | 0 / 17 | 0 / 17 |  |
| `usage-rate-limit.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `v2/client.test.mjs` | host+src | 8 / 0 | 0 / 1 | 0 / 1 | imports the TS client `lib/v2/*.mjs` (whole file) |
| `v2/hub.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 |  |
| `waterfall-launcher.test.mjs` | host+src | 10 / 0 | 0 / 1 | 0 / 1 | reads `lib/settings.ts`, `lib/launcher_swap.ts`, a v2 route |
| `windows-deps-check.test.mjs` | white-box | 15 / 0 | 0 / 15 | 0 / 15 |  |
| `windows-msi.test.mjs` | white-box | 14 / 0 | 0 / 9 | 0 / 9 |  |
| `worktree-branch-in-root.test.mjs` | white-box | 5 / 0 | 3 / 2 | 3 / 2 | 2 read TS sources; Go twins in `internal/worktrees` |
| `worktrees-root.test.mjs` | white-box | 3 / 0 | 0 / 3 | 0 / 3 | greps TS sources; Go twin `TestWorktreesRootHasOneComputationSite` |
| `ws-terminal.test.mjs` | host | 17 / 0 | 0 / 17 | 15 / 2 | `POST /api/agent-hooks/<event>` (agent-driver) (the input fence, the rerender nudge) |
| **total** | | **2061 / 9** | **37 / 1155** | **390 / 801** | |

## Wave 3 merged

`main` with the seven Wave 3 ports merged and wired into `stackboard serve` (2026-12-02): flows (the
notification hub, nag, cron, scheduled messages, the flow engine, action items, priority, Morning Warm,
the boot registry), hooks (the agent-hooks sink, the generated `--settings` files, `stackboard hook`,
spawn settings, auto-compact), mcp-oneshot (one-shot calls, the judge's transcript reader,
`stackboard mcp agent-state`, `/api/mcp/pastebin`), github (the PR door, the poller, the review
buffers, outbound status, CI), manager (the Manager pool, Auto Start, the Manager context), harnesses
(codex, agy and pi launches, the cross-harness handoff, the ssh runtime and `/api/v2/ssh-hosts`) and
orchestrator (projects, the stage tools, dispatch). Standalone, no upstream, a prebuilt binary, default
concurrency, the spec and tally reporters. The numbers are the second of two full runs; the first scored
679 / 512 (see flakiness below).

| | tests | pass | fail |
|---|---|---|---|
| TypeScript, `run.sh` with `STACKBOARD_CONFORMANCE_TS` (baseline above) | 2070 | 2061 | 9 |
| Go, `run.sh`, Wave 1 merged, no upstream | 1192 | 37 | 1155 |
| Go, `run.sh`, Wave 2 merged, no upstream | 1191 | 390 | 801 |
| Go, `run.sh`, Wave 3 merged, no upstream | 1192 | 682 | 510 |

| kind | files | TypeScript pass / fail | Go Wave 2 pass / fail | Go Wave 3 pass / fail |
|---|---|---|---|---|
| host | 51 | 814 / 8 | 335 / 487 | 599 / 224 |
| host+src | 11 | 133 / 1 | 9 / 68 | 37 / 40 |
| white-box | 109 | 1114 / 0 | 46 / 246 | 46 / 246 |

- **New at TypeScript parity (every test passes):** `api-v2/orchestrator`, `api-v2/priority`,
  `api-v2/runs`, `api-v2/sessions`, `ask-user-unpark`, `claude-idle-compact`,
  `done-resolves-notifications`, `outbound-status`, `pr-url-record`, `priority-notification-fold`,
  `priority-recent`, `stop-judge-off`, `stuck-bg-task-items`, `subagents`, `task-documents` and
  `ws-terminal`, on top of the Wave 2 list.
- **Every remaining host and host+src failure is a route or source outside Wave 3:**
  - google-monitoring-extensions (123): `/extensions`, `/gmail`, `/meet`, `/mermaid`, `/files`,
    `/alerts`, `/status`, `/costs`, the colab, forced-break, Google Flow and AI Studio routes.
  - slack-jira-people (105): `/slack`, `/people`, `/jira`, `/jira-updates`; the Slack writes on
    `/tasks/{id}` (`slack-threads`, `jira-comments`); Slack reply sessions in `action-items`;
    `seedFullFixture`'s Slack reply in `fixtures`; the Slack and Jira queue sweeps in `queue-timeout`;
    Slack's `prReviewThread` in `pr-review-thread`. `POST /api/v2/tasks/{id}/review-request` and its
    `cc` (lib/review_request.ts, review_cc.ts) post to Slack and have no port owner yet.
  - realtime-cli-packaging (23): the CLI (`cli-v2`) and `/lan-https`.
  - TypeScript sources read by a host file (13): `retired-routes` (docs/api_v2.md), one test each in
    `background-tasks`, `events-v2`, `last-prompt`, five in `pr-comment-queue`, and the whole of
    `blocked-lane`, `oneshot-health`, `v2/client` and `waterfall-launcher`. Each rule they pin is a Go
    test now (the note column names the package).
- **White-box files are unchanged at 46 / 246**, as designed. The Wave 3 ports pinned their rules as Go
  tests, most of them golden-tested against the TypeScript modules run read-only; the note column names
  where.
- **Flakiness: every file shares ONE host per run.** In the first run `done-resolves-notifications`
  (a neighbour file's `read_all` read its row), `api-v2/config` (a neighbour patched the agents while it
  checked the override set), `events-v2` and `api-v2/costs` each lost a test that passes alone and in
  the second run. The Wave 2 note about `seedRepo` racing on `idx_repo_host_path` when files seed the
  same repo at once still holds.
- **One owner per concern.** Merging removed the copies the ports carried of each other: the judge reads
  codex, agy and pi transcripts through the harness packages; the nine orchestrator `/api/mcp/*` stage
  routes are `internal/orchestrator`'s; the oneshot-failure notification is `internal/notify`'s;
  templates render through `autostart.RenderTemplate` and `orchestrator.RenderKickoff`; the epic branch
  is the orchestrator's; one-shot calls take the reset env from `hooks.BuildResetEnv`.
- **With an upstream** (the strangler), the boot subscribers do not run, the agent-hooks sink is
  upstream-owned and the Manager pool and orchestrator routes are left to the TypeScript host, which
  owns sessions, schedules and dispatch.

### Per file, Wave 3

| file | kind | TypeScript pass / fail | Go Wave 2 | Go Wave 3 | still failing because |
|---|---|---|---|---|---|
| `action-items.test.mjs` | host | 28 / 0 | 0 / 28 | 24 / 4 | Slack reply sessions, `PATCH /api/v2/slack/conversations/{id}` (slack-jira-people) |
| `agent-runs-logged.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/oneshot` |
| `agent-suffix.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/suffix` |
| `agent-teams-off.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/hooks`, `internal/oneshot` |
| `agy-backend.test.mjs` | white-box | 34 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/harness/agy` |
| `agy-gemini-only.test.mjs` | host | 1 / 0 | 1 / 0 | 1 / 0 |  |
| `agy-launch-argv.test.mjs` | white-box | 4 / 0 | 0 / 4 | 0 / 4 | pinned in `internal/harness`, `internal/manager` |
| `api-v2/alerts.test.mjs` | host | 9 / 0 | 1 / 8 | 1 / 8 | `/api/v2/alerts`, the grafana extension (google-monitoring-extensions) |
| `api-v2/auth.test.mjs` | host | 9 / 0 | 9 / 0 | 9 / 0 |  |
| `api-v2/colab.test.mjs` | host | 3 / 0 | 0 / 3 | 0 / 3 | the colab extension routes (google-monitoring-extensions) |
| `api-v2/completeness.test.mjs` | white-box | 14 / 0 | 4 / 3 | 4 / 3 | walks `app/api/**` (absent); Go twin in `internal/api/conventions_test.go` |
| `api-v2/config.test.mjs` | host | 47 / 0 | 32 / 15 | 46 / 1 | `/lan-https` (realtime-cli-packaging) |
| `api-v2/conventions.test.mjs` | white-box | 14 / 0 | 5 / 2 | 5 / 2 | walks `app/api/**` (absent); Go twin in `internal/api/conventions_test.go` |
| `api-v2/costs.test.mjs` | host | 1 / 0 | 0 / 1 | 0 / 2 | `/api/v2/costs` (google-monitoring-extensions) |
| `api-v2/extensions.test.mjs` | host | 35 / 0 | 0 / 35 | 0 / 35 | `/api/v2/extensions` (google-monitoring-extensions) |
| `api-v2/files.test.mjs` | host+src | 6 / 0 | 0 / 6 | 0 / 6 | `/api/v2/files` (google-monitoring-extensions); 1 test reads the MCP server source |
| `api-v2/forced-break.test.mjs` | host+src | 5 / 0 | 1 / 4 | 1 / 4 | the forced-break extension routes; reads its manifest |
| `api-v2/gmail.test.mjs` | host | 20 / 0 | 0 / 20 | 0 / 20 | `/api/v2/gmail/*` (google-monitoring-extensions) |
| `api-v2/google-ai-studio.test.mjs` | host | 5 / 0 | 1 / 4 | 1 / 4 | `/api/v2/google-ai-studio/*` |
| `api-v2/google-flow.test.mjs` | host | 4 / 0 | 0 / 4 | 0 / 4 | `/api/v2/google-flow/*` |
| `api-v2/insight.test.mjs` | host | 34 / 0 | 31 / 3 | 31 / 3 | `/api/v2/status`, `/status/usage` (google-monitoring-extensions) |
| `api-v2/integrations.test.mjs` | host | 37 / 0 | 1 / 36 | 29 / 8 | `/api/v2/jira/*` (slack-jira-people) |
| `api-v2/launcher-roles.test.mjs` | host | 7 / 0 | 7 / 0 | 7 / 0 |  |
| `api-v2/meet.test.mjs` | host | 14 / 0 | 1 / 13 | 1 / 13 | `/api/v2/meet/*` (google-monitoring-extensions) |
| `api-v2/mermaid.test.mjs` | host | 13 / 0 | 2 / 11 | 2 / 11 | `/api/v2/mermaid` (google-monitoring-extensions) |
| `api-v2/notes.test.mjs` | host | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `api-v2/orchestrator.test.mjs` | host | 13 / 8 | 0 / 21 | 21 / 0 |  |
| `api-v2/page-orphan-routes.test.mjs` | host | 7 / 0 | 1 / 6 | 6 / 1 | `/slack/emoji` (slack-jira-people) |
| `api-v2/people.test.mjs` | host | 10 / 0 | 0 / 10 | 0 / 10 | `/api/v2/people` (slack-jira-people) |
| `api-v2/priority.test.mjs` | host | 50 / 0 | 0 / 50 | 50 / 0 |  |
| `api-v2/processes.test.mjs` | host | 9 / 0 | 9 / 0 | 9 / 0 |  |
| `api-v2/repos.test.mjs` | host | 36 / 0 | 36 / 0 | 36 / 0 |  |
| `api-v2/retired-routes.test.mjs` | host+src | 34 / 0 | 0 / 1 | 0 / 1 | reads `docs/api_v2.md` (the route table); its `{agent,aux,manager}-hooks` and `/api/mcp/*` 405 cases are Go tests |
| `api-v2/runs.test.mjs` | host | 40 / 0 | 35 / 5 | 40 / 0 |  |
| `api-v2/sessions.test.mjs` | host | 36 / 0 | 30 / 6 | 36 / 0 |  |
| `api-v2/slack.test.mjs` | host | 37 / 0 | 0 / 37 | 0 / 37 | `/api/v2/slack/*` (slack-jira-people) |
| `api-v2/tasks.test.mjs` | host | 108 / 0 | 84 / 24 | 101 / 7 | `jira-comments`, `slack-threads` (slack-jira-people); `review-request` and its `cc` (lib/review_request.ts, review_cc.ts: Slack posts, not yet owned) |
| `api-v2/tool-overrides-tools.test.mjs` | host | 8 / 0 | 0 / 8 | 0 / 8 | `/api/v2/extensions` |
| `api-v2/version.test.mjs` | host | 6 / 0 | 6 / 0 | 6 / 0 |  |
| `app-lifetime-check.test.mjs` | white-box | 6 / 0 | 0 / 6 | 0 / 6 |  |
| `ask-user-unpark.test.mjs` | host | 5 / 0 | 1 / 4 | 5 / 0 |  |
| `background-tasks.test.mjs` | host+src | 18 / 0 | 2 / 16 | 17 / 1 | 1 test reads `lib/auto_compact.ts` |
| `blocked-lane.test.mjs` | host+src | 7 / 0 | 0 / 1 | 0 / 1 | imports `lib/blocked_comment.ts` (whole file) |
| `bounce-ledger.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `build_dir.test.mjs` | white-box | 13 / 0 | 0 / 1 | 0 / 1 |  |
| `chat-resume-argv.test.mjs` | white-box | 17 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/chat` |
| `chat-stop-escalation.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/chat` |
| `claude-idle-compact.test.mjs` | host | 4 / 0 | 2 / 2 | 4 / 0 |  |
| `claude-nesting-env.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/platform` |
| `claude-platform-cost.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `claude-to-codex.test.mjs` | white-box | 12 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/handoff` |
| `cli-dev-commands.test.mjs` | white-box | 12 / 0 | 0 / 1 | 0 / 1 |  |
| `cli-install.test.mjs` | white-box | 16 / 0 | 0 / 12 | 0 / 12 |  |
| `cli-v2/cli.test.mjs` | host+src | 23 / 1 | 0 / 24 | 2 / 22 | the CLI is not ported (realtime-cli-packaging) |
| `codeowners.test.mjs` | white-box | 23 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/pract` |
| `codex-hook-trust.test.mjs` | white-box | 13 / 0 | 0 / 5 | 0 / 5 | golden-tested in `internal/harness/codex` |
| `codex-launch-argv.test.mjs` | white-box | 5 / 0 | 0 / 5 | 0 / 5 | pinned in `internal/harness/codex`, `internal/manager` |
| `codex-mcp.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/harness/codex` |
| `codex-usage.test.mjs` | white-box | 5 / 0 | 0 / 2 | 0 / 2 |  |
| `colab-bridge.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 |  |
| `confluence-url.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `cron-expr.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/cron` |
| `dart-schema-drift.test.mjs` | white-box | 5 / 0 | 0 / 5 | 0 / 5 |  |
| `done-resolves-notifications.test.mjs` | host | 2 / 0 | 0 / 2 | 2 / 0 |  |
| `email-html-check.test.mjs` | white-box | 5 / 0 | 0 / 5 | 0 / 5 |  |
| `events-v2.test.mjs` | host+src | 7 / 0 | 0 / 7 | 6 / 1 | 1 test reads `lib/api_v2/schemas/events.ts` |
| `extension-manifests.test.mjs` | white-box | 14 / 0 | 0 / 1 | 0 / 1 |  |
| `fixtures.test.mjs` | host | 15 / 0 | 0 / 15 | 0 / 15 | `seedFullFixture` posts `/api/v2/slack/conversations/{id}/replies` (slack-jira-people) |
| `flow-match.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/flows` |
| `flutter-pin.test.mjs` | white-box | 11 / 0 | 1 / 7 | 1 / 7 |  |
| `gemini-credits.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 |  |
| `ghost-suggestion.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 | imports TS; golden-tested in `internal/pty` (render) |
| `gmail-mime.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 |  |
| `gmail-replied-sweep.test.mjs` | white-box | 4 / 0 | 4 / 0 | 4 / 0 |  |
| `host-bundle.test.mjs` | white-box | 14 / 0 | 0 / 1 | 0 / 1 |  |
| `ios-push-entitlement.test.mjs` | white-box | 4 / 0 | 0 / 4 | 0 / 4 |  |
| `jira-adopt-absorb.test.mjs` | white-box | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `jira-session-env.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 |  |
| `jira-sync-candidates.test.mjs` | white-box | 8 / 0 | 8 / 0 | 8 / 0 |  |
| `jira-update-queue.test.mjs` | host | 22 / 0 | 1 / 21 | 1 / 21 | `/api/v2/jira/*`, `/jira-updates` (slack-jira-people) |
| `judge-reasoning-budget.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/oneshot` |
| `langfuse-agy.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `langfuse-codex.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 |  |
| `langfuse-pi.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `last-prompt.test.mjs` | host+src | 14 / 0 | 6 / 6 | 11 / 1 | the chat-pane `/clear` seam reads `hooks/chat-settings.json` (pinned in `internal/hooks`) |
| `launcher-auth.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 | reads TS sources (agent-driver owns spawn env) |
| `list-keepalive-check.test.mjs` | white-box | 3 / 0 | 0 / 3 | 0 / 3 |  |
| `mcp-chat-tools.test.mjs` | white-box | 2 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/mcp` |
| `mcp-server-loads.test.mjs` | white-box | 2 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/mcp` |
| `nav-placement.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 |  |
| `no-webview-check.test.mjs` | white-box | 10 / 0 | 0 / 10 | 0 / 10 |  |
| `notification-item.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/notify` |
| `notify-once.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/notify` |
| `one-terminal-check.test.mjs` | white-box | 7 / 0 | 0 / 7 | 0 / 7 |  |
| `oneshot-health.test.mjs` | host+src | 1 / 0 | 0 / 1 | 0 / 1 | imports `lib/oneshot_health.mjs` (whole file); pinned in `internal/oneshot`, `internal/notify` |
| `orchestrator/feature-branch.test.mjs` | white-box | 9 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/orchestrator` |
| `orchestrator/keeper.test.mjs` | white-box | 11 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/orchestrator` |
| `orchestrator/parallel-phases.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/orchestrator` |
| `orchestrator/project-order.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/orchestrator` |
| `orchestrator/stall-after-restart.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/orchestrator` |
| `orchestrator/unpark-budget.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/orchestrator` |
| `outbound-status.test.mjs` | host | 18 / 0 | 0 / 18 | 18 / 0 |  |
| `package-macos.test.mjs` | white-box | 14 / 0 | 0 / 1 | 0 / 1 |  |
| `parity/evidence-m2.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 |  |
| `parity/evidence.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 |  |
| `paste-wrap.test.mjs` | host | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `people-merge.test.mjs` | white-box | 11 / 0 | 0 / 1 | 0 / 1 |  |
| `people-summary.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 |  |
| `pi-backend.test.mjs` | white-box | 13 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/harness/pi` |
| `platform/binaries.test.mjs` | white-box | 61 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/client_app.test.mjs` | white-box | 11 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/coverage.test.mjs` | white-box | 64 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/daemon_socket.test.mjs` | white-box | 12 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/hooks.test.mjs` | white-box | 67 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/hooks` |
| `platform/memory_link.test.mjs` | white-box | 17 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/mkcert.test.mjs` | white-box | 12 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/restart.test.mjs` | white-box | 13 / 0 | 0 / 1 | 0 / 1 |  |
| `playwright-shared-login.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-actions.test.mjs` | white-box | 75 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/outbound` (over `internal/prclassify`) |
| `pr-comment-queue.test.mjs` | host | 31 / 0 | 0 / 31 | 26 / 5 | 5 tests read TS sources; pinned in `internal/prattach`, `internal/prcomments`, `internal/github` |
| `pr-poll-fragment.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-prompt-migration.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-review-bot-allowlist.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-review-thread.test.mjs` | host | 1 / 0 | 0 / 1 | 0 / 1 | Slack `prReviewThread` behind `github.CI.ReviewThread` (slack-jira-people) |
| `pr-review-triage.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-review-worktree.test.mjs` | host | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `pr-search.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/github` |
| `pr-url-record.test.mjs` | host | 3 / 0 | 0 / 3 | 3 / 0 |  |
| `priority-notification-fold.test.mjs` | host | 2 / 0 | 0 / 2 | 2 / 0 |  |
| `priority-recent.test.mjs` | host | 2 / 0 | 0 / 2 | 2 / 0 |  |
| `process-activity.test.mjs` | white-box | 14 / 0 | 0 / 1 | 0 / 1 |  |
| `process-name.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/procname` |
| `pty-daemon-handoff.test.mjs` | white-box | 3 / 0 | 3 / 0 | 3 / 0 |  |
| `pty-daemon-ledger.test.mjs` | white-box | 3 / 0 | 3 / 0 | 3 / 0 |  |
| `pty-daemon-retire.test.mjs` | white-box | 3 / 0 | 3 / 0 | 3 / 0 |  |
| `push/delivery.test.mjs` | white-box | 17 / 0 | 0 / 1 | 0 / 1 |  |
| `queue-timeout.test.mjs` | host | 2 / 0 | 0 / 2 | 1 / 1 | the Slack and Jira queue sweeps (slack-jira-people) |
| `retire-resume.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/pty` |
| `review-workflow.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 |  |
| `self-review-lgtm.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/github` |
| `session-handoff.test.mjs` | white-box | 28 / 0 | 0 / 1 | 0 / 1 | ported whole to `internal/handoff` |
| `sessions-visibility.test.mjs` | host | 1 / 0 | 1 / 0 | 1 / 0 |  |
| `shared-widgets-check.test.mjs` | white-box | 37 / 0 | 0 / 37 | 0 / 37 |  |
| `slack-emoji-drift.test.mjs` | white-box | 4 / 0 | 0 / 4 | 0 / 4 |  |
| `slack-emoji-reply.test.mjs` | white-box | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `slack-oauth-nonce.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 |  |
| `slack-rate.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 |  |
| `slack-reask.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 |  |
| `slack-repoll-order.test.mjs` | white-box | 4 / 0 | 4 / 0 | 4 / 0 |  |
| `smoke.test.mjs` | host | 4 / 0 | 4 / 0 | 4 / 0 |  |
| `spawn-settings.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 | ported to `internal/spawn` |
| `sso-browser.test.mjs` | white-box | 11 / 0 | 0 / 1 | 0 / 1 |  |
| `status-check-cache.test.mjs` | host | 2 / 0 | 0 / 2 | 0 / 2 | `/api/v2/status` (google-monitoring-extensions) |
| `status-flip.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 |  |
| `stop-hook-retry.test.mjs` | white-box | 2 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/hooks` |
| `stop-judge-off.test.mjs` | host | 3 / 0 | 0 / 3 | 3 / 0 |  |
| `stuck-bg-task-items.test.mjs` | host | 6 / 0 | 0 / 6 | 6 / 0 |  |
| `subagents.test.mjs` | host | 6 / 0 | 2 / 4 | 6 / 0 |  |
| `task-documents.test.mjs` | host | 35 / 0 | 16 / 19 | 35 / 0 |  |
| `test-host-isolation.test.mjs` | white-box | 5 / 0 | 4 / 1 | 4 / 1 |  |
| `todo-tools-env.test.mjs` | white-box | 2 / 0 | 0 / 1 | 0 / 1 |  |
| `url-scheme-check.test.mjs` | white-box | 17 / 0 | 0 / 17 | 0 / 17 |  |
| `usage-rate-limit.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `v2/client.test.mjs` | host+src | 8 / 0 | 0 / 1 | 0 / 1 | imports the TS client `lib/v2/*.mjs` (whole file) |
| `v2/hub.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 |  |
| `waterfall-launcher.test.mjs` | host+src | 10 / 0 | 0 / 1 | 0 / 1 | reads `lib/settings.ts`, `lib/launcher_swap.ts`, a v2 route; pinned in `internal/spawn` |
| `windows-deps-check.test.mjs` | white-box | 15 / 0 | 0 / 15 | 0 / 15 |  |
| `windows-msi.test.mjs` | white-box | 14 / 0 | 0 / 9 | 0 / 9 |  |
| `worktree-branch-in-root.test.mjs` | white-box | 5 / 0 | 3 / 2 | 3 / 2 | 2 read TS sources; Go twins in `internal/worktrees` |
| `worktrees-root.test.mjs` | white-box | 3 / 0 | 0 / 3 | 0 / 3 | greps TS sources; Go twin `TestWorktreesRootHasOneComputationSite` |
| `ws-terminal.test.mjs` | host | 17 / 0 | 15 / 2 | 17 / 0 |  |
| **total** | | **2061 / 9** | **390 / 801** | **682 / 510** | |

## Wave 4 merged

`main` with the seven Wave 4 ports merged and wired into `stackboard serve` (2026-12-02): extensions
(the registry, its gates and the out-of-process runner), slack (the paced client, the feed, the send
queue, Connect Slack, review requests), jira-people (the Jira mirror and its sync, the update queue,
People), google (Gmail, Colab, AI Studio, Google Flow, the Meet copilot, the sign-in browser),
monitoring (alerts and Grafana, costs, status, usage, review files, Mermaid, LAN HTTPS, Forced Break,
Langfuse), cli (the `stackboard` CLI in Go) and cutover-prep (the runtime assets, the remote runtime,
`stackboard bundle`/`version`, the built-in `pr.merged` transition). Standalone, no upstream, a
prebuilt binary, default concurrency, the spec and tally reporters.

The run's environment kept the host off the developer's own accounts: `PATH` was a directory holding
only `node`, `npm`, `npx` and `gh`, then `/usr/bin:/bin:/usr/sbin:/sbin`; `USER=sb-conformance` (the
keychain read finds no Claude login) and `CODEX_HOME=<empty temp dir>`, so the usage snapshot reads no
seat and runs no vendor CLI. `api-v2/colab.test.mjs` ran on its own after the rest: in a shared run the
gmail file PATCHes a Google OAuth client and leaves it, and a concurrent Colab Connect then opens a
real browser on Google's consent page (the TypeScript host races the same way).

| | tests | pass | fail |
|---|---|---|---|
| TypeScript, `run.sh` with `STACKBOARD_CONFORMANCE_TS` (baseline above) | 2070 | 2061 | 9 |
| Go, `run.sh`, Wave 3 merged, no upstream | 1192 | 682 | 510 |
| Go, `run.sh`, Wave 4 merged, no upstream | 1191 | 927 | 264 |

| kind | files | TypeScript pass / fail | Go Wave 3 pass / fail | Go Wave 4 pass / fail |
|---|---|---|---|---|
| host | 51 | 814 / 8 | 599 / 224 | 814 / 8 |
| host+src | 11 | 133 / 1 | 37 / 40 | 67 / 10 |
| white-box | 109 | 1114 / 0 | 46 / 246 | 46 / 246 |

- **The host files match TypeScript's count: 814 / 8.** New at parity: `action-items`,
  `api-v2/alerts`, `api-v2/colab`, `api-v2/config`, `api-v2/costs`, `api-v2/extensions`,
  `api-v2/forced-break`, `api-v2/gmail`, `api-v2/google-ai-studio`, `api-v2/google-flow`,
  `api-v2/insight`, `api-v2/integrations`, `api-v2/mermaid`, `api-v2/page-orphan-routes`,
  `api-v2/people`, `api-v2/slack`, `api-v2/tasks`, `api-v2/tool-overrides-tools`, `fixtures`,
  `jira-update-queue`, `pr-review-thread`, `queue-timeout` and `status-check-cache`.
- **Every remaining failure, by cause:**
  - **Host behaviour (2), a timing artifact:** `stuck-bg-task-items`. Run alone, the Go host answers
    the whole file inside one second, so the wait the test restarts after a user reply starts in the
    same second as the first one, its backdated ref (`<task>:bg:<since>`) is the dismissed row's, and
    a dismissed wait is never raised again (the rule the next test pins). The second failure follows
    from the first. It passed in the Wave 3 full run and fails alone on that binary too; the
    TypeScript host is slow enough to cross a second.
  - **A host file that reads a TypeScript source (16 tests in 12 files):** `api-v2/files` (the remote
    MCP twin), `api-v2/meet` (`public/meet-content.js`), `cli-v2/cli` (`cli/stackboard.mjs`),
    `api-v2/retired-routes`, `background-tasks`, `blocked-lane`, `events-v2`, `last-prompt`,
    `oneshot-health`, `pr-comment-queue` (5), `v2/client` and `waterfall-launcher`. Each rule is a Go
    test; the note column names where.
  - **White-box, by design (246):** unchanged. The Wave 4 ports pinned their rules as Go tests, most
    golden-tested against the TypeScript modules run read-only (`internal/{adf,blocked,bundle,cli,
    claudeplatform,colab,connectslack,ext,gmail,langfuse,people,reviewrequest,slack,ssobrowser,status,
    usage}`). The Flutter checks (`shared-widgets-check`, `url-scheme-check`, `no-webview-check`, …)
    and the packaging files (`package-macos`, `windows-msi`, the launcher half of `cli-install`) belong
    to the client repo.
- **No regressions** against the Wave 3 full run but `stuck-bg-task-items` (above). The flakes noted
  at Wave 3 did not recur.
- **One owner per concern.** Merging removed the copies the ports carried of each other:
  `markdownToAdf` lives in `internal/adf` alone (monitoring's `internal/markdown` dropped); the
  Langfuse hook script is one of the runtime assets `internal/assets` materialises at boot (its own
  writer dropped); the status probes ask `ext.OwnedEnabled` instead of a copied ownership table; one
  `version` verb (`internal/bundle`) serves the CLI and the bundle gate.
- **Wiring.** A switched-off extension's `owns.api` routes 404 in the contract wrapper, before body
  validation, as TS's `route()` does (raw routes are untouched). Every board move reaches Jira through
  `jira.OnColumnChange`: the task routes, the hooks sink (transitions, `SurfaceStop`, the PTY's
  stuck-park), a session start's move and `resolve_lane`. `serve` exports `PORT` when unset (the Gmail
  redirect URI and the Meet script's origin read it).
- **With an upstream** (the strangler), the routes whose state lives in one process with its crons
  (status, usage, costs, alerts, Forced Break, review-file writes), the Connect Slack trio, the People
  and Jira-sync passes and the two `settings.extensions` writes are left to the TypeScript host.

### Per file, Wave 4

| file | kind | TypeScript pass / fail | Go Wave 3 | Go Wave 4 | still failing because |
|---|---|---|---|---|---|
| `action-items.test.mjs` | host | 28 / 0 | 24 / 4 | 28 / 0 |  |
| `agent-runs-logged.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/oneshot` |
| `agent-suffix.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/suffix` |
| `agent-teams-off.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/hooks`, `internal/oneshot` |
| `agy-backend.test.mjs` | white-box | 34 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/harness/agy` |
| `agy-gemini-only.test.mjs` | host | 1 / 0 | 1 / 0 | 1 / 0 |  |
| `agy-launch-argv.test.mjs` | white-box | 4 / 0 | 0 / 4 | 0 / 4 | pinned in `internal/harness`, `internal/manager` |
| `api-v2/alerts.test.mjs` | host | 9 / 0 | 1 / 8 | 9 / 0 |  |
| `api-v2/auth.test.mjs` | host | 9 / 0 | 9 / 0 | 9 / 0 |  |
| `api-v2/colab.test.mjs` | host | 3 / 0 | 0 / 3 | 3 / 0 |  |
| `api-v2/completeness.test.mjs` | white-box | 14 / 0 | 4 / 3 | 4 / 3 | walks `app/api/**` (absent); Go twin in `internal/api/conventions_test.go` |
| `api-v2/config.test.mjs` | host | 47 / 0 | 46 / 1 | 47 / 0 |  |
| `api-v2/conventions.test.mjs` | white-box | 14 / 0 | 5 / 2 | 5 / 2 | walks `app/api/**` (absent); Go twin in `internal/api/conventions_test.go` |
| `api-v2/costs.test.mjs` | host | 1 / 0 | 0 / 2 | 1 / 0 |  |
| `api-v2/extensions.test.mjs` | host | 35 / 0 | 0 / 35 | 35 / 0 |  |
| `api-v2/files.test.mjs` | host+src | 6 / 0 | 0 / 6 | 5 / 1 | 1 test reads the TS remote MCP twin `mcp-servers/agent-state/server.standalone.mjs` (here under `assets/`) |
| `api-v2/forced-break.test.mjs` | host+src | 5 / 0 | 1 / 4 | 5 / 0 |  |
| `api-v2/gmail.test.mjs` | host | 20 / 0 | 0 / 20 | 20 / 0 |  |
| `api-v2/google-ai-studio.test.mjs` | host | 5 / 0 | 1 / 4 | 5 / 0 |  |
| `api-v2/google-flow.test.mjs` | host | 4 / 0 | 0 / 4 | 4 / 0 |  |
| `api-v2/insight.test.mjs` | host | 34 / 0 | 31 / 3 | 34 / 0 |  |
| `api-v2/integrations.test.mjs` | host | 37 / 0 | 29 / 8 | 37 / 0 |  |
| `api-v2/launcher-roles.test.mjs` | host | 7 / 0 | 7 / 0 | 7 / 0 |  |
| `api-v2/meet.test.mjs` | host | 14 / 0 | 1 / 13 | 13 / 1 | 1 test reads `public/meet-content.js`; the served bytes are `assets/meet/meet-content.js`, pinned by `TestOneScript` |
| `api-v2/mermaid.test.mjs` | host | 13 / 0 | 2 / 11 | 13 / 0 |  |
| `api-v2/notes.test.mjs` | host | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `api-v2/orchestrator.test.mjs` | host | 13 / 8 | 21 / 0 | 21 / 0 |  |
| `api-v2/page-orphan-routes.test.mjs` | host | 7 / 0 | 6 / 1 | 7 / 0 |  |
| `api-v2/people.test.mjs` | host | 10 / 0 | 0 / 10 | 10 / 0 |  |
| `api-v2/priority.test.mjs` | host | 50 / 0 | 50 / 0 | 50 / 0 |  |
| `api-v2/processes.test.mjs` | host | 9 / 0 | 9 / 0 | 9 / 0 |  |
| `api-v2/repos.test.mjs` | host | 36 / 0 | 36 / 0 | 36 / 0 |  |
| `api-v2/retired-routes.test.mjs` | host+src | 34 / 0 | 0 / 1 | 0 / 1 | reads `docs/api_v2.md` (the route table); its `{agent,aux,manager}-hooks` and `/api/mcp/*` 405 cases are Go tests |
| `api-v2/runs.test.mjs` | host | 40 / 0 | 40 / 0 | 40 / 0 |  |
| `api-v2/sessions.test.mjs` | host | 36 / 0 | 36 / 0 | 36 / 0 |  |
| `api-v2/slack.test.mjs` | host | 37 / 0 | 0 / 37 | 37 / 0 |  |
| `api-v2/tasks.test.mjs` | host | 108 / 0 | 101 / 7 | 108 / 0 |  |
| `api-v2/tool-overrides-tools.test.mjs` | host | 8 / 0 | 0 / 8 | 8 / 0 |  |
| `api-v2/version.test.mjs` | host | 6 / 0 | 6 / 0 | 6 / 0 |  |
| `app-lifetime-check.test.mjs` | white-box | 6 / 0 | 0 / 6 | 0 / 6 |  |
| `ask-user-unpark.test.mjs` | host | 5 / 0 | 5 / 0 | 5 / 0 |  |
| `background-tasks.test.mjs` | host+src | 18 / 0 | 17 / 1 | 17 / 1 | 1 test reads `lib/auto_compact.ts` |
| `blocked-lane.test.mjs` | host+src | 7 / 0 | 0 / 1 | 0 / 1 | imports `lib/blocked_comment.ts`; its four rules pinned in `internal/blocked` |
| `bounce-ledger.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | imports `lib/*.mjs`; all four rules pinned in `internal/cli` |
| `build_dir.test.mjs` | white-box | 13 / 0 | 0 / 1 | 0 / 1 | the Next build dir; TS-only, drops at cutover |
| `chat-resume-argv.test.mjs` | white-box | 17 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/chat` |
| `chat-stop-escalation.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/chat` |
| `claude-idle-compact.test.mjs` | host | 4 / 0 | 4 / 0 | 4 / 0 |  |
| `claude-nesting-env.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/platform` |
| `claude-platform-cost.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/claudeplatform` |
| `claude-to-codex.test.mjs` | white-box | 12 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/handoff` |
| `cli-dev-commands.test.mjs` | white-box | 12 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/cli` (stale reap, raw argv) |
| `cli-install.test.mjs` | white-box | 16 / 0 | 0 / 12 | 0 / 12 | the `logs` rule pinned in `internal/cli`; launcher/installer rules move to the client repo |
| `cli-v2/cli.test.mjs` | host+src | 23 / 1 | 2 / 22 | 23 / 1 | 1 test reads `cli/stackboard.mjs`; pinned as `TestSourceNamesNoLegacyRoute` (`internal/cli`) |
| `codeowners.test.mjs` | white-box | 23 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/pract` |
| `codex-hook-trust.test.mjs` | white-box | 13 / 0 | 0 / 5 | 0 / 5 | golden-tested in `internal/harness/codex` |
| `codex-launch-argv.test.mjs` | white-box | 5 / 0 | 0 / 5 | 0 / 5 | pinned in `internal/harness/codex`, `internal/manager` |
| `codex-mcp.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/harness/codex` |
| `codex-usage.test.mjs` | white-box | 5 / 0 | 0 / 2 | 0 / 2 | pinned in `internal/usage` |
| `colab-bridge.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/colab` |
| `confluence-url.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `cron-expr.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/cron` |
| `dart-schema-drift.test.mjs` | white-box | 5 / 0 | 0 / 5 | 0 / 5 |  |
| `done-resolves-notifications.test.mjs` | host | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `email-html-check.test.mjs` | white-box | 5 / 0 | 0 / 5 | 0 / 5 |  |
| `events-v2.test.mjs` | host+src | 7 / 0 | 6 / 1 | 6 / 1 | 1 test reads `lib/api_v2/schemas/events.ts` |
| `extension-manifests.test.mjs` | white-box | 14 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/ext`, `internal/ext/seams` |
| `fixtures.test.mjs` | host | 15 / 0 | 0 / 15 | 15 / 0 |  |
| `flow-match.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/flows` |
| `flutter-pin.test.mjs` | white-box | 11 / 0 | 1 / 7 | 1 / 7 |  |
| `gemini-credits.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/usage` |
| `ghost-suggestion.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 | imports TS; golden-tested in `internal/pty` (render) |
| `gmail-mime.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/gmail` |
| `gmail-replied-sweep.test.mjs` | white-box | 4 / 0 | 4 / 0 | 4 / 0 |  |
| `host-bundle.test.mjs` | white-box | 14 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/bundle`, `internal/paths` |
| `ios-push-entitlement.test.mjs` | white-box | 4 / 0 | 0 / 4 | 0 / 4 |  |
| `jira-adopt-absorb.test.mjs` | white-box | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `jira-session-env.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 |  |
| `jira-sync-candidates.test.mjs` | white-box | 8 / 0 | 8 / 0 | 8 / 0 |  |
| `jira-update-queue.test.mjs` | host | 22 / 0 | 1 / 21 | 22 / 0 |  |
| `judge-reasoning-budget.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/oneshot` |
| `langfuse-agy.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/langfuse` |
| `langfuse-codex.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/langfuse` |
| `langfuse-pi.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/langfuse` |
| `last-prompt.test.mjs` | host+src | 14 / 0 | 11 / 1 | 11 / 1 | the chat-pane `/clear` seam reads `hooks/chat-settings.json` (pinned in `internal/hooks`) |
| `launcher-auth.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 | reads TS sources (agent-driver owns spawn env) |
| `list-keepalive-check.test.mjs` | white-box | 3 / 0 | 0 / 3 | 0 / 3 |  |
| `mcp-chat-tools.test.mjs` | white-box | 2 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/mcp` |
| `mcp-server-loads.test.mjs` | white-box | 2 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/mcp` |
| `nav-placement.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 |  |
| `no-webview-check.test.mjs` | white-box | 10 / 0 | 0 / 10 | 0 / 10 |  |
| `notification-item.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/notify` |
| `notify-once.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/notify` |
| `one-terminal-check.test.mjs` | white-box | 7 / 0 | 0 / 7 | 0 / 7 |  |
| `oneshot-health.test.mjs` | host+src | 1 / 0 | 0 / 1 | 0 / 1 | imports `lib/oneshot_health.mjs` (whole file); pinned in `internal/oneshot`, `internal/notify` |
| `orchestrator/feature-branch.test.mjs` | white-box | 9 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/orchestrator` |
| `orchestrator/keeper.test.mjs` | white-box | 11 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/orchestrator` |
| `orchestrator/parallel-phases.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/orchestrator` |
| `orchestrator/project-order.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/orchestrator` |
| `orchestrator/stall-after-restart.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/orchestrator` |
| `orchestrator/unpark-budget.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/orchestrator` |
| `outbound-status.test.mjs` | host | 18 / 0 | 18 / 0 | 18 / 0 |  |
| `package-macos.test.mjs` | white-box | 14 / 0 | 0 / 1 | 0 / 1 | packaging moves to the client repo |
| `parity/evidence-m2.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 |  |
| `parity/evidence.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 |  |
| `paste-wrap.test.mjs` | host | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `people-merge.test.mjs` | white-box | 11 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/people` |
| `people-summary.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/people` |
| `pi-backend.test.mjs` | white-box | 13 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/harness/pi` |
| `platform/binaries.test.mjs` | white-box | 61 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/client_app.test.mjs` | white-box | 11 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/cli` |
| `platform/coverage.test.mjs` | white-box | 64 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/daemon_socket.test.mjs` | white-box | 12 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/hooks.test.mjs` | white-box | 67 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/hooks` |
| `platform/memory_link.test.mjs` | white-box | 17 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/mkcert.test.mjs` | white-box | 12 / 0 | 0 / 1 | 0 / 1 |  |
| `platform/restart.test.mjs` | white-box | 13 / 0 | 0 / 1 | 0 / 1 |  |
| `playwright-shared-login.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 | the env half pinned in `internal/pwlogin`; the `.cjs` ships unchanged |
| `pr-actions.test.mjs` | white-box | 75 / 0 | 0 / 1 | 0 / 1 | golden-tested in `internal/outbound` (over `internal/prclassify`) |
| `pr-comment-queue.test.mjs` | host | 31 / 0 | 26 / 5 | 26 / 5 | 5 tests read TS sources; pinned in `internal/prattach`, `internal/prcomments`, `internal/github` |
| `pr-poll-fragment.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-prompt-migration.test.mjs` | white-box | 7 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-review-bot-allowlist.test.mjs` | white-box | 3 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-review-thread.test.mjs` | host | 1 / 0 | 0 / 1 | 1 / 0 |  |
| `pr-review-triage.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 |  |
| `pr-review-worktree.test.mjs` | host | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `pr-search.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/github` |
| `pr-url-record.test.mjs` | host | 3 / 0 | 3 / 0 | 3 / 0 |  |
| `priority-notification-fold.test.mjs` | host | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `priority-recent.test.mjs` | host | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `process-activity.test.mjs` | white-box | 14 / 0 | 0 / 1 | 0 / 1 |  |
| `process-name.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/procname` |
| `pty-daemon-handoff.test.mjs` | white-box | 3 / 0 | 3 / 0 | 3 / 0 |  |
| `pty-daemon-ledger.test.mjs` | white-box | 3 / 0 | 3 / 0 | 3 / 0 |  |
| `pty-daemon-retire.test.mjs` | white-box | 3 / 0 | 3 / 0 | 3 / 0 |  |
| `push/delivery.test.mjs` | white-box | 17 / 0 | 0 / 1 | 0 / 1 |  |
| `queue-timeout.test.mjs` | host | 2 / 0 | 1 / 1 | 2 / 0 |  |
| `retire-resume.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 | imports TS; pinned as Go tests in `internal/pty` |
| `review-workflow.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/reviewrequest` |
| `self-review-lgtm.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/github` |
| `session-handoff.test.mjs` | white-box | 28 / 0 | 0 / 1 | 0 / 1 | ported whole to `internal/handoff` |
| `sessions-visibility.test.mjs` | host | 1 / 0 | 1 / 0 | 1 / 0 |  |
| `shared-widgets-check.test.mjs` | white-box | 37 / 0 | 0 / 37 | 0 / 37 |  |
| `slack-emoji-drift.test.mjs` | white-box | 4 / 0 | 0 / 4 | 0 / 4 | needs `flutter_client/`; `contract/slack_emoji.json` checked against the TS table |
| `slack-emoji-reply.test.mjs` | white-box | 2 / 0 | 2 / 0 | 2 / 0 |  |
| `slack-oauth-nonce.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/connectslack` |
| `slack-rate.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/slack` |
| `slack-reask.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/slack` |
| `slack-repoll-order.test.mjs` | white-box | 4 / 0 | 4 / 0 | 4 / 0 |  |
| `smoke.test.mjs` | host | 4 / 0 | 4 / 0 | 4 / 0 |  |
| `spawn-settings.test.mjs` | white-box | 6 / 0 | 0 / 1 | 0 / 1 | ported to `internal/spawn` |
| `sso-browser.test.mjs` | white-box | 11 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/ssobrowser` (the clicker is not ported: no Go caller) |
| `status-check-cache.test.mjs` | host | 2 / 0 | 0 / 2 | 2 / 0 |  |
| `status-flip.test.mjs` | white-box | 5 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/status` |
| `stop-hook-retry.test.mjs` | white-box | 2 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/hooks` |
| `stop-judge-off.test.mjs` | host | 3 / 0 | 3 / 0 | 3 / 0 |  |
| `stuck-bg-task-items.test.mjs` | host | 6 / 0 | 6 / 0 | 4 / 2 | timing: the Go host answers the file inside one second, so the restarted wait's backdated ref lands on the dismissed one (`<task>:bg:<since>`); the second failure follows from the first |
| `subagents.test.mjs` | host | 6 / 0 | 6 / 0 | 6 / 0 |  |
| `task-documents.test.mjs` | host | 35 / 0 | 35 / 0 | 35 / 0 |  |
| `test-host-isolation.test.mjs` | white-box | 5 / 0 | 4 / 1 | 4 / 1 |  |
| `todo-tools-env.test.mjs` | white-box | 2 / 0 | 0 / 1 | 0 / 1 |  |
| `url-scheme-check.test.mjs` | white-box | 17 / 0 | 0 / 17 | 0 / 17 |  |
| `usage-rate-limit.test.mjs` | white-box | 4 / 0 | 0 / 1 | 0 / 1 | pinned in `internal/usage` |
| `v2/client.test.mjs` | host+src | 8 / 0 | 0 / 1 | 0 / 1 | imports the TS client `lib/v2/*.mjs` (whole file) |
| `v2/hub.test.mjs` | white-box | 8 / 0 | 0 / 1 | 0 / 1 |  |
| `waterfall-launcher.test.mjs` | host+src | 10 / 0 | 0 / 1 | 0 / 1 | reads `lib/settings.ts`, `lib/launcher_swap.ts`, a v2 route; pinned in `internal/spawn` |
| `windows-deps-check.test.mjs` | white-box | 15 / 0 | 0 / 15 | 0 / 15 |  |
| `windows-msi.test.mjs` | white-box | 14 / 0 | 0 / 9 | 0 / 9 | packaging moves to the client repo |
| `worktree-branch-in-root.test.mjs` | white-box | 5 / 0 | 3 / 2 | 3 / 2 | 2 read TS sources; Go twins in `internal/worktrees` |
| `worktrees-root.test.mjs` | white-box | 3 / 0 | 0 / 3 | 0 / 3 | greps TS sources; Go twin `TestWorktreesRootHasOneComputationSite` |
| `ws-terminal.test.mjs` | host | 17 / 0 | 17 / 0 | 17 / 0 |  |
| **total** | | **2061 / 9** | **682 / 510** | **927 / 264** | |

## Server gaps closed

`port/server-gaps` (2026-12-02): the three TypeScript commits that landed after `294ab55a`
(`0104704c`, `07e28884`, `705e0933`: the bg-task nudge reaching a session parked on a workflow, the
Auto Start busy carve-out, the dismissed stuck-background-task item coming back after another
`stuck_bg_task.minutes`), `builtin:keychain-health` and the boot keychain guard, the action items'
`PRMeta` / `PrVerdict` seams and the remote runtime's Playwright login env. `stuck-bg-task-items` and
`background-tasks` were re-copied from that TypeScript tree.

Host and host+src files, a prebuilt binary, every file but `api-v2/colab` (untouched; see Wave 4) in
one run. The environment was Wave 4's but for `gh`: `PATH` carried only `node`, `npm` and `npx`, so no
`gh pr view` reached GitHub. That costs one test a skip (`api-v2/priority`'s self-LGTM window needs a
gh login), and with `USER=sb-conformance` the boot guard files its keychain alert, which no test counts.

| | tests | pass | fail | skip |
|---|---|---|---|---|
| Go, host + host+src files but `api-v2/colab` | 899 | 881 | 17 | 1 |

| file | kind | TypeScript (at `705e0933`, not re-run) | Go Wave 4 | Go now | still failing because |
|---|---|---|---|---|---|
| `stuck-bg-task-items.test.mjs` | host | 8 / 0 | 4 / 2 (of 6) | 8 / 0 |  |
| `background-tasks.test.mjs` | host+src | 19 / 0 | 17 / 1 (of 18) | 17 / 2 | 2 tests read `lib/auto_compact.ts`, `lib/auto_start_gate.ts`; the gate's carve-out is pinned in `TestIsAutoStartBusy` (`internal/autostart`) |

- **`stuck-bg-task-items` crosses a second before its restarted wait.** The ref is the wait's start in
  seconds; a host that answers the file inside one second restarted the clock in the second the first
  wait began, so both backdated onto one ref and the dismissed row held it. The copy waits for the
  next second (a `conformance:` comment marks it); the TypeScript host was slow enough not to need it.
- Every other failure is the Wave 4 list: a host file reading a TypeScript source.

## Wave 5 merged

`main` with `port/server-gaps` merged (2026-12-02), the WHOLE suite: Wave 4's environment and
reporters, a prebuilt binary, `api-v2/colab` on its own after the rest, except that `PATH` carried no
`gh` (as in the server-gaps run, so the action items' `gh pr view` never reaches GitHub) and the
session's own tokens and `STACKBOARD_*` run variables were unset.

| | tests | pass | fail | skip |
|---|---|---|---|---|
| Go, `run.sh`, Wave 4 merged, no upstream | 1191 | 927 | 264 | 0 |
| Go, `run.sh`, Wave 5 merged, no upstream | 1194 | 930 | 263 | 1 |

| kind | files | TypeScript pass / fail | Go Wave 4 pass / fail | Go Wave 5 pass / fail / skip |
|---|---|---|---|---|
| host | 51 | 814 / 8 | 814 / 8 | 817 / 6 / 1 |
| host+src | 11 | 133 / 1 | 67 / 10 | 67 / 11 / 0 |
| white-box | 109 | 1114 / 0 | 46 / 246 | 46 / 246 / 0 |

- **Changed against Wave 4, every other file identical:** `stuck-bg-task-items` 4 / 2 → 8 / 0 (re-copied,
  six tests became eight); `background-tasks` 17 / 1 → 17 / 2 (re-copied; the new test reads
  `lib/auto_start_gate.ts`); `api-v2/priority` 50 / 0 → 49 / 0 / 1 skip (its self-LGTM test needs a gh
  login). The six host failures left are `pr-comment-queue` (5) and `api-v2/meet` (1), each reading a
  TypeScript source.
- **The totals are per-file stable results, not one run.** Each of four full runs lost a file or two to
  the shared host (one host serves every file of a run): `events-v2` in two (the Wave 3 flake: a
  neighbour's PR frame), `api-v2/runs` in one (the `seedRepo` race on `idx_repo_host_path`, Wave 2), and
  `api-v2/forced-break` in two. Each passes alone. Raw runs: 926 / 264, 925 / 265, 887 / 303,
  924 / 266, each with the one skip.
- **`api-v2/forced-break` fails 3 / 2 whenever `api-v2/meet` shares its host** (three of three runs of
  the pair; alone, or beside `api-v2/tasks` and `api-v2/slack`, 5 / 0). The clock counts a meeting in
  call as input, so the meet file's live meeting keeps it from going idle. Neither package changed
  this wave; Wave 4's run did not happen to overlap them.

## Why Go failed at Wave 1

- **Host files** (`host`, `host+src`) fail at boot. Readiness means *migrated*: `GET /api/v2/tasks`
  must answer 200, and the Go server, with no upstream, serves only `/api/v2/healthz`. The
  `pty-daemon` and `https-proxy` subcommands do not exist yet either. The harness spawns all three and
  records what each prints in the run dir's `host.log`. A missing proxy costs only the TLS checks, not
  the boot.
- **White-box files** import TypeScript modules (`../lib/*.ts`, `../scripts/*.mjs`), read TypeScript
  sources (`lib/`, `app/`, `docs/`, `flutter_client/`) or spawn TypeScript scripts. On Go they fail with
  `ERR_MODULE_NOT_FOUND` or `ENOENT`. Section 9 of `docs/port/realtime-cli-packaging.md` assigns these
  Go-native rewrites (unit tests, or checks against a generated route manifest), not conformance. They
  stay here because they pin behaviour the port must keep, and each one says which TypeScript module it
  pins.
- **`host+src` files** boot a host, but some of their tests also read a TypeScript source or import a
  TypeScript helper (see the note column). When the import is static (`blocked-lane`, `oneshot-health`,
  `v2/client`), the whole file needs the TypeScript tree. Otherwise only the named test does.

**Vacuous Go passes.** These files pass on Go without exercising any host:

- `api-v2/completeness` (4 of 7) and `api-v2/conventions` (5 of 7) walk `app/api/**`, which does not
  exist here, so those checks find nothing to flag.
- `gmail-replied-sweep`, `jira-adopt-absorb`, `jira-sync-candidates`, `slack-emoji-reply` and
  `slack-repoll-order` mirror a TypeScript SQL decision inline against an in-memory SQLite.
- `test-host-isolation` (4 of 5) tests the harness's own port and key derivation.
- `worktree-branch-in-root` (3 of 5) and `flutter-pin` (1 of 8) are partly plain-git checks.

None of them is evidence of parity.

| kind | files | TypeScript pass / fail | Go pass / fail |
|---|---|---|---|
| host | 51 | 814 / 8 | 0 / 823 |
| host+src | 11 | 133 / 1 | 0 / 79 |
| white-box | 109 | 1114 / 0 | 37 / 253 |

## Running it

```sh
conformance/run.sh                                  # every file, against the Go binary (go build into the run dir)
conformance/run.sh events-v2.test.mjs api-v2/tasks.test.mjs   # per-file selection
STACKBOARD_BIN=/path/to/stackboard conformance/run.sh         # a prebuilt binary
STACKBOARD_CONFORMANCE_TS=../StackBoard conformance/run.sh    # the TypeScript host, on a mirror of that checkout
```

- **Node.** `run.sh` needs an even-major Node ≥ 20 and falls back to nvm's newest. On the Go target it
  runs `npm ci` in `conformance/` the first time: `better-sqlite3` is for the seeds' direct writes and
  `ws` for the terminal tests. The TypeScript target uses the checkout's own `node_modules`, hardlinked
  into the mirror.
- **Ports and dirs.** These are per run, exactly as the TypeScript harness derives them: port
  `10000 + (runner pid % 10000) · 2`, TLS one above it, and the dir `$TMPDIR/stackboard-test-<runner pid>`.
  `test-host-isolation.test.mjs` pins that derivation, so the old fixed 8452/8453 survive only as an
  override: `STACKBOARD_TEST_PORT=8452 STACKBOARD_TEST_TLS_PORT=8453`.
- **Isolation.** The isolation env is unchanged on both targets: `PORT`, `STACKBOARD_DB`,
  `STACKBOARD_SETTINGS`, `STACKBOARD_PTY_SOCK`, `STACKBOARD_VAPID`, `STACKBOARD_MEET_DIR`,
  `STACKBOARD_FCM`, `STACKBOARD_WORKTREES`, `STACKBOARD_EXTENSIONS`, `STACKBOARD_GFLOW`,
  `STACKBOARD_CLAUDE_PROJECTS`, `STACKBOARD_FORCED_BREAK_HID` and `STACKBOARD_LOGS`. On Go,
  `STACKBOARD_UPSTREAM` is removed, so nothing is forwarded to a TypeScript host.
- **Fixture repo.** On Go, `seedRepo()` registers a throwaway `git init` repo in the run dir, so no test
  cuts a branch in this checkout. The TypeScript target registers its mirror, as the gate always has.

To regenerate the tables, give both runs the tally reporter. Use absolute destinations, because
`run.sh` changes directory:

```sh
conformance/run.sh --test-reporter=spec --test-reporter-destination=stdout \
  --test-reporter="$PWD/conformance/tally.mjs" --test-reporter-destination="$PWD/go.tsv"
STACKBOARD_CONFORMANCE_TS=../StackBoard conformance/run.sh --test-reporter=spec --test-reporter-destination=stdout \
  --test-reporter="$PWD/conformance/tally.mjs" --test-reporter-destination="$PWD/ts.tsv"
```

## Per file

**Kind.** `host` is HTTP black-box: it boots a host and talks to it over HTTP, the CLI, the WebSocket
or the seeded DB and daemon. `host+src` boots a host and also reads a TypeScript source. `white-box`
boots no host.

| file | kind | TypeScript pass / fail | Go pass / fail | note |
|---|---|---|---|---|
| `action-items.test.mjs` | host | 28 / 0 | 0 / 28 |  |
| `agent-runs-logged.test.mjs` | white-box | 5 / 0 | 0 / 1 |  |
| `agent-suffix.test.mjs` | white-box | 7 / 0 | 0 / 1 |  |
| `agent-teams-off.test.mjs` | white-box | 4 / 0 | 0 / 1 |  |
| `agy-backend.test.mjs` | white-box | 34 / 0 | 0 / 1 |  |
| `agy-gemini-only.test.mjs` | host | 1 / 0 | 0 / 1 |  |
| `agy-launch-argv.test.mjs` | white-box | 4 / 0 | 0 / 4 |  |
| `api-v2/alerts.test.mjs` | host | 9 / 0 | 0 / 10 |  |
| `api-v2/auth.test.mjs` | host | 9 / 0 | 0 / 9 |  |
| `api-v2/colab.test.mjs` | host | 3 / 0 | 0 / 3 |  |
| `api-v2/completeness.test.mjs` | white-box | 14 / 0 | 4 / 3 |  |
| `api-v2/config.test.mjs` | host | 47 / 0 | 0 / 47 |  |
| `api-v2/conventions.test.mjs` | white-box | 14 / 0 | 5 / 2 |  |
| `api-v2/costs.test.mjs` | host | 1 / 0 | 0 / 1 |  |
| `api-v2/extensions.test.mjs` | host | 35 / 0 | 0 / 35 |  |
| `api-v2/files.test.mjs` | host+src | 6 / 0 | 0 / 7 | 1 test reads the agent-state MCP server source |
| `api-v2/forced-break.test.mjs` | host+src | 5 / 0 | 0 / 6 | reads the bundled extension's manifest |
| `api-v2/gmail.test.mjs` | host | 20 / 0 | 0 / 20 |  |
| `api-v2/google-ai-studio.test.mjs` | host | 5 / 0 | 0 / 5 |  |
| `api-v2/google-flow.test.mjs` | host | 4 / 0 | 0 / 4 |  |
| `api-v2/insight.test.mjs` | host | 34 / 0 | 0 / 34 |  |
| `api-v2/integrations.test.mjs` | host | 37 / 0 | 0 / 37 |  |
| `api-v2/launcher-roles.test.mjs` | host | 7 / 0 | 0 / 7 |  |
| `api-v2/meet.test.mjs` | host | 14 / 0 | 0 / 14 |  |
| `api-v2/mermaid.test.mjs` | host | 13 / 0 | 0 / 13 |  |
| `api-v2/notes.test.mjs` | host | 2 / 0 | 0 / 2 |  |
| `api-v2/orchestrator.test.mjs` | host | 13 / 8 | 0 / 21 |  |
| `api-v2/page-orphan-routes.test.mjs` | host | 7 / 0 | 0 / 7 |  |
| `api-v2/people.test.mjs` | host | 10 / 0 | 0 / 10 |  |
| `api-v2/priority.test.mjs` | host | 50 / 0 | 0 / 50 |  |
| `api-v2/processes.test.mjs` | host | 9 / 0 | 0 / 9 |  |
| `api-v2/repos.test.mjs` | host | 36 / 0 | 0 / 36 |  |
| `api-v2/retired-routes.test.mjs` | host+src | 34 / 0 | 0 / 1 | reads `docs/api_v2.md` (the route table) |
| `api-v2/runs.test.mjs` | host | 40 / 0 | 0 / 40 |  |
| `api-v2/sessions.test.mjs` | host | 36 / 0 | 0 / 36 |  |
| `api-v2/slack.test.mjs` | host | 37 / 0 | 0 / 37 |  |
| `api-v2/tasks.test.mjs` | host | 108 / 0 | 0 / 108 |  |
| `api-v2/tool-overrides-tools.test.mjs` | host | 8 / 0 | 0 / 8 |  |
| `api-v2/version.test.mjs` | host | 6 / 0 | 0 / 6 |  |
| `app-lifetime-check.test.mjs` | white-box | 6 / 0 | 0 / 6 |  |
| `ask-user-unpark.test.mjs` | host | 5 / 0 | 0 / 5 |  |
| `background-tasks.test.mjs` | host+src | 18 / 0 | 0 / 18 | 1 test reads `lib/auto_compact.ts` |
| `blocked-lane.test.mjs` | host+src | 7 / 0 | 0 / 1 | imports `lib/blocked_comment.ts` (whole file) |
| `bounce-ledger.test.mjs` | white-box | 4 / 0 | 0 / 1 |  |
| `build_dir.test.mjs` | white-box | 13 / 0 | 0 / 1 |  |
| `chat-resume-argv.test.mjs` | white-box | 17 / 0 | 0 / 1 |  |
| `chat-stop-escalation.test.mjs` | white-box | 4 / 0 | 0 / 1 |  |
| `claude-idle-compact.test.mjs` | host | 4 / 0 | 0 / 4 |  |
| `claude-nesting-env.test.mjs` | white-box | 4 / 0 | 0 / 1 |  |
| `claude-platform-cost.test.mjs` | white-box | 4 / 0 | 0 / 1 |  |
| `claude-to-codex.test.mjs` | white-box | 12 / 0 | 0 / 1 |  |
| `cli-dev-commands.test.mjs` | white-box | 12 / 0 | 0 / 1 |  |
| `cli-install.test.mjs` | white-box | 16 / 0 | 0 / 12 |  |
| `cli-v2/cli.test.mjs` | host+src | 23 / 1 | 0 / 24 | 1 test reads `cli/stackboard.mjs` |
| `codeowners.test.mjs` | white-box | 23 / 0 | 0 / 1 |  |
| `codex-hook-trust.test.mjs` | white-box | 13 / 0 | 0 / 5 |  |
| `codex-launch-argv.test.mjs` | white-box | 5 / 0 | 0 / 5 |  |
| `codex-mcp.test.mjs` | white-box | 5 / 0 | 0 / 1 |  |
| `codex-usage.test.mjs` | white-box | 5 / 0 | 0 / 2 |  |
| `colab-bridge.test.mjs` | white-box | 3 / 0 | 0 / 1 |  |
| `confluence-url.test.mjs` | white-box | 4 / 0 | 0 / 1 |  |
| `cron-expr.test.mjs` | white-box | 3 / 0 | 0 / 1 |  |
| `dart-schema-drift.test.mjs` | white-box | 5 / 0 | 0 / 5 |  |
| `done-resolves-notifications.test.mjs` | host | 2 / 0 | 0 / 2 |  |
| `email-html-check.test.mjs` | white-box | 5 / 0 | 0 / 5 |  |
| `events-v2.test.mjs` | host+src | 7 / 0 | 0 / 7 | 1 test reads `lib/api_v2/schemas/events.ts` |
| `extension-manifests.test.mjs` | white-box | 14 / 0 | 0 / 1 |  |
| `fixtures.test.mjs` | host | 15 / 0 | 0 / 15 |  |
| `flow-match.test.mjs` | white-box | 5 / 0 | 0 / 1 |  |
| `flutter-pin.test.mjs` | white-box | 11 / 0 | 1 / 7 |  |
| `gemini-credits.test.mjs` | white-box | 7 / 0 | 0 / 1 |  |
| `ghost-suggestion.test.mjs` | white-box | 5 / 0 | 0 / 1 |  |
| `gmail-mime.test.mjs` | white-box | 7 / 0 | 0 / 1 |  |
| `gmail-replied-sweep.test.mjs` | white-box | 4 / 0 | 4 / 0 |  |
| `host-bundle.test.mjs` | white-box | 14 / 0 | 0 / 1 |  |
| `ios-push-entitlement.test.mjs` | white-box | 4 / 0 | 0 / 4 |  |
| `jira-adopt-absorb.test.mjs` | white-box | 2 / 0 | 2 / 0 |  |
| `jira-session-env.test.mjs` | white-box | 3 / 0 | 0 / 1 |  |
| `jira-sync-candidates.test.mjs` | white-box | 8 / 0 | 8 / 0 |  |
| `jira-update-queue.test.mjs` | host | 22 / 0 | 0 / 22 |  |
| `judge-reasoning-budget.test.mjs` | white-box | 4 / 0 | 0 / 1 |  |
| `langfuse-agy.test.mjs` | white-box | 4 / 0 | 0 / 1 |  |
| `langfuse-codex.test.mjs` | white-box | 5 / 0 | 0 / 1 |  |
| `langfuse-pi.test.mjs` | white-box | 4 / 0 | 0 / 1 |  |
| `last-prompt.test.mjs` | host+src | 14 / 0 | 0 / 12 | reads `lib/chat.ts`, the aux-hooks route, `hooks/chat-settings.json` |
| `launcher-auth.test.mjs` | white-box | 8 / 0 | 0 / 1 |  |
| `list-keepalive-check.test.mjs` | white-box | 3 / 0 | 0 / 3 |  |
| `mcp-chat-tools.test.mjs` | white-box | 2 / 0 | 0 / 1 |  |
| `mcp-server-loads.test.mjs` | white-box | 2 / 0 | 0 / 1 |  |
| `nav-placement.test.mjs` | white-box | 8 / 0 | 0 / 1 |  |
| `no-webview-check.test.mjs` | white-box | 10 / 0 | 0 / 10 |  |
| `notification-item.test.mjs` | white-box | 4 / 0 | 0 / 1 |  |
| `notify-once.test.mjs` | white-box | 6 / 0 | 0 / 1 |  |
| `one-terminal-check.test.mjs` | white-box | 7 / 0 | 0 / 7 |  |
| `oneshot-health.test.mjs` | host+src | 1 / 0 | 0 / 1 | imports `lib/oneshot_health.mjs` (whole file) |
| `orchestrator/feature-branch.test.mjs` | white-box | 9 / 0 | 0 / 1 |  |
| `orchestrator/keeper.test.mjs` | white-box | 11 / 0 | 0 / 1 |  |
| `orchestrator/parallel-phases.test.mjs` | white-box | 7 / 0 | 0 / 1 |  |
| `orchestrator/project-order.test.mjs` | white-box | 3 / 0 | 0 / 1 |  |
| `orchestrator/stall-after-restart.test.mjs` | white-box | 4 / 0 | 0 / 1 |  |
| `orchestrator/unpark-budget.test.mjs` | white-box | 4 / 0 | 0 / 1 |  |
| `outbound-status.test.mjs` | host | 18 / 0 | 0 / 18 |  |
| `package-macos.test.mjs` | white-box | 14 / 0 | 0 / 1 |  |
| `parity/evidence-m2.test.mjs` | white-box | 8 / 0 | 0 / 1 |  |
| `parity/evidence.test.mjs` | white-box | 7 / 0 | 0 / 1 |  |
| `paste-wrap.test.mjs` | host | 2 / 0 | 0 / 2 |  |
| `people-merge.test.mjs` | white-box | 11 / 0 | 0 / 1 |  |
| `people-summary.test.mjs` | white-box | 7 / 0 | 0 / 1 |  |
| `pi-backend.test.mjs` | white-box | 13 / 0 | 0 / 1 |  |
| `platform/binaries.test.mjs` | white-box | 61 / 0 | 0 / 1 |  |
| `platform/client_app.test.mjs` | white-box | 11 / 0 | 0 / 1 |  |
| `platform/coverage.test.mjs` | white-box | 64 / 0 | 0 / 1 |  |
| `platform/daemon_socket.test.mjs` | white-box | 12 / 0 | 0 / 1 |  |
| `platform/hooks.test.mjs` | white-box | 67 / 0 | 0 / 1 |  |
| `platform/memory_link.test.mjs` | white-box | 17 / 0 | 0 / 1 |  |
| `platform/mkcert.test.mjs` | white-box | 12 / 0 | 0 / 1 |  |
| `platform/restart.test.mjs` | white-box | 13 / 0 | 0 / 1 |  |
| `playwright-shared-login.test.mjs` | white-box | 6 / 0 | 0 / 1 |  |
| `pr-actions.test.mjs` | white-box | 75 / 0 | 0 / 1 |  |
| `pr-comment-queue.test.mjs` | host | 31 / 0 | 0 / 31 |  |
| `pr-poll-fragment.test.mjs` | white-box | 4 / 0 | 0 / 1 |  |
| `pr-prompt-migration.test.mjs` | white-box | 7 / 0 | 0 / 1 |  |
| `pr-review-bot-allowlist.test.mjs` | white-box | 3 / 0 | 0 / 1 |  |
| `pr-review-thread.test.mjs` | host | 1 / 0 | 0 / 1 |  |
| `pr-review-triage.test.mjs` | white-box | 6 / 0 | 0 / 1 |  |
| `pr-review-worktree.test.mjs` | host | 2 / 0 | 0 / 2 |  |
| `pr-search.test.mjs` | white-box | 6 / 0 | 0 / 1 |  |
| `pr-url-record.test.mjs` | host | 3 / 0 | 0 / 3 |  |
| `priority-notification-fold.test.mjs` | host | 2 / 0 | 0 / 2 |  |
| `priority-recent.test.mjs` | host | 2 / 0 | 0 / 2 |  |
| `process-activity.test.mjs` | white-box | 14 / 0 | 0 / 1 |  |
| `process-name.test.mjs` | white-box | 8 / 0 | 0 / 1 |  |
| `pty-daemon-handoff.test.mjs` | white-box | 3 / 0 | 0 / 3 |  |
| `pty-daemon-ledger.test.mjs` | white-box | 3 / 0 | 0 / 1 |  |
| `pty-daemon-retire.test.mjs` | white-box | 3 / 0 | 0 / 3 |  |
| `push/delivery.test.mjs` | white-box | 17 / 0 | 0 / 1 |  |
| `queue-timeout.test.mjs` | host | 2 / 0 | 0 / 2 |  |
| `retire-resume.test.mjs` | white-box | 6 / 0 | 0 / 1 |  |
| `review-workflow.test.mjs` | white-box | 5 / 0 | 0 / 1 |  |
| `self-review-lgtm.test.mjs` | white-box | 5 / 0 | 0 / 1 |  |
| `session-handoff.test.mjs` | white-box | 28 / 0 | 0 / 1 |  |
| `sessions-visibility.test.mjs` | host | 1 / 0 | 0 / 1 |  |
| `shared-widgets-check.test.mjs` | white-box | 37 / 0 | 0 / 37 |  |
| `slack-emoji-drift.test.mjs` | white-box | 4 / 0 | 0 / 4 |  |
| `slack-emoji-reply.test.mjs` | white-box | 2 / 0 | 2 / 0 |  |
| `slack-oauth-nonce.test.mjs` | white-box | 6 / 0 | 0 / 1 |  |
| `slack-rate.test.mjs` | white-box | 8 / 0 | 0 / 1 |  |
| `slack-reask.test.mjs` | white-box | 6 / 0 | 0 / 1 |  |
| `slack-repoll-order.test.mjs` | white-box | 4 / 0 | 4 / 0 |  |
| `smoke.test.mjs` | host | 4 / 0 | 0 / 4 |  |
| `spawn-settings.test.mjs` | white-box | 6 / 0 | 0 / 1 |  |
| `sso-browser.test.mjs` | white-box | 11 / 0 | 0 / 1 |  |
| `status-check-cache.test.mjs` | host | 2 / 0 | 0 / 2 |  |
| `status-flip.test.mjs` | white-box | 5 / 0 | 0 / 1 |  |
| `stop-hook-retry.test.mjs` | white-box | 2 / 0 | 0 / 1 |  |
| `stop-judge-off.test.mjs` | host | 3 / 0 | 0 / 3 |  |
| `stuck-bg-task-items.test.mjs` | host | 6 / 0 | 0 / 6 |  |
| `subagents.test.mjs` | host | 6 / 0 | 0 / 6 |  |
| `task-documents.test.mjs` | host | 35 / 0 | 0 / 35 |  |
| `test-host-isolation.test.mjs` | white-box | 5 / 0 | 4 / 1 |  |
| `todo-tools-env.test.mjs` | white-box | 2 / 0 | 0 / 1 |  |
| `url-scheme-check.test.mjs` | white-box | 17 / 0 | 0 / 17 |  |
| `usage-rate-limit.test.mjs` | white-box | 4 / 0 | 0 / 1 |  |
| `v2/client.test.mjs` | host+src | 8 / 0 | 0 / 1 | imports the TS client `lib/v2/*.mjs` (whole file) |
| `v2/hub.test.mjs` | white-box | 8 / 0 | 0 / 1 |  |
| `waterfall-launcher.test.mjs` | host+src | 10 / 0 | 0 / 1 | reads `lib/settings.ts`, `lib/launcher_swap.ts`, a v2 route |
| `windows-deps-check.test.mjs` | white-box | 15 / 0 | 0 / 15 |  |
| `windows-msi.test.mjs` | white-box | 14 / 0 | 0 / 9 |  |
| `worktree-branch-in-root.test.mjs` | white-box | 5 / 0 | 3 / 2 |  |
| `worktrees-root.test.mjs` | white-box | 3 / 0 | 0 / 3 |  |
| `ws-terminal.test.mjs` | host | 17 / 0 | 0 / 17 |  |
| **total** | | **2061 / 9** | **37 / 1155** | |
