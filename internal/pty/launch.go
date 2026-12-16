package pty

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
	"github.com/Ppvnx/StackBoard_Server/internal/procname"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The launch helpers every interactive spawn shares (lib/pty.ts): the managed run, the aux panes,
// the chats and the Manager pool build their command line, env and argv through these, so every
// Claude session — tracked or not — renders and scrolls the same.

// SystemPrompt is appended to every Claude session while the stackboard MCP server is on: it tells
// the agent about the mark_* tools.
const SystemPrompt = "The StackBoard MCP server exposes tools to declare the current state of your " +
	"task on the kanban. Each takes a short `reason` that's shown to the user next " +
	"to the column. Call them when the listed condition is true and you want the " +
	"lane to reflect it: " +
	"`mark_awaiting_user_action` — the next step needs the user to DO something out-of-band " +
	"(paste a credential, run an interactive login, approve in browser, restart a " +
	"service, edit a file outside the repo, install a tool, configure a secret, etc.); " +
	"`mark_awaiting_feedback` — you've asked the user a clarifying question in prose " +
	"(prefer AskUserQuestion when posing a structured question — that auto-moves the " +
	"lane); " +
	"`mark_in_review` — you opened or updated a PR and the next milestone is human " +
	"review; " +
	"`mark_in_testing` — you kicked off a long-running test/CI/staging run and are " +
	"waiting on its result; " +
	"`mark_pending_done` — you believe the work is complete and ready for the user " +
	"to verify and drag to Done. " +
	"Don't call multiple at once; pick the most accurate one for the next milestone. " +
	"If none apply, just stop — the judge will classify automatically."

// McpServer is a resolved MCP server, as --mcp-config carries it (lib/tasks.ts ResolvedMcpServer).
type McpServer struct {
	ID        string
	Transport string // "stdio" | "http"
	Command   string
	Args      []string
	Env       map[string]string
	URL       string
	Headers   map[string]string
	OAuth     json.RawMessage
}

// StackboardMcpServer is the built-in kanban-control stdio server.
// ponytail: the Go host serves it as `stackboard mcp agent-state` (agent-driver's port).
func StackboardMcpServer() McpServer {
	exe, err := os.Executable()
	if err != nil {
		exe = "stackboard"
	}
	return McpServer{ID: "stackboard", Transport: "stdio", Command: exe, Args: []string{"mcp", "agent-state"}}
}

// McpServersToJSON serialises servers into the --mcp-config JSON, keys in the order TS writes them.
// For a remote session the stackboard server runs the binary shipped there (stackboardBin) with
// --remote, and
// playwright becomes an http entry so its browser runs locally.
func McpServersToJSON(servers []McpServer, stackboardBin, playwrightURL string) string {
	var b bytes.Buffer
	b.WriteString(`{"mcpServers":{`)
	for i, s := range servers {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(jsonText(s.ID))
		b.WriteByte(':')
		switch {
		case s.ID == "playwright" && playwrightURL != "":
			b.WriteString(`{"type":"http","url":`)
			b.Write(jsonText(playwrightURL))
			b.WriteByte('}')
		case s.Transport == "http":
			b.WriteString(`{"type":"http","url":`)
			b.Write(jsonText(s.URL))
			if s.Headers != nil {
				b.WriteString(`,"headers":`)
				b.Write(jsonText(s.Headers))
			}
			if len(s.OAuth) > 0 && string(s.OAuth) != "null" {
				b.WriteString(`,"oauth":`)
				b.Write(s.OAuth)
			}
			b.WriteByte('}')
		default:
			cmd, args := s.Command, s.Args
			if s.ID == "stackboard" && stackboardBin != "" {
				cmd = stackboardBin
				args = append(args[:len(args):len(args)], "--remote") // no host-path tools there
			}
			if args == nil {
				args = []string{}
			}
			b.WriteString(`{"command":`)
			b.Write(jsonText(cmd))
			b.WriteString(`,"args":`)
			b.Write(jsonText(args))
			if s.Env != nil {
				b.WriteString(`,"env":`)
				b.Write(jsonText(s.Env))
			}
			b.WriteByte('}')
		}
	}
	b.WriteString(`}}`)
	return b.String()
}

// jsonText is JSON.stringify of v (no HTML escaping).
func jsonText(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// BuildSessionRestraintArgs is a session agent's launch restraints (Claude only): its MCP allowlist
// (+ strict), the skills/plugins it picks, and its tool allow/deny lists. resolve turns a Settings →
// MCP id into a launchable server.
func BuildSessionRestraintArgs(a agents.Agent, s settings.Settings, kind string, resolve func(id string) (McpServer, bool)) []string {
	if kind != "claude" {
		return nil
	}
	var args []string
	var ids []string
	for id, on := range a.MCP {
		if on {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids) // ponytail: map order; TS iterates the agent's stored key order
	var servers []McpServer
	for _, id := range ids {
		if id == "stackboard" {
			servers = append(servers, StackboardMcpServer())
		} else if resolve != nil {
			if r, ok := resolve(id); ok {
				servers = append(servers, r)
			}
		}
	}
	if len(servers) > 0 {
		args = append(args, "--mcp-config", McpServersToJSON(servers, "", ""), "--strict-mcp-config")
	}
	var picked struct{ Skills, Plugins map[string]bool }
	if a.Extras != nil {
		b, _ := json.Marshal(a.Extras)
		_ = json.Unmarshal(b, &picked)
	}
	for _, grp := range []struct {
		key  string
		pick map[string]bool
	}{{"skills", picked.Skills}, {"plugins", picked.Plugins}} {
		entries, _ := s.Lookup(grp.key, "entries").([]any)
		for _, e := range entries {
			o, _ := e.(*settings.Obj)
			if o == nil {
				continue
			}
			id, _ := o.Get("id").(string)
			src, _ := o.Get("source").(string)
			k, _ := o.Get("kind").(string)
			if !grp.pick[id] || strings.TrimSpace(src) == "" {
				continue
			}
			flag := "--plugin-dir"
			if k == "url" {
				flag = "--plugin-url"
			}
			args = append(args, flag, src)
		}
	}
	if allow := nonEmpty(a.Tools); len(allow) > 0 {
		args = append(args, "--allowedTools", strings.Join(allow, ","))
	}
	if deny := nonEmpty(a.DisallowedTools); len(deny) > 0 {
		args = append(args, "--disallowedTools", strings.Join(deny, ","))
	}
	return args
}

func nonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

var (
	ansiCSI = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]")
	ansiOSC = regexp.MustCompile("\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)")
)

// StripAnsiForScan strips SGR/cursor CSI and OSC sequences so a text scan matches across styling.
// Match-only: the replay buffer keeps its escapes.
func StripAnsiForScan(s string) string {
	return ansiOSC.ReplaceAllString(ansiCSI.ReplaceAllString(s, ""), "")
}

// pasteWrapMinBytes: the tty hands the TUI at most 1022 bytes per read and a busy composer keeps
// only the LAST read — so a message past 1000 UTF-8 bytes is written as one bracketed paste.
const pasteWrapMinBytes = 1000

// PasteWrap wraps text over 1000 UTF-8 bytes in bracketed-paste markers; a one-read write (a slash
// command) keeps its typed semantics.
func PasteWrap(text string) string {
	if len(text) > pasteWrapMinBytes {
		return "\x1b[200~" + text + "\x1b[201~"
	}
	return text
}

// buildLaunchLine is `export K='v'; …; exec <cmd> <quoted args>`.
func buildLaunchLine(cmd string, args []string, env [][2]string) string {
	line := strings.TrimSpace(cmd)
	if line == "" {
		line = "claude"
	}
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = platform.ShellQuote(a)
	}
	if len(q) > 0 {
		line += " " + strings.Join(q, " ")
	}
	if len(env) == 0 {
		return line
	}
	ex := make([]string, len(env))
	for i, kv := range env {
		ex[i] = "export " + kv[0] + "=" + platform.ShellQuote(kv[1])
	}
	return strings.Join(ex, "; ") + "; exec " + line
}

// Env is an ordered env (insertion order, as a JS object keeps it) — the launch line exports it.
type Env struct {
	keys []string
	vals map[string]string
}

// NewEnv returns an empty ordered env.
func NewEnv() *Env { return &Env{vals: map[string]string{}} }

// Set sets k (keeping its first position).
func (e *Env) Set(k, v string) {
	if _, ok := e.vals[k]; !ok {
		e.keys = append(e.keys, k)
	}
	e.vals[k] = v
}

// Get reads k.
func (e *Env) Get(k string) (string, bool) { v, ok := e.vals[k]; return v, ok }

// Delete removes k.
func (e *Env) Delete(k string) {
	if _, ok := e.vals[k]; !ok {
		return
	}
	delete(e.vals, k)
	for i, x := range e.keys {
		if x == k {
			e.keys = append(e.keys[:i:i], e.keys[i+1:]...)
			break
		}
	}
}

// Pairs is the env in order.
func (e *Env) Pairs() [][2]string {
	out := make([][2]string, len(e.keys))
	for i, k := range e.keys {
		out[i] = [2]string{k, e.vals[k]}
	}
	return out
}

// Map is a copy as a plain map.
func (e *Env) Map() map[string]string {
	m := make(map[string]string, len(e.keys))
	for k, v := range e.vals {
		m[k] = v
	}
	return m
}

var leadWord = regexp.MustCompile(`^(\S+)([\s\S]*)$`)

// BuildLaunch is the spawn target for a local session: `bash -c "<export line>; exec <cmd> <args>"`,
// the command's leading word exec'd through the "StackBoard Sessions" hardlink (one per command) so
// Activity Monitor names it — with DISABLE_AUTOUPDATER=1 then, since under the link claude no longer
// sees its own install path and would run the wrong updater.
func BuildLaunch(cmd string, args []string, env *Env) (string, []string) {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		trimmed = "claude"
	}
	m := leadWord.FindStringSubmatch(trimmed)
	word, rest := m[1], m[2]
	line := trimmed
	pairs := env.Pairs()
	if bin := procname.FindOnPath(word, os.Getenv("PATH")); bin != "" {
		if named := procname.NamedExec(bin, procname.SessionProcessName, procname.SessionLinkDir(paths.Bin(), word)); named != bin {
			line = platform.ShellQuote(named) + rest
			// {DISABLE_AUTOUPDATER: "1", ...env}: first in the line, the launcher's own value winning.
			v, ok := env.Get("DISABLE_AUTOUPDATER")
			if !ok {
				v = "1"
			}
			pairs = [][2]string{{"DISABLE_AUTOUPDATER", v}}
			for _, kv := range env.Pairs() {
				if kv[0] != "DISABLE_AUTOUPDATER" {
					pairs = append(pairs, kv)
				}
			}
		}
	}
	return "bash", []string{"-c", buildLaunchLine(line, args, pairs)}
}

// BuildRemoteLaunch runs the same line on host over ssh -tt, under the remote LOGIN shell, with a cd
// that aborts the launch (never falls through to $HOME) when the workdir is missing. No hardlink:
// it does not exist on the other machine.
func BuildRemoteLaunch(host, cwd, cmd string, args []string, env *Env) (string, []string) {
	line := buildLaunchLine(cmd, args, env.Pairs())
	guarded := "cd " + platform.ShellQuote(cwd) + " || { " +
		`echo "stackboard: remote workdir ` + cwd + ` is missing — reprovision the task's worktree" 1>&2; ` +
		"exit 1; }"
	remote := `exec "$SHELL" -lc ` + platform.ShellQuote(guarded+"; "+line)
	return "ssh", append(append(platform.SSHControlOpts(), "-tt", host), remote)
}

// ApplyFullscreenEnv is Claude's alt-screen decision: on → the flicker-free full-repaint renderer
// (a client rebuilding the screen from the last 256 KiB must not replay a stale row as blank); off →
// the classic inline renderer whatever the user's own tui setting says.
func ApplyFullscreenEnv(env map[string]string, on bool) {
	if on {
		env["CLAUDE_CODE_NO_FLICKER"] = "1"
		env["CLAUDE_CODE_ALT_SCREEN_FULL_REPAINT"] = "1"
	} else {
		env["CLAUDE_CODE_DISABLE_ALTERNATE_SCREEN"] = "1"
	}
}

// RemoteControlArgs is `--remote-control` for the harnesses that take it per session, when that
// harness's toggle is on — always FIRST in argv (Claude's flag takes an optional NAME that would eat
// the next word). Also stamps STACKBOARD_REMOTE_CONTROL for the statusline's [R].
func RemoteControlArgs(kind string, s settings.Settings, env *Env) []string {
	on := false
	switch kind {
	case "claude":
		on = Bool(s, "terminal", "remote_control")
	case "agy":
		on = Bool(s, "agy", "remote_control")
	}
	if !on {
		return nil
	}
	env.Set("STACKBOARD_REMOTE_CONTROL", "1")
	return []string{"--remote-control"}
}

// LauncherEnv is what every spawned session gets exported in its launch line (stackboardLauncherEnv):
// the launcher's env, the hook callback, the hooks dir, todo tools, the pinned auth token, the 1-hour
// cache toggle and the Atlassian credential.
func LauncherEnv(l agents.EffectiveLauncher, s settings.Settings) *Env {
	env := NewEnv()
	for _, k := range sortedKeys(l.Env) {
		env.Set(k, l.Env[k])
	}
	hook := os.Getenv("STACKBOARD_HOOK_URL")
	if _, set := os.LookupEnv("STACKBOARD_HOOK_URL"); !set {
		port := os.Getenv("PORT")
		if port == "" {
			port = "8442"
		}
		hook = "http://localhost:" + port
	}
	env.Set("HOOK_BASE_URL", hook)
	env.Set("STACKBOARD_HOOKS_DIR", paths.HooksDir(paths.Root()))
	env.Set("STACKBOARD_LAUNCHER_NAME", l.Name)
	env.Set("CLAUDE_CODE_ENABLE_TODO_TOOLS", "1")
	// A launcher token means "run as THIS account": ANTHROPIC_AUTH_TOKEN outranks the stored /login.
	if tok, _ := env.Get("CLAUDE_CODE_OAUTH_TOKEN"); tok != "" {
		if cur, _ := env.Get("ANTHROPIC_AUTH_TOKEN"); cur == "" {
			env.Set("ANTHROPIC_AUTH_TOKEN", tok)
		}
	}
	if Bool(s, "token_saving", "cache_1h") {
		env.Set("ENABLE_PROMPT_CACHING_1H", "1")
		env.Set("ENABLE_PROMPT_CACHING_1H_BEDROCK", "1")
	}
	host, email, tok := Str(s, "jira", "host"), Str(s, "jira", "email"), Str(s, "jira", "api_token")
	if host != "" && email != "" && tok != "" {
		env.Set("JIRA_API_TOKEN", tok)
		env.Set("JIRA_EMAIL", email)
		env.Set("JIRA_HOST", strings.TrimRight(host, "/"))
	}
	return env
}

// sortedKeys: a launcher env is a stored JSON object; Go maps lose its order, so export it sorted.
// ponytail: an export line's order never changes what the session sees.
func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// SpawnProcessEnv is the ambient env a spawn starts from, its PATH widened by the login shell's
// (platform.WithLoginPath); a launcher with reset_local_env drops the
// inherited Anthropic credentials (a shell-profile export must not pin every session to it).
func SpawnProcessEnv(l agents.EffectiveLauncher) map[string]string {
	env := platform.EnvMap()
	env["PATH"] = platform.WithLoginPath(runtime.GOOS, env["PATH"])
	if l.ResetLocalEnv {
		for _, k := range []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"} {
			delete(env, k)
		}
	}
	return env
}

// SessionEnv is a session's process env: the ambient env, the launcher exports, TERM/COLORTERM, and
// NODE_ENV dropped (an inherited production mode makes npm in a worktree skip devDependencies).
func SessionEnv(l agents.EffectiveLauncher, exports *Env) map[string]string {
	env := SpawnProcessEnv(l)
	for _, kv := range exports.Pairs() {
		env[kv[0]] = kv[1]
	}
	env["TERM"] = "xterm-256color"
	env["COLORTERM"] = "truecolor"
	delete(env, "NODE_ENV")
	return env
}

// EnsureClaudeFolderTrust pre-accepts Claude's folder-trust dialog for dirs (and turns the diff side
// panel off unless diffPanel), and switches on Claude's built-in MCP servers named in mcp there — what
// `/mcp` → Enable writes, unless the user has since disabled one there. Read ~/.claude.json fresh, set
// only those keys, write nothing when unchanged, tmp + rename. A missing or unparseable file is left alone.
func EnsureClaudeFolderTrust(dirs []string, diffPanel bool, mcp ...string) {
	path := filepath.Join(paths.Home(), ".claude.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	v, err := settings.Parse(raw)
	cfg, ok := v.(*settings.Obj)
	if err != nil || !ok {
		return
	}
	changed := false
	projects, _ := cfg.Get("projects").(*settings.Obj)
	if projects == nil {
		projects = settings.NewObj()
		cfg.Set("projects", projects)
	}
	for _, d := range dirs {
		entry, _ := projects.Get(d).(*settings.Obj)
		if entry == nil {
			entry = settings.NewObj()
			projects.Set(d, entry)
		}
		if entry.Get("hasTrustDialogAccepted") != true {
			entry.Set("hasTrustDialogAccepted", true)
			changed = true
		}
		on, _ := entry.Get("enabledMcpServers").([]any)
		off, _ := entry.Get("disabledMcpServers").([]any)
		for _, name := range mcp {
			if !slices.Contains(on, any(name)) && !slices.Contains(off, any(name)) {
				on = append(on, name)
				entry.Set("enabledMcpServers", on)
				changed = true
			}
		}
	}
	if !diffPanel && cfg.Get("diffSidebarOpen") != false {
		cfg.Set("diffSidebarOpen", false)
		changed = true
	}
	if !changed {
		return
	}
	tmp := path + ".sb-trust." + strconv.Itoa(os.Getpid()) + ".tmp"
	if err := os.WriteFile(tmp, settings.Stringify(cfg, "  "), 0o600); err != nil {
		log.Printf("[pty.start] failed to pre-trust folder(s) %v: %v", dirs, err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		log.Printf("[pty.start] failed to pre-trust folder(s) %v: %v", dirs, err)
	}
}

// PoolDirForCwd is Claude's transcript pool for a cwd: the dir Claude itself reported for it when that
// is not the guess (LearnPoolDir), else ~/.claude/projects/<git.EncodeCwd(cwd)>.
func PoolDirForCwd(cwd string) string {
	if d := learnedPoolDir(cwd); d != "" {
		return d
	}
	return guessPoolDir(cwd)
}

func guessPoolDir(cwd string) string {
	return filepath.Join(paths.Home(), ".claude", "projects", git.EncodeCwd(cwd))
}

// TranscriptExists: `--resume <uuid>` on an unknown id pops a picker, so resume only what exists.
func TranscriptExists(cwd, uuid string) bool {
	_, err := os.Stat(filepath.Join(PoolDirForCwd(cwd), uuid+".jsonl"))
	return err == nil
}

// Bool, Num and Str read one normalised settings leaf (zero when absent).
func Bool(s settings.Settings, path ...string) bool { b, _ := s.Lookup(path...).(bool); return b }
func Num(s settings.Settings, path ...string) float64 {
	f, _ := s.Lookup(path...).(float64)
	return f
}
func Str(s settings.Settings, path ...string) string { v, _ := s.Lookup(path...).(string); return v }
