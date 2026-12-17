package settings

// mergeUpdate is lib/settings.ts updateSettings' merge: patch over current, group by group. The depth
// differs per group and the code — not the "one level deep" docs — is the contract:
//   - one level: jira, detect, concurrency, chat, terminal, queue, auto_close, stuck_bg_task,
//     worktree_gc, prompt_log, crash_guard, cron, asset_gen, meet, morning_warm, launcher_roles, agy,
//     slack_conversation, toasts, setup, sessions, ui;
//   - field by field, some a level deeper: token_saving, notifications, slack, google, gmail, codex,
//     tool_logging, github;
//   - re-normalised: mcp, skills, plugins, tools, nav_placement, extensions, agents, flows;
//   - replaced wholesale by the top-level spread: everything else, including priority, people, gemini
//     and theme_colors (a PATCH of {priority:{scores}} replaces the whole group; a read re-fills it).
//
// The result is NOT re-normalised — it is what is written, and what PATCH answers with.
func mergeUpdate(current, patch, d *Obj, h AgentHooks) *Obj {
	C := func(path ...string) any { return getPath(current, path...) }
	P := func(path ...string) any { return getPath(patch, path...) }
	one := func(k string) *Obj { return merged(C(k), or(P(k), NewObj())) }
	pick := func(k string) any { return or(P(k), C(k)) }

	next := merged(current, patch)
	for _, k := range []string{"jira", "detect", "concurrency", "chat", "terminal", "queue", "auto_close", "stuck_bg_task",
		"worktree_gc", "prompt_log", "crash_guard", "cron", "asset_gen", "meet", "morning_warm", "launcher_roles", "agy",
		"toasts", "setup", "sessions", "ui"} {
		next.Set(k, one(k))
	}
	if tl := P("tool_logging"); truthy(tl) {
		next.Set("tool_logging", NewObj("command_whitelist", or(get(tl, "command_whitelist"), C("tool_logging", "command_whitelist"))))
	} else {
		next.Set("tool_logging", C("tool_logging"))
	}
	if gh := P("github"); truthy(gh) {
		next.Set("github", NewObj("labels", or(get(gh, "labels"), C("github", "labels"))))
	} else {
		next.Set("github", C("github"))
	}
	if ts := P("token_saving"); truthy(ts) {
		f := func(k string) any { return or(get(ts, k), C("token_saving", k)) }
		next.Set("token_saving", NewObj(
			"cache_1h", f("cache_1h"),
			"clear_context_on_plan_accept", f("clear_context_on_plan_accept"),
			"auto_continue_at_usage_limit", f("auto_continue_at_usage_limit"),
			"cross_session_messaging", f("cross_session_messaging"),
			"claude_diff_panel", f("claude_diff_panel"),
			"afk_timeout_sec", f("afk_timeout_sec"),
			"auto_compact", merged(C("token_saving", "auto_compact"), or(get(ts, "auto_compact"), NewObj())),
			"bg_task_check", merged(C("token_saving", "bg_task_check"), or(get(ts, "bg_task_check"), NewObj())),
		))
	} else {
		next.Set("token_saving", C("token_saving"))
	}
	for _, k := range []string{"providers", "launchers", "default_launcher", "disabled_hooks", "custom_tabs", "nav_order", "nav_bottom"} {
		next.Set(k, pick(k))
	}
	if cx := P("codex"); truthy(cx) {
		cost := C("codex", "cost")
		if pc := get(cx, "cost"); truthy(pc) {
			cur := func(k string) any { return C("codex", "cost", k) }
			rate := func(k string) float64 { return numSetting(get(pc, k), jsNumber(cur(k)), 0, 1000) }
			cost = NewObj(
				"enabled", or(get(pc, "enabled"), cur("enabled")),
				"custom_rates", or(get(pc, "custom_rates"), cur("custom_rates")),
				"input_usd_per_1m", rate("input_usd_per_1m"),
				"cached_input_usd_per_1m", rate("cached_input_usd_per_1m"),
				"output_usd_per_1m", rate("output_usd_per_1m"),
			)
		}
		next.Set("codex", NewObj(
			"cost", cost,
			"web_search", oneOfAny(get(cx, "web_search"), codexWebSearch, C("codex", "web_search")),
			"reasoning_summary", oneOfAny(get(cx, "reasoning_summary"), codexReasoning, C("codex", "reasoning_summary")),
		))
	} else {
		next.Set("codex", C("codex"))
	}
	if g := P("google"); truthy(g) {
		o := NewObj()
		for _, k := range []string{"client_id", "client_secret", "refresh_token", "account"} {
			o.Set(k, or(get(g, k), C("google", k)))
		}
		next.Set("google", o)
	} else {
		next.Set("google", C("google"))
	}
	if g := P("gmail"); truthy(g) {
		f := func(k string) any { return or(get(g, k), C("gmail", k)) }
		next.Set("gmail", NewObj(
			"query", f("query"),
			"action_items_from", f("action_items_from"),
			"retention_days", numSetting(get(g, "retention_days"), jsNumber(C("gmail", "retention_days")), 1, 365),
			"send_delay_minutes", numSetting(get(g, "send_delay_minutes"), jsNumber(C("gmail", "send_delay_minutes")), 0, 1440),
			"send_on_timeout", f("send_on_timeout"),
			"agent_reply_suffix", f("agent_reply_suffix"),
		))
	} else {
		next.Set("gmail", C("gmail"))
	}
	if s := P("slack"); truthy(s) {
		o := NewObj()
		for _, k := range []string{"user_token", "bot_token", "oauth_broker_url", "message_template", "reask_message_template",
			"ask_review_comment_template", "self_review_words", "pending_work_words", "default_channel", "channel_overrides",
			"review_workflows", "created_task_reply_template", "agent_post_suffix", "pr_comment_suffix", "send_delay_minutes",
			"send_on_timeout", "pr_comment_delay_minutes", "pr_comment_on_timeout"} {
			o.Set(k, or(get(s, k), C("slack", k)))
		}
		act := NewObj()
		for _, k := range []string{"dm_count", "fetch_days", "retention_days", "exclude_app_dms", "usergroup_whitelist",
			"usergroup_blacklist", "channels"} {
			act.Set(k, or(getPath(s, "activity", k), C("slack", "activity", k)))
		}
		o.Set("activity", act)
		next.Set("slack", o)
	} else {
		next.Set("slack", C("slack"))
	}
	if sc := P("slack_conversation"); truthy(sc) {
		next.Set("slack_conversation", merged(C("slack_conversation"), sc))
	} else {
		next.Set("slack_conversation", C("slack_conversation"))
	}
	n := one("notifications")
	n.Set("categories", merged(C("notifications", "categories"), or(P("notifications", "categories"), NewObj())))
	n.Set("category_sounds", merged(C("notifications", "category_sounds"), or(P("notifications", "category_sounds"), NewObj())))
	next.Set("notifications", n)
	renorm := func(k string, f func(v any) any) {
		if v := P(k); truthy(v) {
			next.Set(k, f(v))
		} else {
			next.Set(k, C(k))
		}
	}
	renorm("mcp", func(v any) any { return normalizeMcp(v, d) })
	renorm("skills", func(v any) any { return normalizeExtras(v, d.Get("skills")) })
	renorm("plugins", func(v any) any { return normalizeExtras(v, d.Get("plugins")) })
	renorm("tools", func(v any) any { return normalizeToolDefaults(v) })
	renorm("nav_placement", func(v any) any { return normalizeNavPlacement(NewObj("nav_placement", v)) })
	renorm("extensions", func(v any) any { return normalizeExtensions(v) })
	renorm("agents", func(v any) any { return h.normalizeAgents(v) })
	renorm("flows", func(v any) any { return h.normalizeFlows(v) })
	return next
}

// oneOfAny: v when it is one of allowed, else fb (kept as whatever it was).
func oneOfAny(v any, allowed []string, fb any) any {
	if s, ok := v.(string); ok {
		for _, a := range allowed {
			if s == a {
				return s
			}
		}
	}
	return fb
}
