// Package pi is the pi coding agent backend (lib/pi.ts).
//
// pi runs interactively in a PTY. A session is a JSONL file at
// `<agent dir>/sessions/--<cwd with / \ : → ->--/<timestamp>_<id>.jsonl`, and `--session-id <id>`
// opens the cwd's session with that id or creates it — so the resume key is minted by the host at
// spawn. Hooks, the outbound guard and the task's MCP servers all ride ONE extension loaded with
// `-e` (hooks/pi-extension.mjs, which stays JavaScript: pi loads it in-process); what it needs
// beyond the env is a per-run JSON file named by $STACKBOARD_PI_CONFIG.
package pi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/harness"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// AgentDir is $PI_CODING_AGENT_DIR (a leading ~/ expanded) or ~/.pi/agent.
func AgentDir() string {
	if v := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); v != "" {
		if strings.HasPrefix(v, "~/") {
			return filepath.Join(paths.Home(), v[2:])
		}
		return v
	}
	return filepath.Join(paths.Home(), ".pi", "agent")
}

var sepChars = regexp.MustCompile(`[/\\:]`)

// SessionDir is where pi files cwd's sessions — its own encoding, verbatim. pi encodes
// process.cwd(), the REAL path (macOS /tmp → /private/tmp), so a symlinked cwd is resolved first.
func SessionDir(cwd string) string {
	real, err := filepath.Abs(cwd)
	if err != nil {
		real = cwd
	}
	if r, err := filepath.EvalSymlinks(real); err == nil {
		real = r
	}
	if strings.HasPrefix(real, "/") || strings.HasPrefix(real, `\`) {
		real = real[1:]
	}
	return filepath.Join(AgentDir(), "sessions", "--"+sepChars.ReplaceAllString(real, "-")+"--")
}

// SessionFile is the file `<timestamp>_<id>.jsonl` under cwd's dir, or "".
func SessionFile(cwd, id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	dir := SessionDir(cwd)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), "_"+id+".jsonl") {
			return filepath.Join(dir, e.Name())
		}
	}
	return ""
}

// SessionExists reports whether cwd has a pi session with this id on disk.
func SessionExists(cwd, id string) bool {
	f := SessionFile(cwd, id)
	return f != "" && harness.Exists(f)
}

// LaunchArgs is pi's argv after the launcher's cmd. `--session-id` serves a fresh start AND a resume;
// `--append-system-prompt` takes a FILE, so a 120k-char prompt never touches argv. Never pass
// --no-extensions or --no-mcp: either turns off pi's built-in MCP.
func LaunchArgs(sessionID, extensionPath, promptFile string, skillPaths []string) []string {
	args := []string{"--session-id", sessionID, "-e", extensionPath}
	if promptFile != "" {
		args = append(args, "--append-system-prompt", promptFile)
	}
	for _, p := range skillPaths {
		args = append(args, "--skill", p)
	}
	return args
}

// ExtensionPath is hooks/pi-extension.mjs beside the other hook scripts.
func ExtensionPath(hooksDir string) string { return filepath.Join(hooksDir, "pi-extension.mjs") }

// runsDir: per-run files live beside the DATABASE (the process ledger's rule), so a test host's temp
// STACKBOARD_DB keeps them out of ~/.stackboard.
func runsDir() string { return filepath.Join(filepath.Dir(paths.DB()), "pi-runs") }

// runFileTTL: a config is read once, at load, so anything a fortnight old is from a session long gone.
const runFileTTL = 14 * 24 * time.Hour

// writeRunFile prunes stale run files (housekeeping, never a reason not to launch) and writes one,
// 0600: an MCP server's env or headers can carry tokens.
func writeRunFile(name, data string) (string, error) {
	dir := runsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if ents, err := os.ReadDir(dir); err == nil {
		cutoff := time.Now().Add(-runFileTTL)
		for _, e := range ents {
			if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
				_ = os.RemoveAll(filepath.Join(dir, e.Name()))
			}
		}
	}
	p := filepath.Join(dir, name)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return p, err
}

func servers(ss []pty.McpServer) []harness.Obj {
	out := make([]harness.Obj, len(ss))
	for i, s := range ss {
		out[i] = harness.ServerJSON(s)
	}
	return out
}

// RunConfig is a task run's extension config: every event goes to /api/agent-hooks/*?run=.
type RunConfig struct {
	HookBaseURL   string
	McpServers    []pty.McpServer
	DisabledHooks []string
	AddDirs       []string // pi has no --add-dir; the footer names them
	Title         string   // the session name the extension gives a /new ("" = none)
}

// WriteRunConfig writes the run's config; the path goes to the session as STACKBOARD_PI_CONFIG.
func WriteRunConfig(runID int64, c RunConfig) (string, error) {
	body := harness.O("runId", runID, "hookBaseUrl", c.HookBaseURL, "stackboardBin", bin(), "mcpServers", servers(c.McpServers))
	if len(c.AddDirs) > 0 {
		body = body.Add("addDirs", c.AddDirs)
	}
	if len(c.DisabledHooks) > 0 {
		body = body.Add("disabledHooks", c.DisabledHooks)
	}
	if c.Title != "" {
		body = body.Add("title", c.Title)
	}
	return writeRunFile(jsonInt(runID)+".json", harness.JSONIndent(body))
}

// bin is this binary: the extension runs `<bin> hook pr-deny` when the host gives no verdict.
func bin() string { p, _ := os.Executable(); return p }

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

// GuardConfig is a session that is NOT a task run (a Terminal-page chat, an aux pane): the bash
// PreToolUse goes to /api/agent-hooks/PreToolUse?guard=1 and blocks on a deny, and each of
// ActivityEvents is also posted to /api/aux-hooks/<Event>?<ActivityScope>.
type GuardConfig struct {
	HookBaseURL    string
	ActivityScope  string // aux=<id> | chat=<id>
	ActivityEvents []string
	McpServers     []pty.McpServer
}

var notWord = regexp.MustCompile(`[^\w.-]`)

// fileKey is a filename-safe key: `chat-3`, `aux-12`.
func fileKey(key string) string { return notWord.ReplaceAllString(key, "_") }

// WriteGuardConfig writes a guard-only config keyed by whatever names the session.
func WriteGuardConfig(key string, c GuardConfig) (string, error) {
	body := harness.O("guardOnly", true, "hookBaseUrl", c.HookBaseURL, "stackboardBin", bin())
	if c.ActivityScope != "" {
		body = body.Add("activityScope", c.ActivityScope)
	}
	if len(c.ActivityEvents) > 0 {
		body = body.Add("activityEvents", c.ActivityEvents)
	}
	if len(c.McpServers) > 0 {
		body = body.Add("mcpServers", servers(c.McpServers))
	}
	return writeRunFile(fileKey(key)+".json", harness.JSONIndent(body))
}

// WritePromptFile writes a session's appended system prompt (keyed by run id or a guard key).
func WritePromptFile(key, text string) (string, error) {
	return writeRunFile(fileKey(key)+".prompt.md", text)
}

// ── the judge's reader ────────────────────────────────────────────────────────

const (
	maxUserChars      = 4000
	maxAssistantChars = 8000
	tailBytes         = 512 << 10
)

// Exchange is the last user turn and the assistant text after it.
type Exchange struct {
	User      string `json:"user"`
	Assistant string `json:"assistant"`
}

// FindTranscript is the newest session file pi has for cwd, or "".
func FindTranscript(cwd string) string {
	dir := SessionDir(cwd)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best, bestT := "", time.Time{}
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return "" // TS: a stat failure ends the scan with null
		}
		if best == "" || info.ModTime().After(bestT) {
			best, bestT = filepath.Join(dir, e.Name()), info.ModTime()
		}
	}
	return best
}

type entry struct {
	Type     string          `json:"type"`
	ID       json.RawMessage `json:"id"`
	ParentID json.RawMessage `json:"parentId"`
	Message  *struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

var jstr = harness.JSString

func textOf(raw json.RawMessage) string {
	if s, ok := jstr(raw); ok {
		return s
	}
	var blocks []json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var out []string
	for _, b := range blocks {
		var blk struct {
			Type string          `json:"type"`
			Text json.RawMessage `json:"text"`
		}
		if json.Unmarshal(b, &blk) != nil || blk.Type != "text" {
			continue
		}
		if t, ok := jstr(blk.Text); ok {
			out = append(out, t)
		}
	}
	return strings.Join(out, "\n")
}

// ExtractExchange reads the last user turn and the assistant text after it on the ACTIVE branch: a
// session is a tree (id/parentId — /tree and forks branch in place), so the conversation is the path
// from the last entry back to the root, not the file's line order. The walk ends where the tail does.
func ExtractExchange(sessionFile string) *Exchange {
	lines := harness.TailLines(sessionFile, tailBytes)
	if lines == nil {
		return nil
	}
	byID := map[string]*entry{}
	var leaf *entry
	for _, line := range lines {
		var e entry
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		id, ok := jstr(e.ID)
		if !ok {
			continue // the header has no id
		}
		byID[id] = &e
		leaf = &e
	}
	var path []*entry
	seen := map[string]bool{}
	for e := leaf; e != nil; {
		id, _ := jstr(e.ID)
		if id == "" || seen[id] {
			break
		}
		seen[id] = true
		path = append(path, e)
		pid, _ := jstr(e.ParentID)
		if pid == "" {
			break
		}
		e = byID[pid]
	}
	for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
		path[i], path[j] = path[j], path[i]
	}
	at := -1
	for i := len(path) - 1; i >= 0; i-- {
		if m := path[i].Message; path[i].Type == "message" && m != nil && m.Role == "user" && strings.TrimSpace(textOf(m.Content)) != "" {
			at = i
			break
		}
	}
	if at < 0 {
		return nil
	}
	var parts []string
	for _, e := range path[at+1:] {
		if e.Type == "message" && e.Message != nil && e.Message.Role == "assistant" {
			if t := textOf(e.Message.Content); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return &Exchange{
		User:      harness.Head16(strings.TrimSpace(textOf(path[at].Message.Content)), maxUserChars),
		Assistant: harness.Tail16(strings.Join(parts, "\n"), maxAssistantChars),
	}
}
