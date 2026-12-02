// Preset-apply cases. TEAM_PRESET stands in for an extension-contributed team preset (the real ones
// live in extensions); its values are invented, generic placeholders.

export const TEAM_PRESET = {
  id: "acme",
  label: "Acme",
  description: "Acme's gateway, Jira and Slack.",
  checks: ["acme:probe"],
  extensions: ["jira", "slack", "acme-org/stackboard-acme"],
  repos: [{ name: "widgets", url: "git@github.com:acme-org/widgets.git", color: "#ff8800" }],
  hints: { api_key_label: "Gateway key", api_key_url: null, api_key_help: "Ask your admin.", slack_help: "Use the broker." },
  settings: {
    parent_dir: "/work/acme",
    jira: { enabled: true, host: "acme.jira.example", project_key: "ACME", status_map: { backlog: "Open", in_review: "Under Review" } },
    github: { labels: ["acme-epic"] },
    slack: { oauth_broker_url: "https://broker.example.com", default_channel: "#reviews", channel_overrides: { widgets: "#widgets" }, activity: { channels: ["C1"] } },
    providers: [
      { id: "claude-api", label: "Acme gateway", type: "claude-code", reset_local_env: true, env: { ANTHROPIC_BASE_URL: "https://gw.acme.example", ANTHROPIC_API_KEY: "", ANTHROPIC_DEFAULT_OPUS_MODEL: "acme-opus" }, models: [{ name: "opus", id: "opus" }] },
      { id: "anthropic-api", label: "Acme API", type: "anthropic-api", env: { ANTHROPIC_BASE_URL: "https://gw.acme.example", ANTHROPIC_API_KEY: "", ANTHROPIC_AUTH_TOKEN: "preset-token", NOT_A_SECRET: "x" } },
      { id: "acme-extra", label: "Extra", type: "openai-api", env: { OPENAI_BASE_URL: "https://llm.acme.example", OPENAI_API_KEY: "" } },
    ],
    launchers: [
      { name: "api-sonnet", provider: "anthropic-api", model: "acme-sonnet" },
      { name: "acme-opus", provider: "claude-api", cmd: "claude", model: "opus" },
    ],
    launcher_roles: { oneshot_medium: "api-sonnet", interactive_hard: "acme-opus" },
    default_launcher: "acme-opus",
    mcp_servers: [
      { id: "grafana", label: "Grafana", enabled: true, transport: "http", url: "https://grafana.acme.example/mcp" },
      { id: "acme-docs", label: "Docs", enabled: true, transport: "stdio", command: "npx", args: ["acme-docs-mcp"] },
    ],
    priority: { auto_resolve: { review_pr: "accept" } },
  },
};

const CUSTOMISED = {
  parent_dir: "/mine",
  default_launcher: "api-opus",
  providers: [
    { id: "claude-api", label: "Mine", type: "claude-code", env: { ANTHROPIC_BASE_URL: "https://old.example", ANTHROPIC_API_KEY: "user-key", EXTRA: "1" } },
    { id: "anthropic-api", label: "API", type: "anthropic-api", env: { ANTHROPIC_API_KEY: "", ANTHROPIC_AUTH_TOKEN: "user-tok", NOT_A_SECRET: "mine" } },
    { id: "own", label: "Own", type: "codex", env: {} },
  ],
  launchers: [
    { name: "mine", provider: "own", cmd: "codex" },
    { name: "api-opus", provider: "claude-api", cmd: "claude", model: "opus" },
    { name: "api-sonnet", provider: "anthropic-api", model: "old-sonnet" },
  ],
  launcher_roles: { oneshot_easy: "mine-easy", interactive_hard: "mine" },
  priority: { auto_resolve: { x: "dismiss", review_pr: "dismiss" }, scores: { a: 3 } },
  slack: { channel_overrides: { other: "#o", widgets: "#old" }, activity: { dm_count: 7 }, user_token: "xoxp-keep" },
  jira: { api_token: "keep-token", host: "old.example" },
  mcp: { strict: false, servers: [{ id: "mine", label: "Mine", enabled: true, transport: "stdio", command: "x" }, { id: "grafana", label: "Old", enabled: false, transport: "http", url: "http://old" }] },
};

export const APPLY_CASES = [
  { name: "standard-on-defaults", baseText: null, preset: "standard" },
  { name: "team-on-defaults", baseText: null, preset: "acme", times: 2 },
  { name: "team-on-customised", base: CUSTOMISED, preset: "acme", times: 2 },
  { name: "standard-on-customised", base: CUSTOMISED, preset: "standard" },
];
