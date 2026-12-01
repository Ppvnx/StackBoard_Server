package agents

import (
	"bytes"
	"encoding/json"
	"log"
	"slices"
	"strconv"
	"strings"
)

// StoredFromDisk is the agents/flows half of the settings loader (lib/settings.ts getSettings): normalise
// settings.agents and settings.flows (falling back to the legacy `triggers` key), fold in the one-time
// legacy migrations for ids the user has not overridden, then apply the read-time prompt rewrites. parsed
// is the raw settings.json object. The rewrites are applied on read only — nothing is written back for
// their sake.
func StoredFromDisk(parsed map[string]any) ([]Agent, []Flow) {
	agents := NormalizeAgents(parsed["agents"])
	rawFlows := parsed["flows"]
	if rawFlows == nil {
		rawFlows = parsed["triggers"]
	}
	flows := NormalizeFlows(rawFlows)

	haveAgent := map[string]bool{}
	for _, a := range agents {
		haveAgent[a.ID] = true
	}
	addAgents := func(list []Agent) {
		for _, a := range list {
			if !haveAgent[a.ID] {
				agents = append(agents, a)
				haveAgent[a.ID] = true
			}
		}
	}
	legacyAgents, legacyFlows := LegacyMigrationOverrides(parsed)
	addAgents(legacyAgents)
	haveFlow := map[string]bool{}
	for _, f := range flows {
		haveFlow[f.ID] = true
	}
	for _, f := range legacyFlows {
		if !haveFlow[f.ID] {
			flows = append(flows, f)
		}
	}
	addAgents(FeatureLauncherOverrides(parsed))

	for i := range agents {
		agents[i].SystemPrompt = MigratePrPromptText(agents[i].SystemPrompt)
		// Auto Research and its finish_research_round tool are gone: blank a persisted researcher prompt
		// that still names it, which resolution reads as "give me the builtin back".
		if agents[i].ID == "researcher" {
			if strings.Contains(agents[i].SystemPrompt, "finish_research_round") {
				agents[i].SystemPrompt = ""
			}
			if strings.Contains(agents[i].KickoffTemplate, "finish_research_round") {
				// ponytail: TS keeps an explicit "" here, Go drops the key; both resolve the same.
				agents[i].KickoffTemplate = ""
			}
		}
	}
	return agents, flows
}

// prPromptRewrites rewrite the `gh pr` WRITE commands inside a persisted agent prompt to name the `pr` MCP
// tool (lib/pr_prompt_migration.mjs). Order matters: the most specific spelling first. Targeted, so every
// other word a user wrote stays; idempotent, since no replacement contains a pattern.
var prPromptRewrites = [][2]string{
	{"write the comment to a file and pass `gh pr review --comment --body-file <file>`; do NOT use `--body \"$(cat <<'EOF' … )\"` (a `$(…)` command substitution trips Claude Code's injection guard and silently stalls this unattended session)",
		"call `pr(action: \"comment\", body: \"…\")` (the body is a plain string argument, so there is no shell quoting to get wrong)"},
	{"When you open a PR, write its body to a file and pass `gh pr create --body-file <file>`; do NOT use `--body \"$(cat <<'EOF' … )\"` (a `$(…)` command substitution trips Claude Code's injection guard and silently stalls this unattended session). Same for `gh pr comment` / `gh pr review` — use `--body-file`",
		"Open a PR with `pr(action: \"create\", title: \"…\", body: \"…\")` and comment with `pr(action: \"comment\", body: \"…\")` (the body is a plain string argument, so there is no shell quoting to get wrong)"},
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

// MigratePrPromptText rewrites the `gh pr` write-command references in text. Reads (`gh pr view`, `diff`,
// `checks`, `list`) are untouched.
func MigratePrPromptText(text string) string {
	for _, r := range prPromptRewrites {
		text = strings.ReplaceAll(text, r[0], r[1])
	}
	return text
}

// sameJSON is the migrations' orNull test: an override only when it differs from the builtin.
func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

func find[T any](list []T, id func(T) string, want string) T {
	for _, v := range list {
		if id(v) == want {
			return v
		}
	}
	panic("agents: no builtin " + want)
}

func agentByID(id string) Agent {
	return find(BuiltinAgents(), func(a Agent) string { return a.ID }, id)
}
func flowByID(id string) Flow { return find(BuiltinFlows(), func(f Flow) string { return f.ID }, id) }

func obj(v any) map[string]any {
	if m, ok := object(v); ok {
		return m
	}
	return map[string]any{}
}

// allowlistFrom translates an old {enabled, repo_defaults} pair into a flow allowlist. "On except repo Z"
// can't be an allowlist, so it widens to all repos (lossy).
func allowlistFrom(enabled bool, repoDefaults map[string]bool) (on bool, repoIDs []float64, lossy bool) {
	keys := make([]string, 0, len(repoDefaults))
	for k := range repoDefaults {
		keys = append(keys, k)
	}
	// Object.entries order: array-index keys ascending, then the rest (insertion order, unknowable here).
	slices.SortFunc(keys, func(a, b string) int {
		ai, aerr := strconv.ParseUint(a, 10, 32)
		bi, berr := strconv.ParseUint(b, 10, 32)
		switch {
		case aerr == nil && berr == nil:
			return int(ai) - int(bi)
		case aerr == nil:
			return -1
		case berr == nil:
			return 1
		}
		return strings.Compare(a, b)
	})
	var trueRepos []float64
	for _, k := range keys {
		if n := jsNumber(k); repoDefaults[k] && finite(n) {
			trueRepos = append(trueRepos, n)
		}
		if !repoDefaults[k] {
			lossy = true
		}
	}
	if !enabled {
		if len(trueRepos) > 0 {
			return true, trueRepos, false
		}
		return false, nil, false
	}
	return true, nil, lossy
}

// LegacyMigrationOverrides turns the old settings.judge / settings.auto_start.* sections into
// full-object overrides keyed onto the code builtins (only those that DIFFER from the builtin). Reads the
// raw parsed JSON; a no-op once those keys are gone from disk.
func LegacyMigrationOverrides(parsed map[string]any) ([]Agent, []Flow) {
	if !truthy(field(parsed, "judge")) && !truthy(field(parsed, "auto_start")) {
		return nil, nil
	}
	rawJudge, rawAuto := obj(parsed["judge"]), obj(parsed["auto_start"])
	rawRule := func(k string) map[string]any { return obj(rawAuto[k]) }
	rawManager := rawRule("manager")
	var agents []Agent
	var flows []Flow

	jEnabled := boolOr(rawJudge["enabled"], true)
	jLauncher := strings.TrimSpace(str(rawJudge["launcher_name"], ""))
	if jLauncher == "" {
		jLauncher = judgeDefaultLauncher
	}
	judge := agentByID("judge")
	jo := judge
	jo.Enabled, jo.LauncherName, jo.TimeoutSec = jEnabled, jLauncher, clampInt(field(rawJudge, "timeout_sec"), judgeDefaultTimeout, 5, 300)
	if !sameJSON(jo, judge) {
		agents = append(agents, jo)
	}

	mEnabled := boolOr(rawManager["enabled"], true)
	manager := agentByID("manager")
	mo := manager
	mo.Enabled = mEnabled
	mo.LauncherName = str(rawManager["launcher_name"], managerDefaultLauncher)
	mo.MaxConcurrent = clampInt(field(rawManager, "max_concurrent"), managerMaxConcurrent, 1, 10)
	mo.SystemPrompt = strings.ReplaceAll(str(rawManager["prompt_template"], Prompt("manager_system")), "{context}", Prompt("manager_context_sections"))
	if !sameJSON(mo, manager) {
		agents = append(agents, mo)
	}

	// session_stop: the Judge's enabled + repo allowlist on the builtin chain.
	jOn, jRepos, jLossy := allowlistFrom(jEnabled, boolRecord(rawJudge["repo_defaults"]))
	if jLossy {
		log.Print("[migration] session_stop: Judge 'on except some repos' can't be an allowlist — widened to all repos (Hard Case A).")
	}
	mTypes := managerNotificationTypes
	if arr, ok := rawManager["notification_types"].([]any); ok {
		mTypes = stringsOf(arr)
	}
	managerHandlesStops := mEnabled && (slices.Contains(mTypes, "session_ready") || slices.Contains(mTypes, "session_stopped"))
	ss := flowByID("session_stop")
	sso := flowByID("session_stop")
	sso.Enabled = jOn
	if jRepos != nil {
		sso.Conditions = &Conditions{RepoIDs: jRepos}
	}
	if !sameJSON(sso, ss) {
		flows = append(flows, sso)
	}

	mOn, mRepos, mLossy := allowlistFrom(mEnabled, boolRecord(rawManager["repo_defaults"]))
	if mLossy {
		log.Print("[migration] manager_notifications: Manager 'on except some repos' can't be an allowlist — widened to all repos (Hard Case A).")
	}
	mNotify := boolOr(rawManager["notification"], false)
	caps := map[string]any{
		"transcript_tail_chars": float64(clampInt(field(rawManager, "transcript_tail_chars"), managerTailChars, 500, 100000)),
		"description_max_chars": float64(clampInt(field(rawManager, "description_max_chars"), managerDescChars, 200, 100000)),
		"scratchpad_max_chars":  float64(clampInt(field(rawManager, "scratchpad_max_chars"), managerScratchChars, 200, 100000)),
	}
	managerKnobs := func(steps []Step) []Step {
		for i := range steps {
			switch steps[i].ID {
			case "context":
				steps[i].Config = caps
			case "manager":
				steps[i].Notification = ptr(mNotify)
			}
		}
		return steps
	}
	mn := flowByID("manager_notifications")
	mno := flowByID("manager_notifications")
	mno.Enabled = mOn
	mno.Conditions = &Conditions{NotificationTypes: append([]string{}, mTypes...), RepoIDs: mRepos}
	mno.Steps = managerKnobs(mno.Steps)
	if !sameJSON(mno, mn) {
		flows = append(flows, mno)
	}

	msh := flowByID("manager_session_handoff")
	msho := flowByID("manager_session_handoff")
	msho.Enabled = managerHandlesStops
	if mRepos != nil {
		msho.Conditions = &Conditions{RepoIDs: mRepos}
	}
	msho.Steps = managerKnobs(msho.Steps)
	if !sameJSON(msho, msh) {
		flows = append(flows, msho)
	}

	// The rule flows. Their prompt is step[0]'s `prompt` mapping, the wake knobs its config. For pr_review
	// step[0] is the triage step now, so the rebuilt single step is a triage-shaped wake: a TS quirk the
	// pr_review self-heal in NormalizeFlows repairs on the next read, kept for conformance.
	ruleOverride := func(id string, extra *Conditions) {
		b := flowByID(id)
		raw := rawRule(id)
		base := b.Steps[0]
		baseTpl := strings.TrimPrefix(base.Mapping["prompt"], "template:")
		step := base
		step.Mapping = map[string]string{"task_id": "event.task_id", "prompt": "template:" + str(raw["prompt_template"], baseTpl)}
		cfgBool := func(k string) bool { v, _ := base.Config[k].(bool); return v }
		step.Config = map[string]any{
			"inject_only":      boolOr(raw["inject_only"], cfgBool("inject_only")),
			"auto_restart_pty": boolOr(raw["auto_restart_pty"], cfgBool("auto_restart_pty")),
			"notification":     boolOr(raw["notification"], cfgBool("notification")),
		}
		o := flowByID(id)
		o.Enabled = boolOr(raw["enabled"], b.Enabled)
		if extra != nil {
			o.Conditions = extra
		}
		o.Steps = []Step{step}
		if !sameJSON(o, b) {
			flows = append(flows, o)
		}
	}
	ruleOverride("ci_failure", nil)
	ruleOverride("pr_review", &Conditions{
		MinBodyChars: ptr(clampInt(field(rawRule("pr_review"), "min_body_chars"), prReviewMinBodyChars, 0, 100000)),
		BotAllowlist: append([]string{}, PRReviewBotAllowlist...),
	})
	ruleOverride("branch_conflicts", nil)
	return agents, flows
}

// FeatureLauncherOverrides turns the old flat settings.slack.* launcher/timeout/link fields and the
// settings.ire slice into overrides on the feature-launcher builtins (only those that differ).
func FeatureLauncherOverrides(parsed map[string]any) []Agent {
	if !truthy(field(parsed, "slack")) && !truthy(field(parsed, "ire")) {
		return nil
	}
	rawSlack, rawIre := obj(parsed["slack"]), obj(parsed["ire"])
	istr := func(v any) string { return strings.TrimSpace(str(v, "")) }
	promptOr := func(v any, fb string) string {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
		return fb
	}
	firstOf := func(vs ...string) string {
		for _, v := range vs {
			if v != "" {
				return v
			}
		}
		return ""
	}
	var out []Agent
	add := func(b, o Agent) {
		if !sameJSON(o, b) {
			out = append(out, o)
		}
	}

	suggest := agentByID("slack_suggest")
	o := suggest
	o.LauncherName = str(rawSlack["suggest_launcher_name"], suggest.LauncherName)
	o.TimeoutSec = clampInt(field(rawSlack, "suggest_timeout_sec"), suggest.TimeoutSec, 5, 600)
	add(suggest, o)

	title := agentByID("slack_title")
	o = title
	o.LauncherName = str(rawSlack["title_launcher_name"], title.LauncherName)
	o.TimeoutSec = clampInt(field(rawSlack, "title_timeout_sec"), title.TimeoutSec, 5, 300)
	add(title, o)

	link := agentByID("slack_link")
	o = link
	o.LauncherName = str(rawSlack["link_launcher_name"], link.LauncherName)
	o.TimeoutSec = clampInt(field(rawSlack, "link_timeout_sec"), link.TimeoutSec, 5, 300)
	o.UserTemplate = str(rawSlack["link_prompt_template"], link.UserTemplate)
	add(link, o)

	legacyLauncher := istr(rawIre["launcher_name"])
	perTask := agentByID("ire_per_task")
	o = perTask
	o.LauncherName = firstOf(istr(rawIre["per_task_launcher_name"]), legacyLauncher, perTask.LauncherName)
	o.SystemPrompt = promptOr(rawIre["per_task_prompt"], perTask.SystemPrompt)
	o.UserTemplate = promptOr(rawIre["per_task_template"], perTask.UserTemplate)
	add(perTask, o)

	synth := agentByID("ire_synth")
	o = synth
	o.LauncherName = firstOf(istr(rawIre["synth_launcher_name"]), legacyLauncher, synth.LauncherName)
	o.SystemPrompt = promptOr(rawIre["synth_prompt"], synth.SystemPrompt)
	add(synth, o)
	return out
}
