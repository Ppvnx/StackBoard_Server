package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// ── reads ─────────────────────────────────────────────────────────────────

// ProjectSummary is a project as the list renders it.
type ProjectSummary struct {
	ID                    int64
	JiraKey, Title        string
	Status, Goal          string
	HasPRD, Stopped       bool
	ChildCount, DoneCount int
	UpdatedAt             int64 // seconds
}

func terminalCol(c string) bool { return c == "done" || c == "obsolete" }

// listProjects: every project, LIVE first and archived (done or stopped) last, recency within a group —
// the tab opens on projects[0], and a bulk touch of done epics once buried the running one. hasPrd is
// a badge read off the blob, never the file (an ssh round-trip per project on every page load).
func (o *Orchestrator) listProjects() []ProjectSummary {
	all, err := o.d.Tasks.List(bg)
	if err != nil {
		return nil
	}
	out := []ProjectSummary{}
	for _, t := range all {
		m, _ := Parse(t.Orchestrator)
		if m == nil {
			continue
		}
		kids := o.children(t.JiraKey)
		done := 0
		for _, c := range kids {
			if terminalCol(c.ColumnID) {
				done++
			}
		}
		out = append(out, ProjectSummary{ID: t.ID, JiraKey: t.JiraKey, Title: t.Title, Status: m.Status, Goal: m.Goal,
			HasPRD: m.PRDPath != "" || jsTrim(m.PRD) != "", ChildCount: len(kids), DoneCount: done,
			UpdatedAt: t.UpdatedAt, Stopped: m.Stopped})
	}
	archived := func(p ProjectSummary) int {
		if p.Status == "done" || p.Stopped {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(out, func(a, b ProjectSummary) int {
		if d := archived(a) - archived(b); d != 0 {
			return d
		}
		return int(b.UpdatedAt - a.UpdatedAt)
	})
	return out
}

// ChildSummary is a card under a project, as the detail renders it.
type ChildSummary struct {
	ID                        int64
	JiraKey, Title, Column    string
	FeatureID                 *string
	DependsOn                 []int64
	CardType                  string
	Delivers                  []string
	Description, Verification string
	BlockedBy                 []string
	Phase                     *string
	LiveRole                  *string
	PendingQuestion           bool
	State                     ChildState
	Meta                      *ChildMeta // nil when the task carries no child blob
}

// ContractView is a contract item with its live delivery status.
type ContractView struct {
	ContractItem
	Status string   // pending | building | delivered
	Cards  []string // feature ids delivering it
}

// ProjectDetail is getProject.
type ProjectDetail struct {
	ID                int64
	JiraKey, Title    string
	Meta              *ProjectMeta
	Children          []ChildSummary
	Contract          []ContractView
	IntegrationBranch *string
	KeeperTaskID      *int64
}

// getProject materialises a project: its cards with the state matrix's inputs, the contract with live
// status, and the PRD read from its file.
func (o *Orchestrator) getProject(id int64) *ProjectDetail {
	t, meta := o.project(id)
	if meta == nil {
		return nil
	}
	depMap := o.dependencyMap()
	rows := o.children(t.JiraKey)
	byID := map[int64]*tasks.Task{}
	metaOf := map[int64]*ChildMeta{}
	for _, c := range rows {
		byID[c.ID] = c
		_, metaOf[c.ID] = Parse(c.Orchestrator)
	}
	roles := map[int64]*string{}
	pending := map[int64]bool{}
	siblingVerifying := false
	for _, c := range rows {
		if r := o.runningRun(c.ID); r != nil {
			role := "session"
			if r.Role != nil {
				role = *r.Role
			}
			roles[c.ID] = &role
			pending[c.ID] = r.PendingQuestion != nil && *r.PendingQuestion != ""
			if c.ColumnID == "pending_done" && role == "verifier" {
				siblingVerifying = true
			}
		}
	}
	cascade := meta.CascadeActive()
	children := []ChildSummary{}
	for _, c := range rows {
		cm := metaOf[c.ID]
		deps := depMap[c.ID]
		if deps == nil {
			deps = []int64{}
		}
		blockedBy := []string{}
		for _, d := range deps {
			dep := byID[d]
			if dep == nil || terminalCol(dep.ColumnID) {
				continue
			}
			label := ""
			if dm := metaOf[d]; dm != nil {
				label = dm.FeatureID
			}
			if label == "" {
				label = dep.JiraKey
			}
			if label == "" {
				label = "#" + strconv.FormatInt(d, 10)
			}
			blockedBy = append(blockedBy, label)
		}
		cs := ChildSummary{ID: c.ID, JiraKey: c.JiraKey, Title: c.Title, Column: c.ColumnID, DependsOn: deps,
			CardType: "code", Delivers: []string{}, Description: c.Description, BlockedBy: blockedBy,
			LiveRole: roles[c.ID], PendingQuestion: pending[c.ID], Meta: cm}
		in := ChildStateInput{Column: c.ColumnID, BlockedBy: blockedBy, CascadeActive: cascade,
			PendingQuestion: pending[c.ID]}
		if cs.LiveRole != nil {
			in.LiveRole = *cs.LiveRole
		}
		in.SiblingVerifying = siblingVerifying && in.LiveRole != "verifier"
		if cm != nil {
			fid := cm.FeatureID
			cs.FeatureID = &fid
			cs.CardType = cm.CardTypeOr()
			if cm.Delivers != nil {
				cs.Delivers = cm.Delivers
			}
			if cm.Phase != "" {
				p := cm.Phase
				cs.Phase = &p
			}
			cs.Verification = cm.Verification
			in.ParkReason, in.ReviewAttempts, in.VerifyAttempts = cm.ParkReason, cm.ReviewAttempts, cm.VerifyAttempts
			in.PRApproved, in.SkipVerify, in.CardType, in.Blockers = cm.PRApproved, cm.SkipVerify, cm.CardType, cm.Blockers
		}
		cs.State = DescribeChildState(in)
		children = append(children, cs)
	}
	slices.SortStableFunc(children, func(a, b ChildSummary) int { return int(a.ID - b.ID) })
	contract := []ContractView{}
	for _, item := range meta.Contract {
		v := ContractView{ContractItem: item, Status: "pending", Cards: []string{}}
		allDone, anyMoved, n := true, false, 0
		for _, ch := range children {
			if !slices.Contains(ch.Delivers, item.ID) {
				continue
			}
			n++
			if ch.State.Tone != "done" {
				allDone = false
			}
			if ch.Column != "backlog" {
				anyMoved = true
			}
			if ch.FeatureID != nil {
				v.Cards = append(v.Cards, *ch.FeatureID)
			} else {
				v.Cards = append(v.Cards, ch.JiraKey)
			}
		}
		if n > 0 && allDone {
			v.Status = "delivered"
		} else if anyMoved {
			v.Status = "building"
		}
		contract = append(contract, v)
	}
	meta.PRD, _ = o.readPRD(t.ID, false)
	d := &ProjectDetail{ID: t.ID, JiraKey: t.JiraKey, Title: t.Title, Meta: meta, Children: children, Contract: contract}
	if t.IntegrationBranch != nil && jsTrim(*t.IntegrationBranch) != "" {
		b := jsTrim(*t.IntegrationBranch)
		d.IntegrationBranch = &b
	}
	if meta.KeeperTaskID != nil && *meta.KeeperTaskID != 0 && o.task(*meta.KeeperTaskID) != nil {
		d.KeeperTaskID = meta.KeeperTaskID
	}
	return d
}

// IsCascadeManagedCard: the task is a card of a project in a build phase — the dispatch cascade owns
// it end to end, so Auto Start's wake rules must stand down. Lock-free (a read, called from other
// subsystems' synchronous listeners).
func (o *Orchestrator) IsCascadeManagedCard(orchestrator, jiraParentKey *string) bool {
	if jiraParentKey == nil || *jiraParentKey == "" {
		return false
	}
	if _, c := Parse(orchestrator); c == nil {
		return false
	}
	epic := o.epicByKey(*jiraParentKey)
	if epic == nil {
		return false
	}
	m, _ := Parse(epic.Orchestrator)
	return m != nil && IsBuildPhase(m.Status)
}

// ── create ────────────────────────────────────────────────────────────────

// CreateInput is createProject's input.
type CreateInput struct {
	Title, Goal string
	RepoIDs     []int64
	JiraKey     string // back the project with an existing Jira epic
}

// createProject: an epic carrying a fresh discovery-stage blob (Judge/Manager off — the orchestrator
// drives these sessions), its feature branch named from the start and ensured on origin, and its keeper.
// issue is the pre-fetched Jira epic (network, outside the lock) when JiraKey is set.
func (o *Orchestrator) createProject(in CreateInput, issue *tasks.JiraIssue) (*ProjectDetail, error) {
	goal := in.Goal
	var t *tasks.Task
	var err error
	if issue != nil {
		if strings.ToLower(issue.IssueType) != "epic" {
			it := issue.IssueType
			if it == "" {
				it = "?"
			}
			return nil, fmt.Errorf("%s is a %s, not an Epic", issue.Key, it)
		}
		var dup int64
		if o.d.DB.QueryRow(`SELECT id FROM task WHERE jira_key = ?`, issue.Key).Scan(&dup) == nil {
			return nil, fmt.Errorf("%s is already on the board (task #%d)", issue.Key, dup)
		}
		if goal == "" {
			goal = issue.Description
		}
		title, desc := issue.Summary, issue.Description
		if title == "" {
			title = in.Title
		}
		if desc == "" {
			desc = in.Goal
		}
		it := issue.IssueType
		t, err = o.d.Tasks.Create(bg, tasks.CreateInput{Title: title, Description: desc, RepoIDs: in.RepoIDs, JiraKey: issue.Key,
			IssueType: &it, ParentKey: issue.ParentKey, AssigneeAccountID: issue.AssigneeAccountID,
			AssigneeName: issue.AssigneeName, AssigneeEmail: issue.AssigneeEmail})
	} else {
		epic := "Epic"
		t, err = o.d.Tasks.Create(bg, tasks.CreateInput{Title: in.Title, Description: in.Goal, RepoIDs: in.RepoIDs, IssueType: &epic})
	}
	if err != nil {
		return nil, err
	}
	repoIDs := in.RepoIDs
	if repoIDs == nil {
		repoIDs = []int64{}
	}
	o.setJudgeManagerOff(t.ID)
	o.writeProject(t.ID, &ProjectMeta{Kind: "project", Status: "discovery", Goal: goal, Contract: []ContractItem{}, RepoIDs: repoIDs})
	if err := o.d.Tasks.SetEpicIntegrationBranch(bg, t.ID, true, ""); err != nil {
		log.Printf("[orchestrator] feature branch for %s: %v", t.JiraKey, err)
	}
	o.ensureFeatureBranch(t.ID)
	o.syncKeeper(t.ID)
	return o.getProject(t.ID), nil
}

// ── the keeper ────────────────────────────────────────────────────────────

// syncKeeper is syncKeeperTask: one standing board task per project whose session keeps the project
// running. Idempotent: creates the task if missing, (re)spawns its session if dead — resuming its own
// conversation — and stands it down (stop + Done) once the project is done or stopped. It runs in the
// primary repo ROOT (no worktree), with a /goal kickoff, Judge/Manager off. Best-effort throughout.
func (o *Orchestrator) syncKeeper(projectID int64) *int64 {
	epic, meta := o.project(projectID)
	if meta == nil {
		return nil
	}
	wanted := meta.Status != "done" && !meta.Stopped
	var keeper *tasks.Task
	if meta.KeeperTaskID != nil {
		keeper = o.task(*meta.KeeperTaskID)
	}
	if !wanted {
		if keeper == nil {
			return nil
		}
		if run := o.live(keeper.ID); run != 0 {
			o.stop(run, pty.StopOpts{Silent: true})
		}
		if keeper.ColumnID != "done" {
			o.move(keeper.ID, "done")
		}
		return &keeper.ID
	}
	if len(epic.Workspaces) == 0 {
		return nil // nowhere to run yet: the next monitor pass makes one
	}
	repoID := epic.Workspaces[0].RepoID
	if keeper == nil {
		k, err := o.d.Tasks.Create(bg, tasks.CreateInput{
			Title: "Keep " + epic.JiraKey + " running",
			Description: "Standing keeper for orchestrator project " + epic.JiraKey + " — " + epic.Title + ".\n\n" +
				"Watches the project, unsticks whatever stalls, and surfaces (never answers) " +
				"anything that needs the user. Created and driven by StackBoard; stops itself " +
				"when the project is Done or Stopped.",
			RepoIDs:     []int64{repoID},
			RepoConfigs: []tasks.RepoConfig{{RepoID: repoID, UseWorktree: false}},
		})
		if err != nil {
			log.Printf("[orchestrator] keeper for %s not created: %v", epic.JiraKey, err)
			return nil
		}
		keeper = k
		o.setJudgeManagerOff(k.ID)
		o.updateProject(projectID, func(m *ProjectMeta) { m.KeeperTaskID = &k.ID })
	}
	if o.live(keeper.ID) != 0 {
		return &keeper.ID
	}
	if keeper.ColumnID != "in_progress" {
		o.move(keeper.ID, "in_progress")
	}
	if err := o.d.Worktrees.Provision(bg, keeper.ID); err != nil {
		log.Printf("[orchestrator] keeper for %s failed to start: %v", epic.JiraKey, err)
		return &keeper.ID
	}
	a := o.agent("keeper")
	o.clearQueued(keeper.ID)
	o.enqueueMessage(keeper.ID, RenderKickoff(o.kickoffTemplate("keeper", "keeper_kickoff_template"), map[string]any{
		"project_key": epic.JiraKey, "project_id": projectID, "title": epic.Title}))
	opts := stageOpts(a, "keeper")
	opts.AutoTitle = tasks.SessionTitleFor(keeper)
	if keeper.ClaudeSessionID != nil {
		opts.ResumeTitle = *keeper.ClaudeSessionID
	}
	run, err := o.start(keeper.ID, opts)
	if err != nil {
		log.Printf("[orchestrator] keeper for %s failed to start: %v", epic.JiraKey, err)
		return &keeper.ID
	}
	o.deliverKickoff(keeper.ID, run)
	return &keeper.ID
}

// ── the feature branch ────────────────────────────────────────────────────

// featureBranch is projectFeatureBranch: epic/<slug(KEY)> by default — every card is cut from it,
// PRs into it and is verified against it; the project lands on the default branch as ONE merge.
func (o *Orchestrator) featureBranch(projectID int64) string {
	t := o.task(projectID)
	if t == nil || t.IntegrationBranch == nil {
		return ""
	}
	return jsTrim(*t.IntegrationBranch)
}

// ensureEpicBranch creates branch on origin off origin/<base>'s tip when absent (a ref push, no
// checkout). Idempotent; an error is git's.
func ensureEpicBranch(repoPath, branch, base string) error {
	_ = git.FetchOrigin(repoPath, "") // offline-friendly: the last-known origin/<base> still works
	out, err := git.Run(repoPath, "", 0, "ls-remote", "--heads", "origin", branch)
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) != "" {
		return nil
	}
	_, err = git.Run(repoPath, "", 0, "push", "origin", "origin/"+base+":refs/heads/"+branch)
	return err
}

// ensureFeatureBranch: the branch exists on origin for every repo the project builds in (best-effort
// per repo — a hard failure mid-cascade would strand the project).
func (o *Orchestrator) ensureFeatureBranch(projectID int64) {
	branch := o.featureBranch(projectID)
	t := o.task(projectID)
	if branch == "" || t == nil {
		return
	}
	for _, ws := range t.Workspaces {
		r := o.repo(ws.RepoID)
		if r == nil {
			continue
		}
		if err := ensureEpicBranch(r.Path, branch, r.DefaultBase); err != nil {
			log.Printf("[orchestrator] could not ensure %s in %s: %v", branch, r.Name, err)
		}
	}
}

// RetargetChildPR points a card's freshly opened PR at the epic's integration branch (ensuring the
// branch first): the agent-hooks route calls it after recording a `gh pr create`. Best-effort.
func RetargetChildPR(url, repoPath, branch, base string) bool {
	if err := ensureEpicBranch(repoPath, branch, base); err != nil {
		log.Printf("[epic-branch] failed to ensure %s in %s: %v", branch, repoPath, err)
		return false
	}
	if _, err := run("", nil, 15*time.Second, "gh", "pr", "edit", url, "--base", branch); err != nil {
		log.Printf("[epic-branch] failed to retarget %s onto %s: %v", url, branch, err)
		return false
	}
	return true
}

// stopProjectSessions stops the epic's and every card's live session — silently: a deliberate switch.
func (o *Orchestrator) stopProjectSessions(projectID int64) {
	t := o.task(projectID)
	if t == nil {
		return
	}
	ids := []int64{projectID}
	for _, c := range o.children(t.JiraKey) {
		ids = append(ids, c.ID)
	}
	for _, id := range ids {
		if run := o.live(id); run != 0 {
			o.stop(run, pty.StopOpts{Silent: true})
		}
	}
}

// applyFeatureBranchToCards repoints every card's workspaces at the feature branch (cleared ⇒ the
// repo's own default, so turning it OFF is as complete as turning it on), after stopping every live
// session — and hands each card a clean respawn budget, since the switch did the stopping. Ensures the
// branch and retargets open card PRs.
func (o *Orchestrator) applyFeatureBranchToCards(projectID int64) int {
	t := o.task(projectID)
	if t == nil {
		return 0
	}
	branch := o.featureBranch(projectID)
	o.stopProjectSessions(projectID)
	moved := 0
	for _, card := range o.children(t.JiraKey) {
		_, cm := Parse(card.Orchestrator)
		if cm == nil {
			continue
		}
		if cm.Respawns != 0 {
			cm.Respawns = 0
			o.writeChild(card.ID, cm)
		}
		for _, ws := range card.Workspaces {
			target := branch
			if target == "" {
				if r := o.repo(ws.RepoID); r != nil {
					target = r.DefaultBase
				}
			}
			if target == "" || (ws.BaseBranch != nil && *ws.BaseBranch == target) {
				continue
			}
			if _, err := o.d.DB.Exec(`UPDATE workspace SET base_branch = ? WHERE id = ?`, target, ws.ID); err == nil {
				moved++
			}
		}
	}
	if moved > 0 {
		o.d.Tasks.InvalidateCache()
	}
	if branch != "" {
		o.ensureFeatureBranch(projectID)
		o.retargetOpenCardPRs(projectID, branch)
	}
	return moved
}

func (o *Orchestrator) retargetOpenCardPRs(projectID int64, branch string) {
	t := o.task(projectID)
	if t == nil {
		return
	}
	for _, card := range o.childCards(t.JiraKey) {
		ws := primaryWS(card)
		if ws == nil {
			continue
		}
		r := o.repo(ws.RepoID)
		if r == nil {
			continue
		}
		for _, pr := range o.taskPRs(card.ID) {
			if _, err := run(r.Path, nil, 20*time.Second, "gh", "pr", "edit", pr.URL, "--base", branch); err != nil {
				log.Printf("[orchestrator] could not retarget %s onto %s: %v", pr.URL, branch, err)
			}
		}
	}
}

// RetargetIntegrationBranch is tasks.Hooks.RetargetIntegrationBranch (the task PATCH that edits an
// epic's integration_branch): applyFeatureBranchToCards, then resumeProject — resume LAST.
func (o *Orchestrator) RetargetIntegrationBranch(taskID int64) {
	defer o.lock()()
	o.applyFeatureBranchToCards(taskID)
	o.resumeProject(taskID, false)
}

// kickoffBaseBranch is {base_branch}: the feature branch, else the primary repo's default, else
// "main" — never empty (an unknown {var} would ship verbatim into the agent's first turn).
func (o *Orchestrator) kickoffBaseBranch(projectID int64) string {
	if b := o.featureBranch(projectID); b != "" {
		return b
	}
	if t := o.task(projectID); t != nil {
		if ws := primaryWS(t); ws != nil {
			if r := o.repo(ws.RepoID); r != nil && r.DefaultBase != "" {
				return r.DefaultBase
			}
		}
	}
	return "main"
}

// ── repos, dissolve, delete ───────────────────────────────────────────────

// initLocalRepo: `git init -b main` + an empty commit so worktrees can branch; no-op on a repo.
func initLocalRepo(abs string) error {
	if _, err := os.Stat(filepath.Join(abs, ".git")); err == nil {
		return nil
	}
	if err := os.MkdirAll(abs, 0o777); err != nil {
		return err
	}
	if _, err := run("", nil, 0, "git", "init", "-b", "main", abs); err != nil {
		return err
	}
	_, err := run("", nil, 0, "git", "-C", abs, "commit", "--allow-empty", "-m", "Initial commit")
	return err
}

// attachRepo is attachProjectRepo: an existing repo, or a brand-new one created at newRepoPath. The
// epic gets a pending workspace (primary when first) based on the feature branch.
func (o *Orchestrator) attachRepo(projectID int64, repoID *int64, newRepoPath string) (*ProjectDetail, error) {
	t, meta := o.project(projectID)
	if meta == nil {
		return nil, nil
	}
	if newRepoPath != "" {
		if err := initLocalRepo(newRepoPath); err != nil {
			return nil, err
		}
		r, err := o.d.Repos.Add(newRepoPath, "")
		if err != nil {
			return nil, err
		}
		repoID = &r.ID
	}
	if repoID == nil {
		return nil, errors.New("repoId or newRepoPath required")
	}
	r := o.repo(*repoID)
	if r == nil {
		return nil, fmt.Errorf("unknown repo %d", *repoID)
	}
	var already int64
	if o.d.DB.QueryRow(`SELECT id FROM workspace WHERE task_id = ? AND repo_id = ?`, projectID, *repoID).Scan(&already) != nil {
		base := o.featureBranch(projectID)
		if base == "" {
			base = r.DefaultBase
		}
		primary := 0
		if len(t.Workspaces) == 0 {
			primary = 1
		}
		if _, err := o.d.DB.Exec(`INSERT INTO workspace (task_id, repo_id, base_branch, status, is_primary, use_worktree, branch_name)
		   VALUES (?, ?, ?, 'pending', ?, 1, NULL)`, projectID, *repoID, base, primary); err != nil {
			return nil, err
		}
	}
	o.ensureFeatureBranch(projectID)
	if !slices.Contains(meta.RepoIDs, *repoID) {
		meta.RepoIDs = append(meta.RepoIDs, *repoID)
		o.writeProject(projectID, meta)
	} else {
		o.d.Tasks.InvalidateCache()
	}
	return o.getProject(projectID), nil
}

// dissolve is dissolveProject: the epic and every card stay as ORDINARY tickets; the blobs, the DAG
// edges, the keeper and every live session go. Ledger rows stay. Answers the released card ids.
func (o *Orchestrator) dissolve(projectID int64) []int64 {
	epic, meta := o.project(projectID)
	if meta == nil {
		return []int64{}
	}
	o.stopProjectSessions(projectID)
	if meta.KeeperTaskID != nil {
		if run := o.live(*meta.KeeperTaskID); run != 0 {
			o.stop(run, pty.StopOpts{Silent: true})
		}
		_, _ = o.d.Tasks.Delete(bg, *meta.KeeperTaskID)
	}
	cards := o.childCards(epic.JiraKey)
	ids := []int64{}
	err := db.WithTx(bg, o.d.DB, func(q db.Querier) error {
		for _, c := range cards {
			if _, err := q.ExecContext(bg, `DELETE FROM task_dependency WHERE task_id = ? OR depends_on_task_id = ?`, c.ID, c.ID); err != nil {
				return err
			}
			if _, err := q.ExecContext(bg, `UPDATE task SET orchestrator = NULL, updated_at = unixepoch() WHERE id = ?`, c.ID); err != nil {
				return err
			}
		}
		_, err := q.ExecContext(bg, `UPDATE task SET orchestrator = NULL, updated_at = unixepoch() WHERE id = ?`, projectID)
		return err
	})
	if err != nil {
		log.Printf("[orchestrator] dissolve %d: %v", projectID, err)
	}
	o.d.Tasks.InvalidateCache()
	for _, c := range cards {
		ids = append(ids, c.ID)
	}
	for _, id := range append([]int64{projectID}, ids...) {
		o.d.Bus.Emit(bus.TaskChanged, bus.TaskRef{TaskID: id})
	}
	return ids
}

// deleteProject: every card's session stopped (hard) and the card deleted, then the epic's.
func (o *Orchestrator) deleteProject(p *ProjectDetail) {
	for _, c := range p.Children {
		if run := o.live(c.ID); run != 0 {
			o.stop(run, pty.StopOpts{Hard: true, Silent: true})
		}
		_, _ = o.d.Tasks.Delete(bg, c.ID)
	}
	if run := o.live(p.ID); run != 0 {
		o.stop(run, pty.StopOpts{Hard: true, Silent: true})
	}
	_, _ = o.d.Tasks.Delete(bg, p.ID)
}

// ── planning ──────────────────────────────────────────────────────────────

// SubtaskInput is create_subtask's arguments.
type SubtaskInput struct {
	FeatureID, Title, Description, Verification string
	DependsOn, Delivers                         []string
	CardType                                    string
	TasteGate                                   bool
}

// SubtaskResult is createChildCard's answer.
type SubtaskResult struct {
	ID         int64    `json:"id"`
	JiraKey    string   `json:"jiraKey"`
	FeatureID  string   `json:"featureId"`
	Unresolved []string `json:"unresolved"`
}

// createChildCard: a card under the epic, cut from the FEATURE BRANCH, carrying a child blob stamped
// with the phase it was planned under; deps resolve only to EXISTING siblings (the planner creates in
// dependency order) and the unresolved ids are returned. jiraKey is the pre-filed Jira child ("" =
// a local SB- key).
func (o *Orchestrator) createChildCard(projectID int64, in SubtaskInput, jiraKey string) (*SubtaskResult, error) {
	t, meta := o.project(projectID)
	if meta == nil {
		return nil, errors.New("not an orchestrator project")
	}
	repoIDs := meta.RepoIDs
	if len(t.Workspaces) > 0 {
		repoIDs = nil
		for _, w := range t.Workspaces {
			repoIDs = append(repoIDs, w.RepoID)
		}
	}
	var cfgs []tasks.RepoConfig
	if fb := o.featureBranch(projectID); fb != "" {
		for _, id := range repoIDs {
			cfgs = append(cfgs, tasks.RepoConfig{RepoID: id, UseWorktree: true, BaseBranch: fb})
		}
	}
	parent := t.JiraKey
	child, err := o.d.Tasks.Create(bg, tasks.CreateInput{Title: in.Title, Description: in.Description, RepoIDs: repoIDs,
		RepoConfigs: cfgs, JiraKey: jiraKey, ParentKey: &parent})
	if err != nil {
		return nil, err
	}
	o.setJudgeManagerOff(child.ID)
	cm := &ChildMeta{Kind: "child", FeatureID: in.FeatureID, Verification: in.Verification, TasteGate: in.TasteGate}
	if in.CardType != "code" {
		cm.CardType = in.CardType
	}
	if len(in.Delivers) > 0 {
		cm.Delivers = in.Delivers
	}
	if meta.Audit != nil && meta.Audit.Status == "running" && meta.Audit.Phase != "" {
		cm.Phase = meta.Audit.Phase
	} else if a := ActivePhase(meta); a != nil {
		cm.Phase = a.ID
	}
	o.writeChild(child.ID, cm)
	unresolved := []string{}
	for _, dep := range in.DependsOn {
		var blocker int64
		for _, c := range o.children(t.JiraKey) {
			if c.ID == child.ID {
				continue
			}
			if _, m := Parse(c.Orchestrator); m != nil && m.FeatureID == dep {
				blocker = c.ID
				break
			}
		}
		if blocker != 0 {
			_ = o.d.Tasks.AddDependency(bg, child.ID, blocker)
		} else {
			unresolved = append(unresolved, dep)
		}
	}
	return &SubtaskResult{ID: child.ID, JiraKey: child.JiraKey, FeatureID: in.FeatureID, Unresolved: unresolved}, nil
}

// fileJiraChild files the card under a real Jira epic (not a local SB- key); best-effort — a Jira
// failure falls back to a local key. Runs OUTSIDE the lock (network).
func (o *Orchestrator) fileJiraChild(ctx context.Context, epicKey, title, description string) string {
	if strings.HasPrefix(epicKey, "SB-") || o.d.CreateJiraIssue == nil {
		if !strings.HasPrefix(epicKey, "SB-") {
			log.Printf("createChildCard: jira createIssue under %s failed: jira not configured", epicKey)
		}
		return ""
	}
	key, err := o.d.CreateJiraIssue(ctx, title, description, epicKey)
	if err != nil {
		log.Printf("createChildCard: jira createIssue under %s failed: %v", epicKey, err)
		return ""
	}
	return key
}

// finalizePlan: ensure the feature branch BEFORE the first `git worktree add`, save the spec and enter
// building, then commit the spec beside the PRD and publish both to the default branch (best-effort —
// the spec also rides the blob and every worker kickoff).
func (o *Orchestrator) finalizePlan(projectID int64, spec string) *ProjectDetail {
	o.ensureFeatureBranch(projectID)
	o.updateProject(projectID, func(m *ProjectMeta) { m.Spec, m.Status = spec, "building" })
	detail := o.getProject(projectID)
	key := "Project"
	n := 0
	cards := []string{}
	if detail != nil {
		key, n = detail.JiraKey, len(detail.Children)
		for _, c := range detail.Children {
			if c.FeatureID != nil {
				cards = append(cards, *c.FeatureID)
			} else {
				cards = append(cards, c.JiraKey)
			}
		}
	}
	o.notify(projectID, "auto_start", key+": planning done — building started")
	o.record(projectID, 0, "plan_finalized", fmt.Sprintf("Plan finalized — %d card(s); building started.", n), map[string]any{"cards": cards})
	t, meta := o.project(projectID)
	ctx := o.resolveTaskRepo(projectID)
	if t != nil && meta.PRDPath != "" && ctx != nil && o.inWorktree(projectID, ctx) && jsTrim(spec) != "" {
		rel := SpecRelPath(meta.PRDPath)
		if err := writeAndCommit(ctx, rel, withNewline(spec), "docs: technical spec for "+t.JiraKey); err != nil {
			log.Printf("[orchestrator] spec publish failed for project %d: %v", projectID, err)
		} else {
			o.publishFilesToBase(ctx, []string{meta.PRDPath, rel}, "docs: PRD + spec for "+t.JiraKey)
		}
	}
	return detail
}
