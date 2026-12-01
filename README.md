# StackBoard Server

The host behind [StackBoard](https://github.com/Ppvnx/StackBoard_Client) — a single-user, localhost Kanban
board that orchestrates a fleet of Claude Code agents: each task runs a real interactive `claude` session in a
PTY, in its own git worktree, and moves across the board on its own.

This repository is the host rewritten in Go: one `stackboard` binary that serves the `/api/v2` surface the
native client talks to, and — as the port lands — the CLI, the agent hooks, the MCP server and the PTY daemon.

## Status: porting

The port is a strangler. `stackboard serve` answers the routes already ported and forwards every other request
to the TypeScript host (`--upstream`), so the board stays fully usable while the port lands. Cutover happens when
the conformance suite passes with no upstream at all. Until the token gate is ported, the Go front accepts only
requests from this machine.

```sh
go build ./cmd/stackboard
./stackboard serve --addr :8442 --upstream http://127.0.0.1:8443   # the TypeScript host moved to :8443
go test ./...
```

`docs/port/` holds the per-subsystem porting specs.

## License

AGPL-3.0 — see [LICENSE](LICENSE).
