package cli

import (
	"io"
	"math"
	"sort"
	"strings"
	"time"
)

// taskColumns are the board's columns in lane order — lib/columns.ts COLUMNS (the TS CLI's copy).
// `task list` groups and validates --column by them.
var taskColumns = [][2]string{
	{"backlog", "Backlog"},
	{"in_progress", "In Progress"},
	{"awaiting_feedback", "Awaiting Answers"},
	{"in_review", "In Review"},
	{"pending_done", "Pending Done"},
	{"awaiting_user_action", "Awaiting User Action"},
	{"blocked", "Blocked"},
	{"in_testing", "In Testing"},
	{"done", "Done"},
}

func columnIDs() []string {
	ids := make([]string, len(taskColumns))
	for i, c := range taskColumns {
		ids[i] = c[0]
	}
	return ids
}

// cliSettableColumns are the columns `task status` may MOVE a task into. in_progress happens on its
// own (the agent working, or a reply through the task's own UserPromptSubmit hook), done is the
// user's drag alone, and backlog is the pre-work inbox — none is a manual destination.
var cliSettableColumns = []string{"awaiting_feedback", "in_review", "pending_done", "awaiting_user_action", "blocked", "in_testing"}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// judgeModeCode: judge_enabled is tri-state in the row (0 off / 1 default / 2 on) and v2 decodes it
// to a mode; re-encoded so --json keeps the field the CLI has always shipped.
var judgeModeCode = map[string]float64{"off": 0, "default": 1, "on": 2}

// fromV2Task is the task with its timestamps back in unix seconds and judge_enabled re-encoded.
func fromV2Task(t any) *Obj {
	src, _ := t.(*Obj)
	if src == nil {
		src = obj()
	}
	o := src.Clone()
	code := 1.0
	if m, ok := o.Get("judge_mode").(string); ok {
		if v, ok := judgeModeCode[m]; ok {
			code = v
		}
	}
	o.Set("judge_enabled", code)
	for _, k := range []string{"judge_last_at", "first_in_progress_at", "done_at", "created_at", "updated_at"} {
		o.Set(k, toSecs(getU(src, k)))
	}
	return o
}

func fromV2Run(r any) *Obj {
	src, _ := r.(*Obj)
	if src == nil {
		src = obj()
	}
	o := src.Clone()
	for _, k := range []string{"started_at", "ended_at", "last_activity_at", "compacted_at", "cleared_at"} {
		o.Set(k, toSecs(getU(src, k)))
	}
	return o
}

// taskPayload is {task, latestRun, cacheExpired} — what the legacy GET /api/tasks/{id} returned. v2
// splits it: a run is its own resource, and cache expiry derives from the run's last turn and the
// settings TTL (lib/cache_expiry isCacheExpired — the same predicate).
func (c *cli) taskPayload(id string) *Obj {
	task := c.api("GET", "/api/v2/tasks/"+id, nil)
	runs := c.api("GET", "/api/v2/runs?task_id="+id+"&limit=1", nil)
	var latest any
	if rs := items(get(runs, "items")); len(rs) > 0 {
		latest = fromV2Run(rs[0])
	}
	ttl := 0.0
	if v := get(c.serverSettings(), "terminal", "prompt_cache_ttl_sec"); v != nil {
		ttl = num(v)
	}
	last := get(latest, "last_activity_at")
	expired := truthy(last) && ttl > 0 && float64(time.Now().UnixMilli())/1000-num(last) >= ttl
	return obj("task", fromV2Task(task), "latestRun", latest, "cacheExpired", expired)
}

func (c *cli) printTaskSummary(p *Obj) {
	task, run := p.Get("task"), p.Get("latestRun")
	c.log(c.bold("Task #"+jsStr(get(task, "id"))) + "  " + c.cyan(jsStr(or(get(task, "jira_key"), ""))) + "  " + c.bold(truncate(strOr(getU(task, "title"), ""), 70)))
	col := jsStr(getU(task, "column_id"))
	if get(task, "column_id") == "in_progress" && truthy(get(task, "first_in_progress_at")) {
		col += "  " + c.dim("(in progress since "+relTime(get(task, "first_in_progress_at"))+")")
	}
	c.log("  " + c.dim("column:") + "  " + col)
	if s := get(task, "claude_session_id"); truthy(s) {
		c.log("  " + c.dim("session:") + " " + jsStr(s))
	}
	judge := "disabled"
	if truthy(get(task, "judge_enabled")) {
		judge = "enabled"
	}
	c.log("  " + c.dim("judge:") + "   " + judge)
	if run != nil {
		st := c.dim(get(run, "status"))
		if get(run, "status") == "running" {
			st = c.green(get(run, "status"))
		}
		tok := "—"
		if ct := get(run, "context_tokens"); truthy(ct) {
			tok = jsNumberString(math.Floor(num(ct)/1000+0.5)) + "k ctx"
		}
		c.log("  " + c.dim("run:") + "     #" + jsStr(get(run, "id")) + " " + st + " · " + tok + " · last activity " + relTime(get(run, "last_activity_at")))
	} else {
		c.log("  " + c.dim("run:") + "     " + c.dim("none yet"))
	}
	if ws := items(get(task, "workspaces")); len(ws) > 0 {
		c.log("  " + c.dim("dirs:"))
		for _, w := range ws {
			primary := ""
			if truthy(get(w, "is_primary")) {
				primary = c.green(" (primary)")
			}
			where := or(get(w, "worktree_path"), or(get(w, "repo_path"), c.dim("(repo root)")))
			c.log("    • " + jsStr(or(get(w, "repo_name"), "repo")) + "  " + c.dim(or(get(w, "branch_name"), "")) + "  " + jsStr(where) + primary)
		}
	}
}

// ── task list ─────────────────────────────────────────────────────────────

func taskRepos(t any) []any {
	seen := map[string]bool{}
	out := []any{}
	for _, w := range items(get(t, "workspaces")) {
		n := get(w, "repo_name")
		if !truthy(n) || seen[jsStr(n)] {
			continue
		}
		seen[jsStr(n)] = true
		out = append(out, n)
	}
	return out
}

// taskWhen is the one "when" that matters for the column: done → finished, in progress → running for.
func taskWhen(t any) string {
	switch {
	case get(t, "column_id") == "done" && truthy(get(t, "done_at")):
		return "done " + relTime(get(t, "done_at"))
	case get(t, "column_id") == "in_progress" && truthy(get(t, "first_in_progress_at")):
		return "in progress since " + relTime(get(t, "first_in_progress_at"))
	}
	return "updated " + relTime(get(t, "updated_at"))
}

// projectTask is the lean --json row: what an agent needs to write a summary, without the heavy
// description / queued-message / launcher columns. The session's name is often the real topic.
func projectTask(t any) *Obj {
	nn := func(v any) any { // ?? null
		if v == undefined {
			return nil
		}
		return v
	}
	return obj(
		"id", getU(t, "id"),
		"jiraKey", getU(t, "jira_key"),
		"title", getU(t, "title"),
		"column", getU(t, "column_id"),
		"assigneeEmail", getU(t, "jira_assignee_email"),
		"issueType", getU(t, "jira_issue_type"),
		"repos", taskRepos(t),
		"session", nn(getU(t, "claude_session_id")),
		"lastPrompt", nn(getU(t, "last_user_prompt")),
		"createdAt", getU(t, "created_at"),
		"firstInProgressAt", getU(t, "first_in_progress_at"),
		"doneAt", getU(t, "done_at"),
		"updatedAt", getU(t, "updated_at"),
	)
}

func (c *cli) taskRow(t any) string {
	id := c.dim(padEnd("#"+jsStr(get(t, "id")), 5))
	key := c.cyan(padEnd(jsStr(or(get(t, "jira_key"), "—")), 11))
	title := padEnd(truncate(strOr(getU(t, "title"), ""), 54), 54)
	var names []string
	for i, r := range taskRepos(t) {
		if i == 2 {
			break
		}
		names = append(names, jsStr(r))
	}
	repos := ""
	if len(names) > 0 {
		repos = c.dim("  · " + strings.Join(names, ", "))
	}
	return "  " + id + " " + key + " " + title + "  " + c.dim(taskWhen(t)) + repos
}

func (c *cli) cmdTaskList() {
	var rows []any
	for _, t := range items(get(c.api("GET", "/api/v2/tasks", nil), "items")) {
		rows = append(rows, fromV2Task(t))
	}

	// Scoped to the configured Jira assignee unless --all. With Jira off there is no "mine": all, unsaid.
	scope := "mine"
	if c.on("all") {
		scope = "all"
	} else {
		jiraOff := c.offExtensions()["jira"]
		mine := ""
		if !jiraOff {
			if e := get(c.serverSettings(), "jira", "email"); truthy(e) {
				mine = strings.ToLower(jsStr(e))
			}
		}
		if mine != "" {
			rows = filter(rows, func(t any) bool { return strings.ToLower(jsStr(or(get(t, "jira_assignee_email"), ""))) == mine })
		} else if !c.jsonOut && !jiraOff {
			c.log(c.dim("no Jira email configured — showing all tasks (pass --all to silence)"))
		}
	}

	col, hasCol := c.flags["column"]
	if !hasCol {
		col, hasCol = c.flags["col"]
	}
	if hasCol {
		s, ok := col.(string)
		if !ok || !contains(columnIDs(), s) {
			c.fail("--column needs one of: " + strings.Join(columnIDs(), ", "))
		}
		rows = filter(rows, func(t any) bool { return get(t, "column_id") == s })
	}

	// Completed within a window — the lever for a weekly summary. Implies Done (done_at is set only
	// while a task sits there).
	var doneSince any
	if ds, ok := c.flags["done-since"]; ok {
		secs, ok := parseWindow(jsStr(ds))
		if !ok {
			c.fail(`bad --done-since "` + jsStr(ds) + `" — use e.g. 7d, 48h, 2w`)
		}
		doneSince = secs
		cutoff := math.Floor(float64(time.Now().UnixMilli())/1000) - secs
		rows = filter(rows, func(t any) bool {
			d := get(t, "done_at")
			return d != nil && num(d) >= cutoff
		})
	}

	key := "updated_at"
	if doneSince != nil {
		key = "done_at"
	}
	sortKey := func(t any) float64 {
		if v := get(t, key); v != nil {
			return num(v)
		}
		return 0
	}
	sort.SliceStable(rows, func(i, j int) bool { return sortKey(rows[i]) > sortKey(rows[j]) })

	if truthy(c.flag("limit")) {
		rows = sliceN(rows, jsNumber(c.flag("limit")))
	}

	if c.jsonOut {
		var colOut any
		if s, ok := col.(string); ok {
			colOut = s
		}
		tasks := []any{}
		for _, t := range rows {
			tasks = append(tasks, projectTask(t))
		}
		c.printJSON(obj("count", len(rows), "scope", scope, "filter", obj("column", colOut, "doneSinceSec", doneSince), "tasks", tasks))
		return
	}
	if len(rows) == 0 {
		c.log(c.dim("no matching tasks"))
		return
	}

	// A grouped board only when nothing narrowed the set; otherwise a flat ranked list.
	if !hasCol && doneSince == nil {
		byCol := map[string][]any{}
		var order []string
		for _, t := range rows {
			id := jsStr(getU(t, "column_id"))
			if _, ok := byCol[id]; !ok {
				order = append(order, id)
			}
			byCol[id] = append(byCol[id], t)
		}
		group := func(label string, g []any) {
			c.log("\n" + c.bold(label) + " " + c.dim("("+itoa(len(g))+")"))
			for _, t := range g {
				c.log(c.taskRow(t))
			}
		}
		for _, tc := range taskColumns {
			if g := byCol[tc[0]]; len(g) > 0 {
				group(tc[1], g)
			}
		}
		for _, id := range order { // any column not in the canonical list — never drop a row
			if !contains(columnIDs(), id) {
				group(id, byCol[id])
			}
		}
	} else {
		for _, t := range rows {
			c.log(c.taskRow(t))
		}
	}
	where := ""
	if doneSince != nil {
		where = " · done in last " + jsStr(c.flag("done-since"))
	}
	plural := "s"
	if len(rows) == 1 {
		plural = ""
	}
	c.log(c.dim("\n" + itoa(len(rows)) + " task" + plural + " (" + scope + ")" + where))
}

// ── task show / conversation / pr / ci ────────────────────────────────────

func (c *cli) cmdTaskShow(id string) {
	if id == "" {
		c.fail("usage: stackboard task show <id>")
	}
	p := c.taskPayload(id)
	if c.jsonOut {
		c.printJSON(p)
		return
	}
	c.printTaskSummary(p)
}

// runFlag is --run as a number, or 0 when absent / not one (`flags.run ? Number(flags.run) : null`).
func (c *cli) runFlag() any {
	if !truthy(c.flag("run")) {
		return nil
	}
	n := jsNumber(c.flag("run"))
	if math.IsNaN(n) || n == 0 {
		return nil
	}
	return n
}

// latestRunID is --run, else the task's latest run (failing when there is none).
func (c *cli) latestRunID(id string) any {
	if r := c.runFlag(); r != nil {
		return r
	}
	p := c.taskPayload(id)
	if p.Get("latestRun") == nil {
		c.fail("task #" + id + " has no runs yet")
	}
	return get(p.Get("latestRun"), "id")
}

func (c *cli) cmdTaskConversation(id string) {
	if id == "" {
		c.fail("usage: stackboard task conversation <id>")
	}
	runID := c.latestRunID(id)
	rid := jsStr(runID)
	// Default: the server replays the PTY stream through a headless terminal and answers the flattened
	// screen; --raw is the escape stream (useful only piped into a terminal).
	path, field := "/api/runs/"+rid+"/buffer?format=text", "text"
	if c.on("raw") {
		path, field = "/api/runs/"+rid+"/buffer", "data"
	}
	buf := c.api("GET", path, nil)
	if c.jsonOut {
		o := obj("runId", runID)
		if b, ok := buf.(*Obj); ok {
			for _, k := range b.Keys() {
				o.Set(k, b.Get(k))
			}
		}
		c.printJSON(o)
		return
	}
	body := get(buf, field)
	if !truthy(body) {
		c.log(c.noBufferMsg(rid))
		return
	}
	state := "idle"
	if truthy(get(buf, "running")) {
		state = c.green("running")
	}
	c.log(c.dim("── run #" + rid + " " + state + " ──"))
	if field == "data" {
		s := jsStr(body)
		c.write(s)
		if !strings.HasSuffix(s, "\n") {
			c.write("\n")
		}
		return
	}
	c.log(jsStr(body))
}

func (c *cli) noBufferMsg(runID string) string {
	return c.dim("no live buffer for run #" + runID + " (session not currently in memory — start/resume it from the board to view the transcript)")
}

type ciStatus struct{ prs, runs []any }

// fetchCiStatus is GET …/ci in the camelCase shape the CLI has always printed.
func (c *cli) fetchCiStatus(id string) ciStatus {
	ci := c.api("GET", "/api/v2/tasks/"+id+"/ci", nil)
	var out ciStatus
	for _, p := range items(get(ci, "prs")) {
		out.prs = append(out.prs, obj(
			"url", getU(p, "url"),
			"number", getU(p, "number"),
			"title", getU(p, "title"),
			"state", getU(p, "state"),
			"reviewDecision", getU(p, "review_decision"),
			"mergeable", getU(p, "mergeable"),
			"checks", getU(p, "checks"),
			"askReviewPosted", getU(p, "ask_review_posted"),
			"askReviewSlackUrl", getU(p, "ask_review_slack_url"),
			"askReviewChannel", getU(p, "ask_review_channel"),
		))
	}
	for _, r := range items(get(ci, "runs")) {
		// The poller stores gh's ISO instant; v2 ships it as epoch ms.
		var created any
		if v := getU(r, "created_at"); !isNullish(v) {
			created = isoString(time.UnixMilli(int64(num(v))))
		}
		out.runs = append(out.runs, obj(
			"url", getU(r, "url"),
			"status", getU(r, "status"),
			"conclusion", getU(r, "conclusion"),
			"name", getU(r, "name"),
			"workflowName", getU(r, "workflow_name"),
			"createdAt", created,
		))
	}
	return out
}

func (c *cli) checkCounts(passed, failed, pending float64) string {
	f, q := c.dim("✗0"), c.dim("⧖0")
	if truthy(failed) {
		f = c.red("✗" + jsStr(failed))
	}
	if truthy(pending) {
		q = c.yellow("⧖" + jsStr(pending))
	}
	return c.green("✓"+jsStr(passed)) + " " + f + " " + q
}

func (c *cli) cmdTaskPr(id string) {
	if id == "" {
		c.fail("usage: stackboard task pr <id>")
	}
	ci := c.fetchCiStatus(id)
	if c.jsonOut {
		c.printJSON(orEmpty(ci.prs))
		return
	}
	if len(ci.prs) == 0 {
		c.log(c.dim("no PRs linked to this task"))
		return
	}
	for _, p := range ci.prs {
		n := "(unpolled)"
		if truthy(get(p, "number")) {
			n = "#" + jsStr(get(p, "number"))
		}
		state := c.dim("?")
		if s := get(p, "state"); truthy(s) {
			state = c.stateColor(s)(s)
		}
		ch := get(p, "checks")
		c.log(c.bold(n) + "  " + state + "  " + c.dim("review:") + jsStr(or(get(p, "reviewDecision"), "—")) + "  " +
			c.dim("merge:") + jsStr(or(get(p, "mergeable"), "—")) + "  " +
			c.checkCounts(num(get(ch, "passed")), num(get(ch, "failed")), num(get(ch, "pending"))))
		c.log("  " + truncate(jsStr(or(get(p, "title"), "")), 70))
		c.log("  " + c.dim(getU(p, "url")))
		if truthy(get(p, "askReviewPosted")) {
			in := ""
			if ch := get(p, "askReviewChannel"); truthy(ch) {
				in = " in " + jsStr(ch)
			}
			c.log("  " + c.dim("review requested"+in))
		}
	}
}

func (c *cli) stateColor(state any) func(any) string {
	switch strings.ToUpper(jsStr(state)) {
	case "OPEN":
		return c.green
	case "MERGED":
		return c.magenta
	case "CLOSED":
		return c.red
	}
	return jsStr
}

func (c *cli) cmdTaskCi(id string) {
	if id == "" {
		c.fail("usage: stackboard task ci <id>")
	}
	ci := c.fetchCiStatus(id)
	if c.jsonOut {
		c.printJSON(orEmpty(ci.runs))
		return
	}
	var p, f, q float64
	for _, pr := range ci.prs {
		ch := get(pr, "checks")
		p, f, q = p+num(get(ch, "passed")), f+num(get(ch, "failed")), q+num(get(ch, "pending"))
	}
	plural := "s"
	if len(ci.prs) == 1 {
		plural = ""
	}
	c.log(c.dim("checks:") + " " + c.checkCounts(p, f, q) + "  " + c.dim("(across "+itoa(len(ci.prs))+" PR"+plural+")"))
	if len(ci.runs) == 0 {
		c.log(c.dim("no workflow runs linked"))
		return
	}
	c.log(c.dim("workflow runs:"))
	for _, r := range ci.runs {
		concl := jsStr(or(get(r, "conclusion"), or(get(r, "status"), "?")))
		color := c.yellow
		switch concl {
		case "success":
			color = c.green
		case "failure":
			color = c.red
		}
		c.log("  " + color(padEnd(concl, 10)) + " " + jsStr(or(get(r, "workflowName"), or(get(r, "name"), ""))) + "  " + c.dim(getU(r, "url")))
	}
}

// ── task create / status / inject / decision ──────────────────────────────

// cmdTaskCreate creates a task, optionally attaching a repo (registered on the fly — addRepo is
// idempotent) and starting a session. Without --worktree the workspace runs in the repo root.
func (c *cli) cmdTaskCreate(titleParts []string) {
	title := strings.TrimSpace(strings.Join(titleParts, " "))
	if title == "" {
		c.fail("usage: stackboard task create <title…> [--repo <path>] [--worktree] [--start]")
	}
	repoPath, hasRepo := c.flagStr("repo")
	body := obj("title", title, "repo_ids", []any{}, "no_worktree_repo_ids", []any{})
	if hasRepo {
		repo := c.api("POST", "/api/v2/repos", obj("path", repoPath))
		body.Set("repo_ids", []any{get(repo, "id")})
		if !c.on("worktree") {
			body.Set("no_worktree_repo_ids", []any{get(repo, "id")})
		}
	} else if c.on("start") {
		c.fail("--start needs a repo to run in — pass --repo <path>")
	}
	task := fromV2Task(c.api("POST", "/api/v2/tasks", body))
	var runID any
	if c.on("start") {
		run := c.api("POST", "/api/v2/tasks/"+jsStr(task.Get("id"))+"/start", nil)
		runID = get(run, "id")
	}
	if c.jsonOut {
		c.printJSON(obj("task", task, "runId", runID))
		return
	}
	where := ""
	if hasRepo {
		mode := "repo root"
		if c.on("worktree") {
			mode = "worktree"
		}
		where = c.dim(" · " + mode + " @ " + repoPath)
	}
	c.log(c.green("created") + " task #" + jsStr(task.Get("id")) + " " + c.bold(title) + where)
	if truthy(runID) {
		c.log(c.green("started") + " " + c.dim("session — run #"+jsStr(runID)))
	}
}

// cmdTaskStatus shows the column (no column given — so a Manager reads state before deciding), or
// moves the task there. A reason stamps the "Manager: <reason>" verdict when run inside a Manager PTY.
func (c *cli) cmdTaskStatus(id, column string, reasonParts []string) {
	if id == "" {
		c.fail("usage: stackboard task status <id> <column> [reason…]")
	}
	if column == "" {
		cur := get(c.taskPayload(id), "task", "column_id")
		if cur == nil {
			cur = "?"
		}
		if c.jsonOut {
			c.log(stringify(obj("column", cur), false))
			return
		}
		c.log("task #" + id + " column: " + c.bold(cur))
		c.log(c.dim("set with: stackboard task status " + id + " <" + strings.Join(cliSettableColumns, "|") + "> [reason…]"))
		return
	}
	if !contains(cliSettableColumns, column) {
		if contains(columnIDs(), column) {
			c.fail(`can't set "` + column + `" from the CLI — in_progress, done and backlog are off-limits ` +
				`(in_progress happens on its own when you reply; only the user drags to done). ` +
				`Use one of: ` + strings.Join(cliSettableColumns, ", "))
		}
		c.fail(`unknown column "` + column + `" — one of: ` + strings.Join(cliSettableColumns, ", "))
	}
	reason := strings.TrimSpace(strings.Join(reasonParts, " "))
	body := obj("column_id", column)
	if reason != "" {
		body.Set("column_reason", reason)
	}
	c.api("PATCH", "/api/v2/tasks/"+id, body)
	if c.jsonOut {
		c.log(stringify(obj("ok", true), false))
		return
	}
	line := c.green("moved") + " task #" + id + " → " + c.bold(column)
	if reason != "" {
		line += " " + c.dim("(Manager: "+reason+")")
	}
	c.log(line)
}

func (c *cli) readStdin() string {
	b, _ := io.ReadAll(c.in)
	return strings.TrimSpace(string(b))
}

func (c *cli) cmdTaskInject(id string, promptParts []string) {
	if id == "" {
		c.fail("usage: stackboard task inject <id> <prompt…>  (or --stdin)")
	}
	message := strings.TrimSpace(strings.Join(promptParts, " "))
	if c.on("stdin") {
		message = c.readStdin()
	}
	if message == "" {
		c.fail("empty prompt — pass text after the id, or pipe it with --stdin")
	}
	// --inject-only (or STACKBOARD_INJECT_ONLY, which a Manager session sets) pastes into the task's
	// composer UNSENT for review, instead of queuing it for auto-send when the task next goes idle.
	injectOnly := c.on("inject-only") || c.env("STACKBOARD_INJECT_ONLY") != ""
	q := c.api("POST", "/api/v2/tasks/"+id+"/queue", obj("message", message, "inject_only", injectOnly))
	// v2 always reports `injected`; the ack carries the key only when the paste actually landed.
	r := obj("ok", true)
	if truthy(get(q, "injected")) {
		r.Set("injected", true)
	}
	r.Set("messages", getU(q, "messages"))
	if c.jsonOut {
		c.printJSON(r)
		return
	}
	if r.Has("injected") {
		c.log(c.green("injected") + " into task #" + id + " — " + c.dim("pasted into the composer, not sent (review and submit it there)."))
		return
	}
	n := len(items(r.Get("messages")))
	plural := "s"
	if n == 1 {
		plural = ""
	}
	c.log(c.green("queued") + " for task #" + id + " — " + itoa(n) + " message" + plural + " pending. " +
		c.dim("auto-sends when the agent is idle (or use the board's “Send now”)."))
}

func (c *cli) cmdTaskDecision(id string, parts []string) {
	if id == "" {
		c.fail("usage: stackboard task decision <id> <summary…>  (or --stdin)")
	}
	summary := strings.TrimSpace(strings.Join(parts, " "))
	if c.on("stdin") {
		summary = c.readStdin()
	}
	if summary == "" { // no summary → list the decisions already logged
		decisions := []any{}
		for _, d := range items(get(c.api("GET", "/api/v2/tasks/"+id+"/decisions", nil), "items")) {
			o := d.(*Obj).Clone()
			o.Set("created_at", toSecs(getU(d, "created_at")))
			decisions = append(decisions, o)
		}
		if c.jsonOut {
			c.printJSON(obj("decisions", decisions))
			return
		}
		if len(decisions) == 0 {
			c.log(c.dim("no manager decisions on task #" + id))
			return
		}
		c.log(c.bold("Manager decisions · task #" + id))
		for _, d := range decisions {
			c.log("  " + c.dim(relTime(get(d, "created_at"))) + "  " + jsStr(getU(d, "summary")))
		}
		return
	}
	body := obj("summary", summary)
	if truthy(c.flag("notif")) {
		body.Set("notification_id", jsNumber(c.flag("notif")))
	}
	d := c.api("POST", "/api/v2/tasks/"+id+"/decisions", body)
	dec, _ := d.(*Obj)
	if dec == nil {
		dec = obj()
	}
	dec = dec.Clone()
	dec.Set("created_at", toSecs(getU(d, "created_at")))
	if c.jsonOut {
		c.printJSON(obj("decision", dec))
		return
	}
	c.log(c.green("recorded decision") + " on task #" + id + " — " + c.dim("shown on its detail page."))
}
