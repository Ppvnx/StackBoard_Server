// Package hooks is how the host hears from a coding-agent session (lib/hooks.ts, the agent-hooks
// route, hooks/post-hook.mjs): the per-session `--settings` files every Claude surface is spawned
// with, the HOOKS registry behind GET /api/v2/hooks, POST /api/agent-hooks/{event} — the board's
// state machine — and `stackboard hook post`, the PreToolUse report that fails CLOSED on a PR write.
package hooks

import (
	"embed"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The committed hook files, shipped verbatim (hooks/*.json in the TypeScript tree). Every curl command
// in them is byte-identical to TS's: Codex trust digests and the platform pins depend on it.
//
//go:embed files/*.json
var files embed.FS

// The three committed files, by family.
const (
	FamilyTask = "settings"
	FamilyChat = "chat-settings"
	FamilyAux  = "aux-settings"
)

// Base is a committed file's bytes.
func Base(family string) []byte {
	b, _ := files.ReadFile("files/" + family + ".json")
	return b
}

// Meta is one toggleable entry of Settings → Hooks. (Event, Matcher, CommandIncludes) locate it in
// hooks/settings.json — for display, and for the spawn-time filter when it is disabled.
type Meta struct {
	ID              string `json:"id"`
	Event           string `json:"event"`
	Matcher         string `json:"matcher,omitempty"`
	CommandIncludes string `json:"-"`
	Label           string `json:"label"`
	Description     string `json:"description"`
	Essential       bool   `json:"essential"`
	Breaks          string `json:"breaks,omitempty"`
}

// Registry is lib/hooks.ts HOOKS, in its order: the one source for the Hooks tab and the filter.
var Registry = []Meta{
	{ID: "status-line", Event: "statusLine", Label: "Status line",
		Description: "Renders the launcher / model / context-usage bar at the bottom of every session. Cosmetic — disabling it only removes the bar."},
	{ID: "pretool-bash", Event: "PreToolUse", Matcher: "Bash", Label: "Pre-Bash → auto kanban move",
		Description: "Before each Bash command runs, reports it so a `gh pr create` moves the card to In Review and a test command moves it to In Testing — without waiting for the command to finish. Also blocks a direct `gh pr comment` / `gh pr review`, so agent PR comments go through the review queue.",
		Essential:   true, Breaks: "auto-move to In Review / In Testing on PR & test commands, and the PR-comment review queue"},
	{ID: "pretool-ask", Event: "PreToolUse", Matcher: "AskUserQuestion", Label: "Pre-AskUserQuestion → pause lane",
		Description: "When Claude calls AskUserQuestion, moves the card from In Progress to Awaiting Answers so the lane reflects that it's waiting on you.",
		Essential:   true, Breaks: "auto-pause to Awaiting Answers when Claude asks a question"},
	{ID: "posttool-bash", Event: "PostToolUse", Matcher: "Bash", Label: "Post-Bash → PR/CI tracking",
		Description: "After each Bash command, records PR URLs and GitHub Actions run URLs from the output, and exits In Testing when a foreground test command finishes.",
		Essential:   true, Breaks: "PR/CI URL tracking and auto-exit from In Testing"},
	{ID: "posttool-ask", Event: "PostToolUse", Matcher: "AskUserQuestion", Label: "Post-AskUserQuestion → resume",
		Description: "Once you answer a structured question, moves the card back from Awaiting Answers to In Progress immediately (rather than waiting for the turn to end).",
		Essential:   true, Breaks: "auto-resume from Awaiting Answers after you answer"},
	{ID: "stop-report", Event: "Stop", CommandIncludes: "agent-hooks/Stop", Label: "Stop → judge, notify, revert",
		Description: "When a turn ends, runs the Haiku judge to classify the lane, reverts In Testing once background tests finish, and fires the per-turn session-ready notification.",
		Essential:   true, Breaks: "the Haiku judge, In Testing auto-revert, and session-ready notifications"},
	{ID: "stop-failure", Event: "StopFailure", Label: "Stop failure → end the turn",
		Description: "When a turn aborts on an API error (usage limit, timeout, expired login), Claude Code fires this INSTEAD of Stop. Marks the run idle so the card reaches Action Items, and lets an orchestrator session retry. Needs a Claude Code that knows the event (2.1.332 does); an older one rejects the whole hooks file, so turn this off there.",
		Essential:   true, Breaks: "Action Items for a session stopped by a usage limit or API error, and the orchestrator's retry on one"},
	{ID: "permission-prompt", Event: "Notification", Matcher: "permission_prompt", Label: "Permission prompt → waiting on you",
		Description: "When a session stops at a permission dialog (e.g. Claude Code's dangerous-rm check, which bypass mode still asks), marks it waiting on you so the card reaches Action Items instead of reading as working. Nothing is pasted into the dialog.",
		Essential:   true, Breaks: "Action Items for a session waiting at a permission prompt"},
	{ID: "user-prompt", Event: "UserPromptSubmit", Label: "User prompt → In Progress",
		Description: "Whenever you submit a prompt, records it and moves the card to In Progress so the board reflects that you're actively iterating.",
		Essential:   true, Breaks: "auto-move to In Progress when you reply"},
	{ID: "session-start-report", Event: "SessionStart", CommandIncludes: "agent-hooks/SessionStart", Label: "Session start → rename after /clear",
		Description: "Reports session start so that after a /clear StackBoard re-injects `/rename <title>`, keeping the session's blue title tag (and `--resume` by title working).",
		Essential:   true, Breaks: "restoring the session title after /clear"},
	{ID: "session-start-cleanup", Event: "SessionStart", CommandIncludes: "managed-settings", Label: "Session start → clear MDM enum-session bloat",
		Description: "Discovers the MDM tool-enumeration session id from managed-settings.json and deletes its accumulated transcripts so they don't bloat and burn tokens. Safe: the MDM hook recreates a fresh, small one on its next run."},
	{ID: "session-end", Event: "SessionEnd", Label: "Session end → archive cleared transcript",
		Description: "On a /clear, tags the dying transcript's title so future `--resume <title>` lookups resolve to the new transcript instead of matching two files.",
		Essential:   true, Breaks: "reliable --resume by title after /clear"},
	{ID: "pre-compact", Event: "PreCompact", CommandIncludes: "agent-hooks/PreCompact", Label: "Pre-compact → auto-resolve notifications",
		Description: "When a session compacts (manual /compact or auto-compaction), clears the 'agent is waiting on you' notifications for that task — the same auto-resolve a typed reply or /clear does. Compaction is the user re-engaging, so the stale session-ready / asked-a-question rows shouldn't keep nagging. Also where StackBoard's Auto-compact governs Claude Code's own idle compaction: it is blocked when the Auto-compact job is off, the task is set to Off, or the session is an orchestrator stage.",
		Essential:   true, Breaks: "auto-resolve of waiting-on-you notifications when a session compacts, and StackBoard's control over Claude Code's idle compaction"},
	{ID: "post-compact", Event: "PostCompact", CommandIncludes: "agent-hooks/PostCompact", Label: "Post-compact → “Compacted” notification",
		Description: "Fires once compaction has finished rewriting the transcript and raises the “Compacted” hub row (StackBoard's own auto-compact sweep stays silent — it already pinged when it started). Also releases Compact & Swap, which waits for compaction to complete before restarting on the new launcher."},
	{ID: "subagent-start", Event: "SubagentStart", Label: "Subagent start → Subagents section",
		Description: "Records each subagent the session spawns, so the task's Subagents section lists it while it runs."},
	{ID: "subagent-stop", Event: "SubagentStop", Label: "Subagent stop → Subagents section",
		Description: "Marks a subagent finished and records where its transcript is, so the Subagents section can show what it did."},
}

// parseConfig is a committed file as an ordered document (JSON.parse).
func parseConfig(b []byte) (*settings.Obj, error) {
	v, err := settings.Parse(b)
	if err != nil {
		return nil, err
	}
	o, ok := v.(*settings.Obj)
	if !ok {
		return nil, errors.New("hooks config is not an object")
	}
	return o, nil
}

func objAt(o *settings.Obj, k string) *settings.Obj { x, _ := o.Get(k).(*settings.Obj); return x }
func arrAt(o *settings.Obj, k string) []any         { x, _ := o.Get(k).([]any); return x }
func strAt(o *settings.Obj, k string) string        { x, _ := o.Get(k).(string); return x }

// copyObj is `{...o}`: same keys, same order, values shared.
func copyObj(o *settings.Obj) *settings.Obj {
	c := settings.NewObj()
	for _, k := range o.Keys() {
		c.Set(k, o.Get(k))
	}
	return c
}

// FilterConfig is filterHooksConfig: config with every disabled hook removed — the statusLine key, a
// matcher entry's whole group, a command entry's matching commands — collapsing what goes empty. An
// empty set is the identity. Pure.
func FilterConfig(config *settings.Obj, disabled map[string]bool) *settings.Obj {
	out := settings.Clone(config).(*settings.Obj)
	hooks := objAt(out, "hooks")
	for _, m := range Registry {
		if !disabled[m.ID] {
			continue
		}
		if m.Event == "statusLine" {
			out.Delete("statusLine")
			continue
		}
		if hooks == nil {
			continue
		}
		groups, ok := hooks.Get(m.Event).([]any)
		if !ok {
			continue
		}
		var next []any
		for _, g := range groups {
			group, _ := g.(*settings.Obj)
			if group == nil {
				continue
			}
			if m.Matcher != "" && strAt(group, "matcher") != m.Matcher {
				next = append(next, group)
				continue
			}
			var kept []any
			for _, h := range arrAt(group, "hooks") {
				if hc, _ := h.(*settings.Obj); m.CommandIncludes != "" && hc != nil && !strings.Contains(strAt(hc, "command"), m.CommandIncludes) {
					kept = append(kept, hc)
				}
			}
			if len(kept) > 0 {
				next = append(next, copyObj(group).Set("hooks", kept))
			}
		}
		if len(next) > 0 {
			hooks.Set(m.Event, next)
		} else {
			hooks.Delete(m.Event)
		}
	}
	return out
}

var (
	reportCmd   = regexp.MustCompile(`^cat \| curl\b[^"]*"(\$HOOK_BASE_URL/api/[^"]+)"`)
	retryCmd    = regexp.MustCompile(`^p=\$\(cat\); n=0; until printf '%s' "\$p" \| curl\b[^"]*"(\$HOOK_BASE_URL/api/[^"]+)"`)
	statusCmd   = regexp.MustCompile(`^bash "\$STACKBOARD_HOOKS_DIR/statusline-command\.sh"$`)
	windowsGOOS = "windows"
)

// needsExecForm is hookNeedsExecForm: every command on Windows (no portable shell dialect), and
// PreToolUse everywhere — the outbound guard must fail CLOSED, which a `curl … || true` cannot.
func needsExecForm(goos, event string) bool { return goos == windowsGOOS || event == "PreToolUse" }

// commandFor is hookCommandFor: one entry as goos must run it, nil when it cannot run there. A report
// becomes the exec form `<exe> hook post <url template>` and the statusline `<exe> hook statusline`
// (the binary is what hooks/post-hook.mjs and statusline-command.mjs were); off Windows only
// PreToolUse is touched.
func commandFor(goos string, entry *settings.Obj, exe, event string) *settings.Obj {
	if !needsExecForm(goos, event) {
		return entry
	}
	command := strAt(entry, "command")
	exec := func(cmd string, args ...string) *settings.Obj {
		a := make([]any, len(args))
		for i, s := range args {
			a[i] = s
		}
		return copyObj(entry).Set("command", cmd).Set("args", a)
	}
	if statusCmd.MatchString(command) {
		return exec(exe, "hook", "statusline")
	}
	if m := reportCmd.FindStringSubmatch(command); m != nil {
		return exec(exe, "hook", "post", m[1])
	}
	if m := retryCmd.FindStringSubmatch(command); m != nil {
		return exec(exe, "hook", "post", m[1], "--retry-refused")
	}
	if goos == windowsGOOS {
		return nil // the MDM-cleanup one-liner: no path, no tool there
	}
	return entry
}

// ResolveConfig is resolveHooksConfig: config as goos must run it. Pure and non-mutating; empty groups
// and events collapse. On POSIX it is the identity but for PreToolUse's exec form.
func ResolveConfig(goos string, config *settings.Obj, exe string) *settings.Obj {
	out := copyObj(config)
	if sl := objAt(out, "statusLine"); sl != nil && goos == windowsGOOS {
		if r := commandFor(goos, sl, exe, ""); r != nil {
			out.Set("statusLine", r)
		} else {
			out.Delete("statusLine")
		}
	}
	if hooks := objAt(out, "hooks"); hooks != nil {
		next := settings.NewObj()
		for _, event := range hooks.Keys() {
			groups, _ := hooks.Get(event).([]any)
			var kept []any
			for _, g := range groups {
				group, _ := g.(*settings.Obj)
				if group == nil {
					continue
				}
				var entries []any
				for _, e := range arrAt(group, "hooks") {
					if eo, _ := e.(*settings.Obj); eo != nil {
						if r := commandFor(goos, eo, exe, event); r != nil {
							entries = append(entries, r)
						}
					}
				}
				if len(entries) > 0 {
					kept = append(kept, copyObj(group).Set("hooks", entries))
				}
			}
			if len(kept) > 0 {
				next.Set(event, kept)
			}
		}
		out.Set("hooks", next)
	}
	return out
}

// agentTeamsOff is forced into every spawned session's --settings env, spread LAST: a teammate session
// escapes the PTY the board owns, and a user-scope env block outranks the process env.
const agentTeamsOff = "CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS"

// SessionEnvOverrides is sessionEnvOverrides: {...resetEnv, ...langfuseEnv, AGENT_TEAMS: "0"}. Never nil.
func SessionEnvOverrides(resetEnv, langfuseEnv *settings.Obj) *settings.Obj {
	env := settings.NewObj()
	for _, src := range []*settings.Obj{resetEnv, langfuseEnv} {
		if src != nil {
			for _, k := range src.Keys() {
				env.Set(k, src.Get(k))
			}
		}
	}
	return env.Set(agentTeamsOff, "0")
}

// BuildResetEnv is buildResetEnv: for a launcher with reset_local_env, every key of the user-scope
// ~/.claude/settings.json env block mapped to the launcher's value or "" — without it that block
// (a Bedrock flag, a pinned model) hijacks the launcher's auth and model. nil when off or empty.
func BuildResetEnv(l agents.EffectiveLauncher) *settings.Obj {
	if !l.ResetLocalEnv {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(paths.Home(), ".claude", "settings.json"))
	if err != nil {
		return nil
	}
	cfg, err := parseConfig(b)
	if err != nil {
		return nil
	}
	global := objAt(cfg, "env")
	if global == nil || global.Len() == 0 {
		return nil
	}
	out := settings.NewObj()
	for _, k := range global.Keys() {
		out.Set(k, l.Env[k]) // a missing key is ""
	}
	return out
}

// Writer writes the generated --settings files. One per host.
type Writer struct {
	// Dir holds the generated files: beside the database (~/.stackboard for the live board — where TS
	// hard-coded them — and the harness's temp dir under test).
	Dir string
	// Exe is the stackboard binary the PreToolUse exec form runs (`<Exe> hook post …`).
	Exe string
	// HooksDir is where the shipped hook files live ($STACKBOARD_HOOKS_DIR): the committed copies a
	// failed write falls back to.
	HooksDir string
	GOOS     string
	// LangfuseEnv / LangfuseGroup are google-monitoring's langfuseClaudeEnv / langfuseHookGroup; nil
	// (or a nil result) = tracing off.
	LangfuseEnv   func() *settings.Obj
	LangfuseGroup func() *settings.Obj
}

// fileOpts are buildSessionSettingsFile's splices.
type fileOpts struct {
	resetEnv                      *settings.Obj
	disabled                      []string
	theme                         string
	clearOnPlanAccept, noAutoCont bool
	crossSession                  bool
	idleCompaction                *bool
}

// build is buildSessionSettingsFile: the committed family file, filtered, resolved for the platform,
// with the Langfuse hook, the bypass-prompt answer, the env, the theme and the token-saving flags
// spliced in, written tmp + rename to out. Any failure falls back to the committed copy: a broken
// toggle must never strip a session of its hooks.
func (w *Writer) build(family, out string, o fileOpts) string {
	path, err := w.write(family, out, o)
	if err != nil {
		fallback := filepath.Join(w.HooksDir, family+".json")
		if _, statErr := os.Stat(fallback); statErr == nil {
			return fallback
		}
		return "" // no hooks file at all: claude is spawned without --settings rather than a bad path
	}
	return path
}

func (w *Writer) write(family, out string, o fileOpts) (string, error) {
	config, err := parseConfig(Base(family))
	if err != nil {
		return "", err
	}
	if len(o.disabled) > 0 {
		set := map[string]bool{}
		for _, id := range o.disabled {
			set[id] = true
		}
		config = FilterConfig(config, set)
	}
	resolved := ResolveConfig(w.GOOS, config, w.Exe)
	if w.GOOS != windowsGOOS && w.LangfuseGroup != nil { // ponytail: POSIX shell, like the vendored plugin
		if lf := w.LangfuseGroup(); lf != nil {
			h := copyObj(objAt(resolved, "hooks"))
			for _, ev := range []string{"Stop", "SessionEnd"} {
				h.Set(ev, append(slices.Clone(arrAt(h, ev)), lf))
			}
			resolved.Set("hooks", h)
		}
	}
	var lfEnv *settings.Obj
	if w.LangfuseEnv != nil {
		lfEnv = w.LangfuseEnv()
	}
	merged := copyObj(resolved).
		Set("skipDangerousModePermissionPrompt", true). // answered here, never in the user's own settings
		Set("env", SessionEnvOverrides(o.resetEnv, lfEnv))
	if o.theme != "" { // always pinned, dark included: a user-scope light theme paints black-on-black
		merged.Set("theme", o.theme)
	}
	if o.clearOnPlanAccept {
		merged.Set("showClearContextOnPlanAccept", true)
	}
	if o.noAutoCont {
		merged.Set("autoContinueAtUsageLimit", false)
	}
	if !o.crossSession { // off (the default): no peer can reach a board session, nor it find one
		merged.Set("crossSessionInbound", "refuse").
			Set("permissions", settings.NewObj("deny", []any{"ListAgents"}))
	}
	if o.idleCompaction != nil { // task sessions only, written both ways
		merged.Set("idleCompaction", *o.idleCompaction)
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return "", err
	}
	// tmp + rename: concurrent spawns must never read a half-written file. A unique tmp name, since Go
	// spawns race where Node's sync writes could not.
	f, err := os.CreateTemp(filepath.Dir(out), filepath.Base(out)+".*.tmp")
	if err != nil {
		return "", err
	}
	_, werr := f.Write(settings.Stringify(merged, "  "))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(f.Name(), out)
	}
	if werr != nil {
		_ = os.Remove(f.Name())
		return "", werr
	}
	return out, nil
}

func sessionOpts(s settings.Settings, resetEnv *settings.Obj) fileOpts {
	theme, _ := s.Lookup("theme").(string)
	clear, _ := s.Lookup("token_saving", "clear_context_on_plan_accept").(bool)
	cont, isBool := s.Lookup("token_saving", "auto_continue_at_usage_limit").(bool)
	cross, _ := s.Lookup("token_saving", "cross_session_messaging").(bool)
	return fileOpts{resetEnv: resetEnv, theme: theme, clearOnPlanAccept: clear, noAutoCont: isBool && !cont, crossSession: cross}
}

// Session is resolveSessionHooksConfigPath: a task session's file, the disabled hooks filtered out.
// One file per idleCompaction value, so concurrent spawns that disagree never race on one path.
func (w *Writer) Session(s settings.Settings, resetEnv *settings.Obj, idleCompaction bool) string {
	o := sessionOpts(s, resetEnv)
	o.idleCompaction = &idleCompaction
	for _, id := range asStrings(s.Lookup("disabled_hooks")) {
		o.disabled = append(o.disabled, id)
	}
	name := "hooks-settings.json"
	if !idleCompaction {
		name = "hooks-settings-no-idle-compact.json"
	}
	return w.build(FamilyTask, filepath.Join(w.Dir, name), o)
}

// Family is resolve{Chat,Aux}HooksConfigPath: "chat" | "aux". No filter, no
// idleCompaction (only a task session's auto-compact governs Claude's own).
func (w *Writer) Family(family string, s settings.Settings, resetEnv *settings.Obj) string {
	base := map[string]string{"chat": FamilyChat, "aux": FamilyAux}[family]
	if base == "" {
		return ""
	}
	return w.build(base, filepath.Join(w.Dir, family+"-hooks-settings.json"), sessionOpts(s, resetEnv))
}

// PaneHooksConfig is pty.Harness.HooksConfig: a chat or aux pane's file with the launcher's env reset.
func (w *Writer) PaneHooksConfig(family string, l agents.EffectiveLauncher, s settings.Settings) string {
	return w.Family(family, s, BuildResetEnv(l))
}

func asStrings(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// Description is one GET /api/v2/hooks item: the registry entry, its live command and whether it is on.
type Description struct {
	Meta
	Command string `json:"command"`
	Enabled bool   `json:"enabled"`
}

// commandFor is commandForMeta: the command a registry entry locates in the committed task file.
func commandOf(config *settings.Obj, m Meta) string {
	if m.Event == "statusLine" {
		return strAt(objAt(config, "statusLine"), "command")
	}
	hooks := objAt(config, "hooks")
	if hooks == nil {
		return ""
	}
	groups, _ := hooks.Get(m.Event).([]any)
	for _, g := range groups {
		group, _ := g.(*settings.Obj)
		if group == nil || (m.Matcher != "" && strAt(group, "matcher") != m.Matcher) {
			continue
		}
		for _, h := range arrAt(group, "hooks") {
			hc, _ := h.(*settings.Obj)
			if hc == nil || (m.CommandIncludes != "" && !strings.Contains(strAt(hc, "command"), m.CommandIncludes)) {
				continue
			}
			return strAt(hc, "command")
		}
	}
	return ""
}

// Describe is describeHooks: the registry with each hook's committed command and enabled state.
func Describe(s settings.Settings) []Description {
	config, _ := parseConfig(Base(FamilyTask))
	if config == nil {
		config = settings.NewObj()
	}
	off := map[string]bool{}
	for _, id := range asStrings(s.Lookup("disabled_hooks")) {
		off[id] = true
	}
	out := make([]Description, 0, len(Registry))
	for _, m := range Registry {
		out = append(out, Description{Meta: m, Command: commandOf(config, m), Enabled: !off[m.ID]})
	}
	return out
}

// RegisterDescribe mounts GET /api/v2/hooks (read-only: toggling is a settings.disabled_hooks PATCH).
func RegisterDescribe(mux *http.ServeMux, get func() settings.Settings) {
	mux.HandleFunc("GET /api/v2/hooks", api.Handle(func(*http.Request) (any, error) {
		return map[string]any{"items": Describe(get())}, nil
	}))
}
