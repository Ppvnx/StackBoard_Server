package workspaces

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

func TestDirIsTheOneRule(t *testing.T) {
	wt := "/wt/sb-1/r"
	for _, c := range []struct {
		use  bool
		path *string
		want string
	}{
		{true, &wt, wt},
		{true, nil, "/repo"}, // fell back to the root: use_worktree=1, worktree_path NULL — never dropped
		{false, &wt, "/repo"},
	} {
		if got := Dir(tasks.Workspace{UseWorktree: c.use, WorktreePath: c.path}, "/repo"); got != c.want {
			t.Errorf("Dir(use=%v, path=%v) = %q, want %q", c.use, c.path, got, c.want)
		}
	}
}

func TestAttachPrimaryAndResolveCwd(t *testing.T) {
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	st, _ := settings.Open(filepath.Join(dir, "settings.json"), settings.Options{})
	ts := &tasks.Service{DB: d, Settings: st}
	s := &Service{DB: d, Tasks: ts}
	ctx := context.Background()
	d.Exec(`INSERT INTO repo (name, path, default_base) VALUES ('a', '/a', 'trunk'), ('b', '/b', 'main')`)
	tk, err := ts.Create(ctx, tasks.CreateInput{Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := s.ResolveTaskCwd(ctx, tk.ID); ok {
		t.Error("a task with no workspace has no cwd")
	}
	a, err := s.Attach(ctx, tk.ID, 1, false, "", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := s.Attach(ctx, tk.ID, 1, true, "x", false, ""); again != a {
		t.Error("attach is idempotent")
	}
	b, _ := s.Attach(ctx, tk.ID, 2, true, "", false, "")
	if ok, _ := s.SetPrimary(ctx, tk.ID, b); !ok {
		t.Fatal("set primary")
	}
	repo, cwd, ok, err := s.ResolveTaskCwd(ctx, tk.ID)
	if err != nil || !ok || repo.ID != 2 || cwd != "/b" {
		t.Errorf("cwd: %v %q %v %v", repo, cwd, ok, err)
	}
	ws, _ := s.All(ctx, &tk.ID)
	if len(ws) != 2 || !ws[0].IsPrimary || *ws[1].BaseBranch != "trunk" {
		t.Errorf("workspaces %+v", ws)
	}
	if _, err := s.Attach(ctx, tk.ID, 9, true, "", false, ""); err == nil {
		t.Error("an unknown repo must be refused")
	}
}
