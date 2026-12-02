package ext

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"
)

// What the host reads from the registry. Everything here reads LIVE extensions (error-free and
// enabled) and asks their runner; an extension that registered nothing for a seam costs nothing.

// Action, ListItem, FormField and Block are extensionBlockSchema: decoding an extension's blocks into
// them drops every key the schema does not name, as zod's parse output does.
type Action struct {
	Label    string          `json:"label"`
	Method   *string         `json:"method,omitempty"`
	Path     *string         `json:"path,omitempty"`
	Body     json.RawMessage `json:"body,omitempty"`
	Confirm  *string         `json:"confirm,omitempty"`
	Open     *string         `json:"open,omitempty"`
	Navigate *string         `json:"navigate,omitempty"`
}

type ListItem struct {
	Title    string   `json:"title"`
	Subtitle *string  `json:"subtitle,omitempty"`
	Badge    *string  `json:"badge,omitempty"`
	Actions  []Action `json:"actions,omitempty"`
}

type FormField struct {
	Name    string          `json:"name"`
	Label   string          `json:"label"`
	Type    *string         `json:"type,omitempty"`
	Value   json.RawMessage `json:"value,omitempty"`
	Options []string        `json:"options,omitempty"`
}

type Block struct {
	Type    string      `json:"type"`
	URL     *string     `json:"url,omitempty"`
	Body    *string     `json:"body,omitempty"`
	Items   []ListItem  `json:"items,omitempty"`
	Fields  []FormField `json:"fields,omitempty"`
	Submit  *Action     `json:"submit,omitempty"`
	Actions []Action    `json:"actions,omitempty"`
	Columns []string    `json:"columns,omitempty"`
	Rows    [][]string  `json:"rows,omitempty"`
}

// orEmpty: a query is always an object to the extension, never null.
func orEmpty(q map[string]string) map[string]string {
	if q == nil {
		return map[string]string{}
	}
	return q
}

func markdown(body string) []Block { return []Block{{Type: "markdown", Body: &body}} }

func blocks(res json.RawMessage) ([]Block, error) {
	out := []Block{}
	if len(res) == 0 || string(res) == "null" {
		return out, nil
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, fmt.Errorf("the extension's blocks are not the block shape: %w", err)
	}
	return out, nil
}

// RenderPage renders one declared page; a declared page with no render says so in markdown.
func (h *Host) RenderPage(ctx context.Context, id, pageID string, query map[string]string) ([]Block, error) {
	rec := h.live(id)
	declared := false
	if rec != nil {
		for _, p := range rec.m.Pages {
			declared = declared || p.ID == pageID
		}
	}
	if !declared {
		return nil, notFound("page " + id + "/" + pageID)
	}
	rt := h.liveRT(id)
	registered := false
	if rt != nil {
		rt.mu.Lock()
		registered = rt.pages[pageID]
		rt.mu.Unlock()
	}
	if !registered {
		return markdown("_" + rec.m.Name + " declares this page but registered no content for it._"), nil
	}
	res, err := rt.call(ctx, "call.page", map[string]any{"pageId": pageID, "query": orEmpty(query)})
	if err != nil {
		return nil, err
	}
	return blocks(res)
}

// SlotItem is one extension's blocks for a host slot.
type SlotItem struct {
	Extension string  `json:"extension"`
	Blocks    []Block `json:"blocks"`
}

// RenderSlot is every live extension's blocks for slot, in registry order; a render that throws is
// one markdown block naming the extension and the error.
func (h *Host) RenderSlot(ctx context.Context, slot string, taskID *int64, query map[string]string) []SlotItem {
	out := []SlotItem{}
	for _, rec := range h.records() {
		rt := h.liveRT(rec.m.ID)
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		has := slices.Contains(rt.slots, slot)
		rt.mu.Unlock()
		if !has {
			continue
		}
		res, err := rt.call(ctx, "call.slot", map[string]any{"slot": slot, "ctx": map[string]any{"task_id": taskID, "query": orEmpty(query)}})
		var bs []Block
		if err == nil {
			bs, err = blocks(res)
		}
		if err != nil {
			bs = markdown("_" + rec.m.Name + ": " + err.Error() + "_")
		}
		out = append(out, SlotItem{Extension: rec.m.ID, Blocks: bs})
	}
	return out
}

// Card is one board-card pill.
type Card struct {
	Extension string  `json:"extension"`
	TaskID    int64   `json:"task_id"`
	Badge     string  `json:"badge"`
	Tooltip   *string `json:"tooltip"`
}

// RenderCards is ONE call per extension for the whole board.
func (h *Host) RenderCards(ctx context.Context, taskIDs []int64) []Card {
	out := []Card{}
	for _, rec := range h.records() {
		rt := h.liveRT(rec.m.ID)
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		has := rt.cards
		rt.mu.Unlock()
		if !has {
			continue
		}
		var pills map[string]*struct {
			Badge   any     `json:"badge"`
			Tooltip *string `json:"tooltip"`
		}
		if err := rt.callInto(ctx, "call.cards", map[string]any{"taskIds": taskIDs}, &pills); err != nil {
			log.Printf("[ext:%s] cards threw: %v", rec.m.ID, err)
			continue
		}
		// Object.entries order: integer keys ascending.
		var keys []int64
		for k := range pills {
			if n, err := strconv.ParseInt(k, 10, 64); err == nil {
				keys = append(keys, n)
			}
		}
		slices.Sort(keys)
		for _, k := range keys {
			p := pills[strconv.FormatInt(k, 10)]
			if p == nil {
				continue
			}
			badge, _ := p.Badge.(string)
			if badge == "" {
				continue
			}
			out = append(out, Card{Extension: rec.m.ID, TaskID: k, Badge: badge, Tooltip: p.Tooltip})
		}
	}
	return out
}

// ToolItem is one contributed MCP tool, as the agent-state MCP server registers it.
type ToolItem struct {
	Extension   string               `json:"extension"`
	Name        string               `json:"name"`
	Description string               `json:"description"`
	Input       map[string]ToolInput `json:"input"`
}

// Tools is listExtensionTools(off): live installed extensions' tools minus the task's off set, and
// every compiled-in tool a disabled bundled extension owns or the task switched off.
func (h *Host) Tools(off map[string]bool) (items []ToolItem, disabled []string) {
	h.ensureDiscovered()
	items, disabled = []ToolItem{}, []string{}
	for _, rec := range h.records() {
		owned := rec.m.Owns.McpTools
		if rec.bundled && !h.Enabled(rec.m.ID) {
			disabled = append(disabled, owned...)
		} else {
			for _, name := range owned {
				if off[name] {
					disabled = append(disabled, name)
				}
			}
		}
		rt := h.liveRT(rec.m.ID)
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		for _, t := range rt.tools {
			if !off[t.Name] {
				items = append(items, ToolItem{Extension: rec.m.ID, Name: t.Name, Description: t.Description, Input: t.Input})
			}
		}
		rt.mu.Unlock()
	}
	return items, disabled
}

// ToolResult is what an agent's tool call reads.
type ToolResult struct {
	Content string `json:"content"`
	IsError bool   `json:"is_error"`
}

// CallTool relays an agent's call; a handler that throws answers is_error, never an HTTP error.
func (h *Host) CallTool(ctx context.Context, id, name string, input json.RawMessage, runID *int64, cwd *string) (ToolResult, error) {
	rt := h.liveRT(id)
	known := false
	if rt != nil {
		rt.mu.Lock()
		for _, t := range rt.tools {
			known = known || t.Name == name
		}
		rt.mu.Unlock()
	}
	if !known {
		return ToolResult{}, notFound("tool " + id + "/" + name)
	}
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	var out ToolResult
	err := rt.callInto(ctx, "call.tool", map[string]any{"name": name, "input": input,
		"ctx": map[string]any{"runId": runID, "cwd": cwd}}, &out)
	return out, err
}

// CallRoute is one of an extension's own routes (`<METHOD> <path>`); nil result answers {}.
func (h *Host) CallRoute(ctx context.Context, id, method, path string, query map[string]string, body json.RawMessage) (json.RawMessage, error) {
	rt := h.liveRT(id)
	known := false
	if rt != nil {
		rt.mu.Lock()
		known = rt.routes[method+" "+path]
		rt.mu.Unlock()
	}
	if !known {
		return nil, notFound(method + " " + id + "/routes/" + path)
	}
	params := map[string]any{"method": method, "path": path, "query": orEmpty(query)}
	if body != nil {
		params["body"] = body
	}
	res, err := rt.call(ctx, "call.route", params)
	if err != nil {
		return nil, err
	}
	if len(res) == 0 || string(res) == "null" {
		return json.RawMessage(`{}`), nil
	}
	return res, nil
}

// Check is one probe an extension registered, namespaced `<ext>:<probe>`.
type Check struct {
	ID, Label string
	Run       func(ctx context.Context) CheckResult
}

// CheckResult is a probe's verdict.
type CheckResult struct {
	OK     bool    `json:"ok"`
	Detail string  `json:"detail"`
	Hint   *string `json:"hint,omitempty"`
}

// Checks is extensionChecks(): every probe of a live extension. A throwing or silent probe is
// ok:false with its message.
func (h *Host) Checks() []Check {
	var out []Check
	for _, rec := range h.records() {
		rt := h.liveRT(rec.m.ID)
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		checks := append([]checkReg(nil), rt.checks...)
		rt.mu.Unlock()
		for _, c := range checks {
			probe := c.ID
			out = append(out, Check{ID: rec.m.ID + ":" + c.ID, Label: c.Label, Run: func(ctx context.Context) CheckResult {
				var r CheckResult
				if err := rt.callInto(ctx, "call.check", map[string]any{"id": probe}, &r); err != nil {
					return CheckResult{OK: false, Detail: err.Error()}
				}
				return r
			}})
		}
	}
	return out
}

// AlertSource is a live extension's `host.alerts`. List answers the RAW rows; the alerts module
// stamps `source` and coerces them.
type AlertSource struct {
	ID, Name string
	// List answers the rows exactly as the extension sent them (key order kept for the labels).
	List func(ctx context.Context) (json.RawMessage, error)
}

func (h *Host) AlertSources() []AlertSource {
	var out []AlertSource
	for _, rec := range h.records() {
		rt := h.liveRT(rec.m.ID)
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		has := rt.alerts
		rt.mu.Unlock()
		if !has {
			continue
		}
		out = append(out, AlertSource{ID: rec.m.ID, Name: rec.m.Name, List: func(ctx context.Context) (json.RawMessage, error) {
			var rows json.RawMessage
			err := rt.callInto(ctx, "call.alerts", nil, &rows)
			return rows, err
		}})
	}
	return out
}

// OutboundRow is one row of an extension's review buffer (times epoch SECONDS).
type OutboundRow struct {
	Extension string
	ID        int64   `json:"id"`
	TaskID    *int64  `json:"task_id"`
	Action    string  `json:"action"`
	Target    string  `json:"target"`
	Body      string  `json:"body"`
	Status    string  `json:"status"`
	FireAt    *int64  `json:"fire_at"`
	Error     *string `json:"error"`
	CreatedAt int64   `json:"created_at"`
}

// outboundListTimeout bounds a buffer's list(): synchronous in TS, so a slow one is logged and skipped.
const outboundListTimeout = 2 * time.Second

// OutboundRows is every live extension buffer's rows, in registry order.
func (h *Host) OutboundRows() []OutboundRow {
	var out []OutboundRow
	for _, rec := range h.records() {
		rt := h.liveRT(rec.m.ID)
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		has := rt.outbound
		rt.mu.Unlock()
		if !has {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), outboundListTimeout)
		var rows []OutboundRow
		err := rt.callInto(ctx, "call.outbound.list", nil, &rows)
		cancel()
		if err != nil {
			log.Printf("[ext:%s] outbound list threw: %v", rec.m.ID, err)
			continue
		}
		for _, r := range rows {
			r.Extension = rec.m.ID
			out = append(out, r)
		}
	}
	return out
}

// DecideOutbound runs the buffer's approve or cancel, then tells clients.
func (h *Host) DecideOutbound(ctx context.Context, id string, row int64, decision string) error {
	rt := h.liveRT(id)
	has := false
	if rt != nil {
		rt.mu.Lock()
		has = rt.outbound
		rt.mu.Unlock()
	}
	if !has {
		return notFound("extension " + id + " has no review buffer")
	}
	if _, err := rt.call(ctx, "call.outbound."+decision, map[string]any{"id": row}); err != nil {
		return err
	}
	h.changed(id)
	return nil
}

// AcceptReply is acceptExtensionReply: the extension (source_ref up to the first `:`) drafts the reply
// and answers its task id, or nil (accepted with no task) when it registered no hook.
func (h *Host) AcceptReply(ctx context.Context, sourceRef string, item any) (*int64, error) {
	id, _, _ := strings.Cut(sourceRef, ":")
	rt := h.liveRT(id)
	if rt == nil {
		return nil, nil
	}
	rt.mu.Lock()
	has := rt.acceptReply
	rt.mu.Unlock()
	if !has {
		return nil, nil
	}
	var task *float64
	if err := rt.callInto(ctx, "call.acceptReply", map[string]any{"item": item}, &task); err != nil {
		return nil, err
	}
	if task == nil {
		return nil, nil
	}
	t := int64(*task)
	return &t, nil
}

// Presets is extensionPresets(): every preset a live extension contributed (raw JSON).
func (h *Host) Presets() []json.RawMessage {
	var out []json.RawMessage
	for _, rec := range h.records() {
		rt := h.liveRT(rec.m.ID)
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		out = append(out, rt.presets...)
		rt.mu.Unlock()
	}
	return out
}

// McpServer is a server an extension hands a session (ResolvedMcpServer).
type McpServer struct {
	ID        string            `json:"id"`
	Transport string            `json:"transport"`
	Command   string            `json:"command"`
	Args      []string          `json:"args"`
	Env       map[string]string `json:"env"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers"`
	OAuth     json.RawMessage   `json:"oauth"`
}

// mcpServerTimeout bounds one extension's answer at a spawn (synchronous in TS): a slow one costs only
// its own server.
const mcpServerTimeout = 2 * time.Second

// McpServers is extensionMcpServers(harness): read whenever the extension is ENABLED (not live).
func (h *Host) McpServers(harness string) []McpServer {
	h.ensureDiscovered()
	var out []McpServer
	for _, rec := range h.records() {
		if !h.Enabled(rec.m.ID) {
			continue
		}
		rt := h.runtimeOf(rec.m.ID)
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		has := rt.mcpServer
		rt.mu.Unlock()
		if !has {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), mcpServerTimeout)
		var srv *McpServer
		err := rt.callInto(ctx, "call.mcpServer", map[string]any{"harness": harness}, &srv)
		cancel()
		if err != nil {
			log.Printf("[ext:%s] mcpServer threw: %v", rec.m.ID, err)
			continue
		}
		if srv != nil {
			out = append(out, *srv)
		}
	}
	return out
}
