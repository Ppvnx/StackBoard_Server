// Package managerctx pre-renders a task's context into the Manager's kickoff prompt
// (lib/manager_context.ts): what the Manager would otherwise gather with `stackboard task show /
// conversation / pr / ci`, each a Bash round trip and an LLM turn, baked in from the same local reads.
// The sections land in the prompt template as {task_summary}, {description}, {scratchpad},
// {transcript}, {pending_question} and {decisions}.
package managerctx

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
	"github.com/Ppvnx/StackBoard_Server/internal/manager"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Buffers is the slice of the PTY manager the transcript reads (*pty.Manager).
type Buffers interface {
	EnsureSeeded(runID int64)
	GetBufferState(runID int64) pty.BufferState
}

var _ Buffers = (*pty.Manager)(nil)

// Deps are the reads the context is built from.
type Deps struct {
	Tasks    *tasks.Service
	Runs     *runs.Store
	Buffers  Buffers // nil: no live transcript
	Settings func() settings.Settings
}

// Notification is the slice of a hub row the context keys off.
type Notification struct {
	ID     int64
	Type   string
	Title  string
	TaskID *int64
}

// Context is the prompt's sections, each a self-contained block or "".
type Context struct {
	TaskSummary, Description, Scratchpad, Transcript, PendingQuestion, Decisions string
}

// Pairs are the sections as template values, in the TS object's key order (renderTemplate is
// order-sensitive).
func (c Context) Pairs() [][2]string {
	return [][2]string{{"task_summary", c.TaskSummary}, {"description", c.Description}, {"scratchpad", c.Scratchpad},
		{"transcript", c.Transcript}, {"pending_question", c.PendingQuestion}, {"decisions", c.Decisions}}
}

// Build is buildManagerContext. caps are the build_task_context step's config.
func Build(ctx context.Context, d Deps, n Notification, caps tasks.ContextCaps) (Context, error) {
	if n.TaskID == nil {
		return Context{TaskSummary: "(no associated task)"}, nil
	}
	task, err := d.Tasks.Get(ctx, *n.TaskID)
	if err != nil || task == nil {
		return Context{TaskSummary: fmt.Sprintf("(task #%d not found)", *n.TaskID)}, nil
	}
	var c Context

	key := ""
	if task.JiraKey != "" {
		key = " " + task.JiraKey
	}
	summary := []string{fmt.Sprintf("Task #%d%s: %s", task.ID, key, task.Title)}
	col := task.ColumnID
	if task.ColumnID == "in_progress" && task.FirstInProgressAt != nil && *task.FirstInProgressAt != 0 {
		col = fmt.Sprintf("%s (since %s)", task.ColumnID, when(task.FirstInProgressAt))
	}
	summary = append(summary, "  column: "+col)
	if s := str(task.JiraIssueType); s != "" {
		summary = append(summary, "  issue type: "+s)
	}
	if s := str(task.JiraAssigneeEmail); s != "" {
		summary = append(summary, "  assignee: "+s)
	}
	if s := str(task.SlackPermalink); s != "" && slackEnabled(d.Settings) {
		summary = append(summary, "  slack: "+s)
	}
	for _, w := range task.Workspaces {
		where := str(w.WorktreePath)
		if where == "" {
			where = "(repo root)"
		}
		name := w.RepoName
		if name == "" {
			name = "repo"
		}
		primary := ""
		if w.IsPrimary {
			primary = " (primary)"
		}
		summary = append(summary, fmt.Sprintf("  repo: %s %s %s%s", name, str(w.BranchName), where, primary))
	}
	c.TaskSummary = strings.Join(summary, "\n")

	if t := api.JSTrim(task.Description); t != "" {
		c.Description = "Description:\n" + clipHead(t, caps.DescriptionMaxChars)
	}
	if t := api.JSTrim(str(task.Pastebin)); t != "" {
		c.Scratchpad = "Shared scratchpad:\n" + clipHead(t, caps.ScratchpadMaxChars)
	}

	c.Transcript = "Latest run: none yet"
	if run, _ := d.Runs.Latest(task.ID); run != nil {
		tok := "—"
		if run.ContextTokens != nil && *run.ContextTokens != 0 {
			tok = fmt.Sprintf("%dk ctx", int64(math.Floor(float64(*run.ContextTokens)/1000+0.5)))
		}
		runLine := fmt.Sprintf("Latest run: %s · %s · last activity %s", run.Status, tok, when(run.LastActivityAt))
		// The same source `task conversation` reads: the replay flattened through a headless terminal.
		var st pty.BufferState
		if d.Buffers != nil {
			d.Buffers.EnsureSeeded(run.ID)
			st = d.Buffers.GetBufferState(run.ID)
		}
		switch {
		case st.Data == "":
			c.Transcript = runLine + "\n  (no live transcript — session not currently in memory)"
		default:
			text := strings.TrimRightFunc(pty.RenderText(st.Data, st.Cols, st.Rows), api.JSSpace)
			c.Transcript = runLine
			if text != "" {
				c.Transcript = runLine + "\nTranscript (tail):\n" + clipTail(text, caps.TranscriptTailChars)
			}
		}
		c.PendingQuestion = pendingQuestion(task.ID, str(run.PendingQuestion))
	}

	if rows, err := manager.ListDecisions(d.Tasks.DB, task.ID, 5); err == nil && len(rows) > 0 {
		lines := []string{"Earlier manager decisions on this task:"}
		for i := len(rows) - 1; i >= 0; i-- { // newest-first from the log; oldest-first to read
			at := rows[i].CreatedAt
			lines = append(lines, fmt.Sprintf("  • %s: %s", when(&at), rows[i].Summary))
		}
		c.Decisions = strings.Join(lines, "\n")
	}
	return c, nil
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func slackEnabled(get func() settings.Settings) bool {
	if get == nil {
		return false
	}
	as, err := agents.ParseSettings(settings.Stringify(get().Doc(), ""))
	return err == nil && as.ExtensionEnabled("slack")
}

// clipHead keeps the head (lead context); max is in UTF-16 units, as JS slices.
func clipHead(s string, max float64) string {
	if float64(daemon.Len16(s)) <= max {
		return s
	}
	return daemon.Head16(s, int(math.Max(0, max))) + "\n…(truncated)"
}

// clipTail keeps the tail (the most recent output).
func clipTail(s string, max float64) string {
	if float64(daemon.Len16(s)) <= max {
		return s
	}
	return "…(truncated)\n" + daemon.Tail16(s, int(math.Max(0, max)))
}

// pendingQuestion renders the AskUserQuestion the agent is blocked on (persisted by the PreToolUse
// hook) with the option numbers `task answer <id> <N>` expects; the TUI appends an "Other" write-in
// as the last slot. "" when there is none or the JSON is corrupt.
func pendingQuestion(taskID int64, raw string) string {
	if raw == "" {
		return ""
	}
	var parsed struct {
		Questions []struct {
			Header      string `json:"header"`
			Question    string `json:"question"`
			MultiSelect bool   `json:"multiSelect"`
			Options     []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
		} `json:"questions"`
	}
	// ponytail: a field of the wrong JSON type drops the question (TS would stringify it); Claude Code's
	// AskUserQuestion schema is strict.
	if json.Unmarshal([]byte(raw), &parsed) != nil || len(parsed.Questions) == 0 {
		return ""
	}
	qs := parsed.Questions
	multi := len(qs) > 1
	head := ">>> PENDING QUESTION — the agent is blocked waiting for an answer"
	if multi {
		head += fmt.Sprintf(" (%d questions)", len(qs))
	}
	out := []string{head + ":"}
	tokens := make([]string, len(qs))
	for qi, q := range qs {
		tag := ""
		if multi {
			tag = fmt.Sprintf("Q%d ", qi+1)
		}
		if q.Header != "" {
			out = append(out, fmt.Sprintf("  %s[%s]", tag, q.Header))
		}
		if q.Question != "" {
			out = append(out, "  "+tag+q.Question)
		}
		for i, o := range q.Options {
			desc := ""
			if o.Description != "" {
				desc = " — " + o.Description
			}
			out = append(out, fmt.Sprintf("     %d. %s%s", i+1, o.Label, desc))
		}
		out = append(out, fmt.Sprintf("     %d. Other (free-text)", len(q.Options)+1))
		if q.MultiSelect {
			out = append(out, "     (multi-select — pick one or more)")
		}
		tokens[qi] = strconv.Itoa(qi + 1)
		if q.MultiSelect {
			tokens[qi] += ",…"
		}
	}
	free1 := len(qs[0].Options) + 1
	switch {
	case multi:
		out = append(out, fmt.Sprintf("  Answer: `stackboard task answer %d %s` — one token per question; comma-list a multi-select. "+
			`For an "Other" pick, use its slot number and add `+"`"+`--text "Q=your text"`+"`"+` (Q = the question number).`, taskID, strings.Join(tokens, " ")))
	case qs[0].MultiSelect:
		out = append(out, fmt.Sprintf("  Answer: `stackboard task answer %d <N[,N…]>` — multi-select; include %d for \"Other\" and add `--text \"…\"`.", taskID, free1))
	default:
		out = append(out, fmt.Sprintf("  Answer: `stackboard task answer %d <N>` (or %d for \"Other\" with `--text \"…\"`).", taskID, free1))
	}
	return strings.Join(out, "\n")
}

// when is new Date(s*1000).toLocaleString(), "—" for none.
func when(unixSec *int64) string {
	if unixSec == nil || *unixSec == 0 {
		return "—"
	}
	return localeString(time.Unix(*unixSec, 0), hostLocale())
}

// hostLocale is the locale ICU would default to: LC_ALL, then LC_MESSAGES, then LANG.
func hostLocale() string {
	for _, k := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}

// localeString is Node's default Date#toLocaleString for the host locale.
// ponytail: en-CA, the root locale (C/POSIX/unset) and en-US for everything else — it is prompt text
// for an LLM, so another locale's exact ICU pattern is not worth a table.
func localeString(t time.Time, locale string) string {
	tag, _, _ := strings.Cut(locale, ".")
	switch tag {
	case "en_CA", "en-CA":
		return t.Format("2006-01-02, 3:04:05 ") + map[bool]string{true: "a.m.", false: "p.m."}[t.Hour() < 12]
	case "", "C", "POSIX":
		return t.Format("2006-01-02 3:04:05 PM")
	}
	return t.Format("1/2/2006, 3:04:05 PM")
}
