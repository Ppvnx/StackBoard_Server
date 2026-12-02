package transitions

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

func rig(t *testing.T) *Transitions {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	b := bus.New()
	return &Transitions{DB: d, Bus: b, Tasks: &tasks.Service{DB: d, Bus: b}}
}

// seed makes a task in column owning one PR per snapshot; a nil snapshot is a PR never fetched.
func seed(t *testing.T, tr *Transitions, column string, snaps ...*[2]string) int64 {
	t.Helper()
	ctx := context.Background()
	task, err := tr.Tasks.Create(ctx, tasks.CreateInput{Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.DB.Exec(`UPDATE task SET column_id = ? WHERE id = ?`, column, task.ID); err != nil {
		t.Fatal(err)
	}
	for i, s := range snaps {
		url := fmt.Sprintf("https://github.com/acme/app/pull/%d%02d", task.ID, i)
		if _, err := tr.DB.Exec(`INSERT INTO task_pr (task_id, url) VALUES (?, ?)`, task.ID, url); err != nil {
			t.Fatal(err)
		}
		if s == nil {
			continue
		}
		state, merged := sql.NullString{String: s[0], Valid: s[0] != ""}, sql.NullString{String: s[1], Valid: s[1] != ""}
		if _, err := tr.DB.Exec(`INSERT INTO pr_snapshot (url, state, merged_at) VALUES (?, ?, ?)`, url, state, merged); err != nil {
			t.Fatal(err)
		}
	}
	return task.ID
}

func snap(state, mergedAt string) *[2]string { return &[2]string{state, mergedAt} }

func TestPRMergedTransition(t *testing.T) {
	merged, closed, open := snap("MERGED", "2026-12-01T00:00:00Z"), snap("CLOSED", ""), snap("OPEN", "")
	cases := []struct {
		name, column string
		snaps        []*[2]string
		want         string // the column after; the verdict reason when it moved
		reason       string
	}{
		{"one merged", "in_review", []*[2]string{merged}, "pending_done", "all PRs merged"},
		{"merged_at alone counts", "in_progress", []*[2]string{snap("", "2026-12-01T00:00:00Z")}, "pending_done", "all PRs merged"},
		{"a closed PR does not hold it", "in_review", []*[2]string{merged, closed}, "pending_done", "all PRs resolved (1 merged, 1 closed)"},
		{"an open PR holds it", "in_review", []*[2]string{merged, open}, "in_review", ""},
		{"an unfetched PR holds it", "in_review", []*[2]string{merged, nil}, "in_review", ""},
		{"all closed is not shipped", "in_review", []*[2]string{closed, closed}, "in_review", ""},
		{"no PR", "in_review", nil, "in_review", ""},
		{"done stays done", "done", []*[2]string{merged}, "done", ""},
		{"obsolete stays", "obsolete", []*[2]string{merged}, "obsolete", ""},
		{"pending_done stays", "pending_done", []*[2]string{merged}, "pending_done", ""},
		{"backlog stays", "backlog", []*[2]string{merged}, "backlog", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr := rig(t)
			id := seed(t, tr, c.column, c.snaps...)
			var moves []bus.TaskColumnChangedPayload
			tr.Bus.On(bus.TaskColumnChanged, func(p any) { moves = append(moves, p.(bus.TaskColumnChangedPayload)) })
			stop := tr.Install(context.Background())
			defer stop()
			tr.Bus.Emit(bus.PRMerged, bus.PRMergedPayload{URL: "https://github.com/acme/app/pull/1", TaskID: id})

			var col string
			var reason, source sql.NullString
			if err := tr.DB.QueryRow(`SELECT column_id, judge_last_reason, judge_last_source FROM task WHERE id = ?`, id).Scan(&col, &reason, &source); err != nil {
				t.Fatal(err)
			}
			if col != c.want {
				t.Fatalf("column %q, want %q", col, c.want)
			}
			if c.reason == "" {
				if reason.Valid || len(moves) != 0 {
					t.Fatalf("no move, no verdict: %v %v", reason, moves)
				}
				return
			}
			if reason.String != c.reason || source.String != "auto" {
				t.Fatalf("verdict %q/%q, want %q/auto", reason.String, source.String, c.reason)
			}
			if len(moves) != 1 || moves[0].Column != "pending_done" || moves[0].From == nil || *moves[0].From != c.column {
				t.Fatalf("one task.column_changed from %s: %+v", c.column, moves)
			}
		})
	}
}

func TestUnknownTaskIsIgnored(t *testing.T) {
	tr := rig(t)
	tr.OnPRMerged(context.Background(), 999, "https://github.com/acme/app/pull/1") // must not panic or write
	var n int
	_ = tr.DB.QueryRow(`SELECT COUNT(*) FROM task`).Scan(&n)
	if n != 0 {
		t.Fatal("no task appears")
	}
}
