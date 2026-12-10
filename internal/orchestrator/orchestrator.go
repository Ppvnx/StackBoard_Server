package orchestrator

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
	"github.com/Ppvnx/StackBoard_Server/internal/worktrees"
)

// Sessions is the slice of the PTY manager the orchestrator drives (*pty.Manager satisfies it).
type Sessions interface {
	Start(taskID int64, o pty.StartOpts) (int64, error)
	Stop(runID int64, o pty.StopOpts) bool
	LiveRunIDForTask(taskID int64) int64 // 0 = none
	IsStopping(runID int64) bool
	OnceExited(runID int64, cb func(), timeout time.Duration)
}

// Kickoffs is the message queue's deliverKickoffNow (*pty.Queue satisfies it).
type Kickoffs interface {
	DeliverKickoffNow(taskID, runID int64, markKickoff bool)
}

// Notification is one createNotification({taskId, type, title}) call (internal/notify).
type Notification struct {
	TaskID int64
	Type   string // auto_start | session_crashed
	Title  string
}

// Deps are the merged subsystems the orchestrator is built on, plus the optional seams other Wave 3
// packages fill (nil = that subsystem has nothing to say: no notification, ambient gh auth, Jira
// unconfigured, no one-shot runner).
type Deps struct {
	DB        *sql.DB
	Bus       *bus.Bus
	Settings  *settings.Store
	Tasks     *tasks.Service
	Repos     *repos.Store
	Worktrees *worktrees.Service
	Runs      *runs.Store
	Sessions  Sessions
	Kickoff   Kickoffs

	Notify          func(Notification)                                             // notify.Create
	GHToken         func(owner string) string                                      // github.TokenForOwner
	FetchJiraIssue  func(ctx context.Context, key string) (tasks.JiraIssue, error) // lib/jira fetchIssue
	CreateJiraIssue func(ctx context.Context, summary, description, parentKey string) (string, error)
	// OneShot is internal/oneshot.Call (the IRE summary's stages): the answer text, or an error.
	OneShot func(ctx context.Context, req OneShotRequest) (string, error)
	// SlackThreads: per child jira_key, its linked Slack thread's web permalink and the linked
	// conversation's context (slack_activity slackLinksByJiraKey / buildItemContext).
	SlackThreads func(ctx context.Context, children []*tasks.Task) (links, convo map[string]string)
	// RunText is a run's live terminal rendered to text ("" when it holds nothing): the IRE summary's
	// fallback when a worktree has no transcript on disk.
	RunText func(runID int64) string
	// PRBody is a PR's description ("" when unreadable): an alert's root cause is usually written
	// there, and the title alone left the alert's first-triage "UNDETERMINED" standing.
	PRBody func(ctx context.Context, url string) string
	// PostJiraComment posts markdown on an issue as ADF (lib/jira); false = Jira not configured.
	PostJiraComment func(ctx context.Context, key, markdown string) (bool, error)
}

// Orchestrator is the subsystem. One per process: it owns the serial dispatch queue, the monitor and
// the in-memory recovery state.
type Orchestrator struct {
	d Deps

	// mu is the TS event loop: every entry point (route, queued job, bus job, timer, hook) runs under
	// it, so the blob read-modify-writes and the launch guards see one consistent board.
	// ponytail: one lock for every project; per-project locks if contention ever shows.
	mu    sync.Mutex
	notes []Notification // sent once mu is released, so a synchronous listener can't re-enter

	q queue

	pendingLaunch      map[int64]bool
	stopFailureCounts  map[int64]int
	strandedNotifiedAt map[int64]time.Time
	pendingRechecks    map[int64]bool
	prdCache           map[int64]cachedDoc
	ire                map[int64]*ireJob

	installMu sync.Mutex
	installed bool

	now     func() time.Time
	started time.Time // process start: stalledRun's restart grace
}

// New builds the orchestrator. Install wires its subscribers.
func New(d Deps) *Orchestrator {
	if d.Bus == nil {
		d.Bus = bus.Default
	}
	return &Orchestrator{d: d, pendingLaunch: map[int64]bool{}, stopFailureCounts: map[int64]int{},
		strandedNotifiedAt: map[int64]time.Time{}, pendingRechecks: map[int64]bool{},
		prdCache: map[int64]cachedDoc{}, ire: map[int64]*ireJob{}, now: time.Now, started: processStart}
}

// processStart stands in for process.uptime(): the serve process starts with this package's init.
var processStart = time.Now()

var bg = context.Background()

// lock takes the event-loop lock; the returned func releases it and then sends the notifications
// queued under it.
func (o *Orchestrator) lock() func() {
	o.mu.Lock()
	return func() {
		notes := o.notes
		o.notes = nil
		o.mu.Unlock()
		if o.d.Notify != nil {
			for _, n := range notes {
				o.d.Notify(n)
			}
		}
	}
}

func (o *Orchestrator) notify(taskID int64, typ, title string) {
	o.notes = append(o.notes, Notification{TaskID: taskID, Type: typ, Title: title})
}

func (o *Orchestrator) nowSec() int64 { return o.now().Unix() }

// ── tasks and blobs ───────────────────────────────────────────────────────

func (o *Orchestrator) task(id int64) *tasks.Task {
	t, err := o.d.Tasks.Get(bg, id)
	if err != nil {
		return nil
	}
	return t
}

func (o *Orchestrator) project(id int64) (*tasks.Task, *ProjectMeta) {
	t := o.task(id)
	if t == nil {
		return nil, nil
	}
	p, _ := Parse(t.Orchestrator)
	if p == nil {
		return nil, nil
	}
	return t, p
}

func (o *Orchestrator) childMeta(id int64) *ChildMeta {
	t := o.task(id)
	if t == nil {
		return nil
	}
	_, c := Parse(t.Orchestrator)
	return c
}

func (o *Orchestrator) children(epicKey string) []*tasks.Task {
	cs, err := o.d.Tasks.ListByParentKey(bg, epicKey)
	if err != nil {
		return nil
	}
	return cs
}

// childCards is children filtered to cards carrying a `child` blob.
func (o *Orchestrator) childCards(epicKey string) []*tasks.Task {
	var out []*tasks.Task
	for _, c := range o.children(epicKey) {
		if _, cm := Parse(c.Orchestrator); cm != nil {
			out = append(out, c)
		}
	}
	return out
}

// epicByKey is listTasks().find(t => t.jira_key === key): the first board task by id.
func (o *Orchestrator) epicByKey(key string) *tasks.Task {
	var id int64
	if err := o.d.DB.QueryRow(`SELECT id FROM task WHERE archived = 0 AND jira_key = ? ORDER BY id LIMIT 1`, key).Scan(&id); err != nil {
		return nil
	}
	return o.task(id)
}

func (o *Orchestrator) writeBlob(id int64, blob *string) {
	if _, err := o.d.DB.Exec(`UPDATE task SET orchestrator = ?, updated_at = unixepoch() WHERE id = ?`, blob, id); err != nil {
		log.Printf("[orchestrator] blob write for task %d: %v", id, err)
	}
	o.d.Tasks.InvalidateCache()
}

func (o *Orchestrator) writeProject(id int64, m *ProjectMeta) {
	b := m.blob()
	o.writeBlob(id, &b)
}

func (o *Orchestrator) writeChild(id int64, c *ChildMeta) {
	b := c.blob()
	o.writeBlob(id, &b)
}

// updateProject is updateProject: read, patch, write. False when the task is not a project.
func (o *Orchestrator) updateProject(id int64, patch func(*ProjectMeta)) bool {
	_, m := o.project(id)
	if m == nil {
		return false
	}
	patch(m)
	o.writeProject(id, m)
	return true
}

// updateChild is updateChildMeta.
func (o *Orchestrator) updateChild(id int64, patch func(*ChildMeta)) {
	c := o.childMeta(id)
	if c == nil {
		return
	}
	patch(c)
	o.writeChild(id, c)
}

func (o *Orchestrator) setJudgeManagerOff(id int64) {
	if _, err := o.d.DB.Exec(`UPDATE task SET judge_enabled = 0, manager_enabled = 0 WHERE id = ?`, id); err != nil {
		log.Printf("[orchestrator] judge/manager off for task %d: %v", id, err)
	}
	o.d.Tasks.InvalidateCache()
}

func (o *Orchestrator) move(id int64, column string) {
	if _, err := o.d.Tasks.Move(bg, id, column); err != nil {
		log.Printf("[orchestrator] move task %d → %s: %v", id, column, err)
	}
}

func (o *Orchestrator) enqueueMessage(id int64, msg string) {
	if _, err := o.d.Tasks.Enqueue(bg, id, msg); err != nil {
		log.Printf("[orchestrator] enqueue for task %d: %v", id, err)
	}
}

func (o *Orchestrator) clearQueued(id int64) { _, _ = o.d.Tasks.ClearQueued(bg, id) }

func (o *Orchestrator) queued(id int64) []string {
	m, _ := o.d.Tasks.QueuedMessages(bg, id)
	return m
}

func (o *Orchestrator) taskPRs(id int64) []tasks.TaskPR {
	prs, _ := o.d.Tasks.TaskPRs(bg, id)
	return prs
}

func (o *Orchestrator) repo(id int64) *repos.Repo {
	r, err := o.d.Repos.Get(id)
	if err != nil {
		return nil
	}
	return r
}

func primaryWS(t *tasks.Task) *tasks.Workspace {
	for i := range t.Workspaces {
		if t.Workspaces[i].IsPrimary {
			return &t.Workspaces[i]
		}
	}
	if len(t.Workspaces) > 0 {
		return &t.Workspaces[0]
	}
	return nil
}

// ── sessions ──────────────────────────────────────────────────────────────

func (o *Orchestrator) live(taskID int64) int64 {
	if o.d.Sessions == nil {
		return 0
	}
	return o.d.Sessions.LiveRunIDForTask(taskID)
}

func (o *Orchestrator) stop(runID int64, opts pty.StopOpts) {
	if o.d.Sessions != nil && runID != 0 {
		o.d.Sessions.Stop(runID, opts)
	}
}

func (o *Orchestrator) deliverKickoff(taskID, runID int64) {
	if o.d.Kickoff != nil {
		o.d.Kickoff.DeliverKickoffNow(taskID, runID, true)
	}
}

func (o *Orchestrator) start(taskID int64, opts pty.StartOpts) (int64, error) {
	if o.d.Sessions == nil {
		return 0, errors.New("no session manager")
	}
	return o.d.Sessions.Start(taskID, opts)
}

// runningRun is runningRunForTask: the newest running agent_run row (the runs table, not the PTY map).
func (o *Orchestrator) runningRun(taskID int64) *runs.Run {
	if o.d.Runs == nil {
		return nil
	}
	r, err := o.d.Runs.Running(taskID)
	if err != nil {
		return nil
	}
	return r
}

func (o *Orchestrator) getRun(id int64) *runs.Run {
	if o.d.Runs == nil {
		return nil
	}
	r, err := o.d.Runs.Get(id)
	if err != nil {
		return nil
	}
	return r
}

// ── agents and settings ───────────────────────────────────────────────────

func (o *Orchestrator) agentSettings() *agents.Settings {
	as, err := agents.ParseSettings(settings.Stringify(o.d.Settings.Get().Doc(), ""))
	if err != nil {
		return &agents.Settings{}
	}
	return as
}

// agent is the resolved builtin agent (its /agents overrides applied).
func (o *Orchestrator) agent(builtin string) *agents.Agent {
	for _, a := range agents.ResolveAgents(o.agentSettings()) {
		if a.Builtin == builtin {
			a := a
			return &a
		}
	}
	return nil
}

// kickoffTemplate is kickoffTemplateFor: the /agents override when non-blank, else the code default.
func (o *Orchestrator) kickoffTemplate(builtin, promptName string) string {
	if a := o.agent(builtin); a != nil && jsTrim(a.KickoffTemplate) != "" {
		return a.KickoffTemplate
	}
	return agents.Prompt(promptName)
}

// stageOpts are the start() options every stage launch shares: the agent's system prompt, MCP set and
// launcher (the launcher rides this spawn only).
func stageOpts(a *agents.Agent, role string) pty.StartOpts {
	o := pty.StartOpts{Role: role}
	if a != nil {
		o.AppendSystemPrompt = a.SystemPrompt
		o.ExtraMcpIDs = agents.AgentMcpIDs(a)
		o.LauncherName = a.LauncherName
	}
	return o
}

type settingsView struct {
	AssetGen struct {
		ImageCommand string `json:"image_command"`
		SplitCommand string `json:"split_command"`
	} `json:"asset_gen"`
	Concurrency struct {
		WorkingHeartbeatSec float64 `json:"working_heartbeat_sec"`
	} `json:"concurrency"`
	Jira struct {
		Host string `json:"host"`
	} `json:"jira"`
}

func (o *Orchestrator) view() settingsView {
	var v settingsView
	_ = o.d.Settings.Get().Decode(&v)
	return v
}

// workingHeartbeat is workingHeartbeatMs().
func (o *Orchestrator) workingHeartbeat() time.Duration {
	if sec := o.view().Concurrency.WorkingHeartbeatSec; sec > 0 {
		return time.Duration(math.Floor(sec*1000)) * time.Millisecond
	}
	return 90 * time.Second
}

// ── ledger and edges ──────────────────────────────────────────────────────

// record is recordOrchestratorEvent: never fails the caller (observability must not break the cascade).
// taskID 0 = the project itself; summary capped at 4000 (UTF-16 units, as slice).
func (o *Orchestrator) record(projectID, taskID int64, kind, summary string, data any) {
	if taskID == 0 {
		taskID = projectID
	}
	var d *string
	if data != nil {
		s := marshal(data)
		d = &s
	}
	if _, err := o.d.DB.Exec(`INSERT INTO orchestrator_event (project_id, task_id, kind, summary, data) VALUES (?, ?, ?, ?, ?)`,
		projectID, taskID, kind, clip(summary, 4000), d); err != nil {
		log.Printf("[orchestrator] ledger write failed: %v", err)
	}
}

// Event is one ledger row (seconds).
type Event struct {
	ID, ProjectID, TaskID, At int64
	Kind, Summary             string
	Data                      map[string]any
}

// Events is listProjectEvents: newest first, ids below beforeID when set.
func (o *Orchestrator) Events(projectID int64, limit int, beforeID *int64) ([]Event, error) {
	rows, err := o.d.DB.Query(`SELECT id, project_id, task_id, at, kind, summary, data FROM orchestrator_event
	   WHERE project_id = ? AND (? IS NULL OR id < ?) ORDER BY id DESC LIMIT ?`, projectID, beforeID, beforeID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		var data sql.NullString
		if err := rows.Scan(&e.ID, &e.ProjectID, &e.TaskID, &e.At, &e.Kind, &e.Summary, &data); err != nil {
			return nil, err
		}
		if data.Valid {
			var m map[string]any
			if jsonUnmarshal(data.String, &m) == nil {
				e.Data = m
			}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (o *Orchestrator) dependencyMap() map[int64][]int64 {
	m, err := o.d.Tasks.DependencyMap(bg)
	if err != nil {
		return map[int64][]int64{}
	}
	return m
}

// ── exec ──────────────────────────────────────────────────────────────────

// cmdError is a failed command worded like Node's execFileSync error, which is what callers surface.
type cmdError struct {
	argv   []string
	stderr string
}

func (e *cmdError) Error() string {
	msg := "Command failed: " + strings.Join(e.argv, " ")
	if s := strings.TrimRight(e.stderr, "\n"); s != "" {
		msg += "\n" + s
	}
	return msg
}

// run execs name args in dir (no shell), with extra env on top of the process env; timeout 0 = none.
func run(dir string, env []string, timeout time.Duration, name string, args ...string) (string, error) {
	ctx := bg
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), &cmdError{argv: append([]string{name}, args...), stderr: stderr.String()}
	}
	return stdout.String(), nil
}

// ghEnv is GH_TOKEN for the repo owner's account, when one resolves.
func (o *Orchestrator) ghEnv(owner string) []string {
	if o.d.GHToken == nil || owner == "" {
		return nil
	}
	if tok := o.d.GHToken(owner); tok != "" {
		return []string{"GH_TOKEN=" + tok}
	}
	return nil
}

// ownerOf is the GitHub owner of a remote URL ("" when it is not a GitHub remote).
func ownerOf(remote *string) string {
	if remote == nil {
		return ""
	}
	nwo := repos.OwnerRepoFromRemote(*remote)
	owner, _, _ := strings.Cut(nwo, "/")
	return owner
}
