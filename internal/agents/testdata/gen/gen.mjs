// Regenerates internal/agents' embedded prompts and TS golden outputs from the TypeScript host.
//
//   STACKBOARD_TS=/path/to/StackBoard node internal/agents/testdata/gen/gen.mjs
//
// Read-only against the TS checkout: TS modules are loaded through its own jiti with the fs cache OFF
// (so nothing is written into its node_modules), and getSettings() runs against a temp settings file.
// Node must be an even-major LTS (the TS host's rule).
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const TS = process.env.STACKBOARD_TS;
if (!TS) throw new Error("set STACKBOARD_TS to the TypeScript host checkout");
const here = dirname(fileURLToPath(import.meta.url));
const pkg = join(here, "..", "..");
const tmp = mkdtempSync(join(tmpdir(), "sb-agents-gen-"));
const settingsPath = join(tmp, "settings.json");
process.env.STACKBOARD_SETTINGS = settingsPath;
process.env.STACKBOARD_DB = join(tmp, "db.sqlite");

const { createJiti } = await import(join(TS, "node_modules/jiti/lib/jiti.mjs"));
const jiti = createJiti(join(TS, "lib/"), { fsCache: false, moduleCache: true, interopDefault: true });
const load = (m) => jiti.import(join(TS, m));

const agents = await load("lib/agents.ts");
const settings = await load("lib/settings.ts");
const judgeP = await load("lib/judgePrompt.ts");
const managerP = await load("lib/managerPrompt.ts");
const orchP = await load("lib/orchestratorPrompts.ts");
const prMig = await load("lib/pr_prompt_migration.mjs");

// The TS default pr_review bot allowlist names one team's review bot; this repo is public, so the Go
// builtin ships it empty (a team adds its bot through a flow override) and the goldens follow suit.
const scrub = (_k, v) => (Array.isArray(v) && v.length === 1 && v[0] === PR_BOT ? [] : v);
const PR_BOT = agents.PR_REVIEW_DEFAULTS.bot_allowlist[0];
const out = (name, v) => writeFileSync(join(pkg, "testdata", name), JSON.stringify(v, scrub, 2) + "\n");
const tick = () => new Promise((r) => setTimeout(r, 5));

// ── prompts ──────────────────────────────────────────────────────────────────
const byId = Object.fromEntries(agents.builtinAgents().map((a) => [a.id, a]));
const prompts = {
  judge_system: judgeP.JUDGE_SYSTEM_PROMPT,
  judge_manager_addendum: judgeP.JUDGE_MANAGER_ADDENDUM,
  manager_context_sections: managerP.MANAGER_CONTEXT_SECTIONS,
  manager_system: managerP.MANAGER_SYSTEM_PROMPT,
  bbot_system: agents.BBOT_SYSTEM_PROMPT,
  slack_suggest_system: byId.slack_suggest.system_prompt,
  slack_title_system: byId.slack_title.system_prompt,
  slack_link_system: byId.slack_link.system_prompt,
  slack_link_template: byId.slack_link.user_template,
  slack_actions_system: byId.slack_actions.system_prompt,
  slack_actions_template: byId.slack_actions.user_template,
  gmail_actions_system: byId.gmail_actions.system_prompt,
  gmail_actions_template: byId.gmail_actions.user_template,
  groomer_system: byId.groomer.system_prompt,
  groomer_template: byId.groomer.user_template,
  people_summary_system: byId.people_summary.system_prompt,
  people_summary_template: byId.people_summary.user_template,
  ire_per_task_system: byId.ire_per_task.system_prompt,
  ire_per_task_template: byId.ire_per_task.user_template,
  ire_synth_system: byId.ire_synth.system_prompt,
  jira_update_system: byId.jira_update.system_prompt,
  pr_triage_system: byId.pr_feedback_triage.system_prompt,
  pr_triage_template: byId.pr_feedback_triage.user_template,
};
for (const [k, v] of Object.entries(orchP)) {
  if (typeof v === "string") prompts[k.toLowerCase().replace(/_prompt$/, "")] = v;
}
for (const [name, text] of Object.entries(prompts)) {
  if (typeof text !== "string" || !text) throw new Error(`prompt ${name} is empty`);
  writeFileSync(join(pkg, "prompts", `${name}.md`), text);
}

// ── builtins ─────────────────────────────────────────────────────────────────
out("builtins.json", {
  agents: agents.builtinAgents(),
  flows: agents.builtinFlows(),
  events: agents.FLOW_EVENTS,
  actions: agents.BUILTIN_ACTIONS,
  locked: agents.LOCKED_AGENT_FIELDS,
  roles: agents.LAUNCHER_ROLES,
});

// ── normalisers ──────────────────────────────────────────────────────────────
const normalizeCases = [
  { name: "junk", agents: [null, 1, "x", {}, { id: "  " }, { id: "a" }, { id: "a", name: "dup" }], flows: [null, {}, { id: "f" }] },
  {
    name: "agent fields",
    agents: [
      {
        id: " u1 ", name: "  ", enabled: "yes", mode: "session", launcher_name: 5, launcher_role: "bogus",
        system_prompt: "sp", user_template: "", inputs: [{ key: " a ", label: " L ", required: false }, { key: "" }, null, { key: "b", required: "x" }],
        outputs: [{ key: "o", type: "enum", enum: ["x", 1, "y"], maxLen: 10.7, optional: true, default: "" }, { key: "p", type: "number", maxLen: -1, enum: [] }],
        max_concurrent: "3", mcp: { a: true, b: "no", c: false }, tools: [" Bash ", "Bash", "", 3], disallowed_tools: [],
        extras: { skills: { s: true }, plugins: {} }, kickoff_template: "   ", max_tokens: 0, timeout_sec: 12.9, builtin: "nope", check_template: "chk",
      },
      { id: "u2", name: "Two", enabled: true, launcher_role: "oneshot_easy", extras: { skills: {}, plugins: {} }, kickoff_template: " k ", builtin: "judge", max_concurrent: -2, mcp: {} },
    ],
    flows: [],
  },
  {
    name: "judge and manager self-heal",
    agents: [
      { id: "judge", name: "Judge", enabled: true, inputs: [{ key: "assess_manager" }, { key: "allow_in_testing" }], system_prompt: "x" },
      { id: "manager", name: "M", enabled: true, mode: "session", inputs: [{ key: "id" }], system_prompt: "#{id} ({type}): {title} {id}" },
    ],
    flows: [],
  },
  {
    name: "flow shapes",
    agents: [],
    flows: [
      { id: "pr_merged", event: "pr.merged", steps: [{ ref: { kind: "action", actionId: "wake_task" } }] },
      { id: "x", builtin: "pr_merged", event: "pr.merged", steps: [{ ref: { kind: "action", actionId: "wake_task" } }] },
      { id: "badev", event: "nope", steps: [{ ref: { kind: "action", actionId: "wake_task" } }] },
      { id: "nosteps", event: "pr.merged", steps: [] },
      { id: "legacy", event: "ci.failed_on_pr", enabled: true, target: { kind: "self" }, prompt_template: "fix {pr_url}", inject_only: true, notification: false },
      { id: "legacy2", event: "ci.failed_on_pr", prompt_template: "", target: { kind: "agent", agentId: "manager" }, auto_restart_pty: true },
      { id: "legacy3", event: "ci.failed_on_pr", target: null },
      {
        id: " steps ", name: "", enabled: 1, event: "pr.merge_blocked",
        conditions: { notificationTypes: ["a", 1], repoIds: [1, "2", 3.5], minBodyChars: 7.9, botAllowlist: [" b ", "", 4], slackChannel: " C1 ", textRegex: "  ", cadence: "*/5 * * * *", extra: 1 },
        steps: [
          { ref: { kind: "self" }, prompt_template: "hi", inject_only: false, auto_restart_pty: true, notification: true, mapping: { a: "x", b: "", c: 3 } },
          { ref: { kind: "agent", agentId: " manager " }, id: " s2 ", gate: { key: " k ", equals: "", not_equals: 1 }, optional: "yes", skip_if_disabled: true, prompt_template: "p", inject_only: true, notification: false, config: { n: 1, s: "x", b: false, o: {} } },
          { ref: { kind: "event", event: "judge.manager_resolvable" }, gate: { key: "" }, mapping: {}, config: {} },
          { ref: { kind: "event", event: "nope" } },
          { ref: { kind: "action", actionId: "wake_task" }, mapping: { prompt: "template:keep" }, prompt_template: "lose", inject_only: true, config: { inject_only: false } },
          null,
        ],
      },
      { id: "empty-conds", event: "pr.merged", conditions: { textRegex: " " }, steps: [{ ref: { kind: "action", actionId: "wake_task" } }] },
      { id: "empty-arrays", event: "pr.merged", conditions: { notificationTypes: [], repoIds: [] }, steps: [{ ref: { kind: "action", actionId: "wake_task" } }] },
    ],
  },
  {
    name: "session_stop old shape + handoff",
    agents: [],
    flows: [
      {
        id: "session_stop", enabled: false, event: "session.stopped", conditions: { repoIds: [4] },
        steps: [{ ref: { kind: "action", actionId: "extract_transcript" } }, { ref: { kind: "agent", agentId: "judge" } }, { ref: { kind: "agent", agentId: "manager" } }],
      },
    ],
  },
  {
    name: "session_stop derive without remote_host",
    agents: [],
    flows: [
      {
        id: "session_stop", enabled: true, event: "session.stopped", builtin: "session_stop",
        steps: [
          { id: "derive", ref: { kind: "action", actionId: "judge_inputs" } },
          { id: "extract", ref: { kind: "action", actionId: "extract_transcript" }, mapping: { cwd: "event.cwd" } },
          { id: "handoff", ref: { kind: "event", event: "judge.manager_resolvable" } },
        ],
      },
      { id: "manager_session_handoff", enabled: false, event: "judge.manager_resolvable", steps: [{ ref: { kind: "agent", agentId: "manager" } }] },
    ],
  },
  {
    name: "pr_review old one-step + manager mapping rename",
    agents: [],
    flows: [
      { id: "pr_review", enabled: false, event: "pr.review_received", steps: [{ ref: { kind: "action", actionId: "wake_task" }, mapping: { task_id: "event.task_id", prompt: "template:x" } }] },
      { id: "pr_review2", builtin: "pr_review", enabled: true, event: "pr.review_received", steps: [{ ref: { kind: "action", actionId: "wake_task" }, gate: { key: "mine" } }] },
      {
        id: "manager_notifications", builtin: "manager_notifications", enabled: true, event: "notification.created",
        conditions: { notificationTypes: ["session_ready", "ask_user_question"] },
        steps: [{ id: "manager", ref: { kind: "agent", agentId: "manager" }, mapping: { id: "event.id", type: "event.type", title: "event.title", task_id: "event.task_id" } }],
      },
    ],
  },
];
out(
  "normalize.json",
  normalizeCases.map((c) => ({
    name: c.name,
    agents_in: c.agents,
    flows_in: c.flows,
    agents: agents.normalizeAgents(structuredClone(c.agents)),
    flows: agents.normalizeFlows(structuredClone(c.flows)),
  }))
);

// ── one-time legacy migrations + the getSettings() agents/flows block ────────
const legacyCases = [
  { name: "none", parsed: {} },
  { name: "untouched legacy sections", parsed: { judge: { enabled: true }, auto_start: { manager: {} } } },
  {
    name: "judge + manager customised",
    parsed: {
      judge: { enabled: false, launcher_name: " my-judge ", timeout_sec: 999, repo_defaults: { 3: true, 4: false, x: true } },
      auto_start: {
        manager: { enabled: true, launcher_name: "mgr", max_concurrent: 0, prompt_template: "Hi {context}!", notification_types: ["session_ready"], notification: true, transcript_tail_chars: 10, repo_defaults: { 7: false } },
        ci_failure: { enabled: false, prompt_template: "CI broke", inject_only: true },
        pr_review: { min_body_chars: 50, auto_restart_pty: false },
        branch_conflicts: { notification: false },
      },
    },
  },
  { name: "judge on except repos", parsed: { judge: { repo_defaults: { 1: false } } } },
  {
    name: "feature launchers",
    parsed: {
      slack: { suggest_launcher_name: "", suggest_timeout_sec: 1, title_launcher_name: "t", link_timeout_sec: "45", link_prompt_template: "L {tasks}" },
      ire: { launcher_name: " old ", synth_prompt: "  ", per_task_prompt: "P" },
    },
  },
  { name: "ire split", parsed: { ire: { per_task_launcher_name: "pt", synth_launcher_name: "", launcher_name: "" } } },
  {
    name: "stored wins over legacy, prompt rewrites",
    parsed: {
      judge: { enabled: false },
      agents: [
        { id: "judge", name: "Judge", enabled: true, system_prompt: "x" },
        { id: "pr_reviewer", name: "PR", enabled: true, mode: "session", system_prompt: "Then run `gh pr merge --squash` and `gh pr view` it; `gh pr create` too." },
        { id: "researcher", name: "R", enabled: true, mode: "session", system_prompt: "ALWAYS call finish_research_round", kickoff_template: "go finish_research_round" },
      ],
      triggers: [{ id: "t1", event: "pr.merged", target: { kind: "self" }, prompt_template: "merged!" }],
    },
  },
];
const legacyOut = [];
for (const c of legacyCases) {
  writeFileSync(settingsPath, JSON.stringify(c.parsed));
  await tick();
  const s = settings.getSettings();
  legacyOut.push({
    name: c.name,
    parsed: c.parsed,
    legacy: agents.legacyMigrationOverrides(structuredClone(c.parsed)),
    feature: agents.featureLauncherOverrides(structuredClone(c.parsed)),
    stored_agents: s.agents,
    stored_flows: s.flows,
  });
}
out("legacy.json", legacyOut);

// ── resolution (resolveAgents / resolveFlows / the role funnel) ─────────────
const resolveCases = [
  { name: "defaults", raw: {} },
  {
    name: "overrides",
    raw: {
      launcher_roles: { oneshot_easy: "cheap", interactive_hard: "  " },
      agents: [
        { id: "judge", name: "My Judge", enabled: false, mode: "session", launcher_name: "pinned", launcher_role: null, system_prompt: "mine", user_template: "u", inputs: [], timeout_sec: 9 },
        { id: "slack_link", name: "SL", enabled: true, system_prompt: " ", user_template: "  ", launcher_name: "", launcher_role: null },
        { id: "slack_title", name: "ST", enabled: true, system_prompt: "", launcher_role: "oneshot_medium" },
        { id: "discovery", name: "D", enabled: true, mode: "session", system_prompt: "", kickoff_template: "", launcher_role: null },
        { id: "pr_review", name: "PRR", enabled: true, mode: "session", system_prompt: "s" },
        { id: "worker", name: "W", enabled: true, mode: "session", launcher_name: "anthropic-fable", system_prompt: "" },
        { id: "auditor", name: "A", enabled: true, mode: "session", launcher_name: "", launcher_role: "interactive_hard", system_prompt: "a" },
        { id: "mine", name: "Mine", enabled: true, launcher_role: "oneshot_medium", system_prompt: "m" },
        { id: "mine2", name: "Mine2", enabled: true, launcher_name: "x", launcher_role: "oneshot_medium", system_prompt: "m" },
      ],
      flows: [
        { id: "ci_failure", name: "CI", enabled: false, event: "ci.failed_on_pr", builtin: "something", steps: [{ ref: { kind: "action", actionId: "wake_task" } }] },
        { id: "user", name: "U", enabled: true, event: "pr.merged", steps: [{ ref: { kind: "action", actionId: "wake_task" } }] },
      ],
    },
  },
];
const resolveOut = [];
for (const c of resolveCases) {
  writeFileSync(settingsPath, JSON.stringify(c.raw));
  await tick();
  const s = settings.getSettings();
  resolveOut.push({
    name: c.name,
    settings: { agents: s.agents, flows: s.flows, launcher_roles: s.launcher_roles, mcp: { servers: s.mcp.servers.map((x) => ({ id: x.id })) } },
    agents: agents.resolveAgents(s),
    flows: agents.resolveFlows(s),
    judge_launcher: agents.judgeLauncherName(s),
    role_mcp: Object.fromEntries(["verifier", "auditor", "judge", "nope"].map((r) => [r, agents.roleAttachedMcpIds(r, s)])),
    role_pinned: Object.fromEntries(["worker", "auditor", "judge", "nope"].map((r) => [r, agents.rolePinnedLauncher(r, s)])),
  });
}
out("resolve.json", resolveOut);

// ── launcher resolution (waterfall, one-shot / interactive funnels) ──────────
const seat = (id, session, weekly, available = true) =>
  available ? { id, available, buckets: [{ id: "session", utilization: session }, { id: "weekly", utilization: weekly }, { id: "weekly_opus", utilization: 100 }] } : { id, available: false, reason: "x" };
const prov = (id, type, env = {}, extra = {}) => ({ id, label: id, type, env, ...extra });
const launcherCases = [
  { name: "defaults, no snapshot", raw: {}, usage: null },
  { name: "defaults, seat fresh", raw: {}, usage: [seat("default", 10, 20)] },
  { name: "defaults, session at threshold", raw: {}, usage: [seat("default", 95, 0)] },
  { name: "defaults, session just under", raw: {}, usage: [seat("default", 94.9, 50)] },
  { name: "defaults, weekly exhausted", raw: {}, usage: [seat("default", 36, 100)] },
  { name: "defaults, unread seat", raw: {}, usage: [seat("default", 0, 0, false)] },
  {
    name: "api-keyed tail and oauth seats",
    raw: {
      providers: [
        prov("max1", "claude-code", { CLAUDE_CODE_OAUTH_TOKEN: "t1" }),
        prov("max2", "claude-code", { CLAUDE_CODE_OAUTH_TOKEN: "t2" }),
        prov("gw", "claude-code", { ANTHROPIC_API_KEY: "k", ANTHROPIC_BASE_URL: "https://gw.example" }, { reset_local_env: true }),
        prov("api", "anthropic-api", { ANTHROPIC_API_KEY: "k" }),
        prov("gem", "openai-api", { OPENAI_BASE_URL: "https://generativelanguage.googleapis.com/v1beta/openai", OPENAI_API_KEY: "k" }),
        prov("cx", "codex"),
      ],
      launchers: [
        { name: "m1", provider: "max1", cmd: "claude --model opus --effort high" },
        { name: "m2", provider: "max2", cmd: "claude", model: "sonnet" },
        { name: "g", provider: "gw", cmd: "claude", model: "it's 'q'" },
        { name: "wf", waterfall: ["m1", "nested", "missing", "m2", "g"] },
        { name: "nested", waterfall: ["m1"] },
        { name: "wf-dead", waterfall: ["missing"] },
        { name: "a1", provider: "api", model: "claude-sonnet-5" },
        { name: "gem1", provider: "gem", model: "gemini-flash" },
        { name: "c1", provider: "cx", cmd: "codex -m gpt-5 --x", model: "o3" },
        { name: "hidden", provider: "max1", cmd: "claude", judge_only: true },
      ],
      default_launcher: "wf",
    },
    usage: [seat("provider:max1", 99, 0), seat("provider:max2", 10, 96)],
  },
  {
    name: "harness switched off",
    raw: {
      extensions: { disabled: ["claude", "google-ai-studio"] },
      providers: [
        prov("max1", "claude-code", { CLAUDE_CODE_OAUTH_TOKEN: "t1" }),
        prov("api", "anthropic-api", { ANTHROPIC_API_KEY: "k" }),
        prov("gem", "openai-api", { OPENAI_BASE_URL: "https://generativelanguage.googleapis.com/v1beta/openai" }),
        prov("cx", "codex"),
      ],
      launchers: [
        { name: "m1", provider: "max1", cmd: "claude" },
        { name: "gem1", provider: "gem", model: "gemini-flash" },
        { name: "a1", provider: "api", model: "claude-sonnet-5" },
        { name: "wf", waterfall: ["m1", "c1"] },
        { name: "wf-off", waterfall: ["m1"] },
        { name: "c1", provider: "cx", cmd: "codex" },
      ],
      default_launcher: "m1",
    },
    usage: null,
  },
  {
    name: "nothing runs",
    raw: {
      extensions: { disabled: ["claude", "codex", "agy", "pi"] },
      providers: [prov("max1", "claude-code"), prov("api", "anthropic-api")],
      launchers: [{ name: "m1", provider: "max1", cmd: "claude" }, { name: "a1", provider: "api", model: "x" }],
      default_launcher: "m1",
    },
    usage: null,
  },
  {
    name: "agy model + effort",
    raw: {
      providers: [prov("ag", "agy", {}, { models: [{ name: "f", id: "gemini-3.8-flash-high" }] })],
      launchers: [{ name: "ag1", provider: "ag", cmd: "agy --effort high --dangerously-skip-permissions", model: "gemini-3.8-flash-low" }, { name: "ag2", provider: "ag", cmd: "agy --model=x --effort=low" }],
      default_launcher: "ag1",
    },
    usage: null,
  },
];
const callNames = (s) => ["", "nope", ...s.launchers.map((l) => l.name)];
const tryCall = (fn) => {
  try {
    return { ok: fn() };
  } catch (e) {
    return { error: String(e.message) };
  }
};
const launcherOut = [];
for (const c of launcherCases) {
  writeFileSync(settingsPath, JSON.stringify(c.raw));
  await tick();
  const s = settings.getSettings();
  globalThis.__stackboardStatusUsageSnapshot = c.usage ? { data: { seats: c.usage } } : undefined;
  const names = callNames(s);
  const off = {};
  for (const l of s.launchers) {
    if (settings.launcherEnabled(l, s)) continue;
    const target = l.waterfall?.length ? (s.launchers.find((m) => m.name === l.waterfall[0]) ?? l) : l;
    off[l.name] = settings.providerExtension(settings.resolveProvider(target.provider, s)) ?? "";
  }
  launcherOut.push({
    name: c.name,
    usage: c.usage,
    settings: {
      providers: s.providers,
      launchers: s.launchers,
      default_launcher: s.default_launcher,
      launcher_roles: s.launcher_roles,
      extensions: { disabled: s.extensions.disabled },
    },
    off,
    resolve: Object.fromEntries(names.map((n) => [n, tryCall(() => settings.resolveLauncher(n, s))])),
    oneshot: Object.fromEntries(names.map((n) => [n, tryCall(() => settings.resolveOneshotLauncher(n, s))])),
    interactive: Object.fromEntries(names.map((n) => [n, tryCall(() => settings.resolveInteractiveLauncher(n, s))])),
    member: Object.fromEntries(names.map((n) => [n, settings.waterfallMember(n, s)?.name ?? null])),
    enabled: Object.fromEntries(s.launchers.map((l) => [l.name, settings.launcherEnabled(l, s)])),
    interactive_ok: Object.fromEntries(s.launchers.map((l) => [l.name, settings.isInteractiveLauncher(l, s)])),
  });
}
globalThis.__stackboardStatusUsageSnapshot = undefined;
out("launchers.json", launcherOut);

// ── applyCliModel + the `gh pr` prompt rewrite ──────────────────────────────
const { applyCliModel } = await load("lib/cli_model.mjs");
const cliCases = [];
for (const type of ["claude-code", "codex", "agy", "pi"]) {
  for (const cmd of ["", "claude", "claude --model opus --x", "claude --model='a b' --x", "codex -m gpt-5", "codex --mm x -m=y", "agy --effort high --x", "agy --effort=high"]) {
    for (const model of ["", "sonnet", "a b", "it's"]) cliCases.push({ type, cmd, model, out: applyCliModel(cmd, type, model) });
  }
}
out("cli_model.json", cliCases);
const prTexts = [
  "",
  "nothing here",
  "Run `gh pr merge --squash`, then `gh pr merge`, `gh pr view` and `gh pr diff`.",
  "Use `gh pr review --comment --body-file <file>` or `gh pr review --comment` or `gh pr review --request-changes` or `gh pr review --approve` or `gh pr review`.",
  "`gh pr create --body-file <file>` / `gh pr create` / `gh pr comment` / `gh pr reopen` / `gh pr ready` / `gh pr close` / `gh pr edit`",
  "write the comment to a file and pass `gh pr review --comment --body-file <file>`; do NOT use `--body \"$(cat <<'EOF' … )\"` (a `$(…)` command substitution trips Claude Code's injection guard and silently stalls this unattended session)",
  "When you open a PR, write its body to a file and pass `gh pr create --body-file <file>`; do NOT use `--body \"$(cat <<'EOF' … )\"` (a `$(…)` command substitution trips Claude Code's injection guard and silently stalls this unattended session). Same for `gh pr comment` / `gh pr review` — use `--body-file`.",
];
out("pr_prompt.json", prTexts.map((t) => ({ in: t, out: prMig.migratePrPromptText(t), needs: prMig.prPromptNeedsMigration(t) })));

rmSync(tmp, { recursive: true, force: true });
console.log("ok:", Object.keys(prompts).length, "prompts");
