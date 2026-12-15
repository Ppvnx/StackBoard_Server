package settings

import (
	"math"
	"strconv"
	"strings"
)

// The wire contract of /api/v2/settings: lib/api_v2/schemas/config.ts settingsSchema (the response,
// and the parse OUTPUT is what ships) and updateSettingsBody (the PATCH body). A small subset of zod 4,
// reproducing what those schemas do: a looseObject passes unknown top-level keys through, the typed
// sub-resources (providers, launchers, launcher_roles, custom tabs, agents, flows) strip unknown keys,
// output keys come in schema order, and every issue carries zod's own message.

// Issue is one validation failure, as the v2 error `details` carry it.
type Issue struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

type zctx struct {
	issues []Issue
}

func (c *zctx) add(path []string, msg string) {
	c.issues = append(c.issues, Issue{strings.Join(path, "."), msg})
}

func pathOf(path []string, k string) []string {
	return append(append([]string(nil), path...), k)
}

type schema interface {
	parse(c *zctx, v any, path []string) any
	expected() string
}

// received is zod's name for a value's type.
func received(v any) string {
	switch v.(type) {
	case undefinedT:
		return "undefined"
	case nil:
		return "null"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	case []any:
		return "array"
	}
	return "object"
}

func typeIssue(c *zctx, s schema, v any, path []string) {
	c.add(path, "Invalid input: expected "+s.expected()+", received "+received(v))
}

type zString struct{ min int }

func (zString) expected() string { return "string" }
func (s zString) parse(c *zctx, v any, path []string) any {
	str, ok := v.(string)
	if !ok {
		typeIssue(c, s, v, path)
		return v
	}
	if utf16Len(str) < s.min {
		c.add(path, "Too small: expected string to have >="+strconv.Itoa(s.min)+" characters")
	}
	return v
}

type zBool struct{}

func (zBool) expected() string { return "boolean" }
func (s zBool) parse(c *zctx, v any, path []string) any {
	if !isBool(v) {
		typeIssue(c, s, v, path)
	}
	return v
}

type zInt struct{}

func (zInt) expected() string { return "number" }
func (s zInt) parse(c *zctx, v any, path []string) any {
	f, ok := v.(float64)
	switch {
	case !ok || !finite(f):
		typeIssue(c, s, v, path)
	case math.Trunc(f) != f:
		c.add(path, "Invalid input: expected int, received number")
	case f > maxSafeInt:
		c.add(path, "Too big: expected int to be <=9007199254740991")
	case f < -maxSafeInt:
		c.add(path, "Too small: expected int to be >=-9007199254740991")
	}
	return v
}

const maxSafeInt = 9007199254740991

type zEnum []string

func (zEnum) expected() string { return "string" }
func (s zEnum) parse(c *zctx, v any, path []string) any {
	if str, ok := v.(string); ok {
		for _, x := range s {
			if x == str {
				return v
			}
		}
	}
	quoted := make([]string, len(s))
	for i, x := range s {
		quoted[i] = strconv.Quote(x)
	}
	c.add(path, "Invalid option: expected one of "+strings.Join(quoted, "|"))
	return v
}

type zUnknown struct{}

func (zUnknown) expected() string                     { return "unknown" }
func (zUnknown) parse(_ *zctx, v any, _ []string) any { return v }

type zArray struct{ item schema }

func (zArray) expected() string { return "array" }
func (s zArray) parse(c *zctx, v any, path []string) any {
	arr, ok := v.([]any)
	if !ok {
		typeIssue(c, s, v, path)
		return v
	}
	out := make([]any, len(arr))
	for i, e := range arr {
		out[i] = s.item.parse(c, e, pathOf(path, strconv.Itoa(i)))
	}
	return out
}

type zRecord struct{ value schema }

func (zRecord) expected() string { return "record" }
func (s zRecord) parse(c *zctx, v any, path []string) any {
	o, ok := v.(*Obj)
	if !ok {
		typeIssue(c, s, v, path)
		return v
	}
	out := NewObj()
	for _, k := range o.Keys() {
		out.Set(k, s.value.parse(c, o.vals[k], pathOf(path, k)))
	}
	return out
}

type zNullable struct{ inner schema }

func (s zNullable) expected() string { return s.inner.expected() }
func (s zNullable) parse(c *zctx, v any, path []string) any {
	if v == nil {
		return nil
	}
	return s.inner.parse(c, v, path)
}

type field struct {
	name     string
	s        schema
	optional bool
}

type zObject struct {
	fields []field
	loose  bool // looseObject: unknown keys pass through (else they are stripped)
}

func (zObject) expected() string { return "object" }
func (s zObject) parse(c *zctx, v any, path []string) any {
	o, ok := v.(*Obj)
	if !ok {
		typeIssue(c, s, v, path)
		return v
	}
	out := NewObj()
	known := map[string]bool{}
	for _, f := range s.fields {
		known[f.name] = true
		val := o.Get(f.name)
		if val == undef {
			if !f.optional {
				typeIssue(c, f.s, val, pathOf(path, f.name))
			}
			continue
		}
		out.Set(f.name, f.s.parse(c, val, pathOf(path, f.name)))
	}
	if s.loose {
		for _, k := range o.Keys() {
			if !known[k] && o.vals[k] != undef {
				out.Set(k, o.vals[k])
			}
		}
	}
	return out
}

// partial makes every field optional, as zod's .partial() does.
func (s zObject) partial() zObject {
	fields := make([]field, len(s.fields))
	for i, f := range s.fields {
		f.optional = true
		fields[i] = f
	}
	return zObject{fields, s.loose}
}

// with replaces one field in place, as zod's .extend() does for a key that exists.
func (s zObject) with(f field) zObject {
	fields := append([]field(nil), s.fields...)
	for i := range fields {
		if fields[i].name == f.name {
			fields[i] = f
		}
	}
	return zObject{fields, s.loose}
}

// zUnion is the first option that parses cleanly, else zod's single "Invalid input".
type zUnion []schema

func (zUnion) expected() string { return "union" }
func (s zUnion) parse(c *zctx, v any, path []string) any {
	for _, opt := range s {
		var trial zctx
		out := opt.parse(&trial, v, path)
		if len(trial.issues) == 0 {
			return out
		}
	}
	c.add(path, "Invalid input")
	return v
}

type zLiteral string

func (zLiteral) expected() string { return "literal" }
func (s zLiteral) parse(c *zctx, v any, path []string) any {
	if v != string(s) {
		c.add(path, "Invalid input: expected "+strconv.Quote(string(s)))
	}
	return v
}

func req(name string, s schema) field { return field{name, s, false} }
func opt(name string, s schema) field { return field{name, s, true} }

var (
	zStr  = zString{}
	zSlug = zString{min: 1}

	configGroup = zRecord{zUnknown{}}

	launcherRoleEnum = zEnum{"oneshot_easy", "oneshot_medium", "interactive_medium", "interactive_hard"}

	launcherSchema = zObject{fields: []field{
		req("name", zStr), opt("provider", zStr), opt("cmd", zStr), opt("model", zStr),
		opt("judge_only", zBool{}), opt("waterfall", zArray{zStr}),
	}}
	launcherRolesSchema = zObject{fields: []field{
		req("oneshot_easy", zStr), req("oneshot_medium", zStr), req("interactive_medium", zStr), req("interactive_hard", zStr),
	}}
	providerSchema = zObject{fields: []field{
		req("id", zSlug), opt("name", zStr), req("label", zStr),
		req("type", zEnum{"claude-code", "codex", "agy", "pi", "cursor", "opencode", "anthropic-api", "openai-api"}),
		req("env", zRecord{zStr}), opt("reset_local_env", zBool{}),
		opt("models", zArray{zObject{fields: []field{req("name", zStr), req("id", zStr)}}}),
	}}
	customTabSchema = zObject{fields: []field{req("id", zSlug), req("label", zStr), req("url", zStr), opt("icon", zStr)}}
	boolRecord      = zRecord{zBool{}}
	agentSchema     = zObject{fields: []field{
		req("id", zSlug), req("name", zStr), req("enabled", zBool{}), req("mode", zEnum{"oneshot", "session"}),
		req("launcher_name", zStr), req("launcher_role", zNullable{launcherRoleEnum}), req("system_prompt", zStr),
		opt("user_template", zStr),
		opt("inputs", zArray{zObject{fields: []field{req("key", zSlug), opt("label", zStr), opt("required", zBool{})}}}),
		opt("outputs", zArray{zObject{fields: []field{
			req("key", zSlug), opt("label", zStr), opt("type", zEnum{"string", "boolean", "enum"}), opt("enum", zArray{zStr}),
			opt("maxLen", zInt{}), opt("optional", zBool{}), opt("default", zStr),
		}}}),
		opt("max_concurrent", zInt{}), opt("mcp", boolRecord), opt("tools", zArray{zStr}), opt("disallowed_tools", zArray{zStr}),
		opt("extras", zObject{fields: []field{opt("skills", boolRecord), opt("plugins", boolRecord)}}),
		opt("max_tokens", zInt{}), opt("timeout_sec", zInt{}), opt("kickoff_template", zStr), opt("check_template", zStr),
		opt("builtin", zStr),
	}}
	flowEvent = zEnum{
		"pr.merged", "ci.failed_on_pr", "pr.review_received", "pr.merge_blocked", "notification.created", "session.stopped",
		"judge.manager_resolvable", "slack.message", "schedule.fired", "slack.conversation_seen", "gmail.thread_seen",
		"priority.plate_changed", "people.activity_changed", "meet.joined",
	}
	flowStepSchema = zObject{fields: []field{
		req("ref", zUnion{
			zObject{fields: []field{req("kind", zLiteral("agent")), req("agentId", zSlug)}},
			zObject{fields: []field{req("kind", zLiteral("action")), req("actionId", zSlug)}},
			zObject{fields: []field{req("kind", zLiteral("event")), req("event", flowEvent)}},
		}),
		opt("id", zStr),
		opt("gate", zObject{fields: []field{req("key", zSlug), opt("equals", zStr), opt("not_equals", zStr)}}),
		opt("optional", zBool{}), opt("skip_if_disabled", zBool{}), opt("mapping", zRecord{zStr}),
		opt("config", zRecord{zUnion{zStr, zNumber{}, zBool{}}}),
		opt("inject_only", zBool{}), opt("auto_restart_pty", zBool{}), opt("notification", zBool{}),
	}}
	flowSchema = zObject{fields: []field{
		req("id", zSlug), req("name", zStr), req("enabled", zBool{}), req("event", flowEvent),
		opt("conditions", zObject{fields: []field{
			opt("notificationTypes", zArray{zStr}), opt("repoIds", zArray{zInt{}}), opt("minBodyChars", zInt{}),
			opt("botAllowlist", zArray{zStr}), opt("slackChannel", zStr), opt("textRegex", zStr), opt("cadence", zStr),
		}}),
		req("steps", zArray{flowStepSchema}), opt("builtin", zStr),
	}}

	// SettingsSchema is config.ts settingsSchema.
	settingsSchema = zObject{loose: true, fields: []field{
		req("theme", zStr), req("theme_colors", zRecord{zStr}), req("app_icon", zStr), req("away", zBool{}),
		req("parent_dir", zStr), req("branch_prefix", zStr),
		req("providers", zArray{providerSchema}), req("launchers", zArray{launcherSchema}), req("default_launcher", zStr),
		req("launcher_roles", launcherRolesSchema), req("custom_tabs", zArray{customTabSchema}),
		req("agents", zArray{agentSchema}), req("flows", zArray{flowSchema}),
		req("disabled_hooks", zArray{zStr}), req("nav_placement", zRecord{zEnum{"sidebar", "toolbox", "hidden"}}),
		req("nav_order", zArray{zStr}), req("nav_bottom", zArray{zStr}),
		req("sessions", configGroup), req("ui", configGroup),
		req("jira", configGroup), req("detect", configGroup), req("tool_logging", configGroup), req("github", configGroup),
		req("concurrency", configGroup), req("chat", configGroup), req("terminal", configGroup), req("queue", configGroup),
		req("priority", configGroup), req("people", configGroup), req("token_saving", configGroup), req("auto_close", configGroup),
		req("stuck_bg_task", configGroup), req("worktree_gc", configGroup), req("prompt_log", configGroup),
		req("crash_guard", configGroup), req("cron", configGroup), req("asset_gen", configGroup), req("meet", configGroup),
		req("morning_warm", configGroup), req("codex", configGroup), req("agy", configGroup), req("gemini", configGroup),
		req("slack", configGroup), req("slack_conversation", configGroup), req("google", configGroup), req("gmail", configGroup),
		req("notifications", configGroup), req("toasts", configGroup), req("mcp", configGroup), req("skills", configGroup),
		req("plugins", configGroup), req("tools", configGroup), req("setup", configGroup), req("extensions", configGroup),
	}}

	// updateSettingsBody is settingsSchema.partial(), with launcher_roles itself partial (per-role PATCH).
	updateSettingsBody = settingsSchema.partial().with(opt("launcher_roles", launcherRolesSchema.partial()))
)

type zNumber struct{}

func (zNumber) expected() string { return "number" }
func (s zNumber) parse(c *zctx, v any, path []string) any {
	if f, ok := v.(float64); !ok || !finite(f) {
		typeIssue(c, s, v, path)
	}
	return v
}

// Wire shapes a settings document for the wire exactly as the TS route's response parse does. Issues
// mean the stored settings miss the declared schema — the TS route answers that with a 500.
func Wire(doc *Obj) (*Obj, []Issue) {
	var c zctx
	out := settingsSchema.parse(&c, doc, nil)
	if len(c.issues) > 0 {
		return nil, c.issues
	}
	return out.(*Obj), nil
}

// parseUpdateBody validates a PATCH body and returns zod's parse output (typed entries stripped).
func parseUpdateBody(v any) (*Obj, []Issue) {
	var c zctx
	out := updateSettingsBody.parse(&c, v, nil)
	if len(c.issues) > 0 {
		return nil, c.issues
	}
	return out.(*Obj), nil
}
