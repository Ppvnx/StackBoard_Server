// Package cli is the `stackboard` command line: it drives the local StackBoard host over HTTP — every
// call on /api/v2 except the three terminal-transport routes (/api/events/stream, GET
// /api/runs/{id}/buffer, POST /api/runs/{id}/feedback) — and never touches SQLite. It is the port of
// cli/stackboard.mjs, verb for verb and byte for byte: the Manager pool triages the notification hub
// through it, so its output (pinned by conformance/cli-v2's goldens) is an interface, not decoration.
//
// Base URL: --url <u>, else $STACKBOARD_URL, else http://localhost:8442.
package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bundle"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// valueFlags take the next token as their value (unless it is itself a --flag).
var valueFlags = map[string]bool{
	"url": true, "limit": true, "run": true, "tail": true, "pick": true, "text": true, "notif": true,
	"column": true, "col": true, "done-since": true, "repo": true,
}

// parseArgs: positionals, and --flags (--k v, --k=v, bare --k = true; -h/--help). --text may repeat —
// one free-text answer per question on a multi-question form — so its repeats collect into a
// []string; every other flag is last-wins.
func parseArgs(argv []string) ([]string, map[string]any) {
	var positional []string
	flags := map[string]any{}
	assign := func(k string, v any) {
		if prev, ok := flags[k]; ok && k == "text" {
			s, _ := v.(string)
			switch p := prev.(type) {
			case []string:
				flags[k] = append(p, s)
			case string:
				flags[k] = []string{p, s}
			default:
				flags[k] = v
			}
			return
		}
		flags[k] = v
	}
	for i := 0; i < len(argv); i++ {
		tok := argv[i]
		switch {
		case tok == "-h" || tok == "--help":
			flags["help"] = true
		case strings.HasPrefix(tok, "--"):
			if k, v, ok := strings.Cut(tok[2:], "="); ok {
				assign(k, v)
			} else if valueFlags[k] && i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "--") {
				i++
				assign(k, argv[i])
			} else {
				flags[k] = true
			}
		default:
			positional = append(positional, tok)
		}
	}
	return positional, flags
}

// exit unwinds a command to Run with an exit code (process.exit / fail()).
type exit struct{ code int }

type cli struct {
	argv       []string // raw, past the program name
	positional []string
	flags      map[string]any
	base       string
	jsonOut    bool
	color      bool
	columns    int // the terminal's width, 0 when stdout is not one

	out, errw io.Writer
	in        *bufio.Reader
	env       func(string) string
	http      *http.Client

	rootDir string // "" = paths.Root(); tests point it at a fake tree

	settingsMemo any
	offMemo      map[string]bool
	exitHooks    []func(code int) // run on the way out, in order (the bounce log's trailer)

	// httpsProxyWasUp is set by stop when it ends a TLS proxy, and read by start in the SAME process:
	// a bounce puts back what it took down (Slack's OAuth redirect is pinned to https://localhost:8443).
	httpsProxyWasUp bool
}

// Main runs the CLI on this process's argv and stdio and returns the exit code.
func Main(args []string) int {
	c := newCLI(args, os.Stdin, os.Stdout, os.Stderr, os.Getenv)
	if isTerminal(os.Stdout) {
		c.color = os.Getenv("NO_COLOR") == ""
		c.columns = terminalColumns(os.Stdout)
	}
	return c.run()
}

func newCLI(args []string, stdin io.Reader, stdout, stderr io.Writer, env func(string) string) *cli {
	positional, flags := parseArgs(args)
	base := env("STACKBOARD_URL")
	if u, ok := flags["url"]; ok && truthy(u) {
		base = jsStr(u)
	}
	if base == "" {
		base = "http://localhost:8442"
	}
	return &cli{
		argv: args, positional: positional, flags: flags,
		base:    strings.TrimRight(base, "/"),
		jsonOut: truthy(flags["json"]),
		out:     stdout, errw: stderr, in: bufio.NewReader(stdin), env: env,
		http: &http.Client{},
	}
}

func (c *cli) run() (code int) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(exit); ok {
				code = e.code
			} else { // main().catch((e) => fail(e.message)): a reply of an unexpected shape, say
				c.logErr(c.red("error: ") + fmt.Sprint(r))
				code = 1
			}
		}
		for _, h := range c.exitHooks {
			h(code)
		}
	}()
	c.main()
	return 0
}

// ── output ────────────────────────────────────────────────────────────────

func (c *cli) paint(code string) func(any) string {
	return func(s any) string {
		if c.color {
			return "\x1b[" + code + "m" + jsStr(s) + "\x1b[0m"
		}
		return jsStr(s)
	}
}

func (c *cli) dim(s any) string     { return c.paint("2")(s) }
func (c *cli) bold(s any) string    { return c.paint("1")(s) }
func (c *cli) red(s any) string     { return c.paint("31")(s) }
func (c *cli) green(s any) string   { return c.paint("32")(s) }
func (c *cli) yellow(s any) string  { return c.paint("33")(s) }
func (c *cli) cyan(s any) string    { return c.paint("36")(s) }
func (c *cli) magenta(s any) string { return c.paint("35")(s) }

// log is console.log.
func (c *cli) log(a ...string) { fmt.Fprintln(c.out, strings.Join(a, " ")) }

// write is process.stdout.write.
func (c *cli) write(s string) { _, _ = io.WriteString(c.out, s) }

// logErr is console.error.
func (c *cli) logErr(s string) { fmt.Fprintln(c.errw, s) }

func (c *cli) printJSON(v any) { c.log(stringify(v, true)) }

// fail prints "error: msg" to stderr and exits 1.
func (c *cli) fail(msg string) {
	c.logErr(c.red("error: ") + msg)
	panic(exit{1})
}

func (c *cli) exitWith(code int) { panic(exit{code}) }

func (c *cli) flag(k string) any { return c.flags[k] }
func (c *cli) on(k string) bool  { return truthy(c.flags[k]) }

// flagStr is a value flag's string ("" when absent or given bare).
func (c *cli) flagStr(k string) (string, bool) {
	s, ok := c.flags[k].(string)
	return s, ok
}

func sleep(d time.Duration) { time.Sleep(d) }

// ── dispatch ──────────────────────────────────────────────────────────────

func (c *cli) main() {
	var cmd, sub string
	var rest []string
	if len(c.positional) > 0 {
		cmd = c.positional[0]
	}
	if len(c.positional) > 1 {
		sub = c.positional[1]
		rest = c.positional[2:]
	}
	at := func(i int) string {
		if i < len(rest) {
			return rest[i]
		}
		return ""
	}
	from := func(i int) []string {
		if i < len(rest) {
			return rest[i:]
		}
		return nil
	}

	c.triageGuard(cmd, sub, rest)

	// The client's verbs go to a client checkout's own CLI — ahead of --help, which is theirs too
	// (`flutter analyze --help`). show, always: it builds the current code there. test and install
	// only from inside one: elsewhere they are this repo's.
	switch cmd {
	case "show", "open", "flutter", "fl", "package", "ios-release":
		if client := c.clientCheckout(); client != "" {
			c.handToClient(client)
			return
		}
	case "test", "install", "i":
		if isClientCheckout(gitToplevel()) {
			c.handToClient(c.clientCheckout())
			return
		}
	}

	if c.on("help") || cmd == "" || cmd == "help" {
		c.log(c.buildHelp(c.offExtensions()))
		return
	}

	switch cmd {
	case "token", "tokens":
		c.cmdToken(sub, rest)
	case "notifications", "notif", "n":
		action := sub
		if action == "" {
			action = "list"
		}
		switch action {
		case "list", "ls":
			c.cmdNotificationsList()
		case "watch":
			c.cmdNotificationsWatch()
		case "show":
			c.cmdNotificationsShow(at(0))
		case "read":
			c.cmdNotificationsRead(at(0))
		case "resurface", "unread":
			c.cmdNotificationsResurface(at(0))
		default:
			c.fail("unknown notifications action: " + action)
		}
	case "task", "t":
		switch {
		case sub == "" || sub == "list" || sub == "ls":
			c.cmdTaskList()
		case digitsRe.MatchString(sub):
			c.cmdTaskShow(sub)
		case sub == "create" || sub == "new":
			c.cmdTaskCreate(rest)
		case sub == "show":
			c.cmdTaskShow(at(0))
		case sub == "conversation" || sub == "conv" || sub == "transcript":
			c.cmdTaskConversation(at(0))
		case sub == "pr":
			c.cmdTaskPr(at(0))
		case sub == "ci":
			c.cmdTaskCi(at(0))
		case sub == "status" || sub == "move":
			c.cmdTaskStatus(at(0), at(1), from(2))
		case sub == "inject":
			c.cmdTaskInject(at(0), from(1))
		case sub == "answer" || sub == "ans":
			c.cmdTaskAnswer(at(0), from(1))
		case sub == "decision" || sub == "dec":
			c.cmdTaskDecision(at(0), from(1))
		default:
			c.fail("unknown task action: " + sub + " — try: create list show conversation pr ci status inject answer decision")
		}
	case "triage":
		c.cmdTriage(sub, rest)
	case "api":
		c.cmdAPI(sub, at(0), from(1))
	case "workflow", "wf", "flow":
		c.cmdWorkflow()
	case "show", "open":
		c.cmdShow()
	case "start", "up":
		c.cmdStart()
	case "stop", "down":
		c.cmdStop()
	case "restart", "bounce":
		c.bouncing("restart", c.cmdRestart)
	case "rebuild":
		c.bouncing("rebuild", c.cmdRebuild)
	case "install", "i":
		c.cmdInstall()
	case "update", "upgrade":
		c.bouncing("update", func() { c.cmdUpdate(sub) })
	case "logs", "log":
		c.cmdLogs()
	case "setup", "config":
		c.cmdSetup()
	case "version": // the client's preflight; internal/bundle owns it (bundle.Verify runs it on a staged binary)
		c.exitWith(bundle.VersionMain(c.rawAfter(cmd), c.out, c.errw))
	case "test", "typecheck", "gate", "build":
		var args []string
		for _, a := range append([]string{sub}, rest...) {
			if a != "" {
				args = append(args, a)
			}
		}
		c.cmdDev(cmd, args)
	case "bundle":
		c.exitWith(bundle.Main(c.rawAfter(cmd), c.out, c.errw))
	case "package", "ios-release", "flutter", "fl":
		// Raw argv past the verb: these read their own flags (`--no-build`, `--no-notarize`, `-d macos`),
		// which the flag parser above would swallow.
		c.cmdDev(cmd, c.rawAfter(cmd))
	default:
		c.fail("unknown command: " + cmd + " — run `stackboard help`")
	}
}

var digitsRe = regexp.MustCompile(`^\d+$`)

// rawAfter is argv past the first occurrence of verb.
func (c *cli) rawAfter(verb string) []string {
	for i, a := range c.argv {
		if a == verb {
			return c.argv[i+1:]
		}
	}
	return c.argv
}

// root is the tree this binary runs from: what `start` serves, where logs resolve, what a bundle's
// rebuild reads bundle.json from.
func (c *cli) root() string {
	if c.rootDir != "" {
		return c.rootDir
	}
	return paths.Root()
}

// ctx is a background context (the CLI has no request scope).
func ctx() context.Context { return context.Background() }
