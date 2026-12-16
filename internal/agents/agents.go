// Package agents is the agent + flow registry: the code builtins (agents, flows, actions, events), the
// locked fields re-asserted over a stored override, resolution (builtins ← settings overrides, then the
// role→launcher funnel), the self-healing normalisers settings.json is read through, and launcher
// resolution (waterfall aliases, the one-shot and interactive funnels). Port of the TypeScript host's
// lib/agents.ts plus the launcher half of lib/settings.ts.
//
// Two concepts:
//   - Agent — a reusable definition with a fixed system prompt, run either `oneshot` (an LLM call) or
//     `session` (a PTY). Picks a backend by launcher name, mostly derived from its launcher ROLE.
//   - Flow  — an entry event + an ordered list of steps (an agent, a builtin action, or an emitted event),
//     each optionally gated on the previous step's output.
//
// settings.agents / settings.flows hold user-defined entries plus FULL-object overrides of builtins
// (matched by id); the `builtin` tag is always re-asserted from code.
package agents

import (
	"encoding/json"
	"slices"
	"strings"
)

// Role is one of the four launcher DEFAULTS an agent points at instead of naming a launcher; "" is no
// role (null on the wire — the key is total and nullable).
type Role string

const (
	RoleOneshotEasy       Role = "oneshot_easy"
	RoleOneshotMedium     Role = "oneshot_medium"
	RoleInteractiveMedium Role = "interactive_medium"
	RoleInteractiveHard   Role = "interactive_hard"
)

// LauncherRoles is every role, in the order settings.launcher_roles declares them. The one-shot roles
// must name API launchers and the interactive ones CLI launchers: a one-shot on a CLI launcher cold-boots
// `claude -p` and hangs past any one-shot budget.
var LauncherRoles = []Role{RoleOneshotEasy, RoleOneshotMedium, RoleInteractiveMedium, RoleInteractiveHard}

func (r Role) MarshalJSON() ([]byte, error) {
	if r == "" {
		return []byte("null"), nil
	}
	return json.Marshal(string(r))
}

func (r *Role) UnmarshalJSON(b []byte) error {
	var s *string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	*r = ""
	if s != nil {
		*r = Role(*s)
	}
	return nil
}

// IoKey is a declared input a node needs.
type IoKey struct {
	Key      string `json:"key"`
	Label    string `json:"label,omitempty"`
	Required *bool  `json:"required,omitempty"`
}

// OutputKey is a declared output a oneshot agent (or action) produces; Key is also the JSON field the
// model is asked to emit.
type OutputKey struct {
	Key      string   `json:"key"`
	Label    string   `json:"label,omitempty"`
	Type     string   `json:"type,omitempty"` // string | boolean | enum
	Enum     []string `json:"enum,omitempty"`
	MaxLen   int      `json:"maxLen,omitempty"`
	Optional *bool    `json:"optional,omitempty"`
	Default  *string  `json:"default,omitempty"`
}

// Extras is a session agent's Skills/Plugins selection.
type Extras struct {
	Skills  map[string]bool `json:"skills,omitempty"`
	Plugins map[string]bool `json:"plugins,omitempty"`
}

// Agent is an agent definition. Field semantics follow lib/agents.ts AgentDef; an empty optional string
// is absent on the wire.
type Agent struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Mode    string `json:"mode"` // oneshot | session
	// LauncherName is mostly DERIVED: ResolveAgents fills it from LauncherRole. Set directly only to pin
	// one agent to one launcher against its role. "" ⇒ the default-launcher chain.
	LauncherName    string          `json:"launcher_name"`
	LauncherRole    Role            `json:"launcher_role"`
	SystemPrompt    string          `json:"system_prompt"`
	UserTemplate    string          `json:"user_template,omitempty"`
	Inputs          []IoKey         `json:"inputs,omitempty"`
	Outputs         []OutputKey     `json:"outputs,omitempty"`
	MaxConcurrent   int             `json:"max_concurrent,omitempty"`
	MCP             map[string]bool `json:"mcp,omitempty"`
	Tools           []string        `json:"tools,omitempty"`
	DisallowedTools []string        `json:"disallowed_tools,omitempty"`
	Extras          *Extras         `json:"extras,omitempty"`
	MaxTokens       int             `json:"max_tokens,omitempty"`
	TimeoutSec      int             `json:"timeout_sec,omitempty"`
	KickoffTemplate string          `json:"kickoff_template,omitempty"`
	CheckTemplate   string          `json:"check_template,omitempty"`
	Builtin         string          `json:"builtin,omitempty"`
}

// JudgeOutputColumns are the lanes the Judge may output (mirrors lib/judge.ts ALLOWED).
var JudgeOutputColumns = []string{"awaiting_feedback", "in_review", "in_testing", "awaiting_user_action", "pending_done"}

// The builtin code defaults the legacy migration compares against (lib/agents.ts *_DEFAULTS).
const (
	judgeDefaultLauncher   = "api-sonnet"
	judgeDefaultTimeout    = 30
	managerDefaultLauncher = "anthropic-opus"
	managerMaxConcurrent   = 2
	managerTailChars       = 6000
	managerDescChars       = 2000
	managerScratchChars    = 1500
	prReviewMinBodyChars   = 10
)

var managerNotificationTypes = []string{"session_stopped", "ask_user_question"}

// PRReviewBotAllowlist: GitHub logins that are bots but whose review feedback IS injected (the poller's
// default when a pr_review flow names none). The TS host
// ships one team's review bot here; this public port ships none — a team adds its bot with a flow override.
var PRReviewBotAllowlist = []string{}

func ptr[T any](v T) *T { return &v }

func in(keys ...string) []IoKey {
	out := make([]IoKey, len(keys))
	for i, k := range keys {
		out[i] = IoKey{Key: k}
	}
	return out
}

func req(keys ...string) []IoKey {
	out := in(keys...)
	for i := range out {
		out[i].Required = ptr(true)
	}
	return out
}

func session(id, name string, role Role, systemPrompt, kickoff string) Agent {
	return Agent{ID: id, Name: name, Enabled: true, Mode: "session", LauncherRole: role,
		SystemPrompt: systemPrompt, KickoffTemplate: kickoff, Builtin: id}
}

func oneshot(id, name string, role Role, system, user string, inputs []IoKey, maxTokens, timeout int) Agent {
	return Agent{ID: id, Name: name, Enabled: true, Mode: "oneshot", LauncherRole: role,
		SystemPrompt: system, UserTemplate: user, Inputs: inputs, MaxTokens: maxTokens, TimeoutSec: timeout, Builtin: id}
}

// BuiltinAgents returns the code-seeded agents, fresh on every call. A stored override in settings.agents
// (matched by id) replaces one wholesale, bar the locked fields and the builtin tag.
func BuiltinAgents() []Agent {
	judge := oneshot("judge", "Judge", RoleOneshotMedium, Prompt("judge_system")+"{manager_addendum}",
		"Last user request:\n<user>\n{transcript_user}\n</user>\n\n"+
			"Agent response (latest turn):\n<assistant>\n{transcript_assistant}\n</assistant>\n\n"+
			"{testing_constraint}Output JSON only.",
		append(req("transcript_user", "transcript_assistant"), in("manager_addendum", "testing_constraint")...), 0, judgeDefaultTimeout)
	judge.Outputs = []OutputKey{
		{Key: "column", Label: "Lane", Type: "enum", Enum: append([]string(nil), JudgeOutputColumns...)},
		{Key: "reason", Type: "string", MaxLen: 1000, Default: ptr("judge: no reason")},
		{Key: "manager_can_resolve", Type: "boolean", Optional: ptr(true)},
	}

	// BBot Triage proposes and never acts: the CLI refuses its writes (cli.triageGuard), and these
	// close the doors beside the CLI.
	bbotTriage := session("bbot_triage", "BBot Triage", RoleInteractiveMedium, Prompt("bbot_triage_system"), "")
	bbotTriage.DisallowedTools = []string{"Edit", "Write", "NotebookEdit", "Bash(curl:*)", "Bash(wget:*)"}
	manager := session("manager", "Manager", RoleInteractiveMedium, Prompt("manager_system"), "")
	manager.MaxConcurrent = managerMaxConcurrent
	manager.Inputs = in("task_summary", "description", "scratchpad", "transcript", "pending_question", "decisions",
		"notification_id", "notification_type", "notification_title", "task_id")

	verifier := session("verifier", "Orchestrator: PR Verifier", "", Prompt("verifier_system"), Prompt("verify_kickoff_template"))
	verifier.MCP = map[string]bool{"playwright": true}
	auditor := session("auditor", "Orchestrator: QA", RoleInteractiveMedium, Prompt("auditor_system"), Prompt("audit_kickoff_template"))
	auditor.MCP = map[string]bool{"playwright": true}
	prReview := session("pr_review", "PR Reviewer (read-only)", "", Prompt("pr_review_ro_system"), Prompt("pr_review_ro_kickoff_template"))
	prReview.CheckTemplate = Prompt("pr_review_ro_check_template")

	jiraUpdate := oneshot("jira_update", "Jira: update from task", RoleOneshotMedium, Prompt("jira_update_system"),
		Prompt("ire_per_task_template"), in("title", "status", "repos", "description", "prs", "slack", "transcript"), 2000, 60)
	jiraUpdate.Outputs = []OutputKey{
		{Key: "title", Optional: ptr(true)}, {Key: "description", Optional: ptr(true)}, {Key: "comment", Optional: ptr(true)},
	}
	triage := oneshot("pr_feedback_triage", "PR feedback triage", RoleOneshotMedium, Prompt("pr_triage_system"),
		Prompt("pr_triage_template"), append(in("pr_url"), req("feedback")...), 128, 20)
	triage.Outputs = []OutputKey{
		{Key: "actionable", Type: "boolean"},
		{Key: "reason", Type: "string", MaxLen: 120, Default: ptr("")},
	}

	return []Agent{
		judge,
		manager,
		session("discovery", "Orchestrator: PRD Planner", RoleInteractiveHard, Prompt("discovery_system"), Prompt("discovery_kickoff_template")),
		session("reviewer", "Orchestrator: PRD Reviewer", RoleInteractiveHard, Prompt("reviewer_system"), Prompt("review_kickoff_template")),
		session("designer", "Orchestrator: UI Designer", RoleInteractiveHard, Prompt("designer_system"), Prompt("design_kickoff_template")),
		session("planner", "Orchestrator: Team Lead", RoleInteractiveHard, Prompt("planner_system"), Prompt("plan_kickoff_template")),
		session("worker", "Orchestrator: Build Worker", "", "", Prompt("worker_kickoff_template")),
		session("pr_reviewer", "Orchestrator: PR Reviewer", "", Prompt("pr_reviewer_system"), Prompt("pr_review_kickoff_template")),
		verifier,
		auditor,
		session("keeper", "Orchestrator: Keeper", RoleInteractiveMedium, Prompt("keeper_system"), Prompt("keeper_kickoff_template")),
		session("researcher", "Researcher", "", Prompt("researcher_system"), ""),
		prReview,
		session("meeting", "Meeting copilot", RoleInteractiveMedium, Prompt("meeting_system"), Prompt("meeting_kickoff_template")),
		session("bbot", "BBot Chat", RoleInteractiveMedium, Prompt("bbot_system"), ""),
		bbotTriage,
		session("slack_reply", "Slack: reply agent", "", Prompt("slack_reply_system"), Prompt("slack_reply_kickoff_template")),
		session("email_reply", "Email: reply agent", "", Prompt("email_reply_system"), Prompt("email_reply_kickoff_template")),
		oneshot("slack_suggest", "Slack: suggest reply", RoleOneshotMedium, Prompt("slack_suggest_system"), "{slack_context}", req("slack_context"), 0, 120),
		oneshot("slack_title", "Slack: task title", RoleOneshotEasy, Prompt("slack_title_system"), "{slack_context}", req("slack_context"), 256, 30),
		oneshot("slack_link", "Slack: AI link task", RoleOneshotEasy, Prompt("slack_link_system"), Prompt("slack_link_template"), req("slack_conversation", "tasks"), 256, 60),
		oneshot("slack_actions", "Slack: action items", RoleOneshotMedium, Prompt("slack_actions_system"), Prompt("slack_actions_template"), req("kind", "slack_conversation", "repos"), 1024, 60),
		oneshot("gmail_actions", "Email: action items", RoleOneshotMedium, Prompt("gmail_actions_system"), Prompt("gmail_actions_template"), req("kind", "email_thread", "repos"), 1024, 60),
		oneshot("groomer", "Groomer: what to do next", RoleOneshotMedium, Prompt("groomer_system"), Prompt("groomer_template"), req("candidates", "count"), 2048, 90),
		oneshot("people_summary", "People: what everyone is working on", RoleOneshotMedium, Prompt("people_summary_system"), Prompt("people_summary_template"), req("people", "max_items", "today"), 8192, 240),
		oneshot("ire_per_task", "IRE: per-task summary", RoleOneshotMedium, Prompt("ire_per_task_system"), Prompt("ire_per_task_template"), in("title", "status", "repos", "description", "prs", "slack", "transcript"), 300, 30),
		oneshot("ire_synth", "IRE: synthesis", RoleOneshotMedium, Prompt("ire_synth_system"), "{summaries}", req("summaries"), 1500, 240),
		jiraUpdate,
		triage,
	}
}

// LockedFields are the builtin fields that back a hardcoded runtime contract (a JSON parse against the
// declared outputs, a passthrough template the route fills): ResolveAgents re-asserts them from code, so a
// stored override can't change them. Operational knobs (enabled, launcher, timeouts) stay editable.
var LockedFields = map[string][]string{
	"judge":              {"mode", "system_prompt", "user_template", "inputs", "outputs"},
	"slack_suggest":      {"mode", "user_template", "inputs", "outputs"},
	"slack_title":        {"mode", "user_template", "inputs", "outputs"},
	"ire_synth":          {"mode", "user_template", "inputs", "outputs"},
	"slack_link":         {"mode", "inputs", "outputs"},
	"slack_actions":      {"mode", "inputs", "outputs"},
	"gmail_actions":      {"mode", "inputs", "outputs"},
	"ire_per_task":       {"mode", "inputs", "outputs"},
	"jira_update":        {"mode", "inputs", "outputs"},
	"pr_feedback_triage": {"mode", "inputs", "outputs"},
}

// builtinAgentIDs is the set normalizeAgents keeps the `builtin` tag for.
var builtinAgentIDs = func() map[string]bool {
	m := map[string]bool{}
	for _, a := range BuiltinAgents() {
		m[a.Builtin] = true
	}
	return m
}()

func relock(dst *Agent, src Agent, field string) {
	switch field {
	case "mode":
		dst.Mode = src.Mode
	case "system_prompt":
		dst.SystemPrompt = src.SystemPrompt
	case "user_template":
		dst.UserTemplate = src.UserTemplate
	case "inputs":
		dst.Inputs = src.Inputs
	case "outputs":
		dst.Outputs = src.Outputs
	}
}

// mergeAgents layers stored overrides over the builtins, then appends user entries (lib/agents.ts
// mergeBuiltins with LOCKED_AGENT_FIELDS).
func mergeAgents(builtins, stored []Agent) []Agent {
	overrides := map[string]Agent{}
	for _, e := range stored {
		overrides[e.ID] = e // a Map built from the array: the last duplicate wins
	}
	out := make([]Agent, 0, len(builtins)+len(stored))
	seen := map[string]bool{}
	for _, b := range builtins {
		if o, ok := overrides[b.ID]; ok {
			o.Builtin = b.Builtin
			for _, f := range LockedFields[b.Builtin] {
				relock(&o, b, f)
			}
			// An EMPTY prompt field means "give me the default back" — else a save would freeze today's
			// prompt over every later code improvement. launcher_name is deliberately not here. An absent
			// user_template/kickoff_template is not "empty" (the TS check is typeof === "string").
			if strings.TrimSpace(o.SystemPrompt) == "" {
				o.SystemPrompt = b.SystemPrompt
			}
			if o.KickoffTemplate != "" && strings.TrimSpace(o.KickoffTemplate) == "" && b.KickoffTemplate != "" {
				o.KickoffTemplate = b.KickoffTemplate
			}
			if o.UserTemplate != "" && strings.TrimSpace(o.UserTemplate) == "" && b.UserTemplate != "" {
				o.UserTemplate = b.UserTemplate
			}
			out = append(out, o)
		} else {
			out = append(out, b)
		}
		seen[b.ID] = true
	}
	for _, e := range stored {
		if !seen[e.ID] {
			out = append(out, e)
			seen[e.ID] = true
		}
	}
	return out
}

// ResolveAgents is the effective agent list every runtime caller reads: builtins ← overrides (locked
// fields re-asserted, empty prompts restored), the kickoff self-heal, then the role→launcher funnel.
func ResolveAgents(s *Settings) []Agent {
	builtins := BuiltinAgents()
	byID := map[string]*Agent{}
	for i := range builtins {
		byID[builtins[i].ID] = &builtins[i]
	}
	merged := mergeAgents(builtins, s.Agents)
	for i, a := range merged {
		def := byID[a.ID]
		// A stored override saved before kickoff_template existed (or cleared to reset) re-seeds it.
		if a.Builtin != "" && def != nil && def.KickoffTemplate != "" && strings.TrimSpace(a.KickoffTemplate) == "" {
			a.KickoffTemplate = def.KickoffTemplate
		}
		merged[i] = withRoleLauncher(a, s.LauncherRoles, def)
	}
	return merged
}

// withRoleLauncher is THE funnel: it fills LauncherName from LauncherRole, so no consumer has to learn
// about roles. An explicit pin the user set wins (one that differs from the builtin's own); else the
// role's launcher; else "". A builtin's missing role self-heals to the code role. An unknown launcher
// name is left for the resolvers to degrade on.
func withRoleLauncher(a Agent, roles map[string]string, def *Agent) Agent {
	if a.LauncherRole == "" && def != nil {
		a.LauncherRole = def.LauncherRole
	}
	pinned := strings.TrimSpace(a.LauncherName)
	defPin := ""
	if def != nil {
		defPin = strings.TrimSpace(def.LauncherName)
	}
	if pinned != "" && (def == nil || pinned != defPin) {
		return a
	}
	if a.LauncherRole == "" {
		if pinned == "" {
			a.LauncherName = ""
		}
		return a
	}
	a.LauncherName = strings.TrimSpace(roles[string(a.LauncherRole)])
	return a
}

// AgentMcpIDs lists the MCP server ids checked in a session agent's restraints panel.
func AgentMcpIDs(a *Agent) []string {
	if a == nil {
		return nil
	}
	var ids []string
	for id, on := range a.MCP {
		if on {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids) // ponytail: TS keeps insertion order; callers treat it as a set
	return ids
}

func findBuiltin(agents []Agent, role string) *Agent {
	for i := range agents {
		if agents[i].Builtin == role {
			return &agents[i]
		}
	}
	return nil
}

// RoleAttachedMcpIDs: the MCP servers a live run's stage agent (agent_run.role names its builtin)
// attaches on top of the task's own, filtered to servers that exist in settings.mcp.
func RoleAttachedMcpIDs(role string, s *Settings) []string {
	if role == "" {
		return []string{}
	}
	out := []string{}
	for _, id := range AgentMcpIDs(findBuiltin(ResolveAgents(s), role)) {
		for _, srv := range s.MCP.Servers {
			if srv.ID == id {
				out = append(out, id)
				break
			}
		}
	}
	return out
}

// RolePinnedLauncher is the raw launcher name a stage-agent role resolves to, "" when it follows the task.
func RolePinnedLauncher(role string, s *Settings) string {
	if role == "" {
		return ""
	}
	if a := findBuiltin(ResolveAgents(s), role); a != nil {
		return strings.TrimSpace(a.LauncherName)
	}
	return ""
}

// JudgeLauncherName is the launcher the resolved Judge runs as ("" → default launcher).
func JudgeLauncherName(s *Settings) string {
	if a := findBuiltin(ResolveAgents(s), "judge"); a != nil {
		return a.LauncherName
	}
	return ""
}
