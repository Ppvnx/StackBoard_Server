package settings

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// normalize is the body of lib/settings.ts getSettings() after the file is parsed: every legacy shape
// migrated, every leaf clamped, unknown top-level keys kept. d is a fresh DEFAULT_SETTINGS. It returns
// the normalised document and, when the file predates the two-tier provider shape, the text getSettings
// writes back once (taken BEFORE the legacy judge/auto_start/ire keys are stripped, as TS does).
func normalize(parsed any, d *Obj, h AgentHooks) (*Obj, []byte, error) {
	if parsed == nil {
		return nil, nil, errors.New("TypeError: Cannot read properties of null (reading 'detect')")
	}
	D := func(path ...string) any { return getPath(d, path...) }
	P := func(path ...string) any { return getPath(parsed, path...) }

	m := merged(d, parsed)

	rawDetect := or(P("detect"), NewObj())
	m.Set("theme", coerceTheme(P("theme")))
	m.Set("theme_colors", coerceThemeColors(P("theme_colors")))
	m.Set("app_icon", coerceAppIcon(P("app_icon")))
	m.Set("jira", merged(D("jira"), or(P("jira"), NewObj())))
	g := or(P("gemini"), NewObj())
	gem := NewObj()
	for _, k := range []string{"gcloud_account", "project", "billing_account", "spend_report"} {
		gem.Set(k, strOr(get(g, k), D("gemini", k).(string)))
	}
	m.Set("gemini", gem)
	m.Set("detect", NewObj(
		"review_command_patterns", or(get(rawDetect, "review_command_patterns"), D("detect", "review_command_patterns")),
		"testing_command_patterns", or(get(rawDetect, "testing_command_patterns"), or(get(rawDetect, "workflow_command_patterns"), D("detect", "testing_command_patterns"))),
	))
	m.Set("tool_logging", NewObj("command_whitelist", strList(P("tool_logging", "command_whitelist"), D("tool_logging", "command_whitelist").([]any))))
	m.Set("github", NewObj("labels", strList(P("github", "labels"), D("github", "labels").([]any))))
	m.Set("concurrency", merged(D("concurrency"), or(P("concurrency"), NewObj())))
	m.Set("chat", merged(D("chat"), or(P("chat"), NewObj())))
	m.Set("terminal", normalizeTerminal(P("terminal"), D("terminal").(*Obj)))
	m.Set("people", normalizePeople(P("people")))
	m.Set("priority", normalizePriority(P("priority"), D("priority").(*Obj)))
	m.Set("queue", NewObj("prompt_delay_sec", math.Floor(numSetting(P("queue", "prompt_delay_sec"), D("queue", "prompt_delay_sec").(float64), 0, 60))))
	m.Set("token_saving", normalizeTokenSaving(P("token_saving"), P("auto_start", "inject_only"), D("token_saving").(*Obj)))
	m.Set("auto_close", NewObj("idle_minutes", intKnob(P("auto_close", "idle_minutes"), D("auto_close", "idle_minutes").(float64), func(n float64) (float64, bool) {
		f := math.Floor(n)
		switch {
		case f < 0:
			return -1, true
		case f == 0:
			return 0, false
		}
		return min(1440, max(1, f)), true
	})))
	m.Set("stuck_bg_task", NewObj("minutes", posKnob(P("stuck_bg_task", "minutes"), D("stuck_bg_task", "minutes").(float64), 1, 1440)))
	m.Set("worktree_gc", NewObj("keep_days", keepDays(P("worktree_gc", "keep_days"), D("worktree_gc", "keep_days").(float64))))
	m.Set("prompt_log", NewObj("keep_days", keepDays(P("prompt_log", "keep_days"), D("prompt_log", "keep_days").(float64))))
	m.Set("crash_guard", NewObj("max_restarts", intKnob(P("crash_guard", "max_restarts"), D("crash_guard", "max_restarts").(float64), func(n float64) (float64, bool) {
		return min(20, math.Floor(n)), n >= 0
	})))
	m.Set("cron", NewObj("keep_runs", intKnob(P("cron", "keep_runs"), D("cron", "keep_runs").(float64), func(n float64) (float64, bool) {
		return min(500, math.Floor(n)), n >= 1
	})))
	m.Set("meet", normalizeMeet(P("meet"), D("meet").(*Obj)))
	ag := NewObj()
	for _, k := range []string{"image_command", "split_command"} {
		if s, ok := P("asset_gen", k).(string); ok {
			ag.Set(k, jsTrim(s))
		} else {
			ag.Set(k, D("asset_gen", k))
		}
	}
	m.Set("asset_gen", ag)
	m.Set("morning_warm", NewObj("trigger_ids", triggerIDs(P("morning_warm"))))
	m.Set("providers", D("providers"))
	m.Set("launchers", D("launchers"))
	m.Set("default_launcher", D("default_launcher"))
	m.Set("codex", normalizeCodex(P("codex"), D("codex").(*Obj)))
	agyFullscreen := D("agy", "fullscreen").(bool)
	if b, ok := P("agy", "fullscreen").(bool); ok {
		agyFullscreen = b
	} else if b, ok := P("terminal", "fullscreen").(bool); ok {
		agyFullscreen = b
	}
	m.Set("agy", NewObj(
		"fullscreen", agyFullscreen,
		"terminal_sandbox", P("agy", "terminal_sandbox") == true,
		"remote_control", P("agy", "remote_control") != false,
	))
	googleSrc := merged(or(P("gmail"), NewObj()), or(P("google"), NewObj()))
	goo := NewObj()
	for _, k := range []string{"client_id", "client_secret", "refresh_token", "account"} {
		goo.Set(k, strOr(googleSrc.Get(k), D("google", k).(string)))
	}
	m.Set("google", goo)
	m.Set("gmail", normalizeGmail(or(P("gmail"), NewObj()), D("gmail").(*Obj)))
	m.Set("slack", normalizeSlack(P("slack"), D("slack").(*Obj)))
	m.Set("slack_conversation", normalizeSlackConversation(parsed, D("slack_conversation").(*Obj)))
	m.Set("notifications", normalizeNotifications(P("notifications"), D("notifications").(*Obj)))
	m.Set("toasts", NewObj(
		"enabled", boolOr(P("toasts", "enabled"), D("toasts", "enabled").(bool)),
		"position", coerceToastPosition(P("toasts", "position")),
		"duration_sec", math.Floor(numSetting(P("toasts", "duration_sec"), D("toasts", "duration_sec").(float64), 1, 600)),
		"opacity", coerceToastOpacity(P("toasts", "opacity")),
		"offset_x", coerceToastOffset(P("toasts", "offset_x")),
		"offset_y", coerceToastOffset(P("toasts", "offset_y")),
	))
	m.Set("mcp", normalizeMcp(P("mcp"), d))
	var preset any
	if s, ok := P("setup", "preset").(string); ok {
		preset = s
	}
	m.Set("setup", NewObj("preset", preset))
	m.Set("skills", normalizeExtras(P("skills"), D("skills")))
	m.Set("plugins", normalizeExtras(P("plugins"), D("plugins")))
	m.Set("tools", normalizeToolDefaults(P("tools")))
	if arr, ok := asArr(P("disabled_hooks")); ok {
		list := make([]any, len(arr))
		for i, x := range arr {
			list[i] = jsString(x)
		}
		m.Set("disabled_hooks", list)
	} else {
		m.Set("disabled_hooks", D("disabled_hooks"))
	}
	if arr, ok := asArr(P("custom_tabs")); ok {
		list := []any{}
		for _, t := range arr {
			id, idOK := get(t, "id").(string)
			if idOK && isString(get(t, "label")) && isString(get(t, "url")) && id != "" {
				list = append(list, t)
			}
		}
		m.Set("custom_tabs", list)
	} else {
		m.Set("custom_tabs", D("custom_tabs"))
	}
	m.Set("nav_placement", normalizeNavPlacement(parsed))
	m.Set("extensions", normalizeExtensions(P("extensions")))
	m.Set("nav_order", stringsOrDefault(P("nav_order"), D("nav_order")))
	m.Set("nav_bottom", stringsOrDefault(P("nav_bottom"), D("nav_bottom")))
	if ui := P("ui"); isPlainObject(ui) {
		m.Set("ui", ui)
	} else {
		m.Set("ui", D("ui"))
	}
	agents := h.normalizeAgents(P("agents"))
	flows := h.normalizeFlows(or(P("flows"), P("triggers")))

	// One-time legacy → agent/flow overrides, only for ids the user has not already overridden.
	legacyAgents, legacyFlows, featureAgents := h.legacyOverrides(parsed)
	haveAgent := map[string]bool{}
	for _, a := range agents {
		haveAgent[jsString(get(a, "id"))] = true
	}
	for _, a := range append(legacyAgents, featureAgents...) {
		if id := jsString(get(a, "id")); !haveAgent[id] {
			agents = append(agents, a)
			haveAgent[id] = true
		}
	}
	haveFlow := map[string]bool{}
	for _, f := range flows {
		haveFlow[jsString(get(f, "id"))] = true
	}
	for _, f := range legacyFlows {
		if !haveFlow[jsString(get(f, "id"))] {
			flows = append(flows, f)
		}
	}
	for _, a := range agents {
		ao, ok := asObj(a)
		if !ok {
			continue
		}
		// `gh pr …` → the `pr` MCP tool inside persisted prompts (on read; never written for its own sake).
		if s, ok := ao.Get("system_prompt").(string); ok && s != "" {
			ao.Set("system_prompt", MigratePrPromptText(s))
		}
		// A persisted researcher prompt naming the removed finish_research_round tool falls back to the builtin.
		if ao.Get("id") == "researcher" {
			for _, f := range []string{"system_prompt", "kickoff_template"} {
				if s, ok := ao.Get(f).(string); ok && strings.Contains(s, "finish_research_round") {
					ao.Set(f, "")
				}
			}
		}
	}
	m.Set("agents", agents)
	m.Set("flows", flows)

	providers, launchers, err := resolveProviders(parsed, d)
	if err != nil {
		return nil, nil, err
	}
	providers, launchers = addTemplates(providers, launchers, d)
	launchers = liftModels(providers, launchers)

	defaultLauncher := ""
	firstName := func() string {
		if len(launchers) > 0 {
			return jsString(launchers[0].Get("name"))
		}
		return D("default_launcher").(string)
	}
	if s, ok := P("default_launcher").(string); ok && jsTrim(s) != "" {
		defaultLauncher = jsTrim(s)
	} else {
		defaultLauncher = firstName()
	}
	if findLauncher(launchers, defaultLauncher) == nil {
		defaultLauncher = firstName()
	}
	// A legacy twin of the `api-sonnet` contract launcher (same provider, same model) is dropped and
	// everything naming it repointed. A twin the user has since edited is two launchers on purpose.
	const twinName = "bifrost-sonnet-api"
	contract, twin := findLauncher(launchers, "api-sonnet"), findLauncher(launchers, twinName)
	if contract != nil && twin != nil && contract.Get("provider") == twin.Get("provider") &&
		jsString(or(contract.Get("model"), "")) == jsString(or(twin.Get("model"), "")) {
		kept := launchers[:0:0]
		for _, l := range launchers {
			if l.Get("name") != twinName {
				kept = append(kept, l)
			}
		}
		launchers = kept
		if defaultLauncher == twinName {
			defaultLauncher = "api-sonnet"
		}
		for i, l := range launchers {
			wf, ok := asArr(l.Get("waterfall"))
			if !ok || !containsStr(wf, twinName) {
				continue
			}
			nl := Clone(l).(*Obj)
			mapped := make([]any, len(wf))
			for j, x := range wf {
				if x == twinName {
					x = "api-sonnet"
				}
				mapped[j] = x
			}
			nl.Set("waterfall", mapped)
			launchers[i] = nl
		}
	}

	rawRoles := or(P("launcher_roles"), NewObj())
	roles := NewObj()
	for _, k := range []string{"oneshot_easy", "oneshot_medium", "interactive_medium", "interactive_hard"} {
		if s, ok := get(rawRoles, k).(string); ok && jsTrim(s) != "" {
			roles.Set(k, jsTrim(s))
		} else {
			roles.Set(k, D("launcher_roles", k))
		}
	}
	m.Set("launcher_roles", roles)
	m.Set("providers", objList(providers))
	m.Set("launchers", objList(launchers))
	m.Set("default_launcher", defaultLauncher)

	var writeBack []byte
	if !truthy(P("providers")) {
		writeBack = Stringify(m, "  ")
	}
	// The Manager is gone (2026-12-16). The registry's normalisers above already drop what a file stores
	// for it; a file that still names it is rewritten once, so it leaves the disk too.
	if writeBack == nil && managerLeftover(P("agents"), or(P("flows"), P("triggers")), P("nav_placement")) && !managerLeftover(agents, flows) {
		writeBack = Stringify(m, "  ")
	}
	m.Delete("judge")
	m.Delete("auto_start")
	m.Delete("ire")
	return m, writeBack, nil
}

func objList(list []*Obj) []any {
	out := make([]any, len(list))
	for i, o := range list {
		out[i] = o
	}
	return out
}

func containsStr(list []any, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func findLauncher(list []*Obj, name string) *Obj {
	for _, l := range list {
		if l.Get("name") == name {
			return l
		}
	}
	return nil
}

func stringsOrDefault(v, fb any) any {
	arr, ok := asArr(v)
	if !ok {
		return fb
	}
	out := []any{}
	for _, x := range arr {
		if isString(x) {
			out = append(out, x)
		}
	}
	return out
}

// lowerVerbs: a list of strings trimmed + lowercased, empties dropped, de-duplicated; fb unless an array.
func lowerVerbs(v any, fb any) any {
	arr, ok := asArr(v)
	if !ok {
		return fb
	}
	out := []any{}
	for _, x := range arr {
		if s, ok := x.(string); ok {
			if t := strings.ToLower(jsTrim(s)); t != "" {
				out = append(out, t)
			}
		}
	}
	return uniq(out)
}

// clampedFloor: Number(v) → fb when non-finite or below the floor test, else floor-clamped.
func clampedFloor(v any, fb, lo, hi float64, allowZero bool) float64 {
	n := jsNumber(v)
	if !finite(n) || n < 0 || (!allowZero && n == 0) {
		return fb
	}
	return min(hi, max(lo, math.Floor(n)))
}

// posKnob: a positive number floored into [lo, hi]; zero, negative or non-numeric → fb.
func posKnob(v any, fb, lo, hi float64) float64 { return clampedFloor(v, fb, lo, hi, false) }

// intKnob: Number(v), fb when non-finite or when f reports it out of range.
func intKnob(v any, fb float64, f func(n float64) (float64, bool)) float64 {
	n := jsNumber(v)
	if !finite(n) {
		return fb
	}
	if out, ok := f(n); ok {
		return out
	}
	return fb
}

// keepDays: negative = disabled (-1), else at most 365.
func keepDays(v any, fb float64) float64 {
	return intKnob(v, fb, func(n float64) (float64, bool) {
		f := math.Floor(n)
		if f < 0 {
			return -1, true
		}
		return min(365, f), true
	})
}

func normalizeTerminal(raw any, dt *Obj) *Obj {
	t := merged(dt, or(raw, NewObj()))
	R := func(k string) any { return get(raw, k) }
	D := func(k string) any { return dt.Get(k) }
	t.Set("prompt_cache_ttl_sec", posKnob(R("prompt_cache_ttl_sec"), D("prompt_cache_ttl_sec").(float64), 30, 3600))
	t.Set("context_warning_tokens", posKnob(R("context_warning_tokens"), D("context_warning_tokens").(float64), 1000, 2_000_000))
	t.Set("show_last_prompt", boolOr(R("show_last_prompt"), D("show_last_prompt").(bool)))
	t.Set("show_usage_pacing", boolOr(R("show_usage_pacing"), D("show_usage_pacing").(bool)))
	t.Set("fullscreen", boolOr(R("fullscreen"), D("fullscreen").(bool)))
	t.Set("remote_control", R("remote_control") != false)
	t.Set("scrollback_rows", posKnob(R("scrollback_rows"), D("scrollback_rows").(float64), 100, 10000))
	t.Set("bottom_padding_rows", clampedFloor(R("bottom_padding_rows"), D("bottom_padding_rows").(float64), 0, 20, true))
	t.Set("padding_x_px", clampedFloor(R("padding_x_px"), D("padding_x_px").(float64), 0, 200, true))
	sens := jsNumber(R("scroll_sensitivity"))
	if !finite(sens) || sens <= 0 {
		sens = D("scroll_sensitivity").(float64)
	} else {
		sens = min(10, max(0.1, sens))
	}
	t.Set("scroll_sensitivity", sens)
	for _, k := range []string{"voice_hotkey", "voice_wake_phrase"} {
		if s, ok := R(k).(string); ok && jsTrim(s) != "" {
			t.Set(k, jsTrim(s))
		} else {
			t.Set(k, D(k))
		}
	}
	t.Set("voice_wake_enabled", boolOr(R("voice_wake_enabled"), D("voice_wake_enabled").(bool)))
	for _, k := range []string{"voice_command_verbs", "voice_focus_verbs", "voice_select_verbs", "voice_type_verbs"} {
		t.Set(k, lowerVerbs(R(k), D(k)))
	}
	return t
}

func normalizePeople(raw any) *Obj {
	raw = or(raw, NewObj())
	ids := func(v any) []any {
		arr, ok := asArr(v)
		if !ok {
			return []any{}
		}
		out := []any{}
		for _, x := range arr {
			if s, ok := x.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return uniq(out)
	}
	return NewObj("individual", ids(get(raw, "individual")), "grouped", ids(get(raw, "grouped")))
}

func normalizePriority(raw any, dp *Obj) *Obj {
	scores := func(v any, fb any) any {
		if !objectLike(v) {
			return fb
		}
		out := NewObj()
		for _, e := range entries(v) {
			if n := jsNumber(e.v); finite(n) {
				out.Set(e.k, min(100, max(0, jsRound(n))))
			}
		}
		return out
	}
	var autoResolve any = dp.Get("auto_resolve")
	if v := get(raw, "auto_resolve"); objectLike(v) {
		out := NewObj()
		for _, e := range entries(v) {
			// "off" is kept: unset means Wake for the PR poller's kinds (ci_failure, pr_review,
			// branch_conflicts), so only an explicit "off" leaves their row to the user.
			if e.v == "accept" || e.v == "dismiss" || e.v == "off" {
				out.Set(e.k, e.v)
			}
		}
		autoResolve = out
	}
	var quick any = dp.Get("quick_posts")
	if arr, ok := asArr(get(raw, "quick_posts")); ok {
		out := []any{}
		for _, x := range arr {
			if s, ok := x.(string); ok && jsTrim(s) != "" {
				out = append(out, jsTrim(s))
			}
		}
		quick = uniq(out)
	}
	hours := func(k string) float64 {
		return jsRound(numSetting(get(raw, k), dp.Get(k).(float64), 0, 720))
	}
	return NewObj(
		"scores", scores(get(raw, "scores"), dp.Get("scores")),
		"auto_resolve", autoResolve,
		"urgent_words", lowerVerbs(get(raw, "urgent_words"), dp.Get("urgent_words")),
		"quick_posts", quick,
		"reviewer_weights", scores(get(raw, "reviewer_weights"), dp.Get("reviewer_weights")),
		"review_stale_hours", hours("review_stale_hours"),
		"blocked_recheck_hours", hours("blocked_recheck_hours"),
		"dismiss_hours", hours("dismiss_hours"),
	)
}

// migrateInjectOnly maps the old global auto_start.inject_only + per-rule honor flag onto the per-rule
// inject_only: absent the new key, the old effective value is `honor && global` (each defaulting true).
func migrateInjectOnly(rule, global any, fb bool) bool {
	if b, ok := get(rule, "inject_only").(bool); ok {
		return b
	}
	if honor, ok := get(rule, "honor_auto_start_inject_only").(bool); ok {
		return honor && boolOr(global, true)
	}
	return fb
}

func normalizeTokenSaving(raw, globalInjectOnly any, dt *Obj) *Obj {
	D := func(path ...string) any { return getPath(dt, path...) }
	R := func(path ...string) any { return getPath(raw, path...) }
	afk := jsNumber(R("afk_timeout_sec"))
	if !finite(afk) || afk < 0 {
		afk = D("afk_timeout_sec").(float64)
	} else {
		afk = min(86400, math.Floor(afk))
	}
	ac := R("auto_compact")
	compactInstr := D("auto_compact", "compact_instructions")
	if s, ok := get(ac, "compact_instructions").(string); ok {
		compactInstr = s
	}
	bg := R("bg_task_check")
	message := D("bg_task_check", "message")
	if s, ok := get(bg, "message").(string); ok && jsTrim(s) != "" {
		message = s
	}
	return NewObj(
		"cache_1h", boolOr(R("cache_1h"), D("cache_1h").(bool)),
		"clear_context_on_plan_accept", boolOr(R("clear_context_on_plan_accept"), D("clear_context_on_plan_accept").(bool)),
		"auto_continue_at_usage_limit", boolOr(R("auto_continue_at_usage_limit"), D("auto_continue_at_usage_limit").(bool)),
		"cross_session_messaging", boolOr(R("cross_session_messaging"), D("cross_session_messaging").(bool)),
		"claude_diff_panel", boolOr(R("claude_diff_panel"), D("claude_diff_panel").(bool)),
		"afk_timeout_sec", afk,
		"auto_compact", NewObj(
			"enabled", boolOr(get(ac, "enabled"), D("auto_compact", "enabled").(bool)),
			"idle_minutes", posKnob(get(ac, "idle_minutes"), D("auto_compact", "idle_minutes").(float64), 1, 1440),
			"idle_minutes_max", posKnob(get(ac, "idle_minutes_max"), D("auto_compact", "idle_minutes_max").(float64), 1, 1440),
			"context_threshold", posKnob(get(ac, "context_threshold"), D("auto_compact", "context_threshold").(float64), 1000, 2_000_000),
			"compact_instructions", compactInstr,
			"inject_only", migrateInjectOnly(ac, globalInjectOnly, D("auto_compact", "inject_only").(bool)),
			"notification", boolOr(get(ac, "notification"), D("auto_compact", "notification").(bool)),
		),
		"bg_task_check", NewObj(
			"enabled", boolOr(get(bg, "enabled"), D("bg_task_check", "enabled").(bool)),
			"idle_minutes", posKnob(get(bg, "idle_minutes"), D("bg_task_check", "idle_minutes").(float64), 1, 1440),
			"idle_minutes_max", posKnob(get(bg, "idle_minutes_max"), D("bg_task_check", "idle_minutes_max").(float64), 1, 1440),
			"message", message,
			"inject_only", migrateInjectOnly(bg, globalInjectOnly, D("bg_task_check", "inject_only").(bool)),
			"notification", boolOr(get(bg, "notification"), D("bg_task_check", "notification").(bool)),
		),
	)
}

func normalizeMeet(raw any, dm *Obj) *Obj {
	sec := jsNumber(get(raw, "suggest_every_sec"))
	if finite(sec) && sec >= 5 {
		sec = math.Floor(sec)
	} else {
		sec = dm.Get("suggest_every_sec").(float64)
	}
	chars := jsNumber(get(raw, "max_suggestion_chars"))
	if finite(chars) && chars >= 20 {
		chars = math.Floor(chars)
	} else {
		chars = dm.Get("max_suggestion_chars").(float64)
	}
	repoIDs := []any{}
	if arr, ok := asArr(get(raw, "repo_ids")); ok {
		for _, x := range arr {
			if f, ok := x.(float64); ok && finite(f) && f == math.Trunc(f) {
				repoIDs = append(repoIDs, f)
			}
		}
	}
	return NewObj(
		"enabled", boolOr(get(raw, "enabled"), dm.Get("enabled").(bool)),
		"suggest_every_sec", sec,
		"repo_ids", repoIDs,
		"max_suggestion_chars", chars,
	)
}

func triggerIDs(mw any) []any {
	if arr, ok := asArr(get(mw, "trigger_ids")); ok {
		out := []any{}
		for _, x := range arr {
			if s, ok := x.(string); ok && jsTrim(s) != "" {
				out = append(out, s)
			}
		}
		return out
	}
	if s, ok := get(mw, "trigger_id").(string); ok && jsTrim(s) != "" {
		return []any{jsTrim(s)}
	}
	return []any{}
}

func normalizeCodex(raw any, dc *Obj) *Obj {
	cost := get(raw, "cost")
	dcost := dc.Get("cost").(*Obj)
	rate := func(k string) float64 { return numSetting(get(cost, k), dcost.Get(k).(float64), 0, 1000) }
	return NewObj(
		"cost", NewObj(
			"enabled", boolOr(get(cost, "enabled"), dcost.Get("enabled").(bool)),
			"custom_rates", boolOr(get(cost, "custom_rates"), dcost.Get("custom_rates").(bool)),
			"input_usd_per_1m", rate("input_usd_per_1m"),
			"cached_input_usd_per_1m", rate("cached_input_usd_per_1m"),
			"output_usd_per_1m", rate("output_usd_per_1m"),
		),
		"web_search", oneOf(get(raw, "web_search"), codexWebSearch, dc.Get("web_search").(string)),
		"reasoning_summary", oneOf(get(raw, "reasoning_summary"), codexReasoning, dc.Get("reasoning_summary").(string)),
	)
}

func normalizeGmail(g any, dg *Obj) *Obj {
	timeout := dg.Get("send_on_timeout")
	if v := get(g, "send_on_timeout"); v == "post" || v == "reject" {
		timeout = v
	}
	return NewObj(
		"query", strOr(get(g, "query"), dg.Get("query").(string)),
		"action_items_from", strOr(get(g, "action_items_from"), dg.Get("action_items_from").(string)),
		"retention_days", numSetting(get(g, "retention_days"), dg.Get("retention_days").(float64), 1, 365),
		"send_delay_minutes", numSetting(get(g, "send_delay_minutes"), dg.Get("send_delay_minutes").(float64), 0, 1440),
		"send_on_timeout", timeout,
		"agent_reply_suffix", strOr(get(g, "agent_reply_suffix"), dg.Get("agent_reply_suffix").(string)),
	)
}

func normalizeSlack(raw any, ds *Obj) *Obj {
	s := merged(ds, or(raw, NewObj()))
	words := func(k string) any {
		arr, ok := asArr(get(raw, k))
		if !ok {
			return ds.Get(k)
		}
		out := []any{}
		for _, w := range arr {
			if str := jsString(w); jsTrim(str) != "" {
				out = append(out, str)
			}
		}
		return out
	}
	s.Set("self_review_words", words("self_review_words"))
	s.Set("pending_work_words", words("pending_work_words"))
	s.Set("channel_overrides", merged(ds.Get("channel_overrides"), or(get(raw, "channel_overrides"), NewObj())))
	var rows []any
	if arr, ok := asArr(get(raw, "review_workflows")); ok {
		rows = arr
	} else if wf := get(raw, "review_workflow"); truthy(wf) {
		rows = []any{wf}
	}
	workflows := []any{}
	for _, row := range rows {
		if !objectLike(row) {
			continue
		}
		workflows = append(workflows, NewObj(
			"url", jsString(or(get(row, "url"), "")),
			"channel", jsString(or(get(row, "channel"), "")),
			"body", jsString(or(get(row, "body"), "")),
		))
	}
	s.Set("review_workflows", workflows)
	a := get(raw, "activity")
	da := ds.Get("activity").(*Obj)
	num := func(v any, k string, lo, hi float64) float64 { return numSetting(v, da.Get(k).(float64), lo, hi) }
	s.Set("activity", NewObj(
		"dm_count", num(get(a, "dm_count"), "dm_count", 0, 50),
		"fetch_days", num(or(get(a, "fetch_days"), get(a, "days")), "fetch_days", 1, 90),
		"retention_days", num(get(a, "retention_days"), "retention_days", 1, 365),
		"exclude_app_dms", boolOr(get(a, "exclude_app_dms"), da.Get("exclude_app_dms").(bool)),
		"usergroup_whitelist", strList(get(a, "usergroup_whitelist"), da.Get("usergroup_whitelist").([]any)),
		"usergroup_blacklist", strList(get(a, "usergroup_blacklist"), da.Get("usergroup_blacklist").([]any)),
		"channels", strList(get(a, "channels"), da.Get("channels").([]any)),
	))
	return s
}

func normalizeSlackConversation(parsed any, dsc *Obj) *Obj {
	raw := or(get(parsed, "slack_conversation"), or(getPath(parsed, "auto_start", "slack_conversation"), NewObj()))
	prompt := dsc.Get("prompt_template")
	if s, ok := get(raw, "prompt_template").(string); ok && jsTrim(s) != "" {
		prompt = s
	}
	return NewObj(
		"inject_only", boolOr(get(raw, "inject_only"), dsc.Get("inject_only").(bool)),
		"notification", boolOr(get(raw, "notification"), dsc.Get("notification").(bool)),
		"prompt_template", prompt,
	)
}

func normalizeNotifications(raw any, dn *Obj) *Obj {
	n := merged(dn, or(raw, NewObj()))
	R := func(k string) any { return get(raw, k) }
	num := func(k string) float64 { return numSetting(R(k), dn.Get(k).(float64), 0, 3600) }
	n.Set("nag_sound", coerceSound(R("nag_sound")))
	n.Set("notification_sound", coerceNotificationSound(R("notification_sound")))
	n.Set("nag_quiet_seconds", num("nag_quiet_seconds"))
	n.Set("nag_delay_seconds", num("nag_delay_seconds"))
	var nagMax any
	if v := R("nag_max_seconds"); !nullish(v) && v != "" {
		if f := numSetting(v, 0, 1, 86400); f != 0 {
			nagMax = f
		}
	}
	n.Set("nag_max_seconds", nagMax)
	n.Set("push_delay_seconds", num("push_delay_seconds"))
	if s, ok := R("fcm_service_account").(string); ok && jsTrim(s) != "" {
		n.Set("fcm_service_account", jsTrim(s))
	} else {
		n.Set("fcm_service_account", dn.Get("fcm_service_account"))
	}
	cats := merged(or(R("categories"), NewObj()))
	if cats.Get("session_stopped") == undef && cats.Get("session_ready") != undef {
		cats.Set("session_stopped", cats.Get("session_ready"))
	}
	cats.Delete("session_ready")
	n.Set("categories", merged(dn.Get("categories"), cats))
	rawSounds := or(R("category_sounds"), NewObj())
	sounds := Clone(dn.Get("category_sounds")).(*Obj)
	for _, k := range sounds.Keys() {
		v := get(rawSounds, k)
		if k == "session_stopped" && v == undef {
			v = get(rawSounds, "session_ready")
		}
		sounds.Set(k, coerceCategorySound(v))
	}
	n.Set("category_sounds", sounds)
	return n
}

// ── providers + launchers ────────────────────────────────────────────────────────────────────────

func isAPIType(t any) bool { return t == "anthropic-api" || t == "openai-api" }

// IsCLIProviderType: the execution types that spawn a PTY session (the rest are headless API types).
func IsCLIProviderType(t any) bool {
	return t == "claude-code" || t == "codex" || t == "agy" || t == "pi" || t == "cursor" || t == "opencode"
}

// optTrim is `v?.trim()`: undefined for null/undefined, and a TypeError for any other non-string.
func optTrim(v any, what string) (string, error) {
	switch x := v.(type) {
	case nil, undefinedT:
		return "", nil
	case string:
		return jsTrim(x), nil
	}
	return "", fmt.Errorf("TypeError: %s?.trim is not a function", what)
}

// requireObject: a property read on null throws in TS; on any other primitive it reads undefined.
func requireObject(v any, what string) error {
	if v == nil {
		return fmt.Errorf("TypeError: Cannot read properties of null (reading '%s')", what)
	}
	return nil
}

// resolveProviders accepts the three on-disk shapes: the modern {providers, launchers} pair; legacy
// flat launchers (each split into a provider grouped by credential + a lean launcher); the pre-flatten
// single `launcher: {cmd, env}`. Migration keeps every secret.
func resolveProviders(parsed any, d *Obj) ([]*Obj, []*Obj, error) {
	parsedProviders, _ := asArr(get(parsed, "providers"))
	rawList, _ := asArr(get(parsed, "launchers"))
	legacy := get(parsed, "launcher")
	switch {
	case len(parsedProviders) > 0:
		var providers []*Obj
		ids := map[string]bool{}
		for i, p := range parsedProviders {
			if err := requireObject(p, "type"); err != nil {
				return nil, nil, err
			}
			typ := get(p, "type")
			if typ != "codex" && typ != "agy" && typ != "pi" && typ != "cursor" && typ != "opencode" && !isAPIType(typ) {
				typ = "claude-code"
			}
			id, err := optTrim(get(p, "id"), "p.id")
			if err != nil {
				return nil, nil, err
			}
			label, err := optTrim(get(p, "label"), "p.label")
			if err != nil {
				return nil, nil, err
			}
			if id == "" {
				id = "provider-" + strconv.Itoa(i+1)
				if label == "" {
					label = "Provider " + strconv.Itoa(i+1)
				}
			} else if label == "" {
				label = id
			}
			prov := NewObj("id", sliceUTF16(id, 64), "label", sliceUTF16(label, 80), "type", typ, "env", merged(or(get(p, "env"), NewObj())))
			// short_name is what the usage rail calls this login ("Alix" → "Antigravity (Alix)").
			if short, err := optTrim(get(p, "short_name"), "p.short_name"); err != nil {
				return nil, nil, err
			} else if short != "" {
				prov.Set("short_name", sliceUTF16(short, 24))
			}
			if !isAPIType(typ) && truthy(get(p, "reset_local_env")) {
				prov.Set("reset_local_env", true)
			}
			if arr, ok := asArr(get(p, "models")); ok {
				models := []any{}
				for _, mv := range arr {
					switch {
					case isString(mv):
						if mid := jsTrim(mv.(string)); mid != "" {
							models = append(models, NewObj("name", mid, "id", mid))
						}
					case objectLike(mv):
						mid := jsTrim(jsString(or(get(mv, "id"), "")))
						name := jsTrim(jsString(or(get(mv, "name"), "")))
						if name == "" {
							name = mid
						}
						if mid != "" {
							models = append(models, NewObj("name", name, "id", mid))
						}
					}
				}
				if len(models) > 0 {
					prov.Set("models", models)
				}
			}
			providers = append(providers, prov)
			ids[prov.Get("id").(string)] = true
		}
		fallback := providers[0].Get("id")
		var launchers []*Obj
		for i, l := range rawList {
			if err := requireObject(l, "waterfall"); err != nil {
				return nil, nil, err
			}
			var waterfall []any
			if arr, ok := asArr(get(l, "waterfall")); ok {
				for _, f := range arr {
					if s := jsTrim(jsString(f)); s != "" {
						waterfall = append(waterfall, s)
					}
				}
			}
			name, err := optTrim(get(l, "name"), "l.name")
			if err != nil {
				return nil, nil, err
			}
			if name == "" {
				name = "launcher-" + strconv.Itoa(i+1)
			}
			lean := NewObj("name", sliceUTF16(name, 64))
			if len(waterfall) == 0 {
				pv := get(l, "provider")
				if s, ok := pv.(string); ok && s != "" && ids[s] {
					lean.Set("provider", s)
				} else {
					lean.Set("provider", fallback)
				}
			}
			if s, ok := get(l, "cmd").(string); ok && jsTrim(s) != "" {
				lean.Set("cmd", s)
			}
			if s, ok := get(l, "model").(string); ok && jsTrim(s) != "" {
				lean.Set("model", jsTrim(s))
			}
			if truthy(get(l, "judge_only")) {
				lean.Set("judge_only", true)
			}
			if len(waterfall) > 0 {
				lean.Set("waterfall", waterfall)
			}
			launchers = append(launchers, lean)
		}
		return providers, launchers, nil
	case len(rawList) > 0:
		return migrateFlat(rawList)
	case truthy(legacy):
		return migrateFlat([]any{NewObj(
			"name", "default",
			"cmd", or(get(legacy, "cmd"), d.Get("launchers").([]any)[0].(*Obj).Get("cmd")),
			"env", or(get(legacy, "env"), NewObj()),
		)})
	}
	var providers, launchers []*Obj
	for _, p := range d.Get("providers").([]any) {
		providers = append(providers, Clone(p).(*Obj))
	}
	for _, l := range d.Get("launchers").([]any) {
		launchers = append(launchers, Clone(l).(*Obj))
	}
	return providers, launchers, nil
}

var (
	modelFlagRe     = jsRe(`--model\s+\S+`)
	wsRunRe         = jsRe(`\s+`)
	flatModelRe     = regexp.MustCompile(`--model[=` + wsClass + `]+([^` + wsClass + `]+)`)
	defaultModelEnv = map[string]string{
		"haiku": "ANTHROPIC_DEFAULT_HAIKU_MODEL", "sonnet": "ANTHROPIC_DEFAULT_SONNET_MODEL",
		"opus": "ANTHROPIC_DEFAULT_OPUS_MODEL", "fable": "ANTHROPIC_DEFAULT_FABLE_MODEL",
	}
)

// foldLegacyModel folds a flat launcher's legacy `model` into its cmd as `--model <model>`.
func foldLegacyModel(cmd, model any) (string, error) {
	base, err := optTrim(or(cmd, "claude --dangerously-skip-permissions"), "cmd")
	if err != nil {
		return "", err
	}
	mdl, err := optTrim(or(model, ""), "model")
	if err != nil {
		return "", err
	}
	if mdl == "" || modelFlagRe.MatchString(base) {
		return base, nil
	}
	parts := wsRunRe.Split(base, -1)
	return strings.Join(append([]string{parts[0], "--model", mdl}, parts[1:]...), " "), nil
}

// flatModelID: `--model <tier|id>` in a flat cmd → the model id an API launcher sends; a tier keyword
// maps through the launcher's ANTHROPIC_DEFAULT_*_MODEL env.
func flatModelID(cmd string, env *Obj) (string, error) {
	m := flatModelRe.FindStringSubmatch(cmd)
	if m == nil {
		return "", nil
	}
	tok := m[1]
	if k, ok := defaultModelEnv[strings.ToLower(tok)]; ok {
		v, err := optTrim(env.Get(k), "env[tierEnv]")
		if err != nil {
			return "", err
		}
		if v != "" {
			return v, nil
		}
	}
	return tok, nil
}

func migrateFlat(flat []any) ([]*Obj, []*Obj, error) {
	var providers, launchers []*Obj
	bySig := map[string]*Obj{}
	used := map[string]bool{}
	for i, l := range flat {
		if err := requireObject(l, "env"); err != nil {
			return nil, nil, err
		}
		env := merged(or(get(l, "env"), NewObj()))
		kind := "claude"
		if get(l, "kind") == "codex" {
			kind = "codex"
		}
		cmd, err := foldLegacyModel(get(l, "cmd"), get(l, "model"))
		if err != nil {
			return nil, nil, err
		}
		typ, baseID, label := "claude-code", "claude-sub", "Claude subscription"
		switch {
		case kind == "codex":
			typ, baseID, label = "codex", "codex", "Codex subscription"
		case truthy(env.Get("CLAUDE_CODE_USE_BEDROCK")):
			baseID, label = "bedrock", "Claude with Bedrock"
		case truthy(env.Get("ANTHROPIC_BASE_URL")) && truthy(env.Get("ANTHROPIC_API_KEY")):
			typ, baseID, label = "anthropic-api", "anthropic-api", "Anthropic API"
		}
		sig := authSig(typ, env)
		provider := bySig[sig]
		if provider == nil {
			id := baseID
			for n := 2; used[id]; n++ {
				id = baseID + "-" + strconv.Itoa(n)
			}
			used[id] = true
			provEnv := NewObj()
			for _, e := range entries(env) {
				if !isAPIType(typ) || !strings.HasPrefix(e.k, "ANTHROPIC_DEFAULT_") {
					provEnv.Set(e.k, e.v)
				}
			}
			provider = NewObj("id", id, "label", label, "type", typ, "env", provEnv)
			if (typ == "claude-code" || typ == "codex") && truthy(get(l, "reset_local_env")) {
				provider.Set("reset_local_env", true)
			}
			providers = append(providers, provider)
			bySig[sig] = provider
		} else if !isAPIType(typ) {
			pe := provider.Get("env").(*Obj)
			for _, e := range entries(env) {
				if !pe.Has(e.k) {
					pe.Set(e.k, e.v)
				}
			}
		}
		name, err := optTrim(get(l, "name"), "l.name")
		if err != nil {
			return nil, nil, err
		}
		if name == "" {
			name = "launcher-" + strconv.Itoa(i+1)
		}
		lean := NewObj("name", sliceUTF16(name, 64), "provider", provider.Get("id"))
		if isAPIType(typ) {
			mid, err := flatModelID(cmd, env)
			if err != nil {
				return nil, nil, err
			}
			lean.Set("model", mid)
		} else {
			lean.Set("cmd", cmd)
		}
		if truthy(get(l, "judge_only")) {
			lean.Set("judge_only", true)
		}
		launchers = append(launchers, lean)
	}
	return providers, launchers, nil
}

// authSig: a provider's identity is its type + credential env (the model registry excluded), so model
// variants on one credential collapse into one provider. Only compared for equality.
func authSig(typ string, env *Obj) string {
	var auth []kv
	for _, e := range entries(env) {
		if !strings.HasPrefix(e.k, "ANTHROPIC_DEFAULT_") {
			auth = append(auth, e)
		}
	}
	sort.SliceStable(auth, func(i, j int) bool { return auth[i].k < auth[j].k })
	pairs := make([]any, len(auth))
	for i, e := range auth {
		pairs[i] = []any{e.k, e.v}
	}
	return typ + "::" + string(Stringify(pairs, ""))
}

var agyRetired = "Gemini 3.8 Flash (High)"

// addTemplates re-adds the provider types an older install lacks (openai-api; agy + the gemini-flash
// launcher; pi + its launcher), and cleans agy model lists.
func addTemplates(providers, launchers []*Obj, d *Obj) ([]*Obj, []*Obj) {
	dProviders := d.Get("providers").([]any)
	dLaunchers := d.Get("launchers").([]any)
	tmplBy := func(key string, val any) *Obj {
		for _, p := range dProviders {
			if p.(*Obj).Get(key) == val {
				return p.(*Obj)
			}
		}
		return nil
	}
	launcherTmpl := func(name string) *Obj {
		for _, l := range dLaunchers {
			if l.(*Obj).Get("name") == name {
				return l.(*Obj)
			}
		}
		return nil
	}
	hasType := func(t string) bool {
		for _, p := range providers {
			if p.Get("type") == t {
				return true
			}
		}
		return false
	}
	hasID := func(id any) bool {
		for _, p := range providers {
			if p.Get("id") == id {
				return true
			}
		}
		return false
	}
	if !hasType("openai-api") {
		if t := tmplBy("type", "openai-api"); t != nil && !hasID(t.Get("id")) {
			providers = append(providers, Clone(t).(*Obj))
		}
	}
	if !hasType("agy") {
		if t := tmplBy("type", "agy"); t != nil && !hasID(t.Get("id")) {
			providers = append(providers, Clone(t).(*Obj))
		}
		// Only with the provider: an install that HAS agy keeps the launchers it named (a renamed
		// gemini-flash came back on every read).
		if t := launcherTmpl("gemini-flash"); t != nil && findLauncher(launchers, "gemini-flash") == nil && findLauncher(launchers, "agy") == nil {
			launchers = append(launchers, Clone(t).(*Obj))
		}
	} else {
		for _, p := range providers {
			if p.Get("type") != "agy" {
				continue
			}
			if models, ok := asArr(p.Get("models")); ok {
				for _, mv := range models {
					if get(mv, "id") == agyRetired {
						if t := tmplBy("id", p.Get("id")); t != nil {
							if tm, ok := asArr(t.Get("models")); ok {
								p.Set("models", Clone(tm))
							}
						}
						break
					}
				}
			}
			if models, ok := asArr(p.Get("models")); ok {
				kept := []any{}
				for _, mv := range models {
					if !claudeOrGPT.MatchString(jsString(get(mv, "id"))) {
						kept = append(kept, mv)
					}
				}
				p.Set("models", kept)
			}
		}
	}
	if !hasType("pi") {
		if t := tmplBy("type", "pi"); t != nil && !hasID(t.Get("id")) {
			providers = append(providers, Clone(t).(*Obj))
		}
		if t := launcherTmpl("pi"); t != nil && findLauncher(launchers, "pi") == nil {
			launchers = append(launchers, Clone(t).(*Obj))
		}
	}
	if len(providers) == 0 {
		for _, p := range dProviders {
			providers = append(providers, Clone(p).(*Obj))
		}
	}
	if len(launchers) == 0 {
		for _, l := range dLaunchers {
			launchers = append(launchers, Clone(l).(*Obj))
		}
	}
	return providers, launchers
}

var (
	claudeOrGPT   = regexp.MustCompile(`(?i)^(claude|gpt)`)
	effortRe      = jsRe(`(?:^|\s)--effort(?:\s+|=)\S+`)
	multiSpaceRe  = jsRe(`\s{2,}`)
	codexModelRe  = jsRe(`(?:^|\s)-m(?:\s+|=)(\S+)`)
	claudeModelRe = jsRe(`--model(?:\s+|=)(\S+)`)
	codexStripRe  = jsRe(`(?:^|\s)-m(?:\s+|=)\S+`)
	claudeStripRe = jsRe(`\s*--model(?:\s+|=)\S+`)
)

// liftModels normalises CLI launchers onto the model field: a provider with a model list and a
// launcher still carrying `--model X` (codex: `-m X`) in cmd with no model → model X, flag stripped.
// agy launchers also lose a retired / Claude / GPT model id and any --effort flag next to a model.
func liftModels(providers, launchers []*Obj) []*Obj {
	byID := map[any]*Obj{}
	for _, p := range providers {
		byID[p.Get("id")] = p // Map semantics: the last duplicate id wins
	}
	out := make([]*Obj, len(launchers))
	for i, l := range launchers {
		var p *Obj
		if pv := l.Get("provider"); truthy(pv) {
			p = byID[pv]
		}
		if p != nil && p.Get("type") == "agy" {
			if l.Get("model") == agyRetired {
				l = Clone(l).(*Obj).Set("model", "gemini-3.8-flash-high")
			}
			if claudeOrGPT.MatchString(jsString(or(l.Get("model"), ""))) {
				l = Clone(l).(*Obj).Set("model", "gemini-3.8-flash-high")
			}
			if truthy(l.Get("cmd")) && truthy(l.Get("model")) {
				cmd := effortRe.ReplaceAllString(l.Get("cmd").(string), "")
				l = Clone(l).(*Obj).Set("cmd", jsTrim(multiSpaceRe.ReplaceAllString(cmd, " ")))
			}
		}
		out[i] = l
		models, _ := asArr(get(p, "models"))
		if p == nil || len(models) == 0 || !IsCLIProviderType(p.Get("type")) || truthy(l.Get("model")) || !truthy(l.Get("cmd")) {
			continue
		}
		cmd := l.Get("cmd").(string)
		re, strip := claudeModelRe, claudeStripRe
		if p.Get("type") == "codex" {
			re, strip = codexModelRe, codexStripRe
		}
		m := re.FindStringSubmatch(cmd)
		if m == nil {
			continue
		}
		stripped := jsTrim(multiSpaceRe.ReplaceAllString(replaceFirst(strip, cmd, ""), " "))
		out[i] = Clone(l).(*Obj).Set("model", m[1]).Set("cmd", stripped)
	}
	return out
}

// replaceFirst is String.prototype.replace with a non-global regex: the first match only.
func replaceFirst(re interface {
	FindStringIndex(string) []int
}, s, repl string) string {
	loc := re.FindStringIndex(s)
	if loc == nil {
		return s
	}
	return s[:loc[0]] + repl + s[loc[1]:]
}

// managerLeftover: does a stored value still carry the Manager — its agent, its two flows, a step
// that woke it, a mapping, input or output that fed it, or where its page was placed?
var managerLeftoverRE = regexp.MustCompile(`"/manager":|"(?:builtin|id|agentId)":"manager"|"manager_(?:notifications|session_handoff|enabled|addendum|can_resolve)"|judge\.manager_resolvable|\{manager_addendum\}`)

func managerLeftover(vs ...any) bool {
	for _, v := range vs {
		if managerLeftoverRE.Match(rawJSON(v)) {
			return true
		}
	}
	return false
}
