package worktrees_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/contract"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/git/gittest"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/worktrees"
)

var ctx = context.Background()

type fixture struct {
	svc  *worktrees.Service
	db   *sql.DB
	root string // STACKBOARD_WORKTREES
	tmp  string
	home string
}

func setup(t *testing.T) fixture {
	t.Helper()
	home := gittest.Isolate(t)
	tmp := t.TempDir()
	// Inside a .stackboard/worktrees layout, so the destructive helpers' guard lets the orphan rm act.
	root := filepath.Join(tmp, ".stackboard", "worktrees")
	t.Setenv("STACKBOARD_WORKTREES", root)
	d, err := db.Open(filepath.Join(tmp, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	sp := filepath.Join(tmp, "settings.json")
	gittest.Write(t, sp, `{"branch_prefix":"me","worktree_gc":{"keep_days":3}}`)
	st, err := settings.Open(sp, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return fixture{&worktrees.Service{DB: d, Repos: &repos.Store{DB: d}, Settings: st}, d, root, tmp, home}
}

func (f fixture) exec(t *testing.T, q string, args ...any) int64 {
	t.Helper()
	res, err := f.db.Exec(q, args...)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func (f fixture) task(t *testing.T, key string) int64 {
	return f.exec(t, `INSERT INTO task (title, jira_key) VALUES ('t', ?)`, key)
}

func (f fixture) repo(t *testing.T, name string) (int64, string) {
	t.Helper()
	dir := gittest.Repo(t, f.tmp, name)
	gittest.WithOrigin(t, dir)
	r, err := f.svc.Repos.Add(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	return r.ID, dir
}

func (f fixture) row(t *testing.T, wsID int64) (path, branch sql.NullString, status string) {
	t.Helper()
	if err := f.db.QueryRow("SELECT worktree_path, branch_name, status FROM workspace WHERE id = ?", wsID).Scan(&path, &branch, &status); err != nil {
		t.Fatal(err)
	}
	return
}

func TestProvisionCreatesTheWorktreeAndLink(t *testing.T) {
	f := setup(t)
	repoID, repoDir := f.repo(t, "widgets")
	taskID := f.task(t, "SB-1")
	wsID, err := f.svc.Attach(taskID, repoID, true, "", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Provision(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(f.root, "sb-1", "widgets")
	path, branch, status := f.row(t, wsID)
	if path.String != want || branch.String != "me/sb-1" || status != "created" {
		t.Fatalf("row = %v %v %s", path, branch, status)
	}
	if git.CurrentBranch(want, "") != "me/sb-1" {
		t.Fatal("worktree not on the task branch")
	}
	link := git.InspectLink(repoDir, want)
	if link.State != git.LinkCorrect || !strings.HasPrefix(link.WorktreeProjectDir, f.home) {
		t.Fatalf("project-dir link: %+v", link)
	}

	// Status 'created' alone is never trusted: a vanished worktree is re-created.
	gittest.Git(t, repoDir, "worktree", "remove", "--force", want)
	if err := f.svc.Provision(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	if !git.WorktreeExists(want, "") {
		t.Fatal("a 'created' row whose worktree is gone must be re-provisioned")
	}
}

func TestProvisionNoWorktreeRunsInTheRoot(t *testing.T) {
	f := setup(t)
	repoID, repoDir := f.repo(t, "root")
	taskID := f.task(t, "SB-2")
	wsID, _ := f.svc.Attach(taskID, repoID, false, "", false, "")
	if err := f.svc.Provision(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	path, _, status := f.row(t, wsID)
	if path.Valid || status != "created" {
		t.Fatalf("row = %v %s", path, status)
	}
	_, _, cwd, ok, _ := f.svc.TaskCwd(taskID)
	if !ok || cwd != repoDir {
		t.Fatalf("TaskCwd = %q %v", cwd, ok)
	}
}

// worktree-branch-in-root: a root parked on the task branch gives it back on a clean tree; on a
// dirty one the workspace runs in the root (path NULL, branch kept, created) — never 'failed'.
func TestBranchCheckedOutInTheRoot(t *testing.T) {
	f := setup(t)
	repoID, repoDir := f.repo(t, "cfg")
	taskID := f.task(t, "ABC-1549")
	gittest.Git(t, repoDir, "checkout", "-q", "-b", "me/abc-1549")
	gittest.Write(t, filepath.Join(repoDir, "g"), "card work")
	gittest.Git(t, repoDir, "add", "-A")
	gittest.Git(t, repoDir, "commit", "-qm", "card work")
	wsID, _ := f.svc.Attach(taskID, repoID, true, "", false, "")
	if err := f.svc.Provision(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(f.root, "abc-1549", "cfg")
	if git.CurrentBranch(repoDir, "") != "main" || git.CurrentBranch(want, "") != "me/abc-1549" {
		t.Fatal("the root should be back on main and the worktree own the branch")
	}
	if _, err := os.Stat(filepath.Join(want, "g")); err != nil {
		t.Fatal("the worktree must carry the branch's commits")
	}

	// Dirty root: falls back to running in the root.
	taskID2 := f.task(t, "ABC-1550")
	gittest.Git(t, repoDir, "checkout", "-q", "-b", "me/abc-1550")
	gittest.Write(t, filepath.Join(repoDir, "README.md"), "the user's uncommitted edit")
	ws2, _ := f.svc.Attach(taskID2, repoID, true, "", false, "")
	if err := f.svc.Provision(ctx, taskID2); err != nil {
		t.Fatal(err)
	}
	path, branch, status := f.row(t, ws2)
	if path.Valid || branch.String != "me/abc-1550" || status != "created" {
		t.Fatalf("dirty root row = %v %v %s", path, branch, status)
	}
	if git.CurrentBranch(repoDir, "") != "me/abc-1550" {
		t.Fatal("a dirty root must not be switched")
	}
	// The fallback (use_worktree=1, no path) still resolves to the repo root.
	_, _, cwd, ok, _ := f.svc.TaskCwd(taskID2)
	if !ok || cwd != repoDir {
		t.Fatalf("TaskCwd = %q %v", cwd, ok)
	}
	_ = wsID
}

func TestProvisionFailureMarksFailed(t *testing.T) {
	f := setup(t)
	repoID, _ := f.repo(t, "bad")
	taskID := f.task(t, "SB-9")
	wsID := f.exec(t, `INSERT INTO workspace (task_id, repo_id, base_branch, status) VALUES (?, ?, 'no-such-base', 'pending')`, taskID, repoID)
	err := f.svc.Provision(ctx, taskID)
	if err == nil || !strings.Contains(err.Error(), "Command failed: git") {
		t.Fatalf("err = %v", err)
	}
	path, branch, status := f.row(t, wsID)
	if status != "failed" || branch.String != "me/sb-9" || path.String != filepath.Join(f.root, "sb-9", "bad") {
		t.Fatalf("row = %v %v %s", path, branch, status)
	}
}

func TestRealignFollowsARekey(t *testing.T) {
	f := setup(t)
	repoID, _ := f.repo(t, "rk")
	taskID := f.task(t, "SB-5")
	wsID, _ := f.svc.Attach(taskID, repoID, true, "", false, "")
	if err := f.svc.Provision(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RealignToKey(ctx, taskID, "ABC-77"); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE task SET jira_key = 'ABC-77' WHERE id = ?`, taskID)
	want := filepath.Join(f.root, "abc-77", "rk")
	path, branch, _ := f.row(t, wsID)
	if path.String != want || branch.String != "me/abc-77" || git.CurrentBranch(want, "") != "me/abc-77" {
		t.Fatalf("realigned row = %v %v", path, branch)
	}
	if err := f.svc.Provision(ctx, taskID); err != nil {
		t.Fatal(err)
	}
}

func TestDeprovisionAndDoneGC(t *testing.T) {
	f := setup(t)
	repoID, _ := f.repo(t, "gc")
	old := time.Now().Add(-10 * 24 * time.Hour).Unix()
	mk := func(key, column string, doneAt int64) (int64, int64) {
		id := f.task(t, key)
		ws, _ := f.svc.Attach(id, repoID, true, "", false, "")
		if err := f.svc.Provision(ctx, id); err != nil {
			t.Fatal(err)
		}
		f.exec(t, `UPDATE task SET column_id = ?, done_at = ? WHERE id = ?`, column, doneAt, id)
		return id, ws
	}
	_, reclaimed := mk("SB-10", "done", old)
	_, fresh := mk("SB-11", "done", time.Now().Unix())
	_, active := mk("SB-12", "in_progress", old)
	running, busy := mk("SB-13", "obsolete", old)
	f.exec(t, `INSERT INTO agent_run (task_id, status) VALUES (?, 'running')`, running)

	var logs []string
	if n := f.svc.GCDone(3, func(s string) { logs = append(logs, s) }); n != 1 {
		t.Fatalf("GCDone = %d, logs %v", n, logs)
	}
	for ws, want := range map[int64]string{reclaimed: "removed", fresh: "created", active: "created", busy: "created"} {
		if _, _, st := f.row(t, ws); st != want {
			t.Errorf("workspace %d = %s, want %s", ws, st, want)
		}
	}
	if git.WorktreeExists(filepath.Join(f.root, "sb-10", "gc"), "") {
		t.Fatal("the reclaimed worktree is still on disk")
	}
	if logs[0] != "1 finished task(s) past 3d; reclaiming 1 this pass" || logs[1] != "reclaimed SB-10" {
		t.Fatalf("logs = %q", logs)
	}
	if n := f.svc.GCDone(-1, nil); n != 0 {
		t.Fatal("keep_days < 0 disables")
	}
}

func TestOrphanGCSweepsOnlyWhatNoRowKeeps(t *testing.T) {
	f := setup(t)
	repoID, _ := f.repo(t, "orph")
	taskID := f.task(t, "SB-20")
	f.svc.Attach(taskID, repoID, true, "", false, "")
	if err := f.svc.Provision(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(f.root, "sb-dead", "orph")
	if err := os.MkdirAll(orphan, 0o777); err != nil {
		t.Fatal(err)
	}
	var logs []string
	if n := f.svc.GCOrphans(func(s string) { logs = append(logs, s) }); n != 1 {
		t.Fatalf("GCOrphans = %d %v", n, logs)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(f.root, "sb-dead")); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the orphan was not removed")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !git.WorktreeExists(filepath.Join(f.root, "sb-20", "orph"), "") {
		t.Fatal("a live workspace's worktree was swept")
	}
}

// worktrees-root, rewritten for Go: the local root is computed in exactly ONE place
// (internal/paths), so the harness's STACKBOARD_WORKTREES redirect cannot be missed by a copy.
func TestWorktreesRootHasOneComputationSite(t *testing.T) {
	internal := filepath.Join("..")
	var sites []string
	_ = filepath.WalkDir(internal, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), `".stackboard", "worktrees"`) || strings.Contains(string(b), `"worktrees")`) {
			sites = append(sites, filepath.ToSlash(p))
		}
		return nil
	})
	if len(sites) != 1 || sites[0] != "../paths/paths.go" {
		t.Fatalf("worktrees root computed at %v — import paths.Worktrees() instead", sites)
	}
	b, _ := os.ReadFile("../paths/paths.go")
	if !strings.Contains(string(b), `env("STACKBOARD_WORKTREES"`) {
		t.Fatal("the root must honour STACKBOARD_WORKTREES")
	}
}

func TestDirFallsBackToTheRepoRoot(t *testing.T) {
	p := "/wt"
	empty := ""
	for _, c := range []struct {
		use  bool
		path *string
		want string
	}{{true, &p, "/wt"}, {true, nil, "/repo"}, {true, &empty, "/repo"}, {false, &p, "/repo"}} {
		if got := worktrees.Dir(c.use, c.path, "/repo"); got != c.want {
			t.Errorf("Dir(%v, %v) = %q", c.use, c.path, got)
		}
	}
}

// pr-review-worktree, driven through POST /api/v2/workspaces exactly as the conformance file does.
func TestWorkspacesRoutesAndDetachedReviewer(t *testing.T) {
	f := setup(t)
	t.Setenv("STACKBOARD_VALIDATE_RESPONSES", "1")
	mux := http.NewServeMux()
	worktrees.Register(mux, f.svc)
	srv := httptest.NewServer(contract.Handler(mux))
	defer srv.Close()
	do := func(method, path, body string) (int, map[string]any) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("content-type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		if res.StatusCode == 500 {
			t.Fatalf("%s %s → 500 %s", method, path, b)
		}
		return res.StatusCode, out
	}

	repoID, repoDir := f.repo(t, "work")
	taskID := f.task(t, "SBPRWT1")
	body := func(useWorktree bool) string {
		b, _ := json.Marshal(map[string]any{"task_id": taskID, "repo_id": repoID, "use_worktree": useWorktree})
		return string(b)
	}
	code, ws := do("POST", "/api/v2/workspaces", body(false))
	if code != 200 || ws["is_primary"] != true || ws["status"] != "created" || ws["worktree_path"] != nil || ws["use_worktree"] != false {
		t.Fatalf("attach: %d %v", code, ws)
	}
	wsID := int64(ws["id"].(float64))

	// The reviewer's detached ref is set on the row directly (no wire field), as the test does.
	f.exec(t, `UPDATE workspace SET use_worktree = 1, detached_ref = 'pull/1/head' WHERE id = ?`, wsID)
	gittest.Git(t, repoDir, "checkout", "-q", "-b", "pr")
	gittest.Write(t, filepath.Join(repoDir, "feature.txt"), "v1\n")
	gittest.Git(t, repoDir, "add", "-A")
	gittest.Git(t, repoDir, "commit", "-qm", "pr")
	head := gittest.Git(t, repoDir, "rev-parse", "HEAD")
	gittest.Git(t, repoDir, "push", "-q", "-f", "origin", "pr:refs/pull/1/head")
	gittest.Git(t, repoDir, "checkout", "-q", "main")

	code, ws = do("POST", "/api/v2/workspaces", body(true))
	wt, _ := ws["worktree_path"].(string)
	if code != 200 || int64(ws["id"].(float64)) != wsID || wt == "" || ws["branch_name"] != nil {
		t.Fatalf("re-attach: %d %v", code, ws)
	}
	if gittest.Git(t, wt, "rev-parse", "HEAD") != head || git.CurrentBranch(wt, "") != "" {
		t.Fatal("not detached at the PR head")
	}
	if fi, err := os.Lstat(git.WorktreeProjectDir(wt)); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Fatal("the repo's auto-memory is not shared into the worktree")
	}

	if code, l := do("GET", "/api/v2/workspaces?task_id="+itoa(taskID), ""); code != 200 || len(l["items"].([]any)) != 1 {
		t.Fatalf("list: %d %v", code, l)
	}
	if code, _ := do("GET", "/api/v2/workspaces?task_id=99999", ""); code != 404 {
		t.Fatalf("unknown task filter: %d", code)
	}
	if code, _ := do("POST", "/api/v2/workspaces", `{"task_id":99999,"repo_id":1}`); code != 404 {
		t.Fatalf("unknown task: %d", code)
	}
	if code, _ := do("POST", "/api/v2/workspaces", `{"task_id":`+itoa(taskID)+`,"repo_id":99999}`); code != 404 {
		t.Fatalf("unknown repo: %d", code)
	}

	// A second repo, elected primary, demotes the first; detaching the primary re-elects.
	repo2, _ := f.repo(t, "second")
	_, ws2 := do("POST", "/api/v2/workspaces", `{"task_id":`+itoa(taskID)+`,"repo_id":`+itoa(repo2)+`,"use_worktree":false}`)
	ws2ID := int64(ws2["id"].(float64))
	if ws2["is_primary"] != false {
		t.Fatal("a second workspace is not elected primary")
	}
	if _, p := do("PATCH", "/api/v2/workspaces/"+itoa(ws2ID), `{"is_primary":true}`); p["is_primary"] != true {
		t.Fatalf("patch primary: %v", p)
	}
	if _, first := do("GET", "/api/v2/workspaces/"+itoa(wsID), ""); first["is_primary"] != false {
		t.Fatal("the incumbent was not demoted")
	}
	if code, d := do("DELETE", "/api/v2/workspaces/"+itoa(ws2ID), ""); code != 200 || d["deleted"] != true {
		t.Fatalf("detach: %d %v", code, d)
	}
	if _, first := do("GET", "/api/v2/workspaces/"+itoa(wsID), ""); first["is_primary"] != true {
		t.Fatal("detaching the primary must re-elect one")
	}

	// Archived tasks' workspaces are invisible (the board read), though the task itself exists.
	f.exec(t, `UPDATE task SET archived = 1 WHERE id = ?`, taskID)
	if code, l := do("GET", "/api/v2/workspaces?task_id="+itoa(taskID), ""); code != 200 || len(l["items"].([]any)) != 0 {
		t.Fatalf("archived list: %d %v", code, l)
	}
	if code, _ := do("GET", "/api/v2/workspaces/"+itoa(wsID), ""); code != 404 {
		t.Fatalf("archived item: %d", code)
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestTaskGitReads(t *testing.T) {
	f := setup(t)
	t.Setenv("STACKBOARD_VALIDATE_RESPONSES", "1")
	mux := http.NewServeMux()
	worktrees.Register(mux, f.svc)
	worktrees.RegisterTaskGit(mux, f.svc, nil)
	srv := httptest.NewServer(contract.Handler(mux))
	defer srv.Close()
	get := func(path string) (int, map[string]any) {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		if res.StatusCode == 500 {
			t.Fatalf("GET %s → 500 %s", path, b)
		}
		return res.StatusCode, out
	}

	repoID, repoDir := f.repo(t, "gitread")
	// The cut-point: one commit past main, pushed, so the worktree is cut from origin/cut.
	gittest.Git(t, repoDir, "checkout", "-q", "-b", "cut")
	gittest.Write(t, filepath.Join(repoDir, "cut.txt"), "cut\n")
	gittest.Git(t, repoDir, "add", "-A")
	gittest.Git(t, repoDir, "commit", "-qm", "cut")
	gittest.Git(t, repoDir, "push", "-q", "origin", "cut")
	gittest.Git(t, repoDir, "checkout", "-q", "main")
	taskID := f.task(t, "SBF8T1")
	if _, err := f.svc.Attach(taskID, repoID, true, "cut", false, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Provision(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(f.root, "sbf8t1", "gitread")
	gittest.Write(t, filepath.Join(wt, "agent.txt"), "agent\n")
	gittest.Git(t, wt, "add", "-A")
	gittest.Git(t, wt, "commit", "-qm", "agent")

	base := "/api/v2/tasks/" + itoa(taskID)
	_, files := get(base + "/files")
	if files["base"] != "main" || files["scope"] != "branch" || files["branch"] != "me/sbf8t1" {
		t.Fatalf("files = %v", files)
	}
	if mustJSON(files["files"]) != `["README.md","agent.txt","cut.txt"]` || len(files["changed"].([]any)) != 2 {
		t.Fatalf("the diff against the default base spans both commits: %v", files)
	}
	_, cut := get(base + "/files?base=cut")
	if cut["base"] != "cut" || len(cut["changed"].([]any)) != 1 {
		t.Fatalf("?base= is honoured: %v", cut)
	}
	_, d := get(base + "/diff?base=main&path=agent.txt")
	if want := gittest.Git(t, wt, "diff", "origin/main...HEAD", "--", "agent.txt"); strings.TrimSpace(d["diff"].(string)) != want || d["path"] != "agent.txt" {
		t.Fatalf("diff not byte-identical: %v", d)
	}
	gittest.Write(t, filepath.Join(wt, "loose.txt"), "x\n")
	_, working := get(base + "/files?scope=working")
	if !strings.Contains(mustJSON(working["changed"]), `"untracked"`) {
		t.Fatalf("working scope: %v", working)
	}
	if code, _ := get(base + "/files?scope=everything"); code != 400 {
		t.Fatalf("bad scope: %d", code)
	}
	orphan := f.task(t, "SB-ORPHAN")
	if code, _ := get("/api/v2/tasks/" + itoa(orphan) + "/files"); code != 404 {
		t.Fatalf("no workspace: %d", code)
	}
	if code, _ := get("/api/v2/tasks/abc/files"); code != 400 {
		t.Fatalf("bad id: %d", code)
	}
	_, paths := get(base + "/workspace-paths")
	p := paths["items"].([]any)[0].(map[string]any)
	if p["project_dir_state"] != "symlink_correct" || p["worktree_path"] != wt || p["current_branch"] != "me/sbf8t1" || p["symlink_target"] == nil {
		t.Fatalf("workspace-paths = %v", p)
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
