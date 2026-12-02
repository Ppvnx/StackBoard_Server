package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Register mounts /api/v2/projects (the orchestrator group), the epic's integration-pr and ire-summary
// task routes, and the stage agents' /api/mcp/* machine interface. Request bodies on /api/v2 are
// validated by the contract middleware; handlers apply zod's trims and defaults themselves.
func Register(mux *http.ServeMux, o *Orchestrator) {
	h := api.Handle
	mux.HandleFunc("GET /api/v2/projects", h(o.listRoute))
	mux.HandleFunc("POST /api/v2/projects", h(o.createRoute))
	mux.HandleFunc("GET /api/v2/projects/{id}", h(o.getRoute))
	mux.HandleFunc("PATCH /api/v2/projects/{id}", h(o.patchRoute))
	mux.HandleFunc("DELETE /api/v2/projects/{id}", h(o.deleteRoute))
	mux.HandleFunc("POST /api/v2/projects/{id}/dissolve", h(o.dissolveRoute))
	mux.HandleFunc("POST /api/v2/projects/{id}/repos", h(o.attachRepoRoute))
	mux.HandleFunc("PATCH /api/v2/projects/{id}/repos", h(o.primaryRepoRoute))
	mux.HandleFunc("POST /api/v2/projects/{id}/resume", h(o.resumeRoute))
	mux.HandleFunc("POST /api/v2/projects/{id}/stop", h(o.stopRoute))
	mux.HandleFunc("POST /api/v2/projects/{id}/phases", h(o.phasesRoute))
	mux.HandleFunc("POST /api/v2/projects/{id}/discovery", h(o.stageRoute(false, o.startDiscovery)))
	mux.HandleFunc("POST /api/v2/projects/{id}/plan", h(o.stageRoute(true, o.startPlanner)))
	mux.HandleFunc("POST /api/v2/projects/{id}/review", h(o.stageRoute(true, o.startReview)))
	mux.HandleFunc("POST /api/v2/projects/{id}/design", h(o.stageRoute(true, o.startDesigner)))
	mux.HandleFunc("GET /api/v2/projects/{id}/design", h(o.designRoute))
	mux.HandleFunc("GET /api/v2/projects/{id}/mission", h(o.missionRoute))
	mux.HandleFunc("POST /api/v2/projects/{id}/mission", h(o.writeMissionRoute))
	mux.HandleFunc("GET /api/v2/projects/{id}/phases/{phase}/doc", h(o.phaseDocRoute))
	mux.HandleFunc("POST /api/v2/projects/{id}/phases/{phase}/doc", h(o.writePhaseDocRoute))
	mux.HandleFunc("GET /api/v2/projects/{id}/events", h(o.eventsRoute))

	mux.HandleFunc("POST /api/v2/tasks/{id}/integration-pr", h(o.integrationPRRoute))
	mux.HandleFunc("GET /api/v2/tasks/{id}/ire-summary", h(o.ireStateRoute))
	mux.HandleFunc("POST /api/v2/tasks/{id}/ire-summary", h(o.ireStartRoute))
	mux.HandleFunc("POST /api/v2/tasks/{id}/ire-summary/jira-comment", h(o.ireJiraCommentRoute))

	for path, fn := range map[string]http.HandlerFunc{
		"prd": o.mcpPRD, "design": o.mcpDesign, "review-round": o.mcpReviewRound, "plan": o.mcpPlan,
		"pr-review": o.mcpPRReview, "verify": o.mcpVerify, "action-result": o.mcpActionResult,
		"blocked": o.mcpBlocked, "audit": o.mcpAudit,
	} {
		mux.HandleFunc("POST /api/mcp/"+path, fn)
	}
}

// TaskHooks are the tasks.Hooks the orchestrator answers (the card blocker routes and the task PATCH
// that edits an epic's integration branch). Set them before tasks.Register.
func (o *Orchestrator) TaskHooks(h *tasks.Hooks) {
	h.RetargetIntegrationBranch = o.RetargetIntegrationBranch
	h.FileCardBlocker = func(_ context.Context, cardID int64, b tasks.CardBlocker) (string, error) {
		in := BlockerInput{Type: b.Type, Label: b.Label}
		for dst, src := range map[*string]*string{&in.PRURL: b.PRURL, &in.Probe: b.Probe, &in.Question: b.Question} {
			if src != nil {
				*dst = *src
			}
		}
		return o.ReportBlocked(cardID, in, nil), nil
	}
	h.ClearCardBlocker = func(_ context.Context, cardID int64, index int, answer *string) (bool, error) {
		a := ""
		if answer != nil {
			a = *answer
		}
		return o.ClearBlocker(cardID, index, a), nil
	}
}

// ── wire ──────────────────────────────────────────────────────────────────

func msOr(s *int64) *int64 {
	if s == nil {
		return nil
	}
	v := *s * 1000
	return &v
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nilIfZero(n int64) *int64 {
	if n == 0 {
		return nil
	}
	return &n
}

type wireSummary struct {
	ID         int64  `json:"id"`
	JiraKey    string `json:"jira_key"`
	Title      string `json:"title"`
	Status     string `json:"status"`
	Goal       string `json:"goal"`
	HasPRD     bool   `json:"has_prd"`
	ChildCount int    `json:"child_count"`
	DoneCount  int    `json:"done_count"`
	UpdatedAt  int64  `json:"updated_at"`
	Stopped    bool   `json:"stopped"`
}

type wireContractItem struct {
	ID         string   `json:"id"`
	Statement  string   `json:"statement"`
	Acceptance string   `json:"acceptance"`
	Demo       string   `json:"demo"`
	Status     string   `json:"status"`
	Cards      []string `json:"cards"`
}

type wirePhase struct {
	ID        string         `json:"id"`
	Title     string         `json:"title"`
	Outcome   string         `json:"outcome"`
	Status    string         `json:"status"`
	DependsOn []string       `json:"depends_on"`
	Contract  []ContractItem `json:"contract"`
	PRDPath   *string        `json:"prd_path"`
	StartedAt *int64         `json:"started_at"`
	DoneAt    *int64         `json:"done_at"`
}

type wireReview struct {
	Round     int64   `json:"round"`
	MaxRounds int64   `json:"max_rounds"`
	Status    string  `json:"status"`
	EndReason *string `json:"end_reason"`
}

type wireAudit struct {
	Round     int64   `json:"round"`
	MaxRounds int64   `json:"max_rounds"`
	Status    string  `json:"status"`
	Phase     *string `json:"phase"`
}

type wireBlocker struct {
	Index       int     `json:"index"`
	Type        string  `json:"type"`
	Label       string  `json:"label"`
	PRURL       *string `json:"pr_url"`
	Probe       *string `json:"probe"`
	Question    *string `json:"question"`
	Answer      *string `json:"answer"`
	CreatedAt   int64   `json:"created_at"`
	ClearedAt   *int64  `json:"cleared_at"`
	LastChecked *int64  `json:"last_checked"`
}

type wireCard struct {
	ID              int64         `json:"id"`
	JiraKey         string        `json:"jira_key"`
	Title           string        `json:"title"`
	Column          string        `json:"column"`
	FeatureID       *string       `json:"feature_id"`
	CardType        string        `json:"card_type"`
	Delivers        []string      `json:"delivers"`
	Description     string        `json:"description"`
	Verification    string        `json:"verification"`
	Phase           *string       `json:"phase"`
	DependsOn       []int64       `json:"depends_on"`
	BlockedBy       []string      `json:"blocked_by"`
	Blockers        []wireBlocker `json:"blockers"`
	LiveRole        *string       `json:"live_role"`
	PendingQuestion bool          `json:"pending_question"`
	StateTone       string        `json:"state_tone"`
	ParkReason      *string       `json:"park_reason"`
	ReviewAttempts  int64         `json:"review_attempts"`
	VerifyAttempts  int64         `json:"verify_attempts"`
	PRApproved      bool          `json:"pr_approved"`
	SkipVerify      bool          `json:"skip_verify"`
	TasteGate       bool          `json:"taste_gate"`
}

type wireProject struct {
	ID                int64              `json:"id"`
	JiraKey           string             `json:"jira_key"`
	Title             string             `json:"title"`
	Status            string             `json:"status"`
	Goal              string             `json:"goal"`
	CascadeActive     bool               `json:"cascade_active"`
	Stopped           bool               `json:"stopped"`
	PRDPath           string             `json:"prd_path"`
	PRD               string             `json:"prd"`
	Spec              string             `json:"spec"`
	DesignPath        string             `json:"design_path"`
	MissionPath       *string            `json:"mission_path"`
	RepoIDs           []int64            `json:"repo_ids"`
	Contract          []wireContractItem `json:"contract"`
	Phases            []wirePhase        `json:"phases"`
	Review            *wireReview        `json:"review"`
	Audit             *wireAudit         `json:"audit"`
	LiveRunID         *int64             `json:"live_run_id"`
	IntegrationBranch *string            `json:"integration_branch"`
	KeeperTaskID      *int64             `json:"keeper_task_id"`
	KeeperRunID       *int64             `json:"keeper_run_id"`
	ReviewMaxAttempts int                `json:"review_max_attempts"`
	VerifyMaxAttempts int                `json:"verify_max_attempts"`
	Cards             []wireCard         `json:"cards"`
}

func toSummary(p ProjectSummary) wireSummary {
	return wireSummary{p.ID, p.JiraKey, p.Title, p.Status, p.Goal, p.HasPRD, p.ChildCount, p.DoneCount, p.UpdatedAt * 1000, p.Stopped}
}

func toCard(c ChildSummary) wireCard {
	w := wireCard{ID: c.ID, JiraKey: c.JiraKey, Title: c.Title, Column: c.Column, FeatureID: c.FeatureID,
		CardType: c.CardType, Delivers: c.Delivers, Description: c.Description, Verification: c.Verification,
		Phase: c.Phase, DependsOn: c.DependsOn, BlockedBy: c.BlockedBy, Blockers: []wireBlocker{},
		LiveRole: c.LiveRole, PendingQuestion: c.PendingQuestion, StateTone: c.State.Tone}
	if m := c.Meta; m != nil {
		// From the blob, cleared ones included: {index} is the position writes address.
		for i, b := range m.Blockers {
			w.Blockers = append(w.Blockers, wireBlocker{Index: i, Type: b.Type, Label: b.Label, PRURL: nilIfEmpty(b.PRURL),
				Probe: nilIfEmpty(b.Probe), Question: nilIfEmpty(b.Question), Answer: nilIfEmpty(b.Answer),
				CreatedAt: b.CreatedAt * 1000, ClearedAt: msOr(b.ClearedAt), LastChecked: msOr(b.LastChecked)})
		}
		w.ParkReason, w.ReviewAttempts, w.VerifyAttempts = m.ParkReason, m.ReviewAttempts, m.VerifyAttempts
		w.PRApproved, w.SkipVerify, w.TasteGate = m.PRApproved, m.SkipVerify, m.TasteGate
	}
	return w
}

// toProject presents a detail; live_run_id/keeper_run_id come from the live PTY, never agent_run.
func (o *Orchestrator) toProject(p *ProjectDetail) wireProject {
	m := p.Meta
	w := wireProject{ID: p.ID, JiraKey: p.JiraKey, Title: p.Title, Status: m.Status, Goal: m.Goal,
		CascadeActive: m.CascadeActive(), Stopped: m.Stopped, PRDPath: m.PRDPath, PRD: m.PRD, Spec: m.Spec,
		DesignPath: m.DesignPath, MissionPath: nilIfEmpty(m.MissionPath), RepoIDs: m.RepoIDs,
		Contract: []wireContractItem{}, Phases: []wirePhase{}, LiveRunID: nilIfZero(o.live(p.ID)),
		IntegrationBranch: p.IntegrationBranch, KeeperTaskID: p.KeeperTaskID,
		ReviewMaxAttempts: PRReviewMaxAttempts, VerifyMaxAttempts: VerifyMaxAttempts, Cards: []wireCard{}}
	if w.RepoIDs == nil {
		w.RepoIDs = []int64{}
	}
	for _, c := range p.Contract {
		w.Contract = append(w.Contract, wireContractItem{c.ID, c.Statement, c.Acceptance, c.Demo, c.Status, c.Cards})
	}
	for _, ph := range m.Phases {
		wp := wirePhase{ID: ph.ID, Title: ph.Title, Outcome: ph.Outcome, Status: ph.Status, DependsOn: ph.DependsOn,
			Contract: ph.Contract, PRDPath: nilIfEmpty(ph.PRDPath), StartedAt: msOr(ph.StartedAt), DoneAt: msOr(ph.DoneAt)}
		if wp.DependsOn == nil {
			wp.DependsOn = []string{}
		}
		if wp.Contract == nil {
			wp.Contract = []ContractItem{}
		}
		w.Phases = append(w.Phases, wp)
	}
	if r := m.Review; r != nil {
		w.Review = &wireReview{r.Round, r.MaxRounds, r.Status, nilIfEmpty(r.EndReason)}
	}
	if a := m.Audit; a != nil {
		w.Audit = &wireAudit{a.Round, a.MaxRounds, a.Status, nilIfEmpty(a.Phase)}
	}
	if p.KeeperTaskID != nil {
		w.KeeperRunID = nilIfZero(o.live(*p.KeeperTaskID))
	}
	for _, c := range p.Children {
		w.Cards = append(w.Cards, toCard(c))
	}
	return w
}

// ── path params ───────────────────────────────────────────────────────────

// projectIDFrom: Number(id) must be an integer, else a 400 (Number("abc") is NaN, not a 404).
func projectIDFrom(r *http.Request) (int64, error) {
	raw := r.PathValue("id")
	n := api.JSNumber(raw)
	if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
		return 0, api.Invalid(`project id must be an integer, got "`+raw+`"`, nil)
	}
	return int64(n), nil
}

// projectFrom: the project behind {id}, or a 404 (under the lock).
func (o *Orchestrator) projectFrom(r *http.Request) (*ProjectDetail, error) {
	id, err := projectIDFrom(r)
	if err != nil {
		return nil, err
	}
	p := o.getProject(id)
	if p == nil {
		return nil, api.NotFound("project " + r.PathValue("id"))
	}
	return p, nil
}

func (o *Orchestrator) withProject(r *http.Request, fn func(*ProjectDetail) (any, error)) (any, error) {
	defer o.lock()()
	p, err := o.projectFrom(r)
	if err != nil {
		return nil, err
	}
	return fn(p)
}

// ── /api/v2/projects ──────────────────────────────────────────────────────

func (o *Orchestrator) listRoute(*http.Request) (any, error) {
	defer o.lock()()
	items := []wireSummary{}
	for _, p := range o.listProjects() {
		items = append(items, toSummary(p))
	}
	return api.Items(items), nil
}

func (o *Orchestrator) createRoute(r *http.Request) (any, error) {
	var b struct {
		Title   *string `json:"title"`
		Goal    string  `json:"goal"`
		RepoIDs []int64 `json:"repo_ids"`
		JiraKey *string `json:"jira_key"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	in := CreateInput{Goal: jsTrim(b.Goal), RepoIDs: b.RepoIDs}
	if b.Title != nil {
		in.Title = jsTrim(*b.Title)
	}
	var issue *tasks.JiraIssue
	if b.JiraKey != nil && jsTrim(*b.JiraKey) != "" {
		in.JiraKey = jsTrim(*b.JiraKey)
		if o.d.FetchJiraIssue == nil {
			return nil, api.Invalid("jira not configured", nil)
		}
		got, err := o.d.FetchJiraIssue(r.Context(), in.JiraKey) // network: outside the lock
		if err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		issue = &got
	}
	defer o.lock()()
	p, err := o.createProject(in, issue)
	if err != nil {
		return nil, api.Invalid(err.Error(), nil)
	}
	return o.toProject(p), nil
}

func (o *Orchestrator) getRoute(r *http.Request) (any, error) {
	return o.withProject(r, func(p *ProjectDetail) (any, error) { return o.toProject(p), nil })
}

func (o *Orchestrator) patchRoute(r *http.Request) (any, error) {
	var b struct {
		PRD               *string  `json:"prd"`
		Spec              *string  `json:"spec"`
		Goal              *string  `json:"goal"`
		Status            *string  `json:"status"`
		RepoIDs           *[]int64 `json:"repo_ids"`
		IntegrationBranch *string  `json:"integration_branch"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	id, err := projectIDFrom(r)
	if err != nil {
		return nil, err
	}
	defer o.lock()()
	if o.getProject(id) == nil {
		return nil, api.NotFound(fmt.Sprintf("project %d", id))
	}
	if b.PRD != nil {
		if _, err := o.writePRD(id, *b.PRD); err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
	}
	if b.IntegrationBranch != nil {
		_ = o.d.Tasks.SetEpicIntegrationBranch(bg, id, false, *b.IntegrationBranch)
		o.applyFeatureBranchToCards(id)
		o.resumeProject(id, false)
	}
	if !o.updateProject(id, func(m *ProjectMeta) {
		if b.Spec != nil {
			m.Spec = *b.Spec
		}
		if b.Goal != nil {
			m.Goal = *b.Goal
		}
		if b.Status != nil {
			m.Status = *b.Status
		}
		if b.RepoIDs != nil {
			m.RepoIDs = *b.RepoIDs
		}
	}) {
		return nil, api.NotFound(fmt.Sprintf("project %d", id))
	}
	p := o.getProject(id)
	if p == nil {
		return nil, api.NotFound(fmt.Sprintf("project %d", id))
	}
	return o.toProject(p), nil
}

func (o *Orchestrator) deleteRoute(r *http.Request) (any, error) {
	return o.withProject(r, func(p *ProjectDetail) (any, error) {
		o.deleteProject(p)
		return map[string]bool{"deleted": true}, nil
	})
}

func (o *Orchestrator) dissolveRoute(r *http.Request) (any, error) {
	return o.withProject(r, func(p *ProjectDetail) (any, error) {
		return map[string]any{"dissolved": true, "card_ids": o.dissolve(p.ID)}, nil
	})
}

func (o *Orchestrator) attachRepoRoute(r *http.Request) (any, error) {
	var b struct {
		RepoID      *int64  `json:"repo_id"`
		NewRepoPath *string `json:"new_repo_path"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	id, err := projectIDFrom(r)
	if err != nil {
		return nil, err
	}
	path := ""
	if b.NewRepoPath != nil {
		path = jsTrim(*b.NewRepoPath)
	}
	defer o.lock()()
	p, err := o.attachRepo(id, b.RepoID, path)
	if err != nil {
		return nil, api.Invalid(err.Error(), nil)
	}
	if p == nil {
		return nil, api.NotFound(fmt.Sprintf("project %d", id))
	}
	return o.toProject(p), nil
}

func (o *Orchestrator) primaryRepoRoute(r *http.Request) (any, error) {
	var b struct {
		PrimaryWorkspaceID int64 `json:"primary_workspace_id"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	id, err := projectIDFrom(r)
	if err != nil {
		return nil, err
	}
	defer o.lock()()
	epic := o.task(id)
	if epic == nil {
		return nil, api.NotFound(fmt.Sprintf("project %d", id))
	}
	attached := false
	for _, w := range epic.Workspaces {
		attached = attached || w.ID == b.PrimaryWorkspaceID
	}
	if !attached {
		return nil, api.Invalid(fmt.Sprintf("workspace %d is not attached to project %d", b.PrimaryWorkspaceID, id), nil)
	}
	if _, err := o.d.Worktrees.SetPrimary(id, b.PrimaryWorkspaceID); err != nil {
		return nil, err
	}
	p := o.getProject(id)
	if p == nil {
		return nil, api.NotFound(fmt.Sprintf("project %d", id))
	}
	return o.toProject(p), nil
}

// resumeRoute: re-arms an EXHAUSTED audit here and only here (the monitor calls the same recovery pass
// and must not defeat the round cap), syncs the keeper, then the two-pass Resume.
func (o *Orchestrator) resumeRoute(r *http.Request) (any, error) {
	return o.withProject(r, func(p *ProjectDetail) (any, error) {
		if a := p.Meta.Audit; a != nil && a.Status == "exhausted" {
			rearmed := *a
			rearmed.Round, rearmed.Status = AuditMaxRounds-1, "idle"
			o.updateProject(p.ID, func(m *ProjectMeta) { m.Audit = &rearmed })
		}
		o.syncKeeper(p.ID)
		return map[string]any{"actions": o.resumeWithRecheck(p.ID), "recheck": true}, nil
	})
}

func (o *Orchestrator) stopRoute(r *http.Request) (any, error) {
	var b struct {
		Stopped *bool `json:"stopped"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	stopped := b.Stopped == nil || *b.Stopped
	return o.withProject(r, func(p *ProjectDetail) (any, error) {
		o.updateProject(p.ID, func(m *ProjectMeta) { m.Stopped = stopped })
		if !stopped {
			return map[string]any{"stopped": false, "actions": o.resumeProject(p.ID, false)}, nil
		}
		for _, c := range p.Children {
			if run := o.live(c.ID); run != 0 {
				o.stop(run, pty.StopOpts{Silent: true})
			}
		}
		if run := o.live(p.ID); run != 0 {
			o.stop(run, pty.StopOpts{Silent: true})
		}
		return map[string]any{"stopped": true, "actions": []string{}}, nil
	})
}

func (o *Orchestrator) phasesRoute(r *http.Request) (any, error) {
	var b struct {
		Phase *string `json:"phase"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	want := ""
	if b.Phase != nil {
		want = jsTrim(*b.Phase)
	}
	return o.withProject(r, func(p *ProjectDetail) (any, error) {
		if len(p.Meta.Phases) == 0 {
			return nil, api.Conflict("not a phased mission")
		}
		if o.live(p.ID) != 0 {
			return nil, api.Conflict("a session is already running on this project")
		}
		next := o.startNextPhase(p.ID, want)
		if next == nil {
			return nil, api.Conflict("no startable phase — it may be waiting on its dependencies, or another phase is still drafting or planning")
		}
		var run int64
		var err error
		mode := "draft"
		if next.PRDPath != "" && o.hasDoc(p.ID, next.PRDPath) {
			if !o.otherPhaseBuilding(p.ID, next.ID) {
				o.updateProject(p.ID, func(m *ProjectMeta) { m.Status = "planning" })
			}
			mode = "plan"
			run, err = o.startPlanner(p.ID)
		} else {
			run, err = o.startDiscovery(p.ID)
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"run_id": run, "already_running": false, "phase": next.ID, "mode": mode}, nil
	})
}

// stageRoute is startStageSession: a repo is required, a PRD when needsPRD; a live session on the epic
// IS the session the caller wanted (already_running), never a second agent in the same worktree.
func (o *Orchestrator) stageRoute(needsPRD bool, start func(int64) (int64, error)) func(*http.Request) (any, error) {
	return func(r *http.Request) (any, error) {
		return o.withProject(r, func(p *ProjectDetail) (any, error) {
			t := o.task(p.ID)
			if t == nil {
				return nil, api.NotFound(fmt.Sprintf("project %d", p.ID))
			}
			if len(t.Workspaces) == 0 {
				return nil, api.Conflict("attach a repo to the project before starting this stage")
			}
			if needsPRD {
				if prd, _ := o.readPRD(p.ID, false); jsTrim(prd) == "" {
					return nil, api.Conflict("finalize the PRD before starting this stage")
				}
			}
			if live := o.live(p.ID); live != 0 {
				return map[string]any{"run_id": live, "already_running": true}, nil
			}
			run, err := start(p.ID)
			if err != nil {
				return nil, err
			}
			return map[string]any{"run_id": run, "already_running": false}, nil
		})
	}
}

type wireDoc struct {
	Path    *string `json:"path"`
	Content *string `json:"content"`
}

func docOf(content string, ok bool) *string {
	if !ok {
		return nil
	}
	return &content
}

func (o *Orchestrator) designRoute(r *http.Request) (any, error) {
	return o.withProject(r, func(p *ProjectDetail) (any, error) {
		return wireDoc{nilIfEmpty(p.Meta.DesignPath), docOf(o.readDesign(p.ID))}, nil
	})
}

func (o *Orchestrator) missionRoute(r *http.Request) (any, error) {
	return o.withProject(r, func(p *ProjectDetail) (any, error) {
		return wireDoc{nilIfEmpty(p.Meta.MissionPath), docOf(o.readMission(p.ID))}, nil
	})
}

func readContent(r *http.Request) (string, error) {
	var b struct {
		Content string `json:"content"`
	}
	err := api.ReadJSON(r, &b)
	return b.Content, err
}

func (o *Orchestrator) writeMissionRoute(r *http.Request) (any, error) {
	content, err := readContent(r)
	if err != nil {
		return nil, err
	}
	return o.withProject(r, func(p *ProjectDetail) (any, error) {
		rel := p.Meta.MissionPath
		if rel == "" && p.Meta.PRDPath != "" {
			rel = MissionRelPath(p.Meta.PRDPath)
		}
		if rel == "" {
			return nil, api.Conflict("no mission doc path yet — finalize a PRD first")
		}
		path, err := o.writeProjectDoc(p.ID, rel, content)
		if err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		return map[string]string{"path": path}, nil
	})
}

// phaseDocPath resolves {phase} + ?kind= to the milestone's doc, derived from its own PRD path.
func phaseDocPath(p *ProjectDetail, r *http.Request) (string, error) {
	kind := "prd"
	if q := r.URL.Query(); q.Has("kind") {
		kind = q.Get("kind")
	}
	if kind != "prd" && kind != "design" && kind != "spec" {
		return "", api.Invalid(`kind must be prd, design or spec, got "`+kind+`"`, nil)
	}
	id := r.PathValue("phase")
	prd := ""
	for _, ph := range p.Meta.Phases {
		if ph.ID == id {
			prd = ph.PRDPath
			break
		}
	}
	if prd == "" {
		return "", api.NotFound("a PRD for phase " + id)
	}
	switch kind {
	case "design":
		return DesignRelPath(prd), nil
	case "spec":
		return SpecRelPath(prd), nil
	}
	return prd, nil
}

func (o *Orchestrator) phaseDocRoute(r *http.Request) (any, error) {
	return o.withProject(r, func(p *ProjectDetail) (any, error) {
		rel, err := phaseDocPath(p, r)
		if err != nil {
			return nil, err
		}
		return wireDoc{&rel, docOf(o.readProjectDoc(p.ID, rel))}, nil
	})
}

func (o *Orchestrator) writePhaseDocRoute(r *http.Request) (any, error) {
	content, err := readContent(r)
	if err != nil {
		return nil, err
	}
	return o.withProject(r, func(p *ProjectDetail) (any, error) {
		rel, err := phaseDocPath(p, r)
		if err != nil {
			return nil, err
		}
		path, err := o.writeProjectDoc(p.ID, rel, content)
		if err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		return map[string]string{"path": path}, nil
	})
}

type wireEvent struct {
	ID        int64          `json:"id"`
	ProjectID int64          `json:"project_id"`
	TaskID    int64          `json:"task_id"`
	At        int64          `json:"at"`
	Kind      string         `json:"kind"`
	Summary   string         `json:"summary"`
	Data      map[string]any `json:"data"`
}

// eventsRoute: the ledger newest first, cursor = the last row's id (monotonic, so pages never overlap).
func (o *Orchestrator) eventsRoute(r *http.Request) (any, error) {
	return o.withProject(r, func(p *ProjectDetail) (any, error) {
		pp, err := api.NewQuery(r).PageParams()
		if err != nil {
			return nil, api.Invalid("invalid limit or cursor", nil)
		}
		var before *int64
		if pp.Cursor != nil {
			n := api.JSNumber(*pp.Cursor)
			if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) || n < 0 {
				return nil, api.Invalid("invalid cursor", nil)
			}
			b := int64(n)
			before = &b
		}
		rows, err := o.Events(p.ID, pp.Limit+1, before)
		if err != nil {
			return nil, err
		}
		out := make([]wireEvent, len(rows))
		for i, e := range rows {
			out[i] = wireEvent{e.ID, e.ProjectID, e.TaskID, e.At * 1000, e.Kind, e.Summary, e.Data}
		}
		return api.Page(out, pp.Limit, func(e wireEvent) string { return strconv.FormatInt(e.ID, 10) }), nil
	})
}

// ── /api/mcp/* — the stage agents' machine interface (plain JSON) ─────────

var digitsRe = regexp.MustCompile(`^\d+$`)

func writeJSON(w http.ResponseWriter, status int, v any) { api.WriteJSON(w, status, v) }

func mcpError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// mcpBody reads the JSON body leniently (`req.json().catch(() => ({}))`).
func mcpBody(r *http.Request) map[string]any {
	b, _ := io.ReadAll(r.Body)
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		m = map[string]any{}
	}
	return m
}

// mcpCaller resolves the calling task: ?run= → its task, else the cwd (the body's, or with queryCwd the
// query's) → getTaskByCwd. runID is the parsed ?run= even when no row backs it. The epic-stage tools
// (queryCwd) stop at a run whose task is gone; the card tools fall back to the cwd.
func (o *Orchestrator) mcpCaller(r *http.Request, body map[string]any, queryCwd bool) (*tasks.Task, *int64) {
	var runID *int64
	if raw := r.URL.Query().Get("run"); digitsRe.MatchString(raw) {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			runID = &n
			if run := o.getRun(n); run != nil {
				if t := o.task(run.TaskID); t != nil || queryCwd {
					return t, runID
				}
			}
		}
	}
	cwd, ok := body["cwd"].(string)
	if !ok && queryCwd && r.URL.Query().Has("cwd") {
		cwd, ok = r.URL.Query().Get("cwd"), true
	}
	if !ok || cwd == "" {
		return nil, runID
	}
	t, err := o.d.Tasks.GetByCwd(bg, cwd)
	if err != nil {
		return nil, runID
	}
	return t, runID
}

func trimmed(v any) string {
	s, _ := v.(string)
	return jsTrim(s)
}

func strList(v any) []string {
	out := []string{}
	arr, _ := v.([]any)
	for _, x := range arr {
		if s, ok := x.(string); ok && jsTrim(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func objList(v any) []map[string]any {
	var out []map[string]any
	arr, _ := v.([]any)
	for _, x := range arr {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// mcpPRD is finalize_prd: adopt the PRD file (fresh read) or the passed content — or, phased, apply the
// roadmap; discovery → planning on the FIRST finalize only; store the contract (and the per-phase
// snapshot); stop and park the epic's session; a mid-mission phase chains straight into the planner.
func (o *Orchestrator) mcpPRD(w http.ResponseWriter, r *http.Request) {
	body := mcpBody(r)
	defer o.lock()()
	t, _ := o.mcpCaller(r, body, true)
	if t == nil {
		mcpError(w, 404, "task not found")
		return
	}
	current := o.getProject(t.ID)
	if current == nil {
		mcpError(w, 400, "not an orchestrator project")
		return
	}
	provided, _ := body["prd"].(string)
	phasesRaw, _ := body["phases"].([]any)
	contract := NormalizeDeliverables(body["deliverables"])
	var path string
	if len(phasesRaw) == 0 {
		content := provided
		if jsTrim(content) == "" {
			content, _ = o.readPRD(t.ID, true)
		}
		if jsTrim(content) == "" {
			p := o.ensurePRDPath(t.ID)
			if p == "" {
				p = "the project's PRD file"
			}
			mcpError(w, 400, "No PRD found. Write the PRD to "+p+" first, then call finalize_prd.")
			return
		}
		var err error
		if path, err = o.writePRD(t.ID, content); err != nil {
			mcpError(w, 400, err.Error())
			return
		}
	} else {
		var err error
		if path, err = o.applyRoadmap(t.ID, objList(phasesRaw), provided, len(contract)); err != nil {
			mcpError(w, 400, err.Error())
			return
		}
	}
	if current.Meta.Status == "discovery" {
		o.updateProject(t.ID, func(m *ProjectMeta) { m.Status = "planning" })
	}
	if len(contract) > 0 {
		o.updateProject(t.ID, func(m *ProjectMeta) {
			m.Contract = contract
			for i := range m.Phases {
				if m.Phases[i].PRDPath == path {
					m.Phases[i].Contract = contract
				}
			}
		})
	}
	_, updated := o.project(t.ID)
	summary := "PRD finalized (" + path + ")."
	if len(contract) > 0 {
		ids := make([]string, len(contract))
		for i, d := range contract {
			ids[i] = d.ID
		}
		summary += " Outcome contract: " + strings.Join(ids, ", ") + "."
	} else {
		summary += " No structured deliverables passed."
	}
	if updated != nil && len(updated.Phases) > 0 {
		ids := make([]string, len(updated.Phases))
		for i, p := range updated.Phases {
			ids[i] = p.ID
		}
		summary += " Mission roadmap: " + strings.Join(ids, " → ") + "."
	}
	o.record(t.ID, 0, "prd_finalized", summary, nil)
	live := o.live(t.ID)
	if live != 0 {
		o.stop(live, pty.StopOpts{Silent: true})
	}
	if updated != nil && o.midMissionPhase(t, updated, path) {
		chain := func() {
			if _, err := o.startPlanner(t.ID); err != nil {
				log.Printf("[orchestrator] phase auto-plan failed for %d: %v", t.ID, err)
			}
		}
		if live != 0 {
			o.onceExited(live, chain)
		} else {
			chain()
		}
	}
	_ = o.d.Tasks.SetAutoResumeSuppressed(bg, t.ID, true)
	writeJSON(w, 200, map[string]any{"ok": true, "path": path})
}

// midMissionPhase: some phase already delivered, and the finalized PRD is an ACTIVE, card-less phase's
// (a fresh drafting pass — never a refine of a planned phase, which must not trigger a replan).
func (o *Orchestrator) midMissionPhase(t *tasks.Task, m *ProjectMeta, path string) bool {
	anyDone := false
	var phase *Phase
	for i, p := range m.Phases {
		anyDone = anyDone || p.Status == "done"
		if phase == nil && p.Status == "active" && p.PRDPath == path {
			phase = &m.Phases[i]
		}
	}
	if !anyDone || phase == nil {
		return false
	}
	return !o.stampedPhases(t.JiraKey, m.Phases)[phase.ID]
}

// mcpDesign is finalize_design: commit the approved design doc (+ its assets) and record designPath.
func (o *Orchestrator) mcpDesign(w http.ResponseWriter, r *http.Request) {
	body := mcpBody(r)
	defer o.lock()()
	t, _ := o.mcpCaller(r, body, true)
	if t == nil {
		mcpError(w, 404, "task not found")
		return
	}
	if o.getProject(t.ID) == nil {
		mcpError(w, 400, "not an orchestrator project")
		return
	}
	content, _ := body["design"].(string)
	if jsTrim(content) == "" {
		content, _ = o.readDesign(t.ID)
	}
	if jsTrim(content) == "" {
		hint := "the project's design doc file"
		if m, _ := Parse(t.Orchestrator); m != nil && m.PRDPath != "" {
			hint = ProjectDesignPath(m)
		}
		mcpError(w, 400, "No design doc found. Write it to "+hint+" first, then call finalize_design.")
		return
	}
	path, landed, err := o.writeDesign(t.ID, content, strList(body["assets"]))
	if err != nil {
		mcpError(w, 400, err.Error())
		return
	}
	o.notify(t.ID, "auto_start", t.JiraKey+": UI design approved — it now gates planning, workers, and reviews")
	summary := "UI design approved and committed (" + path + ")"
	if len(landed) > 0 {
		summary += fmt.Sprintf(" with %d generated asset(s)", len(landed))
	}
	o.record(t.ID, 0, "design_finalized", summary+" — it is now the exact-UI contract for planning, workers, and reviews.", nil)
	if live := o.live(t.ID); live != 0 {
		o.stop(live, pty.StopOpts{Silent: true})
	}
	_ = o.d.Tasks.SetAutoResumeSuppressed(bg, t.ID, true)
	writeJSON(w, 200, map[string]any{"ok": true, "path": path, "assets": landed})
}

// mcpReviewRound is finish_review_round (a mission round may re-declare the roadmap first; an error
// there does NOT end the round).
func (o *Orchestrator) mcpReviewRound(w http.ResponseWriter, r *http.Request) {
	body := mcpBody(r)
	defer o.lock()()
	t, runID := o.mcpCaller(r, body, true)
	if t == nil {
		mcpError(w, 404, "task not found")
		return
	}
	if phases := objList(body["phases"]); len(phases) > 0 {
		if _, err := o.applyRoadmap(t.ID, phases, "", 0); err != nil {
			mcpError(w, 400, err.Error())
			return
		}
	}
	res, err := o.finishReviewRound(t.ID, runID)
	if err != nil {
		mcpError(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "done": res.Done, "round": res.Round, "changed": res.Changed, "message": res.Message})
}

// mcpPlan is create_subtask / finalize (action).
func (o *Orchestrator) mcpPlan(w http.ResponseWriter, r *http.Request) {
	body := mcpBody(r)
	action := body["action"]
	switch action {
	case "create_subtask":
		in := SubtaskInput{FeatureID: trimmed(body["feature_id"]), Title: trimmed(body["title"]),
			Description: trimmed(body["description"]), Verification: trimmed(body["verification"]),
			DependsOn: strList(body["depends_on"]), Delivers: strList(body["delivers"]), CardType: "code",
			TasteGate: body["taste_gate"] == true}
		if ct := trimmedRaw(body["card_type"]); ct == "asset" || ct == "action" || ct == "human" {
			in.CardType = ct
		}
		var t *tasks.Task
		func() {
			defer o.lock()()
			t, _ = o.mcpCaller(r, body, true)
		}()
		if t == nil {
			mcpError(w, 404, "task not found")
			return
		}
		if in.FeatureID == "" || in.Title == "" {
			mcpError(w, 400, "create_subtask needs a feature_id and a title")
			return
		}
		jiraKey := ""
		if _, m := o.project(t.ID); m != nil {
			jiraKey = o.fileJiraChild(r.Context(), t.JiraKey, in.Title, in.Description) // network: outside the lock
		}
		defer o.lock()()
		res, err := o.createChildCard(t.ID, in, jiraKey)
		if err != nil {
			mcpError(w, 400, err.Error())
			return
		}
		msg := "Created card " + res.JiraKey + " (" + res.FeatureID + ")."
		if len(res.Unresolved) > 0 {
			msg += " Could not resolve dependencies " + strings.Join(res.Unresolved, ", ") + " — create those cards first, then this one."
		}
		writeJSON(w, 200, map[string]any{"ok": true, "id": res.ID, "jiraKey": res.JiraKey, "featureId": res.FeatureID,
			"unresolved": res.Unresolved, "message": msg})
	case "finalize":
		defer o.lock()()
		t, _ := o.mcpCaller(r, body, true)
		if t == nil {
			mcpError(w, 404, "task not found")
			return
		}
		p := o.getProject(t.ID)
		if p == nil {
			mcpError(w, 400, "not an orchestrator project")
			return
		}
		n := len(p.Children)
		if n == 0 {
			mcpError(w, 400, "create at least one card with create_subtask before finalizing the plan")
			return
		}
		o.finalizePlan(t.ID, trimmed(body["spec"]))
		if live := o.live(t.ID); live != 0 {
			o.stop(live, pty.StopOpts{Silent: true})
		}
		_ = o.d.Tasks.SetAutoResumeSuppressed(bg, t.ID, true)
		o.dispatchProject(t.ID)
		also, err := o.startReadyPhase(t.ID)
		if err != nil {
			log.Printf("[orchestrator] auto-start of the next phase failed: %v", err)
		}
		plural := "s"
		if n == 1 {
			plural = ""
		}
		msg := fmt.Sprintf("Plan finalized — %d card%s. The project is now in the Building stage; workers dispatch as dependencies clear.", n, plural)
		if also != "" && err == nil {
			msg += " Phase " + also + " started in parallel — it declares no dependency on this one."
		}
		writeJSON(w, 200, map[string]any{"ok": true, "message": msg})
	default:
		func() {
			defer o.lock()()
			if t, _ := o.mcpCaller(r, body, true); t == nil {
				mcpError(w, 404, "task not found")
				return
			}
			mcpError(w, 400, "unknown action: "+jsDisplay(action))
		}()
	}
}

func trimmedRaw(v any) string { s, _ := v.(string); return s }

// jsDisplay is `${value}` for a JSON value.
func jsDisplay(v any) string {
	switch x := v.(type) {
	case nil:
		return "undefined"
	case string:
		return x
	case map[string]any:
		return "[object Object]"
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			if e != nil {
				parts[i] = jsDisplay(e)
			}
		}
		return strings.Join(parts, ",")
	}
	return jsString(v)
}

// cardCaller resolves the calling card for the card-stage tools: the ?run= row's task, else body.cwd.
func (o *Orchestrator) cardCaller(r *http.Request, body map[string]any) (*tasks.Task, *int64) {
	defer o.lock()()
	return o.mcpCaller(r, body, false)
}

func (o *Orchestrator) mcpPRReview(w http.ResponseWriter, r *http.Request) {
	body := mcpBody(r)
	t, runID := o.cardCaller(r, body)
	if t == nil {
		mcpError(w, 404, "task not found")
		return
	}
	approved, ok := body["approved"].(bool)
	if !ok {
		mcpError(w, 400, "report_pr_review needs a boolean `approved`")
		return
	}
	reason := ""
	if s, _ := body["reason"].(string); s == "conflict" || s == "blocked" {
		reason = s
	}
	confidence, _ := body["confidence"].(string)
	msg := o.FinishPrReview(t.ID, approved, trimmed(body["summary"]), runID, body["skip_verification"] == true, reason, confidence)
	writeJSON(w, 200, map[string]any{"ok": true, "message": msg})
}

func (o *Orchestrator) mcpVerify(w http.ResponseWriter, r *http.Request) {
	body := mcpBody(r)
	t, runID := o.cardCaller(r, body)
	if t == nil {
		mcpError(w, 404, "task not found")
		return
	}
	passed, ok := body["passed"].(bool)
	if !ok {
		mcpError(w, 400, "report_verification needs a boolean `passed`")
		return
	}
	var evidence []string
	if arr, ok := body["evidence_paths"].([]any); ok {
		for _, x := range arr {
			if s, ok := x.(string); ok && s != "" {
				evidence = append(evidence, s)
			}
		}
	}
	confidence, _ := body["confidence"].(string)
	msg := o.FinishVerification(t.ID, passed, trimmed(body["summary"]), runID, evidence, confidence)
	writeJSON(w, 200, map[string]any{"ok": true, "message": msg})
}

func (o *Orchestrator) mcpActionResult(w http.ResponseWriter, r *http.Request) {
	body := mcpBody(r)
	t, runID := o.cardCaller(r, body)
	if t == nil {
		mcpError(w, 404, "task not found")
		return
	}
	summary := trimmed(body["summary"])
	if summary == "" {
		mcpError(w, 400, "report_action_result needs a `summary` (what you did + what you observed)")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "message": o.FinishActionResult(t.ID, summary, runID)})
}

func (o *Orchestrator) mcpBlocked(w http.ResponseWriter, r *http.Request) {
	body := mcpBody(r)
	t, runID := o.cardCaller(r, body)
	if t == nil {
		mcpError(w, 404, "task not found")
		return
	}
	typ, _ := body["type"].(string)
	if typ != "external_pr" && typ != "external_condition" && typ != "decision" {
		typ = ""
	}
	label := trimmed(body["label"])
	if typ == "" || label == "" {
		mcpError(w, 400, "report_blocked needs a `type` (external_pr | external_condition | decision) and a `label`")
		return
	}
	prURL, hasPR := body["pr_url"].(string)
	question, hasQ := body["question"].(string)
	if typ == "external_pr" && !hasPR {
		mcpError(w, 400, "an external_pr blocker needs `pr_url` (the PR the monitor should watch)")
		return
	}
	if typ == "decision" && !hasQ {
		mcpError(w, 400, "a decision blocker needs `question` (what the user must decide)")
		return
	}
	in := BlockerInput{Type: typ, Label: label, PRURL: jsTrim(prURL), Probe: trimmed(body["probe"]), Question: jsTrim(question)}
	writeJSON(w, 200, map[string]any{"ok": true, "message": o.ReportBlocked(t.ID, in, runID)})
}

func (o *Orchestrator) mcpAudit(w http.ResponseWriter, r *http.Request) {
	body := mcpBody(r)
	t, runID := o.cardCaller(r, body)
	if t == nil {
		mcpError(w, 404, "task not found")
		return
	}
	delivered, ok := body["delivered"].(bool)
	if !ok {
		mcpError(w, 400, "finish_audit needs a boolean `delivered`")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "message": o.FinishAudit(t.ID, delivered, trimmed(body["report"]), runID)})
}
