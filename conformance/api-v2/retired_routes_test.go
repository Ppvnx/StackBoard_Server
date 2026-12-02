//go:build conformance

package apiv2

// D7 — the legacy (non-v2) route surface that is RETAINED: every route kept because a caller that is
// NOT a StackBoard client reaches it — the Claude Code hooks, the MCP server, the statusline, the boot
// restore, Slack's and Google's OAuth redirects, the certificate download and the CLI's PTY transport.
//
// Two claims: every retained interface still answers, and — the one that matters — the machine flows
// still work end to end. A 200 from a hook endpoint proves the route is mounted, not the flow, so a
// real fixture session drives its task's column through `agent-hooks`, an MCP `mark_*` call moves it
// again, and the statusline reports context and model — each asserted against what /api/v2 reports
// afterwards. No `claude` is spawned: the fixture session is the harness's echoing shell PTY.
// `/api/restart` is probed for ROUTABILITY only; POSTing it would bounce the host under the suite.
//
// The coverage table that once drove this file (docs/api_v2.md, which lists every retired route too)
// lives with the client now; the retained probes are pinned here instead.

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// retiredStatus answers a request's status without reading its body (/api/events/stream never ends),
// never following a redirect.
func retiredStatus(t *testing.T, method, path string, body any) int {
	t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(Request(t, method, path, body))
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	res.Body.Close()
	return res.StatusCode
}

// retiredProbe is one retained route: where a handler's own miss would be a 404 — indistinguishable
// from "no route here" — it is probed with a method the route does not serve and expects the 405
// only a mounted route can produce.
type retiredProbe struct {
	route, method, path string
	body                any
	want                []int
}

var retiredProbes = []retiredProbe{
	// Claude Code hooks (curl'd by the agent).
	{"agent-hooks/[event]", "POST", "/api/agent-hooks/SessionStart", J{}, []int{200}},
	{"aux-hooks/[event]", "POST", "/api/aux-hooks/Stop", J{}, []int{200}},
	{"manager-hooks/[event]", "POST", "/api/manager-hooks/Stop", J{}, []int{200}},
	// The statusline.
	{"runs/context", "POST", "/api/runs/context", J{"tokens": 1}, []int{200}},
	{"runs/model", "POST", "/api/runs/model", J{"modelId": "probe"}, []int{200}},
	// The StackBoard MCP server: writes that resolve their project from ?run= / cwd, so a bare POST
	// answers 400 or 404 — and a 404 proves nothing. A method none of them serves does.
	{"mcp/action-result", "DELETE", "/api/mcp/action-result", nil, []int{405}},
	{"mcp/audit", "DELETE", "/api/mcp/audit", nil, []int{405}},
	{"mcp/blocked", "DELETE", "/api/mcp/blocked", nil, []int{405}},
	{"mcp/design", "DELETE", "/api/mcp/design", nil, []int{405}},
	{"mcp/pastebin", "DELETE", "/api/mcp/pastebin", nil, []int{405}},
	{"mcp/plan", "DELETE", "/api/mcp/plan", nil, []int{405}},
	{"mcp/pr-review", "DELETE", "/api/mcp/pr-review", nil, []int{405}},
	{"mcp/prd", "DELETE", "/api/mcp/prd", nil, []int{405}},
	{"mcp/review-round", "DELETE", "/api/mcp/review-round", nil, []int{405}},
	{"mcp/slack", "DELETE", "/api/mcp/slack", nil, []int{405}},
	{"mcp/verify", "DELETE", "/api/mcp/verify", nil, []int{405}},
	// The boot restore: idempotent, it re-attaches live PTYs (SeedRun calls it for that reason).
	{"internal/restore", "POST", "/api/internal/restore", nil, []int{200}},
	// GET, never POST: a POST would bounce the host this suite is talking to.
	{"restart", "GET", "/api/restart", nil, []int{405}},
	// Slack's OAuth redirect target: a 302 to the broker, or 503 when the host names none — both the
	// route's own answer.
	{"slack/oauth/callback", "GET", "/api/slack/oauth/callback", nil, []int{302, 503}},
	// Google's OAuth redirect target: with no ?code= it answers 400 and a page saying so.
	{"google/oauth/callback", "GET", "/api/google/oauth/callback", nil, []int{400}},
	// The CLI's terminal transport.
	{"events/stream", "GET", "/api/events/stream", nil, []int{200}},
	{"runs/[id]/buffer", "GET", "/api/runs/{run}/buffer", nil, []int{200}},
	{"runs/[id]/feedback", "POST", "/api/runs/{run}/feedback", J{"data": ""}, []int{200}},
}

func TestRetiredRoutes(t *testing.T) {
	fixture := SeedFixture(t, "D7 retirement fixture", "in_progress")
	taskID := fixture.Task.Get("id").Int()
	// The Slack callback's whole job is a 302 to the broker, and the generic defaults name none —
	// give it one to bounce to. Never fetched: the probe does not follow redirects.
	Status(t, Do(t, "PATCH", "/api/v2/settings", J{"slack": J{"oauth_broker_url": "http://broker.invalid/v1"}}), 200)
	t.Cleanup(func() { Do(t, "PATCH", "/api/v2/settings", J{"slack": J{"oauth_broker_url": ""}}) })

	t.Run("D7: the retained machine interfaces", func(t *testing.T) {
		for _, p := range retiredProbes {
			t.Run(p.route+" still answers", func(t *testing.T) {
				path := strings.ReplaceAll(p.path, "{run}", fmt.Sprint(fixture.RunID))
				status := retiredStatus(t, p.method, path, p.body)
				ok := false
				for _, w := range p.want {
					ok = ok || status == w
				}
				True(t, ok, fmt.Sprintf("%s %s answered %d, not %v; 404 would mean the route is gone", p.method, path, status, p.want))
			})
		}

		t.Run("lan-https/cert still answers", func(t *testing.T) {
			// 200 with the certificate when the machine has one, and the route's OWN 404 sentence when
			// it does not — never a bare route-not-found.
			r := Do(t, "GET", "/api/lan-https/cert", nil)
			if r.Status == 200 {
				Match(t, r.Header.Get("content-type"), `x-x509-ca-cert`)
				return
			}
			Eq(t, r.Status, 404)
			Match(t, r.Text, `No LAN certificate found`, "that 404 is not the route's own")
		})
	})

	t.Run("D7: the machine flows still drive the board", func(t *testing.T) {
		column := func() string { return Get(t, fmt.Sprintf("/api/v2/tasks/%d", taskID)).Get("column_id").Str() }
		agentState := func(state, reason string) Res {
			return Do(t, "POST", fmt.Sprintf("/api/agent-hooks/AgentState?run=%d", fixture.RunID), J{"state": state, "reason": reason})
		}

		t.Run("moves the task's column through the Claude Code hook endpoint", func(t *testing.T) {
			// `AgentState` is the one branch of this route that transitions deterministically, and the
			// branch every mark_* rides. Park it somewhere it is NOT already.
			Eq(t, column(), "in_progress", "the fixture starts in progress")
			Eq(t, agentState("in_testing", "running the suite").Status, 200)
			Eq(t, column(), "in_testing", "the hook did not move the lane")
			task := Get(t, fmt.Sprintf("/api/v2/tasks/%d", taskID))
			Eq(t, task.Get("judge_last_source"), "agent", "the move must be attributed to the agent")
			Match(t, task.Get("judge_last_reason").Str(), `running the suite`)
		})

		t.Run("moves it again through an MCP mark_* call", func(t *testing.T) {
			// `mark_in_review` is exactly this POST — the MCP tool has no other transport.
			Eq(t, agentState("in_review", "opened the PR").Status, 200)
			Eq(t, column(), "in_review")
		})

		t.Run("refuses a state that is not a board lane, leaving the task where it was", func(t *testing.T) {
			Eq(t, agentState("not_a_column", "nonsense").Status, 200, "a hook never fails the agent's turn")
			Eq(t, column(), "in_review", "an unknown state must be a no-op")
		})

		t.Run("lands an old session's mark_blocked in Awaiting User Action — Blocked is the user's lane", func(t *testing.T) {
			// `mark_blocked` is withdrawn; a session started before still has the tool, so its call
			// must land where the user can act.
			Eq(t, agentState("blocked", "waiting on the platform team").Status, 200)
			Eq(t, column(), "awaiting_user_action")
			Match(t, Get(t, fmt.Sprintf("/api/v2/tasks/%d", taskID)).Get("judge_last_reason").Str(), `waiting on the platform team`)
		})

		t.Run("records the statusline's context report on the run", func(t *testing.T) {
			tokens := Get(t, fmt.Sprintf("/api/v2/runs/%d", fixture.RunID)).Get("context_tokens").Int() + 12_345
			Eq(t, Do(t, "POST", fmt.Sprintf("/api/runs/context?run=%d", fixture.RunID), J{"cwd": "/nowhere", "tokens": tokens}).Status, 200)
			Eq(t, Get(t, fmt.Sprintf("/api/v2/runs/%d", fixture.RunID)).Get("context_tokens"), tokens, "the statusline's report never reached the run row")
		})

		t.Run("accepts the statusline's model report and leaves an unknown model alone", func(t *testing.T) {
			launcher := Get(t, fmt.Sprintf("/api/v2/tasks/%d", taskID)).Get("launcher_name")
			r := Do(t, "POST", fmt.Sprintf("/api/runs/model?run=%d", fixture.RunID), J{"cwd": "/nowhere", "modelId": "no-launcher-claims-this", "modelName": "Nothing"})
			Eq(t, r.Status, 200)
			Eq(t, Get(t, fmt.Sprintf("/api/v2/tasks/%d", taskID)).Get("launcher_name"), launcher, "a model no configured launcher claims must not swap the task's launcher")
		})
	})
}
