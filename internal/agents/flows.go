package agents

// StepRef is a flow step's node: run a named agent, run a builtin action, or emit an event.
type StepRef struct {
	Kind     string `json:"kind"` // agent | action | event
	AgentID  string `json:"agentId,omitempty"`
	ActionID string `json:"actionId,omitempty"`
	Event    string `json:"event,omitempty"`
}

// Gate is the conditional edge into a step: run it only if the PREVIOUS step's output has Key (truthy),
// or equals Equals, or is anything but NotEquals — a missing key included (the fail-OPEN form).
type Gate struct {
	Key       string  `json:"key"`
	Equals    *string `json:"equals,omitempty"`
	NotEquals *string `json:"not_equals,omitempty"`
}

// Step is one node of a flow. Mapping wires a node's inputs to `event.<field>`, `<stepId>.<key>`,
// `literal:<text>` or `template:<text>`; Config carries string|number(float64)|bool knobs.
type Step struct {
	Ref            StepRef           `json:"ref"`
	ID             string            `json:"id,omitempty"`
	Gate           *Gate             `json:"gate,omitempty"`
	Optional       bool              `json:"optional,omitempty"`
	SkipIfDisabled bool              `json:"skip_if_disabled,omitempty"`
	Mapping        map[string]string `json:"mapping,omitempty"`
	Config         map[string]any    `json:"config,omitempty"`
	InjectOnly     *bool             `json:"inject_only,omitempty"`
	AutoRestartPty *bool             `json:"auto_restart_pty,omitempty"`
	Notification   *bool             `json:"notification,omitempty"`
}

// Conditions filter which entry events a flow fires on. A nil slice is absent; an empty one is present.
type Conditions struct {
	NotificationTypes []string  `json:"notificationTypes,omitzero"`
	RepoIDs           []float64 `json:"repoIds,omitzero"` // JSON numbers, kept as read
	MinBodyChars      *int      `json:"minBodyChars,omitempty"`
	BotAllowlist      []string  `json:"botAllowlist,omitzero"`
	SlackChannel      string    `json:"slackChannel,omitempty"`
	TextRegex         string    `json:"textRegex,omitempty"`
	Cadence           string    `json:"cadence,omitempty"`
}

// Flow is an entry event + an ordered chain of steps (length ≥ 1).
type Flow struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Enabled    bool        `json:"enabled"`
	Event      string      `json:"event"`
	Conditions *Conditions `json:"conditions,omitempty"`
	Steps      []Step      `json:"steps"`
	Builtin    string      `json:"builtin,omitempty"`
}

// EventField is a typed field an event carries (`event.<key>` in a mapping, `{key}` in a prompt).
type EventField struct {
	Key   string `json:"key"`
	Label string `json:"label,omitempty"`
}

// FlowEventMeta describes one entry event a flow may bind to.
type FlowEventMeta struct {
	Event       string       `json:"event"`
	Label       string       `json:"label"`
	Description string       `json:"description"`
	Fields      []EventField `json:"fields"`
	PreGated    bool         `json:"preGated"`
}

func ef(keys ...string) []EventField {
	out := make([]EventField, len(keys))
	for i, k := range keys {
		out[i] = EventField{Key: k}
	}
	return out
}

// FlowEvents is the curated set of entry events, in UI order.
var FlowEvents = []FlowEventMeta{
	{"session.stopped", "Session stopped", "An agent's turn ended on an in-progress task. Drives the Judge → Manager chain.",
		ef("task_id", "transcript_path", "remote_host", "cwd", "launcher", "manager_enabled", "has_live_background_task", "notification_id", "notification_type", "notification_title"), true},
	{"pr.merged", "PR merged", "A tracked PR transitioned to MERGED.", ef("task_id", "pr_url", "pr_title"), false},
	{"ci.failed_on_pr", "CI failed", "A task's PR has failing CI checks and the agent is idle.", ef("task_id", "run_url", "workflow_name", "pr_url", "jira_key"), true},
	{"pr.review_received", "PR review received", "A reviewer left actionable feedback on a task's PR.", ef("task_id", "pr_url", "jira_key", "reviewers", "feedback"), true},
	{"pr.merge_blocked", "PR merge blocked", "A task's PR can't merge (conflicts or behind base).", ef("task_id", "pr_url", "jira_key", "reason"), true},
	{"notification.created", "Notification created", "Any notification hub row was written (filter with conditions).", ef("notification_id", "notification_type", "notification_title", "task_id"), false},
	{"judge.manager_resolvable", "Judge → Manager handoff", "The Judge classified a session stop as something the Manager could resolve. Emitted by the session-stop chain (lib/flows) in place of waking the Manager inline.",
		ef("task_id", "notification_id", "notification_type", "notification_title"), true},
	{"slack.message", "Slack message", "A message (or thread reply) landed in the channel this flow watches and matched its regex. Polled on builtin:slack-activity — one fetch per channel, whatever the flow count — so trigger latency is that job's cadence, never a webhook.",
		ef("channel", "message", "thread", "permalink", "author", "ts"), false},
	{"schedule.fired", "On a schedule", "This flow's own cadence came due (swept every minute by builtin:flow-schedules). Carries no context but the fire time — the steps supply their own.",
		ef("cadence", "fired_at"), false},
	{"slack.conversation_seen", "Slack conversation seen", "The activity feed finished pulling a conversation with messages this pass has not asked about. Polled on builtin:slack-activity, once per conversation — the job owns the per-row watermark (slack_activity.proposed_ts), so a flow that fails here is simply re-asked next pass.",
		ef("kind", "slack_conversation", "repos", "conversation_id"), true},
	{"gmail.thread_seen", "Email thread seen", "A mail thread moved and has messages this pass has not asked about. Polled on builtin:gmail-fetch, once per thread — the Slack one's twin, down to the watermark (gmail_thread.proposed_ts).",
		ef("kind", "email_thread", "repos", "thread_id"), true},
	{"priority.plate_changed", "Priority plate changed", "The Focus queue's candidate set changed — a new ref, signal or score, not an age. Polled on builtin:groom, which skips the fire entirely when the plate hashes to what it last ranked, so this never costs a call on a quiet board.",
		ef("candidates", "count"), true},
	{"people.activity_changed", "People's activity changed", "What the board holds about somebody's recent work changed. Polled on builtin:people-summary: once per person on the People page's one-at-a-time list, once for everybody else together, and skipped wherever the input hashes to what was last summarised.",
		ef("people", "max_items", "today"), true},
	{"meet.joined", "Meeting joined", "A Google Meet call was joined and has no copilot yet. Fired once per call by the caption source (lib/meet); the room's task is reused across its meetings, so a rejoin resumes last time's session rather than starting a second one.",
		ef("code"), true},
}

var eventSet = func() map[string]bool {
	m := map[string]bool{}
	for _, e := range FlowEvents {
		m[e.Event] = true
	}
	return m
}()

// ActionConfigField is a configurable knob on an action step.
type ActionConfigField struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	Type    string `json:"type"` // number | string | boolean
	Min     int    `json:"min,omitempty"`
	Max     int    `json:"max,omitempty"`
	Default any    `json:"default,omitempty"`
}

// ActionDef is a builtin action: declared inputs/outputs like an agent, but a bespoke server-side body.
type ActionDef struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	Description string              `json:"description"`
	Inputs      []IoKey             `json:"inputs"`
	Outputs     []OutputKey         `json:"outputs"`
	Config      []ActionConfigField `json:"config,omitempty"`
}

func outs(typ string, keys ...string) []OutputKey {
	out := make([]OutputKey, len(keys))
	for i, k := range keys {
		out[i] = OutputKey{Key: k, Type: typ}
	}
	return out
}

func boolKnob(key, label string, def bool) ActionConfigField {
	return ActionConfigField{Key: key, Label: label, Type: "boolean", Default: def}
}

// BuiltinActions is the action catalog (code-defined; a step's config supplies per-use knobs).
var BuiltinActions = []ActionDef{
	{ID: "wake_task", Name: "Wake a task", Description: "Wake the task's session and inject a prompt (the Auto-Start wake flow).",
		Inputs: append(req("task_id", "prompt"), in("reason")...), Outputs: outs("boolean", "ok"),
		Config: []ActionConfigField{
			boolKnob("inject_only", "Inject only (don't submit)", true),
			boolKnob("auto_restart_pty", "Auto-restart PTY if parked", false),
			boolKnob("notification", "Notify on wake", true),
		}},
	{ID: "extract_transcript", Name: "Extract transcript exchange", Description: "Locate the session's transcript and pull the last user/assistant exchange.",
		Inputs: in("cwd", "launcher", "transcript_path", "remote_host"),
		Outputs: []OutputKey{{Key: "transcript_user", Type: "string"}, {Key: "transcript_assistant", Type: "string"},
			{Key: "transcript_found", Type: "boolean"}, {Key: "transcript_error", Type: "string"}}},
	{ID: "judge_inputs", Name: "Derive Judge prompt inputs", Description: "Compute the Judge's conditional prompt fragments from the stop's flags: the Manager addendum (only when assessing the Manager) and the in_testing constraint (only when in_testing isn't a valid verdict). Feeds the Judge agent's {manager_addendum} / {testing_constraint} inputs.",
		Inputs: in("manager_enabled", "has_live_background_task"), Outputs: outs("string", "manager_addendum", "testing_constraint")},
	{ID: "build_task_context", Name: "Build task context", Description: "Pre-render a task's summary, description, scratchpad, transcript tail, pending question, and recent decisions for an agent prompt.",
		Inputs:  append(req("task_id"), in("notification_id", "notification_type", "notification_title")...),
		Outputs: outs("string", "task_summary", "description", "scratchpad", "transcript", "pending_question", "decisions"),
		Config: []ActionConfigField{
			{Key: "transcript_tail_chars", Label: "Transcript tail (chars)", Type: "number", Min: 500, Max: 100000, Default: managerTailChars},
			{Key: "description_max_chars", Label: "Description head (chars)", Type: "number", Min: 200, Max: 100000, Default: managerDescChars},
			{Key: "scratchpad_max_chars", Label: "Scratchpad head (chars)", Type: "number", Min: 200, Max: 100000, Default: managerScratchChars},
		}},
	{ID: "resolve_lane", Name: "Resolve lane (record verdict + move task)", Description: "Apply the lane the Judge picked — with the open-PR override and in_testing backstop — then record the verdict, move the task, and report whether the stop is Manager-resolvable.",
		Inputs:  append(req("task_id", "column"), in("reason", "fallback_reason", "has_live_background_task", "manager_can_resolve", "manager_enabled")...),
		Outputs: []OutputKey{{Key: "final_column", Type: "string"}, {Key: "hands_to_manager", Type: "boolean"}}},
	{ID: "start_task", Name: "Start a task (new card + session)", Description: "Create a board card, attach the configured repos, provision its worktrees, move it to In Progress and launch a session agent on it with the mapped prompt — optionally under a `/goal` that keeps the session working until it is met. The card is an ORDINARY board card from the first second: its PRs, its column moves and its stops ride the normal lifecycle.",
		Inputs: append(req("title"), in("prompt", "goal")...), Outputs: outs("string", "task_id", "run_id"),
		Config: []ActionConfigField{
			{Key: "agent_id", Label: "Session agent", Type: "string", Default: "researcher"},
			// ponytail: a comma-separated id list, not a repo picker — give it a real field type if a second
			// multi-value knob shows up.
			{Key: "repo_ids", Label: "Repo ids (comma-separated, primary first)", Type: "string", Default: ""},
			{Key: "jira_key", Label: "Run on this Jira key's card", Type: "string", Default: ""},
		}},
	{ID: "start_meeting_copilot", Name: "Start the meeting copilot", Description: "Spawn (or resume) the copilot for the room this flow fired on — the read-only reviewer's shape minus its worktree: a task in the chosen repo's ROOT, reused across the room's meetings, with last time's compacted session resumed. An action rather than an agent step because the session is the ROOM's and lives for the call, which the Manager pool cannot express.",
		Inputs: req("code"), Outputs: outs("boolean", "started")},
}

func wakeStep(prompt string, injectOnly, autoRestart, notify bool) Step {
	return Step{Ref: StepRef{Kind: "action", ActionID: "wake_task"},
		Mapping: map[string]string{"task_id": "event.task_id", "prompt": "template:" + prompt},
		Config:  map[string]any{"inject_only": injectOnly, "auto_restart_pty": autoRestart, "notification": notify}}
}

func managerSteps() []Step {
	return []Step{
		{ID: "context", Ref: StepRef{Kind: "action", ActionID: "build_task_context"},
			Mapping: map[string]string{"task_id": "event.task_id", "notification_id": "event.notification_id",
				"notification_type": "event.notification_type", "notification_title": "event.notification_title"},
			Config: map[string]any{"transcript_tail_chars": float64(managerTailChars),
				"description_max_chars": float64(managerDescChars), "scratchpad_max_chars": float64(managerScratchChars)}},
		{ID: "manager", Ref: StepRef{Kind: "agent", AgentID: "manager"},
			Mapping: map[string]string{"task_summary": "context.task_summary", "description": "context.description",
				"scratchpad": "context.scratchpad", "transcript": "context.transcript", "pending_question": "context.pending_question",
				"decisions": "context.decisions", "notification_id": "event.notification_id", "notification_type": "event.notification_type",
				"notification_title": "event.notification_title", "task_id": "event.task_id"},
			Notification: ptr(false)},
	}
}

func agentStep(id, agentID string, mapping map[string]string) Step {
	return Step{ID: id, Ref: StepRef{Kind: "agent", AgentID: agentID}, Mapping: mapping}
}

// The three Auto-Start rule prompts (lib/agents.ts *_DEFAULTS.prompt_template).
const (
	ciFailurePrompt       = "CI failed on {pr_url} — please fix it."
	prReviewPrompt        = "New review feedback on {pr_url} from {reviewers} — read the comments and address them. Fix change requests in code; reply only where a reply is needed. Ask me if anything's ambiguous — don't guess."
	branchConflictsPrompt = "{pr_url} can't merge: {reason}.\nRebase onto the base branch and resolve any conflicts, then push. If a conflict resolution is ambiguous, ask me — don't guess."
)

// BuiltinFlows returns the code-seeded flows, fresh on every call. session_stop is dispatched off the
// bus by the Stop hook; the Auto-Start rules are wake_task flows; pr_review runs its noise filter as a
// fail-OPEN first step.
func BuiltinFlows() []Flow {
	return []Flow{
		{ID: "session_stop", Name: "Session stop → Judge", Enabled: true, Event: "session.stopped", Builtin: "session_stop", Steps: []Step{
			{ID: "derive", Ref: StepRef{Kind: "action", ActionID: "judge_inputs"},
				Mapping: map[string]string{"manager_enabled": "event.manager_enabled", "has_live_background_task": "event.has_live_background_task"}},
			{ID: "extract", Ref: StepRef{Kind: "action", ActionID: "extract_transcript"},
				Mapping: map[string]string{"cwd": "event.cwd", "launcher": "event.launcher", "transcript_path": "event.transcript_path", "remote_host": "event.remote_host"}},
			{ID: "judge", Ref: StepRef{Kind: "agent", AgentID: "judge"}, Gate: &Gate{Key: "transcript_found", Equals: ptr("true")}, Optional: true,
				Mapping: map[string]string{"transcript_user": "extract.transcript_user", "transcript_assistant": "extract.transcript_assistant",
					"manager_addendum": "derive.manager_addendum", "testing_constraint": "derive.testing_constraint"}},
			{ID: "lane", Ref: StepRef{Kind: "action", ActionID: "resolve_lane"},
				Mapping: map[string]string{"task_id": "event.task_id", "column": "judge.column", "reason": "judge.reason",
					"fallback_reason": "extract.transcript_error", "has_live_background_task": "event.has_live_background_task",
					"manager_can_resolve": "judge.manager_can_resolve", "manager_enabled": "event.manager_enabled"}},
			{ID: "handoff", Ref: StepRef{Kind: "event", Event: "judge.manager_resolvable"}, Gate: &Gate{Key: "hands_to_manager", Equals: ptr("true")},
				Mapping: map[string]string{"task_id": "event.task_id", "notification_id": "event.notification_id",
					"notification_type": "event.notification_type", "notification_title": "event.notification_title"}},
		}},
		{ID: "manager_notifications", Name: "Manager notifications → triage", Enabled: true, Event: "notification.created",
			Conditions: &Conditions{NotificationTypes: append([]string{}, managerNotificationTypes...)},
			Steps:      managerSteps(), Builtin: "manager_notifications"},
		{ID: "manager_session_handoff", Name: "Manager session handoff → triage", Enabled: true, Event: "judge.manager_resolvable",
			Steps: managerSteps(), Builtin: "manager_session_handoff"},
		{ID: "ci_failure", Name: "CI failure", Enabled: true, Event: "ci.failed_on_pr",
			Steps: []Step{wakeStep(ciFailurePrompt, false, true, false)}, Builtin: "ci_failure"},
		{ID: "pr_review", Name: "PR review", Enabled: true, Event: "pr.review_received",
			Conditions: &Conditions{MinBodyChars: ptr(prReviewMinBodyChars), BotAllowlist: append([]string{}, PRReviewBotAllowlist...)},
			Steps: []Step{
				{ID: "triage", Ref: StepRef{Kind: "agent", AgentID: "pr_feedback_triage"},
					Mapping: map[string]string{"pr_url": "event.pr_url", "feedback": "event.feedback"}, Optional: true, SkipIfDisabled: true},
				func() Step {
					s := wakeStep(prReviewPrompt, false, true, false)
					s.ID, s.Gate = "wake", &Gate{Key: "actionable", NotEquals: ptr("false")}
					return s
				}(),
			}, Builtin: "pr_review"},
		{ID: "branch_conflicts", Name: "Branch conflicts", Enabled: true, Event: "pr.merge_blocked",
			Steps: []Step{wakeStep(branchConflictsPrompt, false, true, false)}, Builtin: "branch_conflicts"},
		{ID: "slack_actions", Name: "Slack: action items", Enabled: true, Event: "slack.conversation_seen", Builtin: "slack_actions",
			Steps: []Step{agentStep("propose", "slack_actions", map[string]string{"kind": "event.kind", "slack_conversation": "event.slack_conversation", "repos": "event.repos"})}},
		{ID: "gmail_actions", Name: "Email: action items", Enabled: true, Event: "gmail.thread_seen", Builtin: "gmail_actions",
			Steps: []Step{agentStep("propose", "gmail_actions", map[string]string{"kind": "event.kind", "email_thread": "event.email_thread", "repos": "event.repos"})}},
		{ID: "groom", Name: "Groomer: what to do next", Enabled: true, Event: "priority.plate_changed", Builtin: "groom",
			Steps: []Step{agentStep("rank", "groomer", map[string]string{"candidates": "event.candidates", "count": "event.count"})}},
		{ID: "people_summary", Name: "People: what everyone is working on", Enabled: true, Event: "people.activity_changed", Builtin: "people_summary",
			Steps: []Step{agentStep("summarise", "people_summary", map[string]string{"people": "event.people", "max_items": "event.max_items", "today": "event.today"})}},
		{ID: "meeting_copilot", Name: "Meeting copilot", Enabled: true, Event: "meet.joined", Builtin: "meeting_copilot",
			Steps: []Step{{ID: "start", Ref: StepRef{Kind: "action", ActionID: "start_meeting_copilot"}, Mapping: map[string]string{"code": "event.code"}}}},
	}
}

// ResolveFlows is the effective flow list: builtins ← full-object overrides (builtin tag re-asserted),
// then user flows.
func ResolveFlows(s *Settings) []Flow {
	builtins := BuiltinFlows()
	overrides := map[string]Flow{}
	for _, f := range s.Flows {
		overrides[f.ID] = f
	}
	out := make([]Flow, 0, len(builtins)+len(s.Flows))
	seen := map[string]bool{}
	for _, b := range builtins {
		if o, ok := overrides[b.ID]; ok {
			o.Builtin = b.Builtin
			out = append(out, o)
		} else {
			out = append(out, b)
		}
		seen[b.ID] = true
	}
	for _, f := range s.Flows {
		if !seen[f.ID] {
			out = append(out, f)
			seen[f.ID] = true
		}
	}
	return out
}
