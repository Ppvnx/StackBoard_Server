// Package auxsession is a task's secondary, UNMANAGED panes (lib/aux_sessions.ts): a `claude` chat
// or a login shell opened beside the managed run. (Not internal/aux: Go rejects "aux" as a path
// element, a reserved device name on Windows.) Durable like the run — the PTY lives on the daemon
// under the NEGATIVE aux id (never colliding with agent_run ids), survives a host restart and is
// re-attached on boot; the aux_session row keeps a dead pane as a dormant, resumable entry. No task
// hooks: a pane never drives the board.
package auxsession

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
	"github.com/Ppvnx/StackBoard_Server/internal/hooks"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/terminal"
)

const (
	defaultCols = 120
	defaultRows = 32
	minRows     = 8
)

func daemonKey(id int64) int64 { return -id }

// Row is an aux_session row (created_at / ended_at in stored SECONDS).
type Row struct {
	ID              int64
	TaskID          int64
	Kind            string // claude | shell
	Label           string
	Cwd             string
	RemoteHost      *string
	LauncherName    *string
	ClaudeSessionID *string
	Status          string // running | stopped
	Activity        string // working | idle | needs_input
	LastUserPrompt  *string
	CreatedAt       int64
	EndedAt         *int64
}

// Deps is what the aux manager reads from the rest of the host.
type Deps struct {
	DB       *sql.DB
	Bus      *bus.Bus
	Settings func() settings.Settings
	Daemon   *daemon.Client
	Harness  *pty.Harness
	// TraceTurns is the host-side Langfuse send (the sink's): a pi or Codex pane's turns. nil = none.
	TraceTurns func(hooks.Trace)
}

type live struct {
	id, taskID int64
	kind       string
	cwd        string
	remoteHost *string
	pty        *daemon.Remote
	fullscreen bool
	replay     daemon.Replay
	seeding    bool
	parked     []terminal.Chunk
}

type sub struct {
	onChunk func(terminal.Chunk)
	onExit  func(string)
}

// Manager holds the live panes.
type Manager struct {
	d Deps

	mu sync.Mutex
	// creating spans a Create's insert..spawn, and a re-attach's stale-row flip waits on it: a row
	// inserted 'running' but not yet live would otherwise be flipped to 'stopped' under a live pane
	// (TS inserts and spawns in one tick; the test harness calls restore at any time).
	creating   sync.Mutex
	live       map[int64]*live
	crashed    map[int64]bool // last exit was a crash (auto-resume-on-view); in-memory
	expectStop map[int64]bool // deliberate kills, so a SIGHUP'd shell's exit 129 is not a crash
	subs       map[int64]map[int]*sub
	nextSub    int
}

// New returns a manager; call ReattachAll at boot.
func New(d Deps) *Manager {
	if d.Bus == nil {
		d.Bus = bus.Default
	}
	return &Manager{d: d, live: map[int64]*live{}, crashed: map[int64]bool{}, expectStop: map[int64]bool{}, subs: map[int64]map[int]*sub{}}
}

// ── rows ──────────────────────────────────────────────────────────────────

const cols = `id, task_id, kind, label, cwd, remote_host, launcher_name, claude_session_id, status, activity,
  last_user_prompt, created_at, ended_at`

func scanRows(rows *sql.Rows) ([]Row, error) {
	defer rows.Close()
	out := []Row{}
	for rows.Next() {
		var r Row
		if err := rows.Scan(&r.ID, &r.TaskID, &r.Kind, &r.Label, &r.Cwd, &r.RemoteHost, &r.LauncherName, &r.ClaudeSessionID,
			&r.Status, &r.Activity, &r.LastUserPrompt, &r.CreatedAt, &r.EndedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRow reads one row; nil when there is none.
func (m *Manager) GetRow(id int64) (*Row, error) {
	rows, err := m.d.DB.Query(`SELECT `+cols+` FROM aux_session WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	rs, err := scanRows(rows)
	if err != nil || len(rs) == 0 {
		return nil, err
	}
	return &rs[0], nil
}

func (m *Manager) query(where string, args ...any) ([]Row, error) {
	rows, err := m.d.DB.Query(`SELECT `+cols+` FROM aux_session `+where, args...)
	if err != nil {
		return nil, err
	}
	return scanRows(rows)
}

func (m *Manager) setStatus(id int64, status string) {
	_, err := m.d.DB.Exec(`UPDATE aux_session SET status = ?, ended_at = CASE WHEN ? = 'stopped' THEN unixepoch() ELSE NULL END WHERE id = ?`,
		status, status, id)
	if err != nil {
		log.Printf("[aux] status %d: %v", id, err)
	}
}

func (m *Manager) exec(q string, args ...any) {
	if _, err := m.d.DB.Exec(q, args...); err != nil {
		log.Printf("[aux] %v", err)
	}
}

// ── launch ────────────────────────────────────────────────────────────────

type launch struct {
	file            string
	args            []string
	env             map[string]string
	claudeSessionID *string
	fullscreen      bool
}

// buildLaunch decides a row's command: a login shell, or the pane's harness — Claude resuming its
// pinned uuid only while that transcript exists (else a new pinned uuid), Codex bare (its profile is
// a managed run's), agy by --conversation, pi by --session-id.
func (m *Manager) buildLaunch(r *Row) (launch, error) {
	if r.Kind == "shell" {
		env := platform.EnvMap()
		env["TERM"], env["COLORTERM"] = "xterm-256color", "truecolor"
		file, args := platform.LoginShell(runtime.GOOS, env)
		return launch{file: file, args: args, env: env}, nil
	}
	s := m.d.Settings()
	as, err := agents.ParseSettings(settings.Stringify(s.Doc(), ""))
	if err != nil {
		return launch{}, err
	}
	name := ""
	if r.LauncherName != nil {
		name = *r.LauncherName
	}
	l, err := as.ResolveInteractiveLauncher(name)
	if err != nil {
		return launch{}, err
	}
	exports := pty.LauncherEnv(l, s)
	exports.Set("STACKBOARD_AUX_ID", strconv.FormatInt(r.ID, 10))
	kind := agents.LauncherKind(l.Type)
	fullscreen := (kind == "claude" || kind == "pi") && pty.Bool(s, "terminal", "fullscreen")
	h := m.d.Harness
	out := launch{fullscreen: fullscreen, claudeSessionID: r.ClaudeSessionID}
	var args []string
	switch kind {
	case "pi":
		sid := pty.NewUUID()
		if r.ClaudeSessionID != nil && h != nil && h.PiSessionExists != nil && h.PiSessionExists(r.Cwd, *r.ClaudeSessionID) {
			sid = *r.ClaudeSessionID
		}
		out.claudeSessionID = &sid
		if h != nil && h.PiGuardConfig != nil {
			hook, _ := exports.Get("HOOK_BASE_URL")
			exports.Set("STACKBOARD_PI_CONFIG", h.PiGuardConfig(fmt.Sprintf("aux-%d", r.ID), hook, fmt.Sprintf("aux=%d", r.ID),
				[]string{"SessionStart", "UserPromptSubmit", "PostToolUse", "Stop"}, nil))
		}
		if h != nil && h.PiLaunchArgs != nil {
			args = h.PiLaunchArgs(sid)
		} else {
			args = []string{"--session-id", sid}
		}
		if !fullscreen {
			args = append(args, "--tui-mode", "regular")
		}
	case "codex": // its aux profile: the guard and the activity dot
		// ponytail: no resume yet — a fresh conversation each spawn.
		out.claudeSessionID = nil
		if h != nil && h.CodexPaneArgs != nil {
			args = h.CodexPaneArgs("aux", s)
		}
	case "cursor":
		// ponytail: bare like Codex, the workspace trust prompt skipped.
		out.claudeSessionID = nil
		args = []string{"--trust"}
	case "opencode": // pi's guard: the bash guard and the activity dot; the id arrives with its hooks
		out.claudeSessionID = nil
		if h != nil && h.OpencodeGuard != nil {
			resume := ""
			if r.ClaudeSessionID != nil {
				resume = *r.ClaudeSessionID
			}
			var resumed bool
			args, resumed = h.OpencodeGuard(fmt.Sprintf("aux-%d", r.ID), fmt.Sprintf("aux=%d", r.ID),
				[]string{"SessionStart", "UserPromptSubmit", "PostToolUse", "Notification", "Stop"}, resume, pty.AgentChat{}, exports)
			if resumed {
				out.claudeSessionID = r.ClaudeSessionID
			}
		}
	case "agy":
		if h != nil && h.EnsureAgyTrust != nil {
			h.EnsureAgyTrust([]string{r.Cwd})
		}
		args = pty.RemoteControlArgs(kind, s, exports)
		if r.ClaudeSessionID != nil && h != nil && h.AgySessionExists != nil && h.AgySessionExists(*r.ClaudeSessionID) {
			args = append(args, "--conversation", *r.ClaudeSessionID)
		}
	default: // claude: statusline + a board-free activity hook set, the launcher's env-reset spliced in
		args = pty.RemoteControlArgs(kind, s, exports)
		if h != nil && h.HooksConfig != nil {
			args = append(args, "--settings", h.HooksConfig("aux", l, s))
		}
		if r.ClaudeSessionID != nil && pty.TranscriptExists(r.Cwd, *r.ClaudeSessionID) {
			args = append(args, "--resume", *r.ClaudeSessionID)
		} else {
			sid := pty.NewUUID()
			out.claudeSessionID = &sid
			args = append(args, "--session-id", sid)
		}
	}
	out.env = pty.SessionEnv(l, exports)
	if kind == "claude" {
		pty.ApplyFullscreenEnv(out.env, fullscreen)
	}
	out.file, out.args = pty.BuildLaunch(l.Cmd, args, exports)
	return out, nil
}

var errRemote = errors.New("secondary sessions aren't supported on remote repos yet")

// spawn starts a row's PTY on the daemon and wires it into the live mirror. mu held.
func (m *Manager) spawnLocked(r *Row) error {
	if r.RemoteHost != nil && *r.RemoteHost != "" {
		return errRemote
	}
	if _, err := os.Stat(r.Cwd); err != nil {
		return fmt.Errorf("path missing: %s", r.Cwd)
	}
	l, err := m.buildLaunch(r)
	if err != nil {
		return err
	}
	if l.claudeSessionID != nil && (r.ClaudeSessionID == nil || *r.ClaudeSessionID != *l.claudeSessionID) {
		m.exec(`UPDATE aux_session SET claude_session_id = ? WHERE id = ?`, *l.claudeSessionID, r.ID)
	}
	rows := defaultRows
	if l.fullscreen {
		rows = 24 // a fullscreen TUI spawns at the displayed size; the client's resize corrects it
	}
	fs := l.fullscreen
	lv := &live{id: r.ID, taskID: r.TaskID, kind: r.Kind, cwd: r.Cwd, fullscreen: l.fullscreen}
	onData, onExit := m.handlers(lv)
	lv.pty = m.d.Daemon.Spawn(daemonKey(r.ID), daemon.SpawnSpec{File: l.file, Args: l.args, Cwd: r.Cwd, Env: l.env,
		Cols: defaultCols, Rows: rows, Meta: daemon.Meta{TaskID: r.TaskID, Cwd: r.Cwd, Fullscreen: &fs}}, onData, onExit)
	m.live[r.ID] = lv
	return nil
}

// handlers are a pane's daemon callbacks; offset dedup makes a re-attach and a fresh start identical.
func (m *Manager) handlers(lv *live) (func(string, int64), func(daemon.Exit)) {
	return func(data string, off int64) {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.applyLocked(lv, terminal.Chunk{Data: data, Offset: off})
		}, func(e daemon.Exit) {
			m.mu.Lock()
			if m.live[lv.id] == lv {
				delete(m.live, lv.id)
			}
			// A deliberate kill, a signal death (possibly as 128+n) or exit 0 is intentional; any other
			// non-zero exit means the pane died on its own and auto-resumes on next view.
			expected := m.expectStop[lv.id]
			delete(m.expectStop, lv.id)
			kill := e.Signal
			if kill == 0 && e.ExitCode > 128 {
				kill = e.ExitCode - 128
			}
			if !expected && kill == 0 && e.ExitCode != 0 {
				m.crashed[lv.id] = true
			}
			subs := m.subsLocked(lv.id)
			m.mu.Unlock()
			m.setStatus(lv.id, "stopped")
			for _, s := range subs {
				s.onExit("stopped")
			}
		}
}

// applyLocked ingests one daemon frame: park while seeding, else dedup against the mirror and fan
// the NEW bytes out with their offsets.
func (m *Manager) applyLocked(lv *live, f terminal.Chunk) {
	if lv.seeding {
		lv.parked = append(lv.parked, f)
		return
	}
	data := f.Data
	n := int64(daemon.Len16(data))
	if f.Offset+n <= lv.replay.Total {
		return
	}
	if f.Offset < lv.replay.Total {
		data = daemon.Drop16(data, int(lv.replay.Total-f.Offset))
	}
	off := lv.replay.Append(data)
	for _, s := range m.subs[lv.id] {
		s.onChunk(terminal.Chunk{Data: data, Offset: off})
	}
}

func (m *Manager) subsLocked(id int64) []*sub {
	out := make([]*sub, 0, len(m.subs[id]))
	for _, s := range m.subs[id] {
		out = append(out, s)
	}
	return out
}

// Create opens a pane in the task's primary working directory and starts its PTY. A claude pane
// inherits the TASK's launcher (resolved server-side) unless the caller names one.
func (m *Manager) Create(taskID int64, kind, label, launcherName string) (*Row, error) {
	repo, cwd, ok, err := terminal.TaskCwd(m.d.DB, taskID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("task has no provisioned workspace yet")
	}
	if repo.SSHHost != "" {
		return nil, errRemote
	}
	var ln *string
	if kind == "claude" {
		if launcherName != "" {
			ln = &launcherName
		} else {
			var tl sql.NullString
			_ = m.d.DB.QueryRow(`SELECT launcher_name FROM task WHERE id = ?`, taskID).Scan(&tl)
			if tl.Valid {
				ln = &tl.String
			}
		}
	}
	m.creating.Lock()
	defer m.creating.Unlock()
	res, err := m.d.DB.Exec(`INSERT INTO aux_session (task_id, kind, label, cwd, remote_host, launcher_name, claude_session_id, status)
       VALUES (?, ?, ?, ?, NULL, ?, NULL, 'running')`, taskID, kind, label, cwd, ln)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	r, err := m.GetRow(id)
	if err != nil || r == nil {
		return nil, fmt.Errorf("aux session %d vanished", id)
	}
	m.mu.Lock()
	err = m.spawnLocked(r)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return m.GetRow(id)
}

// auxFullscreen is the seed's flag for a re-attached pane: what the daemon recorded at spawn, else
// derived (a claude pane under the Terminal toggle).
func (m *Manager) auxFullscreen(r *Row, meta *daemon.Meta) bool {
	if meta != nil && meta.Fullscreen != nil {
		return *meta.Fullscreen
	}
	return r.Kind == "claude" && pty.Bool(m.d.Settings(), "terminal", "fullscreen")
}

// attachExisting re-attaches to a running daemon PTY (no spawn), seeding the mirror from its replay.
func (m *Manager) attachExisting(r *Row, key int64, pid int, fullscreen bool) {
	m.mu.Lock()
	if m.live[r.ID] != nil { // a concurrent restore got here first
		m.mu.Unlock()
		return
	}
	lv := &live{id: r.ID, taskID: r.TaskID, kind: r.Kind, cwd: r.Cwd, remoteHost: r.RemoteHost, fullscreen: fullscreen, seeding: true}
	onData, onExit := m.handlers(lv) // frames park until seeded
	lv.pty = m.d.Daemon.Attach(key, pid, onData, onExit)
	m.live[r.ID] = lv
	m.mu.Unlock()
	data, total, _, err := m.d.Daemon.Buffer(key)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		log.Printf("[aux.attach] buffer fetch failed for %d: %v", r.ID, err)
	} else {
		lv.replay.Seed(data, total)
	}
	lv.seeding = false
	parked := lv.parked
	lv.parked = nil
	for _, f := range parked {
		m.applyLocked(lv, f)
	}
}

// Resume brings a dormant pane back: re-attach when the daemon still holds it, else spawn fresh.
func (m *Manager) Resume(id int64) (*Row, error) {
	r, err := m.GetRow(id)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("unknown aux session %d", id)
	}
	m.mu.Lock()
	delete(m.crashed, id)
	_, isLive := m.live[id]
	m.mu.Unlock()
	if isLive {
		return r, nil
	}
	var existing *daemon.SessionInfo
	for _, s := range m.d.Daemon.List() {
		if s.Key == daemonKey(id) {
			s := s
			existing = &s
		}
	}
	if existing != nil {
		m.attachExisting(r, existing.Key, existing.Pid, m.auxFullscreen(r, existing.ParsedMeta()))
	} else {
		m.mu.Lock()
		err := m.spawnLocked(r)
		m.mu.Unlock()
		if err != nil {
			return nil, err
		}
		m.exec(`UPDATE aux_session SET activity = ? WHERE id = ?`, "working", id)
	}
	m.setStatus(id, "running")
	return m.GetRow(id)
}

// SetActivity records a claude pane's reported activity and fans it out. No board side effects.
func (m *Manager) SetActivity(id int64, activity string) {
	r, err := m.GetRow(id)
	if err != nil || r == nil || r.Activity == activity {
		return
	}
	m.exec(`UPDATE aux_session SET activity = ? WHERE id = ?`, activity, id)
	m.d.Bus.Emit(bus.AuxActivityChanged, bus.AuxActivityChangedPayload{ID: id, TaskID: r.TaskID, Activity: activity})
}

// SetClaudeSessionID re-stamps the pane's live session id from a hook. No emit: only read back by
// the next spawn.
func (m *Manager) SetClaudeSessionID(id int64, uuid string) {
	if uuid == "" {
		return
	}
	r, err := m.GetRow(id)
	if err != nil || r == nil || (r.ClaudeSessionID != nil && *r.ClaudeSessionID == uuid) {
		return
	}
	m.exec(`UPDATE aux_session SET claude_session_id = ? WHERE id = ?`, uuid, id)
}

// SetLastPrompt records the pane's latest prompt (trimmed, capped 2000) and re-uses
// aux.activity_changed as the "this pane changed" signal.
func (m *Manager) SetLastPrompt(id int64, text string) {
	r, err := m.GetRow(id)
	if err != nil || r == nil {
		return
	}
	t := strings.TrimSpace(text)
	if t == "" {
		return
	}
	t = daemon.Head16(t, 2000)
	if r.LastUserPrompt != nil && *r.LastUserPrompt == t {
		return
	}
	m.exec(`UPDATE aux_session SET last_user_prompt = ? WHERE id = ?`, t, id)
	m.d.Bus.Emit(bus.AuxActivityChanged, bus.AuxActivityChangedPayload{ID: id, TaskID: r.TaskID, Activity: r.Activity})
}

// ClearLastPrompt drops the bar's text after a /clear.
func (m *Manager) ClearLastPrompt(id int64) {
	r, err := m.GetRow(id)
	if err != nil || r == nil || r.LastUserPrompt == nil {
		return
	}
	m.exec(`UPDATE aux_session SET last_user_prompt = NULL WHERE id = ?`, id)
	m.d.Bus.Emit(bus.AuxActivityChanged, bus.AuxActivityChangedPayload{ID: id, TaskID: r.TaskID, Activity: r.Activity})
}

func (m *Manager) getLive(id int64) *live {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.live[id]
}

// WriteTo types raw; false when dormant.
func (m *Manager) WriteTo(id int64, data string) bool {
	lv := m.getLive(id)
	if lv == nil {
		return false
	}
	lv.pty.Write(data)
	return true
}

// ResizeTo clamps to 20x8; false when dormant.
func (m *Manager) ResizeTo(id int64, c, r int) bool {
	lv := m.getLive(id)
	if lv == nil {
		return false
	}
	lv.pty.Resize(max(20, c), max(minRows, r))
	return true
}

func killSignal(kind string) string {
	if kind == "shell" {
		return "SIGHUP" // a login shell ignores SIGTERM but exits on a hangup
	}
	return "SIGTERM"
}

// Stop parks a pane: kill its PTY but KEEP the row (it flips to stopped when the exit lands).
func (m *Manager) Stop(id int64) {
	m.mu.Lock()
	delete(m.crashed, id)
	lv := m.live[id]
	if lv != nil {
		m.expectStop[id] = true
	}
	m.mu.Unlock()
	if lv == nil {
		if r, _ := m.GetRow(id); r != nil {
			m.setStatus(id, "stopped")
		}
		return
	}
	lv.pty.Kill(killSignal(lv.kind))
}

// Remove kills the PTY (if live) and deletes the row.
func (m *Manager) Remove(id int64) {
	m.mu.Lock()
	delete(m.crashed, id)
	lv := m.live[id]
	if lv != nil {
		m.expectStop[id] = true
		delete(m.live, id)
	}
	m.mu.Unlock()
	if lv != nil {
		lv.pty.Kill(killSignal(lv.kind))
	}
	m.exec(`DELETE FROM aux_session WHERE id = ?`, id)
}

// Cwd is the live cwd, else the row's (an upload works on a dormant pane).
func (m *Manager) Cwd(id int64) (cwd, remoteHost string) {
	if lv := m.getLive(id); lv != nil {
		if lv.remoteHost != nil {
			remoteHost = *lv.remoteHost
		}
		return lv.cwd, remoteHost
	}
	if r, _ := m.GetRow(id); r != nil {
		if r.RemoteHost != nil {
			remoteHost = *r.RemoteHost
		}
		return r.Cwd, remoteHost
	}
	return "", ""
}

// View is a row with its two in-memory flags.
type View struct {
	Row
	Live, Crashed bool
}

func (m *Manager) views(rows []Row) []View {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]View, len(rows))
	for i, r := range rows {
		_, lv := m.live[r.ID]
		out[i] = View{r, lv, m.crashed[r.ID]}
	}
	return out
}

// ListAll is every pane on the board.
func (m *Manager) ListAll() ([]View, error) {
	rows, err := m.query(`ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	return m.views(rows), nil
}

// ListForTask is one task's panes.
func (m *Manager) ListForTask(taskID int64) ([]View, error) {
	rows, err := m.query(`WHERE task_id = ? ORDER BY id ASC`, taskID)
	if err != nil {
		return nil, err
	}
	return m.views(rows), nil
}

// ReattachAll re-attaches the panes the daemon kept alive across a restart, then flips every other
// `running` row to stopped (a dormant, resumable entry). Idempotent.
func (m *Manager) ReattachAll() int {
	n := 0
	for _, info := range m.d.Daemon.List() {
		if info.Key >= 0 {
			continue // a managed run
		}
		id := -info.Key
		if m.getLive(id) != nil {
			continue
		}
		r, _ := m.GetRow(id)
		if r == nil {
			continue // an orphan daemon session with no row — leave it be
		}
		m.attachExisting(r, info.Key, info.Pid, m.auxFullscreen(r, info.ParsedMeta()))
		m.setStatus(id, "running")
		n++
	}
	m.creating.Lock()
	defer m.creating.Unlock()
	if rows, err := m.query(`WHERE status = 'running'`); err == nil {
		for _, r := range rows {
			if m.getLive(r.ID) == nil {
				m.setStatus(r.ID, "stopped")
			}
		}
	}
	if n > 0 {
		log.Printf("[aux.reattach] re-attached %d live aux session(s)", n)
	}
	return n
}

// ── terminal.Source ───────────────────────────────────────────────────────

func (m *Manager) State(id int64) *terminal.State {
	m.mu.Lock()
	defer m.mu.Unlock()
	lv := m.live[id]
	if lv == nil {
		return nil
	}
	return &terminal.State{Data: lv.replay.Read(), Offset: lv.replay.Total, Running: true, Fullscreen: lv.fullscreen}
}

func (m *Manager) Subscribe(id int64, onChunk func(terminal.Chunk), onExit func(string)) func() {
	m.mu.Lock()
	k := m.nextSub
	m.nextSub++
	if m.subs[id] == nil {
		m.subs[id] = map[int]*sub{}
	}
	m.subs[id][k] = &sub{onChunk, onExit}
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		delete(m.subs[id], k)
		if len(m.subs[id]) == 0 {
			delete(m.subs, id)
		}
		m.mu.Unlock()
	}
}

func (m *Manager) Write(id int64, data string)     { m.WriteTo(id, data) }
func (m *Manager) Resize(id int64, cols, rows int) { m.ResizeTo(id, cols, rows) }
