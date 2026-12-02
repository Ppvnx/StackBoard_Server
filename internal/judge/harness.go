package judge

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// The other harnesses' exchange readers (the judge halves of lib/codex.ts, lib/agy.ts and lib/pi.ts).
// The judge LLM that classifies the exchange stays the same whichever harness wrote it.

func homeDir(envKey string, def ...string) string {
	if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
		return v
	}
	return filepath.Join(append([]string{paths.Home()}, def...)...)
}

// ── Codex (rollout jsonl) ────────────────────────────────────────────────────

const codexTail = 2 << 20

type rollout struct {
	Type    string `json:"type"`
	Payload *struct {
		Type    string          `json:"type"`
		Message *string         `json:"message"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
		Cwd     *string         `json:"cwd"`
	} `json:"payload"`
}

func parseRollout(line string) *rollout {
	var r rollout
	if json.Unmarshal([]byte(line), &r) != nil {
		return nil
	}
	return &r
}

// rolloutText joins a Codex content array's input_text / output_text / text parts.
func rolloutText(c json.RawMessage) string {
	var s string
	if json.Unmarshal(c, &s) == nil {
		return s
	}
	var arr []json.RawMessage
	if json.Unmarshal(c, &arr) != nil {
		return ""
	}
	var parts []string
	for _, p := range arr {
		var o struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		}
		if json.Unmarshal(p, &o) == nil && o.Text != nil && (o.Type == "input_text" || o.Type == "output_text" || o.Type == "text") {
			parts = append(parts, *o.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// exchangeFromRollout prefers the clean event_msg user_message / agent_message forms, falling back to
// response_item messages (skipping the synthetic <environment_context> priming message).
func exchangeFromRollout(ls []string) *Exchange {
	last, user := -1, ""
	for i := len(ls) - 1; i >= 0 && last < 0; i-- {
		o := parseRollout(ls[i])
		if o == nil || o.Payload == nil {
			continue
		}
		p := o.Payload
		if o.Type == "event_msg" && p.Type == "user_message" && p.Message != nil {
			last, user = i, *p.Message
		} else if o.Type == "response_item" && p.Type == "message" && p.Role == "user" {
			if t := rolloutText(p.Content); t != "" && !strings.HasPrefix(t, "<environment_context>") {
				last, user = i, t
			}
		}
	}
	if last < 0 {
		return nil
	}
	var parts []string
	for _, l := range ls[last+1:] {
		o := parseRollout(l)
		if o == nil || o.Payload == nil {
			continue
		}
		p := o.Payload
		if o.Type == "event_msg" && p.Type == "agent_message" && p.Message != nil {
			parts = append(parts, *p.Message)
		} else if o.Type == "response_item" && p.Type == "message" && p.Role == "assistant" {
			if t := rolloutText(p.Content); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return &Exchange{User: head16(user, maxUserChars), Assistant: tail16(strings.Join(parts, "\n"), maxAssistantChars)}
}

func codexExchange(path string) *Exchange {
	text, truncated, ok := readTail(path, codexTail)
	if !ok {
		return nil
	}
	return exchangeFromRollout(lines(text, truncated))
}

func remoteCodexExchange(host, path string) *Exchange {
	if ReadRemoteTail == nil {
		return nil
	}
	text, ok := ReadRemoteTail(host, path, codexTail)
	if !ok {
		return nil
	}
	return exchangeFromRollout(lines(text, len(text) >= codexTail))
}

var fourDigits = regexp.MustCompile(`^\d{4}$`)

// findCodexTranscript is the fallback when a hook omits transcript_path: the newest rollout (60 probed
// at most, newest dates first) whose session_meta cwd matches.
func findCodexTranscript(cwd string) string {
	root := filepath.Join(homeDir("CODEX_HOME", ".codex"), "sessions")
	desc := func(dir string, keep func(string) bool) []string {
		es, err := os.ReadDir(dir)
		if err != nil {
			return nil
		}
		var out []string
		for _, e := range es {
			if keep == nil || keep(e.Name()) {
				out = append(out, e.Name())
			}
		}
		slices.SortStableFunc(out, func(a, b string) int { return cmp.Compare(jsNum(b), jsNum(a)) })
		return out
	}
	type file struct {
		path  string
		mtime int64
	}
	var files []file
	const maxFiles = 60
outer:
	for _, y := range desc(root, fourDigits.MatchString) {
		for _, m := range desc(filepath.Join(root, y), nil) {
			for _, d := range desc(filepath.Join(root, y, m), nil) {
				dir := filepath.Join(root, y, m, d)
				es, err := os.ReadDir(dir)
				if err != nil {
					continue
				}
				for _, e := range es {
					n := e.Name()
					if !strings.HasPrefix(n, "rollout-") || !strings.HasSuffix(n, ".jsonl") {
						continue
					}
					if st, err := os.Stat(filepath.Join(dir, n)); err == nil {
						files = append(files, file{filepath.Join(dir, n), st.ModTime().UnixNano()})
					}
				}
				if len(files) >= maxFiles {
					break outer
				}
			}
		}
	}
	slices.SortStableFunc(files, func(a, b file) int { return cmp.Compare(b.mtime, a.mtime) })
	for _, f := range files[:min(len(files), maxFiles)] {
		head, _, ok := readTail(f.path, 64*1024)
		if !ok || head == "" {
			continue
		}
		ls := lines(head, false)
		if len(ls) == 0 {
			continue
		}
		if meta := parseRollout(ls[0]); meta != nil && meta.Type == "session_meta" && meta.Payload != nil &&
			meta.Payload.Cwd != nil && *meta.Payload.Cwd == cwd {
			return f.path
		}
	}
	return ""
}

// jsNum is Number(s) for a directory name (NaN sorts as 0 here; JS's NaN comparisons keep input order).
func jsNum(s string) float64 {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return f
}

// ── agy (brain/<id>/.system_generated/logs/transcript.jsonl) ────────────────

const agyTail = 512 * 1024

var userRequest = regexp.MustCompile(`<USER_REQUEST>([\s\S]*?)</USER_REQUEST>`)

func exchangeFromAgy(ls []string) *Exchange {
	type line struct {
		Type    string `json:"type"`
		Source  string `json:"source"`
		Content any    `json:"content"`
	}
	parse := func(s string) *line {
		var l line
		if json.Unmarshal([]byte(s), &l) != nil {
			return nil
		}
		return &l
	}
	last, user := -1, ""
	for i := len(ls) - 1; i >= 0; i-- {
		o := parse(ls[i])
		if o == nil || (o.Type != "USER_INPUT" && o.Source != "USER_EXPLICIT") {
			continue
		}
		content, _ := o.Content.(string)
		if m := userRequest.FindStringSubmatch(content); m != nil {
			content = strings.TrimSpace(m[1])
		}
		if content != "" {
			last, user = i, content
			break
		}
	}
	if last < 0 {
		return nil
	}
	var parts []string
	for _, l := range ls[last+1:] {
		if o := parse(l); o != nil && o.Type == "PLANNER_RESPONSE" {
			if s, ok := o.Content.(string); ok && s != "" {
				parts = append(parts, s)
			}
		}
	}
	return &Exchange{User: head16(user, maxUserChars), Assistant: tail16(strings.Join(parts, "\n"), maxAssistantChars)}
}

func agyExchange(path string) *Exchange {
	text, truncated, ok := readTail(path, agyTail)
	if !ok {
		return nil
	}
	return exchangeFromAgy(lines(text, truncated))
}

// findAgyTranscript: the newest of the 30 most recent transcripts that mentions cwd in its first 16KB
// tail, else the newest at all.
func findAgyTranscript(cwd string) string {
	brain := filepath.Join(homeDir("AGY_HOME", ".gemini", "antigravity-cli"), "brain")
	es, err := os.ReadDir(brain)
	if err != nil {
		return ""
	}
	type cand struct {
		path  string
		mtime int64
	}
	var cs []cand
	for _, e := range es {
		p := filepath.Join(brain, e.Name(), ".system_generated", "logs", "transcript.jsonl")
		if st, err := os.Stat(p); err == nil {
			cs = append(cs, cand{p, st.ModTime().UnixNano()})
		}
	}
	slices.SortStableFunc(cs, func(a, b cand) int { return cmp.Compare(b.mtime, a.mtime) })
	for _, c := range cs[:min(len(cs), 30)] {
		if head, _, ok := readTail(c.path, 16*1024); ok && head != "" && strings.Contains(head, cwd) {
			return c.path
		}
	}
	if len(cs) > 0 {
		return cs[0].path
	}
	return ""
}

// ── pi (sessions/--<realpath>--/<ts>_<id>.jsonl) ────────────────────────────

const piTail = 512 * 1024

// piSessionDir is the directory pi files cwd's sessions under — its own encoding of the REAL path
// (macOS /tmp → /private/tmp).
func piSessionDir(cwd string) string {
	real, err := filepath.Abs(cwd)
	if err == nil {
		if r, err := filepath.EvalSymlinks(real); err == nil {
			real = r
		}
	}
	if strings.HasPrefix(real, "/") || strings.HasPrefix(real, `\`) {
		real = real[1:]
	}
	safe := "--" + strings.NewReplacer("/", "-", `\`, "-", ":", "-").Replace(real) + "--"
	dir := os.Getenv("PI_CODING_AGENT_DIR")
	if dir = strings.TrimSpace(dir); dir == "" {
		dir = filepath.Join(paths.Home(), ".pi", "agent")
	} else if strings.HasPrefix(dir, "~/") {
		dir = filepath.Join(paths.Home(), dir[2:])
	}
	return filepath.Join(dir, "sessions", safe)
}

func findPiTranscript(cwd string) string {
	dir := piSessionDir(cwd)
	es, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best, bestM := "", int64(0)
	for _, e := range es {
		if !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		st, err := os.Stat(p)
		if err != nil {
			return "" // TS: a stat failure aborts the scan
		}
		if m := st.ModTime().UnixNano(); best == "" || m > bestM {
			best, bestM = p, m
		}
	}
	return best
}

type piEntry struct {
	Type     string  `json:"type"`
	ID       *string `json:"id"`
	ParentID *string `json:"parentId"`
	Message  *struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

func (e *piEntry) text() string {
	if e.Message == nil {
		return ""
	}
	return textBlocks(e.Message.Content, true)
}

// piExchange walks the ACTIVE branch: a pi session is a tree (id/parentId — forks branch in place), so
// the conversation is the path from the last entry back to the root, not the file's line order.
func piExchange(path string) *Exchange {
	text, truncated, ok := readTail(path, piTail)
	if !ok {
		return nil
	}
	byID := map[string]*piEntry{}
	var leaf *piEntry
	for _, l := range lines(text, truncated) {
		var e piEntry
		if json.Unmarshal([]byte(l), &e) != nil || e.ID == nil {
			continue // the header has no id
		}
		byID[*e.ID] = &e
		leaf = &e
	}
	var chain []*piEntry
	seen := map[string]bool{}
	for e := leaf; e != nil && e.ID != nil && *e.ID != "" && !seen[*e.ID]; {
		seen[*e.ID] = true
		chain = append(chain, e)
		if e.ParentID == nil || *e.ParentID == "" {
			break
		}
		e = byID[*e.ParentID]
	}
	slices.Reverse(chain)
	at := -1
	for i := len(chain) - 1; i >= 0; i-- {
		e := chain[i]
		if e.Type == "message" && e.Message != nil && e.Message.Role == "user" && strings.TrimSpace(e.text()) != "" {
			at = i
			break
		}
	}
	if at < 0 {
		return nil
	}
	var parts []string
	for _, e := range chain[at+1:] {
		if e.Type == "message" && e.Message != nil && e.Message.Role == "assistant" {
			if t := e.text(); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return &Exchange{User: head16(strings.TrimSpace(chain[at].text()), maxUserChars),
		Assistant: tail16(strings.Join(parts, "\n"), maxAssistantChars)}
}
