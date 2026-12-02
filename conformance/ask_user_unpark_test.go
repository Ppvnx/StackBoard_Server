//go:build conformance

package conformance_test

// Answering an AskUserQuestion un-parks the card — the same move a typed reply makes, from wherever
// the lane currently sits.
//
// The bug this pins: only `awaiting_feedback` moved, so a card the judge or the Manager had put in
// `awaiting_user_action` stayed there for the whole turn the answer kicked off. The Focus queue reads
// the COLUMN, so the row went on claiming at score 95 that it needed the user while its agent was
// visibly working.
//
// The exception is a card whose stage its DISPATCHER owns: an orchestrator child parked in one of the
// four gated columns stays put, because verifier serialization keys on `pending_done` + a live session
// and a stage agent parks a card when it needs a human the cascade cannot provide.

import (
	"fmt"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// askUserUnparkHook posts one agent hook for a run and returns its status.
func askUserUnparkHook(t *testing.T, event string, runID int64, body J) int {
	t.Helper()
	return Do(t, "POST", fmt.Sprintf("/api/agent-hooks/%s?run=%d", event, runID), body).Status
}

func askUserUnparkAnswered(t *testing.T, runID int64) int {
	t.Helper()
	return askUserUnparkHook(t, "PostToolUse", runID, J{
		"tool_name":     "AskUserQuestion",
		"tool_input":    J{"questions": A{J{"question": "which way?"}}},
		"tool_response": J{"answer": "that way"},
	})
}

func askUserUnparkColumn(t *testing.T, taskID int64) string {
	t.Helper()
	return Get(t, fmt.Sprintf("/api/v2/tasks/%d", taskID)).Get("column_id").Str()
}

func TestAskUserUnpark(t *testing.T) {
	fixture := SeedFixture(t, "AskUserQuestion fixture", "")
	task := fixture.Task.Get("id").Int()

	t.Run("answering a question puts the card back to work", func(t *testing.T) {
		t.Run("un-parks awaiting_user_action — the lane the Manager parks", func(t *testing.T) {
			MoveTask(t, task, "awaiting_user_action")
			Eq(t, askUserUnparkAnswered(t, fixture.RunID), 200)
			Eq(t, askUserUnparkColumn(t, task), "in_progress")
		})

		t.Run("still un-parks awaiting_feedback, the lane the question itself sets", func(t *testing.T) {
			MoveTask(t, task, "awaiting_feedback")
			Eq(t, askUserUnparkAnswered(t, fixture.RunID), 200)
			Eq(t, askUserUnparkColumn(t, task), "in_progress")
		})

		t.Run("leaves an orchestrator child in the stage its dispatcher owns", func(t *testing.T) {
			child := SeedFixture(t, "a card under a project", "")
			childID := child.Task.Get("id").Int()
			MoveTask(t, childID, "awaiting_user_action")
			// `task.orchestrator` has no write route — dispatch owns it — so it is stamped directly.
			Exec(t, "UPDATE task SET orchestrator = ? WHERE id = ?", `{"kind":"child","stage":"building"}`, childID)

			Eq(t, askUserUnparkAnswered(t, child.RunID), 200)
			Eq(t, askUserUnparkColumn(t, childID), "awaiting_user_action")
		})
	})

	// A permission dialog blocks the turn on the human just like a question, so it parks the card in
	// Awaiting Answers; the run's next hook (the answer let the turn go on) puts it back.
	t.Run("a permission dialog parks the card like a question", func(t *testing.T) {
		bash := J{"tool_name": "Bash", "tool_input": J{"command": "ls"}, "tool_response": J{}}

		t.Run("parks on the prompt and un-parks on the next hook", func(t *testing.T) {
			f := SeedFixture(t, "permission fixture", "")
			id := f.Task.Get("id").Int()
			askUserUnparkHook(t, "Notification", f.RunID, J{"notification_type": "permission_prompt", "message": "Claude needs your permission to use Bash"})
			Eq(t, askUserUnparkColumn(t, id), "awaiting_feedback")
			askUserUnparkHook(t, "PostToolUse", f.RunID, bash)
			Eq(t, askUserUnparkColumn(t, id), "in_progress")
		})

		t.Run("does not un-park a card nobody's permission dialog parked", func(t *testing.T) {
			f := SeedFixture(t, "parked elsewhere", "")
			id := f.Task.Get("id").Int()
			MoveTask(t, id, "awaiting_feedback")
			askUserUnparkHook(t, "PostToolUse", f.RunID, bash)
			Eq(t, askUserUnparkColumn(t, id), "awaiting_feedback")
		})
	})
}
