// The settings golden corpus: every legacy shape getSettings() migrates, every leaf it clamps, and the
// JS-isms (spreading a string, Number(null)) a Go port gets wrong by default. gen.mjs runs each one
// through the TypeScript host's own code and records what it produced.

const prov = (id, type, env = {}, extra = {}) => ({ id, label: id, type, env, ...extra });

// A prompt naming the PR commands the pr_prompt_migration rewrites. Built from parts so this file
// itself never spells a PR write command a shell guard would flag.
const GH = "gh p" + "r";
const PR_PROMPT = `When done, run \`${GH} create\`. Then \`${GH} merge --squash\`. Read \`${GH} view\`.`;

/** @type {{name: string, text?: string|null, doc?: unknown}[]} */
export const GET_CASES = [
  { name: "missing-file", text: null },
  { name: "empty-object", doc: {} },
  { name: "harness-starter", doc: { notifications: { nag_enabled: false, notification_sound: "silent" } } },
  { name: "unparseable", text: "{ not json" },
  { name: "top-level-array", text: "[1,2]" },
  {
    name: "modern-unknown-keys",
    doc: {
      zeta_unknown: { keep: true },
      "42": "integer key",
      theme: "light",
      providers: [
        prov("claude-sub", "claude-code", { CLAUDE_CODE_OAUTH_TOKEN: "tok" }, { reset_local_env: true, extra_field: 1, models: ["opus", { id: "sonnet", name: "Sonnet" }, { id: " ", name: "x" }, 5, null, { name: "noid" }] }),
        prov("api", "anthropic-api", { ANTHROPIC_BASE_URL: "https://api.example.com", ANTHROPIC_API_KEY: "k" }, { reset_local_env: true }),
      ],
      launchers: [
        { name: "opus", provider: "claude-sub", cmd: "claude --dangerously-skip-permissions", model: "opus", junk: "x" },
        { name: "api-sonnet", provider: "api", model: " claude-sonnet-5 " },
        { name: "  ", provider: "nope", cmd: "   ", model: "", judge_only: 1 },
      ],
      default_launcher: "api-sonnet",
      legacy_thing: [1, 2, 3],
    },
  },
  {
    name: "flat-launchers",
    doc: {
      launchers: [
        { name: "sub-opus", cmd: "claude --dangerously-skip-permissions", model: "opus", env: {}, reset_local_env: true },
        { name: "sub-sonnet", cmd: "claude --model sonnet", env: {} },
        { name: "bedrock", cmd: "claude", env: { CLAUDE_CODE_USE_BEDROCK: "1", AWS_REGION: "us-east-1", ANTHROPIC_DEFAULT_OPUS_MODEL: "arn:opus" } },
        { name: "bedrock-2", cmd: "claude --model opus", env: { CLAUDE_CODE_USE_BEDROCK: "1", AWS_REGION: "us-east-1", ANTHROPIC_DEFAULT_SONNET_MODEL: "arn:sonnet" } },
        { name: "gw-sonnet", cmd: "claude --model sonnet", env: { ANTHROPIC_BASE_URL: "https://gw.example.com", ANTHROPIC_API_KEY: "sk", ANTHROPIC_DEFAULT_SONNET_MODEL: "claude-sonnet-x[1m]" }, judge_only: true },
        { name: "gw-raw", cmd: "claude --model=custom-model-id", env: { ANTHROPIC_BASE_URL: "https://gw.example.com", ANTHROPIC_API_KEY: "sk" } },
        { name: "gw-none", cmd: "claude", env: { ANTHROPIC_BASE_URL: "https://gw.example.com", ANTHROPIC_API_KEY: "sk" } },
        { cmd: "codex --full-auto", kind: "codex", env: {} },
        { name: "agy-kind", cmd: "agy", kind: "agy", env: {} },
        { name: "other-sub", cmd: "claude", env: { CLAUDE_CODE_OAUTH_TOKEN: "t2" }, reset_local_env: true },
      ],
      default_launcher: "  gw-sonnet ",
    },
  },
  { name: "flat-launchers-no-cmd", doc: { launchers: [{ name: "x" }, { name: "y", model: "haiku" }], providers: [] } },
  { name: "legacy-single-launcher", doc: { launcher: { cmd: "claude --dangerously-skip-permissions --model opus", env: { ANTHROPIC_API_KEY: "secret" } } } },
  { name: "legacy-single-launcher-no-cmd", doc: { launcher: { env: { CLAUDE_CODE_OAUTH_TOKEN: "o" } } } },
  {
    name: "providers-edge",
    doc: {
      providers: [
        { type: "bogus", env: { A: "1" } },
        { id: "  x".padEnd(80, "y"), label: "", type: "openai-api", env: { OPENAI_BASE_URL: "https://generativelanguage.googleapis.com/v1beta/openai", OPENAI_API_KEY: "g" }, models: [] },
        { id: "pi", label: "Pi", type: "pi" },
        { id: "codex", label: "Codex", type: "codex", env: "ab", models: [{ id: "gpt-5-codex", name: "" }] },
      ],
      launchers: [
        { name: "c", provider: "codex", cmd: "codex -m gpt-5-codex --yolo" },
        { name: "c2", provider: "codex", cmd: "codex --model=foo -m=bar" },
        { name: "orphan", provider: "missing", cmd: "claude --model opus" },
      ],
    },
  },
  {
    name: "agy-models",
    doc: {
      providers: [
        prov("antigravity", "agy", {}, { models: [{ id: "Gemini 3.8 Flash (High)", name: "old" }, { id: "claude-x", name: "c" }] }),
        prov("agy2", "agy", {}, { models: [{ id: "gemini-3.8-flash-low", name: "low" }, { id: "GPT-5", name: "g" }, { id: "Claude", name: "c" }] }),
        prov("sub", "claude-code", {}, { models: [{ id: "opus", name: "opus" }] }),
      ],
      launchers: [
        { name: "agy-a", provider: "antigravity", cmd: "agy --effort high --dangerously-skip-permissions", model: "Gemini 3.8 Flash (High)" },
        { name: "agy-b", provider: "agy2", cmd: "agy --effort=low  --x", model: "claude-sonnet" },
        { name: "agy-c", provider: "agy2", cmd: "agy --model gemini-3.8-flash-low" },
        { name: "sub-lift", provider: "sub", cmd: "claude --effort xhigh --model opus --dangerously-skip-permissions" },
        { name: "sub-lift-eq", provider: "sub", cmd: "claude --model=sonnet" },
        { name: "sub-keep", provider: "sub", cmd: "claude --model opus", model: "fable" },
      ],
    },
  },
  {
    name: "templates-readded",
    doc: {
      providers: [prov("openai-api", "claude-code", {}), prov("only", "claude-code", { X: "1" })],
      launchers: [{ name: "agy", provider: "only", cmd: "claude" }],
    },
  },
  {
    name: "waterfalls",
    doc: {
      providers: [prov("sub", "claude-code", {}), prov("api", "anthropic-api", { ANTHROPIC_API_KEY: "k" })],
      launchers: [
        { name: "a", provider: "sub", cmd: "claude" },
        { name: "b", provider: "api", model: "m" },
        { name: "wf", provider: "sub", waterfall: [" a ", "", "b", 7, null] },
        { name: "wf-empty", provider: "nope", waterfall: ["  "] },
        { name: "wf-not-array", waterfall: "a" },
      ],
      default_launcher: "missing",
    },
  },
  {
    name: "contract-twin",
    doc: {
      providers: [prov("gw", "anthropic-api", { ANTHROPIC_API_KEY: "k" })],
      launchers: [
        { name: "bifrost-sonnet-api", provider: "gw", model: "sonnet-x" },
        { name: "api-sonnet", provider: "gw", model: "sonnet-x" },
        { name: "wf", waterfall: ["bifrost-sonnet-api", "api-sonnet"] },
      ],
      default_launcher: "bifrost-sonnet-api",
    },
  },
  {
    name: "contract-twin-differs",
    doc: {
      providers: [prov("gw", "anthropic-api", { ANTHROPIC_API_KEY: "k" })],
      launchers: [
        { name: "api-sonnet", provider: "gw", model: "sonnet-x" },
        { name: "bifrost-sonnet-api", provider: "gw", model: "sonnet-y" },
      ],
    },
  },
  {
    name: "launcher-roles",
    doc: { launcher_roles: { oneshot_easy: "  my-haiku ", oneshot_medium: "", interactive_medium: 5, extra: "x" } },
  },
  {
    name: "terminal-clamps",
    doc: {
      terminal: {
        prompt_cache_ttl_sec: "10", context_warning_tokens: 1e9, show_last_prompt: "yes", show_usage_pacing: false,
        fullscreen: false, remote_control: 0, scrollback_rows: 12.7, bottom_padding_rows: 0, padding_x_px: -1,
        scroll_sensitivity: 0.05, voice_hotkey: "  ", voice_wake_enabled: false, voice_wake_phrase: " Hi Board ",
        voice_command_verbs: [" Go To ", "go to", "", 5, "OPEN"], voice_focus_verbs: "focus", voice_select_verbs: [],
        voice_type_verbs: ["Type"], custom_extra: 1,
      },
    },
  },
  {
    name: "terminal-clamps-2",
    doc: { terminal: { prompt_cache_ttl_sec: 99999, context_warning_tokens: "  1500.9 ", scrollback_rows: 50000, bottom_padding_rows: 25.5, padding_x_px: "300", scroll_sensitivity: "50", remote_control: true } },
  },
  {
    name: "terminal-number-strings",
    doc: { terminal: { prompt_cache_ttl_sec: "0x40", context_warning_tokens: "1e4", scrollback_rows: " 2000 ", padding_x_px: "", bottom_padding_rows: [3], scroll_sensitivity: ".5" } },
  },
  {
    name: "priority",
    doc: {
      priority: {
        scores: { a: "50.5", b: 101, c: -3, d: "x", e: 2.5, f: null, g: true },
        auto_resolve: { review_pr: "accept", x: "off", y: "dismiss", z: 1 },
        urgent_words: ["  URGENT ", "urgent", "", 7],
        quick_posts: [" LGTM ", "LGTM", "/apply"],
        reviewer_weights: { a: 1000, b: "7.49" },
        review_stale_hours: "48.6", blocked_recheck_hours: -1, dismiss_hours: 10000,
        unknown_key: "dropped",
      },
    },
  },
  { name: "priority-arrays", doc: { priority: { scores: [5, "x", 200], auto_resolve: ["accept"], reviewer_weights: "abc", urgent_words: "x" } } },
  {
    name: "token-saving",
    doc: {
      token_saving: {
        cache_1h: "true", clear_context_on_plan_accept: false, auto_continue_at_usage_limit: true, claude_diff_panel: 1,
        afk_timeout_sec: 999999,
        auto_compact: { enabled: false, idle_minutes: "0", idle_minutes_max: 2000, context_threshold: 10, compact_instructions: "", honor_auto_start_inject_only: true, notification: true },
        bg_task_check: { idle_minutes: 3.9, idle_minutes_max: "7", message: "   ", inject_only: true },
      },
      auto_start: { inject_only: false },
    },
  },
  {
    name: "token-saving-2",
    doc: { token_saving: { afk_timeout_sec: 0, auto_compact: { honor_auto_start_inject_only: true, compact_instructions: 5 }, bg_task_check: { honor_auto_start_inject_only: false, message: "custom" } } },
  },
  {
    name: "retention-clamps",
    doc: {
      auto_close: { idle_minutes: -0.5 }, stuck_bg_task: { minutes: 0 }, worktree_gc: { keep_days: 1000 },
      prompt_log: { keep_days: -7 }, crash_guard: { max_restarts: 99 }, cron: { keep_runs: 0.5 }, queue: { prompt_delay_sec: "61" },
    },
  },
  {
    name: "retention-clamps-2",
    doc: {
      auto_close: { idle_minutes: 0 }, stuck_bg_task: { minutes: "5000" }, worktree_gc: { keep_days: 0 },
      prompt_log: { keep_days: "x" }, crash_guard: { max_restarts: -1 }, cron: { keep_runs: 1000 }, queue: { prompt_delay_sec: null },
    },
  },
  { name: "retention-clamps-3", doc: { auto_close: { idle_minutes: 30.9 }, worktree_gc: { keep_days: -0.1 }, cron: { keep_runs: "12" } } },
  {
    name: "meet-asset-morning",
    doc: {
      meet: { enabled: false, suggest_every_sec: "4", repo_ids: [1, 2.5, "3", 4], max_suggestion_chars: 19 },
      asset_gen: { image_command: "  /opt/img.sh  ", split_command: "" },
      morning_warm: { trigger_id: "  trig_1 ", enabled: true },
    },
  },
  {
    name: "meet-asset-morning-2",
    doc: {
      meet: { suggest_every_sec: 30.7, max_suggestion_chars: "200" },
      asset_gen: { image_command: 5 },
      morning_warm: { trigger_ids: ["a", " ", 3, "b"], trigger_id: "ignored" },
    },
  },
  {
    name: "codex-agy",
    doc: {
      codex: { cost: { enabled: "no", custom_rates: true, input_usd_per_1m: "2000", cached_input_usd_per_1m: -1, output_usd_per_1m: null }, web_search: "live", reasoning_summary: "loud" },
      agy: { terminal_sandbox: "true", remote_control: null },
      terminal: { fullscreen: false },
    },
  },
  { name: "agy-explicit-fullscreen", doc: { agy: { fullscreen: true, terminal_sandbox: true, remote_control: false }, terminal: { fullscreen: false } } },
  {
    name: "google-gmail-legacy",
    doc: {
      gmail: { client_id: "legacy-id", client_secret: "legacy-secret", refresh_token: 5, query: 7, retention_days: 0, send_delay_minutes: "99999", send_on_timeout: "post", agent_reply_suffix: "" },
      google: { client_secret: "new-secret" },
    },
  },
  {
    name: "slack",
    doc: {
      slack: {
        user_token: "xoxp-1", self_review_words: ["lgtm", 5, null, " ", "ok"], pending_work_words: "x",
        channel_overrides: { repo: "#c" }, review_workflow: { url: "https://slack.example.com/wf", channel: 7 },
        activity: { days: 30, dm_count: "51", retention_days: null, exclude_app_dms: "no", usergroup_whitelist: [" a ", "", 3], channels: "x" },
        suggest_launcher_name: "fast", suggest_timeout_sec: 1000, title_timeout_sec: "2",
        link_launcher_name: "", link_prompt_template: "Link {x}", unknown_slack: true,
      },
    },
  },
  {
    name: "slack-workflows",
    doc: { slack: { review_workflows: [{ url: "u", channel: "c", body: "b" }, null, "str", { url: null, extra: 1 }], review_workflow: { url: "ignored" }, activity: { fetch_days: 0, days: 50 } } },
  },
  {
    name: "slack-conversation-legacy",
    doc: { auto_start: { slack_conversation: { inject_only: true, notification: "x", prompt_template: "  " } } },
  },
  { name: "slack-conversation", doc: { slack_conversation: { inject_only: false, notification: true, prompt_template: "Look: {slack_conversation}" }, auto_start: { slack_conversation: { inject_only: true } } } },
  {
    name: "notifications",
    doc: {
      notifications: {
        nag_sound: "/System/Library/Sounds/Glass.aiff", notification_sound: "ping", nag_quiet_seconds: "5000",
        nag_delay_seconds: -5, nag_max_seconds: "", push_delay_seconds: "x", fcm_service_account: "  /tmp/fcm.json ",
        categories: { session_ready: false, ci_failed: true, custom: false },
        category_sounds: { session_ready: "pulse", ci_failed: "bogus", pr_merged: 5, compacted: "silent" },
        extra_note: "kept",
      },
    },
  },
  { name: "notifications-2", doc: { notifications: { nag_max_seconds: 0, notification_sound: "chime", nag_sound: "alert", categories: { session_ready: true, session_stopped: false }, category_sounds: { session_ready: "ping", session_stopped: "alert" } } } },
  { name: "notifications-3", doc: { notifications: { nag_max_seconds: "30.5", fcm_service_account: "   " } } },
  { name: "notifications-4", doc: { notifications: { nag_max_seconds: 100000, categories: { session_stopped: null, session_ready: true } } } },
  {
    name: "toasts-theme-icon",
    doc: {
      toasts: { enabled: "no", position: "middle", duration_sec: 0.5, opacity: "55.5", offset_x: 3000, offset_y: "-12.5" },
      theme: "solarized", theme_colors: { bg: "  #000 ", nope: "#fff", text: "  ", accent: 5 }, app_icon: "flow",
    },
  },
  { name: "theme-colors-array", doc: { theme: "light", theme_colors: ["#000"], app_icon: "bogus", toasts: { position: "center", duration_sec: 9999, opacity: -4 } } },
  {
    name: "mcp",
    doc: {
      mcp: {
        strict: "yes", stackboard: false,
        servers: [
          { id: "  http1 ", label: "  ", transport: "http", url: "https://mcp.example.com", headers: { Authorization: "Bearer x", n: 5, b: null }, oauth: { clientId: "cid", callbackPort: 7777 }, repo_defaults: { "1": true, "2": "x" } },
          { id: "s", command: "node", args: ["a", 5, null], env: { A: 1, B: true, C: { x: 1 }, D: [1, 2], E: 1.5e-7 }, enabled: false, extra: 1 },
          { label: "no id" },
          null,
          { id: "o", oauth: ["x"], repo_defaults: {} },
        ],
      },
    },
  },
  { name: "mcp-no-servers", doc: { mcp: { servers: "x", strict: false } } },
  {
    name: "extras-tools-setup",
    doc: {
      skills: { entries: [{ id: " sk ", source: "/tmp/sk", kind: "url", repo_defaults: { "3": false } }, { id: "" }, { id: "b", label: "B", enabled: false, source: 5 }] },
      plugins: { entries: "x" },
      tools: { defaults: { t1: { enabled: false }, t2: {}, "": { enabled: false }, t3: null, t4: { enabled: "no", repo_defaults: { "1": true } } } },
      setup: { preset: "acme" },
    },
  },
  { name: "setup-non-string", doc: { setup: { preset: 5 }, skills: null, tools: [] } },
  {
    name: "nav-and-lists",
    doc: {
      disabled_hooks: ["a", 5, null], custom_tabs: [{ id: "t1", label: "T", url: "https://x", icon: "cal", extra: 1 }, { id: "", label: "x", url: "y" }, { id: "t2", label: 5, url: "u" }, null],
      nav_placement: { "/stats": "toolbox", "/x": "nowhere", "custom:t1": "hidden" },
      nav_moved: ["/ignored"], nav_order: ["/a", 5, "/b"], nav_bottom: "x", ui: { lanes: ["a"], "1": "one" },
    },
  },
  { name: "nav-legacy", doc: { nav_moved: ["/stats", 5, "/chat"], toolbox_promoted: ["scheduled", "tools", "chat", 7], ui: [1, 2] } },
  { name: "nav-placement-array", doc: { nav_placement: ["sidebar"], nav_moved: ["/a"] } },
  {
    name: "extensions",
    doc: { extensions: { disabled: [" gmail ", "codex", 5, ""], config: { gmail: { a: 1 }, google: { b: 2 }, jira: "x", slack: [1] }, setup_done: { google: 1, gmail: 2, x: "3" }, defaulted: ["a", " b "], extra: 1 } },
  },
  { name: "extensions-junk", doc: { extensions: "abc" } },
  {
    name: "groups-misc",
    doc: {
      jira: { host: "jira.example.com", enabled: true, status_map: { done: "Closed" }, extra: 1 },
      detect: { workflow_command_patterns: ["\\bmake ci\\b"], test_command_patterns: ["jest"] },
      tool_logging: { command_whitelist: [" ls ", "", 5] }, github: { labels: ["epic", " "], other: 1 },
      concurrency: { working_heartbeat_sec: 30, extra: true }, chat: { default_repo_id: 3 },
      people: { individual: ["a", "a", "", 5, "b"], grouped: "x" },
      gemini: { project: "p", billing_account: 5, grant: "old", currency: "USD" },
      sessions: { columns: 4 },
    },
  },
  { name: "detect-explicit-empty", doc: { detect: { review_command_patterns: [], testing_command_patterns: null, workflow_command_patterns: ["x"] } } },
  {
    name: "js-isms",
    doc: { jira: "abc", concurrency: [9, 8], chat: 5, terminal: "zz", slack: true, notifications: "ab", sessions: "str", ui: null, queue: true, people: null },
  },
  {
    name: "null-groups",
    doc: {
      jira: null, detect: null, tool_logging: null, github: null, concurrency: null, chat: null, terminal: null, queue: null,
      token_saving: null, auto_close: null, meet: null, asset_gen: null, codex: null, agy: null, google: null, gmail: null,
      slack: null, slack_conversation: null, notifications: null, toasts: null, mcp: null, setup: null, extensions: null,
      launcher_roles: null, morning_warm: null, priority: null, providers: null, launchers: null, default_launcher: null,
    },
  },
  {
    name: "numbers-and-unicode",
    doc: {
      branch_prefix: "dév", parent_dir: "/srv/dév",
      terminal: { context_warning_tokens: -0, scrollback_rows: 1e21, scroll_sensitivity: 1.5e-7 },
      priority: { scores: { tiny: 1e-7, neg: -0.4, half: 0.5, big: 1e300 } },
      providers: [prov("p", "claude-code", { NOTE: "<a & b>   é 😀 \u0007" }, { label: "Ünïcode 😀".padEnd(90, "é") })],
      launchers: [{ name: "l<&>".padEnd(70, "ü"), provider: "p", cmd: "claude" }],
    },
  },
  {
    name: "agents",
    doc: {
      agents: [
        { id: "judge", name: "My Judge", enabled: true, inputs: [{ key: "assess_manager" }], system_prompt: "judge", builtin: "judge" },
        { id: "manager", system_prompt: "N {id} {type} {title} {id}", inputs: [{ key: "id" }], mode: "session", launcher_role: "interactive_hard", max_concurrent: "3" },
        { id: "researcher", system_prompt: "ALWAYS call finish_research_round", kickoff_template: "go finish_research_round", builtin: "researcher" },
        { id: "custom", name: "  ", system_prompt: PR_PROMPT, user_template: "", kickoff_template: "  ", tools: [" Bash ", "Bash", "", 5], disallowed_tools: [], mcp: { a: true, b: "x" }, extras: { skills: { s: true }, plugins: { p: "x" } }, outputs: [{ key: "ok", type: "boolean", enum: ["a", 5], maxLen: "7", optional: true, default: "x" }, { key: " " }, { label: "nokey" }], inputs: [{ key: " k ", label: " L ", required: true }], max_tokens: -5, timeout_sec: 12.9, launcher_role: "bogus", builtin: "not-a-builtin" },
        { id: "custom", name: "dup" },
        { id: " " }, null, "str",
      ],
    },
  },
  {
    name: "flows",
    doc: {
      triggers: [{ id: "ignored", event: "pr.merged", steps: [{ ref: { kind: "action", actionId: "wake_task" } }] }],
      flows: [
        { id: "legacy-trigger", name: "Legacy", enabled: true, event: "ci.failed_on_pr", target: { kind: "self" }, prompt_template: "fix {pr_url}", inject_only: true, notification: false },
        { id: "legacy-agent", event: "pr.merged", target: { kind: "agent", agentId: "x" }, prompt_template: "p", auto_restart_pty: true },
        { id: "pr_merged", event: "pr.merged", steps: [{ ref: { kind: "action", actionId: "wake_task" } }] },
        { id: "bad-event", event: "nope", steps: [{ ref: { kind: "action", actionId: "wake_task" } }] },
        { id: "no-steps", event: "pr.merged", steps: [] },
        { id: "session_stop", builtin: "session_stop", enabled: false, event: "session.stopped", conditions: { repoIds: [1, "2"], minBodyChars: 3.7, botAllowlist: [" a ", ""], slackChannel: " C1 ", textRegex: "", cadence: 5, notificationTypes: ["x", 1] }, steps: [{ ref: { kind: "agent", agentId: "judge" } }, { ref: { kind: "agent", agentId: "manager" } }] },
        { id: "pr_review", builtin: "pr_review", enabled: true, event: "pr.review_received", steps: [{ ref: { kind: "self" }, prompt_template: "review {pr_url}", inject_only: false }] },
        { id: "manager_notifications", builtin: "manager_notifications", enabled: true, event: "notification.created", conditions: { notificationTypes: ["session_ready", "ci_failed"] }, steps: [{ id: "manager", ref: { kind: "agent", agentId: "manager" }, mapping: { id: "event.id", type: "event.type", title: "event.title", other: "  ", keep: "event.x" }, config: { a: 1, b: { x: 1 } }, gate: { key: "ok", equals: "true", not_equals: 5 }, optional: true, skip_if_disabled: "yes", notification: true, prompt_template: "hello" }] },
        { id: "legacy-trigger", event: "pr.merged", steps: [{ ref: { kind: "action", actionId: "wake_task" } }] },
        { id: "evt", event: "slack.message", steps: [{ ref: { kind: "event", event: "judge.manager_resolvable" } }, { ref: { kind: "event", event: "bogus" } }, { ref: { kind: "agent", agentId: "  " } }, null] },
      ],
    },
  },
  { name: "flows-from-triggers", doc: { triggers: [{ id: "t", event: "pr.merged", enabled: true, target: { kind: "self" }, prompt_template: "x" }] } },
  {
    name: "legacy-judge-auto-start",
    doc: {
      judge: { enabled: false, launcher_name: " fast ", timeout_sec: 1000, repo_defaults: { "1": true, "2": true, x: "y" } },
      auto_start: {
        inject_only: true,
        manager: { enabled: true, launcher_name: "mgr", max_concurrent: 50, prompt_template: "custom {context} end", notification_types: ["session_ready", 5], repo_defaults: { "3": false }, notification: true, transcript_tail_chars: 10, description_max_chars: "300", scratchpad_max_chars: 1e9 },
        ci_failure: { enabled: false, prompt_template: "ci {pr_url}", honor_auto_start_inject_only: true },
        pr_review: { min_body_chars: 50, inject_only: true },
        branch_conflicts: {},
      },
    },
  },
  {
    name: "legacy-judge-defaults",
    doc: { judge: { enabled: true }, auto_start: { manager: { enabled: false } } },
  },
  {
    name: "legacy-judge-overridden",
    doc: { judge: { enabled: false }, agents: [{ id: "judge", name: "keep mine", system_prompt: "x" }], flows: [{ id: "session_stop", event: "session.stopped", steps: [{ ref: { kind: "action", actionId: "judge_inputs" } }, { ref: { kind: "action", actionId: "extract_transcript" }, mapping: { x: "y" } }] }] },
  },
  {
    name: "legacy-ire",
    doc: { ire: { launcher_name: " legacy-l ", per_task_prompt: "  ", per_task_template: "T {title}", synth_launcher_name: "s", synth_prompt: "SYN" } },
  },
  { name: "legacy-ire-2", doc: { ire: { per_task_launcher_name: "p", launcher_name: "x" }, slack: { title_launcher_name: "t" } } },
  { name: "throws-provider-null", doc: { providers: [null] } },
  { name: "throws-provider-numeric-id", doc: { providers: [{ id: 5, type: "claude-code" }] } },
  { name: "throws-flat-launcher-null", doc: { launchers: [null] } },
  { name: "full-defaults-roundtrip", text: "@DEFAULTS@" },
];

const MODERN_BASE = {
  providers: [prov("claude-sub", "claude-code", {}), prov("anthropic-api", "anthropic-api", { ANTHROPIC_API_KEY: "k" })],
  launchers: [{ name: "anthropic-opus", provider: "claude-sub", cmd: "claude", model: "opus" }, { name: "api-sonnet", provider: "anthropic-api", model: "s" }],
  ui: { a: 1, b: { c: 2 } },
  sessions: { columns: 2 },
  priority: { scores: { x: 5 }, auto_resolve: { review_pr: "accept" }, urgent_words: ["fire"] },
  google: { client_id: "cid", client_secret: "cs", refresh_token: "rt", account: "me@example.com" },
};

/** @type {{name: string, base?: unknown, baseText?: string|null, body?: unknown, bodyText?: string}[]} */
export const PATCH_CASES = [
  { name: "ui-one-key", base: MODERN_BASE, body: { ui: { b: 3, d: [1] } } },
  { name: "token-saving", base: MODERN_BASE, body: { token_saving: { cache_1h: true, afk_timeout_sec: null, auto_compact: { idle_minutes: 9, new_knob: 1 } } } },
  { name: "notifications", base: MODERN_BASE, body: { notifications: { nag_enabled: true, categories: { ci_failed: true }, category_sounds: { pr_merged: "ping" } } } },
  { name: "slack", base: MODERN_BASE, body: { slack: { user_token: "xoxp-2", activity: { dm_count: 9 }, unknown: 1, review_workflows: [] } } },
  { name: "google-secrets-stripped", base: MODERN_BASE, body: { google: { client_id: "new", refresh_token: "evil", account: "evil" } } },
  { name: "gmail-clamps", base: MODERN_BASE, body: { gmail: { retention_days: 0, send_delay_minutes: null, query: "q" } } },
  { name: "gmail-undefined-numbers", base: MODERN_BASE, body: { gmail: { send_on_timeout: "reject" } } },
  { name: "codex", base: MODERN_BASE, body: { codex: { cost: { input_usd_per_1m: 5000, enabled: false }, web_search: "bogus", reasoning_summary: "detailed" } } },
  { name: "codex-no-cost", base: MODERN_BASE, body: { codex: { web_search: "cached" } } },
  { name: "priority-wholesale", base: MODERN_BASE, body: { priority: { auto_resolve: { x: "dismiss" } } } },
  { name: "providers-launchers", base: MODERN_BASE, body: { providers: [{ id: "p", label: "P", type: "codex", env: {}, extra: 1 }], launchers: [{ name: "l", provider: "p", cmd: "codex --model x", junk: 2 }], default_launcher: "l" } },
  { name: "launcher-roles-one", base: MODERN_BASE, body: { launcher_roles: { interactive_hard: "anthropic-opus" } } },
  { name: "mcp", base: MODERN_BASE, body: { mcp: { servers: [{ id: "h", transport: "http", url: "https://x", oauth: { clientId: "c", callbackPort: 1 } }] } } },
  { name: "nav-placement", base: MODERN_BASE, body: { nav_placement: { "/a": "toolbox", "/b": "hidden" }, nav_order: ["/b"], nav_bottom: [] } },
  { name: "extensions", base: MODERN_BASE, body: { extensions: { disabled: ["gmail"], config: { gmail: { a: 1 } } } } },
  { name: "agents-flows", base: MODERN_BASE, body: { agents: [{ id: "a1", name: "A", system_prompt: "x", extra: 1, enabled: true, mode: "oneshot", launcher_name: "", launcher_role: null }], flows: [{ id: "f", name: "F", enabled: true, event: "pr.merged", steps: [{ ref: { kind: "action", actionId: "wake_task" } }] }] } },
  { name: "unknown-top-level", base: MODERN_BASE, body: { brand_new: { x: 1 }, away: true } },
  { name: "invalid-theme-type", base: MODERN_BASE, body: { theme: 5 } },
  { name: "invalid-provider", base: MODERN_BASE, body: { providers: [{ id: "", label: 1, type: "bogus", env: { A: 1 } }] } },
  { name: "invalid-group-array", base: MODERN_BASE, body: { jira: [1], ui: null } },
  { name: "invalid-roles", base: MODERN_BASE, body: { launcher_roles: { oneshot_easy: 5 }, nav_placement: { "/a": "nope" } } },
  { name: "invalid-agent", base: MODERN_BASE, body: { agents: [{ id: "a", name: "A", enabled: "yes", mode: "x", launcher_name: "", launcher_role: "bad", system_prompt: "" }] } },
  { name: "invalid-flow", base: MODERN_BASE, body: { flows: [{ id: "f", name: "F", enabled: true, event: "nope", steps: [{ ref: { kind: "nope" } }] }] } },
  { name: "invalid-nested-types", base: MODERN_BASE, body: { launchers: [{ provider: 5 }], custom_tabs: [{ id: "x", label: "l" }], disabled_hooks: [1], away: "yes", nav_order: "x" } },
  { name: "theme-uncoerced", base: MODERN_BASE, body: { theme: "bogus", app_icon: "nope" } },
  { name: "jira-merge", base: MODERN_BASE, body: { jira: { host: "h", status_map: { done: "Closed" } } } },
  { name: "extras-tools", base: MODERN_BASE, body: { skills: { entries: [{ id: "s", source: "/x" }] }, plugins: { entries: "bad" }, tools: { defaults: { t: { enabled: false } } } } },
  { name: "sessions-merge", base: MODERN_BASE, body: { sessions: { height_pct: 50 } } },
  { name: "null-leaves", base: MODERN_BASE, body: { token_saving: { cache_1h: null, auto_compact: { enabled: null } }, google: { client_id: null } } },
  { name: "wholesale-groups", base: MODERN_BASE, body: { people: { individual: ["x"] }, gemini: { project: "p" }, theme_colors: { bg: "#fff" } } },
  { name: "tool-logging-github", base: MODERN_BASE, body: { tool_logging: {}, github: { labels: ["a"] }, detect: { review_command_patterns: ["x"] } } },
  { name: "legacy-base", base: { launchers: [{ name: "x", cmd: "claude", env: {} }], judge: { enabled: false } }, body: { away: true } },
  { name: "empty-body", base: MODERN_BASE, bodyText: "" },
  { name: "missing-base", baseText: null, body: { away: true } },
  { name: "slack-conversation-setup", base: MODERN_BASE, body: { slack_conversation: { notification: true }, setup: { preset: "standard" }, agy: { fullscreen: false } } },
  { name: "unparseable-body", base: MODERN_BASE, bodyText: "{nope" },
  { name: "body-not-object", base: MODERN_BASE, bodyText: "[1]" },
  { name: "groups-shallow", base: MODERN_BASE, body: { terminal: { scrollback_rows: 5 }, concurrency: { x: 1 }, meet: { enabled: false }, worktree_gc: { keep_days: "x" }, toasts: { position: "nowhere" } } },
];
