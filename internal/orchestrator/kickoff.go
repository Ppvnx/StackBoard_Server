package orchestrator

import (
	"strings"
)

// The first user turn of every stage session is a template on its agent (kickoff_template, editable in
// /agents; code defaults are internal/agents' prompts). These fill the per-run values. Every template
// that names {base_branch} gets kickoffBaseBranch — the project's FEATURE branch — so no stage agent is
// ever sent to the repo default.

type phaseCtx struct {
	missionPath string
	phase       Phase
	delivered   []Phase
}

func (o *Orchestrator) discoveryKickoff(title, goal string, rc repoContext, prdPath string, refine bool,
	pc *phaseCtx, missionRefine []Phase, missionRefinePath string) string {
	if goal == "" {
		goal = title
	}
	vars := map[string]any{
		"title": title, "goal": goal, "greenfield": rc.greenfield, "repo_names": rc.joined(),
		"prd_path": prdPath, "refine": refine, "mission": pc != nil, "mission_path": "", "phase_label": "",
		"phase_outcome": "", "phases_done": "none yet", "mission_refine": missionRefine != nil, "roadmap_status": "",
	}
	if pc != nil {
		vars["mission_path"] = pc.missionPath
		label := pc.phase.ID
		if pc.phase.Title != "" {
			label += " (" + pc.phase.Title + ")"
		}
		vars["phase_label"] = label
		vars["phase_outcome"] = pc.phase.Outcome
		var done []string
		for _, p := range pc.delivered {
			t := p.Title
			if t == "" {
				t = p.Outcome
			}
			done = append(done, p.ID+" — "+t+" (delivered)")
		}
		if len(done) > 0 {
			vars["phases_done"] = strings.Join(done, "; ")
		}
	} else if missionRefine != nil {
		vars["mission_path"] = missionRefinePath
	}
	if missionRefine != nil {
		var st []string
		for _, p := range missionRefine {
			s := p.ID
			if p.Title != "" {
				s += " (" + p.Title + ")"
			}
			s += ": " + p.Status
			if p.PRDPath != "" && len(p.Contract) > 0 {
				s += ", scoped"
			} else {
				s += " — NEEDS its own PRD file + deliverables"
			}
			st = append(st, s)
		}
		vars["roadmap_status"] = strings.Join(st, "; ")
	}
	return RenderKickoff(o.kickoffTemplate("discovery", "discovery_kickoff_template"), vars)
}

func backticked(paths []string) string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = "`" + p + "`"
	}
	return strings.Join(out, ", ")
}

func (o *Orchestrator) reviewKickoff(prdPath string, round, maxRounds int64, missionDocs []string) string {
	vars := map[string]any{"prd_path": prdPath, "round": round, "max_rounds": maxRounds,
		"mission": len(missionDocs) > 0, "mission_path": "", "phase_prds": ""}
	if len(missionDocs) > 0 {
		vars["mission_path"], vars["phase_prds"] = missionDocs[0], backticked(missionDocs[1:])
	}
	return RenderKickoff(o.kickoffTemplate("reviewer", "review_kickoff_template"), vars)
}

func (o *Orchestrator) designKickoff(prdPath, designPath string, rc repoContext, refine bool, missionDocs []string, baseBranch string) string {
	ag := o.view().AssetGen
	vars := map[string]any{"base_branch": baseBranch, "prd_path": prdPath, "design_path": designPath,
		"repo_names": rc.joined(), "greenfield": rc.greenfield, "refine": refine,
		"asset_gen": ag.ImageCommand != "", "image_command": ag.ImageCommand, "split_command": ag.SplitCommand,
		"icon_split": ag.SplitCommand != "", "mission": len(missionDocs) > 0, "mission_path": "", "phase_prds": ""}
	if len(missionDocs) > 0 {
		vars["mission_path"], vars["phase_prds"] = missionDocs[0], backticked(missionDocs[1:])
	}
	return RenderKickoff(o.kickoffTemplate("designer", "design_kickoff_template"), vars)
}

func (o *Orchestrator) planKickoff(prdPath string, repoNames []string, designPath, phaseID string) string {
	names := strings.Join(repoNames, ", ")
	if names == "" {
		names = "the attached repo"
	}
	return RenderKickoff(o.kickoffTemplate("planner", "plan_kickoff_template"), map[string]any{
		"prd_path": prdPath, "repo_names": names, "design_path": designPath, "phase_id": phaseID})
}

type workerArgs struct {
	featureID, title, description, verification, prdPath, designPath, spec string
	repoNames                                                              []string
	cardType                                                               string
	delivers                                                               []string
	blockerAnswers, baseBranch                                             string
}

func (o *Orchestrator) workerKickoff(a workerArgs) string {
	ver := a.verification
	if ver == "" {
		ver = "(none specified — use your judgment, keep the slice minimal)"
	}
	return RenderKickoff(o.kickoffTemplate("worker", "worker_kickoff_template"), map[string]any{
		"feature_id": a.featureID, "title": a.title, "description": jsTrim(a.description), "verification": ver,
		"prd_path": a.prdPath, "design_path": a.designPath, "spec": jsTrim(a.spec),
		"repo_names": strings.Join(a.repoNames, ", "), "multi_repo": len(a.repoNames) > 1,
		"asset_card": a.cardType == "asset", "action_card": a.cardType == "action",
		"delivers": strings.Join(a.delivers, ", "), "blocker_answers": a.blockerAnswers, "base_branch": a.baseBranch})
}

func (o *Orchestrator) verifyKickoff(featureID, title, verification, prdPath, designPath, cardType, baseBranch string) string {
	if verification == "" {
		verification = "(none specified — run the build/tests and exercise the feature's described behavior)"
	}
	return RenderKickoff(o.kickoffTemplate("verifier", "verify_kickoff_template"), map[string]any{
		"base_branch": baseBranch, "feature_id": featureID, "title": title, "verification": verification,
		"prd_path": prdPath, "design_path": designPath, "asset_card": cardType == "asset", "action_card": cardType == "action"})
}

func (o *Orchestrator) prReviewKickoff(featureID, title, verification, designPath, cardType, baseBranch string) string {
	if verification == "" {
		verification = "(none specified)"
	}
	return RenderKickoff(o.kickoffTemplate("pr_reviewer", "pr_review_kickoff_template"), map[string]any{
		"base_branch": baseBranch, "feature_id": featureID, "title": title, "verification": verification,
		"design_path": designPath, "asset_card": cardType == "asset"})
}

func (o *Orchestrator) auditKickoff(prdPath string, repoNames []string, round, maxRounds int64, designPath string,
	contract []ContractItem, baseBranch string) string {
	var md []string
	for _, d := range contract {
		acc, demo := d.Acceptance, d.Demo
		if acc == "" {
			acc = "(see PRD)"
		}
		if demo == "" {
			demo = "(see PRD ## Deployment)"
		}
		md = append(md, "- "+d.ID+": "+d.Statement+"\n  - acceptance: "+acc+"\n  - demo: "+demo)
	}
	names := strings.Join(repoNames, ", ")
	if names == "" {
		names = "the attached repo"
	}
	return RenderKickoff(o.kickoffTemplate("auditor", "audit_kickoff_template"), map[string]any{
		"base_branch": baseBranch, "prd_path": prdPath, "repo_names": names, "round": round,
		"max_rounds": maxRounds, "design_path": designPath, "contract": strings.Join(md, "\n")})
}
