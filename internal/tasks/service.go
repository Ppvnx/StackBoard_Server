// Package tasks is the board's task model — the port of lib/tasks.ts and the task-side /api/v2 routes:
// task CRUD and column moves, folders' task side, dependency edges, the PR association (owned vs
// tracked), documents and the doc-write gate, the message queue and pastebin, the user-prompt log,
// per-task tool overrides and their launch signature, plus the small read surfaces that hang off the
// same tables (todos, states, stats, user-prompts, tool-calls).
//
// Everything that belongs to another subsystem — the PTY manager, the git half of the workspace
// lifecycle, the agent-driver's message queue and Manager registry, the Jira mirror, the orchestrator —
// is reached through Sessions, Worktrees and Hooks, which the server wires. A nil Sessions/Worktrees
// or a nil hook behaves the way the TypeScript host does when that subsystem has nothing to say (no
// live session, Jira unconfigured, …).
package tasks

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Sessions is the slice of internal/pty's session manager the task routes drive.
type Sessions interface {
	// LiveRunIDForTask is ptyManager.liveRunIdForTask: the run whose PTY is up for the task.
	LiveRunIDForTask(taskID int64) (int64, bool)
	// LiveRunIDs is every run with a PTY up.
	LiveRunIDs() []int64
	// Stop stops a live run silently (no "stopped" notification); hard = SIGKILL ladder at once.
	Stop(runID int64, hard bool)
	// Write types text into the run's composer WITHOUT submitting it (ptyManager.write).
	Write(runID int64, text string) bool
	// HasPendingInput: the composer holds typed-but-unsent text a flush would overwrite.
	HasPendingInput(runID int64) bool
}

// Worktrees is the git half of the workspace lifecycle (provision / deprovision / branch ops), owned
// by the workspaces-git port.
type Worktrees interface {
	// Provision is provisionTaskWorkspaces(taskID): materialise every workspace's worktree and project
	// link; an error is the git message (the row is left 'failed').
	Provision(ctx context.Context, taskID int64) error
	// Deprovision is deprovisionTaskWorkspaces(taskID, force).
	Deprovision(ctx context.Context, taskID int64, force bool) error
	// CreateBranch cuts `branch` from origin/<base> (else <base>) in the repo root.
	CreateBranch(ctx context.Context, repoPath, branch, base string) error
	// RealignToKey moves a task's provisioned worktrees and branches to what `key` implies
	// (adoptJiraKey's realignWorktreeToKey for every workspace). A refused move is an error and must
	// leave the rows as they were.
	RealignToKey(ctx context.Context, taskID int64, key string) error
}

// JiraIssue is the slice of lib/jira.ts fetchIssue that adoption mirrors onto the task row.
type JiraIssue struct {
	Key, Summary, Description                      string
	AssigneeAccountID, AssigneeName, AssigneeEmail *string
	IssueType                                      string
	ParentKey                                      *string
}

// JiraUser is lib/jira.ts getMyself.
type JiraUser struct {
	Email, DisplayName, AccountID string
}

// Hooks are the other subsystems' calls, each optional.
type Hooks struct {
	// StartSession is runs/shared startSessionForTask; it answers the run resource (runSchema).
	StartSession func(ctx context.Context, taskID int64, resumeRunID *int64, prompt *string) (any, error)

	// Agent-driver: Manager registry and preemption (lib/manager, lib/manager_preempt).
	ManagerVoided    func(r *http.Request) bool
	ManagerActed     func(managerID int64)
	ManagerSessionID func(managerID int64) *string
	PreemptManagers  func(taskID int64)

	// Agent-driver: lib/auto_start wake({rule:"scheduled", autoRestartPty:true, injectOnly:false,
	// notify:true, prompt, reason}) — the todos sweep's delivery. False = not delivered.
	WakeScheduled func(ctx context.Context, taskID int64, prompt, reason string) (bool, error)

	// Agent-driver: lib/message_queue.
	PendingFlushAt      func(taskID int64) *int64
	ReconcileQueueFlush func(taskID int64)
	FlushQueue          func(taskID, runID int64)
	DeliverKickoffNow   func(taskID, runID int64)
	MarkInjectedPending func(runID int64)

	// Jira mirror (slack-jira-people). Unset = Jira unconfigured.
	JiraMe         func(ctx context.Context) (*JiraUser, error)
	FetchJiraIssue func(ctx context.Context, key string) (JiraIssue, error)
	OnTitleChange  func(ctx context.Context, taskID int64, title string) error
	OnParentChange func(ctx context.Context, taskID int64, parent *string) error
	OnColumnChange func(taskID int64, column, reason string) // fire-and-forget

	// Orchestrator: applyFeatureBranchToCards then resumeProject, in that order.
	RetargetIntegrationBranch func(taskID int64)
	// Orchestrator dispatch: finishReportBlocked(card, blocker, null) — never stops a run — answering
	// its message; and clearCardBlocker(card, index, answer), false when already cleared.
	FileCardBlocker  func(ctx context.Context, cardID int64, b CardBlocker) (string, error)
	ClearCardBlocker func(ctx context.Context, cardID int64, index int, answer *string) (bool, error)

	// Documents. Confluence rides the Jira credentials (lib/jira.ts fetchConfluenceTitle,
	// copyConfluencePage — a DRAFT copy, answering its url); Google rides the Drive scope
	// (lib/gmail.ts fetchDriveName, copyDriveFile — answering the new file id). "" = no name.
	ConfluenceTitle func(ctx context.Context, pageID string) (string, error)
	CopyConfluence  func(ctx context.Context, pageID string) (string, error)
	DriveName       func(ctx context.Context, fileID string) (string, error)
	CopyDrive       func(ctx context.Context, fileID, name string) (string, error)
}

// Service is the task model. Build one per process and share it.
type Service struct {
	DB        *sql.DB
	Bus       *bus.Bus
	Settings  *settings.Store
	Sessions  Sessions
	Worktrees Worktrees
	Hooks     Hooks

	stats statsCache
	conc  concurrency
}

// view is the typed slice of settings.json this package reads.
type view struct {
	BranchPrefix string `json:"branch_prefix"`
	Jira         struct {
		Email    string `json:"email"`
		Host     string `json:"host"`
		APIToken string `json:"api_token"`
	} `json:"jira"`
	Github struct {
		Labels []string `json:"labels"`
	} `json:"github"`
	MCP struct {
		Strict     bool        `json:"strict"`
		Stackboard bool        `json:"stackboard"`
		Servers    []toolEntry `json:"servers"`
	} `json:"mcp"`
	Skills struct {
		Entries []toolEntry `json:"entries"`
	} `json:"skills"`
	Plugins struct {
		Entries []toolEntry `json:"entries"`
	} `json:"plugins"`
	Tools struct {
		Defaults map[string]toolEntry `json:"defaults"`
	} `json:"tools"`
	Detect struct {
		ReviewCommandPatterns  []string `json:"review_command_patterns"`
		TestingCommandPatterns []string `json:"testing_command_patterns"`
	} `json:"detect"`
	PromptLog struct {
		KeepDays float64 `json:"keep_days"`
	} `json:"prompt_log"`
	Concurrency struct {
		WorkingHeartbeatSec float64 `json:"working_heartbeat_sec"`
	} `json:"concurrency"`
}

// toolEntry is an MCP server, a Skills/Plugins entry or a tools.defaults value: what the override
// resolution reads of each.
type toolEntry struct {
	ID           string          `json:"id"`
	Enabled      bool            `json:"enabled"`
	RepoDefaults map[string]bool `json:"repo_defaults"`
	Kind         string          `json:"kind"`
	Source       string          `json:"source"`
}

func (s *Service) view() view {
	var v view
	_ = s.Settings.Get().Decode(&v)
	return v
}

// agentSettings is the launcher/agents view of the same document.
func (s *Service) agentSettings() *agents.Settings {
	as, err := agents.ParseSettings(settings.Stringify(s.Settings.Get().Doc(), ""))
	if err != nil {
		return &agents.Settings{}
	}
	return as
}

func (s *Service) emit(name string, payload any) {
	if s.Bus != nil {
		s.Bus.Emit(name, payload)
	}
}

// invalidate is invalidateTaskCache(): there is no task memo here (one query per read is cheap and
// external writers stay visible), so what is left is the stats cache and its stats.dirty nudge.
func (s *Service) invalidate() {
	s.stats.clear()
	s.emit(bus.StatsDirty, bus.Empty{})
}

// InvalidateCache is invalidateTaskCache() for writers outside this package (workspaces, the Jira
// mirror, …): drops the stats cache and nudges stats.dirty.
func (s *Service) InvalidateCache() { s.invalidate() }
