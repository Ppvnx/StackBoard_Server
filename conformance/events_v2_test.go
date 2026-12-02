//go:build conformance

package conformance_test

// `GET /api/v2/events` — the v2 realtime stream (M0-F17, D13). ONE subscriber, opened once, asserts
// the division of labour:
//   - a board move on an ordinary task arrives as `resource: "task"`;
//   - the SAME bus event on an Orchestrator card arrives as `resource: "card"` carrying the
//     `project_id` a client needs to refetch it (a card is a task on the bus, NOT in the v2 URL space);
//   - the run's terminal output never appears on this stream. It rides the terminal WebSocket, watched
//     here against the same PTY at the same moment, so "no duplication" is proven by both halves.
//
// And throughout, a second subscriber on the legacy `/api/events/stream?pty=1` (what a terminal opened
// with) must keep emitting what it always did, terminal firehose included.
//
// The fixture PTY is `printf …; exec cat` on the test daemon; the project stays in `discovery`, where
// the cascade is off, so moving a card dispatches no worker. Every wait is a bounded poll.

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
	"github.com/Ppvnx/StackBoard_Server/schema"
)

// eventsV2FrameKeys is every field the v2 envelope declares, so a new one cannot appear unnoticed.
var eventsV2FrameKeys = []string{"change", "data", "event", "id", "project_id", "resource"}

func TestEventsV2(t *testing.T) {
	fixture := SeedFixture(t, "M0-F17 events fixture", "backlog")
	Until(t, "the fixture session's replay to reach the host", 30*time.Second, func() bool {
		return strings.Contains(smokeBuffer(t, fixture.RunID).Get("data").Str(), PtyReadyMarker)
	})
	taskID := fixture.Task.Get("id").Int()

	project := API(t, "POST", "/api/v2/projects", J{"title": "M0-F17 events project", "goal": "prove D13 end to end"})
	// A card, built by the Planner's own create_subtask: the endpoint resolves its project from a run
	// row, written straight to SQLite and already `exited`. No PTY is spawned.
	planRun := Exec(t, "INSERT INTO agent_run (task_id, status) VALUES (?, 'exited')", project.Get("id").Int())
	card := API(t, "POST", fmt.Sprintf("/api/mcp/plan?run=%d", planRun), J{
		"action": "create_subtask", "feature_id": "F1", "title": "a card that moves",
		"description": "delivers D13", "verification": "the v2 stream names it a card",
	})
	True(t, !card.Get("id").Null(), "create_subtask failed: %s", card)

	v2 := Subscribe(t, "/api/v2/events")
	legacy := Subscribe(t, "/api/events/stream?pty=1")
	terminal := Dial(t, fmt.Sprintf("/api/runs/%d/ws", fixture.RunID))
	moveTo := func(id int64, column string) { MoveTask(t, id, column) }
	columnChanged := func(id V) func(Frame) bool {
		return func(f Frame) bool {
			return f.Data.Get("event").Str() == "task.column_changed" && f.Data.Get("id").Is(id)
		}
	}
	sortedKeys := func(v V) []string { return v.Keys() }

	t.Run("/api/v2/events", func(t *testing.T) {
		t.Run("opens with a readiness handshake", func(t *testing.T) {
			ping := v2.WaitFor(t, "the readiness ping", func(f Frame) bool { return f.Type == "ping" })
			Eq(t, ping.Data, J{"ready": true})
		})

		t.Run("names the changed v2 resource when a task moves column", func(t *testing.T) {
			moveTo(taskID, "in_progress")
			frame := v2.WaitFor(t, "the task's column change", columnChanged(fixture.Task.Get("id")))
			// The SSE event NAME is the resource, so a client subscribes by what it renders.
			Eq(t, frame.Type, "task")
			Eq(t, sortedKeys(frame.Data), eventsV2FrameKeys)
			Eq(t, frame.Data.Get("resource"), "task")
			Eq(t, frame.Data.Get("id"), taskID)
			Eq(t, frame.Data.Get("change"), "updated")
			True(t, frame.Data.Get("project_id").Null(), "an ordinary task belongs to no project")
			// The bus payload rides along verbatim.
			Eq(t, frame.Data.Get("data", "column"), "in_progress")
			Eq(t, frame.Data.Get("data", "from"), "backlog")
			Eq(t, Get(t, fmt.Sprintf("/api/v2/tasks/%d", taskID)).Get("column_id"), "in_progress")
		})

		t.Run("names an orchestrator card a card, with the project needed to refetch it", func(t *testing.T) {
			moveTo(card.Get("id").Int(), "in_progress")
			frame := v2.WaitFor(t, "the card's state change", columnChanged(card.Get("id")))
			Eq(t, frame.Type, "card", "a card is not addressable as a task in v2")
			Eq(t, frame.Data.Get("resource"), "card")
			Eq(t, frame.Data.Get("id"), card.Get("id"))
			Eq(t, frame.Data.Get("change"), "updated")
			Eq(t, frame.Data.Get("project_id"), project.Get("id"))
			// `project_id` is load-bearing: it is the ONLY v2 URL that answers for a card.
			detail := Get(t, fmt.Sprintf("/api/v2/projects/%d", frame.Data.Get("project_id").Int()))
			moved := detail.Get("cards").ByID(card.Get("id"))
			True(t, !moved.Null(), "the project the frame named does not hold the card")
			Eq(t, moved.Get("column"), "in_progress")
		})

		t.Run("fans a newly recorded PR out as BOTH a task frame and a pr frame", func(t *testing.T) {
			// recordTaskPr emits ONE bus event (ci.snapshot_changed, kind "pr") that changes TWO v2
			// resources: the task's /ci and the /api/v2/prs collection. Without the `pr` frame an open
			// board never surfaced the PR chip until a restart.
			url := "https://github.com/Acme/StackBoard/pull/999999"
			API(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/prs", taskID), J{"url": url})
			snapshot := func(resource string) func(Frame) bool {
				return func(f Frame) bool {
					return f.Data.Get("event").Str() == "ci.snapshot_changed" && f.Data.Get("resource").Str() == resource
				}
			}
			pr := v2.WaitFor(t, "the pr frame for the recorded PR", snapshot("pr"))
			Eq(t, pr.Type, "pr")
			Eq(t, pr.Data.Get("id"), url, "a pr frame is identified by the PR's URL")
			Eq(t, sortedKeys(pr.Data), eventsV2FrameKeys)
			task := v2.WaitFor(t, "the task frame for the same bus emit", func(f Frame) bool {
				return snapshot("task")(f) && f.Data.Get("id").Is(taskID)
			})
			Eq(t, task.Type, "task", "the task's /ci pane still hears the change")
		})

		t.Run("carries the same task change to the legacy stream, unchanged", func(t *testing.T) {
			// The legacy vocabulary: the bus event name is the SSE event, the payload the raw bus payload —
			// exactly what the v2 frame's `data` carries, one level in.
			old := legacy.WaitFor(t, "the legacy stream's copy of the task move", func(f Frame) bool {
				return f.Type == "task.column_changed" && f.Data.Get("taskId").Is(taskID)
			})
			typed := v2.WaitFor(t, "the v2 copy", columnChanged(fixture.Task.Get("id")))
			Eq(t, old.Data, typed.Data.Get("data"), "both streams carry the same domain payload")
			Eq(t, old.Data, J{"taskId": taskID, "column": "in_progress", "from": "backlog"})
		})

		t.Run("leaves PTY output to the terminal WebSocket and off the v2 stream", func(t *testing.T) {
			marker := "M0F17_EVENTS_MARKER"
			terminal.Send(t, J{"t": "input", "data": marker + "\n"})
			// The terminal transport carries it, with the all-time byte offset a client splices on.
			frames := terminal.WaitFor(t, "the run's output on the terminal WebSocket", func(fs []V) bool {
				for _, f := range fs {
					if f.Get("t").Str() == "data" && strings.Contains(f.Get("data").Str(), marker) {
						return true
					}
				}
				return false
			})
			for _, f := range frames {
				if f.Get("t").Str() == "data" && strings.Contains(f.Get("data").Str(), marker) {
					Eq(t, f.Get("offset").Type(), "number")
				}
			}
			// The legacy stream still carries it too.
			legacy.WaitFor(t, "the legacy stream's pty.data for the same output", func(f Frame) bool {
				return f.Type == "pty.data" && strings.Contains(f.Data.Get("data").Str(), marker)
			})
			// The v2 stream carries none of it — asserted after the other two ALREADY saw the bytes.
			var leaked []string
			for _, f := range v2.Frames() {
				if f.Type == "pty.data" || strings.Contains(f.Data.String(), marker) {
					leaked = append(leaked, f.Type)
				}
			}
			Eq(t, leaked, nil, "PTY output must not be duplicated onto /api/v2/events")
		})

		t.Run("never emits a resource it did not declare", func(t *testing.T) {
			// The contract's enum, read rather than copied: a copy drifts and then fails on a legal resource.
			b, err := schema.V2.ReadFile("v2/events.json")
			if err != nil {
				t.Fatal(err)
			}
			var doc struct {
				Defs struct {
					EventResource struct{ Enum []string } `json:"eventResource"`
				} `json:"$defs"`
			}
			if err := json.Unmarshal(b, &doc); err != nil {
				t.Fatal(err)
			}
			declared := map[string]bool{}
			for _, r := range doc.Defs.EventResource.Enum {
				declared[r] = true
			}
			True(t, len(declared) > 10, "the enum parsed to something plausible")
			var bad []string
			for _, f := range v2.Frames() {
				if f.Type == "ping" {
					continue
				}
				if !declared[f.Type] {
					bad = append(bad, f.Type)
				}
				Eq(t, f.Type, f.Data.Get("resource").Str(), "the SSE event name must be the frame's resource")
				Eq(t, sortedKeys(f.Data), eventsV2FrameKeys, "frame for %s", f.Type)
			}
			Eq(t, bad, nil, "undeclared resource(s) on the wire")
		})
	})
}
