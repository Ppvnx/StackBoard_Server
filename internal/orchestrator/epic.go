package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// An epic's two task-level surfaces: the integration PR (epic/<KEY> → base, one per repo) and the IRE
// summary (lib/ireSummary.ts) — a detached job that summarises every child, then synthesises trends,
// discussion points and action items into the epic's pastebin.

// OneShotRequest is one one-shot LLM call (internal/oneshot).
type OneShotRequest struct {
	AgentID      string
	TaskID       int64
	System, User string
	Launcher     string
	MaxTokens    int
	Timeout      time.Duration
}

func (o *Orchestrator) requireTask(r *http.Request) (*tasks.Task, error) {
	id, err := tasks.TaskIDFrom(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	t := o.task(id)
	if t == nil {
		return nil, api.NotFound(fmt.Sprintf("task %d", id))
	}
	return t, nil
}

func (o *Orchestrator) requireEpic(r *http.Request) (*tasks.Task, error) {
	t, err := o.requireTask(r)
	if err != nil {
		return nil, err
	}
	if t.JiraIssueType == nil || strings.ToLower(*t.JiraIssueType) != "epic" {
		return nil, api.Invalid(fmt.Sprintf("task %d is not an epic", t.ID), nil)
	}
	return t, nil
}

// ── integration PR ────────────────────────────────────────────────────────

var prURLRe = regexp.MustCompile(`https?://\S+/pull/\d+`)

type wireIntegrationResult struct {
	RepoName string  `json:"repo_name"`
	URL      *string `json:"url"`
	Error    *string `json:"error"`
}

// integrationPRRoute is openTaskIntegrationPr: per distinct repo of the children's primary workspaces,
// ensure the epic branch and open (or find) its PR to the base. One repo's failure is its own row.
func (o *Orchestrator) integrationPRRoute(r *http.Request) (any, error) {
	epic, err := o.requireTask(r)
	if err != nil {
		return nil, err
	}
	branch := ""
	if epic.IntegrationBranch != nil {
		branch = jsTrim(*epic.IntegrationBranch)
	}
	if branch == "" {
		return nil, api.Invalid("integration branch not enabled for this epic", nil)
	}
	kids := o.children(epic.JiraKey)
	var repoIDs []int64
	for _, c := range kids {
		if ws := primaryWS(c); ws != nil && !slices.Contains(repoIDs, ws.RepoID) {
			repoIDs = append(repoIDs, ws.RepoID)
		}
	}
	if len(repoIDs) == 0 {
		return nil, api.Invalid("no child tasks with a repo under this epic yet", nil)
	}
	lines := []string{"Integration PR aggregating this epic's child tasks:", ""}
	for _, c := range kids {
		var urls []string
		for _, pr := range o.taskPRs(c.ID) {
			urls = append(urls, pr.URL)
		}
		suffix := ""
		if len(urls) > 0 {
			suffix = " — " + strings.Join(urls, ", ")
		}
		lines = append(lines, "- ["+c.JiraKey+"] "+c.Title+suffix)
	}
	body := strings.Join(lines, "\n")
	items := []wireIntegrationResult{}
	for _, id := range repoIDs {
		rp := o.repo(id)
		if rp == nil {
			continue
		}
		url, err := func() (string, error) {
			if err := ensureEpicBranch(rp.Path, branch, rp.DefaultBase); err != nil {
				return "", err
			}
			return openPR(rp.Path, rp.DefaultBase, branch, epic.JiraKey+": "+epic.Title, body)
		}()
		if err != nil {
			msg := err.Error()
			items = append(items, wireIntegrationResult{RepoName: rp.Name, Error: &msg})
			continue
		}
		_, _ = o.d.Tasks.RecordTaskPR(bg, epic.ID, url)
		items = append(items, wireIntegrationResult{RepoName: rp.Name, URL: &url})
	}
	return api.Items(items), nil
}

// openPR creates the head→base PR, or answers the open one already up (idempotent).
func openPR(cwd, base, head, title, body string) (string, error) {
	if out, err := run(cwd, nil, 30*time.Second, "gh", "pr", "create", "--base", base, "--head", head, "--title", title, "--body", body); err == nil {
		if u := prURLRe.FindString(out); u != "" {
			return u, nil
		}
	}
	out, err := run(cwd, nil, 20*time.Second, "gh", "pr", "list", "--head", head, "--base", base, "--state", "open", "--json", "url", "--limit", "1")
	if err != nil {
		return "", err
	}
	var rows []struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		return "", err
	}
	if len(rows) > 0 && rows[0].URL != "" {
		return rows[0].URL, nil
	}
	return "", errors.New("gh pr create failed and no existing PR found")
}

// ── the IRE summary job ───────────────────────────────────────────────────

type ireJob struct {
	status     string // running | done | error
	startedAt  int64  // ms
	finishedAt int64
	err        string
}

var ireMu sync.Mutex // guards Orchestrator.ire

func (o *Orchestrator) ireState(taskID int64) any {
	ireMu.Lock()
	job := o.ire[taskID]
	state := map[string]any{"task_id": taskID, "status": "idle", "error": nil, "started_at": nil}
	if job != nil {
		state["status"], state["started_at"] = job.status, job.startedAt
		if job.err != "" {
			state["error"] = job.err
		}
	}
	ireMu.Unlock()
	pb, _ := o.d.Tasks.Pastebin(bg, taskID)
	state["summary"] = pb
	return state
}

func (o *Orchestrator) ireStateRoute(r *http.Request) (any, error) {
	epic, err := o.requireEpic(r)
	if err != nil {
		return nil, err
	}
	return o.ireState(epic.ID), nil
}

// ireStartRoute starts (or joins) the detached run; the result lands on the pastebin.
func (o *Orchestrator) ireStartRoute(r *http.Request) (any, error) {
	epic, err := o.requireEpic(r)
	if err != nil {
		return nil, err
	}
	ireMu.Lock()
	if j := o.ire[epic.ID]; j == nil || j.status != "running" {
		job := &ireJob{status: "running", startedAt: o.now().UnixMilli()}
		o.ire[epic.ID] = job
		go func() {
			err := o.generateIRE(context.Background(), epic.ID)
			ireMu.Lock()
			defer ireMu.Unlock()
			job.finishedAt = o.now().UnixMilli()
			if err != nil {
				job.status, job.err = "error", err.Error()
			} else {
				job.status = "done"
			}
		}()
	}
	ireMu.Unlock()
	return o.ireState(epic.ID), nil
}

func (o *Orchestrator) ireJiraCommentRoute(r *http.Request) (any, error) {
	epic, err := o.requireEpic(r)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(epic.JiraKey, "SB-") {
		return nil, api.Invalid(epic.JiraKey+" is a local key — it has no Jira issue", nil)
	}
	md, _ := o.d.Tasks.Pastebin(r.Context(), epic.ID)
	if jsTrim(md) == "" {
		return nil, api.Invalid("no summary yet — generate one first", nil)
	}
	if o.d.PostJiraComment == nil {
		return nil, api.Invalid("Jira is not configured", nil)
	}
	ok, err := o.d.PostJiraComment(r.Context(), epic.JiraKey, md)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, api.Invalid("Jira is not configured", nil)
	}
	var url *string
	if host := strings.TrimSuffix(o.view().Jira.Host, "/"); host != "" {
		u := host + "/browse/" + epic.JiraKey
		url = &u
	}
	return map[string]any{"jira_key": epic.JiraKey, "url": url}, nil
}

var columnLabels = map[string]string{
	"backlog": "Backlog", "in_progress": "In Progress", "awaiting_feedback": "Awaiting Answers",
	"in_review": "In Review", "pending_done": "Pending Done", "awaiting_user_action": "Awaiting User Action",
	"blocked": "Blocked", "in_testing": "In Testing", "done": "Done", "obsolete": "Obsolete",
}

func (o *Orchestrator) oneShot(ctx context.Context, req OneShotRequest) string {
	if o.d.OneShot == nil {
		return ""
	}
	text, err := o.d.OneShot(ctx, req)
	if err != nil {
		return ""
	}
	return text
}

// generateIRE is generateIreSummary. Each child is summarised (in parallel; a failed call falls back to
// its title), the Slack/Jira/PR links come from our own data — never the model — and a synthesis pass
// distills trends, discussion points and action items (the ===TRENDS=== / ===DISCUSSION=== / ===ACTIONS===
// delimiters are the contract). ponytail: the synthesis always runs as the API one-shot; the TS host's
// tool-using CLI agent in the repos (to drop already-implemented action items) is not ported.
func (o *Orchestrator) generateIRE(ctx context.Context, epicID int64) error {
	epic := o.task(epicID)
	if epic == nil {
		return errors.New("epic not found")
	}
	kids, err := o.d.Tasks.ListByParentKeyWithArchived(ctx, epic.JiraKey)
	if err != nil {
		return err
	}
	sort.SliceStable(kids, func(i, j int) bool { return kids[i].ID < kids[j].ID })
	if len(kids) == 0 {
		_, err := o.d.Tasks.SetPastebin(bg, epicID, "# Trends\n\nNo tasks are filed under this epic yet.\n\n# Discussion points\n\nNone.\n\n# Action items\n\nNone.\n")
		return err
	}
	jiraHost := strings.TrimSuffix(o.view().Jira.Host, "/")
	as := o.agentSettings()
	var perTask, synth agents.Agent
	for _, a := range agents.ResolveAgents(as) {
		switch a.ID {
		case "ire_per_task":
			perTask = a
		case "ire_synth":
			synth = a
		}
	}
	launcher := func(a agents.Agent) string {
		if a.LauncherName != "" {
			return a.LauncherName
		}
		return agents.JudgeLauncherName(as)
	}
	links, convo := map[string]string{}, map[string]string{}
	if o.d.SlackThreads != nil {
		links, convo = o.d.SlackThreads(ctx, kids)
	}
	type summary struct {
		task   *tasks.Task
		status string
		points []string
	}
	results := make([]summary, len(kids))
	var wg sync.WaitGroup
	for i, t := range kids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status := columnLabels[t.ColumnID]
			if status == "" {
				status = t.ColumnID
			}
			text := o.oneShot(ctx, OneShotRequest{AgentID: perTask.ID, TaskID: t.ID, System: perTask.SystemPrompt,
				User: o.buildTaskContext(t, status, perTask.UserTemplate, convo[t.JiraKey]), Launcher: launcher(perTask),
				MaxTokens: orInt(perTask.MaxTokens, 300), Timeout: time.Duration(orInt(perTask.TimeoutSec, 30)) * time.Second})
			var points []string
			for _, l := range strings.Split(text, "\n") {
				if p := jsTrim(spaceRun.ReplaceAllString(bulletRe.ReplaceAllString(l, ""), " ")); p != "" {
					points = append(points, p)
				}
			}
			if len(points) > 6 {
				points = points[:6]
			}
			if len(points) == 0 {
				points = []string{t.Title}
			}
			results[i] = summary{t, status, points}
		}()
	}
	wg.Wait()
	byKey := map[string]summary{}
	var synthLines []string
	for _, s := range results {
		byKey[s.task.JiraKey] = s
		synthLines = append(synthLines, s.task.JiraKey+" ["+s.status+"] "+s.task.Title+": "+strings.Join(s.points, "; "))
	}
	// taskLinks is one task's Jira, PR and Slack links — from our own data, never the model.
	taskLinks := func(t *tasks.Task) []string {
		parts := []string{t.JiraKey}
		if !strings.HasPrefix(t.JiraKey, "SB-") && jiraHost != "" {
			parts[0] = "[" + t.JiraKey + "](" + jiraHost + "/browse/" + t.JiraKey + ")"
		}
		for _, pr := range o.taskPRs(t.ID) {
			label := "PR"
			if m := pullNum.FindStringSubmatch(pr.URL); m != nil {
				label += " #" + m[1]
			}
			parts = append(parts, "["+label+"]("+pr.URL+")")
		}
		if l := links[t.JiraKey]; l != "" {
			parts = append(parts, "[Slack]("+l+")")
		}
		return parts
	}
	issueBlock := func(name string, ts []*tasks.Task, lines []string) []string {
		out := []string{"## " + name}
		var ls []string
		for _, t := range ts {
			ls = append(ls, taskLinks(t)...)
		}
		if len(ls) > 0 {
			out = append(out, "- Links: "+strings.Join(ls, " · "))
		}
		for _, l := range lines {
			out = append(out, "- "+l)
		}
		return append(out, "")
	}
	synthText := o.oneShot(ctx, OneShotRequest{AgentID: synth.ID, TaskID: epicID, System: synth.SystemPrompt,
		User: strings.ReplaceAll(synth.UserTemplate, "{summaries}", strings.Join(synthLines, "\n")), Launcher: launcher(synth),
		MaxTokens: orInt(synth.MaxTokens, 1500), Timeout: time.Duration(orInt(synth.TimeoutSec, 240)) * time.Second})
	issues, discussion, actions := ParseSynthesis(synthText)
	bullets := func(xs []string) []string {
		if len(xs) == 0 {
			return []string{"None."}
		}
		out := make([]string, len(xs))
		for i, x := range xs {
			out[i] = "- " + x
		}
		return out
	}
	md := []string{"# Trends", ""}
	covered := map[string]bool{}
	for _, is := range issues {
		var ts []*tasks.Task
		for _, k := range is.Keys {
			if s, ok := byKey[k]; ok && !covered[k] {
				covered[k] = true
				ts = append(ts, s.task)
			}
		}
		md = append(md, issueBlock(is.Name, ts, is.Lines)...)
	}
	// A task the synthesis left out (or every task, when it failed) stands as its own issue.
	for _, s := range results {
		if !covered[s.task.JiraKey] {
			md = append(md, issueBlock(s.task.Title, []*tasks.Task{s.task}, s.points)...)
		}
	}
	md = append(md, "# Discussion points", "")
	md = append(md, bullets(discussion)...)
	md = append(md, "", "# Action items", "")
	md = append(md, bullets(actions)...)
	md = append(md, "")
	_, err = o.d.Tasks.SetPastebin(bg, epicID, strings.Join(md, "\n"))
	return err
}

func orInt(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

var (
	bulletRe   = regexp.MustCompile(`^\s*[-*]\s*`)
	leadBullet = regexp.MustCompile(`^[-*]\s*`)
	spaceRun   = regexp.MustCompile(`\s+`)
	pullNum    = regexp.MustCompile(`/pull/(\d+)`)
	keySplit   = regexp.MustCompile(`[\s,]+`)
	ctxSection = regexp.MustCompile(`\{(title|status|repos|description|prs|slack|transcript)\}`)
)

// IreIssue is one grouped issue of the synthesis' TRENDS section.
type IreIssue struct {
	Name  string
	Keys  []string
	Lines []string // Impact / Root cause / Resolution
}

// ParseSynthesis splits the synthesis answer on its delimiters (the contract with ire_synth's prompt);
// TRENDS is a run of "### name" blocks, each with a "Keys:" line and its Impact/Root cause/Resolution.
func ParseSynthesis(text string) (issues []IreIssue, discussion, actions []string) {
	t := strings.ReplaceAll(text, "\r\n", "\n")
	grab := func(start, end string) string {
		s := strings.Index(t, start)
		if s < 0 {
			return ""
		}
		from := s + len(start)
		rest := t[from:]
		if end != "" {
			if e := strings.Index(rest, end); e >= 0 {
				rest = rest[:e]
			}
		}
		return jsTrim(rest)
	}
	toBullets := func(block string) []string {
		var out []string
		for _, l := range strings.Split(block, "\n") {
			if b := jsTrim(leadBullet.ReplaceAllString(l, "")); b != "" {
				out = append(out, b)
			}
		}
		return out
	}
	for _, l := range toBullets(grab("===TRENDS===", "===DISCUSSION===")) {
		switch {
		case strings.HasPrefix(l, "#"):
			issues = append(issues, IreIssue{Name: jsTrim(strings.TrimLeft(l, "#"))})
		case len(issues) == 0:
			// ponytail: text before the first "### " heading is dropped; the prompt forbids it
		case strings.HasPrefix(strings.ToLower(l), "keys:"):
			for _, k := range keySplit.Split(l[len("keys:"):], -1) {
				if k != "" {
					issues[len(issues)-1].Keys = append(issues[len(issues)-1].Keys, k)
				}
			}
		default:
			issues[len(issues)-1].Lines = append(issues[len(issues)-1].Lines, l)
		}
	}
	return issues, toBullets(grab("===DISCUSSION===", "===ACTIONS===")), toBullets(grab("===ACTIONS===", ""))
}

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

func clipHead(s string, max int) string {
	if utf16Len(s) <= max {
		return s
	}
	return clip(s, max) + "\n…(truncated)"
}

func clipTail(s string, max int) string {
	u := utf16.Encode([]rune(s))
	if len(u) <= max {
		return s
	}
	return "…(truncated)\n" + string(utf16.Decode(u[len(u)-max:]))
}

// BuildTaskContext is buildTaskContext for the Jira update queue (lib/ireSummary's one renderer).
func (o *Orchestrator) BuildTaskContext(t *tasks.Task, status, template, slack string) string {
	return o.buildTaskContext(t, status, template, slack)
}

// buildTaskContext renders one child's stage-1 user turn from the per-task template; each placeholder
// is a self-contained section or "". The transcript is the agent's on-disk conversation tail, else its
// live terminal.
func (o *Orchestrator) buildTaskContext(t *tasks.Task, status, template, slack string) string {
	var repoNames []string
	for _, w := range t.Workspaces {
		if w.RepoName != "" {
			repoNames = append(repoNames, w.RepoName)
		}
	}
	sec := map[string]string{"title": t.Title, "status": status}
	if len(repoNames) > 0 {
		sec["repos"] = "Repos: " + strings.Join(repoNames, ", ")
	}
	if d := jsTrim(t.Description); d != "" {
		sec["description"] = "Description:\n" + clipHead(d, 3000)
	}
	if prs, _ := o.d.Tasks.TaskPRDetails(bg, t.ID); len(prs) > 0 {
		var lines []string
		for _, p := range prs {
			num := "?"
			if p.Number != nil {
				num = strconv.FormatInt(*p.Number, 10)
			} else if m := pullNum.FindStringSubmatch(p.URL); m != nil {
				num = m[1]
			}
			st := "open"
			if p.Merged {
				st = "MERGED"
			} else if p.State != nil && *p.State != "" {
				st = *p.State
			}
			title := "(title not captured yet)"
			if p.Title != nil {
				title = *p.Title
			}
			lines = append(lines, "- #"+num+" ["+st+"] "+title)
			if o.d.PRBody != nil {
				if body := jsTrim(o.d.PRBody(bg, p.URL)); body != "" {
					lines = append(lines, clipHead(body, 2000))
				}
			}
		}
		sec["prs"] = "Linked PRs:\n" + strings.Join(lines, "\n")
	}
	if slack != "" {
		sec["slack"] = "Slack discussion:\n" + clipHead(slack, 6000)
	}
	disk := ""
	if ws := primaryWS(t); ws != nil && ws.WorktreePath != nil && *ws.WorktreePath != "" {
		disk = diskTranscriptTail(*ws.WorktreePath, 6000)
	}
	if disk != "" {
		sec["transcript"] = "Agent session transcript (tail):\n" + disk
	} else if o.d.RunText != nil && o.d.Runs != nil {
		if run, err := o.d.Runs.Latest(t.ID); err == nil && run != nil {
			if text := strings.TrimRightFunc(o.d.RunText(run.ID), unicode.IsSpace); text != "" {
				sec["transcript"] = "Agent session transcript (tail):\n" + clipTail(text, 4000)
			}
		}
	}
	out := ctxSection.ReplaceAllStringFunc(template, func(m string) string { return sec[m[1:len(m)-1]] })
	return jsTrim(blankRuns.ReplaceAllString(out, "\n\n"))
}

// ── the on-disk transcript ────────────────────────────────────────────────

type jsonlEntry struct {
	Type    string                 `json:"type"`
	Cwd     any                    `json:"cwd"`
	Message *struct{ Content any } `json:"message"`
}

func readTail(path string, max int64) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", false
	}
	start := st.Size() - max
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return "", false
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// jsonlBelongsToCwd: the LAST line carrying a cwd names this worktree (a file with none matches).
func jsonlBelongsToCwd(path, cwd string) bool {
	text, ok := readTail(path, 64*1024)
	if !ok {
		return false
	}
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		var e jsonlEntry
		if lines[i] == "" || json.Unmarshal([]byte(lines[i]), &e) != nil {
			continue
		}
		if s, ok := e.Cwd.(string); ok {
			return s == cwd
		}
	}
	return true
}

func findTranscript(cwd string) string {
	dir := filepath.Join(paths.ClaudeProjects(), git.EncodeCwd(cwd))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	type cand struct {
		path  string
		mtime time.Time
	}
	var cands []cand
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if info, err := e.Info(); err == nil {
			cands = append(cands, cand{filepath.Join(dir, e.Name()), info.ModTime()})
		}
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].mtime.After(cands[j].mtime) })
	for _, c := range cands {
		if jsonlBelongsToCwd(c.path, cwd) {
			return c.path
		}
	}
	return ""
}

func textBlocks(content any) string {
	if s, ok := content.(string); ok {
		return s
	}
	arr, _ := content.([]any)
	var parts []string
	for _, p := range arr {
		if m, ok := p.(map[string]any); ok && m["type"] == "text" {
			if s, ok := m["text"].(string); ok {
				parts = append(parts, s)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func isRealUserPrompt(content any) bool {
	if _, ok := content.(string); ok {
		return true
	}
	arr, _ := content.([]any)
	for _, p := range arr {
		if m, ok := p.(map[string]any); ok && m["type"] != "tool_result" {
			return true
		}
	}
	return false
}

// diskTranscriptTail: the conversation tail (human prompts + assistant text) from the newest jsonl of
// this worktree, "" when none.
func diskTranscriptTail(cwd string, maxChars int) string {
	path := findTranscript(cwd)
	if path == "" {
		return ""
	}
	text, ok := readTail(path, 256*1024)
	if !ok || text == "" {
		return ""
	}
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > 0 {
		lines = lines[1:] // a mid-file tail starts on a partial line
	}
	var turns []string
	for _, l := range lines {
		var e jsonlEntry
		if json.Unmarshal([]byte(l), &e) != nil {
			continue
		}
		var content any
		if e.Message != nil {
			content = e.Message.Content
		}
		switch {
		case e.Type == "assistant":
			if t := jsTrim(textBlocks(content)); t != "" {
				turns = append(turns, "Assistant: "+t)
			}
		case e.Type == "user" && isRealUserPrompt(content):
			if t := jsTrim(textBlocks(content)); t != "" && !strings.HasPrefix(t, "<") {
				turns = append(turns, "User: "+t)
			}
		}
	}
	return clipTail(strings.Join(turns, "\n"), maxChars)
}
