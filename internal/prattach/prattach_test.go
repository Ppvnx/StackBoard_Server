package prattach_test

import (
	"path/filepath"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/prattach"
)

func TestCanonicalURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/Acme/widgets/pull/7":               "https://github.com/Acme/widgets/pull/7",
		"  http://github.com/Acme/widgets/pull/7/files#diff-1": "https://github.com/Acme/widgets/pull/7",
		"HTTP://GitHub.com/Acme/widgets/pull/7223/":            "HTTP://GitHub.com/Acme/widgets/pull/7223", // golden: node
		"Http://github.com/a/b/pull/1":                         "Http://github.com/a/b/pull/1",
		"https://github.com/Acme/widgets/issues/7":             "",
		"see https://github.com/Acme/widgets/pull/7":           "",
	} {
		if got := prattach.CanonicalURL(in); got != want {
			t.Errorf("CanonicalURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAttachOwnsTracksAndPromotes(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, k := range []string{"SB-1", "SB-2"} {
		if _, err := d.Exec(`INSERT INTO task (title, jira_key) VALUES ('t', ?)`, k); err != nil {
			t.Fatal(err)
		}
	}
	s := &prattach.Store{DB: d}
	var emitted []bus.CISnapshotChangedPayload
	off := bus.Default.On(bus.CISnapshotChanged, func(p any) { emitted = append(emitted, p.(bus.CISnapshotChangedPayload)) })
	defer off()
	count := func(table string, task int64) (n int) {
		_ = d.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE task_id = ?", task).Scan(&n)
		return
	}
	const pr = "https://github.com/Acme/widgets/pull/9"

	if added, _ := s.Attach(1, pr+"/files", prattach.Tracked, ""); !added {
		t.Fatal("first tracked attach adds")
	}
	if added, _ := s.Attach(1, pr, prattach.Tracked, ""); added {
		t.Fatal("tracking is idempotent")
	}
	// Owned promotes: the tracking row goes, so the url is never in both tables.
	if added, _ := s.Attach(1, pr, prattach.Owned, "worker"); !added || count("task_pr", 1) != 1 || count("task_tracking_pr", 1) != 0 {
		t.Fatal("owned must promote")
	}
	// An owner that later comments stays the owner.
	if added, _ := s.Attach(1, pr, prattach.Tracked, ""); added || count("task_tracking_pr", 1) != 0 {
		t.Fatal("a tracked touch never downgrades an owner")
	}
	// A pr_review run never owns, whatever the intent.
	if _, _ = s.Attach(2, pr, prattach.Owned, "pr_review"); count("task_pr", 2) != 0 || count("task_tracking_pr", 2) != 1 {
		t.Fatal("pr_review must track, never own")
	}
	if added, _ := s.Attach(2, "not a pr", prattach.Owned, ""); added {
		t.Fatal("a non-PR url attaches nothing")
	}
	if len(emitted) != 3 {
		t.Fatalf("ci.snapshot_changed fired %d times, want 3 (new rows only): %+v", len(emitted), emitted)
	}

	// No snapshot = open (conservative); a merged snapshot closes it.
	if open, _ := s.HasOpenOwned(1); !open {
		t.Fatal("an un-snapshotted PR counts as open")
	}
	if m, _ := s.OpenCountByTask(); m[1] != 1 {
		t.Fatalf("OpenCountByTask = %v", m)
	}
	if _, err := d.Exec(`INSERT INTO pr_snapshot (url, state) VALUES (?, 'MERGED')`, pr); err != nil {
		t.Fatal(err)
	}
	if open, _ := s.HasOpenOwned(1); open {
		t.Fatal("a merged PR is not open")
	}
	if sib, _ := s.HasSiblingOwner(1, pr); sib {
		t.Fatal("no other task owns it")
	}
	if ok, _ := s.OwnsOrTracks(2, pr); !ok {
		t.Fatal("task 2 tracks it")
	}
	if ids, _ := s.TrackingTaskIDsByURL(); ids[pr] != 2 {
		t.Fatalf("TrackingTaskIDsByURL = %v", ids)
	}

	// adoptJiraKey's shell predicate: a task with a run, a PR or an orchestrator blob is not absorbable.
	if ok, _ := s.AbsorbableMirror(1, ""); ok {
		t.Fatal("owns a PR")
	}
	if _, err := d.Exec(`INSERT INTO task (title, jira_key) VALUES ('shell', 'ABC-1480')`); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.AbsorbableMirror(3, ""); !ok {
		t.Fatal("the mirror's own shell is absorbable")
	}
	if ok, _ := s.AbsorbableMirror(3, `{"kind":"project"}`); ok {
		t.Fatal("an orchestrator project is not")
	}

	// The task page's Track / untrack fan out too (the PR chips repaint on it) — on a real change only.
	emitted = nil
	const other = "https://github.com/Acme/widgets/pull/10"
	_ = s.Track(3, other)
	_ = s.Track(3, other)
	_ = s.Untrack(3, other)
	_ = s.Untrack(3, other)
	if len(emitted) != 2 {
		t.Fatalf("Track/Untrack fired %d times, want 2: %+v", len(emitted), emitted)
	}
}
