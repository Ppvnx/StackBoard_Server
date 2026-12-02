//go:build conformance

package apiv2

// The repos / folders / workspaces group (M0-F9, D7 + D14).
//
// A 200 here is never just "the route answered": the host validated the real payload against its
// declared schema before shipping it, and a mismatch would have been a 500. That is what satisfies
// D14's "one assertion per v2 endpoint that its live response validates against its declared schema"
// — the checks below then go further and pin what the payload actually says.
//
// Determinism: the repo fixture is a `git init` in a temp dir with one empty commit on a branch called
// neither `main` nor `master`, so `default_base` resolves to the same fallback whatever the runner's
// `init.defaultBranch` is, and the branch list is exactly one known name. No network, no `gh`.
//
// Worktrees: every workspace this file creates is `use_worktree: false`, which is a workspace running
// in the repo root — provisioning materialises nothing on disk.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// reposPresentation is the presentation check's pattern, applied to LIVE payload keys.
var reposPresentation = regexp.MustCompile(`(?i)display|formatted|_html|_text`)

// reposMsFloor is epoch ms for 2001-09-09. Anything below it is a seconds value in disguise.
const reposMsFloor = 1_000_000_000_000

// reposError asserts the v2 error shape, and that it carries the code we expect.
func reposError(t *testing.T, r Res, code string) {
	t.Helper()
	Eq(t, r.JSON.Get("error", "code"), code, fmt.Sprintf("expected %s, got %d: %.300s", code, r.Status, r.Text))
	Eq(t, r.JSON.Get("error", "message").Type(), "string")
}

func reposNoPresentationKeys(t *testing.T, obj V) {
	t.Helper()
	bad := A{}
	for _, k := range obj.Keys() {
		if reposPresentation.MatchString(k) {
			bad = append(bad, k)
		}
	}
	Eq(t, bad, A{}, "presentation-shaped key(s) on a live v2 payload")
}

func reposTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// reposMakeFixtureRepo is a throwaway git repo: one empty commit on a branch that is not main/master.
func reposMakeFixtureRepo(t *testing.T) string {
	t.Helper()
	dir := reposTempDir(t, "sb-v2-repo-")
	Git(t, dir, "init", "-q", "-b", "fixture-base")
	Git(t, dir, "commit", "-q", "--allow-empty", "-m", "fixture")
	return dir
}

// reposMakeRenamedRemoteRepo is a checkout whose ORIGIN is a bare repo under a different name — the
// shape "Sync with Remote" exists for, minus GitHub: the local directory is `old-name`, the remote
// says `<name>`. Offline and deterministic; the `gh` path (which is what follows a GitHub rename
// redirect) is unreachable for a file:// remote and falls back to the URL, which is the same answer.
func reposMakeRenamedRemoteRepo(t *testing.T, name string) (root, clone, expected string) {
	t.Helper()
	root = reposTempDir(t, "sb-v2-rename-")
	bare := filepath.Join(root, name+".git")
	source := reposMakeFixtureRepo(t)
	Git(t, root, "init", "-q", "--bare", "-b", "fixture-base", bare)
	Git(t, source, "remote", "add", "origin", bare)
	Git(t, source, "push", "-q", "origin", "fixture-base")
	_ = os.RemoveAll(source)
	clone = filepath.Join(root, "old-name")
	Git(t, root, "clone", "-q", bare, clone)
	return root, clone, filepath.Join(root, name)
}

func reposExists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestRepos(t *testing.T) {
	fixtureDir := reposMakeFixtureRepo(t)
	// The repo registered from fixtureDir — created in the first POST test.
	var repoID int64
	t.Cleanup(func() {
		// Drop the registration BEFORE the directory, so no row is ever left pointing at a path that
		// no longer exists for another test to trip on.
		if repoID != 0 {
			Do(t, "DELETE", fmt.Sprintf("/api/v2/repos/%d", repoID), nil)
		}
		_ = os.RemoveAll(fixtureDir)
	})

	// ── repos ──

	t.Run("GET /api/v2/repos", func(t *testing.T) {
		t.Run("lists every configured repo as domain fields", func(t *testing.T) {
			seeded := SeedRepo(t, "")
			res := Do(t, "GET", "/api/v2/repos", nil)
			Status(t, res, 200)
			Eq(t, res.JSON.Get("items").Type(), "array", "a bounded collection is { items: [...] }")

			repo := res.JSON.Get("items").ByID(seeded.Get("id"))
			True(t, !repo.Null(), "the seeded repo %v should be listed", seeded.Get("id"))
			Eq(t, repo.Keys(), A{
				"ci_ignore_checks", "color", "created_at", "current_branch", "default_base",
				"id", "name", "path", "remote_url", "ssh_host",
			}, "zod strips what a schema does not declare, so this is the whole surface")
			True(t, repo.Get("default_base").Len() > 0, "default_base is the D7 acceptance field")
			Eq(t, repo.Get("ci_ignore_checks").Type(), "array")
			reposNoPresentationKeys(t, repo)
		})

		t.Run("returns created_at in epoch MILLISECONDS, not the row's seconds", func(t *testing.T) {
			// repo.created_at defaults to SQLite's unixepoch() — seconds. Shipping it raw would
			// validate against `epochMs` happily and read as 1970 in Dart.
			for _, repo := range Get(t, "/api/v2/repos").Get("items").Arr() {
				True(t, repo.Get("created_at").Num() > reposMsFloor,
					"%s.created_at is %v — that is seconds, not milliseconds", repo.Get("name").Str(), repo.Get("created_at"))
			}
		})

		t.Run("is the only repo collection — the legacy route is retired", func(t *testing.T) {
			Eq(t, Do(t, "GET", "/api/repos", nil).Status, 404, "M1-F22 deleted app/api/repos/route.ts")
		})
	})

	t.Run("POST /api/v2/repos", func(t *testing.T) {
		t.Run("registers a checkout and returns it", func(t *testing.T) {
			res := Do(t, "POST", "/api/v2/repos", J{"path": fixtureDir})
			Status(t, res, 200)
			repoID = res.JSON.Get("id").Int()

			// The path is resolved, not realpath'd, so a macOS /var/folders symlink stays exactly as
			// it was handed in.
			abs, _ := filepath.Abs(fixtureDir)
			Eq(t, res.JSON.Get("path"), abs)
			Eq(t, res.JSON.Get("name"), filepath.Base(fixtureDir))
			// Neither `main` nor `master` exists in the fixture, so detection falls through to its
			// fixed default — the same answer on every runner.
			Eq(t, res.JSON.Get("default_base"), "main")
			Eq(t, res.JSON.Get("remote_url"), nil, "the fixture has no origin")
			Eq(t, res.JSON.Get("ssh_host"), nil)
			Eq(t, res.JSON.Get("ci_ignore_checks"), A{})
			True(t, res.JSON.Get("created_at").Num() > reposMsFloor)
		})

		t.Run("is idempotent on the same path", func(t *testing.T) {
			res := Do(t, "POST", "/api/v2/repos", J{"path": fixtureDir})
			Status(t, res, 200)
			Eq(t, res.JSON.Get("id"), repoID, "re-registering returns the existing repo, not a second one")
		})

		t.Run("rejects a path that is not a git repo", func(t *testing.T) {
			notARepo := reposTempDir(t, "sb-v2-notrepo-")
			defer os.RemoveAll(notARepo)
			res := Do(t, "POST", "/api/v2/repos", J{"path": notARepo})
			Status(t, res, 400)
			reposError(t, res, "invalid_request")
		})

		t.Run("validates the request body the way it validates responses", func(t *testing.T) {
			res := Do(t, "POST", "/api/v2/repos", J{})
			Status(t, res, 400)
			reposError(t, res, "invalid_request")
			True(t, res.JSON.Get("error", "details").Some(func(d V) bool { return d.Get("path").Str() == "path" }),
				"zod issues should name the failing path: "+res.JSON.Get("error", "details").String())
		})
	})

	t.Run("GET /api/v2/repos/{id}", func(t *testing.T) {
		t.Run("returns one repo", func(t *testing.T) {
			res := Do(t, "GET", fmt.Sprintf("/api/v2/repos/%d", repoID), nil)
			Status(t, res, 200)
			Eq(t, res.JSON.Get("id"), repoID)
		})

		t.Run("404s an id that is not registered", func(t *testing.T) {
			res := Do(t, "GET", "/api/v2/repos/99999999", nil)
			Status(t, res, 404)
			reposError(t, res, "not_found")
		})

		t.Run("400s a non-numeric id instead of blowing up on the bind", func(t *testing.T) {
			res := Do(t, "GET", "/api/v2/repos/not-a-number", nil)
			Status(t, res, 400)
			reposError(t, res, "invalid_request")
		})
	})

	t.Run("POST /api/v2/repos/scan", func(t *testing.T) {
		// The walk swallows a missing directory, so without this a fresh Mac with no ~/dev answered
		// "Added 0, skipped 0." and looked like it had no repos.
		t.Run("names a parent directory that does not exist instead of answering empty", func(t *testing.T) {
			missing := filepath.Join(os.TempDir(), fmt.Sprintf("sb-v2-no-such-dir-%d-%d", os.Getpid(), time.Now().UnixMilli()))
			res := Do(t, "POST", "/api/v2/repos/scan", J{"parent_dir": missing})
			Status(t, res, 400)
			reposError(t, res, "invalid_request")
			Match(t, res.JSON.Get("error", "message").Str(), `does not exist`)
		})

		t.Run("still answers an empty 200 for a directory with no repos", func(t *testing.T) {
			empty := reposTempDir(t, "sb-v2-scan-empty-")
			defer os.RemoveAll(empty)
			res := Do(t, "POST", "/api/v2/repos/scan", J{"parent_dir": empty})
			Status(t, res, 200)
			Eq(t, res.JSON, J{"added": A{}, "skipped": A{}})
		})
	})

	t.Run("PATCH /api/v2/repos/{id}", func(t *testing.T) {
		t.Run("sets the colour and the CI blacklist", func(t *testing.T) {
			res := Do(t, "PATCH", fmt.Sprintf("/api/v2/repos/%d", repoID), J{"color": "#6aa9ff", "ci_ignore_checks": A{"Jira Ticket Validate"}})
			Status(t, res, 200)
			Eq(t, res.JSON.Get("color"), "#6aa9ff")
			Eq(t, res.JSON.Get("ci_ignore_checks"), A{"Jira Ticket Validate"})
		})

		t.Run("is partial — an absent key is left alone", func(t *testing.T) {
			// The behaviour v2 deliberately does NOT inherit: the legacy route cleared `color`
			// whenever the body had no valid hex string, so this exact request wiped the tint there.
			res := Do(t, "PATCH", fmt.Sprintf("/api/v2/repos/%d", repoID), J{"ci_ignore_checks": A{}})
			Status(t, res, 200)
			Eq(t, res.JSON.Get("ci_ignore_checks"), A{})
			Eq(t, res.JSON.Get("color"), "#6aa9ff", "editing the blacklist must not clear the colour")
		})

		t.Run("clears the colour on an explicit null", func(t *testing.T) {
			res := Do(t, "PATCH", fmt.Sprintf("/api/v2/repos/%d", repoID), J{"color": nil})
			Status(t, res, 200)
			Eq(t, res.JSON.Get("color"), nil)
		})

		t.Run("rejects a malformed colour rather than silently clearing it", func(t *testing.T) {
			res := Do(t, "PATCH", fmt.Sprintf("/api/v2/repos/%d", repoID), J{"color": "blurple"})
			Status(t, res, 400)
			reposError(t, res, "invalid_request")
		})
	})

	t.Run("GET /api/v2/repos/{id}/branches", func(t *testing.T) {
		t.Run("returns that repo's branches and its current one", func(t *testing.T) {
			res := Do(t, "GET", fmt.Sprintf("/api/v2/repos/%d/branches", repoID), nil)
			Status(t, res, 200)
			Eq(t, res.JSON.Get("items"), A{"fixture-base"})
			Eq(t, res.JSON.Get("current_branch"), "fixture-base")
		})

		t.Run("404s a repo that is not registered", func(t *testing.T) {
			res := Do(t, "GET", "/api/v2/repos/99999999/branches", nil)
			Status(t, res, 404)
			reposError(t, res, "not_found")
		})
	})

	t.Run("POST /api/v2/repos/{id}/sync", func(t *testing.T) {
		t.Run("renames the checkout to what the remote calls it, and fast-forwards", func(t *testing.T) {
			root, clone, expected := reposMakeRenamedRemoteRepo(t, "integrations-fixture")
			var id int64
			defer func() {
				if id != 0 {
					Do(t, "DELETE", fmt.Sprintf("/api/v2/repos/%d", id), nil)
				}
				_ = os.RemoveAll(root)
			}()
			registered := Do(t, "POST", "/api/v2/repos", J{"path": clone})
			Status(t, registered, 200)
			id = registered.JSON.Get("id").Int()
			Eq(t, registered.JSON.Get("name"), "old-name")

			res := Do(t, "POST", fmt.Sprintf("/api/v2/repos/%d/sync", id), nil)
			Status(t, res, 200)
			Eq(t, res.JSON.Get("renamed"), true, "the remote names it something else")
			Eq(t, res.JSON.Get("previous_path"), clone)
			Eq(t, res.JSON.Get("repo", "path"), expected)
			Eq(t, res.JSON.Get("repo", "name"), "integrations-fixture")
			Eq(t, res.JSON.Get("branch"), "fixture-base", "the remote's HEAD, not a guess")
			Eq(t, res.JSON.Get("warnings"), A{}, "nothing should have been skipped")
			True(t, reposExists(filepath.Join(expected, ".git")), "the directory moved")
			True(t, !reposExists(clone), "and nothing is left at the old name")

			// Idempotent: the second sync has nothing to rename and says so.
			again := Do(t, "POST", fmt.Sprintf("/api/v2/repos/%d/sync", id), nil)
			Status(t, again, 200)
			Eq(t, again.JSON.Get("renamed"), false)
			Eq(t, again.JSON.Get("previous_path"), expected)

			// An origin re-pointed by hand — the repo moved owners, same name — is adopted too: the
			// cached remote_url picks a session's gh account.
			moved := filepath.Join(root, "moved", "integrations-fixture.git")
			if err := os.Mkdir(filepath.Dir(moved), 0o755); err != nil {
				t.Fatal(err)
			}
			Git(t, root, "clone", "-q", "--bare", filepath.Join(root, "integrations-fixture.git"), moved)
			Git(t, expected, "remote", "set-url", "origin", moved)
			third := Do(t, "POST", fmt.Sprintf("/api/v2/repos/%d/sync", id), nil)
			Status(t, third, 200)
			Eq(t, third.JSON.Get("renamed"), false, "same name, nothing to move")
			Eq(t, third.JSON.Get("repo", "remote_url"), moved, "the new origin is the cached one now")
		})

		t.Run("is a 404 for a repo that is not registered", func(t *testing.T) {
			reposError(t, Do(t, "POST", "/api/v2/repos/999999/sync", nil), "not_found")
		})
	})

	// ── folders ──

	t.Run("folders round-trip", func(t *testing.T) {
		var folderID int64

		t.Run("creates one", func(t *testing.T) {
			res := Do(t, "POST", "/api/v2/folders", J{"name": "  M0-F9 fixture  ", "color": "var(--color-accent)"})
			Status(t, res, 200)
			folderID = res.JSON.Get("id").Int()
			Eq(t, res.JSON.Get("name"), "M0-F9 fixture", "the body schema trims")
			Eq(t, res.JSON.Get("color"), "var(--color-accent)")
			Eq(t, res.JSON.Get("position").Type(), "number")
			True(t, res.JSON.Get("created_at").Num() > reposMsFloor, "folder.created_at is seconds in the row too")
			reposNoPresentationKeys(t, res.JSON)
		})

		t.Run("reads it back, in the collection and on its own", func(t *testing.T) {
			list := Do(t, "GET", "/api/v2/folders", nil)
			Status(t, list, 200)
			True(t, !list.JSON.Get("items").ByID(folderID).Null(), "the new folder should be in the collection")

			one := Do(t, "GET", fmt.Sprintf("/api/v2/folders/%d", folderID), nil)
			Status(t, one, 200)
			Eq(t, one.JSON.Keys(), A{"color", "created_at", "id", "name", "position"})
		})

		t.Run("updates it", func(t *testing.T) {
			res := Do(t, "PATCH", fmt.Sprintf("/api/v2/folders/%d", folderID), J{"name": "M0-F9 renamed", "position": 42})
			Status(t, res, 200)
			Eq(t, res.JSON.Get("name"), "M0-F9 renamed")
			Eq(t, res.JSON.Get("position"), 42)
			Eq(t, res.JSON.Get("color"), "var(--color-accent)", "PATCH is partial")
		})

		t.Run("deletes it", func(t *testing.T) {
			res := Do(t, "DELETE", fmt.Sprintf("/api/v2/folders/%d", folderID), nil)
			Status(t, res, 200)
			Eq(t, res.JSON, J{"deleted": true})

			gone := Do(t, "GET", fmt.Sprintf("/api/v2/folders/%d", folderID), nil)
			Status(t, gone, 404)
			reposError(t, gone, "not_found")
		})

		t.Run("404s a second delete", func(t *testing.T) {
			res := Do(t, "DELETE", fmt.Sprintf("/api/v2/folders/%d", folderID), nil)
			Status(t, res, 404)
			reposError(t, res, "not_found")
		})

		t.Run("rejects a blank name", func(t *testing.T) {
			res := Do(t, "POST", "/api/v2/folders", J{"name": "   ", "color": "#fff"})
			Status(t, res, 400)
			reposError(t, res, "invalid_request")
		})

		t.Run("is the only folder collection — the legacy route is retired", func(t *testing.T) {
			Eq(t, Do(t, "GET", "/api/folders", nil).Status, 404, "M1-F22 deleted app/api/folders/route.ts")
		})
	})

	// ── workspaces ──

	t.Run("workspaces", func(t *testing.T) {
		seededRepoID := SeedRepo(t, "").Get("id").Int()
		// No repos at creation — attaching one through v2 is what is under test.
		taskID := SeedTask(t, "M0-F9 workspace fixture").Get("id").Int()
		var workspaceID int64

		t.Run("attaches a repo to a task", func(t *testing.T) {
			res := Do(t, "POST", "/api/v2/workspaces", J{"task_id": taskID, "repo_id": seededRepoID, "use_worktree": false})
			Status(t, res, 200)
			workspaceID = res.JSON.Get("id").Int()

			Eq(t, res.JSON.Keys(), A{
				"base_branch", "branch_name", "id", "is_primary", "repo_id", "repo_name",
				"repo_ssh_host", "status", "task_id", "use_worktree", "worktree_path",
			})
			Eq(t, res.JSON.Get("task_id"), taskID)
			Eq(t, res.JSON.Get("repo_id"), seededRepoID)
			Eq(t, res.JSON.Get("is_primary"), true, "the first workspace on a task is elected primary")
			Eq(t, res.JSON.Get("use_worktree"), false, "SQLite 0/1 is normalised to a real boolean")
			Eq(t, res.JSON.Get("status"), "created", "provisioning runs on attach; a repo-root workspace needs no worktree")
			Eq(t, res.JSON.Get("worktree_path"), nil)
			reposNoPresentationKeys(t, res.JSON)
		})

		t.Run("shows up on the task the whole UI renders from", func(t *testing.T) {
			// The acceptance criterion: a v2 write lands in the same model every screen renders
			// from, not in a parallel one.
			ws := Get(t, fmt.Sprintf("/api/v2/tasks/%d", taskID)).Get("workspaces").ByID(workspaceID)
			True(t, !ws.Null(), "workspace %d should be visible on the task read", workspaceID)
			Eq(t, ws.Get("repo_id"), seededRepoID)
			Eq(t, ws.Get("is_primary"), true, "the wire normalises SQLite's 0/1 to a boolean")
		})

		t.Run("is idempotent — re-attaching the same repo returns the same workspace", func(t *testing.T) {
			res := Do(t, "POST", "/api/v2/workspaces", J{"task_id": taskID, "repo_id": seededRepoID, "use_worktree": false})
			Status(t, res, 200)
			Eq(t, res.JSON.Get("id"), workspaceID)
		})

		t.Run("lists workspaces, and filters by task", func(t *testing.T) {
			all := Do(t, "GET", "/api/v2/workspaces", nil)
			Status(t, all, 200)
			True(t, !all.JSON.Get("items").ByID(workspaceID).Null())

			scoped := Do(t, "GET", fmt.Sprintf("/api/v2/workspaces?task_id=%d", taskID), nil)
			Status(t, scoped, 200)
			True(t, scoped.JSON.Get("items").Len() > 0)
			True(t, !scoped.JSON.Get("items").Some(func(w V) bool { return !w.Get("task_id").Is(taskID) }),
				"?task_id= must not leak another task's workspaces")
		})

		t.Run("reads one on its own", func(t *testing.T) {
			res := Do(t, "GET", fmt.Sprintf("/api/v2/workspaces/%d", workspaceID), nil)
			Status(t, res, 200)
			Eq(t, res.JSON.Get("id"), workspaceID)
			True(t, res.JSON.Get("repo_name").Len() > 0)
		})

		t.Run("404s an unknown task, repo or workspace", func(t *testing.T) {
			badTask := Do(t, "POST", "/api/v2/workspaces", J{"task_id": 99999999, "repo_id": seededRepoID})
			Status(t, badTask, 404)
			reposError(t, badTask, "not_found")

			badRepo := Do(t, "POST", "/api/v2/workspaces", J{"task_id": taskID, "repo_id": 99999999})
			Status(t, badRepo, 404)
			reposError(t, badRepo, "not_found")

			badWs := Do(t, "GET", "/api/v2/workspaces/99999999", nil)
			Status(t, badWs, 404)
			reposError(t, badWs, "not_found")

			Eq(t, Do(t, "GET", "/api/v2/workspaces?task_id=99999999", nil).Status, 404,
				"a filter naming a task that does not exist is a 404")
		})

		t.Run("refuses to deregister a repo that still has a workspace attached", func(t *testing.T) {
			// workspace.repo_id is ON DELETE RESTRICT — a 409, not a 500.
			res := Do(t, "DELETE", fmt.Sprintf("/api/v2/repos/%d", seededRepoID), nil)
			Status(t, res, 409)
			reposError(t, res, "conflict")

			Eq(t, Do(t, "GET", fmt.Sprintf("/api/v2/repos/%d", seededRepoID), nil).Status, 200,
				"the failed delete must not have removed the repo")
		})

		t.Run("detaches, and the detach is visible on the task too", func(t *testing.T) {
			res := Do(t, "DELETE", fmt.Sprintf("/api/v2/workspaces/%d", workspaceID), nil)
			Status(t, res, 200)
			Eq(t, res.JSON, J{"deleted": true})

			Eq(t, Do(t, "GET", fmt.Sprintf("/api/v2/workspaces/%d", workspaceID), nil).Status, 404)

			task := Get(t, fmt.Sprintf("/api/v2/tasks/%d", taskID))
			True(t, task.Get("workspaces").ByID(workspaceID).Null(), "the task read should no longer carry the detached workspace")
		})
	})

	// ── the phase-wide promise ──

	t.Run("deregisters a repo once nothing references it", func(t *testing.T) {
		// Done last: it is also the DELETE /api/v2/repos/{id} happy path, and it leaves the fixture
		// repo unregistered for the test's own teardown.
		res := Do(t, "DELETE", fmt.Sprintf("/api/v2/repos/%d", repoID), nil)
		Status(t, res, 200)
		Eq(t, res.JSON, J{"deleted": true})

		Eq(t, Do(t, "GET", fmt.Sprintf("/api/v2/repos/%d", repoID), nil).Status, 404)
		repoID = 0
	})
}
