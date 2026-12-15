// Package judge is the Stop classifier's transcript half (lib/judge.ts): it locates the last
// user→assistant exchange of a session — Claude's jsonl, local or over ssh, or a Codex rollout, an agy
// transcript or a pi session file — and supplies the Judge's derived prompt inputs. The classifier
// itself is a one-shot agent (internal/oneshot RunAgent) the session_stop flow runs; it is OFF unless
// the board's Judge agent is enabled and the task's judge mode allows it (tasks.JudgeEnabledFor).
package judge

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/harness/opencode"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

const (
	maxUserChars      = 4000
	maxAssistantChars = 8000
)

// managerAddendum is JUDGE_MANAGER_ADDENDUM (lib/judgePrompt.ts), appended to the Judge's system prompt
// only when a Manager is enabled for the task.
const managerAddendum = "ADDITIONAL TASK — Manager routing. StackBoard has an autonomous Manager: a " +
	"capable coding agent with full repo + tool access that can act on the user's " +
	"behalf. After classifying the column, ALSO decide whether the Manager could " +
	"plausibly resolve this stop WITHOUT the specific human in the loop.\n" +
	"manager_can_resolve = true when the next step is something a competent " +
	"autonomous agent could take from here: a clarifying question whose answer is " +
	"inferable from the task / codebase / context, continuing or unblocking the " +
	"work, running a command, fixing or retrying a failure, or any routine next " +
	"step.\n" +
	"manager_can_resolve = false when the stop genuinely needs THIS human: pasting " +
	"a secret / credential / password, granting access or approval / sign-off, a " +
	"subjective product or business decision, or an out-of-band action only the " +
	"person can perform (logging into a personal account, a physical action). Also " +
	"false when there is nothing actionable to resolve — e.g. the work is finished " +
	"and only awaits human verification, or a test / CI run is simply still in " +
	"flight. Also false when the ambiguity is in the USER'S OWN last message — a " +
	"bare, terse or off-hand prompt (\"test\", \"hm\", \"?\"), or a freshly " +
	"cleared/empty transcript with no work in progress — because there is no task, " +
	"codebase or context to infer the answer FROM; only the person who typed it " +
	"knows what they meant.\n" +
	"Now output STRICT JSON ONLY (no prose, no markdown fences) of the form: " +
	`{"column":"<column>","reason":"<short reason>","manager_can_resolve":<true|false>}.`

// testingConstraint is told to the Judge in the variable user turn (never the cached system prefix)
// when no background process is live, so it never picks in_testing for a stop that would only be
// suppressed back to in_progress.
const testingConstraint = "Constraint: no test/build/CI process is currently running for this " +
	"session, so `in_testing` is NOT a valid choice. Pick the column that best " +
	"reflects what the agent is waiting on (e.g. in_review if it just pushed a " +
	"PR, pending_done if the work is wrapped up).\n\n"

// DerivedInputs is judgeDerivedInputs: the Judge agent's {manager_addendum} and {testing_constraint}.
func DerivedInputs(assessManager, allowInTesting bool) (addendum, constraint string) {
	if assessManager {
		addendum = "\n\n" + managerAddendum
	}
	if !allowInTesting {
		constraint = testingConstraint
	}
	return addendum, constraint
}

// Exchange is the last real user prompt and the assistant text that followed it.
type Exchange struct {
	User      string
	Assistant string
}

// Options select the transcript. Harness is "claude" (or ""), "codex", "agy", "pi", "cursor" or "opencode".
type Options struct {
	Harness string
	// TranscriptPath is the Stop hook's transcript_path — preferred over any cwd scan, which picks a
	// sibling worktree's project dir in a multi-repo task.
	TranscriptPath string
	// RemoteHost is the ssh host the session runs on ("" = local). A remote transcript is read over ssh,
	// from TranscriptPath only: there is no remote scan.
	RemoteHost string
}

// ReadRemoteTail tail-reads a remote file (lib/ssh.ts readRemoteFileTail: `tail -c <n> '<path>'`),
// set by the integrator from the ssh subsystem; nil reads every remote transcript as unreadable.
var ReadRemoteTail func(host, path string, maxBytes int) (string, bool)

// ResolveExchange is resolveExchange. The error is the determinate "no transcript" reason the flow
// records (transcript_error); it distinguishes "could not locate it" from "located it, no user turn".
func ResolveExchange(cwd string, o Options) (Exchange, error) {
	if o.RemoteHost != "" {
		if o.TranscriptPath == "" {
			return Exchange{}, fmt.Errorf("remote session (%s) stop had no transcript_path", o.RemoteHost)
		}
		var ex *Exchange
		if o.Harness == "codex" {
			ex = remoteCodexExchange(o.RemoteHost, o.TranscriptPath)
		} else {
			ex = remoteExchange(o.RemoteHost, o.TranscriptPath)
		}
		if ex == nil {
			return Exchange{}, fmt.Errorf("remote transcript unreadable or has no user turn: %s:%s", o.RemoteHost, o.TranscriptPath)
		}
		return *ex, nil
	}
	type reader struct {
		label   string // "" for Claude, else "<harness> "
		find    func(string) string
		extract func(string) *Exchange
		noTurn  func(path string) string
	}
	var rd reader
	switch o.Harness {
	case "codex":
		rd = reader{"codex ", findCodexTranscript, codexExchange, func(string) string { return "codex transcript has no exchange" }}
	case "agy":
		rd = reader{"agy ", findAgyTranscript, agyExchange, func(string) string { return "agy transcript has no exchange" }}
	case "pi":
		rd = reader{"pi ", findPiTranscript, piExchange, func(string) string { return "pi transcript has no exchange" }}
	case "cursor":
		rd = reader{"cursor ", findCursorTranscript, cursorExchange, func(string) string { return "cursor transcript has no exchange" }}
	case "opencode":
		rd = reader{"opencode ", opencode.FindSession, opencodeExchange, func(string) string { return "opencode session has no exchange" }}
	default:
		rd = reader{"", findTranscript, claudeExchange, func(p string) string { return "transcript has no user turn: " + p }}
	}
	path := ""
	// opencode keeps sessions in SQLite: its "path" is the session id.
	if o.TranscriptPath != "" && (exists(o.TranscriptPath) || o.Harness == "opencode" && opencode.SessionExists("", o.TranscriptPath)) {
		path = o.TranscriptPath
	} else {
		path = rd.find(cwd)
	}
	if path == "" {
		if o.TranscriptPath != "" {
			return Exchange{}, fmt.Errorf("%stranscript_path not on disk: %s", rd.label, o.TranscriptPath)
		}
		return Exchange{}, fmt.Errorf("no %stranscript found for cwd: %s", rd.label, cwd)
	}
	ex := rd.extract(path)
	if ex == nil {
		return Exchange{}, fmt.Errorf("%s", rd.noTurn(path))
	}
	return *ex, nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// readTail reads at most maxBytes from the end of the file; truncated reports a read that started
// mid-file (its first line is usually partial). The transcript dirs hold many multi-MB files, so whole
// reads are never the default.
func readTail(path string, maxBytes int64) (text string, truncated, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", false, false
	}
	start := max(0, st.Size()-maxBytes)
	b, err := io.ReadAll(io.NewSectionReader(f, start, st.Size()-start))
	if err != nil {
		return "", false, false
	}
	return string(b), start > 0, true
}

// lines is text.split("\n").filter(Boolean), minus the partial first line of a mid-file read.
func lines(text string, dropFirst bool) []string {
	out := slices.DeleteFunc(strings.Split(text, "\n"), func(s string) bool { return s == "" })
	if dropFirst && len(out) > 0 {
		out = out[1:]
	}
	return out
}

// ── Claude ───────────────────────────────────────────────────────────────────

// findTranscript locates the jsonl belonging to cwd in its ~/.claude/projects pool, newest first,
// matched on the LAST cwd a file carries (the pool is shared across worktrees through symlinks).
func findTranscript(cwd string) string {
	dir := pty.PoolDirForCwd(cwd)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	type cand struct {
		path  string
		mtime int64
	}
	var cs []cand
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		full := filepath.Join(dir, e.Name())
		if st, err := os.Stat(full); err == nil {
			cs = append(cs, cand{full, st.ModTime().UnixNano()})
		}
	}
	slices.SortStableFunc(cs, func(a, b cand) int { return cmp.Compare(b.mtime, a.mtime) })
	for _, c := range cs {
		if belongsToCwd(c.path, cwd) {
			return c.path
		}
	}
	return ""
}

func belongsToCwd(path, cwd string) bool {
	text, _, ok := readTail(path, 64*1024)
	if !ok {
		return false
	}
	ls := strings.Split(text, "\n")
	for i := len(ls) - 1; i >= 0; i-- {
		if ls[i] == "" {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(ls[i]), &obj) != nil {
			continue
		}
		if c, ok := obj["cwd"].(string); ok {
			return c == cwd
		}
	}
	return true
}

// tailProbes: the exchange lives at the end, so probe escalating tail sizes (1 / 8 / 64 MB, then the
// whole file) instead of reading a 100MB+ transcript.
var tailProbes = []int64{1 << 20, 8 << 20, 64 << 20, 1 << 62}

func claudeExchange(path string) *Exchange {
	st, err := os.Stat(path)
	if err != nil {
		return nil
	}
	for _, probe := range tailProbes {
		whole := probe >= st.Size()
		text, _, ok := readTail(path, probe)
		if !ok {
			return nil
		}
		ex := exchangeFromLines(lines(text, !whole))
		if ex != nil || whole {
			return ex
		}
	}
	return nil
}

// remoteProbes: each step is a network transfer, and the last exchange lives at the very end.
var remoteProbes = []int{1 << 20, 8 << 20}

func remoteExchange(host, path string) *Exchange {
	if ReadRemoteTail == nil {
		return nil
	}
	for _, probe := range remoteProbes {
		text, ok := ReadRemoteTail(host, path, probe)
		if !ok {
			return nil
		}
		truncated := len(text) >= probe // a full buffer: the file exceeded the probe
		if ex := exchangeFromLines(lines(text, truncated)); ex != nil {
			return ex
		}
		if !truncated {
			break
		}
	}
	return nil
}

type entry struct {
	Type    string `json:"type"`
	Message *struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

func parseEntry(line string) *entry {
	var e entry
	if json.Unmarshal([]byte(line), &e) != nil {
		return nil
	}
	return &e
}

func (e *entry) content() json.RawMessage {
	if e.Message == nil {
		return nil
	}
	return e.Message.Content
}

// exchangeFromLines: the last REAL user prompt (a tool_result-only user message is not one) and every
// assistant text after it.
func exchangeFromLines(ls []string) *Exchange {
	last := -1
	for i := len(ls) - 1; i >= 0; i-- {
		if e := parseEntry(ls[i]); e != nil && e.Type == "user" && isRealUserPrompt(e.content()) {
			last = i
			break
		}
	}
	if last < 0 {
		return nil
	}
	user := head16(textBlocks(parseEntry(ls[last]).content(), true), maxUserChars)
	var parts []string
	for _, l := range ls[last+1:] {
		if e := parseEntry(l); e != nil && e.Type == "assistant" {
			if t := textBlocks(e.content(), false); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return &Exchange{User: user, Assistant: tail16(strings.Join(parts, "\n"), maxAssistantChars)}
}

func isRealUserPrompt(c json.RawMessage) bool {
	var s string
	if json.Unmarshal(c, &s) == nil {
		return true
	}
	var arr []json.RawMessage
	if json.Unmarshal(c, &arr) != nil {
		return false
	}
	for _, p := range arr {
		p = bytes.TrimSpace(p)
		if len(p) == 0 || (p[0] != '{' && p[0] != '[') {
			continue // null and primitives are not parts
		}
		var o struct {
			Type *string `json:"type"`
		}
		_ = json.Unmarshal(p, &o)
		if o.Type == nil || *o.Type != "tool_result" {
			return true
		}
	}
	return false
}

// textBlocks joins the {type:"text"} parts of a content array; a plain string counts only when
// allowString (the user side's stringifyContent; the assistant side reads arrays only).
func textBlocks(c json.RawMessage, allowString bool) string {
	if allowString {
		var s string
		if json.Unmarshal(c, &s) == nil {
			return s
		}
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
		if json.Unmarshal(p, &o) == nil && o.Type == "text" && o.Text != nil {
			parts = append(parts, *o.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// head16 is s.slice(0, n) in UTF-16 units; tail16 is s.slice(-n). A surrogate pair is never split
// (JavaScript would keep a lone half; the whole rune goes here).
func head16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}

func tail16(s string, n int) string {
	rs := []rune(s)
	units := 0
	for i := len(rs) - 1; i >= 0; i-- {
		w := 1
		if rs[i] >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return string(rs[i+1:])
		}
		units += w
	}
	return s
}
