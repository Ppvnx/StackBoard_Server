# Conformance suite: where it stands

The suite is the host's black-box HTTP, WebSocket, CLI and PTY-daemon tests, all Go since 2026-12-02
(ported from `node --test`; no JavaScript is left in `conformance/`). `conformance/run.sh` runs every
package against one binary (`$STACKBOARD_BIN`, else a `go build` of this checkout), and
`stackboard gate` runs `run.sh` after `go vet -tags conformance ./...` and `go test ./...`.

## Go

- **Harness:** `host.go`, `http.go` and `seed.go`, package `conformance`. The header of `host.go`
  explains how to use it. Each test package gets one isolated host (`conformance.Main`). The package
  has the seeds, request, JSON, SSE, WebSocket, SQLite and assertion helpers, and a reaper for hosts
  whose runner died.
- **Top level** (package `conformance_test`): 33 files, 266 tests.
- **`api-v2/`:** 30 files, 648 tests.
- **`cli-v2/`:** 23 tests against the unchanged goldens, plus a check of the normaliser.
- **`cmd/testhost`:** the seeded host for the client repo's integration tests and fixture captures.
  Its header documents its one-line JSON contract.
- **Build tag:** the host-booting packages carry the `conformance` build tag, so plain
  `go test ./...` does not run them. Measured on 2026-12-02: `go test ./...` takes 48 s, and the
  three conformance packages about 45 s together.

## The bar

Before each port, the JS ran against the Go binary. Every test that passed exists and passes in Go,
except the ones deleted below because they test nothing of the host. There are no `t.Skip` gaps.

**`api-v2/`, `v2/`, `cli-v2/`** (at `dfcb7b6`): 647 passing, or 649 once `forced-break`'s two
load-flaky tests are counted.

| deleted | tests | why |
|---|---|---|
| `api-v2/completeness`, `api-v2/conventions` | 14 (9 passing) | They walk the deleted Next.js `app/api` tree and the client repo's `docs/api_v2.md`. The 9 that pass test the JS file's own matcher helpers. The Go twins are `internal/api/conventions_test.go` (`TestEveryContractRouteIsExercised`, the presentation checks, and `TestTheChecksThemselves`). |
| `api-v2/files` | 1 | It greps `mcp-servers/agent-state/server.standalone.mjs`, which is TypeScript-host source. |
| `api-v2/retired-routes` | 5 | They read `docs/api_v2.md`'s coverage table and gap-fix list, which live in the client repo. |
| `cli-v2` | 1 | It greps the deleted `cli/stackboard.mjs`. The Go twin is `internal/cli`'s `TestSourceNamesNoLegacyRoute`. |
| `v2/client`, `v2/hub` | 2 files | They tested `lib/v2/*.mjs`, the deleted browser client. |

**The 119 top-level files plus `orchestrator/`, `platform/`, `parity/` and `push/`** (136 files):
289 passing. 33 files are ported. Black-box tests that failed in JS only because they read TS
sources (blocked-lane, waterfall-launcher and oneshot-health, which failed at load, and events-v2's
declared-resource check) pass in Go, and so do two new `pr-act` tests. Deleted, each commit naming the Go test that covers every file:

| deleted | files | covered by |
|---|---|---|
| copies of the client repo's checks (`7c085db`) | 15 top level + `parity/` 2 | the client's `flutter_client/test/repo/`; the few that passed here read server files, which `internal/bundle`'s launcher, installer and Windows-launcher tests cover |
| `orchestrator/`, `platform/`, `push/` (`708f760`) | 6 + 8 + 1 | `internal/{orchestrator,platform,paths,hooks,supervisor,notify,…}` |
| TS unit tests and source pins (`fa3d07a`) | 63 | the `internal/` package of each rule |
| in-file copies of a predicate or SQL query (`e85320f`) | 5 (20 passing) | new `internal/{gmail,tasks,slack}` unit tests; `internal/jira` already had them |
| harness and git-only (`3ea70bc`, `20272a5`) | 3 (7 passing) | `internal/worktrees`, `internal/paths`; the Go harness picks free ports |

Source greps inside the ported files were deleted the same way (`blocked-lane`, `waterfall-launcher`,
`pr-comment-queue`, `last-prompt`, `background-tasks`).

## Gaps: rules with no Go test

- `notify/push.go`: the FCM data map and the grace-window re-check.
- The agy and codex argv in chat and aux; codex's composer `/rename` (`pty renameOnCodexComposer`).
- `usage/claude.go`: dropping a cancelled Claude seat.
- `internal/auxsession/routes.go`'s `?chat=` clear; `internal/autocompact/sweep.go`'s fence.
- `internal/pty/start.go`'s `standingRoles` (a resume keeps its standing role).
- `internal/agents`: the waterfall's weekly bucket and `/model` adoption.
- `internal/tasks`' Confluence golden has no database, whiteboard or folder URL.
- `internal/ssobrowser`: the consent clicker.
- `assets/hooks/pi-extension.mjs` and `assets/playwright/playwright-shared-login.cjs` ship untested.
