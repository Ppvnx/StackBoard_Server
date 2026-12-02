# Conformance suite: where it stands

The suite is the host's black-box HTTP, WebSocket and CLI tests, mid-port from `node --test` to Go
(2026-12-02). `conformance/run.sh` runs both halves against one binary (`$STACKBOARD_BIN`, else a
`go build` of this checkout), and `stackboard gate` runs `run.sh` after `go vet -tags conformance
./...` and `go test ./...`.

## Go

- **Harness:** `host.go`, `http.go` and `seed.go`, package `conformance`. The header of `host.go`
  explains how to use it and how to port a file. Each test package gets one isolated host
  (`conformance.Main`). The package also has the seeds from `helpers/*.mjs`, request, JSON, SSE,
  SQLite and assertion helpers, and a reaper for hosts whose runner died.
- **`api-v2/`:** 30 files, 648 tests.
- **`cli-v2/`:** 23 tests against the unchanged goldens, plus a check of the normaliser.
- **`cmd/testhost`:** the seeded host for the client repo's integration tests and fixture captures.
  Its header documents its one-line JSON contract.
- **Build tag:** the host-booting packages carry the `conformance` build tag, so plain
  `go test ./...` does not run them. Measured on 2026-12-02: `go test ./...` takes 48 s, and 84 s with
  `-tags conformance`. Run alone, `api-v2` takes 25–35 s.

**The bar** was the JS run against the Go binary at `dfcb7b6`, taken before the port: 647 passing in
`api-v2/`, `v2/` and `cli-v2/`. Two of `forced-break`'s 5 tests fail under full-suite load and pass
alone, so the true figure is 649. Every one of them now exists and passes in Go, with these exceptions
(deleted, not skipped, because they test nothing of the host):

| deleted | tests | why |
|---|---|---|
| `api-v2/completeness`, `api-v2/conventions` | 14 (9 passing) | They walk the deleted Next.js `app/api` tree and the client repo's `docs/api_v2.md`. The 9 that pass test the JS file's own matcher helpers. The Go twins are `internal/api/conventions_test.go` (`TestEveryContractRouteIsExercised`, which now also reads the Go files, the presentation checks, and `TestTheChecksThemselves`). |
| `api-v2/files` | 1 | It greps `mcp-servers/agent-state/server.standalone.mjs`, which is TypeScript-host source. |
| `api-v2/retired-routes` | 5 | They read `docs/api_v2.md`'s coverage table and gap-fix list, which live in the client repo. The file's other 30 tests (retained-route probes, now pinned inline, and the hook, MCP and statusline flows) failed at load in JS and pass in Go. |
| `cli-v2` | 1 | It greps the deleted `cli/stackboard.mjs`. The Go twin is `internal/cli`'s `TestSourceNamesNoLegacyRoute`. |
| `v2/client`, `v2/hub` | 2 files | They tested `lib/v2/*.mjs`, the deleted browser client. |

`meet`'s caption-script test failed in JS only because it read the moved file; it now compares
against `assets/meet/meet-content.js`. There are no `t.Skip` gaps.

## Still JS

These have not been ported yet:

- the 119 top-level `*.test.mjs` files
- `orchestrator/`, `platform/`, `parity/` and `push/`
- `helpers/*.mjs`, which those files import, as do the client repo's `m2_host.mjs` and
  `capture_fixtures.mjs` until they move to `cmd/testhost`
- `package.json` and `package-lock.json` (`better-sqlite3`, `ws`), `tally.mjs`, and `run.sh`'s Node half

`run.sh` runs these with `node --test` after the Go packages. Passing it `.mjs` file names narrows the
run to the JS half.
