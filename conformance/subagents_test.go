//go:build conformance

package conformance_test

// Subagents: SubagentStart/SubagentStop record a row, and the two v2 routes serve the list
// (description from Claude Code's meta file) and the parsed transcript.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestSubagents(t *testing.T) {
	fixture := SeedFixture(t, "Subagents fixture", "")
	task := fixture.Task.Get("id").Int()
	// Claude Code's layout: <parent>.jsonl, and <parent>/subagents/agent-<id>.{jsonl,meta.json}.
	dir := t.TempDir()
	sub := filepath.Join(dir, "parent", "subagents")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(sub, "agent-a1.meta.json"), []byte(Of(J{"agentType": "Explore", "description": "Find the hooks", "model": "sonnet"}).String()), 0o644)
	var lines []string
	for _, l := range []J{
		{"type": "user", "message": J{"role": "user", "content": "Find every hook."}},
		{"type": "attachment", "attachment": J{"type": "hook_success"}},
		{"type": "assistant", "message": J{"content": A{J{"type": "thinking", "thinking": "hm"}}}},
		{"type": "assistant", "message": J{"content": A{J{"type": "tool_use", "name": "Grep", "input": J{"pattern": "hook"}}}}},
		{"type": "user", "message": J{"content": A{J{"type": "tool_result", "content": A{J{"type": "text", "text": "lib/hooks.ts"}}}}}},
		{"type": "assistant", "message": J{"content": A{J{"type": "text", "text": "Found one."}}}},
	} {
		lines = append(lines, Of(l).String())
	}
	_ = os.WriteFile(filepath.Join(sub, "agent-a1.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o644)

	hook := func(event string, body J) Res {
		t.Helper()
		return Do(t, "POST", fmt.Sprintf("/api/agent-hooks/%s?run=%d", event, fixture.RunID), body)
	}
	list := func() V { return Get(t, fmt.Sprintf("/api/v2/tasks/%d/subagents", task)).Get("items") }
	byAgent := func(id string) V { return list().Find(func(r V) bool { return r.Get("agent_id").Str() == id }) }

	t.Run("subagents", func(t *testing.T) {
		t.Run("records a subagent at SubagentStart, deriving its transcript from the parent's", func(t *testing.T) {
			res := hook("SubagentStart", J{"transcript_path": filepath.Join(dir, "parent.jsonl"), "agent_id": "a1", "agent_type": "Explore"})
			Eq(t, res.Status, 200)
			row := list().Get(0)
			Eq(t, row.Get("agent_id"), "a1")
			Eq(t, row.Get("agent_type"), "Explore")
			Eq(t, row.Get("status"), "running")
			Eq(t, row.Get("finished"), false)
			Eq(t, row.Get("has_transcript"), true)
			Eq(t, row.Get("description"), "Find the hooks", "read from agent-<id>.meta.json")
			Eq(t, row.Get("model"), "sonnet")
		})

		t.Run("finishes it at SubagentStop", func(t *testing.T) {
			hook("SubagentStop", J{"agent_id": "a1", "agent_type": "Explore", "agent_transcript_path": filepath.Join(sub, "agent-a1.jsonl")})
			row := byAgent("a1")
			Eq(t, row.Get("status"), "completed")
			Eq(t, row.Get("finished"), true)
		})

		t.Run("serves the transcript as prompt, tool calls, results and replies — no thinking or bookkeeping", func(t *testing.T) {
			tr := Get(t, fmt.Sprintf("/api/v2/tasks/%d/subagents/transcript?agent=a1", task))
			Eq(t, tr.Get("truncated"), false)
			var got A
			for _, e := range tr.Get("entries").Arr() {
				got = append(got, A{e.Get("kind"), e.Get("tool"), e.Get("text")})
			}
			Eq(t, got, A{
				A{"prompt", nil, "Find every hook."},
				A{"tool_use", "Grep", `{"pattern":"hook"}`},
				A{"tool_result", nil, "lib/hooks.ts"},
				A{"text", nil, "Found one."},
			})
		})

		t.Run("ignores Claude Code's internal agents: a typeless SubagentStop", func(t *testing.T) {
			// Session titling and the like fire SubagentStop (never Start) with an empty agent_type and
			// no transcript — not something the session spawned.
			hook("SubagentStop", J{"agent_id": "internal1", "agent_type": "", "agent_transcript_path": filepath.Join(sub, "agent-internal1.jsonl")})
			True(t, byAgent("internal1").Null())
		})

		t.Run("says a swept transcript is gone rather than offering it", func(t *testing.T) {
			hook("SubagentStart", J{"transcript_path": filepath.Join(dir, "gone.jsonl"), "agent_id": "a2", "agent_type": "Explore"})
			Eq(t, byAgent("a2").Get("has_transcript"), false)
		})

		t.Run("404s an agent this task never spawned", func(t *testing.T) {
			Eq(t, Do(t, "GET", fmt.Sprintf("/api/v2/tasks/%d/subagents/transcript?agent=nope", task), nil).Status, 404)
		})
	})
}
