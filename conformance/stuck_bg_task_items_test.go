//go:build conformance

package conformance_test

// The stuck-background-task sweep, run by `builtin:session-sweep`: a card in a working column whose
// agent has waited on background tasks for over `settings.stuck_bg_task.minutes` (30 by default) gets
// ONE `other` action item — however many are stuck. The clock (`agent_run.bg_wait_since`) starts at
// the first Stop holding a live task and survives the bg-task nudge's own Stops; a real user reply
// closes the item and the next Stop starts the clock again.
//
// Driven through the real Stop / UserPromptSubmit hook sinks. Ages are then backdated in the throwaway
// host DB — a 30-minute wait cannot be made any other way — and the run is a bare `running` row with
// no PTY.

import (
	"fmt"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// stuckBgRunCron runs one builtin cron job now and waits for it to leave `running`.
func stuckBgRunCron(t *testing.T, key string) {
	t.Helper()
	job := Get(t, "/api/v2/cron-jobs").Get("items").Find(func(j V) bool { return j.Get("key").Str() == key })
	True(t, !job.Null(), "no cron job "+key)
	r := Do(t, "POST", fmt.Sprintf("/api/v2/cron-jobs/%d/run", job.Get("id").Int()), nil)
	// 409 = the 30s schedule beat us to it; waiting below covers that run too.
	True(t, r.Status == 200 || r.Status == 409, "could not start %s: %d", key, r.Status)
	Until(t, key+" to finish", 10*time.Second, func() bool {
		return Get(t, "/api/v2/cron-jobs").Get("items").ByID(job.Get("id")).Get("last_status").Str() != "running"
	})
}

func TestStuckBgTaskItems(t *testing.T) {
	taskID := SeedTask(t, "Stuck background task fixture").Get("id").Int()
	setColumn := func(column string) { Exec(t, "UPDATE task SET column_id = ? WHERE id = ?", column, taskID) }
	setColumn("in_progress")
	runID := Exec(t, "INSERT INTO agent_run (task_id, status) VALUES (?, 'running')", taskID)

	sweep := func(t *testing.T) {
		setColumn("in_progress") // whatever a Stop did to the lane, the sweep reads a working card
		stuckBgRunCron(t, "builtin:session-sweep")
	}
	items := func(t *testing.T) V {
		return Query(t, "SELECT * FROM action_item WHERE source = 'session' AND source_ref LIKE ? ORDER BY id", fmt.Sprintf("%d:bg:%%", taskID))
	}
	statuses := func(t *testing.T) []string {
		var out []string
		for _, r := range items(t).Arr() {
			out = append(out, r.Get("status").Str())
		}
		return out
	}
	pending := func(t *testing.T) []V {
		return items(t).Filter(func(r V) bool { return r.Get("status").Str() == "pending" })
	}
	waitSince := func(t *testing.T) V {
		return Row(t, "SELECT bg_wait_since FROM agent_run WHERE id = ?", runID).Get("bg_wait_since")
	}
	hook := func(t *testing.T, event string, body J) {
		t.Helper()
		Status(t, Do(t, "POST", fmt.Sprintf("/api/agent-hooks/%s?run=%d", event, runID), body), 200, event+" hook")
	}
	stop := func(t *testing.T) {
		hook(t, "Stop", J{"stop_hook_active": false, "background_tasks": A{
			J{"id": "b-old", "type": "shell", "status": "running", "description": "full test suite"},
			J{"id": "b-old2", "type": "subagent", "status": "running", "description": "deploy job"},
			J{"id": "b-watch", "type": "monitor", "status": "running", "description": "artifact watch"},
		}})
	}
	// age pushes the wait and both tasks sec into the past.
	age := func(t *testing.T, sec int) {
		Exec(t, "UPDATE agent_run SET bg_wait_since = bg_wait_since - ? WHERE id = ?", sec, runID)
		Exec(t, "UPDATE background_task SET created_at = created_at - ? WHERE task_id = ?", sec, taskID)
	}
	ref := func(t *testing.T) string { return fmt.Sprintf("%d:bg:%d", taskID, waitSince(t).Int()) }

	t.Run("a fresh wait raises nothing", func(t *testing.T) {
		stop(t)
		True(t, waitSince(t).Num() != 0, "a Stop holding a live task starts the clock")
		sweep(t)
		Eq(t, items(t).Len(), 0)
	})

	t.Run("raises ONE item for the card, naming every long-running background task", func(t *testing.T) {
		age(t, 3000)
		sweep(t)
		sweep(t) // a second pass must not duplicate it
		rows := items(t)
		Eq(t, rows.Len(), 1)
		row := rows.Get(0)
		Eq(t, row.Get("source_ref"), ref(t))
		Eq(t, row.Get("kind"), "other")
		Eq(t, row.Get("status"), "pending")
		Eq(t, row.Get("task_id"), taskID)
		Match(t, row.Get("title").Str(), `waited 50m on 2 background tasks`)
		Match(t, row.Get("detail").Str(), `full test suite`)
		Match(t, row.Get("detail").Str(), `deploy job`)
		NoMatch(t, row.Get("detail").Str(), `artifact watch`, "a monitor is armed, not running")
		notes := Query(t, "SELECT type, title FROM notification WHERE action_item_id = ?", row.Get("id").Int())
		Eq(t, notes, A{J{"type": "action_items", "title": row.Get("title")}}, "ONE notification, folded into the item")
	})

	t.Run("the nudge's own Stop keeps the clock", func(t *testing.T) {
		before := waitSince(t)
		stop(t)
		Eq(t, waitSince(t), before)
		sweep(t)
		Eq(t, statuses(t), []string{"pending"})
	})

	t.Run("a background subagent's tool hooks are not the session's activity", func(t *testing.T) {
		// Parked on the bg task (the Stop above), backdated so a stamp would show.
		Exec(t, "UPDATE agent_run SET last_activity_at = last_activity_at - 600, bg_task_at = bg_task_at - 600 WHERE id = ?", runID)
		activity := func() float64 {
			return Row(t, "SELECT last_activity_at FROM agent_run WHERE id = ?", runID).Get("last_activity_at").Num()
		}
		parked := activity()
		hook(t, "PreToolUse", J{"tool_name": "Bash", "tool_input": J{"command": "ls"}, "agent_id": "a-workflow-agent", "agent_type": "general-purpose"})
		Eq(t, activity(), parked, "a workflow agent's hook leaves the run parked, so the bg-task nudge can fire")
		hook(t, "PreToolUse", J{"tool_name": "Bash", "tool_input": J{"command": "ls"}})
		True(t, activity() > parked, "the session's own hook is activity")
	})

	t.Run("a user reply closes it, and the next Stop starts the clock again", func(t *testing.T) {
		hook(t, "UserPromptSubmit", J{"prompt": "is the deploy hung?"})
		Eq(t, waitSince(t), nil)
		sweep(t)
		Eq(t, statuses(t), []string{"dismissed"})

		// The ref is the wait's start in SECONDS. A host that answers this file inside one second
		// restarts the clock in the second the first wait began, so both backdate onto one ref and the
		// dismissed row holds it. Cross a second first; a real wait is 30 minutes old by now.
		s := time.Now().Unix()
		for time.Now().Unix() <= s {
			time.Sleep(50 * time.Millisecond)
		}
		stop(t)
		sweep(t)
		Eq(t, items(t).Len(), 1, "a restarted clock waits its own 30 minutes")

		age(t, 3000)
		sweep(t)
		Eq(t, statuses(t), []string{"dismissed", "pending"})
	})

	t.Run("closes itself when the card leaves the working columns, and stays closed", func(t *testing.T) {
		setColumn("pending_done")
		stuckBgRunCron(t, "builtin:session-sweep")
		Eq(t, statuses(t), []string{"dismissed", "dismissed"})

		sweep(t) // back in a working column, same wait
		Eq(t, statuses(t), []string{"dismissed", "dismissed"}, "not again until another 30 minutes pass")
		setColumn("pending_done")
	})

	t.Run("the bar is settings.stuck_bg_task.minutes", func(t *testing.T) {
		setMinutes := func(minutes int) {
			Status(t, Do(t, "PATCH", "/api/v2/settings", J{"stuck_bg_task": J{"minutes": minutes}}), 200, "settings PATCH")
		}
		hook(t, "UserPromptSubmit", J{"prompt": "carry on"}) // a new wait
		stop(t)
		// 51 minutes: the earlier wait started in this same second, and the same backdate would land on
		// its (dismissed) ref.
		age(t, 3060)
		setMinutes(60)
		t.Cleanup(func() { setMinutes(30) })
		sweep(t)
		Eq(t, len(pending(t)), 0, "51 minutes is under a 60-minute bar")
		setMinutes(30)
		sweep(t)
		Eq(t, len(pending(t)), 1, "and over the default 30")
		setColumn("pending_done")
	})

	t.Run("a dismissed item comes back once the same wait runs another 30 minutes", func(t *testing.T) {
		sweep(t) // the last test's wait, still pending
		open := pending(t)
		True(t, len(open) > 0, "the last test left one pending")
		id := open[0].Get("id").Int()
		Status(t, Do(t, "POST", fmt.Sprintf("/api/v2/action-items/%d/dismiss", id), nil), 200, "dismiss")
		sweep(t)
		Eq(t, len(pending(t)), 0, "dismissed just now: not back yet")

		// 31 minutes pass: every clock moves back, and the ref (keyed on the wait's start) with them.
		const shift = 1860
		before := waitSince(t).Int()
		age(t, shift)
		Exec(t, "UPDATE action_item SET resolved_at = resolved_at - ?, source_ref = ? WHERE id = ?", shift, fmt.Sprintf("%d:bg:%d", taskID, before-shift), id)
		sweep(t)
		back := pending(t)
		Eq(t, len(back), 1, "raised again")
		Eq(t, back[0].Get("source_ref"), ref(t), "the same wait")
		Eq(t, Query(t, "SELECT 1 FROM notification WHERE action_item_id = ?", back[0].Get("id").Int()).Len(), 1, "with a fresh notification")
		setColumn("pending_done")
	})
}
