// Package mcp is `stackboard mcp agent-state` — the per-session stdio MCP server that gives an agent its
// StackBoard tools (mcp-servers/agent-state/server.mjs) — and the host's /api/mcp/* machine routes those
// tools call. Every tool is a thin HTTP relay back into the host, pinned to the session by
// $STACKBOARD_RUN_ID (and its cwd); structured state never comes from the terminal.
//
// The tool table (names, titles, descriptions, input schemas) is tools.json: the TS server's own
// tools/list, byte for byte — the descriptions are prompts. What varies per session is computed here: a
// switched-off bundled extension WITHDRAWS the tool it owns (and the descriptions that name it), a chat
// session gets only the task-free tools, the orchestrator tools need STACKBOARD_ORCHESTRATOR=1, the meeting
// copilot's need STACKBOARD_MEET=1, and the
// loaded extensions CONTRIBUTE tools of their own.
package mcp

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed tools.json
var toolsJSON []byte

// Config is the session the server serves, read from its env (ConfigFromEnv).
type Config struct {
	HookBase     string // HOOK_BASE_URL
	RunID        string // STACKBOARD_RUN_ID — used only when all digits
	Chat         bool   // STACKBOARD_CHAT_ID set: a Terminal-page chat, no task
	Orchestrator bool   // STACKBOARD_ORCHESTRATOR=1
	Meet         bool   // STACKBOARD_MEET=1: the meeting copilot
	Remote       bool   // `agent-state --remote`: an SSH session, offered no tool that names a host path
	Cwd          string // the session's cwd (claude spawns this server in it)
	HTTP         *http.Client
}

// ConfigFromEnv reads the session's env, as the TS server does.
func ConfigFromEnv() Config {
	base := os.Getenv("HOOK_BASE_URL")
	if _, set := os.LookupEnv("HOOK_BASE_URL"); !set {
		base = "http://localhost:8442"
	}
	// The kernel's cwd, as Node's process.cwd() reports it — never $PWD, which can name the same dir
	// through a symlink, and the host matches this path against the worktree verbatim.
	cwd, err := syscall.Getwd()
	if err != nil {
		cwd, _ = os.Getwd()
	}
	return Config{HookBase: base, RunID: os.Getenv("STACKBOARD_RUN_ID"), Chat: os.Getenv("STACKBOARD_CHAT_ID") != "",
		Orchestrator: os.Getenv("STACKBOARD_ORCHESTRATOR") == "1", Meet: os.Getenv("STACKBOARD_MEET") == "1", Cwd: cwd}
}

// Run serves the tools over stdio until the client closes stdin (a clean nil) or ctx ends.
func Run(ctx context.Context, cfg Config) error {
	err := NewServer(ctx, cfg).Run(ctx, &sdk.StdioTransport{})
	if err != nil && (ctx.Err() != nil || strings.Contains(err.Error(), "EOF") || strings.Contains(err.Error(), "closed")) {
		return nil
	}
	return err
}

// NewServer builds the server: one startup fetch of the extension tools (3s), then the session's tools.
func NewServer(ctx context.Context, cfg Config) *sdk.Server {
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{}
	}
	h := &relay{cfg: cfg}
	s := sdk.NewServer(&sdk.Implementation{Name: "stackboard-agent-state", Version: "1.0.0"}, nil)
	for _, t := range h.tools(h.fetchExtensions(ctx)) {
		var sch schema
		if err := json.Unmarshal(t.InputSchema, &sch); err != nil {
			log.Printf("[mcp] %s: bad schema: %v", t.Name, err)
			continue
		}
		t := t
		s.AddTool(&sdk.Tool{Name: t.Name, Title: t.Title, Description: t.Description, InputSchema: t.InputSchema},
			func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				args, bad := parseArgs(t.Name, &sch, req.Params.Arguments)
				if bad != "" { // the TS SDK's McpError, as a tool error
					return errorResult("MCP error -32602: " + bad), nil
				}
				return t.handler(ctx, args), nil
			})
	}
	return s
}

// ── the tool table ──────────────────────────────────────────────────────────

type toolDef struct {
	Name        string          `json:"name"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	handler     func(context.Context, map[string]any) *sdk.CallToolResult
}

// orchestratorTools register only with STACKBOARD_ORCHESTRATOR=1 (the stage agents' finish lines).
var orchestratorTools = []string{"finalize_prd", "finalize_design", "finish_review_round", "create_subtask",
	"finalize_plan", "report_pr_review", "report_verification", "report_blocked", "report_action_result", "finish_audit"}

// meetTools register only with STACKBOARD_MEET=1 (the meeting copilot's output channel).
var meetTools = []string{"suggest_meet_questions"}

// hostPathTools name a path on the HOST, which a remote (SSH) session's paths are not: Config.Remote drops them.
var hostPathTools = []string{"share_file", "generate_image"}

// owned are the compiled-in tools a bundled extension owns: switched off, it WITHDRAWS them (`tool()`).
var owned = []string{"slack_post", "email_post", "jira_propose", "generate_image"}

// outward is every outward tool with the queue check_outbound_status names its rows by and the service
// it reaches — a switched-off extension's is not named at all.
var outward = [][3]string{
	{"slack_post", "slack", "Slack"},
	{"queue_pr_comment", "pr_comment", "GitHub"},
	{"email_post", "gmail", "Gmail"},
	{"jira_propose", "jira_update", "Jira"},
	{"message_session", "session_message", "StackBoard"},
}

// extTools is GET /api/v2/extensions/tools: the loaded extensions' tools, and the compiled-in tools a
// switched-off extension (or this task's Tools dialog) withdraws.
type extTools struct {
	Items    []extTool `json:"items"`
	Disabled []string  `json:"disabled"`
}

type extTool struct {
	Name        any             `json:"name"`
	Extension   string          `json:"extension"`
	Description any             `json:"description"`
	Input       json.RawMessage `json:"input"`
}

// fetchExtensions: a host that cannot answer (down, or a remote box with no extensions route) yields
// nil — the full static set, what every session got before extensions existed. A session keeps the list
// it started with.
func (h *relay) fetchExtensions(ctx context.Context) *extTools {
	q := ""
	if h.runOK() {
		q = "?run=" + h.cfg.RunID
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.cfg.HookBase+"/api/v2/extensions/tools"+q, nil)
	if err != nil {
		return nil
	}
	res, err := h.cfg.HTTP.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil
	}
	var raw struct {
		Items    json.RawMessage `json:"items"`
		Disabled []string        `json:"disabled"`
	}
	if json.NewDecoder(res.Body).Decode(&raw) != nil {
		return nil
	}
	var out extTools
	if json.Unmarshal(raw.Items, &out.Items) != nil || out.Items == nil {
		return nil
	}
	out.Disabled = raw.Disabled
	return &out
}

// tools is the session's tool list, in the TS registration order.
func (h *relay) tools(ext *extTools) []toolDef {
	var base []toolDef
	if err := json.Unmarshal(toolsJSON, &base); err != nil {
		panic(err) // embedded at build time
	}
	withdrawn := map[string]bool{}
	if ext != nil {
		for _, d := range ext.Disabled {
			withdrawn[d] = true
		}
	}
	var live [][3]string
	for _, o := range outward {
		if !withdrawn[o[0]] {
			live = append(live, o)
		}
	}
	chatOK := map[string]bool{"slack_post": true, "email_post": true}
	if ext != nil {
		for _, t := range ext.Items {
			if n, ok := t.Name.(string); ok {
				chatOK[n] = true
			}
		}
	}
	keep := func(name string) bool { return !h.cfg.Chat || chatOK[name] }

	handlers := h.handlers()
	var out []toolDef
	for _, t := range base {
		if withdrawn[t.Name] && slices.Contains(owned, t.Name) {
			continue
		}
		if !h.cfg.Orchestrator && slices.Contains(orchestratorTools, t.Name) {
			continue
		}
		if !h.cfg.Meet && slices.Contains(meetTools, t.Name) {
			continue
		}
		if h.cfg.Remote && slices.Contains(hostPathTools, t.Name) {
			continue
		}
		if !keep(t.Name) {
			continue
		}
		t.Description, t.InputSchema = adjust(t, withdrawn, live)
		t.handler = handlers[t.Name]
		out = append(out, t)
	}
	if ext != nil {
		for _, e := range ext.Items {
			name, ok := e.Name.(string)
			if !ok || name == "" || !keep(name) {
				continue
			}
			if slices.ContainsFunc(out, func(t toolDef) bool { return t.Name == name }) {
				// ponytail: TS's registerTool throws on a duplicate and the server dies; skip it instead
				log.Printf("[mcp] extension tool %q collides with a registered tool — skipped", name)
				continue
			}
			out = append(out, toolDef{Name: name, Title: name, Description: jsString(orEmpty(e.Description)),
				InputSchema: shapeSchema(e.Input), handler: h.extensionHandler(e.Extension, name)})
		}
	}
	return out
}

func orEmpty(v any) any {
	if v == nil {
		return ""
	}
	return v
}

// listOf is "a, b and c" / "a, b or c".
func listOf(words []string, last string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " " + last + " " + words[len(words)-1]
}

// adjust rewrites the descriptions (and cancel_outbound's kind enum) that name a tool this session may
// have had withdrawn. tools.json holds the all-on wording; each edit swaps exactly the TS fragment.
func adjust(t toolDef, withdrawn map[string]bool, live [][3]string) (string, json.RawMessage) {
	d, sch := t.Description, t.InputSchema
	names := func(f func(o [3]string) string) []string {
		out := make([]string, len(live))
		for i, o := range live {
			out[i] = f(o)
		}
		return out
	}
	switch t.Name {
	case "check_outbound_status":
		list := listOf(names(func(o [3]string) string {
			if o[0] == "jira_propose" {
				return "the task's Jira updates"
			}
			return o[0]
		}), "and")
		d = strings.Replace(d, "slack_post, queue_pr_comment, email_post, the task's Jira updates and message_session", list, 1)
		d = strings.Replace(d, "Slack/GitHub/Gmail/Jira/StackBoard", strings.Join(names(func(o [3]string) string { return o[2] }), "/"), 1)
	case "cancel_outbound":
		list := listOf(names(func(o [3]string) string {
			if o[0] == "email_post" {
				return "an " + o[0]
			}
			return "a " + o[0]
		}), "or")
		d = strings.Replace(d, "a slack_post, a queue_pr_comment, an email_post, a jira_propose or a message_session", list, 1)
		var m map[string]any
		_ = json.Unmarshal(sch, &m)
		kind := m["properties"].(map[string]any)["kind"].(map[string]any)
		kind["enum"] = append(names(func(o [3]string) string { return o[1] }), "extension")
		sch, _ = json.Marshal(m)
	case "share_file":
		if withdrawn["generate_image"] {
			d = strings.TrimSuffix(d, " Images from generate_image are shared for you.")
		}
	case "propose_action_items":
		if withdrawn["slack_post"] {
			d = strings.Replace(d, "a `reply` is queued to send on Slack, ", "", 1)
		}
	}
	return d, sch
}

// shapeSchema is zodShapeOf's JSON Schema: a FLAT {name: {type, description, required}} — nested input
// is the extension's to encode as a string. type is number | boolean | string[] | (anything else) string.
func shapeSchema(input json.RawMessage) json.RawMessage {
	type field struct {
		Type        any `json:"type"`
		Description any `json:"description"`
		Required    any `json:"required"`
	}
	var order []string
	dec := json.NewDecoder(strings.NewReader(string(input)))
	specs := map[string]field{}
	if tok, err := dec.Token(); err == nil && tok == json.Delim('{') {
		for dec.More() {
			k, err := dec.Token()
			if err != nil {
				break
			}
			var f field
			var raw json.RawMessage
			if dec.Decode(&raw) != nil {
				break
			}
			_ = json.Unmarshal(raw, &f) // a non-object spec is {} — a string
			specs[k.(string)] = f
			order = append(order, k.(string))
		}
	}
	var b strings.Builder
	b.WriteString(`{"type":"object","properties":{`)
	var required []string
	for i, k := range order {
		f := specs[k]
		var typ string
		switch f.Type {
		case "number":
			typ = `"type":"number"`
		case "boolean":
			typ = `"type":"boolean"`
		case "string[]":
			typ = `"type":"array","items":{"type":"string"}`
		default:
			typ = `"type":"string"`
		}
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		b.Write(kb)
		b.WriteString(":{" + typ)
		if truthy(f.Description) {
			db, _ := json.Marshal(jsString(f.Description))
			b.WriteString(`,"description":`)
			b.Write(db)
		}
		b.WriteByte('}')
		if truthy(f.Required) {
			required = append(required, k)
		}
	}
	b.WriteString("}")
	if len(required) > 0 {
		rb, _ := json.Marshal(required)
		b.WriteString(`,"required":`)
		b.Write(rb)
	}
	b.WriteString(`,"$schema":"http://json-schema.org/draft-07/schema#"}`)
	return json.RawMessage(b.String())
}

// ── the relay ───────────────────────────────────────────────────────────────

type relay struct{ cfg Config }

var digits = regexp.MustCompile(`^\d+$`)

func (h *relay) runOK() bool { return digits.MatchString(h.cfg.RunID) }

// sessionCwd is the cwd a chat never sends: a chat in a repo root would resolve to a worktree-less task.
func (h *relay) sessionCwd() string {
	if h.cfg.Chat {
		return ""
	}
	return h.cfg.Cwd
}

// url pins a host path to this session: ?run= when stamped, then cwd ("" = none). The TS URLs end in a
// bare "?" when there are no params; so do these.
func (h *relay) url(path, cwd string) string {
	var parts []string
	if h.runOK() {
		parts = append(parts, "run="+h.cfg.RunID)
	}
	if cwd != "" {
		parts = append(parts, "cwd="+url.QueryEscape(cwd))
	}
	return h.cfg.HookBase + path + "?" + strings.Join(parts, "&")
}

// reply is one host answer: its status and its JSON body (an object; anything else reads as {}).
type reply struct {
	status int
	data   map[string]any
}

func (r reply) ok() bool { return r.status >= 200 && r.status <= 299 }

// errMsg is `data?.error?.message ?? data?.error ?? \`HTTP ${status}\“.
func (r reply) errMsg() string {
	if e, ok := r.data["error"].(map[string]any); ok && e["message"] != nil {
		return jsString(e["message"])
	}
	return r.errOnly()
}

// errOnly is `data?.error ?? \`HTTP ${status}\“.
func (r reply) errOnly() string {
	if e := r.data["error"]; e != nil {
		return jsString(e)
	}
	return fmt.Sprintf("HTTP %d", r.status)
}

// errMessageOnly is `data?.error?.message ?? \`HTTP ${status}\“.
func (r reply) errMessageOnly() string {
	if e, ok := r.data["error"].(map[string]any); ok && e["message"] != nil {
		return jsString(e["message"])
	}
	return fmt.Sprintf("HTTP %d", r.status)
}

// do makes one request. A transport failure is Node fetch's own message, "fetch failed".
func (h *relay) do(ctx context.Context, method, u string, body any) (reply, error) {
	var rd *strings.Reader
	if body != nil {
		b, _ := marshal(body)
		rd = strings.NewReader(string(b))
	}
	var req *http.Request
	var err error
	if rd != nil {
		req, err = http.NewRequestWithContext(ctx, method, u, rd)
	} else {
		req, err = http.NewRequestWithContext(ctx, method, u, nil)
	}
	if err != nil {
		return reply{}, fmt.Errorf("fetch failed")
	}
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	res, err := h.cfg.HTTP.Do(req)
	if err != nil {
		return reply{}, fmt.Errorf("fetch failed")
	}
	defer res.Body.Close()
	var v any
	_ = json.NewDecoder(res.Body).Decode(&v)
	m, _ := v.(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	return reply{res.StatusCode, m}, nil
}

func result(text string) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}}
}

func errorResult(text string) *sdk.CallToolResult {
	r := result(text)
	r.IsError = true
	return r
}

func unreachable(err error) *sdk.CallToolResult {
	return errorResult("Failed to reach StackBoard (" + err.Error() + ").")
}
