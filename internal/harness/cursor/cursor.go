// Package cursor is the Cursor Agent CLI backend (`cursor-agent`).
//
// cursor-agent runs interactively in a PTY and resumes with `--resume <chat id>`; the id is the
// hook payload's session_id, which the sink records as the resume key. Its lifecycle hooks are
// `.cursor/hooks.json` in the worktree, running `stackboard hook cursor <event>`: the CLI fires stop
// and beforeSubmitPrompt only from a project or user hooks file, never from a plugin's. Everything
// per-run rides a PLUGIN outside the worktree (`--plugin-dir <db dir>/cursor-runs/<run>/stackboard`):
// the task's MCP servers (`.mcp.json`) and its skills (`skills/`). A plugin's MCP servers do not see
// the session env, so the stackboard server's run id is pinned into its own. The system prompt is a
// file the sessionStart hook hands back as additional_context ($STACKBOARD_CURSOR_PROMPT). Transcripts
// are `<data dir>/projects/<slug>/agent-transcripts/<id>/<id>.jsonl`.
package cursor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/harness"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// DataDir is $CURSOR_DATA_DIR or ~/.cursor: chats and project transcripts live under it.
func DataDir() string {
	if v := strings.TrimSpace(os.Getenv("CURSOR_DATA_DIR")); v != "" {
		return v
	}
	return filepath.Join(paths.Home(), ".cursor")
}

// first is the first match of a glob, or "".
func first(pattern string) string {
	m, _ := filepath.Glob(pattern)
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

// validID keeps a session id from being a glob pattern or a path.
var validID = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// SessionExists: the chat store `--resume` opens is on disk (chats/<workspace hash>/<id>), or Grok's
// session folder.
func SessionExists(_, id string) bool {
	id = strings.TrimSpace(id)
	return validID.MatchString(id) && (first(filepath.Join(DataDir(), "chats", "*", id)) != "" || GrokSessionDir(id) != "")
}

// TranscriptPath is a chat's transcript.jsonl, found by id (the project slug is Cursor's own, lossy
// and truncated, so it is never rebuilt), else a Grok session's log, or "".
func TranscriptPath(id string) string {
	id = strings.TrimSpace(id)
	if !validID.MatchString(id) {
		return ""
	}
	if p := first(filepath.Join(DataDir(), "projects", "*", "agent-transcripts", id, id+".jsonl")); p != "" {
		return p
	}
	return GrokUpdates("", id)
}

var notAlnum = regexp.MustCompile(`[^A-Za-z0-9]+`)

// FindTranscript is the newest transcript of cwd's project, or "". The stop hook names the transcript
// itself; this is the judge's fallback.
// ponytail: the slug is rebuilt only for short paths — Cursor truncates and hashes a long one, which
// then finds nothing ("no transcript").
func FindTranscript(cwd string) string {
	if r, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = r
	}
	slug := strings.Trim(notAlnum.ReplaceAllString(cwd, "-"), "-")
	files, _ := filepath.Glob(filepath.Join(DataDir(), "projects", slug, "agent-transcripts", "*", "*.jsonl"))
	best, bestAt := "", time.Time{}
	for _, f := range files {
		if st, err := os.Stat(f); err == nil && st.ModTime().After(bestAt) {
			best, bestAt = f, st.ModTime()
		}
	}
	return best
}

// LaunchArgs is cursor-agent's argv after the launcher's cmd: trust the workspace and approve the
// plugin's MCP servers without a prompt (an unattended PTY cannot answer one), the run's plugin, the
// other repos as workspace roots, and the chat to resume.
func LaunchArgs(pluginDir string, addDirs []string, resume string) []string {
	args := []string{"--trust", "--approve-mcps"}
	if pluginDir != "" {
		args = append(args, "--plugin-dir", pluginDir)
	}
	for _, d := range addDirs {
		args = append(args, "--add-dir", d)
	}
	if resume != "" {
		args = append(args, "--resume", resume)
	}
	return args
}

// ── the run's plugin ──────────────────────────────────────────────────────────

// Plugin is the plugin directory's name. Cursor names a plugin's MCP server
// `plugin-<directory>-<server>`, so the hook reads `plugin-stackboard-<id>` back as Settings → MCP's id.
const Plugin = "stackboard"

// runsDir: per-run files live beside the DATABASE (the process ledger's rule), so a test host's temp
// STACKBOARD_DB keeps them out of ~/.stackboard.
func runsDir() string { return filepath.Join(filepath.Dir(paths.DB()), "cursor-runs") }

// runFileTTL: a plugin is read when its session starts, so one a fortnight old is from a session long
// gone (a resume rewrites its own).
const runFileTTL = 14 * 24 * time.Hour

// Run is what a task run's plugin and prompt are written from.
type Run struct {
	RunID        int64
	HookBaseURL  string
	McpServers   []pty.McpServer
	PluginDirs   []string // Settings → Skills/Plugins sources
	SystemPrompt string   // "" = none
}

// WriteRun writes the run's plugin and prompt (0600: an MCP server's env or headers can carry
// tokens) and returns the plugin dir for --plugin-dir and the prompt file for
// $STACKBOARD_CURSOR_PROMPT ("" when there is no prompt). Stale runs are pruned first.
func WriteRun(r Run) (pluginDir, promptFile string, err error) {
	root := runsDir()
	if ents, err := os.ReadDir(root); err == nil {
		cutoff := time.Now().Add(-runFileTTL)
		for _, e := range ents {
			if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
				_ = os.RemoveAll(filepath.Join(root, e.Name()))
			}
		}
	}
	dir := filepath.Join(root, strconv.FormatInt(r.RunID, 10))
	pluginDir = filepath.Join(dir, Plugin)
	if err := os.RemoveAll(dir); err != nil { // a restarted run rebuilds its own; unlinks, never follows
		return "", "", err
	}
	if err := os.MkdirAll(filepath.Join(pluginDir, ".cursor-plugin"), 0o700); err != nil {
		return "", "", err
	}
	manifest := harness.O("name", Plugin, "version", "1.0.0", "description", "StackBoard run "+strconv.FormatInt(r.RunID, 10))
	if err := write(filepath.Join(pluginDir, ".cursor-plugin", "plugin.json"), harness.JSONIndent(manifest)); err != nil {
		return "", "", err
	}
	if err := write(filepath.Join(pluginDir, ".mcp.json"), RenderMcpJSON(r)); err != nil {
		return "", "", err
	}
	if err := linkSkills(filepath.Join(pluginDir, "skills"), r.PluginDirs); err != nil {
		return "", "", err
	}
	if r.SystemPrompt != "" {
		promptFile = filepath.Join(dir, "prompt.md")
		if err := write(promptFile, r.SystemPrompt); err != nil {
			return "", "", err
		}
	}
	return pluginDir, promptFile, nil
}

func write(path, text string) error { return os.WriteFile(path, []byte(text), 0o600) }

// RenderMcpJSON is the plugin's .mcp.json: Cursor's mcpServers shape, url/headers or
// command/args/env, keyed by Settings → MCP id.
func RenderMcpJSON(r Run) string {
	servers := harness.Obj{}
	for _, s := range r.McpServers {
		if s.Transport == "http" {
			o := harness.O("url", s.URL)
			if len(s.Headers) > 0 {
				o = o.Add("headers", s.Headers)
			}
			servers = servers.Add(s.ID, o)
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
		args := s.Args
		if args == nil {
			args = []string{}
		}
		o := harness.O("command", s.Command, "args", args)
		if len(env) > 0 {
			o = o.Add("env", env)
		}
		servers = servers.Add(s.ID, o)
	}
	return harness.JSONIndent(harness.O("mcpServers", servers))
}

// linkSkills links each Settings → Skills/Plugins source under the plugin's skills/: a Claude
// plugin's skills/ folder, anything else as it is (Cursor scans for SKILL.md recursively).
func linkSkills(root string, sources []string) error {
	var dirs []string
	for _, d := range sources {
		if harness.IsDir(d) {
			dirs = append(dirs, d)
		}
	}
	if len(dirs) == 0 {
		return nil
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	for _, src := range dirs {
		link := filepath.Join(root, filepath.Base(src))
		if harness.Exists(link) {
			continue
		}
		target := src
		if harness.Exists(filepath.Join(src, "skills")) {
			target = filepath.Join(src, "skills")
		}
		if err := os.Symlink(target, link); err != nil {
			return err
		}
	}
	return nil
}

// ── the worktree's hooks ──────────────────────────────────────────────────────

// RenderHooksJSON is `.cursor/hooks.json`. The file names NO run: a hook inherits the session env
// ($STACKBOARD_RUN_ID, $HOOK_BASE_URL), so a second session in the same checkout cannot reroute the
// first, and the user's own cursor-agent there reports nothing. sessionStart and preToolUse are always
// on — the first carries the system prompt, the second the outbound guard and the document gate on
// every MCP call; a switched-off pretool-bash or session-start-report only stops the report.
func RenderHooksJSON(disabledHooks []string, exe string) string {
	disabled := map[string]bool{}
	for _, id := range disabledHooks {
		disabled[id] = true
	}
	cmd := func(event string, flags ...string) []harness.Obj {
		c := `"` + exe + `" hook cursor ` + event
		if len(flags) > 0 {
			c += " " + strings.Join(flags, " ")
		}
		return []harness.Obj{harness.O("command", c+` || echo "{}"`)}
	}
	flag := func(id, f string) []string {
		if disabled[id] {
			return []string{f}
		}
		return nil
	}
	h := harness.Obj{}
	h = h.Add("sessionStart", cmd("sessionStart", flag("session-start-report", "no-report")...))
	if !disabled["user-prompt"] {
		h = h.Add("beforeSubmitPrompt", cmd("beforeSubmitPrompt"))
	}
	h = h.Add("preToolUse", cmd("preToolUse", flag("pretool-bash", "no-bash")...))
	if !disabled["posttool-bash"] {
		h = h.Add("postToolUse", cmd("postToolUse"))
	}
	if !disabled["stop-report"] {
		h = h.Add("stop", cmd("stop", flag("stop-failure", "no-failure")...))
	}
	if !disabled["session-end"] {
		h = h.Add("sessionEnd", cmd("sessionEnd"))
	}
	if !disabled["pre-compact"] {
		h = h.Add("preCompact", cmd("preCompact"))
	}
	return harness.JSONIndent(harness.O("version", 1, "hooks", h))
}

// WriteWorkspaceHooks writes `<cwd>/.cursor/hooks.json` and lists it in `.cursor/.gitignore`, so a
// session never shows it in git status.
// ponytail: overwrites a hooks.json the repo itself tracks — none of ours does; merge if one appears.
func WriteWorkspaceHooks(cwd string, disabledHooks []string) error {
	exe, err := os.Executable()
	if err != nil {
		exe = "stackboard"
	}
	dir := filepath.Join(cwd, ".cursor")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "hooks.json"), []byte(RenderHooksJSON(disabledHooks, exe)), 0o644); err != nil {
		return err
	}
	return ignore(dir, []string{"hooks.json", ".gitignore"})
}

// ignore appends to dir/.gitignore the entries it does not mention yet.
func ignore(dir string, entries []string) error {
	path := filepath.Join(dir, ".gitignore")
	b, _ := os.ReadFile(path)
	existing := string(b)
	var add []string
	for _, e := range entries {
		if !slices.Contains(strings.Split(existing, "\n"), e) {
			add = append(add, e)
		}
	}
	if len(add) == 0 {
		return nil
	}
	if existing != "" && !strings.HasSuffix(existing, "\n") {
		existing += "\n"
	}
	return os.WriteFile(path, []byte(existing+strings.Join(add, "\n")+"\n"), 0o644)
}

// ── the transcript ────────────────────────────────────────────────────────────

// Line is one transcript.jsonl line: `{role, message: {content: [{type: text|tool_use, …}]}}`, or a
// `{type: turn_ended}` marker. Tool results and the injected context are not in it.
type Line struct {
	Type    string `json:"type"`
	Role    string `json:"role"`
	Message struct {
		Content []Block `json:"content"`
	} `json:"message"`
}

// Block is one content block.
type Block struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// ParseLine is one line, or nil when it is not a JSON object.
func ParseLine(line string) *Line {
	var l Line
	if json.Unmarshal([]byte(line), &l) != nil {
		return nil
	}
	return &l
}

// Text is the line's text blocks, joined.
func (l *Line) Text() string {
	var parts []string
	for _, b := range l.Message.Content {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

var userQuery = regexp.MustCompile(`<user_query>\s*([\s\S]*?)\s*</user_query>`)

// UserText is what the user typed: the <user_query> Cursor wraps it in (beside a <timestamp>), else
// the whole text.
func UserText(text string) string {
	if m := userQuery.FindStringSubmatch(text); m != nil {
		return strings.TrimSpace(m[1])
	}
	return strings.TrimSpace(text)
}

const (
	maxUserChars      = 4000
	maxAssistantChars = 8000
	tailBytes         = 512 << 10
)

// Exchange is the latest user request and the assistant text after it.
type Exchange struct {
	User      string `json:"user"`
	Assistant string `json:"assistant"`
}

// ExchangeFromLines is the last user turn and every assistant text after it.
func ExchangeFromLines(lines []string) *Exchange {
	at, user := -1, ""
	for i := len(lines) - 1; i >= 0; i-- {
		if l := ParseLine(lines[i]); l != nil && l.Role == "user" {
			if t := UserText(l.Text()); t != "" {
				at, user = i, t
				break
			}
		}
	}
	if at < 0 {
		return nil
	}
	var parts []string
	for _, line := range lines[at+1:] {
		if l := ParseLine(line); l != nil && l.Role == "assistant" {
			if t := strings.TrimSpace(l.Text()); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return &Exchange{User: harness.Head16(user, maxUserChars), Assistant: harness.Tail16(strings.Join(parts, "\n"), maxAssistantChars)}
}

// ExtractExchange reads a local transcript's tail: a Grok session's log when the path is in one.
func ExtractExchange(transcriptPath string) *Exchange {
	if u := GrokUpdates(transcriptPath, ""); u != "" {
		return grokExchange(harness.TailLines(u, tailBytes))
	}
	lines := harness.TailLines(transcriptPath, tailBytes)
	if lines == nil {
		return nil
	}
	return ExchangeFromLines(lines)
}
