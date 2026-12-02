package reviewfiles

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

func TestShareAskSweepDelete(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	st, _ := settings.Open(filepath.Join(dir, "settings.json"), settings.Options{})
	b := bus.New()
	hub := &notify.Service{DB: d, Bus: b, Settings: st.Get}
	notify.Use(hub)
	defer notify.Use(nil)
	items := &actionitems.Service{DB: d, Settings: st.Get, Tasks: &tasks.Service{DB: d, Bus: b, Settings: st}, Notify: hub}
	s := &Store{DB: d, Items: items}

	_ = os.WriteFile(filepath.Join(dir, "plan.md"), []byte("# Plan\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "blob.bin"), []byte{1, 0, 2}, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "out.log"), []byte("hi\n"), 0o644)
	if Kind(filepath.Join(dir, "blob.bin")) != "other" || Kind(filepath.Join(dir, "out.log")) != "text" || Kind(dir) != "other" {
		t.Fatal("kind sniff")
	}
	f, err := s.Share(ctx, ShareInput{Path: "plan.md", Cwd: dir, Note: " check "})
	if err != nil || f.Kind != "markdown" || *f.Size != 7 || f.Note != "check" {
		t.Fatalf("share: %+v %v", f, err)
	}
	if _, err := s.Share(ctx, ShareInput{Path: filepath.Join(dir, "plan.md"), Title: "v2"}); err != nil {
		t.Fatal(err)
	}
	pending := s.pendingItems(ctx, f.ID)
	if len(pending) != 1 {
		t.Fatalf("one pending item per share, got %d", len(pending))
	}
	if _, err := s.Share(ctx, ShareInput{Path: dir}); err == nil || !strings.HasSuffix(err.Error(), "is not a file") {
		t.Fatalf("dir: %v", err)
	}
	if _, err := s.Share(ctx, ShareInput{Path: filepath.Join(dir, "nope")}); err == nil || !strings.HasPrefix(err.Error(), "ENOENT") {
		t.Fatalf("missing: %v", err)
	}

	s.SweepGone(ctx, nil)
	if len(s.pendingItems(ctx, f.ID)) != 1 {
		t.Fatal("a file on disk stays asked about")
	}
	_ = os.Remove(filepath.Join(dir, "plan.md"))
	s.SweepGone(ctx, nil)
	if len(s.pendingItems(ctx, f.ID)) != 0 {
		t.Fatal("gone file closes its item")
	}
	if g := s.Get(ctx, f.ID); g == nil || g.Size != nil {
		t.Fatal("the row stays, size null")
	}
	if !s.Delete(ctx, f.ID) || s.Delete(ctx, f.ID) {
		t.Fatal("delete once")
	}
}
