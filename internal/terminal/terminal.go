package terminal

import (
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"slices"
	"sync"
	"syscall"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// Manager is the Toolbox's ad-hoc login shells (lib/terminal.ts): $SHELL -l in a repo (or a task's
// worktree), or `ssh -tt` into one on a remote repo. In-process and in-memory only — a shell dies
// with the host, and ids are a process-local counter from 1.
type Manager struct {
	db *sql.DB

	mu       sync.Mutex
	sessions map[int64]*shell
	nextID   int64
}

type shell struct {
	id       int64
	repoID   int64
	repoName string
	cwd      string
	taskID   *int64
	title    *string
	local    *daemon.Local
}

// New returns an empty manager.
func New(db *sql.DB) *Manager { return &Manager{db: db, sessions: map[int64]*shell{}, nextID: 1} }

// Start spawns a login shell for a repo, in cwd ("" = the repo path).
func (m *Manager) Start(repoID int64, cwd string, taskID *int64, title *string) (*shell, error) {
	repo, err := pty.GetRepo(m.db, repoID)
	if err != nil {
		return nil, err
	}
	if repo == nil {
		return nil, fmt.Errorf("unknown repo %d", repoID)
	}
	if cwd == "" {
		cwd = repo.Path
	}
	env := platform.EnvMap()
	env["TERM"], env["COLORTERM"] = "xterm-256color", "truecolor"
	var file string
	var args []string
	spawnCwd := ""
	if repo.SSHHost != "" {
		remote := "cd " + platform.ShellQuote(cwd) + " || { " +
			`echo "stackboard: ` + cwd + ` is missing on ` + repo.SSHHost + `" 1>&2; exit 1; }; ` +
			`exec "${SHELL:-/bin/bash}" -l`
		file, args = "ssh", append(append(platform.SSHControlOpts(), "-tt", repo.SSHHost), remote)
	} else {
		if _, err := os.Stat(cwd); err != nil {
			return nil, fmt.Errorf("path missing: %s", cwd)
		}
		file, args = platform.LoginShell(runtime.GOOS, env)
		spawnCwd = cwd
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	id := m.nextID
	s := &shell{id: id, repoID: repo.ID, repoName: repo.Name, cwd: cwd, taskID: taskID, title: title}
	local, err := daemon.StartLocal(file, args, spawnCwd, env, 120, 32, func(daemon.Exit) {
		m.mu.Lock()
		delete(m.sessions, id)
		m.mu.Unlock()
	})
	if err != nil {
		return nil, err
	}
	m.nextID++
	s.local = local
	m.sessions[id] = s
	return s, nil
}

func (m *Manager) get(id int64) *shell {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[id]
}

// Write types data into a shell; false when it is not live.
func (m *Manager) WriteTo(id int64, data string) bool {
	s := m.get(id)
	if s == nil {
		return false
	}
	s.local.Write(data)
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

// Stop hangs the shell up (a login shell ignores SIGTERM). The shell leaves the list when it exits.
func (m *Manager) Stop(id int64) bool {
	s := m.get(id)
	if s == nil {
		return false
	}
	return s.local.Kill(syscall.SIGHUP) == nil
}

// Cwd is a live shell's cwd ("" when not live).
func (m *Manager) Cwd(id int64) string {
	if s := m.get(id); s != nil {
		return s.cwd
	}
	return ""
}

// Activity is the live shell PTYs for the Activity Monitor.
func (m *Manager) Activity() []ledger.LocalSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ledger.LocalSession
	for _, id := range m.ids() {
		s := m.sessions[id]
		label := fmt.Sprintf("Shell %d", s.id)
		if s.title != nil {
			label = *s.title
		}
		out = append(out, ledger.LocalSession{PID: s.local.Pid(), Label: label, TaskID: s.taskID, StartedAt: s.local.StartedAt.UnixMilli()})
	}
	return out
}

func (m *Manager) ids() []int64 { // mu held; insertion order = id order
	ids := make([]int64, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Wire is a terminalSchema row.
type Wire struct {
	ID        int64   `json:"id"`
	RepoID    int64   `json:"repo_id"`
	RepoName  string  `json:"repo_name"`
	Cwd       string  `json:"cwd"`
	TaskID    *int64  `json:"task_id"`
	Title     *string `json:"title"`
	StartedAt int64   `json:"started_at"`
}

func (s *shell) wire() Wire {
	return Wire{s.id, s.repoID, s.repoName, s.cwd, s.taskID, s.title, s.local.StartedAt.UnixMilli()}
}

// List is every live shell.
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

func (m *Manager) State(id int64) *State {
	s := m.get(id)
	if s == nil {
		return nil
	}
	data, off := s.local.State()
	return &State{Data: data, Offset: off, Running: true}
}

func (m *Manager) Subscribe(id int64, onChunk func(Chunk), onExit func(string)) func() {
	s := m.get(id)
	if s == nil {
		return func() {}
	}
	return s.local.Subscribe(func(d string, off int64) { onChunk(Chunk{d, off}) }, func() { onExit("stopped") })
}

func (m *Manager) Write(id int64, data string)     { m.WriteTo(id, data) }
func (m *Manager) Resize(id int64, cols, rows int) { m.ResizeTo(id, cols, rows) }

// ── routes ────────────────────────────────────────────────────────────────

// Register mounts /api/v2/terminals.
func (m *Manager) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2/terminals", api.Handle(func(r *http.Request) (any, error) {
		tid, err := pty.TaskIDFilter(r)
		if err != nil {
			return nil, err
		}
		items := []Wire{}
		for _, t := range m.List() {
			if tid == nil || (t.TaskID != nil && *t.TaskID == *tid) {
				items = append(items, t)
			}
		}
		return map[string]any{"items": items}, nil
	}))
	mux.HandleFunc("POST /api/v2/terminals", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			RepoID *int64  `json:"repo_id"`
			TaskID *int64  `json:"task_id"`
			Title  *string `json:"title"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		repoID, cwd := body.RepoID, ""
		var taskID *int64
		if body.TaskID != nil {
			repo, dir, ok, err := pty.TaskCwd(m.db, *body.TaskID)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, api.Invalid("task has no provisioned workspace yet", nil)
			}
			repoID, cwd, taskID = &repo.ID, dir, body.TaskID
		}
		if repoID == nil {
			return nil, api.Invalid("repo_id or task_id required", nil)
		}
		s, err := m.Start(*repoID, cwd, taskID, body.Title)
		if err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		return s.wire(), nil
	}))
	mux.HandleFunc("POST /api/v2/terminals/{id}/messages", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			Text   string `json:"text"`
			Submit *bool  `json:"submit"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		id, err := pty.SessionID(r, "terminal")
		if err != nil {
			return nil, err
		}
		if !m.WriteTo(id, body.Text) {
			return nil, api.Conflict(fmt.Sprintf("terminal %d is not active", id))
		}
		if body.Submit == nil || *body.Submit {
			m.WriteTo(id, "\r")
		}
		return pty.OK, nil
	}))
	mux.HandleFunc("POST /api/v2/terminals/{id}/resize", api.Handle(func(r *http.Request) (any, error) {
		var body struct{ Cols, Rows int }
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		id, err := pty.SessionID(r, "terminal")
		if err != nil {
			return nil, err
		}
		if !m.ResizeTo(id, body.Cols, body.Rows) {
			return nil, api.Conflict(fmt.Sprintf("terminal %d is not active", id))
		}
		return pty.OK, nil
	}))
	mux.HandleFunc("POST /api/v2/terminals/{id}/stop", api.Handle(func(r *http.Request) (any, error) {
		id, err := pty.SessionID(r, "terminal")
		if err != nil {
			return nil, err
		}
		if !m.Stop(id) {
			return nil, api.NotFound(fmt.Sprintf("terminal %d", id))
		}
		return pty.OK, nil
	}))
	mux.HandleFunc("POST /api/v2/terminals/{id}/uploads", api.Handle(func(r *http.Request) (any, error) {
		id, err := pty.SessionID(r, "terminal")
		if err != nil {
			return nil, err
		}
		cwd := m.Cwd(id)
		if cwd == "" {
			return nil, api.Conflict(fmt.Sprintf("terminal %d is not active", id))
		}
		// ponytail: no remote host — a remote-repo shell's upload lands locally, as in TS.
		return pty.SaveUploads(cwd, r, "")
	}))
}
