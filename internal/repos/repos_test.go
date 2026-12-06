package repos_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/contract"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/git/gittest"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// server serves the repo routes behind the wire contract, validating every 200 response.
func server(t *testing.T, s *repos.Store) *httptest.Server {
	t.Helper()
	t.Setenv("STACKBOARD_VALIDATE_RESPONSES", "1")
	mux := http.NewServeMux()
	repos.Register(mux, s, nil)
	srv := httptest.NewServer(contract.Handler(mux))
	t.Cleanup(srv.Close)
	return srv
}

func call(t *testing.T, srv *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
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
		t.Fatalf("%s %s → 500: %s", method, path, b)
	}
	return res.StatusCode, out
}

func TestRegistryRoutes(t *testing.T) {
	gittest.Isolate(t)
	s := &repos.Store{DB: openDB(t)}
	srv := server(t, s)
	tmp := t.TempDir()
	repo := gittest.Repo(t, tmp, "alpha")

	code, r := call(t, srv, "POST", "/api/v2/repos", `{"path":"`+repo+`"}`)
	if code != 200 || r["name"] != "alpha" || r["default_base"] != "main" || r["remote_url"] != nil || r["current_branch"] != "main" {
		t.Fatalf("register: %d %v", code, r)
	}
	if r["created_at"].(float64) < 1e12 {
		t.Fatal("created_at must be epoch ms")
	}
	id := int64(r["id"].(float64))
	if code, again := call(t, srv, "POST", "/api/v2/repos", `{"path":"`+repo+`/"}`); code != 200 || int64(again["id"].(float64)) != id {
		t.Fatalf("idempotent register: %d %v", code, again)
	}
	if code, _ := call(t, srv, "POST", "/api/v2/repos", `{"path":"`+tmp+`"}`); code != 400 {
		t.Fatalf("not a repo: %d", code)
	}
	if code, e := call(t, srv, "POST", "/api/v2/repos", `{}`); code != 400 || !strings.Contains(mustJSON(e), `"path":"path"`) {
		t.Fatalf("body validation: %d %v", code, e)
	}
	if code, _ := call(t, srv, "GET", "/api/v2/repos/abc", ""); code != 400 {
		t.Fatalf("bad id: %d", code)
	}
	if code, _ := call(t, srv, "GET", "/api/v2/repos/99999", ""); code != 404 {
		t.Fatalf("unknown id: %d", code)
	}

	// PATCH is partial; an explicit null clears; a malformed colour is refused, never a silent clear.
	path := "/api/v2/repos/" + itoa(id)
	if _, r := call(t, srv, "PATCH", path, `{"color":"#6aa9ff","ci_ignore_checks":[" Lint ",""]}`); r["color"] != "#6aa9ff" || mustJSON(r["ci_ignore_checks"]) != `["Lint"]` {
		t.Fatalf("patch: %v", r)
	}
	if _, r := call(t, srv, "PATCH", path, `{"ci_ignore_checks":[]}`); r["color"] != "#6aa9ff" {
		t.Fatalf("absent colour must be untouched: %v", r)
	}
	if code, _ := call(t, srv, "PATCH", path, `{"color":"blurple"}`); code != 400 {
		t.Fatalf("malformed colour: %d", code)
	}
	if _, r := call(t, srv, "PATCH", path, `{"color":null}`); r["color"] != nil {
		t.Fatalf("null clears: %v", r)
	}

	if _, b := call(t, srv, "GET", path+"/branches", ""); mustJSON(b["items"]) != `["main"]` || b["current_branch"] != "main" {
		t.Fatalf("branches: %v", b)
	}

	// Scan: a missing dir is named; an empty one is an empty 200; a found repo already registered is skipped.
	if code, e := call(t, srv, "POST", "/api/v2/repos/scan", `{"parent_dir":"`+filepath.Join(tmp, "nope")+`"}`); code != 400 ||
		!strings.Contains(e["error"].(map[string]any)["message"].(string), "does not exist") {
		t.Fatalf("scan missing: %d %v", code, e)
	}
	gittest.Repo(t, filepath.Join(tmp, "nest", "deep"), "beta")
	if err := os.MkdirAll(filepath.Join(tmp, "nest", "node_modules", "gamma", ".git"), 0o777); err != nil {
		t.Fatal(err)
	}
	_, sc := call(t, srv, "POST", "/api/v2/repos/scan", `{"parent_dir":"`+tmp+`"}`)
	if len(sc["added"].([]any)) != 1 || mustJSON(sc["skipped"]) != `["`+repo+`"]` {
		t.Fatalf("scan: %v", sc)
	}

	// Delete is refused while a workspace references the repo (FK RESTRICT), then allowed.
	if _, err := s.DB.Exec(`INSERT INTO task (title, jira_key) VALUES ('t', 'SB-1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO workspace (task_id, repo_id) VALUES (1, ?)`, id); err != nil {
		t.Fatal(err)
	}
	if code, _ := call(t, srv, "DELETE", path, ""); code != 409 {
		t.Fatalf("delete with workspace: %d", code)
	}
	if _, err := s.DB.Exec(`DELETE FROM workspace`); err != nil {
		t.Fatal(err)
	}
	if code, r := call(t, srv, "DELETE", path, ""); code != 200 || r["deleted"] != true {
		t.Fatalf("delete: %d %v", code, r)
	}
	if code, _ := call(t, srv, "DELETE", path, ""); code != 404 {
		t.Fatalf("second delete: %d", code)
	}
}

// The conformance fixture's shape: the local dir is old-name, the remote (a bare repo on disk) says
// integrations-fixture. Offline; the URL is the authority for a non-GitHub remote.
func TestSyncFollowsTheRemoteName(t *testing.T) {
	home := gittest.Isolate(t)
	t.Setenv("STACKBOARD_WORKTREES", filepath.Join(t.TempDir(), "wts"))
	s := &repos.Store{DB: openDB(t)}
	root := t.TempDir()
	src := gittest.Repo(t, root, "src")
	gittest.Git(t, src, "branch", "-m", "fixture-base")
	bare := filepath.Join(root, "integrations-fixture.git")
	gittest.Git(t, root, "init", "-q", "--bare", "-b", "fixture-base", bare)
	gittest.Git(t, src, "remote", "add", "origin", bare)
	gittest.Git(t, src, "push", "-q", "origin", "fixture-base")
	clone := filepath.Join(root, "old-name")
	gittest.Git(t, root, "clone", "-q", bare, clone)
	canonOld := filepath.Join(home, ".claude", "projects", git.EncodeCwd(clone))
	if err := os.MkdirAll(canonOld, 0o777); err != nil {
		t.Fatal(err)
	}

	r, err := s.Add(clone, "")
	if err != nil {
		t.Fatal(err)
	}
	// A task worktree of the repo follows the rename.
	if _, err := s.DB.Exec(`INSERT INTO task (title, jira_key) VALUES ('t', 'SB-4')`); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(os.Getenv("STACKBOARD_WORKTREES"), "sb-4", "old-name")
	gittest.Git(t, clone, "worktree", "add", "-q", "-b", "me/sb-4", wt)
	if _, err := s.DB.Exec(`INSERT INTO workspace (task_id, repo_id, worktree_path, branch_name, status) VALUES (1, ?, ?, 'me/sb-4', 'created')`, r.ID, wt); err != nil {
		t.Fatal(err)
	}

	res, err := s.Sync(r.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "integrations-fixture")
	if !res.Renamed || res.PreviousPath != clone || res.Repo.Path != want || res.Repo.Name != "integrations-fixture" ||
		res.Branch != "fixture-base" || len(res.Warnings) != 0 {
		t.Fatalf("sync: %+v", res)
	}
	movedTo := filepath.Join(os.Getenv("STACKBOARD_WORKTREES"), "sb-4", "integrations-fixture")
	if len(res.MovedWorktrees) != 1 || res.MovedWorktrees[0] != movedTo {
		t.Fatalf("moved: %v", res.MovedWorktrees)
	}
	if _, err := os.Stat(filepath.Join(movedTo, ".git")); err != nil {
		t.Fatal("the worktree did not move")
	}
	if _, err := os.Stat(canonOld); err == nil {
		t.Fatal("the canonical project dir stayed on the old name")
	}
	var stored string
	_ = s.DB.QueryRow("SELECT worktree_path FROM workspace").Scan(&stored)
	if stored != movedTo {
		t.Fatalf("workspace path = %s", stored)
	}

	again, err := s.Sync(r.ID, nil)
	if err != nil || again.Renamed || again.PreviousPath != want {
		t.Fatalf("second sync: %+v %v", again, err)
	}
	// An origin re-pointed by hand (same name, new owner) is adopted as the cached remote_url.
	moved := filepath.Join(root, "moved", "integrations-fixture.git")
	if err := exec.Command("git", "clone", "-q", "--bare", bare, moved).Run(); err != nil {
		t.Fatal(err)
	}
	gittest.Git(t, want, "remote", "set-url", "origin", moved)
	third, err := s.Sync(r.ID, nil)
	if err != nil || third.Renamed || third.Repo.RemoteURL == nil || *third.Repo.RemoteURL != moved {
		t.Fatalf("third sync: %+v %v", third, err)
	}
}

func TestPresetsRepoRegistry(t *testing.T) {
	gittest.Isolate(t)
	s := &repos.Store{DB: openDB(t)}
	repo := gittest.Repo(t, t.TempDir(), "tinted")
	got, err := s.AddTinted(repo, "#123456")
	if err != nil {
		t.Fatal(err)
	}
	if r := got.(repos.Repo); r.Color == nil || *r.Color != "#123456" {
		t.Fatalf("AddTinted: %+v", r)
	}
	ids, err := s.Identities()
	if err != nil || len(ids) != 1 || ids[0].Path != repo || *ids[0].Color != "#123456" {
		t.Fatalf("Identities: %+v %v", ids, err)
	}
}

func TestPruneMissingKeepsReferencedRepos(t *testing.T) {
	gittest.Isolate(t)
	s := &repos.Store{DB: openDB(t)}
	tmp := t.TempDir()
	a, _ := s.Add(gittest.Repo(t, tmp, "a"), "")
	b, _ := s.Add(gittest.Repo(t, tmp, "b"), "")
	if _, err := s.DB.Exec(`INSERT INTO task (title, jira_key) VALUES ('t', 'SB-1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO workspace (task_id, repo_id) VALUES (1, ?)`, b.ID); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(a.Path)
	os.RemoveAll(b.Path)
	removed, err := s.PruneMissing()
	if err != nil || mustJSON(removed) != `["a"]` {
		t.Fatalf("PruneMissing = %v %v", removed, err)
	}
	if ok, err := s.Delete(b.ID); !errors.Is(err, repos.ErrInUse) || ok {
		t.Fatalf("Delete referenced = %v %v", ok, err)
	}
}

func TestOwnerRepoAndIgnoreChecks(t *testing.T) {
	for in, want := range map[string]string{
		"git@github.com:Acme/Widgets.git": "acme/widgets",
		"https://github.com/Acme/Widgets": "acme/widgets",
		"https://gitlab.com/acme/widgets": "",
		"":                                "",
	} {
		if got := repos.OwnerRepoFromRemote(in); got != want {
			t.Errorf("OwnerRepoFromRemote(%q) = %q", in, got)
		}
	}
	s := &repos.Store{DB: openDB(t)}
	if _, err := s.DB.Exec(`INSERT INTO repo (name, path, remote_url, ci_ignore_checks) VALUES
	  ('w', '/w', 'git@github.com:Acme/Widgets.git', '["Title Lint", 3, " "]'), ('x', '/x', NULL, '["a"]')`); err != nil {
		t.Fatal(err)
	}
	m, err := s.CIIgnoreChecksBySlug()
	if err != nil || len(m) != 1 || !m["acme/widgets"]["title lint"] {
		t.Fatalf("CIIgnoreChecksBySlug = %v %v", m, err)
	}
}

func TestJSInt(t *testing.T) {
	for in, want := range map[string]int64{"12": 12, " 7 ": 7, "1e2": 100, "0x1A": 26, "3.0": 3, "": 0} {
		if n, ok := repos.JSInt(in); !ok || n != want {
			t.Errorf("JSInt(%q) = %d %v", in, n, ok)
		}
	}
	for _, in := range []string{"abc", "1.5", "inf", "Infinity", "12abc", "1_000"} {
		if _, ok := repos.JSInt(in); ok {
			t.Errorf("JSInt(%q) should fail", in)
		}
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
func itoa(n int64) string   { b, _ := json.Marshal(n); return string(b) }
