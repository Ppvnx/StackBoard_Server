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
	{"TRIAGE", []helpEntry{
		{cmd: "triage [list]", desc: "the Action Items rows BBot has not triaged, and whether a proposal waits for the user"},
		{cmd: "triage show <ref>", desc: "one row: its context, the usual moves as command lines, earlier proposals on it"},
		{cmd: "triage propose <ref>", desc: `propose what to do — JSON on stdin: {"summary", "reason", "commands": [["task","inject","42","…"], ["api","POST","/api/v2/…",{…}]]}`},
		{cmd: "triage pass <ref> <why…>", desc: "leave the row to the user, saying why"},
		{cmd: "api <METHOD> <path> [json] [--stdin]", desc: "call any host route — everything the app does is one — and print the answer"},
	}},
	{"WORKFLOW", []helpEntry{
		{cmd: "workflow [--unread] [--latest]", desc: "guided: notification → task → inject"},
	}},
	{"SERVER", []helpEntry{
		{cmd: "show [--dev] [--debug] [--simulator]", desc: "open the desktop client. With a client checkout (the one you stand in, $STACKBOARD_CLIENT, or StackBoard_Client beside this server) that repo builds it from source first — always the current code (macOS; --debug = faster build; --dev = attached `flutter run` with hot-reload; --simulator = that loop on the booted iOS simulator); without one, the installed app. The app adopts a running host or starts its own"},
		{cmd: "start [--dev] [--https] [--build]", desc: "start in the background (no-op if up). default: prod, go-building a checkout first when its binary is missing or older than git HEAD; --dev = dev mode, never builds; --https = TLS proxy on :8443; --build = force rebuild"},
		{cmd: "logs [--no-follow] [--tail N]", desc: "tail the latest server log (follows by default; Ctrl-C to stop)"},
		{cmd: "stop", desc: "stop the server + HTTPS proxy (PTY daemon keeps task sessions alive)"},
		{cmd: "restart [--dev] [--https] [--build]", desc: "bounce the running server (or start it if down), go-building first when git HEAD moved while the old one serves; --dev stops and restarts in dev mode; --https also starts the TLS proxy; --build = force rebuild"},
		{cmd: "rebuild [--https]", desc: "rebuild the host from the checkout it was staged from (bundle.json `source`) and restart it — the menu bar's Rebuild host; a checkout host = `restart --build`"},
		{cmd: "install", desc: "go build the host (in a checkout), then the icon splitter's Python deps; inside a client checkout, that repo's toolchain instead: an installed Xcode selected (sudo) and the pinned Flutter SDK in ~/flutter"},
		{cmd: "update [tag] [--no-show]", desc: "git pull --ff-only, go build + restart the server, then (macOS/Windows, not --dev or --no-show) open the desktop client; an installed app (macOS) re-runs the latest release's installer, or installs release <tag> (a rollback)"},
		{cmd: "setup", desc: "guided onboarding: a preset, your API key, the agent harnesses, identity + repo, then each token (how to get it + live verify)"},
	}},
	{"DEV", []helpEntry{
		{cmd: "test [pkg…]", desc: "go test (no package = ./...); inside a card worktree it runs the mirrored gate instead, which is the only safe way there; inside a client checkout, that repo's node checks"},
		{cmd: "typecheck", desc: "go vet ./..."},
		{cmd: "gate [file…]", desc: "go vet (this OS + Windows), go test and the conformance suite (a file narrows it) — on a mirror of the tree inside a card worktree, the gate to run from one"},
		{cmd: "flutter <gate | checks | gen-models | shots | reload | restart | analyze | test | build …>", desc: "the Flutter client, in a client checkout (as show finds one): `gate` runs scripts/flutter-gate.sh (analyze, test, integration, all three builds, every check-*.sh); `checks` runs just the check-*.sh stage; `gen-models` regenerates lib/api/models/ from the v2 schemas; `shots` re-renders the public site's screenshots from composed, scrubbed data; `reload`/`restart` hot-reload/hot-restart every running `show --dev` / `show --simulator` from any terminal; anything else passes through to the pinned SDK in flutter_client/"},
		{cmd: "build", desc: "go build this checkout's binary (what `start` serves)"},
		{cmd: "bundle", desc: "stage a self-contained host into dist/host/: the binary, its hook scripts, the CLI's installer and launchers, bundle.json (--os/--arch cross-build)"},
		{cmd: "package [--no-build] [--no-notarize]", desc: "macOS, in a client checkout: the client + dist/host → signed, notarized dist/StackBoard.dmg"},
		{cmd: "ios-release [--no-upload]", desc: "iOS, in a client checkout: provision → signed .ipa → TestFlight (its scripts/ios-release.sh)"},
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
	out = append(out, "", c.bold("ENV")+"  "+c.dim("STACKBOARD_URL (default http://localhost:8442) · STACKBOARD_CLIENT · NO_COLOR"))
	return strings.Join(out, "\n")
}
