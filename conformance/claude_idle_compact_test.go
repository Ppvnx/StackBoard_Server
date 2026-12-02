//go:build conformance

package conformance_test

// Claude Code's own idle compaction is governed by StackBoard's auto-compact: the PreCompact hook
// BLOCKS it where the sweep would never compact (here: a task set to Off), and an allowed one is as
// quiet as the sweep's — no "Compacted" ping. A context-full auto-compact (seconds after a hook) is
// never blocked.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestClaudeIdleCompact(t *testing.T) {
	fixture := SeedFixture(t, "Claude idle compaction fixture", "")
	task := fixture.Task.Get("id").Int()
	hook := func(event string, body J) V {
		t.Helper()
		body["hook_event_name"] = event
		return Do(t, "POST", fmt.Sprintf("/api/agent-hooks/%s?run=%d", event, fixture.RunID), body).JSON
	}
	// Last hook idleSec ago — 1h is Claude's idle compaction, 0 a context-full one.
	idleFor := func(idleSec int) {
		Exec(t, "UPDATE agent_run SET last_activity_at = unixepoch() - ?, compacted_at = NULL, auto_compact_at = NULL WHERE id = ?", idleSec, fixture.RunID)
	}
	autoCompactMode := func(mode string) {
		API(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", task), J{"auto_compact_mode": mode})
	}

	t.Run("Claude Code's idle compaction under StackBoard's auto-compact", func(t *testing.T) {
		t.Run("is blocked for a task whose Auto-compact is Off", func(t *testing.T) {
			autoCompactMode("off")
			idleFor(3600)
			reply := hook("PreCompact", J{"trigger": "auto", "custom_instructions": nil})
			Eq(t, reply.Get("decision"), "block", reply.String())
			True(t, Row(t, "SELECT compacted_at FROM agent_run WHERE id = ?", fixture.RunID).Get("compacted_at").Null(), "a blocked compaction records nothing")
		})

		t.Run("never blocks a context-full auto-compact", func(t *testing.T) {
			idleFor(0)
			reply := hook("PreCompact", J{"trigger": "auto", "custom_instructions": nil})
			True(t, !reply.Has("decision"), reply.String())
		})

		t.Run("records which cache the last turn wrote — a 5m Claude session goes back to the sweep", func(t *testing.T) {
			// Claude Code picks the TTL per request (1h within plan usage, 5m on extra usage) and only
			// idle-compacts a 1h cache; the sweep reads cache_ttl.
			transcript := filepath.Join(t.TempDir(), "cache-ttl.jsonl")
			turn := func(m5, h1 int, sidechain bool) string {
				m := J{"type": "assistant", "message": J{"usage": J{"cache_creation": J{"ephemeral_5m_input_tokens": m5, "ephemeral_1h_input_tokens": h1}}}}
				if sidechain {
					m["isSidechain"] = true
				}
				return Of(m).String()
			}
			ttl := func() V {
				return Row(t, "SELECT cache_ttl FROM agent_run WHERE id = ?", fixture.RunID).Get("cache_ttl")
			}
			write := func(lines ...string) {
				if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			write(turn(0, 900, false), turn(700, 0, false))
			hook("Stop", J{"transcript_path": transcript})
			Eq(t, ttl(), "5m", "the LAST request decides")
			write(turn(700, 0, false), turn(0, 900, false), turn(500, 0, true))
			hook("Stop", J{"transcript_path": transcript})
			Eq(t, ttl(), "1h", "a subagent's 5m write is not the session's")
		})

		t.Run("runs quietly when allowed — no Compacted ping", func(t *testing.T) {
			autoCompactMode("default")
			idleFor(3600)
			reply := hook("PreCompact", J{"trigger": "auto", "custom_instructions": nil})
			True(t, !reply.Has("decision"), reply.String())
			hook("PostCompact", J{"trigger": "auto", "compact_summary": ""})
			Eq(t, Row(t, "SELECT COUNT(*) AS n FROM notification WHERE task_id = ? AND type = 'compacted'", task).Get("n"), 0)
		})
	})
}
