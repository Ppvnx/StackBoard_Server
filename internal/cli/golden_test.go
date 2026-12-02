package cli

import (
	"bytes"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The TS goldens: each case below was run through the TypeScript CLI (cli/stackboard.mjs, executed
// read-only) against the same fake host, and its stdout, stderr and exit code recorded under
// testdata/ts/. The Go port must reproduce them byte for byte. Re-record with
//
//	go test ./internal/cli -run TestTSGoldens -update-ts=<TypeScript checkout>
//
// (Node from $NODE or PATH, LC_ALL=en_US.UTF-8 and TZ=UTC, so toLocaleString matches the Go side.)
var updateTS = flag.String("update-ts", "", "re-record testdata/ts from the TypeScript checkout at this path")

func TestMain(m *testing.M) {
	time.Local = time.UTC // localeString renders local time; the goldens were recorded in UTC
	os.Exit(m.Run())
}

type goldenCase struct {
	name string
	args []string
	env  map[string]string // added to the run's env (STACKBOARD_MANAGER_ID, …)
	off  []string          // extensions the host reports off
}

var goldenCases = []goldenCase{
	// help alone is Go's own wording now: the TypeScript host it was recorded from is gone, and its
	// lines described that host. Re-recording from a TS checkout would bring them back.
	{name: "help-jira-claude-off", args: []string{"--help"}, off: []string{"jira", "claude"}},
	{name: "token-list", args: []string{"token", "list"}},
	{name: "token-list-json", args: []string{"tokens", "--json"}},
	{name: "token-mint", args: []string{"token", "mint", "my", "phone"}},
	{name: "token-mint-json", args: []string{"token", "new", "--json"}},
	{name: "token-revoke", args: []string{"token", "revoke", "tk_1"}},
	{name: "token-revoke-usage", args: []string{"token", "rm"}},
	{name: "token-bogus", args: []string{"token", "frob"}},
	{name: "notifications-list", args: []string{"notifications"}},
	{name: "notifications-list-unread", args: []string{"n", "ls", "--unread", "--limit", "1"}},
	{name: "notifications-list-json", args: []string{"notifications", "list", "--json"}},
	{name: "notifications-list-limit0", args: []string{"notifications", "list", "--limit", "0"}},
	{name: "notifications-show", args: []string{"notifications", "show", "11"}},
	{name: "notifications-show-notask", args: []string{"notifications", "show", "12"}},
	{name: "notifications-show-json", args: []string{"notifications", "show", "11", "--json"}},
	{name: "notifications-show-missing", args: []string{"notifications", "show", "99"}},
	{name: "notifications-read", args: []string{"notifications", "read", "11"}},
	{name: "notifications-read-all-json", args: []string{"notifications", "read", "--all", "--json"}},
	{name: "notifications-read-usage", args: []string{"notifications", "read"}},
	{name: "notifications-resurface", args: []string{"notif", "unread", "12"}},
	{name: "notifications-bogus", args: []string{"notifications", "frob"}},
	{name: "task-list-all", args: []string{"task", "list", "--all"}},
	{name: "task-list-mine", args: []string{"task"}},
	{name: "task-list-jira-off", args: []string{"t", "ls"}, off: []string{"jira"}},
	{name: "task-list-column", args: []string{"task", "list", "--all", "--column", "done"}},
	{name: "task-list-column-bad", args: []string{"task", "list", "--col", "nope"}},
	{name: "task-list-column-bare", args: []string{"task", "list", "--column"}},
	{name: "task-list-done-since", args: []string{"task", "list", "--all", "--done-since", "3d"}},
	{name: "task-list-done-since-bad", args: []string{"task", "list", "--done-since=soon"}},
	{name: "task-list-limit", args: []string{"task", "list", "--all", "--limit", "2"}},
	{name: "task-list-json", args: []string{"task", "list", "--json", "--done-since", "1w"}},
	{name: "task-list-json-all", args: []string{"task", "list", "--all", "--json", "--column=in_progress"}},
	{name: "task-show", args: []string{"task", "show", "7"}},
	{name: "task-show-short", args: []string{"task", "9"}},
	{name: "task-show-json", args: []string{"task", "show", "7", "--json"}},
	{name: "task-show-missing", args: []string{"task", "show", "999"}},
	{name: "task-show-usage", args: []string{"task", "show"}},
	{name: "task-conversation", args: []string{"task", "conversation", "7"}},
	{name: "task-conversation-raw", args: []string{"task", "conv", "7", "--raw"}},
	{name: "task-conversation-json", args: []string{"task", "transcript", "7", "--run", "70", "--json"}},
	{name: "task-conversation-norun", args: []string{"task", "conversation", "9"}},
	{name: "task-pr", args: []string{"task", "pr", "7"}},
	{name: "task-pr-json", args: []string{"task", "pr", "7", "--json"}},
	{name: "task-ci", args: []string{"task", "ci", "7"}},
	{name: "task-ci-json", args: []string{"task", "ci", "7", "--json"}},
	{name: "task-create", args: []string{"task", "create", "Hello", "world", "--repo", "/tmp/repo", "--worktree", "--start"}},
	{name: "task-create-root", args: []string{"task", "new", "Hello", "--repo=/tmp/repo"}},
	{name: "task-create-json", args: []string{"task", "create", "Hello", "--json"}},
	{name: "task-create-start-norepo", args: []string{"task", "create", "Hello", "--start"}},
	{name: "task-create-usage", args: []string{"task", "create"}},
	{name: "task-status-show-json", args: []string{"task", "status", "7", "--json"}},
	{name: "task-status-done", args: []string{"task", "status", "7", "done"}},
	{name: "task-status-bogus", args: []string{"task", "move", "7", "bogus"}},
	{name: "task-status-blocked", args: []string{"task", "status", "7", "blocked", "waiting", "on", "review"}, env: map[string]string{"STACKBOARD_MANAGER_ID": "5"}},
	{name: "task-status-plain", args: []string{"task", "status", "7", "pending_done"}},
	{name: "task-inject", args: []string{"task", "inject", "7", "hello", "there"}},
	{name: "task-inject-json", args: []string{"task", "inject", "7", "hi", "--inject-only", "--json"}},
	{name: "task-inject-empty", args: []string{"task", "inject", "7"}},
	{name: "task-decision-list", args: []string{"task", "decision", "7"}},
	{name: "task-decision-list-json", args: []string{"task", "dec", "7", "--json"}},
	{name: "task-decision", args: []string{"task", "decision", "7", "did", "it", "--notif", "11"}},
	{name: "task-decision-json", args: []string{"task", "decision", "7", "did", "it", "--json"}},
	{name: "task-answer-show", args: []string{"task", "answer", "7"}},
	{name: "task-answer-show-json", args: []string{"task", "ans", "7", "--json"}},
	{name: "task-answer-range", args: []string{"task", "answer", "7", "9"}},
	{name: "task-answer-other-needs-text", args: []string{"task", "answer", "7", "4"}},
	{name: "task-answer-text-not-other", args: []string{"task", "answer", "7", "2", "--text", "Crab"}},
	{name: "task-answer-two-picks", args: []string{"task", "answer", "7", "1,2"}},
	{name: "task-answer-pick", args: []string{"task", "answer", "7", "2"}},
	{name: "task-answer-other", args: []string{"task", "answer", "7", "--text", "Crab", "--json"}},
	{name: "task-bogus", args: []string{"task", "frob", "7"}},
	{name: "unknown-command", args: []string{"frobnicate"}},
}

// goldenText is what a case is compared on: stdout, stderr and the exit code.
func goldenText(stdout, stderr string, code int) string {
	return stdout + "--- stderr ---\n" + stderr + "--- exit " + itoa(code) + "\n"
}

// What legitimately differs between the recording and the replay: the fake host's port (the CLI
// prints its base URL in places), and the absolute times the fixture derives from "now" — unix
// seconds in --json, and toLocaleString. TestLocaleString pins the date format itself.
var (
	portRe = regexp.MustCompile(`127\.0\.0\.1:\d+`)
	secsRe = regexp.MustCompile(`\b1\d{9}\b`)
	dateRe = regexp.MustCompile(`\b\d{1,2}/\d{1,2}/\d{4}, \d{1,2}:\d{2}:\d{2} [AP]M\b`)
)

func normalizeGolden(s string) string {
	s = portRe.ReplaceAllString(s, "127.0.0.1:PORT")
	s = secsRe.ReplaceAllString(s, "<secs>")
	return dateRe.ReplaceAllString(s, "<date>")
}

func runGo(t *testing.T, base string, args []string, env map[string]string) (string, string, int) {
	t.Helper()
	var out, errw bytes.Buffer
	c := newCLI(append(args, "--url", base), strings.NewReader(""), &out, &errw, func(k string) string { return env[k] })
	code := c.run()
	return out.String(), errw.String(), code
}

func runTS(t *testing.T, checkout, base string, args []string, env map[string]string) (string, string, int) {
	t.Helper()
	node := os.Getenv("NODE")
	if node == "" {
		node = "node"
	}
	cmd := exec.Command(node, append([]string{filepath.Join(checkout, "cli", "stackboard.mjs")}, append(args, "--url", base)...)...)
	cmd.Env = append(withoutEnv(os.Environ(), []string{"STACKBOARD_URL", "STACKBOARD_MANAGER_ID", "STACKBOARD_INJECT_ONLY", "NO_COLOR", "LC_ALL", "TZ"}),
		"NO_COLOR=1", "LC_ALL=en_US.UTF-8", "TZ=UTC")
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var out, errw bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errw
	err := cmd.Run()
	code := 0
	if err != nil {
		code = cmd.ProcessState.ExitCode()
	}
	return out.String(), errw.String(), code
}

func TestTSGoldens(t *testing.T) {
	dir := filepath.Join("testdata", "ts")
	for _, gc := range goldenCases {
		t.Run(gc.name, func(t *testing.T) {
			host := newFakeHost(t, gc.off...)
			file := filepath.Join(dir, gc.name+".txt")
			if *updateTS != "" {
				so, se, code := runTS(t, *updateTS, host.URL, gc.args, gc.env)
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(normalizeGolden(goldenText(so, se, code))), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(file)
			if err != nil {
				t.Fatalf("no golden %s — record it with -update-ts=<TypeScript checkout>", file)
			}
			so, se, code := runGo(t, host.URL, gc.args, gc.env)
			if got := normalizeGolden(goldenText(so, se, code)); got != string(want) {
				t.Errorf("stackboard %s drifted from the TypeScript CLI\n--- got ---\n%s\n--- want ---\n%s", strings.Join(gc.args, " "), got, want)
			}
		})
	}
}

// The --help golden conformance/cli-v2 pins, in-process: no host (a closed port) reads every
// extension as on, and a pipe is 80 columns.
func TestHelpMatchesConformanceGolden(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("..", "..", "conformance", "cli-v2", "golden", "help.txt"))
	if err != nil {
		t.Skip("no conformance golden here:", err)
	}
	so, se, code := runGo(t, "http://127.0.0.1:9", []string{"--help"}, nil)
	if code != 0 || se != "" {
		t.Fatalf("help exited %d: %s", code, se)
	}
	if strings.TrimRight(so, "\n")+"\n" != string(want) {
		t.Errorf("help drifted from conformance/cli-v2/golden/help.txt:\n%s", so)
	}
	for _, hidden := range []string{"serve", "pty-daemon", "https-proxy", "hook ", "mcp", "version"} {
		if regexp.MustCompile(`(?m)^  ` + regexp.QuoteMeta(hidden)).MatchString(so) {
			t.Errorf("help lists the hidden subcommand %q", hidden)
		}
	}
}

// What a Manager session sends: its id on every api() call (never on the soft ones), and
// STACKBOARD_INJECT_ONLY turns a queue into an unsent paste.
func TestManagerHeaderAndInjectOnly(t *testing.T) {
	host := newFakeHost(t)
	env := map[string]string{"STACKBOARD_MANAGER_ID": "77", "STACKBOARD_INJECT_ONLY": "1"}
	if _, se, code := runGo(t, host.URL, []string{"task", "inject", "7", "hi"}, env); code != 0 {
		t.Fatalf("inject failed: %s", se)
	}
	reqs := host.requests()
	if len(reqs) != 1 || !strings.HasPrefix(reqs[0], "POST /api/v2/tasks/7/queue ") || host.mgrs[0] != "77" {
		t.Fatalf("requests = %v, manager headers = %v", reqs, host.mgrs)
	}
	if !strings.Contains(reqs[0], `"inject_only":true`) {
		t.Errorf("STACKBOARD_INJECT_ONLY did not set inject_only: %s", reqs[0])
	}
	// The soft calls (setup's verify steps) never carry it.
	c := newCLI([]string{"--url", host.URL}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, func(k string) string { return env[k] })
	c.apiSoft("GET", "/api/v2/settings", nil)
	if m := host.mgrs[len(host.mgrs)-1]; m != "" {
		t.Errorf("apiSoft sent the Manager header %q", m)
	}
}

// Inside a task's, an aux pane's or a chat's PTY, every api() call says it is an agent session, so the
// host keeps `blocked` for the user (#4820); a plain terminal and the soft calls never do.
func TestSessionHeader(t *testing.T) {
	for _, k := range []string{"", "STACKBOARD_RUN_ID", "STACKBOARD_AUX_ID", "STACKBOARD_CHAT_ID"} {
		host := newFakeHost(t)
		env := map[string]string{}
		if k != "" {
			env[k] = "12"
		}
		if _, se, code := runGo(t, host.URL, []string{"task", "status", "7", "pending_done"}, env); code != 0 {
			t.Fatalf("%s: %s", k, se)
		}
		want := "1"
		if k == "" {
			want = ""
		}
		if got := host.sess[len(host.sess)-1]; got != want {
			t.Errorf("%q: x-stackboard-session = %q, want %q", k, got, want)
		}
		c := newCLI([]string{"--url", host.URL}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, func(n string) string { return env[n] })
		c.apiSoft("GET", "/api/v2/settings", nil)
		if got := host.sess[len(host.sess)-1]; got != "" {
			t.Errorf("%q: apiSoft sent x-stackboard-session %q", k, got)
		}
	}
}

// The selector is driven with timed keystrokes: a single-select pick is its digit then the Submit
// Enter; "Other" is its digit, the text, Enter, then the Submit Enter.
func TestAnswerKeystrokes(t *testing.T) {
	host := newFakeHost(t)
	feedback := func() []string {
		var out []string
		for _, r := range host.requests() {
			if strings.HasPrefix(r, "POST /api/runs/70/feedback ") {
				out = append(out, strings.TrimPrefix(r, "POST /api/runs/70/feedback "))
			}
		}
		return out
	}
	if _, se, code := runGo(t, host.URL, []string{"task", "answer", "7", "2"}, nil); code != 0 {
		t.Fatal(se)
	}
	if got := strings.Join(feedback(), " "); got != `{"data":"2"} {"data":"\r"}` {
		t.Errorf("single pick sent %s", got)
	}
	host = newFakeHost(t)
	if _, se, code := runGo(t, host.URL, []string{"task", "answer", "7", "--text", "Crab"}, nil); code != 0 {
		t.Fatal(se)
	}
	if got := strings.Join(feedback(), " "); got != `{"data":"4"} {"data":"Crab"} {"data":"\r"} {"data":"\r"}` {
		t.Errorf("other sent %s", got)
	}
}
