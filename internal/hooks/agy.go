package hooks

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Agy is `stackboard hook agy <Event> [tool]` — the lifecycle hook Google Antigravity's CLI runs
// (.agents/hooks.json, harness/agy): agy's six events mapped onto the Claude-shaped hook routes.
//
//   - SessionStart: report it; inject .agents/system_prompt.txt as a system message
//   - PreInvocation: call 0 of a turn the user opened is UserPromptSubmit (PreCompact for a typed
//     /compact); of a self-woken turn, a harness-tagged UserPromptSubmit; a later call, the heartbeat
//   - PreToolUse: the outbound guard's verdict (an MCP call reshaped as Claude's mcp__<server>__<tool>
//     for the document gate); with no verdict, a PR write is denied locally (pr), anything else allowed
//   - PostToolUse: report it, a run_command's output (PR/CI URLs, a background start) from the payload's
//     result, else the transcript
//   - Stop: Stop (aborted on an Escape), or StopFailure when the turn ended on an ERROR; then
//     PostCompact when it ended on a compaction (a CHECKPOINT step)
//   - a subagent's own events (parentConversationId): SubagentStart/Stop and Claude's agent_id; the
//     parent's invoke_subagent and the wake its subagent sends are SubagentStart/Stop as well
//
// Every event also reports the model and the context tokens (debounced). Without $STACKBOARD_RUN_ID
// this is not a StackBoard session — the user's own agy in a checkout StackBoard once configured — and
// it answers the neutral default, reporting nothing. Always exits 0.
func Agy(args []string, stdin io.Reader, stdout io.Writer, getenv func(string) string, pr *PRActions) int {
	arg := func(i int) string {
		if i < len(args) {
			return args[i]
		}
		return ""
	}
	event := arg(0)
	// A URL argument is the older hooks.json form, which baked `?run=` in: only its origin is kept,
	// so a stale file cannot send a session's events to another run.
	urlArg, toolArg := "", arg(1)
	if strings.HasPrefix(arg(1), "http") {
		urlArg, toolArg = arg(1), arg(2)
	}
	base := strings.TrimRight(firstOf(getenv("HOOK_BASE_URL"), "http://localhost:8442"), "/")
	if u, err := url.Parse(urlArg); urlArg != "" && err == nil && u.Scheme != "" && u.Host != "" {
		base = u.Scheme + "://" + u.Host
	}
	run := getenv("STACKBOARD_RUN_ID")
	hookURL := func(name string) string { return base + "/api/agent-hooks/" + name + "?run=" + url.QueryEscape(run) }
	neutral := "{}"
	if event == "PreToolUse" {
		neutral = `{"decision":"allow"}`
	}

	var raw []byte
	if stdin != nil {
		raw, _ = io.ReadAll(stdin)
	}
	if run == "" || strings.TrimSpace(string(raw)) == "null" { // JS: `null.cwd` threw into the neutral answer
		// An agent chat (BBot on agy, harness/launch agentPrompt): its id reported to the chat, its
		// prompt injected. Nothing else of a run's.
		if chat := getenv("STACKBOARD_CHAT_ID"); run == "" && chat != "" && event == "SessionStart" && len(raw) > 0 {
			c := &http.Client{Timeout: 3 * time.Second}
			if res, err := c.Post(base+"/api/aux-hooks/SessionStart?chat="+url.QueryEscape(chat), "application/json", bytes.NewReader(raw)); err == nil {
				res.Body.Close()
			}
			input, _ := settingsObj(raw)
			cwd, _ := lookup(input, "cwd").(string)
			if ws, _ := lookup(input, "workspacePaths").([]any); cwd == "" && len(ws) > 0 {
				cwd, _ = ws[0].(string)
			}
			if out, ok := agyPromptStep(cwd); ok && cwd != "" {
				neutral = out
			}
		}
		_, _ = io.WriteString(stdout, neutral)
		return 0
	}
	body := raw
	if len(body) == 0 {
		body = []byte("{}")
	}
	input, _ := settingsObj(raw)
	str := func(path ...string) string { s, _ := lookup(input, path...).(string); return s }

	// agy sends the agent's cwd; the hook itself runs in .agents/.
	cwd := str("cwd")
	if ws, _ := lookup(input, "workspacePaths").([]any); cwd == "" && len(ws) > 0 {
		cwd, _ = ws[0].(string)
	}
	if cwd == "" {
		cwd, _ = syscall.Getwd()
	}
	model, transcript := str("modelName"), str("transcriptPath")

	// A subagent (invoke_subagent) is a conversation of its own whose hooks run under the session's
	// env: its events are Claude's agent_id ones — never the session's turn, prompt, model, context or
	// resume key (session_id stays the root conversation's).
	parentConv := str("parentConversationId")
	subagent := parentConv != ""
	if subagent {
		input = settings.Clone(input).(*settings.Obj).Set("agent_id", str("conversationId")).
			Set("agent_type", firstOf(str("agentName"), "subagent")).Set("agent_transcript_path", transcript).
			Set("session_id", firstOf(str("rootConversationId"), parentConv))
		body = settings.Stringify(input, "")
	}

	var reports sync.WaitGroup
	defer reports.Wait()
	if model != "" && !subagent {
		reportOnce(&reports, "model", run, model, base+"/api/runs/model?run="+url.QueryEscape(run),
			settings.NewObj("cwd", cwd, "modelId", model, "modelName", model), 1500*time.Millisecond)
	}
	if tokens, ok := transcriptTokens(transcript); ok && tokens > 0 && !math.IsInf(tokens, 0) && !subagent {
		reportOnce(&reports, "ctx", run, jsNum(math.Floor(tokens/1000)), base+"/api/runs/context?run="+url.QueryEscape(run),
			settings.NewObj("cwd", cwd, "tokens", tokens), 1500*time.Millisecond)
	}

	post := func(u string, b []byte, timeout time.Duration) (*http.Response, []byte, error) {
		c := &http.Client{Timeout: timeout}
		res, err := c.Post(u, "application/json", bytes.NewReader(b))
		if err != nil {
			return nil, nil, err
		}
		defer res.Body.Close()
		reply, err := io.ReadAll(res.Body)
		return res, reply, err
	}
	out := "{}"
	if sub, ok := map[string]string{"SessionStart": "SubagentStart", "PreInvocation": "PreInvocation", "Stop": "SubagentStop"}[event]; ok && subagent {
		_, _, _ = post(hookURL(sub), body, 3*time.Second) // its start, its working heartbeat, its end
		event = ""
	}
	switch event {
	case "SessionStart":
		_, _, _ = post(hookURL("SessionStart"), body, 3*time.Second)
		if s, ok := agyPromptStep(cwd); ok {
			out = s
		}
	case "PreInvocation":
		// PreInvocation fires before EVERY model call (invocationNum 0, 1, 2 …), and lastUserInput keeps
		// the last thing typed across a self-woken turn: only call 0 of a turn the user opened is
		// Claude's UserPromptSubmit. A follow-up call is the working heartbeat alone.
		merged := settings.Clone(input).(*settings.Obj)
		if n, _ := lookup(input, "invocationNum").(float64); n > 0 {
			_, _, _ = post(hookURL("PreInvocation"), body, 3*time.Second)
			break
		}
		// agy woke itself (a background task finished — a SYSTEM_MESSAGE opens the turn): Claude's
		// <task-notification>, never counted as the user's prompt.
		initial, _ := lookup(input, "initialNumSteps").(float64)
		if typ, content := turnOpener(transcript, initial); typ == "SYSTEM_MESSAGE" {
			body = settings.Stringify(merged.Set("prompt", "<agy-wake></agy-wake>"), "")
			_, _, _ = post(hookURL("UserPromptSubmit"), body, 3*time.Second)
			// A subagent wakes its parent when it is done (or needs guidance): Claude's SubagentStop.
			for _, m := range agySubagentSender.FindAllStringSubmatch(content, -1) {
				stop := settings.Clone(input).(*settings.Obj).Set("agent_id", m[1]).
					Set("agent_transcript_path", "") // its type and transcript were recorded at its start
				_, _, _ = post(hookURL("SubagentStop"), settings.Stringify(stop, ""), 3*time.Second)
			}
			break
		}
		// agy compacts on a typed /compact but has no compaction hooks: it is Claude's PreCompact, not a
		// prompt (a prompt would move the card and clear the compacted mark the auto-compact sweep reads).
		if instr, ok := compactCommand(firstOf(str("prompt"), str("lastUserInput"))); ok {
			body = settings.Stringify(merged.Set("trigger", "manual").Set("custom_instructions", instr), "")
			_, _, _ = post(hookURL("PreCompact"), body, 3*time.Second)
		} else {
			_, _, _ = post(hookURL("UserPromptSubmit"), body, 3*time.Second)
		}
	case "PreToolUse":
		name := str("toolCall", "name")
		if strings.Contains(strings.ToLower(name), "mcp") {
			if shape := mcpToolShape(lookup(input, "toolCall", "args")); shape != nil {
				merged := settings.Clone(input).(*settings.Obj)
				for _, k := range shape.Keys() {
					merged.Set(k, shape.Get(k))
				}
				body = settings.Stringify(merged, "")
			}
		}
		reason, denied := "", false
		res, reply, err := post(hookURL("PreToolUse"), body, 5*time.Second)
		var data struct {
			HookSpecificOutput *struct {
				PermissionDecision       any `json:"permissionDecision"`
				PermissionDecisionReason any `json:"permissionDecisionReason"`
			} `json:"hookSpecificOutput"`
		}
		if err == nil && res.StatusCode/100 == 2 && string(bytes.TrimSpace(reply)) != "null" {
			if json.Unmarshal(reply, &data) == nil && data.HookSpecificOutput != nil && data.HookSpecificOutput.PermissionDecision == "deny" {
				r, _ := data.HookSpecificOutput.PermissionDecisionReason.(string)
				reason, denied = firstOf(r, "Operation blocked by policy."), true
			}
		} else if pr != nil && pr.BashAction != nil && pr.HostDownDenyReason != nil {
			// No verdict (the host is down, or answered without one): a PR write must go through the
			// `pr` MCP tool, which is what attaches it to the task — everything else fails open.
			if action := pr.BashAction(str("toolCall", "args", "CommandLine")); action != "" {
				reason, denied = pr.HostDownDenyReason(action), true
			}
		}
		if denied {
			out = string(settings.Stringify(settings.NewObj("decision", "deny", "reason", reason), ""))
		} else {
			out = `{"decision":"allow"}`
		}
	case "PostToolUse":
		if toolArg == "run_command" || str("toolCall", "name") == "run_command" {
			// The payload's own result; the transcript's last GENERIC step can still be the call before.
			last := str("result")
			if last == "" && transcript != "" {
				last = lastCommandOutput(transcript)
			}
			if last != "" {
				merged := settings.Clone(input).(*settings.Obj)
				resp := settings.NewObj("content", last, "stdout", last)
				if str("error") != "" { // agy's failed command ("exit status 1"): Claude's is_error
					resp.Set("is_error", true)
				}
				// Past WaitMsBeforeAsync the command went async: Claude's run_in_background start, so the
				// task is tracked (and In Testing holds) from now rather than from the turn's Stop.
				if m := agyBgStart.FindStringSubmatch(last); m != nil {
					resp.Set("backgroundTaskId", m[1])
				}
				body = settings.Stringify(merged.Set("tool_response", resp), "")
			}
		}
		_, _, _ = post(hookURL("PostToolUse"), body, 4*time.Second)
		// invoke_subagent answers with the new conversation: Claude's SubagentStart (its hooks may never
		// say so — and its transcript path is only here).
		if toolArg == "invoke_subagent" || str("toolCall", "name") == "invoke_subagent" {
			if m := agySubagentCreated.FindStringSubmatch(firstOf(str("result"), lastCommandOutput(transcript))); m != nil {
				args := asObj(lookup(input, "toolCall", "args"))
				typ, _ := agyArg(lookup(args, "TypeName")).(string)
				start := settings.Clone(input).(*settings.Obj).Set("agent_id", m[1]).Set("agent_type", firstOf(typ, "subagent")).
					Set("agent_transcript_path", strings.TrimPrefix(m[2], "file://"))
				_, _, _ = post(hookURL("SubagentStart"), settings.Stringify(start, ""), 3*time.Second)
			}
		}
	case "Stop":
		merged := settings.Clone(input).(*settings.Obj)
		// agy has Claude's background tasks (a run_command past WaitMsBeforeAsync) but no list on Stop.
		if bg, ok := agyBackground(transcript); ok {
			body = settings.Stringify(merged.Set("background_tasks", bg), "")
		}
		// A turn that died on an error is Claude's StopFailure, which fires INSTEAD of Stop.
		name := "Stop"
		if lookup(input, "terminationReason") == "USER_CANCELED" { // an Escape: idle, nothing to judge
			body = settings.Stringify(merged.Set("aborted", true), "") // a live background task still holds it
		}
		if lookup(input, "terminationReason") == "ERROR" {
			name = "StopFailure"
			details := lookup(input, "error")
			if !jsTruthy(details) {
				details = ""
			}
			body = settings.Stringify(merged.Set("error", stopFailureClass(details)).Set("error_details", details), "")
		}
		_, _, _ = post(hookURL(name), body, 5*time.Second)
		// A turn that ended on a compaction (agy writes a CHECKPOINT step) is Claude's PostCompact too.
		if step := latestTokenStep(transcript); step != nil && step.Get("type") == "CHECKPOINT" {
			merged := settings.Clone(input).(*settings.Obj)
			_, _, _ = post(hookURL("PostCompact"), settings.Stringify(merged.Set("trigger", "manual"), ""), 3*time.Second)
		}
	}
	_, _ = io.WriteString(stdout, out)
	return 0
}

// agyArg is one tool-call argument as written: agy's transcript JSON-encodes each value once more.
func agyArg(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	p, err := settings.Parse([]byte(s))
	if err != nil {
		return v
	}
	switch p.(type) {
	case string, *settings.Obj, []any:
		return p
	}
	return v
}

// jsSpace is String.prototype.trim's whitespace.
func jsSpace(r rune) bool { return (unicode.IsSpace(r) && r != 0x85) || r == 0xFEFF }

// mcpToolShape is an agy MCP call (`call_mcp_tool {ServerName, ToolName, Arguments}`) in Claude's
// shape — tool_name mcp__<server>__<tool>, the call's own arguments as tool_input — so the document
// gate reads it as it reads Claude's. agy's transcript JSON-encodes each value once more; both
// spellings are accepted. nil when the server or tool is not named.
func mcpToolShape(a any) *settings.Obj {
	args := asObj(a)
	unq := agyArg
	pick := func(keys ...string) any {
		for _, k := range keys {
			if v := lookup(args, k); v != nil {
				return v
			}
		}
		return nil
	}
	server, ok1 := unq(pick("ServerName", "serverName", "server_name")).(string)
	tool, ok2 := unq(pick("ToolName", "toolName", "tool_name")).(string)
	if !ok1 || !ok2 {
		return nil
	}
	// agy namespaces a plugin's servers `<plugin>_<server>` (harness/agy.Plugin): StackBoard's own is
	// `stackboard_stackboard`, which the guards must read as Claude's `stackboard`.
	server = strings.TrimPrefix(server, "stackboard_")
	in := pick("Arguments", "arguments")
	if in == nil {
		in = settings.NewObj()
	}
	in = unq(unq(in))
	switch in.(type) {
	case *settings.Obj, []any:
	default:
		in = settings.NewObj()
	}
	return settings.NewObj("tool_name", "mcp__"+server+"__"+tool, "tool_input", in)
}

var (
	authFailed  = regexp.MustCompile(`(?i)unauthenticated|unauthori[sz]ed|not logged in|\b40[13]\b|permission.?denied`)
	rateLimited = regexp.MustCompile(`(?i)resource.?exhausted|quota|rate.?limit|\b429\b`)
)

// stopFailureClass is agy's free-text Stop error as the API-error class StopFailure takes: a login
// problem is unrecoverable, anything else is retried.
func stopFailureClass(err any) string {
	e := ""
	switch x := err.(type) {
	case string:
		e = x
	case float64: // String(429) is "429"; an object's "[object Object]" matches no class
		e = jsNum(x)
	}
	switch {
	case authFailed.MatchString(e):
		return "authentication_failed"
	case rateLimited.MatchString(e):
		return "rate_limit"
	}
	return "server_error"
}

// tailLines is the last n bytes of a file, split into lines, newest first.
func tailLines(path string, n int64) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil
	}
	start := max(0, st.Size()-n)
	b := make([]byte, st.Size()-start)
	k, _ := f.ReadAt(b, start)
	lines := strings.Split(string(b[:k]), "\n")
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return lines
}

// turnOpener is the type and content of the step that opened this model call — the one just before
// initialNumSteps: USER_INPUT (the user typed) or SYSTEM_MESSAGE (agy woke itself on a finished
// background task or subagent). "" when it is anything else or not yet in the transcript, which reads
// as the user's turn (as every turn did before).
func turnOpener(path string, initialNumSteps float64) (typ, content string) {
	if path == "" || initialNumSteps < 1 {
		return "", ""
	}
	for _, line := range tailLines(path, 256<<10) {
		v, err := settings.Parse([]byte(strings.TrimFunc(line, jsSpace)))
		o, ok := v.(*settings.Obj)
		if err != nil || !ok {
			continue
		}
		if i, _ := o.Get("step_index").(float64); i != initialNumSteps-1 {
			continue
		}
		if t, _ := o.Get("type").(string); t == "USER_INPUT" || t == "SYSTEM_MESSAGE" {
			c, _ := o.Get("content").(string)
			return t, c
		}
		return "", ""
	}
	return "", ""
}

// compactCommand is a typed `/compact [instructions]`: its instructions, and whether it is one.
func compactCommand(prompt string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimFunc(prompt, jsSpace), "/compact")
	if !ok || rest != "" && !unicode.IsSpace(rune(rest[0])) {
		return "", false
	}
	return strings.TrimFunc(rest, jsSpace), true
}

// latestTokenStep is the newest step in agy's transcript.jsonl that carries token counts: a
// PLANNER_RESPONSE (a model turn) or a CHECKPOINT (a compaction's summary). nil when there is none.
func latestTokenStep(path string) *settings.Obj {
	if path == "" {
		return nil
	}
	for _, line := range tailLines(path, 64<<10) {
		if line = strings.TrimFunc(line, jsSpace); line == "" {
			continue
		}
		v, err := settings.Parse([]byte(line))
		o, ok := v.(*settings.Obj)
		if err != nil || !ok {
			continue
		}
		if _, ok := o.Get("input_tokens").(float64); ok {
			return o
		}
	}
	return nil
}

// transcriptTokens is the context tokens of the latest PLANNER_RESPONSE in agy's transcript.jsonl:
// input_tokens + cache_read_tokens. After a compaction (a CHECKPOINT newer than any turn) it is
// unknown until the next turn: the CHECKPOINT counts what was summarized, not what is left.
func transcriptTokens(path string) (float64, bool) {
	o := latestTokenStep(path)
	if o == nil || o.Get("type") == "CHECKPOINT" {
		return 0, false
	}
	in := o.Get("input_tokens").(float64)
	switch c := lookup(o, "cache_read_tokens").(type) {
	case float64:
		return in + c, true
	default:
		if jsTruthy(c) {
			return 0, false // JS concatenates a string onto the number: not a token count
		}
	}
	return in, true
}

// lastCommandOutput is the last GENERIC entry's content in agy's transcript.jsonl — a run_command's
// output, for the PR URL the PostToolUse report extracts.
func lastCommandOutput(path string) string {
	for _, line := range tailLines(path, 32<<10) {
		if line = strings.TrimFunc(line, jsSpace); line == "" {
			continue
		}
		v, err := settings.Parse([]byte(line))
		o, ok := v.(*settings.Obj)
		if err != nil || !ok || o.Get("type") != "GENERIC" {
			continue
		}
		if s, ok := o.Get("content").(string); ok {
			return s
		}
	}
	return ""
}

var (
	agyBgStart = regexp.MustCompile(`Tool is running as a background task with task id: (\S+)\nTask Description: ([^\n]*)`)
	// sender=<task> … content=Task id "<task>" finished with result / was canceled with result
	agyBgSender = regexp.MustCompile(`sender=(\S+) priority=\S+ content=(Task id "[^"]+" (?:finished|was cancell?ed))?`)
	// manage_task kill's own step, under its "Created At:/Completed At:" lines: killed, or already over.
	agyBgCancel = regexp.MustCompile(`(?m)^Task "([^"]+)" (?:cancell?ed\.|is not running)`)
	// invoke_subagent's own step: `Created the following subagent: {"conversationId": …, "logAbsoluteUri": …}`.
	agySubagentCreated = regexp.MustCompile(`Created the following subagent:\s*\{\s*"conversationId":\s*"([^"]+)",\s*"logAbsoluteUri":\s*"([^"]*)"`)
	// A subagent's message names it bare (a background task's sender is `<conversation>/task-N`).
	agySubagentSender = regexp.MustCompile(`sender=([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}) `)
)

// agyBackground is the Stop's background_tasks list, read off agy's transcript.jsonl: every step that
// went async ("running as a background task with task id: …" — a run_command past WaitMsBeforeAsync,
// or a `schedule` timer — or an invoke_subagent) and has not ended. An end is the task's
// "finished"/"was canceled" message, any message from a subagent,
// a kill's "Task … cancelled." or "… is not running", a timer's own prompt arriving from it, or agy's
// "background tasks have been stopped" notice (its server restarted); "still running after 600s" from the task is not one.
// A timer scheduled with a TimerCondition (fire only while that task runs) ends with its task: agy
// drops it without a word when the task finishes first.
// agy wakes the session on each, so the next Stop settles it. started_at lets the host drop a task an
// agy restart killed without a word. ok false when the transcript is unreadable — absent is no news.
// ponytail: reads the whole transcript (~1 MB) per Stop; remember an offset if that ever shows.
func agyBackground(path string) ([]any, bool) {
	if path == "" {
		return nil, false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	type task struct {
		id, cmd, typ, cond string
		at                 float64
		ended              bool
	}
	var tasks []*task
	byID := map[string]*task{}
	var conds []string // each schedule call's TimerCondition, in order, for the Timer starts that follow
	end := func(id string) {
		if t := byID[id]; t != nil {
			t.ended = true
		}
	}
	for _, line := range bytes.Split(b, []byte("\n")) {
		var e struct {
			Type      string `json:"type"`
			Content   string `json:"content"`
			CreatedAt string `json:"created_at"`
			ToolCalls []struct {
				Name string         `json:"name"`
				Args map[string]any `json:"args"` // JSON-encoded once more in transcript.jsonl, raw in transcript_full.jsonl
			} `json:"tool_calls"`
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		switch e.Type {
		case "PLANNER_RESPONSE":
			for _, c := range e.ToolCalls {
				if c.Name == "schedule" {
					cond, _ := agyArg(c.Args["TimerCondition"]).(string)
					conds = append(conds, cond)
				}
			}
		case "GENERIC":
			if m := agySubagentCreated.FindStringSubmatch(e.Content); m != nil {
				at, _ := time.Parse(time.RFC3339, e.CreatedAt)
				t := &task{id: m[1], cmd: "Antigravity subagent", typ: "subagent", at: float64(at.Unix())}
				tasks, byID[t.id] = append(tasks, t), t
			} else if m := agyBgStart.FindStringSubmatch(e.Content); m != nil {
				at, _ := time.Parse(time.RFC3339, e.CreatedAt)
				t := &task{id: m[1], cmd: m[2], typ: "shell", at: float64(at.Unix())}
				if strings.HasPrefix(t.cmd, "Timer: ") {
					t.typ = "timer"
					if len(conds) > 0 {
						t.cond, conds = conds[0], conds[1:]
					}
				}
				tasks, byID[t.id] = append(tasks, t), t
			} else if m := agyBgCancel.FindStringSubmatch(e.Content); m != nil {
				end(m[1])
			}
		case "SYSTEM_MESSAGE":
			if strings.Contains(e.Content, "background tasks have been stopped") {
				for _, t := range tasks {
					t.ended = true
				}
			}
			for _, m := range agyBgSender.FindAllStringSubmatch(e.Content, -1) {
				// a subagent's message is its answer: done, or its parent's turn to guide it
				if t := byID[m[1]]; t != nil && (m[2] != "" || t.typ == "timer" || t.typ == "subagent") {
					t.ended = true
				}
			}
		}
	}
	live := []any{}
	for _, t := range tasks {
		if c := byID[t.cond]; c != nil && c.ended {
			t.ended = true
		}
		if !t.ended {
			live = append(live, settings.NewObj("id", t.id, "type", t.typ, "status", "running", "command", t.cmd, "started_at", t.at))
		}
	}
	return live, true
}

// agyPromptStep is SessionStart's answer that injects <cwd>/.agents/system_prompt.txt as a system message.
func agyPromptStep(cwd string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(cwd, ".agents", "system_prompt.txt"))
	if err != nil {
		return "", false
	}
	prompt := strings.TrimFunc(string(b), jsSpace)
	if prompt == "" {
		return "", false
	}
	step := settings.NewObj("systemMessage", settings.NewObj("systemMessage", prompt))
	return string(settings.Stringify(settings.NewObj("injectSteps", []any{step}), "")), true
}
