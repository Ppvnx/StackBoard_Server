package cli

import (
	"regexp"
	"strings"
)

// helpEntry is one command line in `help`. ext is the bundled extension it belongs to — left out while
// that one is off, so an off extension reads as never built; descFn, when set, words the blurb by
// which extensions are on. The hidden subcommands (serve, pty-daemon, mcp, hook, https-proxy,
// version) are deliberately absent: the --help golden pins the whole surface.
type helpEntry struct {
	cmd, desc string
	descFn    func(on func(string) bool) string
	ext       string
}

type helpSection struct {
	title   string
	entries []helpEntry
}

var helpSections = []helpSection{
	{"NOTIFICATIONS", []helpEntry{
		{cmd: "notifications list [--unread] [--limit N]", desc: "recent notifications"},
		{cmd: "notifications watch", desc: "live-stream new notifications"},
		{cmd: "notifications show <id>", desc: "detail + associated task"},
		{cmd: "notifications read (<id> | --all)", desc: "mark read"},
		{cmd: "notifications resurface <id>", desc: "hand a taken-over notification back to the user (re-opens it)"},
	}},
	{"TOKENS", []helpEntry{
		{cmd: "token mint [name…]", desc: "mint a token for a client on another machine (printed once) — for a host with no client to approve its sign-in request"},
		{cmd: "token list", desc: "every token this host accepts"},
		{cmd: "token revoke <id>", desc: "lock that client out"},
	}},
	{"TASK", []helpEntry{
		{cmd: "task create <title…> [--repo <path>] [--worktree] [--start]", desc: "create a task; --repo attaches a repo (registered on the fly, runs in the repo root unless --worktree); --start launches a session"},
		{cmd: "task list [--column <id>] [--done-since <w>] [--all] [--limit N]", desc: "list tasks (mine by default; grouped by column)"},
		{cmd: "task show <id>", desc: "metadata: column, dirs, latest run"},
		{cmd: "task conversation <id> [--run R] [--raw]", desc: "latest run's terminal transcript (rendered; --raw = escape stream)"},
		{cmd: "task pr <id>", desc: "associated PR(s) + review/merge state"},
		{cmd: "task ci <id>", desc: "CI checks + workflow runs"},
		{cmd: "task status <id> [column] [reason…]", descFn: func(on func(string) bool) string {
			jira := ""
			if on("jira") {
				jira = ", and on blocked it is also commented on the Jira ticket"
			}
			return `show/set the task's column (settable: awaiting_feedback, in_review, pending_done, awaiting_user_action, blocked, in_testing; no column → show current; reason shows as "Manager: …"` + jira + ")"
		}},
		{cmd: "task inject <id> <prompt…> [--stdin] [--inject-only]", desc: "queue a prompt (auto-sends when idle; --inject-only pastes unsent)"},
		// AskUserQuestion is Claude Code's tool, and the Manager is Claude's pool.
		{cmd: `task answer <id> [N…] [--text "…"] [--run R]`, desc: "answer a pending AskUserQuestion — one token per question (comma-list N,N for multi-select; no N/text → just show it)", ext: "claude"},
		{cmd: "task decision <id> <summary…> [--notif N]", desc: "log a manager decision on the task (no summary → list them)", ext: "claude"},
	}},
	{"WORKFLOW", []helpEntry{
		{cmd: "workflow [--unread] [--latest]", desc: "guided: notification → task → inject"},
	}},
	{"SERVER", []helpEntry{
		{cmd: "show [--dev] [--debug] [--simulator]", desc: "macOS: build the Flutter client from source, install it, and open it (always the current code; --debug = faster build; --dev = attached `flutter run` with hot-reload instead of a build+install; --simulator = that same hot-reload loop on the booted iOS simulator, booting one if none is). Other platforms: open the installed client. The app adopts a running host or starts its own"},
		{cmd: "start [--dev] [--https] [--build]", desc: "start in the background (no-op if up). default: prod build + next start; --dev = live-rebuild HMR; --https = TLS proxy on :8443; --build = force rebuild"},
		{cmd: "logs [--no-follow] [--tail N]", desc: "tail the latest server log (follows by default; Ctrl-C to stop)"},
		{cmd: "stop", desc: "stop the server + HTTPS proxy (PTY daemon keeps task sessions alive)"},
		{cmd: "restart [--dev] [--https]", desc: "bounce the running server (or start it if down); --dev stops and restarts in live-rebuild mode; --https also starts the TLS proxy"},
		{cmd: "rebuild [--https]", desc: "rebuild the host from the checkout it was staged from (bundle.json `source`) and restart it — the menu bar's Rebuild host; a checkout host = `restart --build`"},
		{cmd: "install [--clean] [--no-client]", desc: "(re)install deps under stable LTS Node (re-exec'd via nvm; --clean wipes node_modules first) AND, on macOS, set up the client toolchain so `stackboard show` can build: select an installed Xcode (sudo) and install the pinned Flutter SDK into ~/flutter (--no-client skips both)"},
		{cmd: "update", desc: "pull latest + reinstall deps, rebuild + restart the server, then (macOS/Windows, non-dev) rebuild + open the desktop client so it's usable right away; same auto npmjs fallback as install"},
		{cmd: "setup", desc: "guided onboarding: a preset, your API key, the agent harnesses, identity + repo, then each token (how to get it + live verify)"},
	}},
	{"DEV", []helpEntry{
		{cmd: "test [file…]", desc: "the Node suite (no file = all of test/); inside a card worktree it runs the mirrored gate instead, which is the only safe way there"},
		{cmd: "typecheck", desc: "tsc --noEmit"},
		{cmd: "gate [serve | file…]", desc: "typecheck + the WHOLE suite on a mirror of the tree — the gate to run from a worktree; a file narrows the test stage (chase one failure without rewriting the .next a running server serves from); `serve` leaves that mirror live on a free port with isolated state"},
		{cmd: "flutter <gate | checks | gen-models | shots | reload | restart | analyze | test | build …>", desc: "the Flutter client: `gate` runs scripts/flutter-gate.sh (analyze, test, integration, all three builds, every check-*.sh); `checks` runs just the check-*.sh stage; `gen-models` regenerates lib/api/models/ from the v2 schemas; `shots` re-renders the public site's screenshots from composed, scrubbed data; `reload`/`restart` hot-reload/hot-restart every running `show --dev` / `show --simulator` from any terminal; anything else passes through to the pinned SDK in flutter_client/"},
		{cmd: "build", desc: "production next build (what `start` serves)"},
		{cmd: "bundle", desc: "stage a self-contained host (pinned Node + prod build) into dist/host/"},
		{cmd: "package [--no-build] [--no-notarize]", desc: "macOS: dist/host → signed, notarized dist/StackBoard.dmg"},
		{cmd: "ios-release [--no-upload]", desc: "iOS: provision → signed .ipa → TestFlight (scripts/ios-release.sh, docs/ios-testflight.md)"},
	}},
}

var cmdArgsRe = regexp.MustCompile(`[<\[(]`)

// colorizeCmd: the command path in cyan, its args dimmed, so the verb stands out.
func (c *cli) colorizeCmd(cmd string) string {
	loc := cmdArgsRe.FindStringIndex(cmd)
	if loc == nil {
		return c.cyan(cmd)
	}
	return c.cyan(strings.TrimRight(cmd[:loc[0]], " \t")) + " " + c.dim(cmd[loc[0]:])
}

// buildHelp renders the help as an aligned two-column layout: descriptions start one gutter past the
// longest command that fits the cap, wrap to the terminal width (min(max(cols||80, 60), 100)) with a
// hanging indent, and a wider command prints alone with its description on the next line.
func (c *cli) buildHelp(off map[string]bool) string {
	on := func(id string) bool { return !off[id] }
	type row struct{ cmd, desc string }
	type sec struct {
		title string
		rows  []row
	}
	var sections []sec
	for _, s := range helpSections {
		var rows []row
		for _, e := range s.entries {
			if e.ext != "" && !on(e.ext) {
				continue
			}
			d := e.desc
			if e.descFn != nil {
				d = e.descFn(on)
			}
			rows = append(rows, row{e.cmd, d})
		}
		sections = append(sections, sec{s.title, rows})
	}
	cols := c.columns
	if cols == 0 {
		cols = 80
	}
	cols = min(max(cols, 60), 100)
	const indent, capW = 2, 34
	pad := strings.Repeat(" ", indent)
	gutter := 0
	for _, s := range sections {
		for _, r := range s.rows {
			if l := u16len(r.cmd); l <= capW && l > gutter {
				gutter = l
			}
		}
	}
	gutter = min(gutter, capW)
	descCol := indent + gutter + 2
	descWidth := cols - descCol

	out := []string{
		c.bold("stackboard") + " — drive the local StackBoard server",
		"",
		c.bold("USAGE"),
		pad + "stackboard <command> [args] [--json] [--url <u>]",
	}
	hang := strings.Repeat(" ", descCol)
	for _, s := range sections {
		out = append(out, "", c.bold(s.title))
		for _, r := range s.rows {
			lines := wrapText(r.desc, descWidth)
			if indent+u16len(r.cmd) < descCol {
				out = append(out, pad+c.colorizeCmd(r.cmd)+strings.Repeat(" ", descCol-indent-u16len(r.cmd))+lines[0])
			} else {
				out = append(out, pad+c.colorizeCmd(r.cmd), hang+lines[0])
			}
			for _, l := range lines[1:] {
				out = append(out, hang+l)
			}
		}
	}
	out = append(out, "", c.bold("ENV")+"  "+c.dim("STACKBOARD_URL (default http://localhost:8442) · NO_COLOR"))
	return strings.Join(out, "\n")
}
