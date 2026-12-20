package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type handler = func(context.Context, map[string]any) *sdk.CallToolResult

// handlers are the tools' relays, by name — each the TS handler's request and its result wording.
func (h *relay) handlers() map[string]handler {
	m := map[string]handler{}
	for _, st := range []string{"awaiting_user_action", "awaiting_feedback", "in_review", "in_testing", "obsolete", "pending_done"} {
		m["mark_"+st] = h.markState(st)
	}

	m["read_from_stack_clipboard"] = func(ctx context.Context, _ map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodGet, h.url("/api/mcp/pastebin", h.cfg.Cwd), nil)
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult(fmt.Sprintf("Failed to read StackBoard clipboard (HTTP %d).", r.status))
		}
		content, _ := r.data["content"].(string)
		if content == "" {
			content = "(clipboard is empty)"
		}
		return result(content)
	}
	m["write_to_stack_clipboard"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodPost, h.url("/api/mcp/pastebin", h.cfg.Cwd), obj(a, "content").with("cwd", h.cfg.Cwd))
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult(fmt.Sprintf("Failed to write StackBoard clipboard (HTTP %d).", r.status))
		}
		return result("Clipboard updated.")
	}

	m["slack_post"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodPost, h.url("/api/mcp/slack", h.sessionCwd()),
			obj(a, "text", "channel", "thread_ts").with("cwd", h.sessionCwd()))
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Failed to post to Slack: " + r.errOnly() + ".")
		}
		where := ""
		if truthy(r.data["channel"]) {
			where = " to " + jsString(r.data["channel"])
		}
		if truthy(r.data["queued"]) {
			asID := ""
			if truthy(r.data["id"]) {
				asID = " (id " + jsString(r.data["id"]) + ")"
			}
			return result("Queued to post to Slack" + where + asID + " — it sends once the user approves it in " +
				"StackBoard's Send queue. It will not go out on its own; check_outbound_status " +
				"says whether it was approved, cancelled or failed.")
		}
		link := ""
		if truthy(r.data["permalink"]) {
			link = " (" + jsString(r.data["permalink"]) + ")"
		}
		return result("Posted to Slack" + where + link + ".")
	}

	m["email_post"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodPost, h.url("/api/v2/gmail/enqueue", h.sessionCwd()),
			obj(a, "thread", "text").with("cwd", h.sessionCwd()))
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Failed to queue the email reply: " + r.errMsg() + ".")
		}
		return result("Queued a reply to " + orStr(r.data["to"], "the thread") +
			" — it sends once the user approves it on StackBoard's Email page.")
	}

	m["pr"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodPost, h.url("/api/v2/prs/act", h.cfg.Cwd), obj(a).with("cwd", h.cfg.Cwd))
		if err != nil {
			return errorResult("Failed to reach StackBoard (" + err.Error() + "). The PR was NOT touched — retry rather than reaching for a shell command.")
		}
		if !r.ok() {
			return errorResult("pr(" + jsString(a["action"]) + ") refused: " + r.errMsg())
		}
		return result(orStr(r.data["message"], "Done."))
	}

	m["queue_pr_comment"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodPost, h.url("/api/v2/pr-comments/enqueue", h.cfg.Cwd),
			obj(a, "pr_url", "body", "path", "line", "side", "action", "approve").with("cwd", h.cfg.Cwd))
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Failed to queue PR comment: " + r.errMsg() + ".")
		}
		action := "comment"
		if a["action"] != nil {
			action = jsString(a["action"])
		} else if a["approve"] == true {
			action = "approve"
		}
		id := ""
		if truthy(r.data["id"]) {
			id = " (id " + jsString(r.data["id"]) + ")"
		}
		return result("Queued a PR " + strings.Replace(action, "_", " ", 1) + id + " — it reaches GitHub once the user approves it in " +
			"StackBoard's review queue. check_outbound_status says whether it was approved, " +
			"cancelled or failed.")
	}

	m["check_outbound_status"] = func(ctx context.Context, _ map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodGet, h.url("/api/v2/outbound", h.cfg.Cwd), nil)
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Failed to read outbound status: " + r.errMsg() + ".")
		}
		items, _ := r.data["items"].([]any)
		if len(items) == 0 {
			return result("Nothing queued — this task has sent nothing outward.")
		}
		lines := make([]string, len(items))
		for i, it := range items {
			row, _ := it.(map[string]any)
			lines[i] = outboundLine(row)
		}
		return result(strings.Join(lines, "\n"))
	}

	m["list_sessions"] = func(ctx context.Context, _ map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodGet, h.url("/api/v2/session-messages/peers", h.cfg.Cwd), nil)
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Failed to list the sessions: " + r.errMsg() + ".")
		}
		items, _ := r.data["items"].([]any)
		if len(items) == 0 {
			return result("No other session is live right now. message_session still reaches a task by its id — its session is resumed to read it.")
		}
		lines := make([]string, len(items))
		for i, it := range items {
			p, _ := it.(map[string]any)
			state := "idle"
			if p["working"] == true {
				state = "working"
			}
			lines[i] = "task " + jsString(p["task_id"]) + " " + jsString(p["key"]) + " — " + jsString(p["title"]) + " · " +
				jsString(p["column"]) + " · " + orStr(p["harness"], "unknown harness") + " · " + state
			if prompt, _ := p["last_prompt"].(string); strings.TrimSpace(prompt) != "" {
				prompt = strings.TrimSpace(wsRun.ReplaceAllString(prompt, " "))
				if utf16Len(prompt) > 160 {
					prompt = head16(prompt, 160) + "…"
				}
				lines[i] += "\n    last prompt: " + prompt
			}
		}
		return result(strings.Join(lines, "\n"))
	}

	m["read_session"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodGet, h.url("/api/v2/session-messages/peers/"+jsString(a["task"]), h.cfg.Cwd), nil)
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Failed to read task " + jsString(a["task"]) + ": " + r.errMsg() + ".")
		}
		return result(orStr(r.data["context"], "Nothing to read on task "+jsString(a["task"])+"."))
	}

	m["message_session"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodPost, h.url("/api/v2/session-messages", h.cfg.Cwd),
			obj(a, "to", "message").with("cwd", h.cfg.Cwd))
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Failed to queue the message: " + r.errMsg() + ".")
		}
		return result("Queued a message to " + orStr(r.data["target"], "task "+jsString(a["to"])) + paren("id "+jsString(r.data["id"])) +
			" — it reaches that session once the user approves it and the session is idle. It will not go out on its own; " +
			"check_outbound_status says whether it was approved, cancelled or failed. Do not wait for an answer: finish your turn.")
	}

	m["cancel_outbound"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		kind := jsString(a["kind"])
		r, err := h.do(ctx, http.MethodPost, h.url("/api/v2/outbound/cancel", h.cfg.Cwd), obj(a, "kind", "id"))
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Could not cancel that " + kind + " row: " + r.errMsg() + ".")
		}
		return result("Cancelled the " + kind + " " + orStr(r.data["action"], "row") + " (id " + jsString(a["id"]) + ") — it will not send.")
	}

	m["track_pr"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodPost, h.url("/api/v2/prs/track", h.cfg.Cwd), obj(a, "url").with("cwd", h.cfg.Cwd))
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Failed to track the PR: " + r.errMsg() + ".")
		}
		return result("Tracking " + orStr(r.data["url"], jsString(a["url"])) + " on this task.")
	}

	m["jira_propose"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		kind := jsString(a["kind"])
		r, err := h.do(ctx, http.MethodPost, h.url("/api/v2/jira/propose", h.cfg.Cwd),
			obj(a, "kind", "body", "parent", "jira_key").with("cwd", h.cfg.Cwd))
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Could not queue that " + kind + ": " + r.errMsg() + ".")
		}
		key := jsUndef(r.data["jira_key"])
		if truthy(r.data["duplicate"]) {
			return result("That " + kind + " is already queued for " + key + " — not queued twice.")
		}
		if kind == "create" {
			return result("Queued a NEW issue under " + key + " — it is created once the user approves it.")
		}
		return result("Queued a " + kind + " change on " + key + " — it lands once the user approves it.")
	}

	m["suggest_meet_questions"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodPost, h.url("/api/v2/meet/suggestions", ""), obj(a, "questions"))
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Failed to hand over the suggestions: " + r.errMsg() + ".")
		}
		qs, _ := a["questions"].([]any)
		n := 0
		for _, q := range qs {
			if m, ok := q.(map[string]any); ok {
				if s, _ := m["text"].(string); strings.TrimSpace(s) != "" {
					n++
				}
			}
		}
		if n == 0 {
			return result("Bubble cleared — nothing to add.")
		}
		return result(fmt.Sprintf("BBot is showing %d suggestion%s.", n, plural(n)))
	}

	m["generate_image"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodPost, h.cfg.HookBase+"/api/v2/google-flow/images"+h.runQuery(), obj(a).with("cwd", h.cfg.Cwd))
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Image generation failed: " + r.errMessageOnly() + ".")
		}
		if !truthy(r.data["ok"]) {
			return errorResult("Image generation failed: " + jsUndef(r.data["detail"]))
		}
		return result("Saved " + jsUndef(r.data["path"]) + " (" + jsUndef(r.data["detail"]) + ").")
	}

	m["share_file"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodPost, h.cfg.HookBase+"/api/v2/files"+h.runQuery(), obj(a, "path", "title", "note").with("cwd", h.cfg.Cwd))
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Could not share it: " + r.errMessageOnly() + ".")
		}
		return result("Shared " + jsUndef(r.data["path"]) + " — it is in the user's Files tab.")
	}

	m["propose_action_items"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		r, err := h.do(ctx, http.MethodPost, h.url("/api/v2/action-items", ""), obj(a, "items"))
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Failed to file the action items: " + r.errMsg() + ".")
		}
		items, _ := r.data["items"].([]any)
		if n := len(items); n > 0 {
			return result(fmt.Sprintf("Filed %d action item%s — the user decides on the Action Items screen.", n, plural(n)))
		}
		return result("Nothing filed.")
	}

	// ── orchestrator stage tools (STACKBOARD_ORCHESTRATOR=1) ──
	m["finalize_prd"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		body := obj(a, "deliverables", "phases").with("cwd", h.cfg.Cwd)
		if truthy(a["prd"]) {
			body["prd"] = a["prd"]
		}
		r, err := h.do(ctx, http.MethodPost, h.url("/api/mcp/prd", h.cfg.Cwd), body)
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Failed to finalize PRD: " + r.errOnly() + ".")
		}
		return result("PRD finalized" + paren(r.data["path"]) + ". The project is now in the Planning stage.")
	}
	m["finalize_design"] = func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		body := obj(a).with("cwd", h.cfg.Cwd)
		delete(body, "design")
		if truthy(a["design"]) {
			body["design"] = a["design"]
		}
		r, err := h.do(ctx, http.MethodPost, h.url("/api/mcp/design", h.cfg.Cwd), body)
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult("Failed to finalize design: " + r.errOnly() + ".")
		}
		return result("UI design finalized" + paren(r.data["path"]) + ". It is now the project's UI contract.")
	}
	m["finish_review_round"] = h.stage("/api/mcp/review-round", "Failed to finish review round", "Review round recorded.", nil, "phases")
	m["create_subtask"] = h.stage("/api/mcp/plan", "Failed to create card", "Card created.", map[string]any{"action": "create_subtask"},
		"feature_id", "title", "description", "verification", "depends_on", "delivers", "card_type", "taste_gate")
	m["finalize_plan"] = h.stage("/api/mcp/plan", "Failed to finalize plan", "Plan finalized.", map[string]any{"action": "finalize"}, "spec")
	m["report_pr_review"] = h.stage("/api/mcp/pr-review", "Failed to report PR review", "Review recorded.", nil,
		"approved", "summary", "reason", "skip_verification", "confidence")
	m["report_verification"] = h.stage("/api/mcp/verify", "Failed to report verification", "Verdict recorded.", nil,
		"passed", "summary", "evidence_paths", "confidence")
	m["report_blocked"] = h.stage("/api/mcp/blocked", "Failed to report blocker", "Blocker recorded.", nil,
		"type", "label", "pr_url", "probe", "question")
	m["report_action_result"] = h.stage("/api/mcp/action-result", "Failed to report action result", "Action recorded.", nil, "summary")
	m["finish_audit"] = h.stage("/api/mcp/audit", "Failed to finish audit", "Audit recorded.", nil, "delivered", "report")
	return m
}

// markState is postState: POST /api/agent-hooks/AgentState {cwd, state, reason}, pinned by ?run= when
// stamped (robust when this server's cwd is not the worktree — Codex spawns its MCP children elsewhere).
func (h *relay) markState(state string) handler {
	return func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		u := h.cfg.HookBase + "/api/agent-hooks/AgentState"
		if h.runOK() {
			u += "?run=" + h.cfg.RunID
		}
		reason := jsString(a["reason"])
		r, err := h.do(ctx, http.MethodPost, u, map[string]any{"cwd": h.cfg.Cwd, "state": state, "reason": reason})
		if err != nil {
			return errorResult("Failed to reach StackBoard (" + err.Error() + "). Continue anyway.")
		}
		if !r.ok() {
			return errorResult(fmt.Sprintf("Failed to set task state to %s (HTTP %d). Continue anyway.", state, r.status))
		}
		return result("Task state set to " + state + ": " + reason)
	}
}

// stage is an orchestrator stage tool: POST {cwd, extra…, fields…}, the host's message or a default.
func (h *relay) stage(path, failure, done string, extra map[string]any, fields ...string) handler {
	return func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		body := obj(a, fields...).with("cwd", h.cfg.Cwd)
		for k, v := range extra {
			body[k] = v
		}
		r, err := h.do(ctx, http.MethodPost, h.url(path, h.cfg.Cwd), body)
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult(failure + ": " + r.errOnly() + ".")
		}
		return result(orStr(r.data["message"], done))
	}
}

// extensionHandler relays a loaded extension's tool: POST /api/v2/extensions/{ext}/tools/{name}
// {input, cwd} → {content, is_error?}.
func (h *relay) extensionHandler(ext, name string) handler {
	return func(ctx context.Context, a map[string]any) *sdk.CallToolResult {
		u := h.cfg.HookBase + "/api/v2/extensions/" + url.PathEscape(ext) + "/tools/" + url.PathEscape(name) + "?"
		if h.runOK() {
			u += "run=" + h.cfg.RunID
		}
		r, err := h.do(ctx, http.MethodPost, u, obj(nil).with("input", a).with("cwd", h.sessionCwd()))
		if err != nil {
			return unreachable(err)
		}
		if !r.ok() {
			return errorResult(name + " failed: " + r.errMessageOnly() + ".")
		}
		out := result(jsString(orEmpty(r.data["content"])))
		out.IsError = truthy(r.data["is_error"])
		return out
	}
}

func (h *relay) runQuery() string {
	if h.runOK() {
		return "?run=" + h.cfg.RunID
	}
	return ""
}

// outboundLine is one queued row as a line an agent can read. fire_at is the point of the suffix: null
// means approval-only (it goes nowhere until the user acts), a timestamp means the sweep sends it.
func outboundLine(row map[string]any) string {
	status := jsUndef(row["status"])
	when := ""
	if status == "pending" {
		if truthy(row["fire_at"]) {
			ms, _ := row["fire_at"].(float64)
			when = " — auto-sends " + time.UnixMilli(int64(ms)).UTC().Format("2006-01-02T15:04:05.000Z") + " unless cancelled"
		} else {
			when = " — awaiting approval, will NOT send on its own"
		}
	}
	why := ""
	if truthy(row["error"]) {
		why = " — " + jsString(row["error"])
	}
	body, _ := row["body"].(string)
	body = strings.TrimSpace(wsRun.ReplaceAllString(body, " "))
	snippet := body
	if utf16Len(body) > 120 {
		snippet = head16(body, 120) + "…"
	}
	return fmt.Sprintf("[%s] %s %s → %s (id %s)%s%s\n    %s", status, jsUndef(row["kind"]), jsUndef(row["action"]),
		jsUndef(row["target"]), jsUndef(row["id"]), when, why, snippet)
}

var wsRun = regexp.MustCompile(`\s+`)

// ── helpers ─────────────────────────────────────────────────────────────────

// body is a request body; a key whose value is absent is never sent (JSON.stringify drops undefined).
type body map[string]any

// obj picks keys from the parsed args (all of them when none are named).
func obj(a map[string]any, keys ...string) body {
	out := body{}
	if len(keys) == 0 {
		for k, v := range a {
			out[k] = v
		}
		return out
	}
	for _, k := range keys {
		if v, ok := a[k]; ok {
			out[k] = v
		}
	}
	return out
}

// with sets k unless v is "" (an undefined cwd).
func (b body) with(k string, v any) body {
	if s, ok := v.(string); ok && s == "" {
		return b
	}
	b[k] = v
	return b
}

func paren(v any) string {
	if truthy(v) {
		return " (" + jsString(v) + ")"
	}
	return ""
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// orStr is `v ?? def` rendered.
func orStr(v any, def string) string {
	if v == nil {
		return def
	}
	return jsString(v)
}

// jsUndef renders a value a template literal would: undefined/null print as such.
func jsUndef(v any) string {
	if v == nil {
		return "undefined"
	}
	return jsString(v)
}

func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case float64:
		return t != 0 && !math.IsNaN(t)
	case json.Number:
		f, _ := t.Float64()
		return f != 0
	}
	return true
}

// jsString is String(v) for a JSON value.
func jsString(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return t.String()
		}
		return jsString(f)
	case float64:
		if math.Abs(t) >= 1e21 {
			return strconv.FormatFloat(t, 'g', -1, 64)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case []any:
		parts := make([]string, len(t))
		for i, e := range t {
			if e != nil {
				parts[i] = jsString(e)
			}
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(b.Bytes()), nil
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func head16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}
