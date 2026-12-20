package hooks

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// cursorMcpPrefix is how cursor-agent names a server of the run's plugin (harness/cursor.Plugin):
// `plugin-<plugin dir>-<server id>`.
const cursorMcpPrefix = "plugin-stackboard-"

// cursorContextMax is cursor-agent's cap on a hook's additional_context (it refuses a longer one).
const cursorContextMax = 10_000

// Cursor is `stackboard hook cursor <event> [flags]` — the lifecycle hook the Cursor Agent CLI runs
// (.cursor/hooks.json, harness/cursor): Cursor's events mapped onto the Claude-shaped hook routes.
//
//   - sessionStart: report SessionStart (unless no-report); hand back $STACKBOARD_CURSOR_PROMPT as
//     additional_context — inline when it fits Cursor's 10k cap, else as a pointer to the file
//   - beforeSubmitPrompt: report UserPromptSubmit
//   - preToolUse: a Shell call as Claude's Bash (unless no-bash), an MCP call as mcp__<server>__<tool>,
//     for the outbound guard's verdict and the document gate; anything else is not reported. With no
//     verdict, a PR write is denied locally (pr)
//   - postToolUse: a Shell call's output as Bash's tool_response (PR/CI URLs)
//   - stop: Stop, or StopFailure when the turn ended on an error (unless no-failure); a user abort
//     reports nothing, as Claude's Esc fires no Stop. A blocking reply becomes the followup_message
//   - sessionEnd, preCompact: reported as they are
//
// Every event with a model reports it, and the stop's input tokens as the context (debounced). Without
// $STACKBOARD_RUN_ID this is not a StackBoard session — the user's own cursor-agent in a checkout
// StackBoard configured — and it answers {} and reports nothing. Always exits 0.
func Cursor(args []string, stdin io.Reader, stdout io.Writer, getenv func(string) string, pr *PRActions) int {
	event, flags := "", map[string]bool{}
	if len(args) > 0 {
		event = args[0]
		for _, f := range args[1:] {
			flags[f] = true
		}
	}
	base := strings.TrimRight(firstOf(getenv("HOOK_BASE_URL"), "http://localhost:8442"), "/")
	run := getenv("STACKBOARD_RUN_ID")
	hookURL := func(name string) string { return base + "/api/agent-hooks/" + name + "?run=" + url.QueryEscape(run) }

	var raw []byte
	if stdin != nil {
		raw, _ = io.ReadAll(stdin)
	}
	// Under Grok Build (GROK_HOOK_EVENT set) the session reports through `hook grok`: a .cursor/hooks.json
	// left in the worktree, which Grok can run too, must not report every event twice.
	if run == "" || strings.TrimSpace(string(raw)) == "null" || getenv("GROK_HOOK_EVENT") != "" {
		_, _ = io.WriteString(stdout, "{}")
		return 0
	}
	input, _ := settingsObj(raw)
	str := func(path ...string) string { s, _ := lookup(input, path...).(string); return s }

	// Cursor sends the workspace roots, not a cwd; the hook itself runs in the workspace.
	cwd := ""
	if ws, _ := lookup(input, "workspace_roots").([]any); len(ws) > 0 {
		cwd, _ = ws[0].(string)
	}
	if cwd == "" {
		cwd, _ = syscall.Getwd()
	}
	model := str("model")

	var reports sync.WaitGroup
	defer reports.Wait()
	if model != "" {
		reportOnce(&reports, "model", run, model, base+"/api/runs/model?run="+url.QueryEscape(run),
			settings.NewObj("cwd", cwd, "modelId", model, "modelName", model), 1500*time.Millisecond)
	}
	if tokens, ok := lookup(input, "input_tokens").(float64); ok && tokens > 0 && !math.IsInf(tokens, 0) {
		reportOnce(&reports, "ctx", run, jsNum(math.Floor(tokens/1000)), base+"/api/runs/context?run="+url.QueryEscape(run),
			settings.NewObj("cwd", cwd, "tokens", tokens), 1500*time.Millisecond)
	}

	// The Claude-shaped body: Cursor's own fields kept, Claude's names set over them.
	body := settings.Clone(input).(*settings.Obj).Set("cwd", cwd)
	post := func(name string, timeout time.Duration) (*http.Response, []byte, error) {
		c := &http.Client{Timeout: timeout}
		res, err := c.Post(hookURL(name), "application/json", bytes.NewReader(settings.Stringify(body, "")))
		if err != nil {
			return nil, nil, err
		}
		defer res.Body.Close()
		reply, err := io.ReadAll(res.Body)
		return res, reply, err
	}

	out := "{}"
	switch event {
	case "sessionStart":
		if !flags["no-report"] {
			body.Set("hook_event_name", "SessionStart").Set("source", "startup")
			_, _, _ = post("SessionStart", 3*time.Second)
		}
		if ctx := cursorPrompt(getenv("STACKBOARD_CURSOR_PROMPT")); ctx != "" {
			out = string(settings.Stringify(settings.NewObj("additional_context", ctx), ""))
		}
	case "beforeSubmitPrompt":
		body.Set("hook_event_name", "UserPromptSubmit")
		_, _, _ = post("UserPromptSubmit", 3*time.Second)
	case "preToolUse":
		name, ok := cursorToolShape(body, input)
		if !ok || (name == "Bash" && flags["no-bash"]) {
			break
		}
		body.Set("hook_event_name", "PreToolUse")
		reason, denied := "", false
		res, reply, err := post("PreToolUse", 5*time.Second)
		var data struct {
			Decision           any `json:"decision"`
			Reason             any `json:"reason"`
			HookSpecificOutput *struct {
				PermissionDecision       any `json:"permissionDecision"`
				PermissionDecisionReason any `json:"permissionDecisionReason"`
			} `json:"hookSpecificOutput"`
		}
		if err == nil && res.StatusCode/100 == 2 && json.Unmarshal(reply, &data) == nil {
			if h := data.HookSpecificOutput; h != nil && h.PermissionDecision == "deny" {
				r, _ := h.PermissionDecisionReason.(string)
				reason, denied = firstOf(r, "Operation blocked by policy."), true
			} else if data.Decision == "block" {
				r, _ := data.Reason.(string)
				reason, denied = firstOf(r, "Operation blocked by policy."), true
			}
		} else if name == "Bash" && pr != nil && pr.BashAction != nil && pr.HostDownDenyReason != nil {
			// No verdict (the host is down): a PR write must go through the `pr` MCP tool, which is
			// what attaches it to the task — everything else fails open.
			cmd, _ := lookup(body, "tool_input", "command").(string)
			if action := pr.BashAction(cmd); action != "" {
				reason, denied = pr.HostDownDenyReason(action), true
			}
		}
		if denied {
			// Allow is no answer at all ({}): an explicit allow would override Cursor's own approvals.
			out = string(settings.Stringify(settings.NewObj("permission", "deny", "user_message", reason, "agent_message", reason), ""))
		}
	case "postToolUse":
		name, ok := cursorToolShape(body, input)
		if !ok {
			break
		}
		// An MCP call's result: the documents a task changed are recorded off it (Claude's mcp__.*).
		if name != "Bash" {
			body.Set("hook_event_name", "PostToolUse").Set("tool_response", settings.NewObj("content", str("tool_output")))
			_, _, _ = post("PostToolUse", 4*time.Second)
			break
		}
		// Shell's tool_output is {"output", "exitCode"}; Claude's Bash response is {stdout}. A shell sent
		// to the background (is_background) answers {shell_id, pid} instead: Claude's background start.
		output := str("tool_output")
		var shell struct {
			Output   string          `json:"output"`
			ExitCode *float64        `json:"exitCode"`
			ShellID  json.RawMessage `json:"shell_id"`
			Pid      float64         `json:"pid"`
		}
		resp := settings.NewObj()
		if json.Unmarshal([]byte(output), &shell) == nil {
			output = shell.Output

			if id := strings.Trim(string(shell.ShellID), `"`); id != "" && id != "null" && id != "0" && shell.Pid > 0 {
				lookup(body, "tool_input").(*settings.Obj).Set("run_in_background", true)
				resp.Set("backgroundTaskId", "cursor-"+id).Set("pid", shell.Pid)
			}
		}
		resp.Set("content", output).Set("stdout", output)
		// Cursor reports a failed command too (Claude's PostToolUse does not): its exit code tells.
		if shell.ExitCode != nil {
			resp.Set("exit_code", *shell.ExitCode)
		}
		body.Set("hook_event_name", "PostToolUse").Set("tool_response", resp)
		_, _, _ = post("PostToolUse", 4*time.Second)
	case "stop":
		name := "Stop"
		switch str("status") {
		case "aborted":
			name = ""
		case "error":
			// ponytail: Cursor's stop carries no error text, so every failed turn is a retryable
			// server_error — a usage limit is not told apart.
			if name = "StopFailure"; flags["no-failure"] {
				name = ""
			}
			body.Set("error", "server_error").Set("error_details", "")
		}
		if name == "" {
			break
		}
		body.Set("hook_event_name", name)
		res, reply, err := post(name, 5*time.Second)
		var data struct {
			Decision any `json:"decision"`
			Reason   any `json:"reason"`
		}
		if err == nil && res.StatusCode/100 == 2 && json.Unmarshal(reply, &data) == nil && data.Decision == "block" {
			if r, _ := data.Reason.(string); strings.TrimSpace(r) != "" {
				out = string(settings.Stringify(settings.NewObj("followup_message", r), ""))
			}
		}
	case "sessionEnd":
		body.Set("hook_event_name", "SessionEnd").Set("reason", firstOf(str("reason"), "other"))
		_, _, _ = post("SessionEnd", 3*time.Second)
	case "preCompact":
		body.Set("hook_event_name", "PreCompact")
		_, _, _ = post("PreCompact", 3*time.Second)
	}
	_, _ = io.WriteString(stdout, out)
	return 0
}

// cursorToolShape renames a tool call in body the way Claude's hooks name it and reports that name:
// Shell is Bash ({command}); an MCP call is mcp__<server>__<tool>, a server of the run's plugin read
// back as its Settings → MCP id. false for any other tool — StackBoard only hooks those two.
func cursorToolShape(body, input *settings.Obj) (string, bool) {
	tool, _ := lookup(input, "tool_name").(string)
	switch {
	case tool == "Shell":
		cmd, _ := lookup(input, "tool_input", "command").(string)
		body.Set("tool_name", "Bash").Set("tool_input", settings.NewObj("command", cmd))
		return "Bash", true
	case strings.HasPrefix(tool, "MCP:"):
		server, _ := lookup(input, "mcp_server_name").(string)
		name := "mcp__" + strings.TrimPrefix(server, cursorMcpPrefix) + "__" + strings.TrimPrefix(tool, "MCP:")
		body.Set("tool_name", name)
		return name, true
	}
	return "", false
}

// cursorPrompt is the session's system prompt as sessionStart's additional_context: the file itself
// when it fits Cursor's cap, else an instruction to read it.
func cursorPrompt(path string) string {
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	text := strings.TrimSpace(string(b))
	if err != nil || text == "" {
		return ""
	}
	if len([]rune(text)) <= cursorContextMax {
		return text
	}
	return "Your StackBoard instructions for this session, and the conversation it continues, are in " + path +
		". Read that whole file before you do anything else, and follow it."
}
