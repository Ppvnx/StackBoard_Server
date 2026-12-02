package orchestrator

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/worktrees"
)

// The project's documents (PRD, design, spec, mission, phase PRDs) are FILES in the project's repo;
// the blob stores only their paths. Writes are confined to the PROVISIONED epic worktree: before
// provisioning the task's directory is the user's real checkout, and writing there commits into it.

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }

// repoCtx is resolveTaskRepo's answer: where a task's primary workspace lives.
type repoCtx struct {
	RepoID int64
	Dir    string
	Host   string // "" = this machine
}

func (o *Orchestrator) resolveTaskRepo(taskID int64) *repoCtx {
	t := o.task(taskID)
	if t == nil {
		return nil
	}
	ws := primaryWS(t)
	if ws == nil {
		return nil
	}
	repoPath := ""
	if r := o.repo(ws.RepoID); r != nil {
		repoPath = r.Path
	}
	dir := worktrees.Dir(ws.UseWorktree, ws.WorktreePath, repoPath)
	if dir == "" {
		return nil
	}
	host := ""
	if ws.RepoSSHHost != nil {
		host = *ws.RepoSSHHost
	}
	return &repoCtx{RepoID: ws.RepoID, Dir: dir, Host: host}
}

// inWorktree: ctx is the epic's provisioned worktree (the only place a doc write may land).
func (o *Orchestrator) inWorktree(taskID int64, ctx *repoCtx) bool {
	t := o.task(taskID)
	if t == nil || ctx == nil {
		return false
	}
	ws := primaryWS(t)
	return ws != nil && ws.UseWorktree && ws.WorktreePath != nil && ctx.Dir == *ws.WorktreePath
}

// readFile reads rel under ctx (cat over ssh remotely): ok=false when absent, unreadable or empty
// remotely (a remote `cat` of an empty file reads as nothing, as TS treats it).
func readFile(ctx *repoCtx, rel string, timeout time.Duration) (string, bool) {
	if ctx.Host != "" {
		out, err := git.RunRemote(ctx.Host, "cat "+git.ShellQuote(path.Join(ctx.Dir, rel)), timeout)
		if err != nil || out == "" {
			return "", false
		}
		return out, true
	}
	b, err := os.ReadFile(filepath.Join(ctx.Dir, rel))
	if err != nil {
		return "", false
	}
	return string(b), true
}

// writeAndCommit writes body to rel and commits it ("nothing to commit" and git hiccups swallowed —
// the file is still written). Remotely the content is base64-piped so any markdown survives the shell.
func writeAndCommit(ctx *repoCtx, rel, body, msg string) error {
	if ctx.Host != "" {
		abs := path.Join(ctx.Dir, rel)
		b64 := base64.StdEncoding.EncodeToString([]byte(body))
		if _, err := git.RunRemote(ctx.Host, "mkdir -p "+git.ShellQuote(path.Dir(abs))+" && printf %s "+
			git.ShellQuote(b64)+" | base64 -d > "+git.ShellQuote(abs), 0); err != nil {
			return err
		}
		q := git.ShellQuote
		_, _ = git.RunRemote(ctx.Host, "git -C "+q(ctx.Dir)+" add -- "+q(rel)+" && git -C "+q(ctx.Dir)+
			" commit -m "+q(msg)+" -- "+q(rel), 0)
		return nil
	}
	abs := filepath.Join(ctx.Dir, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o777); err != nil {
		return err
	}
	if err := os.WriteFile(abs, []byte(body), 0o666); err != nil {
		return err
	}
	commitFile(ctx.Dir, rel, msg)
	return nil
}

func commitFile(dir, rel, msg string) {
	if _, err := git.Run(dir, "", 0, "add", "--", rel); err != nil {
		return
	}
	_, _ = git.Run(dir, "", 0, "commit", "-m", msg, "--", rel)
}

func withNewline(s string) string {
	if strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

// branchIsProtected: GitHub branch protection on base (gh api …/protection answers 200). Any error —
// no GitHub remote, 404, a non-admin 403, gh failing — reads as not protected.
// ponytail: uncached network call per doc write; memoize if it ever hurts.
func (o *Orchestrator) branchIsProtected(r *repos.Repo, base string) bool {
	if r == nil || r.RemoteURL == nil {
		return false
	}
	nwo := repos.OwnerRepoFromRemote(*r.RemoteURL)
	if nwo == "" {
		return false
	}
	_, err := run("", o.ghEnv(ownerOf(r.RemoteURL)), 0, "gh", "api", "repos/"+nwo+"/branches/"+base+"/protection", "--silent")
	return err == nil
}

// publishFilesToBase lands already-committed worktree files on the repo's DEFAULT branch as one commit
// without touching a checkout (temp index off origin/<base>, commit-tree, push). Best-effort: no
// origin, a rejected push or a PROTECTED base (an admin push would raise a policy-override alert)
// leave the docs on the epic branch only.
func (o *Orchestrator) publishFilesToBase(ctx *repoCtx, rels []string, msg string) bool {
	r := o.repo(ctx.RepoID)
	if r == nil || r.DefaultBase == "" || len(rels) == 0 {
		return false
	}
	base := r.DefaultBase
	if o.branchIsProtected(r, base) {
		log.Printf("[orchestrator] %s is protected — leaving %s on the epic branch only (no direct push)", base, strings.Join(rels, ", "))
		return false
	}
	err := func() error {
		if ctx.Host != "" {
			q := git.ShellQuote
			lines := []string{
				"cd " + q(ctx.Dir) + " || exit 9",
				"git fetch origin " + base + " >/dev/null 2>&1 || true",
				"tip=$(git rev-parse refs/remotes/origin/" + base + ") || exit 3",
				"export GIT_INDEX_FILE=$(mktemp) || exit 9",
				`git read-tree "$tip" || exit 9`,
			}
			for _, rel := range rels {
				lines = append(lines, "b=$(git hash-object -w -- "+q(rel)+") && git update-index --add --cacheinfo \"100644,$b,\""+q(rel)+" || exit 9")
			}
			lines = append(lines,
				"tree=$(git write-tree) || exit 9",
				`if [ "$tree" = "$(git rev-parse "$tip^{tree}")" ]; then rm -f "$GIT_INDEX_FILE"; exit 0; fi`,
				`c=$(git commit-tree "$tree" -p "$tip" -m `+q(msg)+`) || exit 9`,
				`git push origin "$c:refs/heads/`+base+`"; s=$?`,
				`rm -f "$GIT_INDEX_FILE"`,
				`exit $s`)
			_, err := git.RunRemote(ctx.Host, strings.Join(lines, "\n"), 0)
			return err
		}
		g := func(env []string, args ...string) (string, error) {
			out, err := run("", env, 0, "git", append([]string{"-C", ctx.Dir}, args...)...)
			return strings.TrimSpace(out), err
		}
		_, _ = g(nil, "fetch", "origin", base) // offline: the last-known tip still works
		tip, err := g(nil, "rev-parse", "refs/remotes/origin/"+base)
		if err != nil {
			return err
		}
		tmp, err := os.MkdirTemp("", "sb-publish-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
		if _, err := g(env, "read-tree", tip); err != nil {
			return err
		}
		for _, rel := range rels {
			blob, err := g(nil, "hash-object", "-w", "--", rel)
			if err != nil {
				return err
			}
			if _, err := g(env, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+rel); err != nil {
				return err
			}
		}
		tree, err := g(env, "write-tree")
		if err != nil {
			return err
		}
		tipTree, err := g(nil, "rev-parse", tip+"^{tree}")
		if err != nil {
			return err
		}
		if tree != tipTree {
			commit, err := g(nil, "commit-tree", tree, "-p", tip, "-m", msg)
			if err != nil {
				return err
			}
			if _, err := g(nil, "push", "origin", commit+":refs/heads/"+base); err != nil {
				return err
			}
		}
		return nil
	}()
	if err != nil {
		log.Printf("[orchestrator] couldn't land %s on %s: %v", strings.Join(rels, ", "), base, err)
		return false
	}
	return true
}

// ── the PRD ───────────────────────────────────────────────────────────────

type cachedDoc struct {
	content string
	ok      bool
	at      time.Time
}

const (
	remotePRDTTL         = 15 * time.Second
	remotePRDReadTimeout = 10 * time.Second
)

// ensurePRDPath is ensureProjectPrdPath: assign (once) and persist the canonical PRD path.
func (o *Orchestrator) ensurePRDPath(projectID int64) string {
	t, m := o.project(projectID)
	if m == nil {
		return ""
	}
	if m.PRDPath != "" {
		return m.PRDPath
	}
	rel := PRDRelPath(t.JiraKey, t.Title)
	m.PRDPath = rel
	o.writeProject(projectID, m)
	return rel
}

func orDefaultPRD(p string) string {
	if p == "" {
		return "docs/prds/prd.md"
	}
	return p
}

// readPRD is readProjectPrd: the PRD file in the primary worktree, falling back to legacy blob text.
// Remote reads are cached 15 s with a 10 s timeout (a hung ssh froze every route); fresh bypasses.
func (o *Orchestrator) readPRD(projectID int64, fresh bool) (string, bool) {
	_, m := o.project(projectID)
	if m == nil {
		return "", false
	}
	legacy := func() (string, bool) { return m.PRD, m.PRD != "" }
	if m.PRDPath == "" {
		return legacy()
	}
	ctx := o.resolveTaskRepo(projectID)
	if ctx == nil {
		return legacy()
	}
	if ctx.Host != "" {
		if c, ok := o.prdCache[projectID]; ok && !fresh && o.now().Sub(c.at) < remotePRDTTL {
			return c.content, c.ok
		}
		timeout := time.Duration(0)
		if !fresh {
			timeout = remotePRDReadTimeout
		}
		content, ok := readFile(ctx, m.PRDPath, timeout)
		if !ok {
			content, ok = legacy()
		}
		o.prdCache[projectID] = cachedDoc{content, ok, o.now()}
		return content, ok
	}
	if content, ok := readFile(ctx, m.PRDPath, 0); ok {
		return content, true
	}
	return legacy()
}

// writePRD is writeProjectPrd: write + commit the PRD in the provisioned epic worktree, then publish
// it to the default branch.
func (o *Orchestrator) writePRD(projectID int64, content string) (string, error) {
	t, m := o.project(projectID)
	if m == nil {
		return "", errors.New("not an orchestrator project")
	}
	ctx := o.resolveTaskRepo(projectID)
	if ctx == nil {
		return "", errors.New("attach a repo before writing the PRD")
	}
	if !o.inWorktree(projectID, ctx) {
		return "", errors.New("the project worktree isn't provisioned yet — start discovery before writing the PRD")
	}
	rel := m.PRDPath
	if rel == "" {
		rel = PRDRelPath(t.JiraKey, t.Title)
	}
	body := withNewline(content)
	msg := "docs: PRD for " + t.JiraKey
	if err := writeAndCommit(ctx, rel, body, msg); err != nil {
		return "", err
	}
	if ctx.Host != "" {
		o.prdCache[projectID] = cachedDoc{body, true, o.now()}
	}
	if m.PRDPath != rel {
		m.PRDPath = rel
		o.writeProject(projectID, m)
	}
	o.publishFilesToBase(ctx, []string{rel}, msg)
	return rel, nil
}

// ── design, mission, phase docs ───────────────────────────────────────────

func (o *Orchestrator) readDoc(projectID int64, rel string) (string, bool) {
	ctx := o.resolveTaskRepo(projectID)
	if ctx == nil {
		return "", false
	}
	return readFile(ctx, rel, 0)
}

// readDesign is readProjectDesign (on demand only, uncached).
func (o *Orchestrator) readDesign(projectID int64) (string, bool) {
	_, m := o.project(projectID)
	if m == nil || m.PRDPath == "" {
		return "", false
	}
	rel := m.DesignPath
	if rel == "" {
		rel = ProjectDesignPath(m)
	}
	return o.readDoc(projectID, rel)
}

// writeDesign is writeProjectDesign: the doc plus the generated assets it names ride ONE commit and
// ONE default-branch publish (an asset left on the epic branch is one no worker can see).
func (o *Orchestrator) writeDesign(projectID int64, content string, assets []string) (string, []string, error) {
	t, m := o.project(projectID)
	if m == nil {
		return "", nil, errors.New("not an orchestrator project")
	}
	if m.PRDPath == "" {
		return "", nil, errors.New("finalize the PRD before the design doc")
	}
	ctx := o.resolveTaskRepo(projectID)
	if ctx == nil {
		return "", nil, errors.New("attach a repo before writing the design doc")
	}
	if !o.inWorktree(projectID, ctx) {
		return "", nil, errors.New("the project worktree isn't provisioned yet — start a design session before finalizing")
	}
	rel := m.DesignPath
	if rel == "" {
		rel = ProjectDesignPath(m)
	}
	msg := "docs: UI design for " + t.JiraKey
	landed := SafeAssetRels(assets, func(a string) bool {
		if ctx.Host != "" {
			return true
		}
		_, err := os.Stat(filepath.Join(ctx.Dir, a))
		return err == nil
	})
	if err := writeAndCommit(ctx, rel, withNewline(content), msg); err != nil {
		return "", nil, err
	}
	for _, a := range landed {
		if ctx.Host == "" {
			commitFile(ctx.Dir, a, msg)
			continue
		}
		q := git.ShellQuote
		_, _ = git.RunRemote(ctx.Host, "cd "+q(ctx.Dir)+" && git add -- "+q(a)+" && git commit -m "+q(msg)+" -- "+q(a), 0)
	}
	if m.DesignPath != rel {
		m.DesignPath = rel
		o.writeProject(projectID, m)
	}
	o.publishFilesToBase(ctx, append([]string{rel}, landed...), msg)
	return rel, landed, nil
}

// readMission is readProjectMission.
func (o *Orchestrator) readMission(projectID int64) (string, bool) {
	_, m := o.project(projectID)
	if m == nil {
		return "", false
	}
	rel := m.MissionPath
	if rel == "" && m.PRDPath != "" {
		rel = MissionRelPath(m.PRDPath)
	}
	if rel == "" {
		return "", false
	}
	return o.readDoc(projectID, rel)
}

func docPathAllowed(rel string) bool {
	return strings.HasPrefix(rel, "docs/prds/") && !strings.Contains(rel, "..")
}

// readProjectDoc reads any doc under docs/prds/ (the route surface is confined to it).
func (o *Orchestrator) readProjectDoc(projectID int64, rel string) (string, bool) {
	if !docPathAllowed(rel) {
		return "", false
	}
	return o.readDoc(projectID, rel)
}

// hasDoc is a truthy readProjectDoc (TS treats an empty file as absent).
func (o *Orchestrator) hasDoc(projectID int64, rel string) bool {
	c, ok := o.readProjectDoc(projectID, rel)
	return ok && c != ""
}

// writeProjectDoc writes + commits + publishes any doc under docs/prds/.
func (o *Orchestrator) writeProjectDoc(projectID int64, rel, content string) (string, error) {
	if !docPathAllowed(rel) {
		return "", errors.New("path outside docs/prds/")
	}
	t := o.task(projectID)
	if t == nil {
		return "", errors.New("not an orchestrator project")
	}
	ctx := o.resolveTaskRepo(projectID)
	if ctx == nil {
		return "", errors.New("attach a repo before writing docs")
	}
	if !o.inWorktree(projectID, ctx) {
		return "", errors.New("the project worktree isn't provisioned yet")
	}
	msg := "docs: update " + rel + " for " + t.JiraKey
	if err := writeAndCommit(ctx, rel, withNewline(content), msg); err != nil {
		return "", err
	}
	o.publishFilesToBase(ctx, []string{rel}, msg)
	return rel, nil
}

// commitMission is commitProjectMission: commit + publish a doc an agent already wrote. Best-effort.
func (o *Orchestrator) commitMission(projectID int64, rel, message string) {
	t := o.task(projectID)
	if t == nil {
		return
	}
	ctx := o.resolveTaskRepo(projectID)
	if ctx == nil || !o.inWorktree(projectID, ctx) {
		return
	}
	msg := message
	if msg == "" {
		msg = "docs: mission roadmap for " + t.JiraKey
	}
	if ctx.Host != "" {
		content, err := git.RunRemote(ctx.Host, "cat "+git.ShellQuote(path.Join(ctx.Dir, rel)), 0)
		if err != nil {
			log.Printf("[orchestrator] mission doc commit failed for project %d: %v", projectID, err)
			return
		}
		if jsTrim(content) == "" {
			return
		}
		if err := writeAndCommit(ctx, rel, content, msg); err != nil {
			log.Printf("[orchestrator] mission doc commit failed for project %d: %v", projectID, err)
			return
		}
	} else {
		if _, err := os.Stat(filepath.Join(ctx.Dir, rel)); err != nil {
			return
		}
		commitFile(ctx.Dir, rel, msg)
	}
	o.publishFilesToBase(ctx, []string{rel}, msg)
}

// missionDocPaths: the master doc first, then each milestone's PRD; empty for a single-PRD project.
func (o *Orchestrator) missionDocPaths(projectID int64) []string {
	_, m := o.project(projectID)
	if m == nil || len(m.Phases) == 0 {
		return nil
	}
	base := o.ensurePRDPath(projectID)
	mission := m.MissionPath
	if mission == "" && base != "" {
		mission = MissionRelPath(base)
	}
	var out []string
	seen := map[string]bool{}
	for _, p := range append([]string{mission}, phasePRDs(m.Phases)...) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func phasePRDs(ps []Phase) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.PRDPath
	}
	return out
}

// surfaces is phaseSurfaces: the doc surfaces a CARD's worker/gates see — its own phase's PRD, the
// mission-wide design doc, its phase's spec and contract snapshot. Unphased: the meta's own.
type surfaces struct {
	PRDPath, DesignPath, Spec string
	Contract                  []ContractItem
}

func (o *Orchestrator) phaseSurfaces(projectID int64, cardPhase string) surfaces {
	_, m := o.project(projectID)
	if m == nil {
		return surfaces{}
	}
	if len(m.Phases) == 0 {
		return surfaces{m.PRDPath, m.DesignPath, m.Spec, m.Contract}
	}
	pid := cardPhase
	if pid == "" {
		pid = m.Phases[0].ID
	}
	var phase *Phase
	for i := range m.Phases {
		if m.Phases[i].ID == pid {
			phase = &m.Phases[i]
			break
		}
	}
	prdPath := m.PRDPath
	if phase != nil && phase.PRDPath != "" {
		prdPath = phase.PRDPath
	}
	owning := prdPath == m.PRDPath
	designPath := m.DesignPath
	if designPath == "" {
		if legacy := DesignRelPath(prdPath); o.hasDoc(projectID, legacy) {
			designPath = legacy
		}
	}
	spec := m.Spec
	if !(owning && jsTrim(m.Spec) != "") {
		if s, ok := o.readProjectDoc(projectID, SpecRelPath(prdPath)); ok && s != "" {
			spec = s
		}
	}
	contract := m.Contract
	if phase != nil && phase.Contract != nil {
		contract = phase.Contract
	}
	return surfaces{prdPath, designPath, spec, contract}
}

// stampedPhases: the phase id every child card belongs to (unstamped cards count as the first phase).
func (o *Orchestrator) stampedPhases(epicKey string, phases []Phase) map[string]bool {
	first := ""
	if len(phases) > 0 {
		first = phases[0].ID
	}
	out := map[string]bool{}
	for _, c := range o.children(epicKey) {
		if _, cm := Parse(c.Orchestrator); cm != nil {
			p := cm.Phase
			if p == "" {
				p = first
			}
			if p != "" {
				out[p] = true
			}
		}
	}
	return out
}

// otherPhaseBuilding: some OTHER phase is active and already carrying cards. Forcing status
// "planning" under it would stand that phase's dispatch down.
func (o *Orchestrator) otherPhaseBuilding(projectID int64, except string) bool {
	t, m := o.project(projectID)
	if m == nil || len(m.Phases) == 0 {
		return false
	}
	stamped := o.stampedPhases(t.JiraKey, m.Phases)
	for _, p := range m.Phases {
		if p.Status == "active" && p.ID != except && stamped[p.ID] {
			return true
		}
	}
	return false
}

// applyRoadmap applies a declared mission roadmap (finalize_prd's / finish_review_round's `phases`):
// the mission doc and every phase PRD must exist, statuses merge by id, per-phase contracts attach,
// the active phase reconciles against the DAG and owns the meta surfaces, everything is committed.
// Answers the active phase's PRD path, or the error the agent should fix.
func (o *Orchestrator) applyRoadmap(projectID int64, raw []map[string]any, activePRD string, activeContractLen int) (string, error) {
	t, cur := o.project(projectID)
	if cur == nil {
		return "", errors.New("not an orchestrator project")
	}
	base := orDefaultPRD(o.ensurePRDPath(projectID)) // cur stays the pre-ensure read, as TS's `current`
	missionPath := MissionRelPath(base)
	if cur.MissionPath != "" && o.hasDoc(projectID, cur.MissionPath) {
		missionPath = cur.MissionPath
	}
	if !o.hasDoc(projectID, missionPath) {
		return "", fmt.Errorf("Mission doc missing. Write the vision + per-phase roadmap to %s FIRST — it is the mission's main document — then call again.", missionPath)
	}
	stamped := MergeRoadmap(cur.Phases, raw)
	for i := range stamped {
		if !(stamped[i].PRDPath != "" && o.hasDoc(projectID, stamped[i].PRDPath)) {
			stamped[i].PRDPath = PhasePRDPath(base, stamped[i].ID)
		}
	}
	if len(stamped) == 0 {
		return "", errors.New("phases had no valid entries")
	}
	done := map[string]bool{}
	for _, p := range stamped {
		if p.Status == "done" {
			done[p.ID] = true
		}
	}
	building := o.stampedPhases(t.JiraKey, stamped)
	depsMet := func(p Phase) bool {
		for _, d := range p.DependsOn {
			if !done[d] {
				return false
			}
		}
		return true
	}
	anyActive := false
	for i := range stamped {
		if stamped[i].Status == "active" && !depsMet(stamped[i]) && !building[stamped[i].ID] {
			stamped[i].Status = "queued"
		}
		if stamped[i].Status == "active" {
			anyActive = true
		}
	}
	if !anyActive {
		for i := range stamped {
			if stamped[i].Status == "queued" && depsMet(stamped[i]) {
				stamped[i].Status = "active"
				break
			}
		}
	}
	activeIdx := 0
	for i, p := range stamped {
		if p.Status == "active" {
			activeIdx = i
			break
		}
	}
	active := stamped[activeIdx]
	activePath := active.PRDPath
	if jsTrim(activePRD) != "" {
		if _, err := o.writeProjectDoc(projectID, activePath, activePRD); err != nil {
			return "", err
		}
	} else if !o.hasDoc(projectID, activePath) {
		return "", fmt.Errorf("Active phase %s's PRD file missing. Write it to %s, then call again.", active.ID, activePath)
	}
	var missing []string
	for _, entry := range raw {
		id, ok := entry["id"].(string)
		if !ok {
			continue
		}
		items := NormalizeDeliverables(entry["deliverables"])
		if len(items) == 0 {
			continue
		}
		for i := range stamped {
			if stamped[i].ID != jsTrim(id) || stamped[i].PRDPath == "" {
				continue
			}
			if stamped[i].PRDPath != activePath && !o.hasDoc(projectID, stamped[i].PRDPath) {
				missing = append(missing, stamped[i].ID+": "+stamped[i].PRDPath)
				break
			}
			stamped[i].Contract = items
			break
		}
	}
	if len(missing) > 0 {
		return "", fmt.Errorf("Phase PRD file(s) missing: %s. Write each phase's PRD file (scoped to that phase, with its own numbered deliverables), then call again.", strings.Join(missing, ", "))
	}
	var unscoped []string
	for _, p := range stamped {
		if p.Status != "done" && len(p.Contract) == 0 && !(p.PRDPath == activePath && activeContractLen > 0) {
			unscoped = append(unscoped, p.ID)
		}
	}
	if len(unscoped) > 0 {
		return "", fmt.Errorf("Unscoped phase(s): %s. When passing `phases`, EVERY remaining phase needs its own PRD file (<base>.<phase id lowercased>.md) and its own `deliverables`. Write them, then call again with phases[].deliverables filled in.", strings.Join(unscoped, ", "))
	}
	active = stamped[activeIdx]
	if activePath != cur.PRDPath {
		derived := ProjectDesignPath(&ProjectMeta{MissionPath: missionPath, PRDPath: activePath})
		design := ""
		if o.hasDoc(projectID, derived) {
			design = derived
		}
		o.updateProject(projectID, func(m *ProjectMeta) {
			m.Phases, m.MissionPath, m.PRDPath, m.Contract, m.DesignPath, m.Spec = stamped, missionPath, activePath, active.Contract, design, ""
			if m.Contract == nil {
				m.Contract = []ContractItem{}
			}
		})
	} else {
		o.updateProject(projectID, func(m *ProjectMeta) { m.Phases, m.MissionPath, m.PRDPath = stamped, missionPath, activePath })
	}
	o.commitMission(projectID, missionPath, "")
	for _, ph := range stamped {
		if ph.PRDPath != "" && o.hasDoc(projectID, ph.PRDPath) {
			o.commitMission(projectID, ph.PRDPath, "docs: phase "+ph.ID+" PRD for "+t.JiraKey)
		}
	}
	return activePath, nil
}

// phaseDone is completeActivePhase's answer.
type phaseDone struct {
	Done      Phase
	Next      *Phase
	Remaining int
}

// completeActivePhase marks a phase delivered (its audit passed). It never starts the next one — that
// is the user's gate — and drops the project to the discovery gate unless siblings still build.
func (o *Orchestrator) completeActivePhase(projectID int64, phaseID string) *phaseDone {
	_, m := o.project(projectID)
	if m == nil || m.Phases == nil {
		return nil
	}
	idx := -1
	if phaseID != "" {
		for i, p := range m.Phases {
			if p.ID == phaseID && p.Status == "active" {
				idx = i
				break
			}
		}
	} else if a := ActivePhase(m); a != nil {
		for i := range m.Phases {
			if &m.Phases[i] == a {
				idx = i
			}
		}
	}
	if idx < 0 {
		return nil
	}
	now := o.nowSec()
	active := m.Phases[idx]
	phases := append([]Phase(nil), m.Phases...)
	phases[idx].Status, phases[idx].DoneAt = "done", &now
	var next *Phase
	stillActive, remaining := false, 0
	for i := range phases {
		if next == nil && PhaseReady(phases[i], phases) {
			n := phases[i]
			next = &n
		}
		if phases[i].Status == "active" {
			stillActive = true
		}
		if phases[i].Status != "done" {
			remaining++
		}
	}
	m.Phases = phases
	if !stillActive && remaining > 0 {
		m.Status = "discovery"
	}
	o.writeProject(projectID, m)
	title := active.Title
	if title == "" {
		title = active.Outcome
	}
	summary := "Phase " + active.ID + " delivered — " + title + "."
	switch {
	case remaining == 0:
		summary += " That was the final phase: mission complete."
	case next != nil:
		nt := ""
		if next.Title != "" {
			nt = " (" + next.Title + ")"
		}
		summary += " Next up: " + next.ID + nt + " — review the delivery report, then start it."
	case stillActive:
		summary += " Other phases are still building; the next queued phase unlocks when its dependencies deliver."
	default:
		summary += " Remaining phases are waiting on dependencies."
	}
	var nextID any
	if next != nil {
		nextID = next.ID
	}
	o.record(projectID, 0, "phase_done", summary, map[string]any{"phase": active.ID, "next": nextID, "remaining": remaining})
	active.Status, active.DoneAt = "done", &now
	return &phaseDone{active, next, remaining}
}

// startNextPhase activates the next ready phase (or the named one): assigns its PRD path, hydrates the
// meta surfaces from it, and drops the project to discovery unless siblings are mid-build. Refuses
// while any active phase is still card-less (the draft→plan pipeline shares the epic's session).
func (o *Orchestrator) startNextPhase(projectID int64, phaseID string) *Phase {
	t, m := o.project(projectID)
	if m == nil || m.Phases == nil || m.MissionPath == "" {
		return nil
	}
	stamped := o.stampedPhases(t.JiraKey, m.Phases)
	for _, p := range m.Phases {
		if p.Status == "active" && !stamped[p.ID] {
			return nil
		}
	}
	idx := -1
	for i, p := range m.Phases {
		if (phaseID == "" || p.ID == phaseID) && PhaseReady(p, m.Phases) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	base := MissionBasePath(m.MissionPath)
	now := o.nowSec()
	next := m.Phases[idx]
	next.Status, next.StartedAt = "active", &now
	if next.PRDPath == "" {
		next.PRDPath = PhasePRDPath(base, next.ID)
	}
	phases := append([]Phase(nil), m.Phases...)
	phases[idx] = next
	othersBuilding := false
	for _, p := range phases {
		if p.Status == "active" && p.ID != next.ID {
			othersBuilding = true
		}
	}
	derived := DesignRelPath(base)
	m.Phases = phases
	if !othersBuilding {
		m.Status = "discovery"
	}
	m.PRDPath = next.PRDPath
	m.Contract = next.Contract
	if m.Contract == nil {
		m.Contract = []ContractItem{}
	}
	m.DesignPath = ""
	if o.hasDoc(projectID, derived) {
		m.DesignPath = derived
	}
	m.Spec, m.Review = "", nil
	o.writeProject(projectID, m)
	title := next.Title
	if title == "" {
		title = next.Outcome
	}
	o.record(projectID, 0, "phase_started", "Phase "+next.ID+" started — "+title+". Its PRD drafts from the mission doc ("+next.PRDPath+").",
		map[string]any{"phase": next.ID})
	return &next
}

// ── repo context ──────────────────────────────────────────────────────────

type repoContext struct {
	names      []string
	greenfield bool
}

// projectRepoContext: greenfield only when every attached repo is empty (an ssh repo is assumed
// brownfield — it is not probed from here).
func (o *Orchestrator) projectRepoContext(projectID int64) repoContext {
	t := o.task(projectID)
	var rc repoContext
	if t == nil {
		return rc
	}
	all := len(t.Workspaces) > 0
	for _, w := range t.Workspaces {
		rc.names = append(rc.names, w.RepoName)
		green := false
		if r := o.repo(w.RepoID); r != nil && r.SSHHost == nil {
			out, err := git.Run(r.Path, "", 0, "ls-tree", "-r", "HEAD", "--name-only")
			green = err != nil || strings.TrimSpace(out) == ""
		}
		if !green {
			all = false
		}
	}
	rc.greenfield = all
	return rc
}

func (rc repoContext) joined() string {
	if len(rc.names) == 0 {
		return "the attached repo"
	}
	return strings.Join(rc.names, ", ")
}
