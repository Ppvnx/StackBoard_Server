package agents

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var decimal = regexp.MustCompile(`^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$`)

// The normalisers sanitise untrusted on-disk / PATCH arrays (encoding/json generic values: map[string]any,
// []any, float64, string, bool, nil) with the TypeScript host's exact coercions, self-heals included.

// object is a value `typeof v === "object" && v !== null && !Array.isArray(v)`.
func object(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok
}

// str is lib/agents.ts str(): the value when it is a string, else the fallback.
func str(v any, fb string) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fb
}

// jsNumber is JavaScript's Number(v) for the values JSON can carry. A missing key is passed as an
// `undefined{}` and reads NaN.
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
		t := strings.TrimSpace(x)
		switch {
		case t == "":
			return 0
		case decimal.MatchString(t):
			n, _ := strconv.ParseFloat(t, 64) // an out-of-range literal is ±Inf, as in JS
			return n
		case len(t) > 2 && t[0] == '0' && strings.ContainsRune("xXoObB", rune(t[1])):
			base := map[byte]int{'x': 16, 'o': 8, 'b': 2}[t[1]|0x20]
			if n, err := strconv.ParseUint(t[2:], base, 64); err == nil {
				return float64(n)
			}
		case t == "Infinity" || t == "+Infinity":
			return math.Inf(1)
		case t == "-Infinity":
			return math.Inf(-1)
		}
		return math.NaN()
	case []any:
		if len(x) == 0 {
			return 0
		}
		if len(x) == 1 {
			if _, isObj := x[0].(map[string]any); !isObj {
				if s, ok := x[0].(string); ok {
					return jsNumber(s)
				}
				if f, ok := x[0].(float64); ok {
					return f
				}
				if x[0] == nil {
					return 0
				}
			}
		}
	}
	return math.NaN()
}

type undefined struct{}

// field reads a key, returning undefined{} when it is absent (so Number() of it is NaN, not 0).
func field(m map[string]any, k string) any {
	if v, ok := m[k]; ok {
		return v
	}
	return undefined{}
}

func finite(n float64) bool { return !math.IsNaN(n) && !math.IsInf(n, 0) }

// posInt: a positive finite number, floored; 0 = absent.
func posInt(v any) int {
	if n := jsNumber(v); finite(n) && n > 0 {
		return int(math.Floor(n))
	}
	return 0
}

// clampInt is the migrations' lclamp: a finite Number(v), floored and clamped, else the fallback.
func clampInt(v any, fb, lo, hi int) int {
	n := jsNumber(v)
	if !finite(n) {
		return fb
	}
	return int(math.Min(float64(hi), math.Max(float64(lo), math.Floor(n))))
}

// truthy is JavaScript truthiness.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil, undefined:
		return false
	case bool:
		return x
	case float64:
		return x != 0 && !math.IsNaN(x)
	case string:
		return x != ""
	}
	return true
}

func boolOr(v any, fb bool) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return fb
}

func boolRecord(v any) map[string]bool {
	m, ok := object(v)
	if !ok {
		return nil
	}
	out := map[string]bool{}
	for k, val := range m {
		if b, ok := val.(bool); ok {
			out[k] = b
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// strList: trimmed, de-duplicated non-empty strings, or nil.
func strList(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, x := range arr {
		if s, ok := x.(string); ok {
			if s = strings.TrimSpace(s); s != "" && !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	return out
}

func stringsOf(arr []any) []string {
	out := []string{}
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func normalizeExtras(v any) *Extras {
	m, ok := object(v)
	if !ok {
		return nil
	}
	skills, plugins := boolRecord(m["skills"]), boolRecord(m["plugins"])
	if skills == nil && plugins == nil {
		return nil
	}
	return &Extras{Skills: skills, Plugins: plugins}
}

func normalizeIoKeys(v any) []IoKey {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []IoKey
	for _, item := range arr {
		r, ok := object(item)
		if !ok {
			continue
		}
		key := strings.TrimSpace(str(r["key"], ""))
		if key == "" {
			continue
		}
		io := IoKey{Key: key, Label: strings.TrimSpace(str(r["label"], ""))}
		if b, ok := r["required"].(bool); ok {
			io.Required = ptr(b)
		}
		out = append(out, io)
	}
	return out
}

func normalizeOutputKeys(v any) []OutputKey {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []OutputKey
	for _, item := range arr {
		r, ok := object(item)
		if !ok {
			continue
		}
		key := strings.TrimSpace(str(r["key"], ""))
		if key == "" {
			continue
		}
		o := OutputKey{Key: key, Label: strings.TrimSpace(str(r["label"], ""))}
		if t := str(r["type"], ""); t == "string" || t == "boolean" || t == "enum" {
			o.Type = t
		}
		if e, ok := r["enum"].([]any); ok {
			if s := stringsOf(e); len(s) > 0 {
				o.Enum = s
			}
		}
		o.MaxLen = posInt(field(r, "maxLen"))
		if b, ok := r["optional"].(bool); ok {
			o.Optional = ptr(b)
		}
		if d, ok := r["default"].(string); ok {
			o.Default = ptr(d)
		}
		out = append(out, o)
	}
	return out
}

func validRole(s string) Role {
	if slices.Contains(LauncherRoles, Role(s)) {
		return Role(s)
	}
	return ""
}

// NormalizeAgents sanitises a settings.agents array (lib/agents.ts normalizeAgents): unknown keys drop,
// defaults fill (disabled, oneshot, no pin), duplicate ids keep the first, and two self-heals run — a
// pre-judge_inputs Judge gets the builtin inputs back, a pre-rename Manager its notification_* inputs and
// placeholders. check_template is deliberately not carried (a TS quirk kept for conformance).
func NormalizeAgents(raw any) []Agent {
	out := []Agent{}
	arr, ok := raw.([]any)
	if !ok {
		return out
	}
	seen := map[string]bool{}
	for _, item := range arr {
		r, ok := object(item)
		if !ok {
			continue
		}
		id := strings.TrimSpace(str(r["id"], ""))
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		a := Agent{
			ID:              id,
			Name:            strings.TrimSpace(str(r["name"], id)),
			Enabled:         boolOr(r["enabled"], false),
			Mode:            "oneshot",
			LauncherName:    str(r["launcher_name"], ""),
			LauncherRole:    validRole(str(r["launcher_role"], "")),
			SystemPrompt:    str(r["system_prompt"], ""),
			UserTemplate:    str(r["user_template"], ""),
			Inputs:          normalizeIoKeys(r["inputs"]),
			Outputs:         normalizeOutputKeys(r["outputs"]),
			MaxConcurrent:   posInt(field(r, "max_concurrent")),
			MCP:             boolRecord(r["mcp"]),
			Tools:           strList(r["tools"]),
			DisallowedTools: strList(r["disallowed_tools"]),
			Extras:          normalizeExtras(r["extras"]),
			MaxTokens:       posInt(field(r, "max_tokens")),
			TimeoutSec:      posInt(field(r, "timeout_sec")),
		}
		if a.Name == "" {
			a.Name = id
		}
		if r["mode"] == "session" {
			a.Mode = "session"
		}
		if k := str(r["kickoff_template"], ""); strings.TrimSpace(k) != "" {
			a.KickoffTemplate = k
		}
		if b := str(r["builtin"], ""); builtinAgentIDs[b] {
			a.Builtin = b
		}
		out = append(out, a)
	}

	first := func(id string) *Agent {
		for i := range out {
			if out[i].ID == id || out[i].Builtin == id {
				return &out[i]
			}
		}
		return nil
	}
	hasInput := func(a *Agent, key string) bool {
		return slices.ContainsFunc(a.Inputs, func(io IoKey) bool { return io.Key == key })
	}
	seedInputs := func(id string) []IoKey {
		for _, b := range BuiltinAgents() {
			if b.Builtin == id {
				return b.Inputs
			}
		}
		return nil
	}
	if j := first("judge"); j != nil && !hasInput(j, "manager_addendum") {
		j.Inputs = seedInputs("judge")
	}
	if m := first("manager"); m != nil {
		if !hasInput(m, "notification_id") {
			m.Inputs = seedInputs("manager")
		}
		m.SystemPrompt = strings.NewReplacer("{id}", "{notification_id}", "{type}", "{notification_type}",
			"{title}", "{notification_title}").Replace(m.SystemPrompt)
	}
	return out
}

func normalizeMapping(v any) map[string]string {
	m, ok := object(v)
	if !ok {
		return nil
	}
	out := map[string]string{}
	for k, val := range m {
		if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
			out[k] = s
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeStepConfig(v any) map[string]any {
	m, ok := object(v)
	if !ok {
		return nil
	}
	out := map[string]any{}
	for k, val := range m {
		switch val.(type) {
		case string, float64, bool:
			out[k] = val
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// normalizeStepRef falls back to the wake_task action for an old `self` ref or anything malformed.
func normalizeStepRef(v any) StepRef {
	if r, ok := object(v); ok {
		switch r["kind"] {
		case "agent":
			if id := strings.TrimSpace(str(r["agentId"], "")); id != "" {
				return StepRef{Kind: "agent", AgentID: id}
			}
		case "action":
			if id := strings.TrimSpace(str(r["actionId"], "")); id != "" {
				return StepRef{Kind: "action", ActionID: id}
			}
		case "event":
			if ev := str(r["event"], ""); eventSet[ev] {
				return StepRef{Kind: "event", Event: ev}
			}
		}
	}
	return StepRef{Kind: "action", ActionID: "wake_task"}
}

func normalizeGate(v any) *Gate {
	r, ok := object(v)
	if !ok {
		return nil
	}
	key := strings.TrimSpace(str(r["key"], ""))
	if key == "" {
		return nil
	}
	g := &Gate{Key: key}
	if s, ok := r["equals"].(string); ok {
		g.Equals = ptr(s)
	}
	if s, ok := r["not_equals"].(string); ok {
		g.NotEquals = ptr(s)
	}
	return g
}

func normalizeConditions(v any) *Conditions {
	r, ok := object(v)
	if !ok {
		return nil
	}
	c := Conditions{}
	set := false
	if arr, ok := r["notificationTypes"].([]any); ok {
		c.NotificationTypes, set = stringsOf(arr), true
	}
	if arr, ok := r["repoIds"].([]any); ok {
		c.RepoIDs, set = []float64{}, true
		for _, x := range arr {
			if n, ok := x.(float64); ok {
				c.RepoIDs = append(c.RepoIDs, n)
			}
		}
	}
	if n, ok := r["minBodyChars"].(float64); ok {
		c.MinBodyChars, set = ptr(int(math.Max(0, math.Floor(n)))), true
	}
	if arr, ok := r["botAllowlist"].([]any); ok {
		c.BotAllowlist, set = []string{}, true
		for _, s := range stringsOf(arr) {
			if s = strings.TrimSpace(s); s != "" {
				c.BotAllowlist = append(c.BotAllowlist, s)
			}
		}
	}
	for key, dst := range map[string]*string{"slackChannel": &c.SlackChannel, "textRegex": &c.TextRegex, "cadence": &c.Cadence} {
		if s := strings.TrimSpace(str(r[key], "")); s != "" {
			*dst, set = s, true
		}
	}
	if !set {
		return nil
	}
	return &c
}

func normalizeStep(v any) (Step, bool) {
	var r map[string]any
	switch x := v.(type) {
	case map[string]any:
		r = x
	case []any: // typeof [] === "object": an array is a step with nothing set
		r = map[string]any{}
	default:
		return Step{}, false
	}
	step := Step{Ref: normalizeStepRef(r["ref"]), ID: strings.TrimSpace(str(r["id"], "")), Gate: normalizeGate(r["gate"]),
		Optional: r["optional"] == true, SkipIfDisabled: r["skip_if_disabled"] == true,
		Mapping: normalizeMapping(r["mapping"]), Config: normalizeStepConfig(r["config"])}

	ref, _ := object(r["ref"])
	wasSelf := ref != nil && ref["kind"] == "self"
	isWake := step.Ref.Kind == "action" && step.Ref.ActionID == "wake_task"
	pt := str(r["prompt_template"], "")
	knobs := []struct {
		key string
		dst **bool
	}{{"inject_only", &step.InjectOnly}, {"auto_restart_pty", &step.AutoRestartPty}, {"notification", &step.Notification}}

	if isWake && (wasSelf || pt != "") {
		// A legacy rule step: rebuild the wake_task contract (task_id + prompt in mapping, knobs in config).
		m := map[string]string{}
		for k, val := range step.Mapping {
			m[k] = val
		}
		if _, ok := m["task_id"]; !ok {
			m["task_id"] = "event.task_id"
		}
		if pt != "" && m["prompt"] == "" {
			m["prompt"] = "template:" + pt
		}
		step.Mapping = m
		cfg := map[string]any{}
		for k, val := range step.Config {
			cfg[k] = val
		}
		for _, k := range knobs {
			if b, ok := r[k.key].(bool); ok {
				if _, set := cfg[k.key]; !set {
					cfg[k.key] = b
				}
			}
		}
		if len(cfg) > 0 {
			step.Config = cfg
		}
	} else {
		if pt != "" && step.Mapping["prompt"] == "" {
			m := map[string]string{"prompt": "template:" + pt}
			for k, val := range step.Mapping {
				if k != "prompt" {
					m[k] = val
				}
			}
			step.Mapping = m
		}
		for _, k := range knobs {
			if b, ok := r[k.key].(bool); ok {
				*k.dst = ptr(b)
			}
		}
	}
	return step, true
}

// NormalizeSteps sanitises a flow's steps array.
func NormalizeSteps(raw any) []Step {
	out := []Step{}
	arr, _ := raw.([]any)
	for _, item := range arr {
		if s, ok := normalizeStep(item); ok {
			out = append(out, s)
		}
	}
	return out
}

func seedFlow(id string) *Flow {
	for _, f := range BuiltinFlows() {
		if f.Builtin == id {
			return &f
		}
	}
	return nil
}

// NormalizeFlows sanitises a settings.flows array (lib/agents.ts normalizeFlows): drops the removed
// pr_merged builtin, flows with an unknown event or no steps; migrates the legacy trigger shape to one
// step; and self-heals old session_stop / pr_review / manager_* overrides onto today's chains.
func NormalizeFlows(raw any) []Flow {
	out := []Flow{}
	arr, ok := raw.([]any)
	if !ok {
		return out
	}
	seen := map[string]bool{}
	for _, item := range arr {
		r, ok := object(item)
		if !ok {
			continue
		}
		id := strings.TrimSpace(str(r["id"], ""))
		if id == "" || seen[id] {
			continue
		}
		if r["builtin"] == "pr_merged" || id == "pr_merged" {
			continue
		}
		event, _ := r["event"].(string)
		if !eventSet[event] {
			continue
		}
		var steps []Step
		_, hasTarget := r["target"]
		_, hasPrompt := r["prompt_template"]
		switch {
		case isArray(r["steps"]):
			steps = NormalizeSteps(r["steps"])
		case hasTarget || hasPrompt:
			// Legacy trigger shape ({target, prompt_template, …}) → one step, knobs in config.
			config := map[string]any{}
			for _, k := range []string{"inject_only", "auto_restart_pty", "notification"} {
				if b, ok := r[k].(bool); ok {
					config[k] = b
				}
			}
			ref := normalizeStepRef(r["target"])
			mapping := map[string]string{}
			if ref.Kind == "action" && ref.ActionID == "wake_task" {
				mapping["task_id"] = "event.task_id"
			}
			if pt := str(r["prompt_template"], ""); pt != "" {
				mapping["prompt"] = "template:" + pt
			}
			s := Step{Ref: ref}
			if len(mapping) > 0 {
				s.Mapping = mapping
			}
			if len(config) > 0 {
				s.Config = config
			}
			steps = []Step{s}
		}
		if len(steps) == 0 {
			continue
		}
		seen[id] = true
		f := Flow{ID: id, Name: strings.TrimSpace(str(r["name"], id)), Enabled: boolOr(r["enabled"], false), Event: event,
			Conditions: normalizeConditions(r["conditions"]), Steps: steps, Builtin: str(r["builtin"], "")}
		if f.Name == "" {
			f.Name = id
		}
		out = append(out, f)
	}

	find := func(id string) *Flow {
		for i := range out {
			if out[i].ID == id || out[i].Builtin == id {
				return &out[i]
			}
		}
		return nil
	}
	if ss := find("session_stop"); ss != nil {
		handledStops := slices.ContainsFunc(ss.Steps, func(s Step) bool {
			return (s.Ref.Kind == "event" && s.Ref.Event == "judge.manager_resolvable") || (s.Ref.Kind == "agent" && s.Ref.AgentID == "manager")
		})
		hasDerive := slices.ContainsFunc(ss.Steps, func(s Step) bool { return s.Ref.Kind == "action" && s.Ref.ActionID == "judge_inputs" })
		if !hasDerive {
			ss.Steps = seedFlow("session_stop").Steps
		}
		// A pre-SSH override's extract step lacks the remote_host mapping: patch just that.
		for i, s := range ss.Steps {
			if s.Ref.Kind == "action" && s.Ref.ActionID == "extract_transcript" && s.Mapping["remote_host"] == "" {
				m := map[string]string{"remote_host": "event.remote_host"}
				for k, v := range s.Mapping {
					if k != "remote_host" {
						m[k] = v
					}
				}
				ss.Steps[i].Mapping = m
			}
		}
		if handledStops && find("manager_session_handoff") == nil {
			seed := seedFlow("manager_session_handoff")
			seed.Enabled = true
			out = append(out, *seed)
		}
	}
	if pr := find("pr_review"); pr != nil &&
		!slices.ContainsFunc(pr.Steps, func(s Step) bool { return s.Ref.Kind == "agent" && s.Ref.AgentID == "pr_feedback_triage" }) {
		seed := seedFlow("pr_review")
		if i := slices.IndexFunc(pr.Steps, func(s Step) bool { return s.Ref.Kind == "action" && s.Ref.ActionID == "wake_task" }); i >= 0 {
			if pr.Steps[i].Gate == nil {
				g := *seed.Steps[1].Gate
				pr.Steps[i].Gate = &g
			}
			pr.Steps = append([]Step{seed.Steps[0]}, pr.Steps...)
		}
	}
	rename := map[string]string{"id": "notification_id", "type": "notification_type", "title": "notification_title"}
	for fi := range out {
		f := &out[fi]
		if f.Builtin != "manager_notifications" && f.Builtin != "manager_session_handoff" {
			continue
		}
		for si := range f.Steps {
			if f.Steps[si].Mapping == nil {
				continue
			}
			fixed := map[string]string{}
			renameSrc := func(v string) string {
				if k, ok := rename[strings.TrimPrefix(v, "event.")]; ok && strings.HasPrefix(v, "event.") {
					return "event." + k
				}
				return v
			}
			// Legacy keys first, so a key that is already current wins a collision (TS: insertion order).
			for k, v := range f.Steps[si].Mapping {
				if nk, ok := rename[k]; ok {
					fixed[nk] = renameSrc(v)
				}
			}
			for k, v := range f.Steps[si].Mapping {
				if _, ok := rename[k]; !ok {
					fixed[k] = renameSrc(v)
				}
			}
			f.Steps[si].Mapping = fixed
		}
		if c := f.Conditions; c != nil && slices.Contains(c.NotificationTypes, "session_ready") {
			types := make([]string, len(c.NotificationTypes))
			for i, t := range c.NotificationTypes {
				types[i] = t
				if t == "session_ready" {
					types[i] = "session_stopped"
				}
			}
			cc := *c
			cc.NotificationTypes = types
			f.Conditions = &cc
		}
	}
	return out
}

func isArray(v any) bool {
	_, ok := v.([]any)
	return ok
}
