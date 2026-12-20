// Package opencode is the OpenCode CLI backend (`opencode`, opencode.ai).
//
// opencode runs interactively in a PTY and resumes with `--session <id>`; the id (`ses_…`) is
// opencode's own, so it arrives with the plugin's SessionStart hook, which the sink records as the
// resume key. Everything per-run rides ONE config file opencode merges over the user's own
// ($OPENCODE_CONFIG): the StackBoard plugin (hooks/opencode-plugin.mjs — opencode has no hook config,
// it loads plugins in-process, as pi does extensions), the task's MCP servers, its skills and the
// system prompt (`instructions`). What the plugin needs beyond the env is a JSON file named by
// $STACKBOARD_OPENCODE_CONFIG, pi's shape. Sessions live in opencode's SQLite database, read here for
// the handoff and the judge: a session has no transcript FILE, so its id stands in for the path.
package opencode

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite, driver name "sqlite"

	"github.com/Ppvnx/StackBoard_Server/internal/harness"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// DataDir is opencode's data dir: $XDG_DATA_HOME/opencode, else ~/.local/share/opencode (every OS).
func DataDir() string {
	if v := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); v != "" {
		return filepath.Join(v, "opencode")
	}
	return filepath.Join(paths.Home(), ".local", "share", "opencode")
}

// DBPath is opencode's database: $OPENCODE_DB (relative to the data dir), else <data dir>/opencode.db.
// ponytail: a release build's file — a dev-channel build keeps opencode-<channel>.db, not looked for.
func DBPath() string {
	if v := strings.TrimSpace(os.Getenv("OPENCODE_DB")); v != "" {
		if filepath.IsAbs(v) {
			return v
		}
		return filepath.Join(DataDir(), v)
	}
	return filepath.Join(DataDir(), "opencode.db")
}

// query runs fn on a read-only handle to opencode's database; false when there is none.
// ponytail: the path rides the DSN as-is (internal/db's rule) — one containing '?' would be cut.
func query(fn func(*sql.DB) error) bool {
	p := DBPath()
	if !harness.Exists(p) {
		return false
	}
	db, err := sql.Open("sqlite", "file:"+p+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return false
	}
	defer db.Close()
	return fn(db) == nil
}

// validID keeps a session id a plain token.
var validID = regexp.MustCompile(`^ses_[A-Za-z0-9]+$`)

// IsSessionID: s is an opencode session id — what the plugin sends where a transcript path goes.
func IsSessionID(s string) bool { return validID.MatchString(s) }

// SessionExists: opencode has this session, so `--session` can reopen it.
func SessionExists(_, id string) bool {
	id = strings.TrimSpace(id)
	var one int
	return validID.MatchString(id) && query(func(db *sql.DB) error {
		return db.QueryRow(`SELECT 1 FROM session WHERE id = ?`, id).Scan(&one)
	})
}

// FindSession is the newest top-level session opened in cwd, or "": the judge's fallback when a Stop
// named none.
func FindSession(cwd string) string {
	real := cwd
	if r, err := filepath.EvalSymlinks(cwd); err == nil {
		real = r
	}
	id := ""
	query(func(db *sql.DB) error {
		return db.QueryRow(`SELECT id FROM session WHERE directory IN (?, ?) AND parent_id IS NULL
			ORDER BY time_updated DESC LIMIT 1`, cwd, real).Scan(&id)
	})
	return id
}

// LaunchArgs is opencode's argv after the launcher's cmd: the session to reopen, if any.
func LaunchArgs(resume string) []string {
	if resume == "" {
		return nil
	}
	return []string{"--session", resume}
}

// PluginPath is hooks/opencode-plugin.mjs beside the other hook scripts.
func PluginPath(hooksDir string) string { return filepath.Join(hooksDir, "opencode-plugin.mjs") }

// ── the run's config ──────────────────────────────────────────────────────────

// runsDir: per-run files live beside the DATABASE (the process ledger's rule), so a test host's temp
// STACKBOARD_DB keeps them out of ~/.stackboard.
func runsDir() string { return filepath.Join(filepath.Dir(paths.DB()), "opencode-runs") }

// runFileTTL: the config is read when the session starts, so one a fortnight old is from a session
// long gone (a resume rewrites its own).
const runFileTTL = 14 * 24 * time.Hour

// Run is what a session's config is written from. A task run has a RunID; a chat or aux pane has a
// Key and an ActivityScope instead (guard-only: the bash guard, and its activity dot).
type Run struct {
	RunID          int64
	Key            string // the file key when there is no run: chat-3, aux-12
	Resume         string // the session `--session` reopens ("" = fresh): the plugin reports it at load
	HookBaseURL    string
	PluginFile     string // hooks/opencode-plugin.mjs
	McpServers     []pty.McpServer
	PluginDirs     []string // Settings → Skills/Plugins sources
	AddDirs        []string // the task's other repos: opencode asks before touching a file outside cwd
	SystemPrompt   string   // "" = none
	DisabledHooks  []string
	ActivityScope  string // aux=<id> | chat=<id>; non-empty = guard-only
	ActivityEvents []string
	Title          string // the title the plugin gives each new top-level session ("" = opencode's own)
}

var notWord = regexp.MustCompile(`[^\w.-]`)

// WriteRun writes the session's files (0600: an MCP server's env or headers can carry tokens) and
// returns the opencode config for $OPENCODE_CONFIG and the plugin's for $STACKBOARD_OPENCODE_CONFIG.
// Stale ones are pruned first.
func WriteRun(r Run) (configFile, pluginConfig string, err error) {
	root := runsDir()
	if ents, err := os.ReadDir(root); err == nil {
		cutoff := time.Now().Add(-runFileTTL)
		for _, e := range ents {
			if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
				_ = os.RemoveAll(filepath.Join(root, e.Name()))
			}
		}
	}
	key := r.Key
	if r.RunID != 0 {
		key = strconv.FormatInt(r.RunID, 10)
	}
	dir := filepath.Join(root, notWord.ReplaceAllString(key, "_"))
	if err := os.RemoveAll(dir); err != nil { // a restarted run rebuilds its own
		return "", "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	prompt := ""
	if r.SystemPrompt != "" {
		prompt = filepath.Join(dir, "prompt.md")
		if err := write(prompt, r.SystemPrompt); err != nil {
			return "", "", err
		}
	}
	configFile, pluginConfig = filepath.Join(dir, "opencode.json"), filepath.Join(dir, "stackboard.json")
	if err := write(configFile, RenderConfig(r, prompt)); err != nil {
		return "", "", err
	}
	return configFile, pluginConfig, write(pluginConfig, renderPluginConfig(r))
}

func write(path, text string) error { return os.WriteFile(path, []byte(text), 0o600) }

// RenderConfig is the session's opencode.json: the plugin, the MCP servers (opencode's `mcp` shape,
// keyed by Settings → MCP id, the stackboard server's run pinned), the skills, the prompt file and the
// other repos allowed without a prompt (an unattended PTY cannot answer one). Auto-update is off: an
// update replaces the binary mid-boot and the session's process exits with it.
func RenderConfig(r Run, promptFile string) string {
	cfg := harness.O("$schema", "https://opencode.ai/config.json", "autoupdate", false,
		"plugin", []string{"file://" + filepath.ToSlash(r.PluginFile)})
	if len(r.McpServers) > 0 {
		servers := harness.Obj{}
		for _, s := range r.McpServers {
			if s.Transport == "http" {
				o := harness.O("type", "remote", "url", s.URL)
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
			if s.ID == "stackboard" && r.RunID != 0 { // mark_* must route by THIS run, not by cwd
				env["STACKBOARD_RUN_ID"] = strconv.FormatInt(r.RunID, 10)
				env["HOOK_BASE_URL"] = r.HookBaseURL
			}
			o := harness.O("type", "local", "command", append([]string{s.Command}, s.Args...))
			if len(env) > 0 {
				o = o.Add("environment", env)
			}
			servers = servers.Add(s.ID, o)
		}
		cfg = cfg.Add("mcp", servers)
	}
	var skills []string
	for _, d := range r.PluginDirs { // a Claude plugin's skills/ when it has one; opencode scans for SKILL.md
		if harness.Exists(filepath.Join(d, "skills")) {
			d = filepath.Join(d, "skills")
		}
		if harness.IsDir(d) {
			skills = append(skills, d)
		}
	}
	if len(skills) > 0 {
		cfg = cfg.Add("skills", harness.O("paths", skills))
	}
	if promptFile != "" {
		cfg = cfg.Add("instructions", []string{promptFile})
	}
	if len(r.AddDirs) > 0 {
		dirs := harness.Obj{}
		for _, d := range r.AddDirs {
			dirs = dirs.Add(filepath.ToSlash(filepath.Join(d, "*")), "allow")
		}
		cfg = cfg.Add("permission", harness.O("external_directory", dirs))
	}
	return harness.JSONIndent(cfg)
}

// renderPluginConfig is what the plugin reads: pi's run/guard config, plus the MCP ids opencode's
// tool names (`<server>_<tool>`) are read back against.
func renderPluginConfig(r Run) string {
	exe, _ := os.Executable()
	body := harness.O("hookBaseUrl", r.HookBaseURL, "stackboardBin", exe)
	if r.ActivityScope != "" {
		body = body.Add("guardOnly", true).Add("activityScope", r.ActivityScope).Add("activityEvents", r.ActivityEvents)
	} else {
		body = body.Add("runId", r.RunID)
	}
	if r.Resume != "" {
		body = body.Add("resume", r.Resume)
	}
	ids := []string{}
	for _, s := range r.McpServers {
		ids = append(ids, s.ID)
	}
	body = body.Add("mcpServers", ids)
	if len(r.DisabledHooks) > 0 {
		body = body.Add("disabledHooks", r.DisabledHooks)
	}
	if r.Title != "" {
		body = body.Add("title", r.Title)
	}
	return harness.JSONIndent(body)
}

// ── the conversation ──────────────────────────────────────────────────────────

// Part is one part of a message: text, a tool call with its result, reasoning, a step marker….
type Part struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	Synthetic bool   `json:"synthetic"`
	Ignored   bool   `json:"ignored"`
	Tool      string `json:"tool"`
	CallID    string `json:"callID"`
	State     struct {
		Status string          `json:"status"`
		Input  json.RawMessage `json:"input"`
		Output string          `json:"output"`
		Error  string          `json:"error"`
		Time   struct{ Start, End float64 }
	} `json:"state"`
}

// Info is the message's own record (Langfuse's turns): epoch-ms times, the model, an assistant's usage
// and error.
type Info struct {
	Role    string `json:"role"`
	ModelID string `json:"modelID"`
	Time    struct{ Created, Completed float64 }
	Tokens  struct {
		Input, Output float64
		Cache         struct{ Read, Write float64 }
	}
	Error *struct {
		Name string
		Data struct{ Message string }
	}
}

// Msg is one message and its parts, in order.
type Msg struct {
	ID    string
	Role  string
	Info  Info
	Parts []Part
}

// Text is the message's own text parts, joined: what was typed or said, not a file opencode attached.
func (m Msg) Text() string {
	var out []string
	for _, p := range m.Parts {
		if p.Type == "text" && !p.Synthetic && !p.Ignored && strings.TrimSpace(p.Text) != "" {
			out = append(out, strings.TrimSpace(p.Text))
		}
	}
	return strings.Join(out, "\n")
}

// maxMessages bounds a read: a handoff and the judge only want the conversation's end.
const maxMessages = 1000

// Messages is a session's last messages, oldest first, or nil.
func Messages(id string) []Msg {
	if !validID.MatchString(strings.TrimSpace(id)) {
		return nil
	}
	var out []Msg
	query(func(db *sql.DB) error {
		rows, err := db.Query(`SELECT m.id, m.data, COALESCE(p.data, '') FROM
			(SELECT id, data FROM message WHERE session_id = ? ORDER BY id DESC LIMIT ?) m
			LEFT JOIN part p ON p.message_id = m.id ORDER BY m.id, p.id`, strings.TrimSpace(id), maxMessages)
		if err != nil {
			return err
		}
		defer rows.Close()
		last := ""
		for rows.Next() {
			var mid, mdata, pdata string
			if rows.Scan(&mid, &mdata, &pdata) != nil {
				continue
			}
			if mid != last {
				var info Info
				_ = json.Unmarshal([]byte(mdata), &info)
				out, last = append(out, Msg{ID: mid, Role: info.Role, Info: info}), mid
			}
			var p Part
			if pdata != "" && json.Unmarshal([]byte(pdata), &p) == nil {
				out[len(out)-1].Parts = append(out[len(out)-1].Parts, p)
			}
		}
		return rows.Err()
	})
	return out
}

const (
	maxUserChars      = 4000
	maxAssistantChars = 8000
)

// Exchange is the latest user request and the assistant text after it.
type Exchange struct {
	User      string `json:"user"`
	Assistant string `json:"assistant"`
}

// ExchangeOf is the last user turn and every assistant text after it.
func ExchangeOf(msgs []Msg) *Exchange {
	at := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" && msgs[i].Text() != "" {
			at = i
			break
		}
	}
	if at < 0 {
		return nil
	}
	var parts []string
	for _, m := range msgs[at+1:] {
		if t := m.Text(); m.Role == "assistant" && t != "" {
			parts = append(parts, t)
		}
	}
	return &Exchange{User: harness.Head16(msgs[at].Text(), maxUserChars), Assistant: harness.Tail16(strings.Join(parts, "\n"), maxAssistantChars)}
}

// ExtractExchange reads a session's.
func ExtractExchange(id string) *Exchange { return ExchangeOf(Messages(id)) }
