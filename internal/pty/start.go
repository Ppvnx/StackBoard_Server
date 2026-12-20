package pty

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The managed-run halves of lib/pty.ts start() that are this subsystem's: the session env and the
// Claude argv, in TS's order. The caller (the session start, which resolves the task, workspaces,
// launcher, MCP servers, extras and hooks file) feeds them into a LaunchSpec.

// ManagedEnvOpts are the per-task env inputs of a managed session.
type ManagedEnvOpts struct {
	// Orchestrator scopes the orchestrator-only MCP tools to this session (a project epic, or a
	// stage agent that needs them).
	Orchestrator bool
	// GHToken is the owner-matched account's token for the primary repo ("" = ambient gh auth).
	GHToken string
}

// ManagedEnv is a managed session's launch exports: the launcher env, the AskUserQuestion AFK
// timeout (0 = never auto-advance), the orchestrator flag and the pinned GH_TOKEN. Add the run id
// with RunEnv once the run exists.
func ManagedEnv(l agents.EffectiveLauncher, s settings.Settings, o ManagedEnvOpts) *Env {
	env := LauncherEnv(l, s)
	if o.Orchestrator {
		env.Set("STACKBOARD_ORCHESTRATOR", "1")
	}
	afk := "2147483647" // Node's max setTimeout: never auto-answer a question meant for a human
	if sec := Num(s, "token_saving", "afk_timeout_sec"); sec > 0 {
		afk = strconv.FormatFloat(sec*1000, 'f', -1, 64)
	}
	env.Set("CLAUDE_AFK_TIMEOUT_MS", afk)
	if o.GHToken != "" {
		env.Set("GH_TOKEN", o.GHToken)
	}
	return env
}

// RunEnv stamps the run id (every hook self-identifies the exact run) and the task's Langfuse tags.
func RunEnv(env *Env, runID int64, langfuseTags []string) {
	env.Set("STACKBOARD_RUN_ID", strconv.FormatInt(runID, 10))
	if len(langfuseTags) > 0 {
		env.Set("CC_LANGFUSE_TRACE_TAGS", strings.Join(langfuseTags, ","))
	}
}

// ClaudeStart is a managed Claude session's argv inputs.
type ClaudeStart struct {
	HooksFile          string      // --settings: the hooks file with the env-reset spliced in
	McpServers         []McpServer // the task's resolved servers + extras, deduped by id
	AppendSystemPrompt string      // a caller's prompt, appended to SystemPrompt in ONE flag
	PluginDirs         []string
	PluginURLs         []string
	AddDirs            []string
	// ResumeTitle is already resolved ("" = fresh): resume only what resolveLocalResume answered
	// "resume" for — an unknown title pops a picker.
	ResumeTitle string
}

// ClaudeArgs is the argv after the launcher command: [--remote-control] --settings F --mcp-config J
// [--append-system-prompt P] [--strict-mcp-config] [--plugin-dir d]* [--plugin-url u]* [--add-dir d]*
// [--resume T]. Two --settings would not merge and a second --append-system-prompt would override,
// so each goes once.
func ClaudeArgs(c ClaudeStart, s settings.Settings, env *Env) []string {
	args := RemoteControlArgs("claude", s, env)
	if c.HooksFile != "" { // no hooks writer wired: leave it off rather than hand claude an empty path
		args = append(args, "--settings", c.HooksFile)
	}
	args = append(args, "--mcp-config", McpServersToJSON(c.McpServers, "", ""))
	var parts []string
	if Bool(s, "mcp", "stackboard") {
		parts = append(parts, SystemPrompt)
	}
	if c.AppendSystemPrompt != "" {
		parts = append(parts, c.AppendSystemPrompt)
	}
	if len(parts) > 0 {
		args = append(args, "--append-system-prompt", strings.Join(parts, "\n\n"))
	}
	if Bool(s, "mcp", "strict") {
		args = append(args, "--strict-mcp-config")
	}
	for _, d := range c.PluginDirs {
		args = append(args, "--plugin-dir", d)
	}
	for _, u := range c.PluginURLs {
		args = append(args, "--plugin-url", u)
	}
	for _, d := range c.AddDirs {
		args = append(args, "--add-dir", d)
	}
	if c.ResumeTitle != "" {
		args = append(args, "--resume", c.ResumeTitle)
	}
	return args
}

// SpawnRows is a managed session's spawn height: the displayed 24 for a fullscreen TUI, else the tall
// grid (terminal.scrollback_rows || 24).
func SpawnRows(s settings.Settings, fullscreen bool) int {
	if !fullscreen {
		if n := int(Num(s, "terminal", "scrollback_rows")); n > 0 {
			return n
		}
	}
	return defaultRows
}

// ── start ─────────────────────────────────────────────────────────────────

// StartOpts are ptyManager.start's options.
type StartOpts struct {
	ResumeTitle        string // the task's resume key (claude_session_id): a Claude title or another harness's id
	AutoTitle          string // a FRESH session's title, /rename'd once its TUI is up
	AppendSystemPrompt string // a caller's prompt, appended after the stackboard one
	// OrchestratorTools forces STACKBOARD_ORCHESTRATOR even on a child card (the Verifier).
	OrchestratorTools bool
	// ExtraMcpIDs ("stackboard" or Settings → MCP ids) ride on top of the task's resolved servers.
	ExtraMcpIDs []string
	Role        string // the orchestrator stage role recorded on the run ("" = a standing role is kept)
	// LauncherName is the agent's launcher for THIS spawn only; a launcher picked for the task beats it.
	LauncherName string
}

// StartDeps are start()'s seams into the subsystems that own what it reads or writes. Every func is
// optional: nil skips that piece (a session still starts, without it).
type StartDeps struct {
	// CreateRun is lib/runs createRun (resume inheritance, role inheritance, the spawn_settings
	// snapshot); nil inserts a bare running row with the role.
	CreateRun func(taskID int64, resumes bool, role, spawnSettings string) (int64, error)
	// SpawnSnapshot is lib/spawn_settings spawnSnapshot(settings, kind).
	SpawnSnapshot func(s settings.Settings, kind string) string
	// McpServers is the task's resolved MCP servers (resolveTaskMcpServers); Extras its plugin dirs
	// and urls (resolveTaskExtras); McpSignature what last_launched_mcp records (mcpSignatureFor).
	McpServers   func(taskID int64) []McpServer
	Extras       func(taskID int64) (pluginDirs, pluginURLs []string)
	McpSignature func(taskID int64) string
	// ExtensionMcp is what enabled extensions hand a harness (extensionMcpServers).
	ExtensionMcp func(kind string) []McpServer
	// HooksFile is the Claude session's --settings file with the launcher's env reset spliced in
	// (resolveSessionHooksConfigPath(settings, buildResetEnv(l), idleCompactBlockReason(role, task)
	// === null)); "" or nil leaves --settings off.
	HooksFile func(l agents.EffectiveLauncher, s settings.Settings, taskID int64, role string) string
	// GHToken is the owner-matched gh account's token for a repo remote URL ("" = ambient auth).
	GHToken func(remoteURL string) string
	// LangfuseTags are the task's trace tags (langfuseTaskTags).
	LangfuseTags func(taskID int64) []string
	// Handoff carries a conversation across a harness swap (lib/session_handoff transferSession);
	// nil drops the stale key and starts fresh.
	Handoff func(HandoffIn) *HandoffOut
	// Harnesses are the non-Claude managed launches (codex, agy, pi, cursor, opencode); a kind with none is refused.
	Harnesses map[string]ManagedHarness
	// Remote is the ssh runtime for a task whose primary repo lives on another machine; nil refuses.
	Remote *Remote
	// Invalidate is tasks' invalidateTaskCache, run after a task-row write here.
	Invalidate func()
}

// HandoffIn is one harness crossing.
type HandoffIn struct {
	FromKind, ToKind, SessionID, Label string
	RunIDs                             []int64 // the previous conversation's runs only
	Cwd, PoolDir, Title                string
	ClaudeContinueID                   string // → claude: the task's last non-transient session on disk
}

// HandoffOut is what the crossing produced: a key the new harness resumes, or text for its prompt.
type HandoffOut struct {
	ResumeKey, SystemPrompt string
	Carried                 any // agy: the turns kept for its own next handoff
}

// HarnessRun is what a non-Claude harness's managed argv is built from, once the run exists.
type HarnessRun struct {
	RunID      int64
	TaskID     int64
	Cwd        string
	AddDirs    []string
	Resume     string // codex/agy: a session that exists on disk ("" = fresh); pi: the session id
	McpServers []McpServer
	PluginDirs []string
	// SystemPrompt is the stackboard prompt + the caller's (+ the handoff text for agy, cursor and
	// opencode, + the other repos for pi and opencode); "" = none.
	SystemPrompt string
	Fullscreen   bool
	Settings     settings.Settings
	Exports      *Env // the launch exports; a builder may add to them (pi's config, Langfuse env)
	Carried      any  // agy, cursor, opencode: HandoffOut.Carried, saved beside the run
	// Title is the task's session title: pi's and opencode's plugins re-name a new session with it.
	Title string
	Cmd   string // the launcher's command: cursor's names Grok Build or the old cursor-agent
}

// ManagedHarness is agent-driver's builder for one non-Claude harness.
type ManagedHarness struct {
	// SessionExists: resume only a session on disk (an unknown one exits non-zero → crash loop).
	SessionExists func(cwd, id string) bool
	// Prepare runs before the run exists (agy's workspace trust).
	Prepare func(dirs []string)
	// Args is the argv after the launcher command (codex: profile + launch args; agy: workspace
	// config + launch args; pi: config + launch args).
	Args func(HarnessRun) ([]string, error)
}

// Remote is agent-driver's ssh runtime (lib/ssh, lib/remote_runtime).
type Remote struct {
	// Prepare readies host for a Claude session — sshPreflight, the reverse tunnel, the runtime sync,
	// the local Playwright MCP when wanted, the hooks file pushed — and answers where things are.
	Prepare func(host, hooksFile string, playwright bool) (RemoteRuntime, error)
	// Resume is resolveRemoteResume: "resume" | "fresh" for title in cwd's pool on host.
	Resume func(host, cwd, title string) string
	// Trust pre-accepts the bypass-permissions warning and seeds folder trust for dirs on host.
	Trust func(host string, dirs []string, diffPanel bool)
}

// RemoteRuntime is where a remote session's pieces live on its host.
type RemoteRuntime struct {
	HooksDir, SettingsPath, Bin, PlaywrightURL string // Bin: the stackboard binary there
}

// startTask is the slice of the task start() reads.
type startTask struct {
	jiraKey, title, launcherName, lastLaunchedWith, orchestrator, claudeSessionID string
	idleClosed                                                                    bool
	dirs                                                                          []string // primary first
	remoteHost, remoteURL                                                         string   // the primary repo's
}

func (m *Manager) loadStartTask(taskID int64) (*startTask, error) {
	var t startTask
	var launcher, last, orch, csid sql.NullString
	var idle sql.NullInt64
	err := m.d.DB.QueryRow(`SELECT jira_key, title, idle_closed, launcher_name, last_launched_with, orchestrator,
       claude_session_id FROM task WHERE id = ?`, taskID).Scan(&t.jiraKey, &t.title, &idle, &launcher, &last, &orch, &csid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task %d not found", taskID)
	}
	if err != nil {
		return nil, err
	}
	t.idleClosed, t.launcherName, t.lastLaunchedWith, t.orchestrator, t.claudeSessionID =
		idle.Int64 != 0, launcher.String, last.String, orch.String, csid.String
	rows, err := m.d.DB.Query(`SELECT w.use_worktree, w.worktree_path, r.path, r.ssh_host, r.remote_url
       FROM workspace w JOIN repo r ON r.id = w.repo_id WHERE w.task_id = ? ORDER BY w.is_primary DESC, w.id ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var useWT int
		var wt, host, url sql.NullString
		var repoPath string
		if err := rows.Scan(&useWT, &wt, &repoPath, &host, &url); err != nil {
			return nil, err
		}
		dir := repoPath // workspaceDir: the worktree, or the repo root when it opted out of one
		if useWT != 0 && wt.String != "" {
			dir = wt.String
		}
		if dir == "" {
			continue
		}
		if len(t.dirs) == 0 {
			t.remoteHost, t.remoteURL = host.String, url.String
		}
		t.dirs = append(t.dirs, dir)
	}
	return &t, rows.Err()
}

// titleFor is sessionTitleFor: the auto-rename target for a fresh session.
func (m *Manager) titleFor(taskID int64, t *startTask) string {
	if m.d.TitleFor != nil {
		return m.d.TitleFor(taskID)
	}
	return strings.Trim(slugJunk.ReplaceAllString(strings.ToLower(t.jiraKey+" "+t.title), "-"), "-")
}

var slugJunk = regexp.MustCompile(`[^a-z0-9]+`)

// setTask writes one task column (the start-time stamps) and invalidates the task cache.
func (m *Manager) setTask(taskID int64, col string, v any) {
	q := `UPDATE task SET ` + col + ` = ? WHERE id = ?`
	if col == "claude_session_id" {
		q = `UPDATE task SET claude_session_id = ?, updated_at = unixepoch() WHERE id = ?`
	}
	if _, err := m.d.DB.Exec(q, v, taskID); err != nil {
		log.Printf("[pty.start] task %d %s: %v", taskID, col, err)
		return
	}
	if m.d.Start.Invalidate != nil {
		m.d.Start.Invalidate()
	}
	if col == "claude_session_id" {
		var id *string
		if s, ok := v.(string); ok {
			id = &s
		}
		m.d.Bus.Emit(bus.TaskSessionRenamed, bus.TaskSessionRenamedPayload{TaskID: taskID, SessionID: id})
	}
}

type priorRun struct {
	id        int64
	role, sid string
}

func (m *Manager) taskRuns(taskID int64) []priorRun {
	rows, err := m.d.DB.Query(`SELECT id, role, claude_session_id FROM agent_run WHERE task_id = ? ORDER BY id DESC LIMIT 50`, taskID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []priorRun
	for rows.Next() {
		var r priorRun
		var role, sid sql.NullString
		if rows.Scan(&r.id, &role, &sid) == nil {
			r.role, r.sid = role.String, strings.TrimSpace(sid.String)
			out = append(out, r)
		}
	}
	return out
}

// latestSessionID is the newest run's session that has one: a run whose harness has not reported its
// id yet (agy's first turn) must not hide the conversation before it.
func latestSessionID(runs []priorRun) string {
	for _, r := range runs {
		if r.sid != "" {
			return r.sid
		}
	}
	return ""
}

// sessionKind is the harness whose session id is on disk here, or "" (none, or remote).
func (m *Manager) sessionKind(cwd, id string) string {
	if id == "" {
		return ""
	}
	if TranscriptExists(cwd, id) {
		return "claude"
	}
	for k, h := range m.d.Start.Harnesses {
		if h.SessionExists != nil && h.SessionExists(cwd, id) {
			return k
		}
	}
	return ""
}

var (
	transientRoles = map[string]bool{"reviewer": true, "designer": true, "planner": true, "pr_reviewer": true, "verifier": true, "auditor": true}
	standingRoles  = map[string]bool{"keeper": true, "meeting": true, "pr_review": true, "slack_reply": true, "email_reply": true}
)

func agentSettings(s settings.Settings) *agents.Settings {
	as, err := agents.ParseSettings(settings.Stringify(s.Doc(), ""))
	if err != nil {
		return &agents.Settings{}
	}
	return as
}

func joinPrompts(parts ...string) string {
	var keep []string
	for _, p := range parts {
		if p != "" {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, "\n\n")
}

// Start is ptyManager.start: resolve the task's workspaces and launcher, carry the conversation across
// a harness swap, build the harness argv and env, create the run and spawn it on the daemon. Returns
// the new run id.
func (m *Manager) Start(taskID int64, o StartOpts) (int64, error) {
	sd := m.d.Start
	t, err := m.loadStartTask(taskID)
	if err != nil {
		return 0, err
	}
	// Any (re)spawn means the session is live again: it stops reading as auto-closed.
	if t.idleClosed {
		if m.d.SetIdleClosed != nil {
			m.d.SetIdleClosed(taskID, false)
		} else {
			m.setTask(taskID, "idle_closed", 0)
		}
	}
	if len(t.dirs) == 0 {
		return 0, errors.New("no provisioned workspaces — call provisionTaskWorkspaces first")
	}
	cwd, addDirs, remoteHost := t.dirs[0], t.dirs[1:], t.remoteHost

	s := m.settings()
	as := agentSettings(s)
	// A launcher picked for THIS task beats the agent's (its role's): the role is the agent's default.
	name := cmp.Or(t.launcherName, o.LauncherName)
	launcher, err := as.ResolveInteractiveLauncher(name)
	if err != nil {
		return 0, err
	}
	kind := agents.LauncherKind(launcher.Type)

	// A resume key is backend-specific: crossing harnesses carries the conversation over (or drops
	// the stale key and starts fresh) — `claude --resume <codex-id>` would crash-loop.
	resume, auto := o.ResumeTitle, o.AutoTitle
	var handoffPrompt string
	var carried any
	runs := m.taskRuns(taskID)
	if resume != "" {
		// The previous harness is the one holding the task's latest session ON DISK. last_launched_with is
		// only the fallback: a launcher since renamed or removed resolves to today's default, so a Claude
		// task read as "already agy" and its conversation was dropped instead of carried.
		prevID := ""
		if remoteHost == "" {
			prevID = latestSessionID(runs)
		}
		prevKind := m.sessionKind(cwd, prevID)
		if prevKind == "" && t.lastLaunchedWith != "" {
			prevKind = agents.LauncherKind(as.ResolveLauncher(t.lastLaunchedWith).Type)
		}
		if prevKind != "" && prevKind != kind {
			var out *HandoffOut
			if prevID != "" && sd.Handoff != nil {
				in := HandoffIn{FromKind: prevKind, ToKind: kind, SessionID: prevID,
					Label: strings.TrimSpace(t.lastLaunchedWith + " (" + prevKind + ")"), Cwd: cwd, PoolDir: PoolDirForCwd(cwd), Title: auto}
				if in.Title == "" {
					in.Title = m.titleFor(taskID, t)
				}
				for _, r := range runs {
					if r.sid == prevID {
						in.RunIDs = append(in.RunIDs, r.id)
					}
					if kind == "claude" && in.ClaudeContinueID == "" && !transientRoles[r.role] && r.sid != "" && TranscriptExists(cwd, r.sid) {
						in.ClaudeContinueID = r.sid
					}
				}
				out = sd.Handoff(in)
			}
			if out != nil && out.SystemPrompt != "" {
				handoffPrompt, carried = out.SystemPrompt, out.Carried
			}
			if out != nil && out.ResumeKey != "" {
				log.Printf("[pty.start] launcher backend changed %s→%s; carried %s session %s → %s session %s", prevKind, kind, prevKind, prevID, kind, out.ResumeKey)
				resume = out.ResumeKey
				m.setTask(taskID, "claude_session_id", resume) // a restart before the first hook re-resumes THIS import
			} else {
				if handoffPrompt != "" {
					log.Printf("[pty.start] launcher backend changed %s→%s; carried %s session %s into the %s system prompt", prevKind, kind, prevKind, prevID, kind)
				} else {
					log.Printf("[pty.start] launcher backend changed %s→%s; nothing to carry from %q — starting fresh", prevKind, kind, prevID)
				}
				resume = ""
				if auto == "" {
					auto = m.titleFor(taskID, t)
				}
				if handoffPrompt == "" {
					m.setTask(taskID, "claude_session_id", nil)
				} // else keep the source's key until the new harness reports its own: a restart before then carries again
			}
		}
	}

	// Only a spawn under the task's OWN launcher is what last_launched_with means (a stage agent's
	// role-pinned override would trip a spurious Stop & Swap).
	if own, err := as.ResolveInteractiveLauncher(t.launcherName); err == nil && own.Name == launcher.Name {
		m.setTask(taskID, "last_launched_with", launcher.Name)
	}
	if sd.McpSignature != nil {
		m.setTask(taskID, "last_launched_mcp", sd.McpSignature(taskID))
	}
	ghToken := ""
	if sd.GHToken != nil && t.remoteURL != "" {
		ghToken = sd.GHToken(t.remoteURL)
	}
	orch := o.OrchestratorTools
	if !orch && t.orchestrator != "" {
		var blob struct{ Kind string }
		if json.Unmarshal([]byte(t.orchestrator), &blob) == nil {
			orch = blob.Kind != "child"
		}
	}
	// A standing service agent's task has exactly one agent for life: a role-less start keeps it.
	role := o.Role
	if role == "" && len(runs) > 0 && standingRoles[runs[0].role] {
		role = runs[0].role
	}
	exports := ManagedEnv(launcher, s, ManagedEnvOpts{Orchestrator: orch, GHToken: ghToken})
	if role == "meeting" { // the meeting copilot's tools (suggest_meet_questions) are offered to it alone
		exports.Set("STACKBOARD_MEET", "1")
	}
	env := SessionEnv(launcher, exports)
	fullscreen := Bool(s, "terminal", "fullscreen")
	switch kind {
	case "agy":
		fullscreen = Bool(s, "agy", "fullscreen")
	case "codex":
		fullscreen = false
	}
	if kind == "claude" {
		ApplyFullscreenEnv(env, fullscreen)
	}

	var mcp []McpServer
	if sd.McpServers != nil {
		mcp = sd.McpServers(taskID)
	}
	has := func(id string) bool { return slices.ContainsFunc(mcp, func(x McpServer) bool { return x.ID == id }) }
	for _, id := range o.ExtraMcpIDs {
		if has(id) {
			continue
		}
		if id == "stackboard" {
			mcp = append(mcp, StackboardMcpServer())
		} else if h := m.d.Harness; h != nil && h.ResolveMcp != nil {
			if srv, ok := h.ResolveMcp(id); ok {
				mcp = append(mcp, srv)
			}
		}
	}
	if sd.ExtensionMcp != nil {
		for _, srv := range sd.ExtensionMcp(kind) {
			if !has(srv.ID) {
				mcp = append(mcp, srv)
			}
		}
	}
	var pluginDirs, pluginURLs []string
	if sd.Extras != nil {
		pluginDirs, pluginURLs = sd.Extras(taskID)
	}

	diffPanel := Bool(s, "token_saving", "claude_diff_panel")
	stackPrompt := ""
	if Bool(s, "mcp", "stackboard") {
		stackPrompt = SystemPrompt
	}

	var rt RemoteRuntime
	var args []string
	harness, managed := sd.Harnesses[kind]
	switch {
	case remoteHost != "" && kind != "claude":
		return 0, errors.New("remote sessions currently support the Claude launcher only — switch this task's launcher")
	case kind == "claude":
		hooks := ""
		if sd.HooksFile != nil {
			hooks = sd.HooksFile(launcher, s, taskID, role)
		}
		c := ClaudeStart{HooksFile: hooks, McpServers: mcp, AppendSystemPrompt: o.AppendSystemPrompt,
			PluginDirs: pluginDirs, PluginURLs: pluginURLs, AddDirs: addDirs}
		if remoteHost != "" {
			if sd.Remote == nil || sd.Remote.Prepare == nil {
				return 0, fmt.Errorf("remote host %s not ready: the ssh runtime is not wired", remoteHost)
			}
			rt, err = sd.Remote.Prepare(remoteHost, hooks, slices.ContainsFunc(mcp, func(x McpServer) bool {
				return x.ID == "playwright" && x.Transport == "stdio"
			}))
			if err != nil {
				return 0, err
			}
			// These ride the remote shell's exports: the local process env does not cross ssh.
			exports.Set("STACKBOARD_HOOKS_DIR", rt.HooksDir)
			fs := map[string]string{}
			ApplyFullscreenEnv(fs, fullscreen)
			for _, k := range sortedKeys(fs) {
				exports.Set(k, fs[k])
			}
			exports.Set("COLORTERM", "truecolor")
			c.HooksFile = rt.SettingsPath
		}
		if resume != "" {
			decision := ""
			if remoteHost != "" {
				if sd.Remote.Resume != nil {
					decision = sd.Remote.Resume(remoteHost, cwd, resume)
				}
			} else {
				decision = m.d.Harness.LocalResume(cwd, resume)
			}
			if decision != "resume" { // a missing title starts fresh and re-owns it with /rename
				log.Printf("[pty.start] claude session %q not found — starting fresh + re-rename", resume)
				auto, resume = resume, ""
			}
		}
		c.ResumeTitle = resume
		// The hooks dir ships the stackboard plugin (/stackboard_clear) beside the hooks.
		plugin := filepath.Join(paths.HooksDir(paths.Root()), "stackboard")
		if remoteHost != "" {
			plugin = rt.HooksDir + "/stackboard"
		}
		c.PluginDirs = append(c.PluginDirs, plugin)
		args = ClaudeArgs(c, s, exports) // --remote-control first, STACKBOARD_REMOTE_CONTROL exported
		if remoteHost != "" {
			args = claudeArgsRemote(args, mcp, rt)
			if sd.Remote.Trust != nil {
				sd.Remote.Trust(remoteHost, t.dirs, diffPanel)
			}
		} else {
			EnsureClaudeFolderTrust(t.dirs, diffPanel)
		}
	case !managed || harness.Args == nil:
		return 0, fmt.Errorf("the %s harness is not available on this host", kind)
	default:
		if harness.Prepare != nil {
			harness.Prepare(t.dirs)
		}
		if kind == "pi" || resume != "" {
			ok := harness.SessionExists != nil && resume != "" && harness.SessionExists(cwd, resume)
			if resume != "" && !ok {
				log.Printf("[pty.start] %s session %s not found on disk — starting fresh", kind, resume)
				resume = ""
			}
			if resume == "" && auto == "" {
				auto = m.titleFor(taskID, t)
			}
		}
	}

	spawnSnap := ""
	if sd.SpawnSnapshot != nil {
		spawnSnap = sd.SpawnSnapshot(s, kind)
	}
	createRun := func() (int64, error) {
		if sd.CreateRun != nil {
			return sd.CreateRun(taskID, resume != "", role, spawnSnap)
		}
		var r any
		if role != "" {
			r = role
		}
		res, err := m.d.DB.Exec(`INSERT INTO agent_run (task_id, status, role) VALUES (?, 'running', ?)`, taskID, r)
		if err != nil {
			return 0, err
		}
		return res.LastInsertId()
	}
	spec := LaunchSpec{TaskID: taskID, Kind: kind, Cwd: cwd, RemoteHost: remoteHost, Fullscreen: fullscreen,
		AutoTitle: auto, Resuming: resume != "", CreateRun: createRun}
	spec.Command = func(runID int64) (Command, error) {
		var tags []string
		if sd.LangfuseTags != nil {
			tags = sd.LangfuseTags(taskID)
		}
		RunEnv(exports, runID, tags)
		argv := slices.Clone(args)
		if managed && kind != "claude" {
			prompt := joinPrompts(stackPrompt, o.AppendSystemPrompt)
			sessionResume := resume
			spans := ""
			if len(addDirs) > 0 {
				spans = "This task also spans these repositories — work in them as needed:\n- " + strings.Join(addDirs, "\n- ")
			}
			switch kind {
			case "agy", "cursor":
				prompt = joinPrompts(prompt, handoffPrompt)
			case "opencode": // no --add-dir: the prompt names the other repos, its config allows them
				prompt = joinPrompts(prompt, handoffPrompt, spans)
			case "pi":
				prompt = joinPrompts(prompt, spans)
				if sessionResume == "" {
					sessionResume = NewUUID()
				}
			}
			built, err := harness.Args(HarnessRun{RunID: runID, TaskID: taskID, Cwd: cwd, AddDirs: addDirs, Resume: sessionResume,
				McpServers: mcp, PluginDirs: pluginDirs, SystemPrompt: prompt, Fullscreen: fullscreen, Settings: s,
				Exports: exports, Carried: carried, Title: cmp.Or(auto, m.titleFor(taskID, t)), Cmd: launcher.Cmd})
			if err != nil {
				return Command{}, err
			}
			argv = built
			if kind == "pi" {
				if !fullscreen {
					argv = append(argv, "--tui-mode", "regular")
				}
				if resume == "" && auto != "" {
					argv = append(argv, "--name", auto)
				}
			}
		}
		if kind != "claude" { // Claude's argv already leads with it (ClaudeArgs)
			argv = append(RemoteControlArgs(kind, s, exports), argv...)
		}
		// The exports reach the process twice: in the spawn env and the export line (TS set the run id
		// only in the line — Go puts it in both).
		for _, kv := range exports.Pairs() {
			env[kv[0]] = kv[1]
		}
		if remoteHost != "" {
			file, a := BuildRemoteLaunch(remoteHost, cwd, launcher.Cmd, argv, exports)
			return Command{File: file, Args: a, Env: env, SpawnCwd: hostCwd()}, nil
		}
		file, a := BuildLaunch(launcher.Cmd, argv, exports)
		return Command{File: file, Args: a, Env: env}, nil
	}
	return m.Launch(spec)
}

// claudeArgsRemote re-points the --mcp-config's stackboard server at the remote binary (and a stdio
// Playwright at the local http one).
func claudeArgsRemote(args []string, mcp []McpServer, rt RemoteRuntime) []string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--mcp-config" {
			args[i+1] = McpServersToJSON(mcp, rt.Bin, rt.PlaywrightURL)
			break
		}
	}
	return args
}

// hostCwd is the LOCAL ssh process's cwd for a remote session (the remote path does not exist here).
func hostCwd() string {
	wd, _ := os.Getwd()
	return wd
}
