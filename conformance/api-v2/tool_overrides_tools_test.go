//go:build conformance

package apiv2

// Per-task EXTENSION TOOL switches: `tool_overrides.tools` on a task, and the agent-state MCP
// server's startup read (GET /api/v2/extensions/tools?run=) that turns a task's Off into a tool the
// session never sees.
//
// The run is a bare `agent_run` row — the route only needs the run → task link, not a live PTY
// (SeedRun spawns one).

import (
	"fmt"
	"slices"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestToolOverridesTools(t *testing.T) {
	// an enabled extension's owned tool — slack_post on a fresh board
	ext := Get(t, "/api/v2/extensions").Get("items").Find(func(e V) bool {
		return e.Get("enabled").Bool() && e.Get("owns", "mcp_tools").Len() > 0
	})
	True(t, !ext.Null(), "a fresh board has an enabled bundled extension that owns a tool")
	tool := ext.Get("owns", "mcp_tools", 0).Str()
	taskID := SeedTask(t, "tool switch").Get("id").Int()
	runID := Exec(t, "INSERT INTO agent_run (task_id, status) VALUES (?, 'completed')", taskID)

	toolsFor := func(t *testing.T, run int64) V {
		if run == 0 {
			return Get(t, "/api/v2/extensions/tools")
		}
		return Get(t, fmt.Sprintf("/api/v2/extensions/tools?run=%d", run))
	}
	disabled := func(t *testing.T, run int64) bool {
		return slices.Contains(toolsFor(t, run).Get("disabled").Strs(), tool)
	}
	patchTools := func(t *testing.T, tools J) V {
		return API(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", taskID), J{"tool_overrides": J{"tools": tools}})
	}

	t.Run("extension records", func(t *testing.T) {
		t.Run("list every tool the extension puts in sessions — what the Tools dialog offers", func(t *testing.T) {
			exts := Get(t, "/api/v2/extensions").Get("items")
			for _, e := range exts.Arr() {
				for _, name := range e.Get("owns", "mcp_tools").Strs() {
					True(t, slices.Contains(e.Get("tools").Strs(), name), "%s lists %s", e.Get("id").Str(), name)
				}
			}
			True(t, slices.Contains(exts.ByID("google-flow").Get("tools").Strs(), "generate_image"))
		})
	})

	t.Run("tool_overrides.tools", func(t *testing.T) {
		t.Run("starts empty, and a task with no switches withdraws nothing extra", func(t *testing.T) {
			Eq(t, Get(t, fmt.Sprintf("/api/v2/tasks/%d", taskID)).Get("tool_overrides", "tools"), J{})
			True(t, !disabled(t, runID))
		})

		t.Run("Off withdraws the tool from THAT task's sessions only", func(t *testing.T) {
			task := patchTools(t, J{tool: false})
			Eq(t, task.Get("tool_overrides", "tools"), J{tool: false})
			True(t, disabled(t, runID), "the task's session drops it")
			True(t, !disabled(t, 0), "the board-wide answer keeps it")
		})

		t.Run("null drops the switch back to Default (On)", func(t *testing.T) {
			task := patchTools(t, J{tool: nil})
			Eq(t, task.Get("tool_overrides", "tools"), J{})
			True(t, !disabled(t, runID))
		})

		t.Run("a run that names no task gets the board-wide answer", func(t *testing.T) {
			patchTools(t, J{tool: false})
			Eq(t, toolsFor(t, 999999), toolsFor(t, 0))
			patchTools(t, J{tool: nil})
		})
	})

	t.Run("settings.tools.defaults", func(t *testing.T) {
		setDefaults := func(t testing.TB, defaults J) V {
			return API(t, "PATCH", "/api/v2/settings", J{"tools": J{"defaults": defaults}})
		}
		t.Cleanup(func() { setDefaults(t, J{}) })

		t.Run("a default Off withdraws the tool board-wide AND from a task with no switch", func(t *testing.T) {
			settings := setDefaults(t, J{tool: J{"enabled": false}})
			Eq(t, settings.Get("tools", "defaults", tool), J{"enabled": false})
			True(t, disabled(t, 0))
			True(t, disabled(t, runID))
		})

		t.Run("a task's On beats the default Off, for that task only", func(t *testing.T) {
			patchTools(t, J{tool: true})
			True(t, !disabled(t, runID))
			True(t, disabled(t, 0))
			patchTools(t, J{tool: nil})
		})

		t.Run("{} is every tool On again", func(t *testing.T) {
			setDefaults(t, J{})
			True(t, !disabled(t, 0))
		})
	})
}
