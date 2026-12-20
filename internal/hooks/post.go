package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// PRActions is internal/prclassify as the hooks need it (its package-level funcs drop straight in). One table decides the PreToolUse deny,
// the host-down deny and the PostToolUse attach, so a command cannot be a write in one place and a
// read in another. A nil *PRActions decides nothing locally.
type PRActions struct {
	// BashAction is prBashAction: the PR action a shell command performs ("create", "merge", …), or
	// "" for a command that mutates no pull request (reads included).
	BashAction func(command string) string
	// Attach is prActionAttach: "owned" (a write to the PR owns it) or "tracked".
	Attach func(action string) string
	// HostDownDenyReason is prHostDownDenyReason: the deny text when the host cannot record the PR.
	HostDownDenyReason func(action string) string
}

var (
	envRef       = regexp.MustCompile(`\$([A-Za-z_][A-Za-z0-9_]*)`)
	preToolUseRe = regexp.MustCompile(`/agent-hooks/PreToolUse\b`)
)

// postTimeout is curl's --max-time 10.
const postTimeout = 10 * time.Second

// Post is `stackboard hook post <url template> [--retry-refused]` — hooks/post-hook.mjs: the exec-form
// report hook. It drains the payload from stdin, POSTs it to the template with `$VAR`s expanded from
// env, and relays a PreToolUse deny or a PreCompact block (and nothing else: a PreCompact's stdout
// becomes the compaction's instructions). The exit code is always 0 — a hook never fails a turn —
// with ONE exception to failing open: a PreToolUse Bash command that would mutate a pull request is
// denied locally when the host is unreachable or answers without a verdict, so no PR is opened that
// no task records. pr nil degrades to report-only.
//
// `--retry-refused` is the task Stop's retry: re-POST once a second, up to 30 more times, while the
// host REFUSES the connection (a bounce). Refused means it never saw the request, so a retry cannot
// run the judge twice; a timeout never retries.
func Post(args []string, stdin io.Reader, stdout io.Writer, getenv func(string) string, pr *PRActions) int {
	if len(args) == 0 {
		return 0
	}
	retry := len(args) > 1 && args[1] == "--retry-refused"
	url := envRef.ReplaceAllStringFunc(args[0], func(m string) string { return getenv(m[1:]) })
	var body []byte
	if stdin != nil {
		body, _ = io.ReadAll(stdin) // drained to EOF: a non-blocking read posted empty bodies under load
	}
	denyIfPRWrite := func() {
		if pr == nil || pr.BashAction == nil || pr.HostDownDenyReason == nil || !preToolUseRe.MatchString(url) {
			return
		}
		var p struct {
			ToolName  string `json:"tool_name"`
			ToolInput struct {
				Command any `json:"command"`
			} `json:"tool_input"`
		}
		if json.Unmarshal(body, &p) != nil || p.ToolName != "Bash" {
			return
		}
		cmd, _ := p.ToolInput.Command.(string)
		if action := pr.BashAction(cmd); action != "" {
			_, _ = stdout.Write(denyJSON(pr.HostDownDenyReason(action)))
		}
	}
	client := &http.Client{Timeout: postTimeout}
	var res *http.Response
	for n := 0; ; n++ {
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			denyIfPRWrite()
			return 0
		}
		req.Header.Set("content-type", "application/json")
		res, err = client.Do(req)
		if err == nil {
			break
		}
		if !retry || n >= 30 || !errors.Is(err, syscall.ECONNREFUSED) {
			denyIfPRWrite() // unreachable: restarting, not yet listening, or the socket died mid-flight
			return 0
		}
		time.Sleep(time.Second)
	}
	reply, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	switch {
	case err != nil:
		denyIfPRWrite()
	case bytes.Contains(reply, []byte("hookSpecificOutput")) || bytes.Contains(reply, []byte(`"decision":"block"`)):
		_, _ = stdout.Write(reply)
	case res.StatusCode < 200 || res.StatusCode > 299:
		denyIfPRWrite() // the host answered, but not with a verdict
	}
	return 0
}

// RunCLI is `stackboard hook …`: `post <url template> [--retry-refused]` (what the generated settings'
// exec form runs), `statusline` (the exec-form statusline), `agy <Event> [tool]` (agy's hooks.json),
// `cursor <event> [flags]` (cursor-agent's .cursor/hooks.json), `grok <Event>` (Grok Build's
// .grok/hooks/stackboard.json), `pr-deny` (pi's extension: the host-down deny for the bash command on stdin, or nothing), or
// `<Event>` — shorthand for the task report of that event.
func RunCLI(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string, pr *PRActions) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: stackboard hook post <url template> [--retry-refused] | statusline | agy <Event> [tool] | cursor <event> [flags] | grok <Event> | pr-deny | <Event>")
		return 2
	}
	switch args[0] {
	case "post":
		return Post(args[1:], stdin, stdout, getenv, pr)
	case "statusline":
		return Statusline(stdin, stdout, getenv)
	case "agy":
		return Agy(args[1:], stdin, stdout, getenv, pr)
	case "cursor":
		return Cursor(args[1:], stdin, stdout, getenv, pr)
	case "grok":
		return Grok(args[1:], stdin, stdout, getenv, pr)
	case "pr-deny":
		if stdin != nil && pr != nil && pr.BashAction != nil && pr.HostDownDenyReason != nil {
			b, _ := io.ReadAll(stdin)
			if action := pr.BashAction(string(b)); action != "" {
				_, _ = io.WriteString(stdout, pr.HostDownDenyReason(action))
			}
		}
		return 0
	}
	if strings.ContainsAny(args[0], "/?$ ") {
		fmt.Fprintf(stderr, "stackboard hook: %q is not an event name\n", args[0])
		return 2
	}
	tmpl := "$HOOK_BASE_URL/api/agent-hooks/" + args[0] + "?run=$STACKBOARD_RUN_ID"
	return Post(append([]string{tmpl}, args[1:]...), stdin, stdout, getenv, pr)
}
