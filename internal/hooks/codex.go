package hooks

import (
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// CodexConfig is a committed hooks file as a Codex profile renders it (CodexCommand): a task
// session's with Settings → Hooks' disabled entries filtered out, as Claude's is.
func CodexConfig(family string, s settings.Settings) *settings.Obj {
	cfg, _ := settingsObj(Base(family))
	if family != FamilyTask || cfg == nil {
		return cfg
	}
	disabled := map[string]bool{}
	for _, id := range asStrings(s.Lookup("disabled_hooks")) {
		disabled[id] = true
	}
	return FilterConfig(cfg, disabled)
}

// CodexCommand is the shell command Codex runs for one hook group: Claude's own for that event and
// matcher in cfg (CodexConfig) — the guard's fail-closed `<exe> hook post` for PreToolUse, a block
// grepped back for UserPromptSubmit and PreCompact, the retried Stop — since Codex reads a deny or a
// block off stdout exactly as Claude does. PermissionRequest (Codex's permission prompt) is reported
// as Claude's Notification is, Interrupt (an Escape, which fires no Stop) as Stop is — each to its own
// route. "" when cfg has no such group (or it is switched off).
func CodexCommand(cfg *settings.Obj, event, matcher, exe string) string {
	route := event
	switch event {
	case "PermissionRequest":
		event, matcher = "Notification", "permission_prompt"
	case "Interrupt":
		event = "Stop"
	}
	for _, g := range arrAt(objAt(cfg, "hooks"), event) {
		group, _ := g.(*settings.Obj)
		if group == nil || strAt(group, "matcher") != matcher {
			continue
		}
		entries := arrAt(group, "hooks")
		if len(entries) == 0 {
			continue
		}
		entry, _ := entries[0].(*settings.Obj)
		if entry == nil {
			continue
		}
		r := commandFor("", entry, exe, event)
		cmd := strAt(r, "command")
		if args := arrAt(r, "args"); len(args) > 0 {
			parts := []string{shQuote(cmd)}
			for _, a := range args {
				s, _ := a.(string)
				parts = append(parts, shQuote(s))
			}
			cmd = strings.Join(parts, " ")
		}
		return strings.Replace(cmd, "/api/agent-hooks/"+event+"?", "/api/agent-hooks/"+route+"?", 1)
	}
	return ""
}

// shQuote is s as one POSIX shell word, literal ($VARS stay for `hook post` to expand).
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// codexContextTokens is a Codex session's context from its rollout: the last token_count's
// last_token_usage, total less reasoning (Codex's own "context used"). Codex has no statusline report.
func codexContextTokens(rollout string) (float64, bool) {
	if rollout == "" {
		return 0, false
	}
	for _, line := range tailLines(rollout, 256<<10) {
		if !strings.Contains(line, `"token_count"`) {
			continue
		}
		v, err := settings.Parse([]byte(strings.TrimSpace(line)))
		o, _ := v.(*settings.Obj)
		if err != nil || o == nil {
			continue
		}
		u, _ := lookup(o, "payload", "info", "last_token_usage").(*settings.Obj)
		total, ok := lookup(u, "total_tokens").(float64)
		if !ok {
			continue
		}
		reasoning, _ := lookup(u, "reasoning_output_tokens").(float64)
		return total - reasoning, true
	}
	return 0, false
}
