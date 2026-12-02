//go:build conformance

package conformance_test

// What the Sessions page may show and revive. Three rules, one per way a session ends up without a
// live PTY: an explicit user Stop is HIDDEN (auto_resume_suppressed); an automatic close is VISIBLE
// and never self-resumes (idle_closed); anything else resumes on view. The rules are the client's;
// the HOST half guarded here is that the wire carries every input those rules read.

import (
	"fmt"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestSessionsVisibility(t *testing.T) {
	repo := SeedRepo(t, "")
	task := SeedTask(t, "Dormant session fixture", repo.Get("id").Int()).Get("id").Int()
	// A dormant session = restorable column + a saved conversation + a usable cwd.
	SetClaudeSessionID(t, task, "sessions-visibility-fixture")
	MoveTask(t, task, "in_progress")

	// setFlags writes both flags and returns the task once a read shows the write (reads memoise briefly).
	setFlags := func(suppressed, idleClosed bool) V {
		Exec(t, "UPDATE task SET auto_resume_suppressed = ?, idle_closed = ? WHERE id = ?", suppressed, idleClosed, task)
		var got V
		Until(t, "the write to show", 5*time.Second, func() bool {
			got = Get(t, fmt.Sprintf("/api/v2/tasks/%d", task))
			return got.Get("idle_closed").Is(idleClosed)
		})
		return got
	}

	t.Run("Sessions page visibility + auto-resume", func(t *testing.T) {
		t.Run("both park flags reach the client on the task resource", func(t *testing.T) {
			got := setFlags(false, false)
			Eq(t, got.Get("auto_resume_suppressed"), false)
			Eq(t, got.Get("idle_closed"), false)
			got = setFlags(true, true)
			Eq(t, got.Get("auto_resume_suppressed"), true, "a user Stop must be readable over HTTP")
			Eq(t, got.Get("idle_closed"), true, "an automatic close must be readable over HTTP")
		})
	})
}
