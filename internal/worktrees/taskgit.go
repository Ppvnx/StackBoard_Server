package worktrees

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
)

// RegisterTaskGit mounts the task page's git reads (lib/task_git.ts + their routes):
// GET /api/v2/tasks/{id}/files, /diff and /workspace-paths. ghToken picks the gh account for a PR's
// owner (github-outbound ghTokenForOwner); nil = gh's own login.
func RegisterTaskGit(mux *http.ServeMux, s *Service, ghToken func(owner string) string) {
	g := taskGit{s, ghToken}
	mux.HandleFunc("GET /api/v2/tasks/{id}/files", api.Handle(g.files))
	mux.HandleFunc("GET /api/v2/tasks/{id}/diff", api.Handle(g.diff))
	mux.HandleFunc("GET /api/v2/tasks/{id}/workspace-paths", api.Handle(g.paths))
}

type taskGit struct {
	s       *Service
	ghToken func(string) string
}

// requireTask is the task routes' id rule: Number(id) must be an integer (400), and exist (404).
func (g taskGit) requireTask(raw string) (int64, error) {
	id, ok := repos.JSInt(raw)
	if !ok {
		return 0, api.Invalid(fmt.Sprintf("task id must be an integer, got %q", raw), nil)
	}
	exists, err := g.s.taskExists(id)
	if err != nil {
		return 0, err
	}
	if !exists {
		return 0, api.NotFound(fmt.Sprintf("task %d", id))
	}
	return id, nil
}

// repoCtx is which directory a task's git read runs in, and against what.
type repoCtx struct {
	repoID        int64
	repoName, dir string
	host, base    string
	branch        *string
	remoteURL     string
}

// resolveRepo picks the workspace (the asked-for repo, else the primary, else the first) and where it
// runs. The default base is the repo's default branch — never the worktree's cut point.
func (g taskGit) resolveRepo(taskID, repoID int64) (*repoCtx, error) {
	all, err := g.s.WithRepos(taskID)
	if err != nil || len(all) == 0 {
		return nil, err
	}
	pick := -1
	if repoID != 0 {
		for i, wr := range all {
			if wr.Workspace.RepoID == repoID {
				pick = i
				break
			}
		}
	}
	if pick < 0 {
		pick = 0 // WithRepos is primary-first
	}
	w, r := all[pick].Workspace, all[pick].Repo
	dir := Dir(w.UseWorktree, w.WorktreePath, r.Path)
	if dir == "" {
		return nil, nil
	}
	base := r.DefaultBase
	if base == "" {
		base = w.BaseBranch
	}
	if base == "" {
		base = "main"
	}
	c := &repoCtx{repoID: w.RepoID, repoName: w.RepoName, dir: dir, host: r.Host(), base: base, branch: w.BranchName}
	if r.RemoteURL != nil {
		c.remoteURL = *r.RemoteURL
	}
	return c, nil
}

var (
	ghSlugRe  = regexp.MustCompile(`(?i)github\.com[:/]([^/]+/[^/.]+)(?:\.git)?`)
	ghOwnerRe = regexp.MustCompile(`(?i)github\.com[:/]([^/\s]+)/`)
)

func ghSlug(s string) string {
	if m := ghSlugRe.FindStringSubmatch(s); m != nil {
		return strings.ToLower(m[1])
	}
	return ""
}

// prBase is the base branch of the task's PR for this repo (the one whose slug matches, else the only
// one), read live from gh; "" when there is none or gh fails.
func (g taskGit) prBase(taskID int64, c *repoCtx) string {
	rows, err := g.s.DB.Query("SELECT url FROM task_pr WHERE task_id = ? ORDER BY created_at ASC, id ASC", taskID)
	if err != nil {
		return ""
	}
	var urls []string
	for rows.Next() {
		var u string
		if rows.Scan(&u) == nil {
			urls = append(urls, u)
		}
	}
	rows.Close()
	match := ""
	if slug := ghSlug(c.remoteURL); slug != "" {
		for _, u := range urls {
			if ghSlug(u) == slug {
				match = u
				break
			}
		}
	}
	if match == "" && len(urls) == 1 {
		match = urls[0]
	}
	if match == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", "pr", "view", match, "--json", "baseRefName")
	if m := ghOwnerRe.FindStringSubmatch(match); m != nil && g.ghToken != nil {
		if tok := g.ghToken(m[1]); tok != "" {
			cmd.Env = append(os.Environ(), "GH_TOKEN="+tok)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	var data struct {
		BaseRefName string `json:"baseRefName"`
	}
	if json.Unmarshal(out, &data) != nil {
		return ""
	}
	return strings.TrimSpace(data.BaseRefName)
}

type gitQuery struct {
	ctx          *repoCtx
	base, scope  string
	path         *string
	repoIDFilter int64
}

func badQuery(path, msg string) error {
	return api.Invalid("bad query parameters", []map[string]string{{"path": path, "message": msg}})
}

// context parses the gitQuery (repo_id?, base?, scope=branch|working, path?) and resolves the repo.
// Base: explicit ?base= > the task's PR base for the repo > the repo default.
func (g taskGit) context(r *http.Request) (*gitQuery, int64, error) {
	q := r.URL.Query()
	last := func(k string) (string, bool) {
		v := q[k]
		if len(v) == 0 {
			return "", false
		}
		return v[len(v)-1], true
	}
	out := &gitQuery{scope: "branch"}
	if raw, ok := last("repo_id"); ok {
		n, isInt := repos.JSInt(raw)
		if !isInt || n <= 0 {
			return nil, 0, badQuery("repo_id", "expected a positive integer")
		}
		out.repoIDFilter = n
	}
	if raw, ok := last("base"); ok {
		if raw == "" {
			return nil, 0, badQuery("base", "Too small: expected string to have >=1 characters")
		}
		out.base = raw
	}
	if raw, ok := last("scope"); ok {
		if raw != "working" && raw != "branch" {
			return nil, 0, badQuery("scope", `Invalid option: expected one of "working"|"branch"`)
		}
		out.scope = raw
	}
	if raw, ok := last("path"); ok {
		if raw == "" {
			return nil, 0, badQuery("path", "Too small: expected string to have >=1 characters")
		}
		out.path = &raw
	}
	taskID, err := g.requireTask(r.PathValue("id"))
	if err != nil {
		return nil, 0, err
	}
	c, err := g.resolveRepo(taskID, out.repoIDFilter)
	if err != nil {
		return nil, 0, err
	}
	if c == nil {
		return nil, 0, api.NotFound(fmt.Sprintf("a workspace on task %d", taskID))
	}
	out.ctx = c
	if out.base == "" {
		if out.base = g.prBase(taskID, c); out.base == "" {
			out.base = c.base
		}
	}
	return out, taskID, nil
}

func (g taskGit) files(r *http.Request) (any, error) {
	q, _, err := g.context(r)
	if err != nil {
		return nil, err
	}
	c := q.ctx
	return map[string]any{
		"repo_id": c.repoID, "repo_name": c.repoName, "branch": c.branch, "base": q.base, "scope": q.scope,
		"files":   git.ListTrackedFiles(c.dir, c.host),
		"changed": git.ChangedFiles(c.dir, q.scope, q.base, c.host),
	}, nil
}

func (g taskGit) diff(r *http.Request) (any, error) {
	q, _, err := g.context(r)
	if err != nil {
		return nil, err
	}
	file := ""
	if q.path != nil {
		file = *q.path
	}
	// ?context=N widens every hunk to N lines (git's -U). The client's "expand" asks for one file
	// with a context larger than the file, i.e. the whole file, and folds the gaps itself.
	context := 0
	if raw := r.URL.Query().Get("context"); raw != "" {
		n, isInt := repos.JSInt(raw)
		if !isInt || n < 0 {
			return nil, badQuery("context", "expected a non-negative integer")
		}
		context = int(n)
	}
	return map[string]any{
		"repo_id": q.ctx.repoID, "base": q.base, "scope": q.scope, "path": q.path,
		"diff": git.DiffText(q.ctx.dir, q.scope, q.base, file, q.ctx.host, context),
	}, nil
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (g taskGit) paths(r *http.Request) (any, error) {
	taskID, err := g.requireTask(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	infos, err := g.s.PathsFor(taskID)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(infos))
	for _, p := range infos {
		items = append(items, map[string]any{
			"workspace_id": p.WorkspaceID, "repo_name": p.RepoName, "repo_path": p.RepoPath,
			"current_branch": nullable(p.CurrentBranch), "worktree_path": nullable(p.WorktreePath),
			"worktree_project_dir": nullable(p.WorktreeProjectDir), "canonical_project_dir": p.CanonicalProjectDir,
			"project_dir_state": p.ProjectDirState, "symlink_target": nullable(p.SymlinkTarget), "is_primary": p.IsPrimary,
		})
	}
	return map[string]any{"items": items}, nil
}
