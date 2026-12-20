package cursor

// Grok Build is what `cursor-agent` runs since Cursor's own updater repointed it at
// ~/.grok/bin/agent-host (~/.cursor/grok-switch.json). It runs CLAUDE-format hooks with Claude's event
// set, so the run's hooks are `.grok/hooks/stackboard.json` running `stackboard hook grok <Event>`
// (hooks.Grok maps its payload onto Claude's); its MCP servers are the worktree's `.grok/config.toml`
// and its skills `.grok/skills/` (a TUI session loads no --plugin-dir); the system prompt rides
// `--rules`, appended to Grok's own on every launch, a resume included. Sessions live in
// `~/.grok/sessions/<encoded cwd>/<id>/`, the conversation an ACP update stream (updates.jsonl).

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/harness"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/procname"
)

// grokSeen caches IsGrok by the binary's real path: Cursor's switch repoints the symlink, which then
// resolves to another (versioned) file and is asked again.
var grokSeen sync.Map

// grokVersion is `<bin> --version`'s output (a seam for tests).
var grokVersion = func(bin string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, bin, "--version").Output()
	return string(out)
}

// IsGrok: the launcher's binary is Grok Build, told by its --version ("grok 2.0.25 (…) [unified]";
// cursor-agent's own is a bare date-hash). false when it is not on PATH.
func IsGrok(cmd string) bool {
	f := strings.Fields(cmd)
	if len(f) == 0 {
		return false
	}
	bin := procname.FindOnPath(f[0], os.Getenv("PATH"))
	if bin == "" {
		return false
	}
	if real, err := filepath.EvalSymlinks(bin); err == nil {
		bin = real
	}
	if v, ok := grokSeen.Load(bin); ok {
		return v.(bool)
	}
	is := strings.HasPrefix(strings.TrimSpace(grokVersion(bin)), "grok ")
	grokSeen.Store(bin, is)
	return is
}

// GrokLaunchArgs is Grok's argv after the launcher's cmd: trust the workspace (its hooks and MCP
// servers load only in a trusted folder), the system prompt appended to Grok's own, and the other
// repos — only on a fresh session: a resumed one keeps the folders it was created with, and
// `--add-dir` beside `--resume` is an error.
func GrokLaunchArgs(addDirs []string, resume, prompt string) []string {
	args := []string{"--trust"}
	if prompt != "" {
		args = append(args, "--rules", prompt)
	}
	if resume != "" {
		return append(args, "--resume", resume)
	}
	for _, d := range addDirs {
		args = append(args, "--add-dir", d)
	}
	return args
}

// GrokEnv is the session's env for Grok. The other repos are not trusted by --trust (which trusts the
// launch folder), and Grok refuses an untrusted --add-dir: folder trust is off for this process
// instead, which is what --trust already granted. A question waits for the user, as Claude's does,
// not for Grok's questionnaire timeout.
var GrokEnv = [][2]string{{"GROK_FOLDER_TRUST", "0"}, {"GROK_ASK_USER_QUESTION_TIMEOUT_ENABLED", "0"}}

// grokAsk is the question tool by each of its names (Claude's, the Cursor preset's, Grok's own).
const grokAsk = "AskUserQuestion|AskQuestion|ask_user_question"

// grokHooks are the hook groups, in order: {event, matcher, Settings → Hooks id ("" = always on, as
// Claude's MCP guard is)}. Claude's set, with StopCancelled (an interrupt) reported as an aborted Stop.
var grokHooks = [][3]string{
	{"SessionStart", "", "session-start-report"},
	{"UserPromptSubmit", "", "user-prompt"},
	{"PreToolUse", "Bash", "pretool-bash"},
	{"PreToolUse", grokAsk, "pretool-ask"},
	{"PreToolUse", "mcp__.*", ""},
	{"PostToolUse", "Bash", "posttool-bash"},
	{"PostToolUse", grokAsk, "posttool-ask"},
	{"PostToolUse", "mcp__.*", ""},
	{"Stop", "", "stop-report"},
	{"StopCancelled", "", "stop-report"},
	{"StopFailure", "", "stop-failure"},
	{"Notification", "permission_prompt", "permission-prompt"},
	{"SessionEnd", "", "session-end"},
	{"PreCompact", "", "pre-compact"},
	{"PostCompact", "", "post-compact"},
	{"SubagentStart", "", "subagent-start"},
	{"SubagentStop", "", "subagent-stop"},
}

// RenderGrokHooks is `.grok/hooks/stackboard.json`: each group runs `<exe> hook grok <Event>` with no
// shell. It names NO run — a hook inherits the session env, so the user's own grok there reports
// nothing. PreToolUse fails CLOSED (a hook that cannot run denies the call, as Claude's exec form
// does); every timeout covers the report's own (10 s, the Stop's retry 30 s more) — Grok's default of
// 5 s would cut it short.
func RenderGrokHooks(disabledHooks []string, exe string) string {
	disabled := map[string]bool{}
	for _, id := range disabledHooks {
		disabled[id] = true
	}
	groups := map[string][]harness.Obj{}
	var events []string
	for _, h := range grokHooks {
		event, matcher, id := h[0], h[1], h[2]
		if id != "" && disabled[id] {
			continue
		}
		timeout := 15
		if event == "Stop" {
			timeout = 60
		}
		handler := harness.O("type", "command", "command", exe, "args", []string{"hook", "grok", event}, "timeout", timeout)
		if event == "PreToolUse" {
			handler = handler.Add("failClosed", true)
		}
		group := harness.O("hooks", []harness.Obj{handler})
		if matcher != "" {
			group = harness.O("matcher", matcher, "hooks", []harness.Obj{handler})
		}
		if groups[event] == nil {
			events = append(events, event)
		}
		groups[event] = append(groups[event], group)
	}
	hooks := harness.Obj{}
	for _, e := range events {
		hooks = hooks.Add(e, groups[e])
	}
	return harness.JSONIndent(harness.O("hooks", hooks))
}

// RenderGrokMcp is `.grok/config.toml`: the task's MCP servers as `[mcp_servers.<Settings → MCP id>]`,
// the stackboard server's run pinned in its env (as the plugin's is). Strings are JSON-quoted, which
// TOML's basic strings read the same.
func RenderGrokMcp(r Run) string {
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	table := func(m map[string]string) string {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = q(k) + " = " + q(m[k])
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	}
	var b strings.Builder
	b.WriteString("# Generated by StackBoard for this worktree's Grok sessions — rewritten on every launch.\n")
	for _, s := range r.McpServers {
		b.WriteString("\n[mcp_servers." + q(s.ID) + "]\n")
		if s.Transport == "http" {
			b.WriteString("url = " + q(s.URL) + "\n")
			if len(s.Headers) > 0 {
				b.WriteString("headers = " + table(s.Headers) + "\n")
			}
			continue
		}
		env := map[string]string{}
		for k, v := range s.Env {
			env[k] = v
		}
		if s.ID == "stackboard" {
			env["STACKBOARD_RUN_ID"] = strconv.FormatInt(r.RunID, 10)
			env["HOOK_BASE_URL"] = r.HookBaseURL
		}
		args := make([]string, len(s.Args))
		for i, a := range s.Args {
			args[i] = q(a)
		}
		b.WriteString("command = " + q(s.Command) + "\nargs = [" + strings.Join(args, ", ") + "]\n")
		if len(env) > 0 {
			b.WriteString("env = " + table(env) + "\n")
		}
	}
	return b.String()
}

// WriteGrokWorkspace writes the worktree's `.grok/`: the hooks, the MCP servers (0600: an env or a
// header can carry a token), the skills, and a .gitignore listing them, so a session never shows them
// in git status.
// ponytail: overwrites a `.grok/config.toml` the repo itself tracks — none of ours does; merge if one
// appears. Two tasks sharing one checkout share it, the last launch's servers winning.
func WriteGrokWorkspace(cwd string, r Run, disabledHooks []string) error {
	exe, err := os.Executable()
	if err != nil {
		exe = "stackboard"
	}
	dir := filepath.Join(cwd, ".grok")
	if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "hooks", "stackboard.json"), []byte(RenderGrokHooks(disabledHooks, exe)), 0o644); err != nil {
		return err
	}
	if err := write(filepath.Join(dir, "config.toml"), RenderGrokMcp(r)); err != nil {
		return err
	}
	if err := linkSkills(filepath.Join(dir, "skills"), r.PluginDirs); err != nil {
		return err
	}
	return ignore(dir, []string{"hooks/stackboard.json", "config.toml", "skills/", ".gitignore"})
}

// ── the session log ───────────────────────────────────────────────────────────

// GrokHome is $GROK_HOME or ~/.grok.
func GrokHome() string {
	if v := strings.TrimSpace(os.Getenv("GROK_HOME")); v != "" {
		return v
	}
	return filepath.Join(paths.Home(), ".grok")
}

// GrokSessionDir is a session's folder, found by id (the cwd's encoding is Grok's own), or "".
func GrokSessionDir(id string) string {
	id = strings.TrimSpace(id)
	if !validID.MatchString(id) {
		return ""
	}
	return first(filepath.Join(GrokHome(), "sessions", "*", id))
}

// GrokUpdates is the session log beside a hook's transcript_path, else the one of session id, or "".
func GrokUpdates(transcriptPath, id string) string {
	if transcriptPath != "" {
		if p := filepath.Join(filepath.Dir(transcriptPath), "updates.jsonl"); harness.Exists(p) {
			return p
		}
	}
	if d := GrokSessionDir(id); d != "" {
		if p := filepath.Join(d, "updates.jsonl"); harness.Exists(p) {
			return p
		}
	}
	return ""
}

// grokLine is one updates.jsonl line: an ACP `session/update` — a user or agent message chunk, a
// tool call, a usage update.
type grokLine struct {
	Timestamp   float64 `json:"timestamp"`
	TimestampUs float64 `json:"timestamp_us"`
	Params      struct {
		Update struct {
			Kind     string          `json:"sessionUpdate"`
			Content  json.RawMessage `json:"content"`
			Title    string          `json:"title"`
			RawInput json.RawMessage `json:"rawInput"`
			Used     *float64        `json:"used"`
		} `json:"update"`
	} `json:"params"`
}

// GrokMsg is one message of the conversation: a run of chunks of one role, the assistant's tool calls
// in it as "[tool: <title>] <input>". At and End are its first and last line's times, epoch ms (0 =
// unknown).
type GrokMsg struct {
	Role, Text string
	Tools      []string
	At, End    float64
}

// GrokMessages reads a session log as messages. A chunk run broken by another update starts a new
// paragraph of the same message; a role change starts a new message.
// ponytail: built from the ACP spec's update shapes — no Grok session log was readable when this was
// written; check against a real one.
func GrokMessages(lines []string) []GrokMsg {
	var msgs []GrokMsg
	inRun := false
	for _, line := range lines {
		var l grokLine
		if json.Unmarshal([]byte(line), &l) != nil {
			continue
		}
		u := l.Params.Update
		role := map[string]string{"user_message_chunk": "user", "agent_message_chunk": "assistant", "tool_call": "assistant"}[u.Kind]
		if role == "" {
			if u.Kind != "agent_thought_chunk" {
				inRun = false
			}
			continue
		}
		at := l.TimestampUs / 1000
		if at == 0 {
			at = l.Timestamp * 1000
		}
		if len(msgs) == 0 || msgs[len(msgs)-1].Role != role {
			msgs = append(msgs, GrokMsg{Role: role, At: at})
			inRun = false
		}
		m := &msgs[len(msgs)-1]
		m.End = max(m.End, at)
		if u.Kind == "tool_call" {
			m.Tools = append(m.Tools, "[tool: "+u.Title+"] "+harness.Clip(harness.Stringify(u.RawInput), harness.MaxToolChars))
			inRun = false
			continue
		}
		var c struct {
			Type, Text string
		}
		if json.Unmarshal(u.Content, &c) != nil || c.Type != "text" {
			continue
		}
		if !inRun && m.Text != "" {
			m.Text += "\n"
		}
		m.Text += c.Text
		inRun = true
	}
	return msgs
}

// grokExchange is the last user message and the assistant's text after it.
func grokExchange(lines []string) *Exchange {
	msgs := GrokMessages(lines)
	at := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" && strings.TrimSpace(msgs[i].Text) != "" {
			at = i
			break
		}
	}
	if at < 0 {
		return nil
	}
	var parts []string
	for _, m := range msgs[at+1:] {
		if t := strings.TrimSpace(m.Text); t != "" {
			parts = append(parts, t)
		}
	}
	return &Exchange{User: harness.Head16(strings.TrimSpace(msgs[at].Text), maxUserChars),
		Assistant: harness.Tail16(strings.Join(parts, "\n"), maxAssistantChars)}
}

// GrokContextTokens is the context the session occupies: its log's last usage_update `used`.
func GrokContextTokens(path string) (float64, bool) {
	lines := harness.TailLines(path, 256<<10)
	for i := len(lines) - 1; i >= 0; i-- {
		if !strings.Contains(lines[i], `"usage_update"`) {
			continue
		}
		var l grokLine
		if json.Unmarshal([]byte(lines[i]), &l) == nil && l.Params.Update.Kind == "usage_update" && l.Params.Update.Used != nil {
			return *l.Params.Update.Used, true
		}
	}
	return 0, false
}
