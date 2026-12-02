//go:build conformance

package conformance_test

// An idle Stop never strands a card in In Progress — even with the Judge off. The judge flow's
// failure sink parks a stop it cannot classify in awaiting_user_action; that sink lived INSIDE the
// flow, so disabling the Judge took it with it. The Stop hook now applies the same park when the
// board has the Judge off — but leaves a task whose Judge is explicitly Off alone (the orchestrator's
// epic and keeper).

import (
	"fmt"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func stopJudgeOffStop(t *testing.T, runID int64, body J) {
	t.Helper()
	API(t, "POST", fmt.Sprintf("/api/agent-hooks/Stop?run=%d", runID), body)
}

func stopJudgeOffColumn(t *testing.T, task V) V {
	t.Helper()
	return Get(t, fmt.Sprintf("/api/v2/tasks/%d", task.Get("id").Int()))
}

func TestStopJudgeOff(t *testing.T) {
	t.Run("Stop with the Judge off", func(t *testing.T) {
		API(t, "PATCH", "/api/v2/agents/judge", J{"enabled": false})
		defer API(t, "PATCH", "/api/v2/agents/judge", J{"enabled": true})

		t.Run("parks a Default-judge card in awaiting_user_action", func(t *testing.T) {
			f := SeedFixture(t, "judge-off default", "")
			stopJudgeOffStop(t, f.RunID, J{"stop_hook_active": false})
			got := stopJudgeOffColumn(t, f.Task)
			Eq(t, got.Get("column_id"), "awaiting_user_action")
			Eq(t, got.Get("judge_last_source"), "auto")
		})

		t.Run("leaves a card whose Judge is explicitly Off in in_progress", func(t *testing.T) {
			f := SeedFixture(t, "judge-off explicit", "")
			API(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", f.Task.Get("id").Int()), J{"judge_mode": "off"})
			stopJudgeOffStop(t, f.RunID, J{"stop_hook_active": false})
			Eq(t, stopJudgeOffColumn(t, f.Task).Get("column_id"), "in_progress")
		})
	})

	// Runs after the block above re-enables the Judge.
	t.Run("Stop with a live background task", func(t *testing.T) {
		t.Run("is not judged — the card stays in in_progress", func(t *testing.T) {
			f := SeedFixture(t, "judge bg live", "")
			stopJudgeOffStop(t, f.RunID, J{
				"stop_hook_active": false,
				"background_tasks": A{J{"id": "b1", "type": "shell", "status": "running", "command": "psql -f q.sql"}},
			})
			Eq(t, stopJudgeOffColumn(t, f.Task).Get("column_id"), "in_progress")
		})
	})
}
