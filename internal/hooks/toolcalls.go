package hooks

import "strings"

// The tool_call audit log's whitelist filter (lib/tool_calls.ts filterCommandForLog):
// settings.tool_logging.command_whitelist keeps read-only noise (`grep`, `ls`) out of the log, and a
// chained command is split so a non-whitelisted command cannot hide behind a whitelisted one.

// chainOps chain independent commands, longest first. Pipes are NOT here: a pipeline is one command,
// judged per stage.
var chainOps = []string{"&&", "||", ";", "&", "\n"}

// splitTopLevel splits on ops outside single/double quotes and backslash escapes. Best-effort: a
// missed quote over-splits, the safe direction for an audit log. Works on UTF-16-free bytes: every
// operator and quote is ASCII, so byte offsets split exactly where JS's string offsets did.
func splitTopLevel(input string, ops []string) []string {
	var parts []string
	var buf strings.Builder
	var quote byte
	for i := 0; i < len(input); i++ {
		ch := input[i]
		if quote != 0 {
			buf.WriteByte(ch)
			if ch == '\\' && quote == '"' && i+1 < len(input) {
				i++
				buf.WriteByte(input[i])
			} else if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			buf.WriteByte(ch)
			continue
		}
		if ch == '\\' && i+1 < len(input) {
			buf.WriteByte(ch)
			i++
			buf.WriteByte(input[i])
			continue
		}
		op := ""
		for _, o := range ops {
			if strings.HasPrefix(input[i:], o) {
				op = o
				break
			}
		}
		if op != "" {
			parts = append(parts, buf.String())
			buf.Reset()
			i += len(op) - 1
			continue
		}
		buf.WriteByte(ch)
	}
	return append(parts, buf.String())
}

// stageMatches: a pipeline stage starts with one whitelist entry's token sequence ("git status"
// matches `git status -s`, not `git push`).
func stageMatches(stage string, entries [][]string) bool {
	tokens := jsSplitWS(strings.TrimSpace(stage))
	for _, e := range entries {
		ok := len(e) <= len(tokens)
		for i := 0; ok && i < len(e); i++ {
			ok = tokens[i] == e[i]
		}
		if ok {
			return true
		}
	}
	return false
}

// jsSplitWS is `s.split(/\s+/)`: an empty string is one empty token.
func jsSplitWS(s string) []string {
	f := strings.Fields(s)
	if len(f) == 0 {
		return []string{""}
	}
	return f
}

// hasCommandSubstitution: `$(…)` or a backtick outside single quotes (double quotes keep it live).
func hasCommandSubstitution(s string) bool {
	inSingle := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		switch {
		case ch == '\'':
			inSingle = true
		case ch == '\\':
			i++
		case ch == '`':
			return true
		case ch == '$' && i+1 < len(s) && s[i+1] == '(':
			return true
		}
	}
	return false
}

// whitelistedSegment: EVERY pipeline stage matches, no top-level output redirect, no command
// substitution — so `cat f | sh`, `echo x > /etc/y` and `echo $(rm -rf /)` are always logged.
func whitelistedSegment(segment string, entries [][]string) bool {
	if len(splitTopLevel(segment, []string{">"})) > 1 || hasCommandSubstitution(segment) {
		return false
	}
	for _, s := range splitTopLevel(segment, []string{"|"}) {
		if s = strings.TrimSpace(s); s != "" && !stageMatches(s, entries) {
			return false
		}
	}
	return true
}

// FilterCommandForLog is filterCommandForLog: the command text to log, or ok=false to skip the row
// (every chain segment whitelisted). Drops only whitelisted segments; when nothing is dropped the
// exact original is returned.
func FilterCommandForLog(command string, whitelist []string) (string, bool) {
	if strings.TrimSpace(command) == "" {
		return "", false
	}
	var entries [][]string
	for _, w := range whitelist {
		if f := strings.Fields(w); len(f) > 0 {
			entries = append(entries, f)
		}
	}
	if len(entries) == 0 {
		return command, true
	}
	var kept []string
	dropped := false
	for _, seg := range splitTopLevel(command, chainOps) {
		t := strings.TrimSpace(seg)
		if t == "" {
			continue
		}
		if whitelistedSegment(t, entries) {
			dropped = true
			continue
		}
		kept = append(kept, t)
	}
	if len(kept) == 0 {
		return "", false
	}
	if dropped {
		return strings.Join(kept, " && "), true
	}
	return command, true
}
