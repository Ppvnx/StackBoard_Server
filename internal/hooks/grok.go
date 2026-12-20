package hooks

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/harness/cursor"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Grok is `stackboard hook grok <Event>` — a Claude-format hook of Grok Build, what `cursor-agent`
// runs since Cursor's switch (.grok/hooks/stackboard.json, harness/cursor). Grok fires Claude's events,
// reads Claude's replies and sends Claude's snake_case names beside its own camelCase ones; what it
// names its own way is mapped here, then reported as `hook post` reports Claude's (the PR-write deny
// when the host is down, the Stop's retry, the deny or block relayed):
//
//   - a tool call: its shell (Shell, run_terminal_command) is Bash, its result Bash's {stdout,
//     exit_code}; its question tool (AskQuestion, ask_user_question) is AskUserQuestion in Claude's
//     shape; an MCP tool `server__tool` is mcp__server__tool. Any other tool is not reported.
//   - Stop's backgroundTasks is Claude's background_tasks; the observe-only Stop Grok also fires at
//     session end (reason other than end_turn) is no turn and is dropped
//   - StopCancelled (an interrupt, a declined permission) is an aborted Stop: idle, no judge, no ping
//   - SessionStart's source new / load is Claude's startup / resume
//   - SubagentStart / SubagentStop carry Claude's agent_id, agent_type and the subagent's session log
//   - a /compact that reaches UserPromptSubmit is no prompt of the user's: dropped
//   - a subagent's own prompt, turn end or session end (subagentType set) is not the session's: dropped
//
// Every event with a modelId reports it, and its context (a turn's end: from the session log), as the
// statusline does for Claude. Without $STACKBOARD_RUN_ID it is not a StackBoard session and reports
// nothing. Always exits 0.
func Grok(args []string, stdin io.Reader, stdout io.Writer, getenv func(string) string, pr *PRActions) int {
	if len(args) == 0 || stdin == nil {
		return 0
	}
	event, run := args[0], getenv("STACKBOARD_RUN_ID")
	raw, _ := io.ReadAll(stdin)
	in, ok := settingsObj(raw)
	if run == "" || !ok {
		return 0
	}
	str := func(k string) string { s, _ := in.Get(k).(string); return s }
	body := settings.Clone(in).(*settings.Obj)
	route := event
	sub := str("subagentType") != "" || str("agent_type") != ""
	switch event {
	case "Stop":
		if r := str("reason"); r != "" && r != "end_turn" {
			return 0
		}
		if bg, ok := in.Get("backgroundTasks").([]any); ok && !in.Has("background_tasks") {
			body.Set("background_tasks", bg)
		}
	case "StopCancelled":
		route = "Stop"
		body.Set("hook_event_name", "Stop").Set("aborted", true)
	case "SessionStart":
		if s, ok := map[string]string{"new": "startup", "load": "resume"}[str("source")]; ok {
			body.Set("source", s)
		}
	case "SubagentStart", "SubagentStop":
		body.Set("agent_id", firstOf(str("agent_id"), str("subagentId"))).Set("agent_type", firstOf(str("agent_type"), str("subagentType")))
		// The subagent's own session log: its child session's, or — SubagentStop fires IN the subagent —
		// the one its transcript_path is in.
		if str("agent_transcript_path") == "" {
			path := cursor.GrokUpdates("", firstOf(str("childSessionId"), str("child_session_id")))
			if path == "" && event == "SubagentStop" {
				path = cursor.GrokUpdates(str("transcript_path"), "")
			}
			if path != "" {
				body.Set("agent_transcript_path", path)
			}
		}
	case "UserPromptSubmit":
		if _, ok := compactCommand(str("prompt")); ok { // a compaction, not the user's turn (PostCompact reports it)
			return 0
		}
	case "PreToolUse", "PostToolUse":
		if !grokTool(body) {
			return 0
		}
	}
	if sub && (route == "Stop" || event == "StopFailure" || event == "UserPromptSubmit" || event == "SessionEnd") {
		return 0
	}

	base := strings.TrimRight(getenv("HOOK_BASE_URL"), "/")
	cwd := firstOf(str("cwd"), str("workspaceRoot"))
	var reports sync.WaitGroup
	defer reports.Wait()
	if model := firstOf(str("modelId"), str("model")); model != "" {
		body.Set("modelName", model) // the host's Langfuse send names the generation with it
		reportOnce(&reports, "model", run, model, base+"/api/runs/model?run="+url.QueryEscape(run),
			settings.NewObj("cwd", cwd, "modelId", model, "modelName", model), 1500*time.Millisecond)
	}
	// The context: the event's own count (a Notification carries one), else at a turn's end the log's.
	tokens, ok := in.Get("context_tokens").(float64)
	if !ok && (route == "Stop" || event == "StopFailure") {
		tokens, ok = cursor.GrokContextTokens(cursor.GrokUpdates(str("transcript_path"), str("session_id")))
	}
	if ok && tokens > 0 {
		reportOnce(&reports, "ctx", run, jsNum(math.Floor(tokens/1000)), base+"/api/runs/context?run="+url.QueryEscape(run),
			settings.NewObj("cwd", cwd, "tokens", tokens), 1500*time.Millisecond)
	}

	post := []string{"$HOOK_BASE_URL/api/agent-hooks/" + route + "?run=$STACKBOARD_RUN_ID"}
	if route == "Stop" {
		post = append(post, "--retry-refused")
	}
	return Post(post, bytes.NewReader(settings.Stringify(body, "")), stdout, getenv, pr)
}

// grokTool renames a tool call in body the way Claude's hooks name it: false for a tool StackBoard
// does not hook.
func grokTool(body *settings.Obj) bool {
	name, _ := body.Get("tool_name").(string)
	if name == "" {
		name, _ = body.Get("toolName").(string)
	}
	input, _ := body.Get("tool_input").(*settings.Obj)
	if input == nil {
		input = settings.NewObj()
	}
	switch name {
	case "Bash", "Shell", "run_terminal_command", "run_terminal_cmd":
		cmd, _ := input.Get("command").(string)
		in := settings.NewObj("command", cmd)
		body.Set("tool_name", "Bash").Set("tool_input", in)
		if body.Has("tool_response") {
			resp := grokShellResult(body.Get("tool_response"))
			if resp.Has("backgroundTaskId") {
				in.Set("run_in_background", true) // Claude's background start: bgtasks tracks it to Stop
			}
			body.Set("tool_response", resp)
		}
	case "AskUserQuestion", "AskQuestion", "ask_user_question":
		in := settings.NewObj()
		if q := input.Get("questions"); q != nil {
			qs, _ := json.Marshal(claudeQuestions(settings.Stringify(q, "")))
			v, _ := settings.Parse(qs)
			in.Set("questions", v)
		}
		body.Set("tool_name", "AskUserQuestion").Set("tool_input", in)
	case "":
		return false
	default:
		// Grok names an MCP tool `server__tool`; Claude `mcp__server__tool` — what the outbound guard,
		// the Jira deny and the document gate read.
		if !strings.HasPrefix(name, "mcp__") {
			if !strings.Contains(name, "__") {
				return false
			}
			name = "mcp__" + name
		}
		body.Set("tool_name", name)
	}
	return true
}

// grokShellResult is a shell call's result as Claude's Bash response: {content, stdout, exit_code}.
// Grok's own is tagged {type: "Bash", exit_code, output_for_prompt, …} (a string when it is too large
// to send); a Cursor-route shell's output is the runtime's {output, exitCode}, as JSON text.
func grokShellResult(v any) *settings.Obj {
	out, code := "", any(nil)
	switch r := v.(type) {
	case string:
		out = r
	case *settings.Obj:
		for _, k := range []string{"stdout", "output", "output_for_prompt", "pre_formatted", "content"} {
			if s, ok := r.Get(k).(string); ok && s != "" {
				out = s
				break
			}
		}
		code = r.Get("exit_code")
		if code == nil {
			code = r.Get("exitCode")
		}
		// A command sent to the background answers its task (BackgroundTaskStarted), the id Stop's
		// backgroundTasks lists it by.
		// ponytail: the variant's field names are read off the binary, not a captured payload.
		if id, ok := r.Get("task_id").(string); ok && id != "" {
			resp := settings.NewObj("content", out, "stdout", out, "backgroundTaskId", id)
			if pid, ok := r.Get("pid").(float64); ok {
				resp.Set("pid", pid)
			}
			return resp
		}
	}
	var inner struct {
		Output   *string  `json:"output"`
		ExitCode *float64 `json:"exitCode"`
	}
	if strings.HasPrefix(strings.TrimSpace(out), "{") && json.Unmarshal([]byte(out), &inner) == nil && inner.Output != nil {
		out = *inner.Output
		if code == nil && inner.ExitCode != nil {
			code = *inner.ExitCode
		}
	}
	resp := settings.NewObj("content", out, "stdout", out)
	// A failed command reads as one (Claude's PostToolUse never fires for it): the PR and CI
	// backstops skip it.
	if n, ok := code.(float64); ok {
		resp.Set("exit_code", n)
	}
	return resp
}
