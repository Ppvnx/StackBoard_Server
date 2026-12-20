// Package chat is the Terminal page's ad-hoc, unmanaged chats and BBot's chat
// (lib/chat.ts): in-process PTYs, in memory only — a chat dies with the host and its id is a
// process-local counter from 1. The client keeps the pinned session uuid and re-opens the pane
// after a bounce.
package chat

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/terminal"
)

// SigkillAfter is how long a stopped chat gets to honour SIGTERM before it is SIGKILLed by pid —
// Claude's TUI sits on SIGTERM, and the old `claude` kept running beside the restarted one.
const SigkillAfter = 3 * time.Second

// ocuServer is BBot's computer use on every harness — open-computer-use's MCP server, which drives
// the host's apps through macOS Accessibility (BBot ▸ Screen mirrors it). It needs Accessibility and
// Screen Recording granted once — the Status probe `open-computer-use` files an Action Item until they are.
var ocuServer = pty.McpServer{ID: "open-computer-use", Transport: "stdio", Command: "npx",
	Args: []string{"-y", agents.OpenComputerUse, "mcp"}}

// agentSessionName is the Claude session an agent chat runs under (--name) and resumes by. Another
// harness has no names: its tabs resume by the id each reports.
var agentSessionName = map[string]string{"bbot": "BBot-chat", "bbot_triage": "BBot-triage"}

// Deps is what the chat manager reads from the rest of the host.
type Deps struct {
	DB       *sql.DB
	Bus      *bus.Bus
	Settings func() settings.Settings
	Harness  *pty.Harness
}

// Manager holds the live chats.
type Manager struct {
	d Deps

	mu       sync.Mutex
	sessions map[int64]*session
	nextID   int64
}

type session struct {
	id              int64
	repoID          *int64
	repoName        *string
	cwd             string
	agent           *string
	launcherName    string
	kind            string // the launcher's harness (agents.LauncherKind)
	taskID          *int64
	title           *string
	claudeSessionID *string
	lastUserPrompt  *string
	fullscreen      bool
	local           *daemon.Local
}

// New returns an empty manager.
func New(d Deps) *Manager {
	if d.Bus == nil {
		d.Bus = bus.Default
	}
	return &Manager{d: d, sessions: map[int64]*session{}, nextID: 1}
}

// Opts are a chat's optional spawn inputs.
type Opts struct {
	Cwd          string
	TaskID       *int64
	Title        *string
	Resume       string
	Agent        string // "bbot", "bbot_triage" or ""
	LauncherName string
	New          bool // "bbot" only: another chat beside the live one, a fresh unnamed session
}

// agentChatCwd is where an agent chat runs: a folder of its own under ~/.stackboard, never a checkout —
// a bundle's recorded `source` is the CI runner's checkout on a released build, and no repo's
// CLAUDE.md is BBot's.
func agentChatCwd(agent string) string {
	name := agent + "_chat"
	if agent == "bbot_triage" { // ponytail: its existing folder, so its sessions stay resumable
		name = agent + "-cwd"
	}
	dir := filepath.Join(paths.Dir(), name)
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

func agentSettings(s settings.Settings) *agents.Settings {
	as, err := agents.ParseSettings(settings.Stringify(s.Doc(), ""))
	if err != nil {
		return &agents.Settings{}
	}
	return as
}

// Start spawns a chat in a repo (or a task's worktree via o.Cwd), or AS a builtin agent.
func (m *Manager) Start(repoID *int64, o Opts) (*session, error) {
	s := m.d.Settings()
	as := agentSettings(s)
	var agent *agents.Agent
	if o.Agent != "" {
		for _, a := range agents.ResolveAgents(as) {
			if a.Builtin == o.Agent {
				a := a
				agent = &a
				break
			}
		}
		if agent == nil || !agent.Enabled {
			name := o.Agent
			if agent != nil {
				name = agent.Name
			}
			return nil, fmt.Errorf("%s is turned off on the Agents page", name)
		}
	}
	var repo *terminal.Repo
	if agent == nil && repoID != nil {
		r, err := terminal.GetRepo(m.d.DB, *repoID)
		if err != nil {
			return nil, err
		}
		repo = r
	}
	if agent == nil && repo == nil {
		id := "null"
		if repoID != nil {
			id = strconv.FormatInt(*repoID, 10)
		}
		return nil, fmt.Errorf("unknown repo %s", id)
	}
	cwd := o.Cwd
	if agent != nil {
		cwd = agentChatCwd(o.Agent)
	} else if cwd == "" {
		cwd = repo.Path
	}
	if _, err := os.Stat(cwd); err != nil {
		return nil, fmt.Errorf("path missing: %s", cwd)
	}
	name := o.LauncherName
	if name == "" && agent != nil {
		name = agent.LauncherName
	}
	launcher, err := as.ResolveInteractiveLauncher(name)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	// One live chat per CONVERSATION. The Triage tab and the host's triage loop each start BBot Triage when
	// they see none, and a second `--resume` of the same conversation takes its Remote Control from
	// the first ("another connection took over this session", 4090). Checked under the lock the
	// spawn below holds, so two starts landing together get the same chat. BBot Chat alone has tabs:
	// `new` opens another, and a `resume` is answered by the chat already on that conversation.
	multi := o.Agent == "bbot"
	if !multi {
		o.New = false
	}
	if agent != nil && !o.New {
		for _, s := range m.sessions {
			if s.agent == nil || *s.agent != o.Agent {
				continue
			}
			if !multi || o.Resume == "" || (s.claudeSessionID != nil && *s.claudeSessionID == o.Resume) {
				return s, nil
			}
		}
	}
	// Minted before the spawn: the hook URL carries it (?chat=$STACKBOARD_CHAT_ID).
	id := m.nextID
	m.nextID++
	exports := pty.LauncherEnv(launcher, s)
	exports.Set("STACKBOARD_CHAT_ID", strconv.FormatInt(id, 10))
	if o.Agent == "bbot_triage" {
		// The CLI proposes and refuses to act (cli.triageGuard) — and talks to THIS host, whatever its port.
		exports.Set("STACKBOARD_TRIAGE", "1")
		if hook, ok := exports.Get("HOOK_BASE_URL"); ok {
			exports.Set("STACKBOARD_URL", hook)
		}
	}
	kind := agents.LauncherKind(launcher.Type)
	// An agent's tool limits are Claude flags (BuildSessionRestraintArgs) and drop on any other harness,
	// as a task session's do. BBot Triage runs on any harness all the same: what keeps it proposing is
	// STACKBOARD_TRIAGE (the CLI refuses its writes), not its Edit/Write deny — which Bash gets round anyway.
	fullscreen := (kind == "claude" || kind == "pi") && pty.Bool(s, "terminal", "fullscreen")

	h := m.d.Harness
	// What an agent chat adds, on every harness: its servers, and on a non-Claude one its prompt (Claude's
	// is --append-system-prompt below). Each harness takes them its own way (opencode's ride its guard).
	var ac pty.AgentChat
	if o.Agent == "bbot" {
		ac.Mcp = []pty.McpServer{ocuServer}
	}
	var agentArgs []string
	if agent != nil && kind != "claude" {
		ac.Prompt = agent.SystemPrompt
		if kind != "opencode" {
			if h == nil || h.AgentArgs == nil {
				return nil, fmt.Errorf("the %s harness is not available on this host", kind)
			}
			var err error
			if agentArgs, err = h.AgentArgs(kind, fmt.Sprintf("chat-%d", id), cwd, launcher.Cmd, ac, s); err != nil {
				return nil, err
			}
		}
	}
	var claudeSessionID *string
	var args []string
	switch kind {
	case "codex": // its chat profile: the guard and the chat's last prompt; the id arrives with its SessionStart
		if h != nil && h.CodexPaneArgs != nil {
			args = h.CodexPaneArgs("chat", s)
		}
		args = append(args, agentArgs...)
		// ponytail: only an agent chat resumes — the Terminal page's Codex panes start fresh, as before.
		if agent != nil && o.Resume != "" && h != nil && h.CodexSessionExists != nil && h.CodexSessionExists(o.Resume) {
			claudeSessionID = &o.Resume
			args = append(args, "resume", o.Resume) // the subcommand goes last
		}
	case "cursor": // ponytail: no resume (nothing records a chat's id), the trust prompt skipped
		args = append([]string{"--trust"}, agentArgs...)
	case "opencode": // pi's guard: the bash guard and the chat's last prompt; the id arrives with its hooks
		if h != nil && h.OpencodeGuard != nil {
			var resumed bool
			args, resumed = h.OpencodeGuard(fmt.Sprintf("chat-%d", id), fmt.Sprintf("chat=%d", id),
				[]string{"SessionStart", "UserPromptSubmit"}, o.Resume, ac, exports)
			if resumed {
				claudeSessionID = &o.Resume
			}
		}
	case "agy": // an agent chat's id arrives with its SessionStart (hooks.Agy)
		if h != nil && h.EnsureAgyTrust != nil {
			h.EnsureAgyTrust([]string{cwd})
		}
		if o.Resume != "" && h != nil && h.AgySessionExists != nil && h.AgySessionExists(o.Resume) {
			claudeSessionID = &o.Resume
			args = []string{"--conversation", o.Resume}
		}
		args = append(args, agentArgs...)
	case "pi":
		sid := pty.NewUUID()
		if o.Resume != "" && h != nil && h.PiSessionExists != nil && h.PiSessionExists(cwd, o.Resume) {
			sid = o.Resume
		}
		claudeSessionID = &sid
		if h != nil && h.PiGuardConfig != nil {
			hook, _ := exports.Get("HOOK_BASE_URL")
			exports.Set("STACKBOARD_PI_CONFIG", h.PiGuardConfig(fmt.Sprintf("chat-%d", id), hook, fmt.Sprintf("chat=%d", id),
				[]string{"SessionStart", "UserPromptSubmit", "Stop"}, ac.Mcp)) // Stop: its Langfuse trace
		}
		if h != nil && h.PiLaunchArgs != nil {
			args = h.PiLaunchArgs(sid)
		} else {
			args = []string{"--session-id", sid}
		}
		args = append(args, agentArgs...)
		if !fullscreen {
			args = append(args, "--tui-mode", "regular")
		}
	default: // claude
		if h != nil && h.HooksConfig != nil {
			args = append(args, "--settings", h.HooksConfig("chat", launcher, s))
		}
		servers := ac.Mcp
		if pty.Bool(s, "mcp", "stackboard") {
			servers = append([]pty.McpServer{pty.StackboardMcpServer()}, servers...)
		}
		if len(servers) > 0 {
			args = append(args, "--mcp-config", pty.McpServersToJSON(servers, "", ""))
		}
		sessionName := ""
		if agent != nil && !o.New {
			sessionName = agentSessionName[o.Agent]
		}
		switch {
		case o.Resume != "" && pty.TranscriptExists(cwd, o.Resume):
			claudeSessionID = &o.Resume
			args = append(args, "--resume", o.Resume)
		case sessionName != "" && h.LocalResume(cwd, sessionName) == "resume":
			args = append(args, "--resume", sessionName) // its id arrives with the SessionStart hook
		default:
			sid := pty.NewUUID()
			claudeSessionID = &sid
			args = append(args, "--session-id", sid)
			if sessionName != "" {
				args = append(args, "--name", sessionName)
			}
		}
		if agent != nil {
			// A fresh fallback cwd has never been trusted, and the dialog defaults to "No, exit".
			pty.EnsureClaudeFolderTrust([]string{cwd}, pty.Bool(s, "token_saving", "claude_diff_panel"))
			var resolve func(string) (pty.McpServer, bool)
			if h != nil {
				resolve = h.ResolveMcp
			}
			args = append(args, "--append-system-prompt", agent.SystemPrompt)
			args = append(args, pty.BuildSessionRestraintArgs(*agent, s, kind, resolve)...)
		}
	}
	args = append(pty.RemoteControlArgs(kind, s, exports), args...)
	env := pty.SessionEnv(launcher, exports)
	if kind == "claude" {
		pty.ApplyFullscreenEnv(env, fullscreen)
	}
	file, argv := pty.BuildLaunch(launcher.Cmd, args, exports)
	rows := 32
	if fullscreen {
		rows = 24
	}
	sess := &session{id: id, cwd: cwd, launcherName: launcher.Name, kind: kind, taskID: o.TaskID, title: o.Title,
		claudeSessionID: claudeSessionID, fullscreen: fullscreen}
	if repo != nil {
		sess.repoID, sess.repoName = &repo.ID, &repo.Name
	}
	if agent != nil {
		a := o.Agent
		sess.agent = &a
		if sess.title == nil {
			n := agent.Name
			sess.title = &n
		}
	}
	local, err := daemon.StartLocal(file, argv, cwd, env, 120, rows, func(daemon.Exit) {
		m.mu.Lock()
		delete(m.sessions, id)
		m.mu.Unlock()
		// After the delete, so the refetch this causes no longer lists it.
		m.d.Bus.Emit(bus.ChatChanged, bus.ChatChangedPayload{ID: id})
	})
	if err != nil {
		return nil, err
	}
	sess.local = local
	m.sessions[id] = sess
	return sess, nil
}

// Resume starts an agent chat on one conversation again, or answers the chat already on it — an error
// when that conversation is gone, never a fresh chat in its place (claim.Service.Resume).
func (m *Manager) Resume(agent, claudeSessionID string) error {
	if !pty.TranscriptExists(agentChatCwd(agent), claudeSessionID) {
		return fmt.Errorf("conversation %s is gone", claudeSessionID)
	}
	_, err := m.Start(nil, Opts{Agent: agent, Resume: claudeSessionID})
	return err
}

func (m *Manager) get(id int64) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[id]
}

// SetLastPrompt records the pane's latest prompt (trimmed, capped 2000) and fans it out.
func (m *Manager) SetLastPrompt(id int64, text string) {
	t := strings.TrimSpace(text)
	if t == "" {
		return
	}
	t = daemon.Head16(t, 2000)
	m.mu.Lock()
	s := m.sessions[id]
	if s == nil || (s.lastUserPrompt != nil && *s.lastUserPrompt == t) {
		m.mu.Unlock()
		return
	}
	s.lastUserPrompt = &t
	m.mu.Unlock()
	m.d.Bus.Emit(bus.ChatChanged, bus.ChatChangedPayload{ID: id})
}

// ClearLastPrompt drops the bar's text after a /clear.
func (m *Manager) ClearLastPrompt(id int64) {
	m.mu.Lock()
	s := m.sessions[id]
	if s == nil || s.lastUserPrompt == nil {
		m.mu.Unlock()
		return
	}
	s.lastUserPrompt = nil
	m.mu.Unlock()
	m.d.Bus.Emit(bus.ChatChanged, bus.ChatChangedPayload{ID: id})
}

// SetClaudeSessionID re-stamps the pane's live session id from a hook (Claude rotates it on a
// /clear or a forked resume) and fans it out: the client holds the only durable copy.
func (m *Manager) SetClaudeSessionID(id int64, uuid string) {
	if uuid == "" {
		return
	}
	m.mu.Lock()
	s := m.sessions[id]
	if s == nil || (s.claudeSessionID != nil && *s.claudeSessionID == uuid) {
		m.mu.Unlock()
		return
	}
	s.claudeSessionID = &uuid
	m.mu.Unlock()
	m.d.Bus.Emit(bus.ChatChanged, bus.ChatChangedPayload{ID: id})
}

// WriteTo types data raw; false when not live.
func (m *Manager) WriteTo(id int64, data string) bool {
	s := m.get(id)
	if s == nil {
		return false
	}
	s.local.Write(data)
	return true
}

// submitEchoTimeout is how long SubmitTo waits for the pane to echo the text before it presses
// Enter blind; a var so a test can shorten it.
var submitEchoTimeout = 10 * time.Second

// NewConversation is the line that starts a fresh conversation in chat id's harness: pi's /clear only
// clears the screen, its new session is /new; every other harness's is /clear.
func (m *Manager) NewConversation(id int64) string {
	if s := m.get(id); s != nil && s.kind == "pi" {
		return "/new"
	}
	return "/clear"
}

// SubmitTo types text (pty.PasteWrap) and presses Enter once the pane has echoed it (pty.EchoOf),
// blind after submitEchoTimeout; false when not live. Enter written straight after the text lands
// in the same read, and Claude Code takes it as a newline in the composer: nothing is sent.
func (m *Manager) SubmitTo(id int64, text string) bool {
	s := m.get(id)
	if s == nil {
		return false
	}
	_, since := s.local.State()
	s.local.Write(pty.PasteWrap(text))
	echoed := pty.EchoOf(text)
	go func() {
		for deadline := time.Now().Add(submitEchoTimeout); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if buf, total := s.local.State(); total > since && echoed(daemon.Tail16(buf, int(total-since))) {
				break
			}
		}
		s.local.Write("\r")
	}()
	return true
}

// ResizeTo clamps to 20x8; false when not live.
func (m *Manager) ResizeTo(id int64, cols, rows int) bool {
	s := m.get(id)
	if s == nil {
		return false
	}
	s.local.Resize(max(20, cols), max(8, rows))
	return true
}

// Stop SIGTERMs the pane, then SIGKILLs it by pid after SigkillAfter if it is still listed.
func (m *Manager) Stop(id int64) bool {
	s := m.get(id)
	if s == nil {
		return false
	}
	if s.local.Kill(syscall.SIGTERM) != nil {
		return false
	}
	time.AfterFunc(SigkillAfter, func() {
		if m.get(id) == s {
			_ = s.local.Kill(syscall.SIGKILL) // by pid, as TS's raw process.kill; ESRCH = already gone
		}
	})
	return true
}

// Cwd is a live chat's cwd ("" when not live).
func (m *Manager) Cwd(id int64) string {
	if s := m.get(id); s != nil {
		return s.cwd
	}
	return ""
}

// Activity is the live chat PTYs for the Activity Monitor.
func (m *Manager) Activity() []ledger.LocalSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []ledger.LocalSession{}
	for _, id := range m.ids() {
		s := m.sessions[id]
		label := fmt.Sprintf("Chat %d", s.id)
		if s.title != nil {
			label = *s.title
		}
		out = append(out, ledger.LocalSession{PID: s.local.Pid(), Label: label, TaskID: s.taskID, StartedAt: s.local.StartedAt.UnixMilli()})
	}
	return out
}

func (m *Manager) ids() []int64 {
	ids := make([]int64, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Wire is a chatSchema row.
type Wire struct {
	ID              int64   `json:"id"`
	RepoID          *int64  `json:"repo_id"`
	RepoName        *string `json:"repo_name"`
	Cwd             string  `json:"cwd"`
	TaskID          *int64  `json:"task_id"`
	Title           *string `json:"title"`
	StartedAt       int64   `json:"started_at"`
	Agent           *string `json:"agent"`
	LauncherName    string  `json:"launcher_name"`
	ClaudeSessionID *string `json:"claude_session_id"`
	LastUserPrompt  *string `json:"last_user_prompt"`
}

func (s *session) wire() Wire {
	return Wire{s.id, s.repoID, s.repoName, s.cwd, s.taskID, s.title, s.local.StartedAt.UnixMilli(), s.agent,
		s.launcherName, s.claudeSessionID, s.lastUserPrompt}
}

// List is every live chat.
func (m *Manager) List() []Wire {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Wire{}
	for _, id := range m.ids() {
		out = append(out, m.sessions[id].wire())
	}
	return out
}

// ── terminal.Source ───────────────────────────────────────────────────────

func (m *Manager) State(id int64) *terminal.State {
	s := m.get(id)
	if s == nil {
		return nil
	}
	data, off := s.local.State()
	return &terminal.State{Data: data, Offset: off, Running: true, Fullscreen: s.fullscreen}
}

func (m *Manager) Subscribe(id int64, onChunk func(terminal.Chunk), onExit func(string)) func() {
	s := m.get(id)
	if s == nil {
		return func() {}
	}
	return s.local.Subscribe(func(d string, off int64) { onChunk(terminal.Chunk{Data: d, Offset: off}) }, func() { onExit("stopped") })
}

func (m *Manager) Write(id int64, data string)     { m.WriteTo(id, data) }
func (m *Manager) Resize(id int64, cols, rows int) { m.ResizeTo(id, cols, rows) }
