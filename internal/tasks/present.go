package tasks

import (
	"context"
	"encoding/json"
	"math"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
)

// VerifyMaxAttempts is lib/orchestrator.ts VERIFY_MAX_ATTEMPTS.
const VerifyMaxAttempts = 3

// WireTask is taskSchema, key for key (no omitempty: optionalText is always present, null or not).
type WireTask struct {
	Agent                 *string           `json:"agent"`
	ID                    int64             `json:"id"`
	Title                 string            `json:"title"`
	Description           string            `json:"description"`
	ColumnID              string            `json:"column_id"`
	JiraKey               string            `json:"jira_key"`
	JiraIssueType         *string           `json:"jira_issue_type"`
	JiraParentKey         *string           `json:"jira_parent_key"`
	JiraInSprint          bool              `json:"jira_in_sprint"`
	JiraAssigneeAccountID *string           `json:"jira_assignee_account_id"`
	JiraAssigneeName      *string           `json:"jira_assignee_name"`
	JiraAssigneeEmail     *string           `json:"jira_assignee_email"`
	ClaudeSessionID       *string           `json:"claude_session_id"`
	LauncherName          *string           `json:"launcher_name"`
	LauncherResolved      *string           `json:"launcher_resolved"`
	LastLaunchedWith      *string           `json:"last_launched_with"`
	LastLaunchedTools     *string           `json:"last_launched_tools"`
	ToolOverrides         wireToolOverrides `json:"tool_overrides"`
	LastUserPrompt        *string           `json:"last_user_prompt"`
	JudgeMode             string            `json:"judge_mode"`
	ManagerMode           string            `json:"manager_mode"`
	AutoCompactMode       string            `json:"auto_compact_mode"`
	JudgeDefault          bool              `json:"judge_default"`
	ManagerDefault        bool              `json:"manager_default"`
	AutoCompactDefault    bool              `json:"auto_compact_default"`
	JudgeLastColumn       *string           `json:"judge_last_column"`
	JudgeLastReason       *string           `json:"judge_last_reason"`
	JudgeLastSource       *string           `json:"judge_last_source"`
	JudgeLastAt           *int64            `json:"judge_last_at"`
	AutoResumeSuppressed  bool              `json:"auto_resume_suppressed"`
	IdleClosed            bool              `json:"idle_closed"`
	Archived              bool              `json:"archived"`
	FolderID              *int64            `json:"folder_id"`
	GithubLabel           *string           `json:"github_label"`
	IntegrationBranch     *string           `json:"integration_branch"`
	SlackPermalink        *string           `json:"slack_permalink"`
	FirstInProgressAt     *int64            `json:"first_in_progress_at"`
	DoneAt                *int64            `json:"done_at"`
	SeenAt                *int64            `json:"seen_at"`
	CreatedAt             int64             `json:"created_at"`
	UpdatedAt             int64             `json:"updated_at"`
	Orchestrator          *wireOrchestrator `json:"orchestrator"`
	Workspaces            []WireWorkspace   `json:"workspaces"`
	DependsOn             []int64           `json:"depends_on"`
}

type wireToolOverrides struct {
	MCP     map[string]bool `json:"mcp"`
	Skills  map[string]bool `json:"skills"`
	Plugins map[string]bool `json:"plugins"`
	Tools   map[string]bool `json:"tools"`
}

type wireOrchestrator struct {
	Kind              string `json:"kind"`
	VerifyAttempts    int64  `json:"verify_attempts"`
	VerifyMaxAttempts int64  `json:"verify_max_attempts"`
}

// WireWorkspace is the tasks group's workspaceSchema (status a free string, base_branch nullable).
type WireWorkspace struct {
	ID           int64   `json:"id"`
	TaskID       int64   `json:"task_id"`
	RepoID       int64   `json:"repo_id"`
	RepoName     string  `json:"repo_name"`
	RepoSSHHost  *string `json:"repo_ssh_host"`
	BranchName   *string `json:"branch_name"`
	BaseBranch   *string `json:"base_branch"`
	WorktreePath *string `json:"worktree_path"`
	Status       string  `json:"status"`
	IsPrimary    bool    `json:"is_primary"`
	UseWorktree  bool    `json:"use_worktree"`
}

func ms(sec int64) int64 { return sec * 1000 }

func msOrNil(sec *int64) *int64 {
	if sec == nil {
		return nil
	}
	v := *sec * 1000
	return &v
}

// presenter carries what one response resolves once for every task it presents.
type presenter struct {
	launchers     *agents.Settings
	jiraOn        bool
	slackOn       bool
	autoCompactOn bool
}

func (s *Service) presenter() presenter {
	as := s.agentSettings()
	return presenter{
		launchers: as, jiraOn: as.ExtensionEnabled("jira"), slackOn: as.ExtensionEnabled("slack"),
		autoCompactOn: AutoCompactJobOn(s.DB, s.Settings.Get()),
	}
}

// toTask is present.ts toTask.
func (p presenter) toTask(t *Task, dependsOn []int64, agent *string) WireTask {
	if dependsOn == nil {
		dependsOn = []int64{}
	}
	extra := ParseExtraOverrides(t.ExtraOverrides)
	w := WireTask{
		Agent: agent, ID: t.ID, Title: t.Title, Description: t.Description, ColumnID: t.ColumnID,
		JiraKey: t.JiraKey, JiraIssueType: t.JiraIssueType, JiraParentKey: t.JiraParentKey,
		JiraInSprint:          t.JiraInSprint == 1 && p.jiraOn,
		JiraAssigneeAccountID: t.JiraAssigneeAccountID, JiraAssigneeName: t.JiraAssigneeName,
		JiraAssigneeEmail: t.JiraAssigneeEmail, ClaudeSessionID: t.ClaudeSessionID,
		LauncherName: t.LauncherName, LauncherResolved: p.resolvedLauncher(t.LauncherName),
		LastLaunchedWith: t.LastLaunchedWith, LastLaunchedTools: t.LastLaunchedMCP,
		ToolOverrides: wireToolOverrides{
			MCP: ParseMCPOverrides(t.MCPOverrides), Skills: extra.Skills, Plugins: extra.Plugins, Tools: extra.Tools,
		},
		LastUserPrompt: t.LastUserPrompt,
		JudgeMode:      DecodeMode(t.JudgeEnabled), ManagerMode: DecodeMode(t.ManagerEnabled),
		AutoCompactMode: DecodeMode(t.AutoCompactEnabled),
		// What Default resolves to, so the mode dropdown can say "Default (On)" — as launcher_resolved.
		JudgeDefault:       defaultOn(p.launchers, "judge", "session_stop", primaryRepoOf(t)),
		ManagerDefault:     defaultOn(p.launchers, "manager", "manager_session_handoff", primaryRepoOf(t)),
		AutoCompactDefault: p.autoCompactOn,
		JudgeLastColumn:    t.JudgeLastColumn, JudgeLastReason: t.JudgeLastReason,
		JudgeLastSource: t.JudgeLastSource, JudgeLastAt: msOrNil(t.JudgeLastAt),
		AutoResumeSuppressed: t.AutoResumeSuppressed == 1, IdleClosed: t.IdleClosed == 1,
		Archived: t.Archived == 1, FolderID: t.FolderID, GithubLabel: t.GithubLabel,
		IntegrationBranch: t.IntegrationBranch,
		FirstInProgressAt: msOrNil(t.FirstInProgressAt), DoneAt: msOrNil(t.DoneAt), SeenAt: msOrNil(t.SeenAt),
		CreatedAt: ms(t.CreatedAt), UpdatedAt: ms(t.UpdatedAt),
		Orchestrator: toOrchestrator(t.Orchestrator),
		Workspaces:   make([]WireWorkspace, 0, len(t.Workspaces)),
		DependsOn:    dependsOn,
	}
	if p.slackOn {
		w.SlackPermalink = t.SlackPermalink
	}
	for _, ws := range t.Workspaces {
		w.Workspaces = append(w.Workspaces, WireWorkspace{
			ID: ws.ID, TaskID: ws.TaskID, RepoID: ws.RepoID, RepoName: ws.RepoName, RepoSSHHost: ws.RepoSSHHost,
			BranchName: ws.BranchName, BaseBranch: ws.BaseBranch, WorktreePath: ws.WorktreePath,
			Status: ws.Status, IsPrimary: ws.IsPrimary, UseWorktree: ws.UseWorktree,
		})
	}
	return w
}

// primaryRepoOf is PrimaryRepoID over the loaded workspaces (already ordered is_primary DESC, id ASC).
func primaryRepoOf(t *Task) *int64 {
	if len(t.Workspaces) == 0 {
		return nil
	}
	return &t.Workspaces[0].RepoID
}

// resolvedLauncher is resolveInteractiveLauncher(pin).name, or null when no harness is on.
func (p presenter) resolvedLauncher(pin *string) *string {
	name := ""
	if pin != nil {
		name = *pin
	}
	l, err := p.launchers.ResolveInteractiveLauncher(name)
	if err != nil {
		return nil
	}
	return &l.Name
}

// toOrchestrator is present.ts toOrchestrator over parseOrchestrator: only the two facts a client
// needs — project or child, and a child's verify loop.
func toOrchestrator(raw *string) *wireOrchestrator {
	if raw == nil || *raw == "" {
		return nil
	}
	var v any
	if json.Unmarshal([]byte(*raw), &v) != nil {
		return nil
	}
	var o map[string]any
	switch x := v.(type) {
	case map[string]any:
		o = x
	case []any: // typeof [] === "object", and an array has no kind: a project
		o = map[string]any{}
	default:
		return nil
	}
	if o["kind"] != "child" {
		return &wireOrchestrator{Kind: "project"}
	}
	w := &wireOrchestrator{Kind: "child", VerifyMaxAttempts: VerifyMaxAttempts}
	if f, ok := o["verifyAttempts"].(float64); ok && !math.IsInf(f, 0) {
		w.VerifyAttempts = int64(f)
	}
	return w
}

// Present is one task as the wire resource, its edges and agent read per task (the single-task routes).
func (s *Service) Present(ctx context.Context, t *Task) (WireTask, error) {
	deps, err := s.DependenciesOf(ctx, t.ID)
	if err != nil {
		return WireTask{}, err
	}
	role, err := s.latestRunRole(ctx, t.ID)
	if err != nil {
		return WireTask{}, err
	}
	return s.presenter().toTask(t, deps, role), nil
}
