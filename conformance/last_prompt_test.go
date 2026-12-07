//go:build conformance

package conformance_test

// The "Last prompt" bar holds what the session was last ASKED to do.
//
// Three things submit a prompt and fire `UserPromptSubmit`: the user typing, StackBoard injecting on
// their behalf (Auto Start, an orchestrator kickoff), and the HARNESS waking the agent with a
// `<task-notification>` block when a `run_in_background` command finishes. The first two are asks and
// belong in the bar; the third is bookkeeping nobody wrote, and it buried the real ask behind a wall of
// tool-use ids and output paths.
//
// `/clear` is the other half: the conversation is gone, so the prompt that described it is gone too.
//
// Driven through the real hook sinks — `/api/agent-hooks/<event>?run=` for the managed run,
// `/api/aux-hooks/<event>?aux=` for a pane — because the filter and the clear each live in one half
// of a two-file seam. (A Terminal-page chat pane's /clear is the same sink with ?chat=; its hook file
// is pinned by internal/hooks' golden.)

import (
	"fmt"
	"strings"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// lastPromptNotification is a real background-task notification, as the harness submits it.
var lastPromptNotification = strings.Join([]string{
	"<task-notification>",
	"  <task-id>b8t8x6ys6</task-id>",
	"  <tool-use-id>toolu_01V7C3Lgvp138YwPUmk6cUjU</tool-use-id>",
	"  <status>completed</status>",
	`  <summary>Background command "stackboard test" completed (exit code 0)</summary>`,
	"</task-notification>",
}, "\n")

// lastPromptAgentMessage is a subagent's message back to its parent, as the harness submits it.
const lastPromptAgentMessage = "<agent-message from=\"a9ddb10fd53b52243\">\nShared UI is committed.\n</agent-message>"

// lastPromptCrossSession is another session's SendMessage, as the harness submits it — the filter
// takes ANY leading <tag>…</tag> block, so the next wrapper the harness invents is covered too.
const lastPromptCrossSession = "<cross-session-message from=\"uds:/tmp/cc-socks/98482.sock\" from-name=\"spare-deploy-7\">\nDeployed.\n</cross-session-message>"

func TestLastPrompt(t *testing.T) {
	fixture := SeedFixture(t, "Last prompt fixture", "")
	task := fixture.Task.Get("id").Int()
	// A `shell` pane: a login shell, not an agent — but it owns the same aux_session row and the same
	// hook sink a `claude` pane does.
	aux := API(t, "POST", "/api/v2/aux-sessions", J{"task_id": task, "kind": "shell", "label": "Last prompt pane"}).Get("id").Int()
	t.Cleanup(func() { Do(t, "DELETE", fmt.Sprintf("/api/v2/aux-sessions/%d", aux), nil) })

	runHook := func(event string, runID int64, body J) {
		t.Helper()
		Do(t, "POST", fmt.Sprintf("/api/agent-hooks/%s?run=%d", event, runID), body)
	}
	auxHook := func(event string, body J) {
		t.Helper()
		Do(t, "POST", fmt.Sprintf("/api/aux-hooks/%s?aux=%d", event, aux), body)
	}
	taskPrompt := func() V { return Get(t, fmt.Sprintf("/api/v2/tasks/%d", task)).Get("last_user_prompt") }
	auxPrompt := func() V { return Get(t, fmt.Sprintf("/api/v2/aux-sessions/%d", aux)).Get("last_user_prompt") }

	t.Run("the managed run's bar", func(t *testing.T) {
		t.Run("shows what the user typed", func(t *testing.T) {
			runHook("UserPromptSubmit", fixture.RunID, J{"prompt": "fix the paste wrap"})
			Eq(t, taskPrompt(), "fix the paste wrap")
		})
		t.Run("ignores the harness's background-task notification", func(t *testing.T) {
			runHook("UserPromptSubmit", fixture.RunID, J{"prompt": lastPromptNotification})
			Eq(t, taskPrompt(), "fix the paste wrap", "a notification nobody wrote must leave the real ask standing")
		})
		t.Run("ignores a subagent's <agent-message>", func(t *testing.T) {
			runHook("UserPromptSubmit", fixture.RunID, J{"prompt": lastPromptAgentMessage})
			Eq(t, taskPrompt(), "fix the paste wrap")
		})
		t.Run("ignores another session's <cross-session-message>", func(t *testing.T) {
			runHook("UserPromptSubmit", fixture.RunID, J{"prompt": lastPromptCrossSession})
			Eq(t, taskPrompt(), "fix the paste wrap")
		})
		t.Run("keeps the prompt through /compact — the conversation is summarized, not gone", func(t *testing.T) {
			runHook("SessionStart", fixture.RunID, J{"source": "compact"})
			Eq(t, taskPrompt(), "fix the paste wrap")
		})
		t.Run("drops the prompt on /clear", func(t *testing.T) {
			runHook("SessionStart", fixture.RunID, J{"source": "clear"})
			Eq(t, taskPrompt(), nil)
		})
	})

	t.Run("a pane's own bar", func(t *testing.T) {
		t.Run("shows what the user typed into the pane", func(t *testing.T) {
			auxHook("UserPromptSubmit", J{"prompt": "refactor the parser"})
			Eq(t, auxPrompt(), "refactor the parser")
		})
		t.Run("ignores the harness's background-task notification", func(t *testing.T) {
			auxHook("UserPromptSubmit", J{"prompt": lastPromptNotification})
			Eq(t, auxPrompt(), "refactor the parser")
		})
		t.Run("ignores a subagent's <agent-message>", func(t *testing.T) {
			auxHook("UserPromptSubmit", J{"prompt": lastPromptAgentMessage})
			Eq(t, auxPrompt(), "refactor the parser")
		})
		t.Run("ignores another session's <cross-session-message>", func(t *testing.T) {
			auxHook("UserPromptSubmit", J{"prompt": lastPromptCrossSession})
			Eq(t, auxPrompt(), "refactor the parser")
		})
		t.Run("survives a SessionStart that is not a clear", func(t *testing.T) {
			auxHook("SessionStart", J{"source": "resume"})
			Eq(t, auxPrompt(), "refactor the parser")
		})
		t.Run("drops the prompt on /clear", func(t *testing.T) {
			auxHook("SessionStart", J{"source": "clear"})
			Eq(t, auxPrompt(), nil)
		})
	})

	t.Run("the bar's ↑/↓ history", func(t *testing.T) {
		t.Run("lists one task's prompts, newest first, and scopes the total to it", func(t *testing.T) {
			other := SeedFixture(t, "Last prompt history neighbour", "")
			runHook("UserPromptSubmit", other.RunID, J{"prompt": "not mine"})
			// The /clear above dropped this task's log, so its history starts here.
			for _, p := range []string{"fix the paste wrap", lastPromptNotification, lastPromptAgentMessage, lastPromptCrossSession, "then ship it"} {
				runHook("UserPromptSubmit", fixture.RunID, J{"prompt": p})
			}
			page := Get(t, fmt.Sprintf("/api/v2/user-prompts?task_id=%d", task))
			var prompts []string
			for _, p := range page.Get("items").Arr() {
				prompts = append(prompts, p.Get("prompt").Str())
			}
			Eq(t, prompts, []string{"then ship it", "fix the paste wrap"}, "the task's own prompts, newest first — no neighbour, no notification, no agent message")
			Eq(t, page.Get("total"), 2)
		})
	})
}
