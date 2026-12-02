// Package agy is the Google Antigravity CLI backend (lib/agy.ts).
//
// agy runs interactively in a PTY, resumes with `--conversation <id>` and takes workspace dirs with
// `--add-dir`. Its hooks are `.agents/hooks.json` in the worktree, POSTing lifecycle events to
// /api/agent-hooks/<event>; the task's MCP servers and skills ride a workspace PLUGIN beside it
// (`.agents/plugins/stackboard/`), never the global mcp_config.json — that file once carried one run
// id for every agy session. Transcripts are brain/<id>/.system_generated/logs/transcript.jsonl.
package agy

import (
	"encoding/json"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/harness"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// Home is $AGY_HOME or ~/.gemini/antigravity-cli.
func Home() string {
	if v := strings.TrimSpace(os.Getenv("AGY_HOME")); v != "" {
		return v
	}
	return filepath.Join(paths.Home(), ".gemini", "antigravity-cli")
}

// SessionExists: a conversation's database or its brain dir is on disk.
func SessionExists(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	return harness.Exists(filepath.Join(Home(), "conversations", id+".db")) || harness.Exists(filepath.Join(Home(), "brain", id))
}

// LaunchArgs is agy's argv after the launcher's cmd.
func LaunchArgs(addDirs []string, resume, settingsPath string) []string {
	args := []string{}
	for _, d := range addDirs {
		args = append(args, "--add-dir", d)
	}
	if resume != "" {
		args = append(args, "--conversation", resume)
	}
	if settingsPath != "" {
		args = append(args, "--settings", settingsPath)
	}
	return args
}

// TranscriptPath is a conversation's transcript.jsonl.
func TranscriptPath(id string) string {
	return filepath.Join(Home(), "brain", id, ".system_generated", "logs", "transcript.jsonl")
}

// ── the judge's reader ────────────────────────────────────────────────────────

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

// Step is one transcript.jsonl line, the fields StackBoard reads.
type Step struct {
	Type      string          `json:"type"`
	Source    string          `json:"source"`
	Content   json.RawMessage `json:"content"`
	ToolCalls json.RawMessage `json:"tool_calls"`
}

// ParseStep is one line, or nil when it is not JSON (or not an object).
func ParseStep(line string) *Step {
	var s Step
	if json.Unmarshal([]byte(line), &s) != nil {
		return nil
	}
	return &s
}

// Text is a step's content when it is a string, else "".
func (s *Step) Text() string {
	t, _ := harness.JSString(s.Content)
	return t
}

var userRequest = regexp.MustCompile(`<USER_REQUEST>([\s\S]*?)</USER_REQUEST>`)

// UserRequest is the text inside <USER_REQUEST>, or the whole content.
func UserRequest(content string) (string, bool) {
	if m := userRequest.FindStringSubmatch(content); m != nil {
		return m[1], true
	}
	return content, false
}

// ExchangeFromLines is the last user input and every planner response after it.
func ExchangeFromLines(lines []string) *Exchange {
	at, user := -1, ""
	for i := len(lines) - 1; i >= 0; i-- {
		o := ParseStep(lines[i])
		if o == nil || !(o.Type == "USER_INPUT" || o.Source == "USER_EXPLICIT") {
			continue
		}
		content, matched := UserRequest(o.Text())
		if matched {
			content = strings.TrimSpace(content)
		}
		if content != "" {
			at, user = i, content
			break
		}
	}
	if at < 0 {
		return nil
	}
	var parts []string
	for _, line := range lines[at+1:] {
		if o := ParseStep(line); o != nil && o.Type == "PLANNER_RESPONSE" {
			if t := o.Text(); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return &Exchange{User: harness.Head16(user, maxUserChars), Assistant: harness.Tail16(strings.Join(parts, "\n"), maxAssistantChars)}
}

// ExtractExchange reads a local transcript's tail.
func ExtractExchange(transcriptPath string) *Exchange {
	lines := harness.TailLines(transcriptPath, tailBytes)
	if lines == nil {
		return nil
	}
	return ExchangeFromLines(lines)
}

// FindTranscript is the newest transcript (of the 30 newest) whose head names cwd, else the newest.
func FindTranscript(cwd string) string {
	brain := filepath.Join(Home(), "brain")
	ents, err := os.ReadDir(brain)
	if err != nil {
		return ""
	}
	type entry struct {
		path  string
		mtime int64
	}
	var es []entry
	for _, e := range ents {
		p := filepath.Join(brain, e.Name(), ".system_generated", "logs", "transcript.jsonl")
		if st, err := os.Stat(p); err == nil {
			es = append(es, entry{p, st.ModTime().UnixNano()})
		}
	}
	slices.SortStableFunc(es, func(a, b entry) int { return int(b.mtime - a.mtime) })
	for i, e := range es {
		if i == 30 {
			break
		}
		if head, _, ok := harness.ReadTail(e.path, 16<<10); ok && head != "" && strings.Contains(head, cwd) {
			return e.path
		}
	}
	if len(es) > 0 {
		return es[0].path
	}
	return ""
}

// ── workspace config ──────────────────────────────────────────────────────────

// Plugin is the workspace plugin carrying a session's MCP servers and skills. agy namespaces a
// plugin's servers `<plugin>_<server>` and its skills `<plugin>:<skill>`.
const Plugin = "stackboard"

// Config is what a session's `.agents/` is written from.
type Config struct {
	SystemPrompt    string
	PluginDirs      []string
	McpServers      []pty.McpServer
	DisabledHooks   []string
	HooksDir        string // where agy-hook.mjs and the statusline live ("" = $STACKBOARD_HOOKS_DIR)
	HookScriptPath  string // overrides <HooksDir>/agy-hook.mjs
	StatusLine      string // overrides the statusline command
	Fullscreen      bool
	TerminalSandbox bool
}

func (c Config) hookScript() string {
	switch {
	case c.HookScriptPath != "":
		return c.HookScriptPath
	case c.HooksDir != "":
		return filepath.Join(c.HooksDir, "agy-hook.mjs")
	case os.Getenv("STACKBOARD_HOOKS_DIR") != "":
		return filepath.Join(os.Getenv("STACKBOARD_HOOKS_DIR"), "agy-hook.mjs")
	}
	wd, _ := os.Getwd()
	return filepath.Join(wd, "hooks", "agy-hook.mjs")
}

func disabledSet(ids []string) map[string]bool {
	m := map[string]bool{}
	for _, id := range ids {
		m[id] = true
	}
	return m
}

// RenderHooksJSON is `.agents/hooks.json`. agy 1.5 has six hook events — SessionStart,
// PreInvocation (≈ UserPromptSubmit), PreToolUse, PostToolUse, PostInvocation, Stop; StopFailure is
// a Stop whose terminationReason is ERROR, which agy-hook.mjs reports under that name. The file names
// NO run: a hook inherits the session env ($STACKBOARD_RUN_ID, $HOOK_BASE_URL), and a baked-in run
// let a second session in the same checkout rewrite the first one's routing.
func RenderHooksJSON(c Config) string {
	disabled := disabledSet(c.DisabledHooks)
	script := c.hookScript()
	run := func(hook, tool string) string {
		fallback := `echo "{}"`
		if hook == "PreToolUse" {
			fallback = `echo '{"decision": "allow"}'`
		}
		t := ""
		if tool != "" {
			t = " " + tool
		}
		return `node "` + script + `" ` + hook + t + " || " + fallback
	}
	flat := func(hook string) []harness.Obj {
		return []harness.Obj{harness.O("type", "command", "command", run(hook, ""))}
	}
	group := func(hook, matcher, tool string) harness.Obj {
		return harness.O("matcher", matcher, "hooks", []harness.Obj{harness.O("type", "command", "command", run(hook, tool))})
	}
	var sb harness.Obj
	if !disabled["session-start-report"] {
		sb = sb.Add("SessionStart", flat("SessionStart"))
	}
	if !disabled["user-prompt"] {
		sb = sb.Add("PreInvocation", flat("PreInvocation"))
	}
	if !disabled["stop-report"] {
		sb = sb.Add("Stop", flat("Stop"))
	}
	pre := []harness.Obj{}
	if !disabled["pretool-bash"] {
		pre = append(pre, group("PreToolUse", "run_command", "run_command"))
	}
	if !disabled["pretool-ask"] {
		pre = append(pre, group("PreToolUse", "ask_question", "ask_question"))
	}
	// The document gate on every MCP call — not toggleable, like Claude's `mcp__.*` group. The model's
	// tool is call_mcp_tool and the step type MCP_TOOL; the hook names a tool after its step type.
	pre = append(pre, group("PreToolUse", ".*mcp.*", "mcp"))
	sb = sb.Add("PreToolUse", pre)
	var post []harness.Obj
	if !disabled["posttool-bash"] {
		post = append(post, group("PostToolUse", "run_command", "run_command"))
	}
	if !disabled["posttool-ask"] {
		post = append(post, group("PostToolUse", "ask_question", "ask_question"))
	}
	if len(post) > 0 {
		sb = sb.Add("PostToolUse", post)
	}
	return harness.JSONIndent(harness.O("stackboard", sb))
}

// RenderSettingsJSON is `.agents/settings.json`: the statusline and the rendering mode. altScreenMode
// is forced both ways so the user's own setting cannot contradict the PTY model start() chose; the
// terminal sandbox is only ever written as true (off leaves the user's own setting standing).
func RenderSettingsJSON(c Config) string {
	mode := "never"
	if c.Fullscreen {
		mode = "always"
	}
	o := harness.O("altScreenMode", mode)
	if c.TerminalSandbox {
		o = o.Add("enableTerminalSandbox", true)
	}
	if disabledSet(c.DisabledHooks)["status-line"] {
		return harness.JSONIndent(o)
	}
	cmd := c.StatusLine
	if cmd == "" {
		cmd = `bash "$STACKBOARD_HOOKS_DIR/statusline-command.sh"`
		if runtime.GOOS == "windows" {
			p := "$STACKBOARD_HOOKS_DIR/statusline-command.mjs"
			if c.HooksDir != "" {
				p = filepath.Join(c.HooksDir, "statusline-command.mjs")
			}
			cmd = `node "` + p + `"`
		}
	}
	o = o.Add("statusLine", harness.O("command", cmd, "enabled", true, "stack_with_default", false))
	return harness.JSONIndent(o)
}

// WriteWorkspaceConfig writes `<cwd>/.agents/` so agy picks up the hooks, settings, system prompt,
// MCP servers and skills. A stale system_prompt.txt is deleted — it would be re-injected into every
// later session here, a carried conversation included.
func WriteWorkspaceConfig(cwd string, c Config) {
	dir := filepath.Join(cwd, ".agents")
	err := func() error {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "hooks.json"), []byte(RenderHooksJSON(c)), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(RenderSettingsJSON(c)), 0o644); err != nil {
			return err
		}
		prompt := filepath.Join(dir, "system_prompt.txt")
		if c.SystemPrompt != "" {
			if err := os.WriteFile(prompt, []byte(c.SystemPrompt), 0o644); err != nil {
				return err
			}
		} else if err := os.Remove(prompt); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := writeTaskPlugin(cwd, c.McpServers, c.PluginDirs); err != nil {
			return err
		}
		return harness.IgnoreInAgentsDir(cwd, []string{"hooks.json", "settings.json", "system_prompt.txt", "plugins.json", "plugins/" + Plugin + "/"})
	}()
	if err != nil {
		log.Printf("[agy] failed to write .agents configuration in %s: %v", cwd, err)
	}
}

// globalMcpFile is the user's own ~/.gemini/config/mcp_config.json.
func globalMcpFile() string {
	return filepath.Join(paths.Home(), ".gemini", "config", "mcp_config.json")
}

// readGlobalMcp is that file as an ordered document, or nil.
// ponytail: strict JSON — a file with comments (agy accepts JSONC) reads as none, so a same-named
// server of the user's is not deferred to, and the file is never rewritten.
func readGlobalMcp() (doc map[string]json.RawMessage, order []string, servers map[string]json.RawMessage, serverOrder []string) {
	b, err := os.ReadFile(globalMcpFile())
	if err != nil {
		return
	}
	doc, order = parseOrdered(b)
	if doc == nil {
		return
	}
	servers, serverOrder = parseOrdered(doc["mcpServers"])
	return
}

// parseOrdered reads a JSON object's members and their order; nil when b is not an object.
func parseOrdered(b []byte) (map[string]json.RawMessage, []string) {
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil || m == nil {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	var order []string
	if _, err := dec.Token(); err != nil {
		return m, nil
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			break
		}
		k, _ := t.(string)
		order = append(order, k)
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			break
		}
	}
	return m, slices.Compact(order)
}

type globalEntry struct {
	Command   *string         `json:"command"`
	Args      json.RawMessage `json:"args"`
	URL       *string         `json:"url"`
	ServerURL *string         `json:"serverUrl"`
}

func sameServer(raw json.RawMessage, s pty.McpServer) bool {
	var e globalEntry
	_ = json.Unmarshal(raw, &e)
	if s.Transport == "http" {
		u := e.URL
		if u == nil {
			u = e.ServerURL
		}
		return u != nil && *u == s.URL
	}
	if e.Command == nil || *e.Command != s.Command {
		return false
	}
	var args []any
	if len(e.Args) > 0 && string(e.Args) != "null" {
		if json.Unmarshal(e.Args, &args) != nil {
			return false
		}
	}
	want := s.Args
	if want == nil {
		want = []string{}
	}
	if args == nil {
		args = []any{}
	}
	return harness.JSON(args) == harness.JSON(want)
}

// agentState is the global agent-state entry earlier StackBoard versions wrote: the TS server.mjs of
// any checkout, or the Go binary's `mcp agent-state` subcommand.
var agentState = regexp.MustCompile(`agent-state[\\/]server\.mjs$`)

func stackboardWrote(id string, raw json.RawMessage, own []pty.McpServer) bool {
	if id == "stackboard" {
		var e struct {
			Args []any `json:"args"`
		}
		_ = json.Unmarshal(raw, &e)
		if len(e.Args) > 0 {
			first, _ := e.Args[0].(string)
			if agentState.MatchString(first) {
				return true
			}
			if len(e.Args) >= 2 && first == "mcp" && e.Args[1] == "agent-state" {
				return true
			}
		}
	}
	for _, s := range own {
		if s.ID == id && sameServer(raw, s) {
			return true
		}
	}
	return false
}

// serverEntry is one server in agy's mcp_config.json shape: url/headers/oauth.clientId (agy has no
// callback-port setting), or command/args/env.
func serverEntry(s pty.McpServer) harness.Obj {
	if s.Transport == "http" {
		o := harness.O("url", s.URL)
		if len(s.Headers) > 0 {
			o = o.Add("headers", s.Headers)
		}
		if oa := harness.ParseOAuth(s.OAuth); oa != nil && oa.ClientID != "" {
			o = o.Add("oauth", harness.O("clientId", oa.ClientID))
		}
		return o
	}
	args := s.Args
	if args == nil {
		args = []string{}
	}
	o := harness.O("command", s.Command, "args", args)
	if len(s.Env) > 0 {
		o = o.Add("env", s.Env)
	}
	return o
}

// skillDirsOf are the skill folders (each holding a SKILL.md) in a Settings → Skills source: a
// Claude plugin keeps them under skills/, a bare skill is its own.
func skillDirsOf(source string) []string {
	if harness.Exists(filepath.Join(source, "SKILL.md")) {
		return []string{source}
	}
	base := source
	if harness.Exists(filepath.Join(source, "skills")) {
		base = filepath.Join(source, "skills")
	}
	ents, err := os.ReadDir(base)
	if err != nil {
		return nil // missing, or a .zip
	}
	var out []string
	for _, e := range ents {
		if d := filepath.Join(base, e.Name()); harness.Exists(filepath.Join(d, "SKILL.md")) {
			out = append(out, d)
		}
	}
	return out
}

// writeTaskPlugin rebuilds <cwd>/.agents/plugins/stackboard/ from what this task resolves to, so a
// server or skill toggled off is gone by its next session. Skills are COPIED: agy skips a symlinked
// skill and a plugins.json entry outside the workspace. A server the user's own global config
// defines differently is left to it (the memecho-sync bridge registers there for agy).
func writeTaskPlugin(cwd string, servers []pty.McpServer, pluginDirs []string) error {
	dir := filepath.Join(cwd, ".agents", "plugins", Plugin)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	_, _, theirs, _ := readGlobalMcp()
	var mcp harness.Obj
	for _, s := range servers {
		if raw, ok := theirs[s.ID]; ok && !stackboardWrote(s.ID, raw, []pty.McpServer{s}) {
			continue
		}
		mcp = mcp.Set(s.ID, serverEntry(s)) // a repeated id overwrites in place, as in an object literal
	}
	var skills []string
	for _, d := range pluginDirs {
		skills = append(skills, skillDirsOf(d)...)
	}
	if len(mcp) == 0 && len(skills) == 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	manifest := harness.O("name", Plugin, "description", "This StackBoard task's MCP servers and skills (regenerated every launch).")
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(harness.JSONIndent(manifest)), 0o644); err != nil {
		return err
	}
	if len(mcp) > 0 {
		if err := os.WriteFile(filepath.Join(dir, "mcp_config.json"), []byte(harness.JSONIndent(harness.O("mcpServers", mcp))), 0o644); err != nil {
			return err
		}
	}
	for _, src := range skills {
		dst := filepath.Join(dir, "skills", filepath.Base(src))
		if harness.Exists(dst) {
			continue // two sources with one skill name: the first wins
		}
		if err := copyTree(src, dst); err != nil {
			return err
		}
	}
	return nil
}

// copyTree is cpSync(src, dst, {recursive, dereference}) minus any .git.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".git" && p != src {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(src, p)
		out := filepath.Join(dst, rel)
		st, err := os.Stat(p) // dereference: a symlink copies as what it points at
		if err != nil {
			return err
		}
		if st.IsDir() {
			if err := os.MkdirAll(out, 0o755); err != nil {
				return err
			}
			if d.Type()&fs.ModeSymlink != 0 { // a linked dir: WalkDir does not descend, so copy it whole
				return copyTree(p+string(filepath.Separator), out)
			}
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(out, b, st.Mode().Perm())
	})
}

// CleanGlobalMcp takes out of ~/.gemini/config/mcp_config.json what earlier StackBoard versions
// merged into it (own: every Settings → MCP server, resolved). That file is GLOBAL — a server toggled
// off for one task stayed on, and the stackboard entry carried whichever session's run id wrote it
// last. The user's own entries stay; a file that cannot be parsed is never rewritten.
func CleanGlobalMcp(own []pty.McpServer) {
	doc, order, servers, serverOrder := readGlobalMcp()
	if servers == nil {
		return
	}
	var kept harness.Obj
	for _, id := range serverOrder {
		if !stackboardWrote(id, servers[id], own) {
			kept = kept.Add(id, servers[id])
		}
	}
	if len(kept) == len(serverOrder) {
		return
	}
	if kept == nil {
		kept = harness.Obj{}
	}
	var out harness.Obj
	for _, k := range order {
		if k == "mcpServers" {
			out = out.Add(k, kept)
		} else {
			out = out.Add(k, doc[k])
		}
	}
	if err := os.WriteFile(globalMcpFile(), []byte(harness.JSONIndent(out)), 0o644); err != nil {
		log.Printf("[agy] failed to clean ~/.gemini/config/mcp_config.json: %v", err)
	}
}

// EnsureWorkspaceTrust pre-accepts agy's "Do you trust the contents of this project?" dialog for
// dirs (settings.json trustedWorkspaces under Home()).
func EnsureWorkspaceTrust(dirs []string) {
	file := filepath.Join(Home(), "settings.json")
	b, _ := os.ReadFile(file)
	doc, order := parseOrdered(b)
	if doc == nil {
		doc, order = map[string]json.RawMessage{}, nil
	}
	var trusted []string
	_ = json.Unmarshal(doc["trustedWorkspaces"], &trusted)
	changed := false
	for _, d := range dirs {
		if d != "" && !slices.Contains(trusted, d) {
			trusted = append(trusted, d)
			changed = true
		}
	}
	if !changed {
		return
	}
	var out harness.Obj
	for _, k := range order {
		if k != "trustedWorkspaces" {
			out = out.Add(k, doc[k])
		} else {
			out = out.Add(k, trusted)
		}
	}
	if !slices.Contains(order, "trustedWorkspaces") {
		out = out.Add("trustedWorkspaces", trusted)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err == nil {
		err = os.WriteFile(file, []byte(harness.JSONIndent(out)), 0o644)
		if err == nil {
			return
		}
	}
	log.Printf("[agy] failed to update trustedWorkspaces in %s", file)
}
