// Package chat is the Terminal page's ad-hoc, unmanaged chats and BBot's chat (lib/chat.ts). Durable
// like a task's run: the PTY lives on the daemon under chatKey(id) and a chat_session row holds it, so
// a host restart or an upgrade re-attaches the same process (ReattachAll). When the daemon itself is
// gone (a reboot) an agent chat starts again on its own launcher, resuming its conversation; a
// Terminal page chat is re-opened by the client from its workspace.
package chat

import (
	"database/sql"
	"fmt"
	"log"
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
	Daemon   *daemon.Client // nil = in-process PTYs that die with the host (tests)
}

// Manager holds the live chats.
type Manager struct {
	d Deps

	mu       sync.Mutex
	sessions map[int64]*session
	table    sync.Once
	boot     chan struct{} // closed once the boot re-attach is done; Start waits on it (HoldForReattach)
}

// chatKey is a chat's daemon key: far below every aux pane's (-aux id), as runs are above zero.
func chatKey(id int64) int64 { return -(1 << 40) - id }

// term is a chat's PTY: on the daemon (Durable) or, without one, in this process (Local).
type term interface {
	Subscribe(onData func(data string, offset int64), onExit func()) func()
	State() (string, int64)
	Pid() int
	Write(data string)
	Resize(cols, rows int)
	Kill(sig syscall.Signal) error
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
	continues       *string // the conversation it carried over from another harness (a resume that crossed one)
	lastUserPrompt  *string
	fullscreen      bool
	startedAt       time.Time
	local           term
	draft           string   // the composer as the user's keystrokes left it (pty.Composer)
	outbox          []string // Send's lines not yet submitted
	pumping         bool
}

// New returns an empty manager.
func New(d Deps) *Manager {
	if d.Bus == nil {
		d.Bus = bus.Default
	}
	boot := make(chan struct{})
	close(boot)
	return &Manager{d: d, sessions: map[int64]*session{}, boot: boot}
}

// HoldForReattach makes Start wait for ReattachAll — called at boot before serving, so a client or
// the triage loop asking for BBot before its chat is re-attached gets that chat, not a second one.
func (m *Manager) HoldForReattach() { m.boot = make(chan struct{}) }

const rowCols = `id, repo_id, repo_name, cwd, task_id, title, agent, launcher_name, kind, claude_session_id,
  last_user_prompt, fullscreen, started_at`

func (m *Manager) ensureTable() {
	m.table.Do(func() {
		// AUTOINCREMENT: an id is never reused, so a claim's chat_id names one chat for good.
		if _, err := m.d.DB.Exec(`CREATE TABLE IF NOT EXISTS chat_session (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      repo_id INTEGER, repo_name TEXT, cwd TEXT NOT NULL DEFAULT '', task_id INTEGER, title TEXT, agent TEXT,
      launcher_name TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT '', claude_session_id TEXT,
      last_user_prompt TEXT, fullscreen INTEGER NOT NULL DEFAULT 0, started_at INTEGER NOT NULL DEFAULT 0
    )`); err != nil {
			log.Printf("[chat] chat_session: %v", err)
		}
	})
}

func (m *Manager) exec(q string, args ...any) {
	if _, err := m.d.DB.Exec(q, args...); err != nil {
		log.Printf("[chat] %v", err)
	}
}

// save writes a chat's row whole.
func (m *Manager) save(s *session) {
	m.exec(`UPDATE chat_session SET repo_id = ?, repo_name = ?, cwd = ?, task_id = ?, title = ?, agent = ?, launcher_name = ?,
    kind = ?, claude_session_id = ?, last_user_prompt = ?, fullscreen = ?, started_at = ? WHERE id = ?`,
		s.repoID, s.repoName, s.cwd, s.taskID, s.title, s.agent, s.launcherName, s.kind, s.claudeSessionID,
		s.lastUserPrompt, s.fullscreen, s.startedAt.UnixMilli(), s.id)
}

func (m *Manager) rows() []*session {
	m.ensureTable()
	rs, err := m.d.DB.Query(`SELECT ` + rowCols + ` FROM chat_session ORDER BY id`)
	if err != nil {
		log.Printf("[chat] rows: %v", err)
		return nil
	}
	defer rs.Close()
	var out []*session
	for rs.Next() {
		s := &session{}
		var started int64
		if rs.Scan(&s.id, &s.repoID, &s.repoName, &s.cwd, &s.taskID, &s.title, &s.agent, &s.launcherName, &s.kind,
			&s.claudeSessionID, &s.lastUserPrompt, &s.fullscreen, &started) == nil {
			s.startedAt = time.UnixMilli(started)
			out = append(out, s)
		}
	}
	return out
}

// exited forgets a chat whose PTY ended: its row and its entry.
func (m *Manager) exited(id int64) {
	m.mu.Lock()
	delete(m.sessions, id)
	m.mu.Unlock()
	m.exec(`DELETE FROM chat_session WHERE id = ?`, id)
	// After the delete, so the refetch this causes no longer lists it.
	m.d.Bus.Emit(bus.ChatChanged, bus.ChatChangedPayload{ID: id})
}

// ReattachAll adopts the chats the daemon kept alive across a host restart; a row the daemon no
// longer holds (it died — a reboot) is dropped, an agent chat's started again on its launcher,
// resuming its conversation. Idempotent; releases HoldForReattach.
func (m *Manager) ReattachAll() {
	defer func() {
		m.mu.Lock()
		select {
		case <-m.boot:
		default:
			close(m.boot)
		}
		m.mu.Unlock()
	}()
	if m.d.Daemon == nil {
		return
	}
	infos := m.d.Daemon.List()
	if infos == nil { // ponytail: unanswered is unknown, not empty — the rows wait for the next restore
		return
	}
	held := map[int64]daemon.SessionInfo{}
	for _, in := range infos {
		held[in.Key] = in
	}
	n := 0
	for _, r := range m.rows() {
		if m.get(r.id) != nil {
			continue
		}
		if in, ok := held[chatKey(r.id)]; ok {
			id := r.id
			r.local = m.d.Daemon.AttachDurable(in.Key, in.Pid, func(daemon.Exit) { m.exited(id) })
			m.mu.Lock()
			m.sessions[id] = r
			m.mu.Unlock()
			n++
			continue
		}
		m.exec(`DELETE FROM chat_session WHERE id = ?`, r.id)
		if r.agent == nil {
			continue
		}
		o := Opts{Agent: *r.agent, LauncherName: r.launcherName, Title: r.title}
		if r.claudeSessionID != nil {
			o.Resume = *r.claudeSessionID
		}
		if _, err := m.start(nil, o); err != nil {
			log.Printf("[chat.reattach] %s chat %d: %v", *r.agent, r.id, err)
		}
	}
	if n > 0 {
		log.Printf("[chat.reattach] re-attached %d live chat(s)", n)
	}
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
	<-m.boot
	return m.start(repoID, o)
}

func (m *Manager) start(repoID *int64, o Opts) (*session, error) {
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
			if !multi || o.Resume == "" || (s.claudeSessionID != nil && *s.claudeSessionID == o.Resume) ||
				(s.continues != nil && *s.continues == o.Resume) {
				return s, nil
			}
		}
	}
	// Minted before the spawn: the hook URL carries it (?chat=$STACKBOARD_CHAT_ID).
	m.ensureTable()
	res, err := m.d.DB.Exec(`INSERT INTO chat_session (cwd) VALUES (?)`, cwd)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	spawned := false
	defer func() {
		if !spawned {
			m.exec(`DELETE FROM chat_session WHERE id = ?`, id)
		}
	}()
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
	// A conversation resumed on another harness than the launcher resolves to now (a waterfall moved on, or
	// the agent's launcher was edited) is CARRIED over, as a task's is on a swap, and the chat continues
	// it: the claims and the client's tab follow it to its new id (claim.holder, Wire.Continues).
	var continues *string
	var prompt string
	if agent != nil {
		prompt = agent.SystemPrompt
		if from := convKind(h, cwd, o.Resume); o.Resume != "" && from != "" && from != kind {
			c := o.Resume
			continues, o.Resume = &c, ""
			if h != nil && h.Handoff != nil {
				if out := h.Handoff(pty.HandoffIn{FromKind: from, ToKind: kind, SessionID: c, Label: agent.Name + " (" + from + ")",
					Cwd: cwd, PoolDir: pty.PoolDirForCwd(cwd), Title: agent.Name}); out != nil {
					o.Resume = out.ResumeKey // →claude, codex, pi; the others take the text in their prompt
					if out.SystemPrompt != "" {
						prompt += "\n\n" + out.SystemPrompt
					}
				}
			}
			log.Printf("[chat] %s conversation %s crossed %s→%s; continuing as %q", o.Agent, c, from, kind, o.Resume)
		}
	}
	var agentArgs []string
	if agent != nil && kind != "claude" {
		ac.Prompt = prompt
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
		if agent != nil && !o.New && continues == nil {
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
			args = append(args, "--append-system-prompt", prompt)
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
		claudeSessionID: claudeSessionID, continues: continues, fullscreen: fullscreen, startedAt: time.Now()}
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
	onExit := func(daemon.Exit) { m.exited(id) }
	if m.d.Daemon != nil {
		var taskID int64
		if o.TaskID != nil {
			taskID = *o.TaskID
		}
		sess.local = m.d.Daemon.StartDurable(chatKey(id), daemon.SpawnSpec{File: file, Args: argv, Cwd: cwd, Env: env,
			Cols: 120, Rows: rows, Meta: daemon.Meta{TaskID: taskID, Cwd: cwd, Fullscreen: &fullscreen, Kind: kind}}, onExit)
	} else {
		local, err := daemon.StartLocal(file, argv, cwd, env, 120, rows, onExit)
		if err != nil {
			return nil, err
		}
		sess.local = local
	}
	spawned = true
	m.sessions[id] = sess
	m.save(sess)
	return sess, nil
}

// convKind is the harness holding an agent chat's conversation on disk, "" when none does.
func convKind(h *pty.Harness, cwd, id string) string {
	switch {
	case id == "":
		return ""
	case pty.TranscriptExists(cwd, id):
		return "claude"
	case h == nil:
		return ""
	case h.AgySessionExists != nil && h.AgySessionExists(id):
		return "agy"
	case h.CodexSessionExists != nil && h.CodexSessionExists(id):
		return "codex"
	case h.PiSessionExists != nil && h.PiSessionExists(cwd, id):
		return "pi"
	}
	return "" // ponytail: opencode and cursor chats are not looked for — add one when a chat resumes on it
}

// Resume starts an agent chat on one conversation again, or answers the chat already on it — an error
// when that conversation is gone, never a fresh chat in its place (claim.Service.Resume).
func (m *Manager) Resume(agent, claudeSessionID string) error {
	if convKind(m.d.Harness, agentChatCwd(agent), claudeSessionID) == "" {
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
	m.exec(`UPDATE chat_session SET last_user_prompt = ? WHERE id = ?`, t, id)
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
	m.exec(`UPDATE chat_session SET last_user_prompt = NULL WHERE id = ?`, id)
	m.d.Bus.Emit(bus.ChatChanged, bus.ChatChangedPayload{ID: id})
}

// SetClaudeSessionID re-stamps the pane's live session id from a hook (Claude rotates it on a
// /clear or a forked resume), records it on the chat's row and fans it out.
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
	m.exec(`UPDATE chat_session SET claude_session_id = ? WHERE id = ?`, uuid, id)
	m.d.Bus.Emit(bus.ChatChanged, bus.ChatChangedPayload{ID: id})
}

// WriteTo types data raw — the user's keystrokes; false when not live.
func (m *Manager) WriteTo(id int64, data string) bool {
	s := m.get(id)
	if s == nil {
		return false
	}
	m.mu.Lock()
	s.draft, _ = pty.Composer(s.draft, data)
	m.mu.Unlock()
	s.local.Write(data)
	return true
}

// quietFor and pumpEvery pace Send; vars so a test can shorten them.
var (
	quietFor  = 5 * time.Second
	pumpEvery = 500 * time.Millisecond
)

// Send is the scheduled send for a chat — a task session's queue, which a chat has none of: text is
// submitted once the pane is idle, one line per idle, never over what the user has typed unsent.
// Idle is the pane printing nothing for quietFor: every harness streams while it works (a spinner, a
// timer, through a long tool call too) and goes silent at its prompt, and that holds for all of them,
// where a Stop hook does not (cursor has none for a chat; Codex runs a new hook only once trusted).
// False when not live; a line still queued when the chat ends goes with it.
//
// ponytail: a question the agent waits on (AskUserQuestion, a permission prompt) is quiet too, so a
// line can land in it; add the Notification hook to the chat family if that bites.
func (m *Manager) Send(id int64, text string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil {
		return false
	}
	s.outbox = append(s.outbox, text)
	if !s.pumping {
		s.pumping = true
		go m.pump(s)
	}
	return true
}

func (m *Manager) pump(s *session) {
	last, changed := int64(-1), time.Now()
	for {
		time.Sleep(pumpEvery)
		if _, total := s.local.State(); total != last {
			last, changed = total, time.Now()
		}
		m.mu.Lock()
		if m.sessions[s.id] != s || len(s.outbox) == 0 {
			s.pumping = false
			m.mu.Unlock()
			return
		}
		if time.Since(changed) < quietFor || strings.TrimSpace(s.draft) != "" {
			m.mu.Unlock()
			continue
		}
		text := s.outbox[0]
		s.outbox = s.outbox[1:]
		m.mu.Unlock()
		m.SubmitTo(s.id, text)
		changed = time.Now() // the next line waits for the turn this one starts to end
	}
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
		out = append(out, ledger.LocalSession{PID: s.local.Pid(), Label: label, TaskID: s.taskID, StartedAt: s.startedAt.UnixMilli()})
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
	// Continues is the conversation this chat carried over from another harness: a tab holding it holds this chat.
	Continues      *string `json:"continues"`
	LastUserPrompt *string `json:"last_user_prompt"`
}

func (s *session) wire() Wire {
	return Wire{s.id, s.repoID, s.repoName, s.cwd, s.taskID, s.title, s.startedAt.UnixMilli(), s.agent,
		s.launcherName, s.claudeSessionID, s.continues, s.lastUserPrompt}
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
