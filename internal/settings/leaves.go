package settings

import "strings"

// The pure leaf normalisers getSettings() and updateSettings() call: lib/theme.ts, lib/sounds.ts,
// lib/toast.ts, lib/appIcons.ts, lib/nav_placement.mjs, lib/pr_prompt_migration.mjs, and the MCP /
// extras / tools / extensions coercers of lib/settings.ts.

func coerceTheme(v any) string {
	if v == "light" {
		return "light"
	}
	return "dark"
}

var themeTokens = map[string]bool{
	"bg": true, "panel": true, "panel-2": true, "border": true, "line": true, "text": true, "text-dim": true,
	"accent": true, "violet": true, "blue": true, "green": true, "lime": true, "cyan": true, "teal": true,
	"amber": true, "orange": true, "red": true, "magenta": true, "slate": true, "slate-deep": true,
}

func coerceThemeColors(v any) *Obj {
	out := NewObj()
	if !objectLike(v) {
		return out
	}
	for _, e := range entries(v) {
		if s, ok := e.v.(string); ok && themeTokens[e.k] && jsTrim(s) != "" {
			out.Set(e.k, jsTrim(s))
		}
	}
	return out
}

func oneOf(v any, allowed []string, fb string) string {
	if s, ok := v.(string); ok {
		for _, a := range allowed {
			if s == a {
				return s
			}
		}
	}
	return fb
}

var (
	appIcons        = []string{"classic", "circuit", "flow"}
	bundledSounds   = []string{"chime", "ping", "pulse", "alert"}
	notifSounds     = append([]string{"system", "silent"}, bundledSounds...)
	categorySounds  = append([]string{"default"}, notifSounds...)
	toastPositions  = []string{"top-left", "top-center", "top-right", "bottom-left", "bottom-right", "center"}
	codexWebSearch  = []string{"default", "disabled", "cached", "live"}
	codexReasoning  = []string{"default", "auto", "concise", "detailed", "none"}
	navPlacements   = []string{"sidebar", "toolbox", "hidden"}
	legacyToolboxID = map[string]string{"scheduled": "/todos", "tools": "/tool-calls"}
)

func coerceAppIcon(v any) string           { return oneOf(v, appIcons, "classic") }
func coerceSound(v any) string             { return oneOf(v, bundledSounds, "chime") }
func coerceNotificationSound(v any) string { return oneOf(v, notifSounds, "system") }
func coerceCategorySound(v any) string     { return oneOf(v, categorySounds, "default") }
func coerceToastPosition(v any) string     { return oneOf(v, toastPositions, "bottom-left") }

// coerceToastOpacity / coerceToastOffset: Math.round(Number(v)), clamped; non-finite → the default.
func coerceToastOpacity(v any) float64 {
	n := jsRound(jsNumber(v))
	if !finite(n) {
		return 40
	}
	return min(100, max(0, n))
}

func coerceToastOffset(v any) float64 {
	n := jsRound(jsNumber(v))
	if !finite(n) {
		return 0
	}
	return min(2000, max(-2000, n))
}

// toBoolRecord: the boolean entries of a plain object, or undefined when there are none.
func toBoolRecord(v any) any {
	if !isPlainObject(v) {
		return undef
	}
	out := NewObj()
	for _, e := range entries(v) {
		if b, ok := e.v.(bool); ok {
			out.Set(e.k, b)
		}
	}
	if out.Len() == 0 {
		return undef
	}
	return out
}

func toStringRecord(v any) any {
	if !isPlainObject(v) {
		return undef
	}
	out := NewObj()
	for _, e := range entries(v) {
		out.Set(e.k, jsString(e.v))
	}
	return out
}

// trimmedID: `typeof raw?.id === "string" ? raw.id.trim() : ""`.
func trimmedID(raw any) string {
	if s, ok := get(raw, "id").(string); ok {
		return jsTrim(s)
	}
	return ""
}

func labelOr(raw any, id string) string {
	if s, ok := get(raw, "label").(string); ok && jsTrim(s) != "" {
		return jsTrim(s)
	}
	return id
}

func normalizeMcpServer(raw any) *Obj {
	id := trimmedID(raw)
	if id == "" {
		return nil
	}
	transport := "stdio"
	if get(raw, "transport") == "http" {
		transport = "http"
	}
	optStr := func(k string) any {
		if s, ok := get(raw, k).(string); ok {
			return s
		}
		return undef
	}
	var args any = undef
	if arr, ok := asArr(get(raw, "args")); ok {
		list := []any{}
		for _, a := range arr {
			if isString(a) {
				list = append(list, a)
			}
		}
		args = list
	}
	var oauth any = undef
	if o := get(raw, "oauth"); isPlainObject(o) {
		oauth = o
	}
	return NewObj(
		"id", id,
		"label", labelOr(raw, id),
		"enabled", boolOr(get(raw, "enabled"), true),
		"transport", transport,
		"command", optStr("command"),
		"args", args,
		"env", toStringRecord(get(raw, "env")),
		"url", optStr("url"),
		"headers", toStringRecord(get(raw, "headers")),
		"oauth", oauth,
		"repo_defaults", toBoolRecord(get(raw, "repo_defaults")),
	)
}

func normalizeMcp(raw any, d *Obj) *Obj {
	r := or(raw, NewObj())
	dm := d.Get("mcp").(*Obj)
	servers := dm.Get("servers")
	if arr, ok := asArr(get(r, "servers")); ok {
		list := []any{}
		for _, s := range arr {
			if n := normalizeMcpServer(s); n != nil {
				list = append(list, n)
			}
		}
		servers = list
	}
	return NewObj(
		"strict", boolOr(get(r, "strict"), dm.Get("strict").(bool)),
		"stackboard", boolOr(get(r, "stackboard"), dm.Get("stackboard").(bool)),
		"servers", servers,
	)
}

func normalizeExtraEntry(raw any) *Obj {
	id := trimmedID(raw)
	if id == "" {
		return nil
	}
	kind := "dir"
	if get(raw, "kind") == "url" {
		kind = "url"
	}
	return NewObj(
		"id", id,
		"label", labelOr(raw, id),
		"enabled", boolOr(get(raw, "enabled"), true),
		"kind", kind,
		"source", strOr(get(raw, "source"), ""),
		"repo_defaults", toBoolRecord(get(raw, "repo_defaults")),
	)
}

func normalizeExtras(raw any, fallback any) any {
	arr, ok := asArr(get(or(raw, NewObj()), "entries"))
	if !ok {
		return fallback
	}
	list := []any{}
	for _, e := range arr {
		if n := normalizeExtraEntry(e); n != nil {
			list = append(list, n)
		}
	}
	return NewObj("entries", list)
}

func normalizeToolDefaults(raw any) *Obj {
	defaults := NewObj()
	if r := get(raw, "defaults"); isPlainObject(r) {
		for _, e := range entries(r) {
			if e.k == "" || !truthy(e.v) || !objectLike(e.v) {
				continue
			}
			defaults.Set(e.k, NewObj("enabled", get(e.v, "enabled") != false, "repo_defaults", toBoolRecord(get(e.v, "repo_defaults"))))
		}
	}
	return NewObj("defaults", defaults)
}

// normalizeExtensions: a string list and a map of plain objects; an id persisted under the Gmail
// extension's old name follows it to Google.
func normalizeExtensions(raw any) *Obj {
	r := raw
	if !objectLike(r) {
		r = NewObj()
	}
	renamed := func(id string) string {
		if id == "gmail" {
			return "google"
		}
		return id
	}
	config := NewObj()
	for _, e := range entries(or(get(r, "config"), NewObj())) {
		if isPlainObject(e.v) {
			config.Set(renamed(e.k), e.v)
		}
	}
	setupDone := NewObj()
	for _, e := range entries(or(get(r, "setup_done"), NewObj())) {
		if f, ok := e.v.(float64); ok && finite(f) {
			setupDone.Set(renamed(e.k), f)
		}
	}
	disabled := strList(get(r, "disabled"), []any{})
	for i, id := range disabled {
		disabled[i] = renamed(id.(string))
	}
	return NewObj("disabled", disabled, "config", config, "setup_done", setupDone, "defaulted", strList(get(r, "defaulted"), []any{}))
}

// normalizeNavPlacement reads nav_placement off a parsed settings object, filtering it to the three
// valid values — or, absent, migrating the two keys it replaced (nav_moved, toolbox_promoted).
func normalizeNavPlacement(parsed any) *Obj {
	out := NewObj()
	if raw := get(parsed, "nav_placement"); isPlainObject(raw) {
		for _, e := range entries(raw) {
			// "/manager": the Manager's page is gone (2026-12-16), and so is where it was put.
			if s, ok := e.v.(string); ok && oneOf(s, navPlacements, "") != "" && e.k != "/manager" {
				out.Set(e.k, s)
			}
		}
		return out
	}
	if arr, ok := asArr(get(parsed, "nav_moved")); ok {
		for _, h := range arr {
			if s, ok := h.(string); ok {
				out.Set(s, "toolbox")
			}
		}
	}
	if arr, ok := asArr(get(parsed, "toolbox_promoted")); ok {
		for _, h := range arr {
			if s, ok := h.(string); ok {
				id, known := legacyToolboxID[s]
				if !known {
					id = "/" + s
				}
				out.Set(id, "sidebar")
			}
		}
	}
	return out
}

// prPromptRewrites: the `gh pr …` write-command spellings in a persisted agent prompt, and the `pr`
// MCP tool call each becomes (lib/pr_prompt_migration.mjs). Order matters: most specific first. Every
// TS pattern is a literal string matched globally, so plain replacement is the same operation.
var prPromptRewrites = [][2]string{
	{"write the comment to a file and pass `gh pr review --comment --body-file <file>`; do NOT use `--body \"$(cat <<'EOF' … )\"` (a `$(…)` command substitution trips Claude Code's injection guard and silently stalls this unattended session)", "call `pr(action: \"comment\", body: \"…\")` (the body is a plain string argument, so there is no shell quoting to get wrong)"},
	{"When you open a PR, write its body to a file and pass `gh pr create --body-file <file>`; do NOT use `--body \"$(cat <<'EOF' … )\"` (a `$(…)` command substitution trips Claude Code's injection guard and silently stalls this unattended session). Same for `gh pr comment` / `gh pr review` — use `--body-file`", "Open a PR with `pr(action: \"create\", title: \"…\", body: \"…\")` and comment with `pr(action: \"comment\", body: \"…\")` (the body is a plain string argument, so there is no shell quoting to get wrong)"},
	{"`gh pr merge --squash`", "`pr(action: \"merge\", method: \"squash\")`"},
	{"`gh pr merge`", "`pr(action: \"merge\")`"},
	{"`gh pr review --comment --body-file <file>`", "`pr(action: \"comment\", body: \"…\")`"},
	{"`gh pr review --comment`", "`pr(action: \"comment\", body: \"…\")`"},
	{"`gh pr review --request-changes`", "`pr(action: \"request_changes\", body: \"…\")`"},
	{"`gh pr review --approve`", "`pr(action: \"approve\")`"},
	{"`gh pr create --body-file <file>`", "`pr(action: \"create\", title: \"…\", body: \"…\")`"},
	{"`gh pr create`", "`pr(action: \"create\", title: \"…\", body: \"…\")`"},
	{"`gh pr comment`", "`pr(action: \"comment\", body: \"…\")`"},
	{"`gh pr review`", "`pr(action: \"comment\", body: \"…\")`"},
	{"`gh pr reopen`", "`pr(action: \"reopen\")`"},
	{"`gh pr ready`", "`pr(action: \"ready\")`"},
	{"`gh pr close`", "`pr(action: \"close\")`"},
	{"`gh pr edit`", "`pr(action: \"edit\")`"},
}

// MigratePrPromptText rewrites the `gh pr` write-command references in an agent prompt to the `pr`
// tool. Reads (`gh pr view`, `gh pr diff`) are untouched. Idempotent.
func MigratePrPromptText(text string) string {
	for _, r := range prPromptRewrites {
		text = strings.ReplaceAll(text, r[0], r[1])
	}
	return text
}
