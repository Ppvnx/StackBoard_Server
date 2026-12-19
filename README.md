# StackBoard Server

StackBoard is a single-user, localhost Kanban board that orchestrates a fleet of Claude Code agents: each
task runs a real interactive `claude` session (or Codex, Antigravity, Pi) in a PTY, in its own git
worktree, and moves across the board on its own.

This repository is its host and its CLI, in one Go binary, `stackboard`: the `/api/v2` surface and event
stream the native client talks to, the PTY daemon that keeps sessions alive across host restarts, SQLite at
`~/.stackboard/db.sqlite`, the agent hooks, the MCP server, the orchestrator and every bundled integration.
The native client (macOS, Windows, iOS, Android) is a separate, private repository; its macOS app ships in
this repository's releases with this host inside it.

**Site:** [ppvnx.github.io/StackBoard_Server](https://ppvnx.github.io/StackBoard_Server/) — the
[documentation](https://ppvnx.github.io/StackBoard_Server/docs.html) covers every feature. Its sources are
[`docs/`](docs/) (`index.html`, `docs.html`), served by GitHub Pages.

## Install

**The macOS app** (Apple Silicon), which carries and supervises its own host:

```sh
curl -fsSL https://github.com/Ppvnx/StackBoard_Server/releases/latest/download/install.sh | sh
```

It copies the latest `StackBoard.dmg` into `/Applications` — or into `~/Applications`, when the
account may not write `/Applications` (a managed Mac grants no admin); re-running it is the update
([`packaging/macos/install.sh`](packaging/macos/install.sh)). On a clean Mac it also installs what
the host runs, with no Homebrew, `sudo` or Go: Apple's Command Line Tools for `git` (the system
dialog), the GitHub CLI and Claude Code, into `~/.local/bin`. Then sign in once, in a new terminal:
`gh auth login` and `claude`.

**From source** — the host alone, for any client on this machine or another (Go only):

```sh
git clone https://github.com/Ppvnx/StackBoard_Server.git && cd StackBoard_Server
go build ./cmd/stackboard
./stackboard start              # http://localhost:8442
```

or `go install github.com/Ppvnx/StackBoard_Server/cmd/stackboard@latest` and `stackboard start` (a host
outside a checkout or a bundle keeps its hooks, logs and certs beside the binary). Machine prerequisites:
`git`, an authenticated `gh`, `jq`, and at least one agent harness CLI signed in (`claude` by default).
`stackboard setup` walks through the rest.

## The CLI

`stackboard help` lists every verb: the host's lifecycle (`start`, `stop`, `restart`, `rebuild`, `logs`,
`update`), onboarding (`setup`), tokens for clients on other machines, and the task and notification verbs
the board's agents (BBot, a task's own session) drive it through. `--json` on any non-interactive command is machine-readable.

### The packaged app's CLI

The macOS app's bundled binary is also the CLI. The app offers to put it on `PATH` — **Install
command-line tool**, one administrator prompt — and the same install from a terminal is:

```sh
# <bundle> is StackBoard.app/Contents/Resources/host
bash <bundle>/scripts/install-cli.sh <bundle>
```

It renders [`packaging/macos/stackboard-launcher`](packaging/macos/stackboard-launcher) with the bundle's
absolute binary path, installs it to `/usr/local/bin/stackboard` (the only writable directory on macOS's
default login `PATH`; `sudo` only if needed), and runs it once to prove it works. Without the script:

```sh
sed -e "s|@EXEC@|<bundle>/bin/StackBoard Server|" \
  <bundle>/packaging/macos/stackboard-launcher > "$TMPDIR/stackboard-launcher" &&
sudo install -m 755 -o $USER -g admin "$TMPDIR/stackboard-launcher" /usr/local/bin/stackboard
```

A path containing `'`, `&` or `|` needs the script, which escapes for both `sed` and the shell. On Windows
the `.msi` installs [`packaging/windows/stackboard.cmd`](packaging/windows/stackboard.cmd) and puts it on
`PATH` itself. `stackboard bundle` stages all three into every bundle.

## Extensions

The integrations — the six harnesses, Slack, Google, Jira, Meet captions, Langfuse — are extensions, and
anyone can write another. See [`docs/extensions.md`](docs/extensions.md).

## Develop

```sh
go test ./...          # the unit tests
stackboard gate        # go vet (this OS + Windows), go test, then the conformance suite (conformance/run.sh)
```

The client's verbs — `show`, `flutter`, `package`, `ios-release` — belong to the client repository: run with
a client checkout around (the one you stand in, `$STACKBOARD_CLIENT`, or one beside this checkout), the CLI
hands them to that checkout's own `cli/stackboard`, and `test`/`install` too from inside one.

### Cutting a release

**Deployment is ONE pipeline (from 2026-12-08): commit → push to `main` → `release.yml` cuts a
beta → the installed app picks it up through Help ▸ Check for Updates ("Get beta updates" on).** No hand-run
`stackboard package`, `restart --build` or local reinstall as a deploy step — those are dev-loop
tools. The by-hand steps below are a fallback for when the workflow itself is broken.

**Automatic:** every push to `main`, here or in the client, is a beta. `.github/workflows/release.yml`
(both repos) cuts the next `v1.0.N` tag and, on the tag's push, the Mac's `appstore` runner packages,
notarizes and publishes it as a GitHub prerelease, with the commits since the last release as the notes.
The client's `scripts/macos-release.sh` holds the steps. `[skip ci]` in a commit skips it.

**A store release is by hand:** Actions ▸ Store release ▸ Run workflow (`.github/workflows/store.yml`;
blank = the newest beta) builds the iOS app from that beta's client commit as the beta's version and
submits it to App Review. Once Apple has it on sale, the workflow's hourly run makes the same tag the
latest release, the one `install.sh` and Check for Updates install: one version on both stores.

By hand, when the workflow itself is broken:

1. In a client checkout: `stackboard package` → `dist/StackBoard.dmg`, signed and notarized, with this
   repository's host inside (it runs `stackboard bundle` here).
2. Release it here, from this checkout, with the installer beside it:
   `gh release create <tag> <client>/dist/StackBoard.dmg packaging/macos/install.sh -R Ppvnx/StackBoard_Server`.
   `install.sh` downloads `releases/latest/download/StackBoard.dmg`, so every release carries both.
   **Tag the host commit the DMG was built from** (`--target` the `commit` in its `bundle.json`): an
   installed app's Help ▸ Check for Updates counts the commits from its own build to the latest
   release's tag. A client-only release still needs a new commit here to tag.

## License

AGPL-3.0 — see [LICENSE](LICENSE).
