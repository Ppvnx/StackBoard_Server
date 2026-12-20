package langfuse

import (
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/Ppvnx/StackBoard_Server/internal/harness/cursor"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/opencode"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The pure trace builders (lib/langfuse_codex.mjs, langfuse_agy.mjs, langfuse_pi.mjs, and opencode's):
// transcript lines (opencode: its database's messages) in, one Trace per user turn out, keyed so re-processing a turn REPLACES it in Langfuse. Values
// stay as settings.Parse decodes them, so a stringified input/output is the JSON.stringify TS sent.

func parse(line string) *settings.Obj {
	v, err := settings.Parse([]byte(line))
	if err != nil {
		return nil
	}
	o, _ := v.(*settings.Obj)
	return o
}

func get(o *settings.Obj, k string) any {
	if o == nil {
		return undef
	}
	return o.Get(k)
}

func obj(v any) *settings.Obj { o, _ := v.(*settings.Obj); return o }

func str(v any) (string, bool) { s, ok := v.(string); return s, ok }

// truthy is JavaScript truthiness for a JSON value.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0 && !math.IsNaN(x)
	case string:
		return x != ""
	}
	return v != undef
}

// or is `a || b`; nullish is `a ?? b`.
func or(a, b any) any {
	if truthy(a) {
		return a
	}
	return b
}

func nullish(a, b any) any {
	if absent(a) {
		return b
	}
	return a
}

// jsStr is String(v) / a template-literal hole.
func jsStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if math.IsNaN(x) {
			return "NaN"
		}
		return jsString(x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case nil:
		return "null"
	case *settings.Obj:
		return "[object Object]"
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			if !absent(e) {
				parts[i] = jsStr(e)
			}
		}
		return strings.Join(parts, ",")
	}
	return "undefined"
}

// dateParse is Date.parse for an ISO stamp; ok=false = NaN.
func dateParse(v any) (float64, bool) {
	s, ok := v.(string)
	if !ok {
		return 0, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0, false
	}
	return float64(t.UnixMilli()), true
}

func slice16(s string, n int) string {
	u := utf16.Encode([]rune(s))
	if len(u) <= n {
		return s
	}
	return string(utf16.Decode(u[:n]))
}

func strs(xs ...string) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

// ── Codex ────────────────────────────────────────────────────────────────

func codexText(content any) string {
	if s, ok := content.(string); ok {
		return s
	}
	arr, ok := content.([]any)
	if !ok {
		if absent(content) {
			return ""
		}
		return string(settings.Stringify(content, ""))
	}
	var parts []string
	for _, p := range arr {
		s := ""
		if ps, ok := p.(string); ok {
			s = ps
		} else if t, ok := get(obj(p), "text").(string); ok {
			s = t
		}
		if s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n")
}

func parseArgs(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	if parsed, err := settings.Parse([]byte(s)); err == nil {
		return parsed
	}
	return s
}

var failedRE = regexp.MustCompile(`(?m)^Script failed|Process exited with code [1-9]`)

func toolFailed(call, out *settings.Obj) bool {
	if o := obj(get(out, "output")); o != nil && get(o, "success") == false {
		return true
	}
	if st := get(call, "status"); truthy(st) && st != "completed" {
		return true
	}
	return failedRE.MatchString(codexText(nullish(get(obj(get(out, "output")), "content"), get(out, "output"))))
}

func numOr0(v any) float64 { n, _ := num(v); return n }

func codexUsage(u any) *Usage {
	o := obj(u)
	if o == nil {
		return nil
	}
	in := math.Max(0, numOr0(nullish(get(o, "input_tokens"), 0.0))-numOr0(nullish(get(o, "cached_input_tokens"), 0.0)))
	var cw any = undef
	if v := get(o, "cache_write_input_tokens"); truthy(v) {
		cw = v
	}
	return &Usage{Input: in, Output: get(o, "output_tokens"), CacheRead: get(o, "cached_input_tokens"), CacheWrite: cw}
}

type codexRow struct {
	r, p *settings.Obj
	at   float64
}

// CodexTraces is codexRolloutTraces: a Codex rollout, one trace per task_started turn. A generation is
// one model response, closed by its usage record; a tool is a *_call paired with its *_call_output.
func CodexTraces(lines []string, sessionID string, taskID int64) []*Trace {
	var rows []*settings.Obj
	for _, l := range lines {
		if o := parse(l); o != nil {
			rows = append(rows, o)
		}
	}
	var meta *settings.Obj
	for _, r := range rows {
		if get(r, "type") == "session_meta" {
			meta = obj(get(r, "payload"))
			break
		}
	}
	var sid any = sessionID
	if sessionID == "" {
		sid = or(get(meta, "id"), or(get(meta, "session_id"), "unknown"))
	}
	var model any = undef
	type turn struct {
		id         any
		start, end float64
		rows       []codexRow
	}
	var turns []*turn
	var cur *turn
	for _, r := range rows {
		p := obj(get(r, "payload"))
		if absent(get(r, "payload")) {
			p = settings.NewObj()
		}
		at, _ := dateParse(get(r, "timestamp"))
		typ, ptype := get(r, "type"), get(p, "type")
		if typ == "event_msg" && ptype == "thread_settings_applied" {
			model = nullish(get(obj(get(p, "thread_settings")), "model"), model)
		}
		if typ == "event_msg" && ptype == "task_started" {
			cur = &turn{id: nullish(get(p, "turn_id"), jsString(float64(len(turns)))), start: at, end: at}
			turns = append(turns, cur)
			continue
		}
		if cur == nil {
			continue
		}
		cur.rows = append(cur.rows, codexRow{r, p, at})
		cur.end = math.Max(cur.end, at)
	}

	out := make([]*Trace, 0, len(turns))
	for index, t := range turns {
		var prompt, final any = "", ""
		var aborted any
		turnModel := model
		var obs []*Obs
		calls := map[string]*Obs{}
		callRows := map[*Obs]*settings.Obj{}
		var pendingIn []any
		type genT struct {
			input                   []any
			text, reasoning, toolCs []any
		}
		var gen *genT
		genStart, genCount := t.start, 0
		hasUsage := false
		for _, x := range t.rows {
			if get(x.r, "type") == "token_usage_record" {
				hasUsage = true
				break
			}
		}
		closeGen := func(at float64, usage any) {
			if gen == nil {
				return
			}
			output := settings.NewObj()
			if len(gen.text) > 0 {
				output.Set("text", strings.Join(anyStrings(gen.text), "\n"))
			}
			if len(gen.reasoning) > 0 {
				output.Set("reasoning", strings.Join(anyStrings(gen.reasoning), "\n"))
			}
			if len(gen.toolCs) > 0 {
				output.Set("tool_calls", gen.toolCs)
			}
			input := gen.input
			if input == nil {
				input = []any{}
			}
			obs = append(obs, &Obs{Key: "gen:" + jsString(float64(genCount)), ParentKey: "turn", Name: "Codex response",
				Type: "generation", Start: genStart, End: at, Input: input, Output: output, Model: turnModel, Usage: codexUsage(usage)})
			genCount++
			gen, genStart = nil, at
		}
		genOf := func() *genT {
			if gen == nil {
				gen = &genT{input: pendingIn}
				pendingIn = nil
			}
			return gen
		}
		for _, x := range t.rows {
			r, p, at := x.r, x.p, x.at
			typ, ptype := get(r, "type"), get(p, "type")
			if typ == "turn_context" && truthy(get(p, "model")) {
				turnModel = get(p, "model")
			}
			if typ == "event_msg" {
				item := obj(get(p, "item"))
				switch {
				case ptype == "item_completed" && get(item, "type") == "UserMessage":
					prompt = codexText(get(item, "content"))
				case ptype == "user_message" && isString(get(p, "message")):
					prompt = get(p, "message")
				case ptype == "task_complete" && truthy(get(p, "last_agent_message")):
					final = get(p, "last_agent_message")
				case ptype == "turn_aborted":
					aborted = nullish(get(p, "reason"), "aborted")
				case ptype == "token_count" && gen != nil && !hasUsage:
					closeGen(at, get(obj(get(p, "info")), "last_token_usage"))
				}
				continue
			}
			if typ == "token_usage_record" {
				closeGen(at, get(p, "usage"))
				continue
			}
			if typ != "response_item" {
				continue
			}
			pt, _ := ptype.(string)
			switch {
			case ptype == "message" && get(p, "role") == "assistant":
				text := codexText(get(p, "content"))
				g := genOf()
				g.text = append(g.text, text)
				if text != "" {
					final = text
				}
			case ptype == "message":
				pendingIn = append(pendingIn, settings.NewObj("role", get(p, "role"), "content", codexText(get(p, "content"))))
			case ptype == "reasoning":
				s := codexText(get(p, "summary"))
				if s == "" {
					s = codexText(get(p, "content"))
				}
				g := genOf()
				if s != "" {
					g.reasoning = append(g.reasoning, s)
				}
			case strings.HasSuffix(pt, "_call"):
				name := nullish(get(p, "name"), strings.TrimSuffix(pt, "_call"))
				input := parseArgs(nullish(get(p, "arguments"), nullish(get(p, "input"), get(p, "action"))))
				g := genOf()
				g.toolCs = append(g.toolCs, settings.NewObj("id", get(p, "call_id"), "name", name, "arguments", input))
				callID := nullish(get(p, "call_id"), float64(len(obs)))
				o := &Obs{Key: "tool:" + jsStr(callID), ParentKey: "turn", Name: jsStr(name), Type: "tool", Start: at, End: at, Input: input}
				calls[jsKey(get(p, "call_id"))] = o
				callRows[o] = p
				obs = append(obs, o)
			case strings.HasSuffix(pt, "_call_output"):
				o := calls[jsKey(get(p, "call_id"))]
				output := codexText(nullish(get(obj(get(p, "output")), "content"), get(p, "output")))
				pendingIn = append(pendingIn, settings.NewObj("role", "tool", "tool_call_id", get(p, "call_id"), "content", output))
				if o != nil {
					o.Output, o.End = output, at
					if toolFailed(callRows[o], p) {
						o.Level, o.StatusMessage = "ERROR", slice16(output, 500)
					}
				}
			}
		}
		closeGen(t.end, nil)

		root := &Obs{Key: "turn", Name: "Codex turn " + jsString(float64(index+1)), Type: "agent", Start: t.start, End: t.end,
			Input: prompt, Output: final,
			Metadata: []KV{{"turn_id", t.id}, {"turn_index", float64(index)}, {"cwd", get(meta, "cwd")}, {"task_id", taskOrUndef(taskID)}}}
		if truthy(aborted) {
			root.Level, root.StatusMessage = "WARNING", "turn "+jsStr(aborted)
		}
		out = append(out, &Trace{Key: "codex:" + jsStr(sid) + ":" + jsStr(t.id), Name: "Codex turn", SessionID: sid,
			Tags: []string{"codex"}, Service: "codex", Input: prompt, Output: final, Observations: append([]*Obs{root}, obs...)})
	}
	return out
}

// jsKey is a Map key for a JSON value (call ids are strings; undefined is its own key).
func jsKey(v any) string {
	if absent(v) {
		return "\x00undefined"
	}
	return jsStr(v)
}

func isString(v any) bool { _, ok := v.(string); return ok }

func anyStrings(xs []any) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = jsStr(x)
	}
	return out
}

// GrokTraces is one trace per user turn of a Grok Build (cursor) session log: the turn, the model's
// reply as one generation, each tool call an event. Grok's log carries no per-turn token counts.
func GrokTraces(lines []string, sessionID string, taskID int64, model string) []*Trace {
	var m any = undef
	if model != "" {
		m = model
	}
	msgs := cursor.GrokMessages(lines)
	var out []*Trace
	for i := 0; i < len(msgs); i++ {
		if msgs[i].Role != "user" {
			continue
		}
		prompt, start := msgs[i].Text, msgs[i].At
		end, parts := math.Max(start, msgs[i].End), []string{}
		var tools []string
		j := i + 1
		for ; j < len(msgs) && msgs[j].Role != "user"; j++ {
			if t := strings.TrimSpace(msgs[j].Text); t != "" {
				parts = append(parts, t)
			}
			tools = append(tools, msgs[j].Tools...)
			end = math.Max(end, msgs[j].End)
		}
		reply := strings.Join(parts, "\n")
		index := float64(len(out))
		root := &Obs{Key: "turn", Name: "Grok turn " + jsString(index+1), Type: "agent", Start: start, End: end,
			Input: prompt, Output: reply, Metadata: []KV{{"turn_index", index}, {"task_id", taskOrUndef(taskID)}}}
		obs := []*Obs{root, {Key: "gen", ParentKey: "turn", Name: "Grok response", Type: "generation", Start: start, End: end,
			Input: []any{settings.NewObj("role", "user", "content", prompt)}, Output: reply, Model: m}}
		for k, t := range tools {
			obs = append(obs, &Obs{Key: "tool:" + jsString(float64(k)), ParentKey: "turn", Name: t, Type: "event", Start: end, End: end})
		}
		out = append(out, &Trace{Key: "grok:" + sessionID + ":" + jsString(index), Name: "Grok turn", SessionID: sessionID,
			Tags: []string{"cursor", "grok"}, Service: "grok", Input: prompt, Output: reply, Observations: obs})
		i = j - 1
	}
	return out
}

func taskOrUndef(id int64) any {
	if id == 0 {
		return undef
	}
	return float64(id)
}

// ── agy ──────────────────────────────────────────────────────────────────

var userRequestRE = regexp.MustCompile(`<USER_REQUEST>([\s\S]*?)</USER_REQUEST>`)
var stampRE = regexp.MustCompile(`^(?:(?:Created|Completed) At: [^\n]*\n)+`)

func jsTrim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		switch r {
		case '\t', '\n', '\v', '\f', '\r', ' ', 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
			return true
		}
		return r >= 0x2000 && r <= 0x200a
	})
}

// jsNumber is Number(v) for a JSON value.
func jsNumber(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case bool:
		if x {
			return 1
		}
		return 0
	case nil:
		return 0
	case string:
		s := jsTrim(x)
		if s == "" {
			return 0
		}
		if f, ok := parseFloatStrict(s); ok {
			return f
		}
	}
	return math.NaN()
}

func parseFloatStrict(s string) (float64, bool) {
	v, err := settings.Parse([]byte(s))
	f, ok := v.(float64)
	return f, err == nil && ok
}

// AgyTraces is agyTraces: an agy transcript, one trace per USER_INPUT; turns before step fromStep are
// left out (the last one sent is sent again, which is harmless — keys are stable).
func AgyTraces(lines []string, conversationID string, taskID int64, model string, fromStep float64) []*Trace {
	var curModel any = undef
	if model != "" {
		curModel = model
	}
	type turnT struct {
		step         float64
		last, prevAt float64
		context      []any
		pending      []*Obs
		root         *Obs
		trace        *Trace
	}
	var traces []*Trace
	var turn *turnT
	closeTurn := func() {
		if turn == nil {
			return
		}
		turn.root.End = math.Max(turn.root.Start, turn.last)
		turn.trace.Output = turn.root.Output
		if turn.step >= fromStep {
			traces = append(traces, turn.trace)
		}
		turn = nil
	}
	ctx := func(xs []any) []any {
		if xs == nil {
			return []any{}
		}
		return xs
	}
	for _, raw := range lines {
		o := parse(raw)
		if o == nil {
			continue
		}
		step := jsNumber(get(o, "step_index"))
		at, _ := dateParse(get(o, "created_at"))
		content, _ := get(o, "content").(string)
		if m, ok := get(o, "model").(string); ok && m != "" {
			curModel = m
		}
		switch get(o, "type") {
		case "USER_INPUT":
			closeTurn()
			prompt := content
			if m := userRequestRE.FindStringSubmatch(content); m != nil {
				prompt = m[1]
			}
			prompt = jsTrim(prompt)
			root := &Obs{Key: "turn", Name: "agy turn", Type: "agent", Start: at, End: at, Input: prompt, Output: undef,
				Metadata: []KV{{"conversation_id", conversationID}, {"task_id", taskOrUndef(taskID)}, {"step", step}}}
			turn = &turnT{step: step, last: at, prevAt: at, context: []any{settings.NewObj("role", "user", "content", prompt)}, root: root,
				trace: &Trace{Key: "agy:" + conversationID + ":" + jsStr(step), Name: "agy turn", SessionID: conversationID,
					Tags: []string{"agy"}, Service: "agy", Input: prompt, Observations: []*Obs{root}}}
			continue
		}
		if turn == nil {
			continue
		}
		turn.last = math.Max(turn.last, at)
		switch get(o, "type") {
		case "PLANNER_RESPONSE":
			calls, _ := get(o, "tool_calls").([]any)
			output := settings.NewObj()
			if content != "" {
				output.Set("content", content)
			}
			if truthy(get(o, "thinking")) {
				output.Set("thinking", get(o, "thinking"))
			}
			if len(calls) > 0 {
				tc := make([]any, len(calls))
				for i, c := range calls {
					tc[i] = settings.NewObj("name", get(obj(c), "name"), "args", get(obj(c), "args"))
				}
				output.Set("tool_calls", tc)
			}
			turn.trace.Observations = append(turn.trace.Observations, &Obs{Key: "gen:" + jsStr(step), ParentKey: "turn",
				Name: jsStr(or(curModel, "agy generation")), Type: "generation", Start: turn.prevAt, End: at,
				Input: ctx(turn.context), Output: output, Model: curModel,
				Usage: &Usage{Input: get(o, "input_tokens"), Output: get(o, "output_tokens"), CacheRead: get(o, "cache_read_tokens")}})
			if content != "" {
				turn.root.Output = content
			}
			turn.context = nil
			turn.pending = nil
			for i, c := range calls {
				tool := &Obs{Key: "tool:" + jsStr(step) + ":" + jsString(float64(i)), ParentKey: "turn",
					Name: jsStr(or(get(obj(c), "name"), "tool")), Type: "tool", Start: at, End: at, Input: get(obj(c), "args")}
				turn.trace.Observations = append(turn.trace.Observations, tool)
				turn.pending = append(turn.pending, tool)
			}
			turn.prevAt = at
		case "GENERIC":
			out := stampRE.ReplaceAllString(content, "")
			var tool *Obs
			if len(turn.pending) > 0 {
				tool, turn.pending = turn.pending[0], turn.pending[1:]
			}
			var name any = undef
			if tool != nil {
				tool.End, tool.Output, name = at, out, tool.Name
				if get(o, "status") == "ERROR" {
					tool.Level = "ERROR"
					tool.StatusMessage = "tool failed"
					if e, ok := get(o, "error").(string); ok {
						tool.StatusMessage = e
					}
				}
			}
			turn.context = append(turn.context, settings.NewObj("role", "tool", "name", name, "content", out))
			turn.prevAt = math.Max(turn.prevAt, at)
		case "ERROR_MESSAGE":
			e := nullish(get(o, "error"), content)
			turn.trace.Observations = append(turn.trace.Observations, &Obs{Key: "err:" + jsStr(step), ParentKey: "turn",
				Name: "agy error", Type: "event", Start: at, End: at, Output: e, Level: "ERROR", StatusMessage: jsStr(e)})
		case "SYSTEM_MESSAGE", "CHECKPOINT":
			if content != "" {
				turn.context = append(turn.context, settings.NewObj("role", "system", "content", content))
			}
		}
	}
	closeTurn()
	return traces
}

// ── pi ───────────────────────────────────────────────────────────────────

func piMs(v any) float64 {
	if f, ok := v.(float64); ok {
		return f
	}
	f, _ := dateParse(v)
	return f
}

func piText(c any) string {
	if s, ok := c.(string); ok {
		return s
	}
	arr, _ := c.([]any)
	var parts []string
	for _, b := range arr {
		bo := obj(b)
		if get(bo, "type") == "text" {
			if t, ok := get(bo, "text").(string); ok {
				parts = append(parts, t)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// PiTraces is piTraces: a pi session file — a TREE — one trace per user turn on the ACTIVE branch
// (the path from the last entry to the root). fromEntry is the last sent turn's user entry id.
func PiTraces(lines []string, sessionID string, taskID int64, fromEntry string) []*Trace {
	var entries []*settings.Obj
	for _, l := range lines {
		if o := parse(l); o != nil && isString(get(o, "id")) {
			entries = append(entries, o)
		}
	}
	byID := map[string]*settings.Obj{}
	for _, e := range entries {
		byID[get(e, "id").(string)] = e
	}
	var branch []*settings.Obj
	seen := map[string]bool{}
	if len(entries) > 0 {
		for e := entries[len(entries)-1]; e != nil && !seen[get(e, "id").(string)]; {
			seen[get(e, "id").(string)] = true
			branch = append(branch, e)
			e = nil
			if pid, ok := get(branch[len(branch)-1], "parentId").(string); ok && pid != "" {
				e = byID[pid] // a non-string parentId names no entry (the Map lookup misses)
			}
		}
	}
	for i, j := 0, len(branch)-1; i < j; i, j = i+1, j-1 {
		branch[i], branch[j] = branch[j], branch[i]
	}

	type turnT struct {
		last    float64
		context []any
		tools   map[string]*Obs
		root    *Obs
		trace   *Trace
	}
	var traces []*Trace
	var turn *turnT
	var model any = undef
	closeTurn := func() {
		if turn == nil {
			return
		}
		turn.root.End = math.Max(turn.root.Start, turn.last)
		turn.trace.Output = turn.root.Output
		traces = append(traces, turn.trace)
		turn = nil
	}
	for _, e := range branch {
		at := piMs(get(e, "timestamp"))
		if get(e, "type") == "model_change" && truthy(get(e, "modelId")) {
			model = get(e, "modelId")
		}
		m := obj(get(e, "message"))
		if get(e, "type") != "message" || !truthy(get(e, "message")) {
			continue
		}
		id := get(e, "id").(string)
		switch get(m, "role") {
		case "user":
			closeTurn()
			prompt := piText(get(m, "content"))
			root := &Obs{Key: "turn", Name: "pi turn", Type: "agent", Start: at, End: at, Input: prompt, Output: undef,
				Metadata: []KV{{"session_id", sessionID}, {"task_id", taskOrUndef(taskID)}, {"entry", id}}}
			turn = &turnT{last: at, context: []any{settings.NewObj("role", "user", "content", prompt)}, tools: map[string]*Obs{}, root: root,
				trace: &Trace{Key: "pi:" + sessionID + ":" + id, Name: "pi turn", SessionID: sessionID, Tags: []string{"pi"},
					Service: "pi", Input: prompt, Observations: []*Obs{root}}}
			continue
		}
		if turn == nil {
			continue
		}
		turn.last = math.Max(turn.last, at)
		switch get(m, "role") {
		case "assistant":
			blocks, _ := get(m, "content").([]any)
			var calls []*settings.Obj
			var thinking []string
			for _, b := range blocks {
				bo := obj(b)
				if get(bo, "type") == "toolCall" {
					calls = append(calls, bo)
				}
				if get(bo, "type") == "thinking" && truthy(get(bo, "thinking")) {
					thinking = append(thinking, jsStr(get(bo, "thinking")))
				}
			}
			content := piText(blocks)
			if truthy(get(m, "model")) {
				model = get(m, "model")
			}
			u := obj(get(m, "usage"))
			output := settings.NewObj()
			if content != "" {
				output.Set("content", content)
			}
			if th := strings.Join(thinking, "\n"); th != "" {
				output.Set("thinking", th)
			}
			if len(calls) > 0 {
				tc := make([]any, len(calls))
				for i, c := range calls {
					tc[i] = settings.NewObj("name", get(c, "name"), "args", get(c, "arguments"))
				}
				output.Set("tool_calls", tc)
			}
			start := piMs(get(m, "timestamp"))
			if start == 0 || math.IsNaN(start) {
				start = at
			}
			input := turn.context
			if input == nil {
				input = []any{}
			}
			g := &Obs{Key: "gen:" + id, ParentKey: "turn", Name: jsStr(or(model, "pi generation")), Type: "generation",
				Start: start, End: at, Input: input, Output: output, Model: model,
				Usage: &Usage{Input: get(u, "input"), Output: get(u, "output"), CacheRead: get(u, "cacheRead"), CacheWrite: get(u, "cacheWrite")}}
			switch get(m, "stopReason") {
			case "error":
				g.Level, g.StatusMessage = "ERROR", jsStr(nullish(get(m, "errorMessage"), "error"))
			case "aborted":
				g.Level, g.StatusMessage = "WARNING", "aborted"
			}
			turn.trace.Observations = append(turn.trace.Observations, g)
			if content != "" {
				turn.root.Output = content
			}
			turn.context = nil
			for _, c := range calls {
				tool := &Obs{Key: "tool:" + jsStr(get(c, "id")), ParentKey: "turn", Name: jsStr(or(get(c, "name"), "tool")),
					Type: "tool", Start: at, End: at, Input: get(c, "arguments")}
				turn.tools[jsKey(get(c, "id"))] = tool
				turn.trace.Observations = append(turn.trace.Observations, tool)
			}
		case "toolResult":
			out := piText(get(m, "content"))
			if tool := turn.tools[jsKey(get(m, "toolCallId"))]; tool != nil {
				tool.End, tool.Output = at, out
				if truthy(get(m, "isError")) {
					tool.Level = "ERROR"
					tool.StatusMessage = slice16(out, 500)
					if tool.StatusMessage == "" {
						tool.StatusMessage = "tool failed"
					}
				}
			}
			turn.context = append(turn.context, settings.NewObj("role", "tool", "name", get(m, "toolName"), "content", out))
		case "custom", "bashExecution":
			role := get(m, "role").(string)
			c := ""
			if role == "custom" {
				c = piText(get(m, "content"))
			} else {
				c = jsStr(get(m, "command")) + "\n" + jsStr(nullish(get(m, "output"), ""))
			}
			turn.context = append(turn.context, settings.NewObj("role", role, "content", c))
		}
	}
	closeTurn()
	if fromEntry != "" {
		for i, t := range traces {
			if t.Observations[0].Metadata[2].Value == fromEntry {
				if i > 0 {
					return traces[i:]
				}
				break
			}
		}
	}
	return traces
}

// ── opencode ─────────────────────────────────────────────────────────────

// jsonValue is raw JSON as settings.Parse decodes it; undefined when there is none.
func jsonValue(raw []byte) any {
	if v, err := settings.Parse(raw); err == nil && len(raw) > 0 {
		return v
	}
	return undef
}

// OpenCodeTraces is an opencode session (opencode.Messages, oldest first): a trace per typed user
// message, a generation per assistant message (one model call), a tool observation per tool part.
// fromMsg is the last sent turn's user message id.
func OpenCodeTraces(msgs []opencode.Msg, sessionID string, taskID int64, fromMsg string) []*Trace {
	var traces []*Trace
	var root *Obs
	var context []any
	for _, m := range msgs {
		at := m.Info.Time.Created
		if m.Role == "user" {
			prompt := m.Text()
			if prompt == "" {
				// Nobody typed it: a compaction's carries the turn on; a `!` shell command's (its reply is the
				// command's output, no model call) ends it.
				if !slices.ContainsFunc(m.Parts, func(p opencode.Part) bool { return p.Type == "compaction" }) {
					root = nil
				}
				continue
			}
			root = &Obs{Key: "turn", Name: "opencode turn", Type: "agent", Start: at, End: at, Input: prompt, Output: undef,
				Metadata: []KV{{"session_id", sessionID}, {"task_id", taskOrUndef(taskID)}, {"message", m.ID}}}
			traces = append(traces, &Trace{Key: "opencode:" + sessionID + ":" + m.ID, Name: "opencode turn", SessionID: sessionID,
				Tags: []string{"opencode"}, Service: "opencode", Input: prompt, Output: undef, Observations: []*Obs{root}})
			context = []any{settings.NewObj("role", "user", "content", prompt)}
			continue
		}
		if root == nil || m.Role != "assistant" {
			continue
		}
		tr := traces[len(traces)-1]
		end := math.Max(at, m.Info.Time.Completed)
		root.End = math.Max(root.End, end)
		var text, thinking []string
		var calls []any
		var tools []*Obs
		input := context
		if input == nil {
			input = []any{}
		}
		context = nil
		for _, p := range m.Parts {
			switch p.Type {
			case "text":
				if !p.Synthetic && strings.TrimSpace(p.Text) != "" {
					text = append(text, p.Text)
				}
			case "reasoning":
				if p.Text != "" {
					thinking = append(thinking, p.Text)
				}
			case "tool":
				args := jsonValue(p.State.Input)
				calls = append(calls, settings.NewObj("name", p.Tool, "args", args))
				tool := &Obs{Key: "tool:" + p.CallID, ParentKey: "turn", Name: p.Tool, Type: "tool", Start: at, End: end, Input: args, Output: p.State.Output}
				if p.State.Time.Start > 0 {
					tool.Start, tool.End = p.State.Time.Start, math.Max(p.State.Time.Start, p.State.Time.End)
				}
				if p.State.Status == "error" {
					tool.Output, tool.Level, tool.StatusMessage = p.State.Error, "ERROR", slice16(p.State.Error, 500)
					if p.State.Error == "" {
						tool.StatusMessage = "tool failed"
					}
				}
				tools = append(tools, tool)
				context = append(context, settings.NewObj("role", "tool", "name", p.Tool, "content", tool.Output))
			}
		}
		output := settings.NewObj()
		content := strings.Join(text, "\n")
		if content != "" {
			output.Set("content", content)
			root.Output, tr.Output = content, content
		}
		if th := strings.Join(thinking, "\n"); th != "" {
			output.Set("thinking", th)
		}
		if len(calls) > 0 {
			output.Set("tool_calls", calls)
		}
		var model any = undef
		if m.Info.ModelID != "" {
			model = m.Info.ModelID
		}
		t := m.Info.Tokens
		g := &Obs{Key: "gen:" + m.ID, ParentKey: "turn", Name: jsStr(or(model, "opencode generation")), Type: "generation",
			Start: at, End: end, Input: input, Output: output, Model: model,
			Usage: &Usage{Input: t.Input, Output: t.Output, CacheRead: t.Cache.Read, CacheWrite: t.Cache.Write}}
		if e := m.Info.Error; e != nil {
			if e.Name == "MessageAbortedError" {
				g.Level, g.StatusMessage = "WARNING", "aborted"
			} else {
				g.Level, g.StatusMessage = "ERROR", jsStr(or(e.Data.Message, or(e.Name, "error")))
			}
		}
		tr.Observations = append(append(tr.Observations, g), tools...)
	}
	if fromMsg != "" {
		for i, t := range traces {
			if t.Observations[0].Metadata[2].Value == fromMsg {
				return traces[i:]
			}
		}
	}
	return traces
}
