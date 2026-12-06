//go:build !windows

package conformance

// Deterministic fixtures on the isolated host. Writes go through /api/v2 wherever a v2 write exists;
// the few rows no HTTP route reaches without a network, a repo or a real agent (a live run, a hub
// row with a unique title, a project's contract, a tracked Slack conversation) are written straight
// to SQLite. A live run is a plain `sh` spawned on the test PTY daemon: a real session with a real
// replay buffer that echoes instead of thinking.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// PtyReadyMarker is the first line the fixture PTY prints: an anchor for buffer/replay tests.
const PtyReadyMarker = "STACKBOARD_TEST_PTY_READY"

// EchoScript is SeedRun's default program: announce, then echo back everything written in.
const EchoScript = "printf '%s\\n' " + PtyReadyMarker + "; exec cat"

var seq atomic.Int64

// Uniq is prefix + this process's pid + a counter: unique per process AND per call.
func Uniq(prefix string) string { return fmt.Sprintf("%s%dx%d", prefix, os.Getpid(), seq.Add(1)) }

// SeedRepo registers a repo ("" = H.SeedRepo, a throwaway `git init` repo with no remote).
func SeedRepo(t testing.TB, path string) V {
	t.Helper()
	if path == "" {
		path = H.SeedRepo
	}
	return API(t, "POST", "/api/v2/repos", J{"path": path})
}

// SeedTask creates a task. Attached repos run WITHOUT a worktree (cwd = the repo root), so a fixture
// never provisions — and never garbage-collects — a real worktree.
func SeedTask(t testing.TB, title string, repoIDs ...int64) V {
	t.Helper()
	if repoIDs == nil {
		repoIDs = []int64{}
	}
	return API(t, "POST", "/api/v2/tasks", J{"title": title, "description": "", "repo_ids": repoIDs, "no_worktree_repo_ids": repoIDs})
}

// MoveTask moves a task to a board column.
func MoveTask(t testing.TB, taskID int64, column string) V {
	t.Helper()
	return API(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d", taskID), J{"column_id": column})
}

// SetClaudeSessionID stamps a task's claude_session_id (no route writes it; a real one is minted at
// spawn, and the /clear rename fence is gated on it).
func SetClaudeSessionID(t testing.TB, taskID int64, sessionID string) {
	t.Helper()
	Exec(t, "UPDATE task SET claude_session_id = ? WHERE id = ?", sessionID, taskID)
}

// SeedNotification writes one unread hub row with a title nothing else can produce — not
// POST …/notifications/test, whose constant title the host dedups for 30 s, so two callers would
// share (and un-read each other's) row. taskID/actionItemID 0 = NULL.
func SeedNotification(t testing.TB, taskID, actionItemID int64) (id int64, title string) {
	t.Helper()
	title = Uniq("harness notification ")
	id = Exec(t, "INSERT INTO notification (task_id, type, title, action_item_id) VALUES (?, 'test', ?, ?)", nullID(taskID), title, nullID(actionItemID))
	return id, title
}

// SeedActionItem writes one pending action item (the route that files one needs a LIVE session).
func SeedActionItem(t testing.TB, kind string) (id int64, title string) {
	t.Helper()
	title = Uniq("harness action item ")
	id = Exec(t, "INSERT INTO action_item (kind, title, source, source_ref) VALUES (?, ?, 'session', ?)", kind, title, Uniq("harness:"))
	return id, title
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// daemonSpawn asks the test PTY daemon to spawn a session under key and returns its pid.
func daemonSpawn(key int64, payload J) (int, error) {
	conn, err := net.DialTimeout("unix", H.PtySock, 15*time.Second)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	payload["t"], payload["key"] = "spawn", key
	b, _ := json.Marshal(payload)
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return 0, err
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var m struct {
			T        string `json:"t"`
			Key      int64  `json:"key"`
			Pid      int    `json:"pid"`
			ExitCode int    `json:"exitCode"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil || m.Key != key {
			continue
		}
		switch m.T {
		case "spawned":
			return m.Pid, nil
		case "exit":
			return 0, fmt.Errorf("fixture PTY exited immediately (code %d)", m.ExitCode)
		}
	}
	return 0, fmt.Errorf("pty daemon at %s did not answer: %v", H.PtySock, sc.Err())
}

// SeedRun starts a run on taskID backed by a live PTY running `sh -c script` ("" = EchoScript),
// which announces itself on its first line. Its cwd is the temp dir, never this checkout: stopping a
// session sweeps its cwd for leftover processes.
func SeedRun(t testing.TB, taskID int64, script string) (runID int64, pid int) {
	t.Helper()
	if script == "" {
		script = EchoScript
	}
	runID = Exec(t, "INSERT INTO agent_run (task_id, status) VALUES (?, 'running')", taskID)
	cwd := os.TempDir()
	pid, err := daemonSpawn(runID, J{
		"file": "/bin/sh", "args": []string{"-c", script}, "cwd": cwd,
		// Minimal, fixed env: a fixture must not inherit whatever the runner has.
		"env":  J{"PATH": os.Getenv("PATH"), "HOME": os.Getenv("HOME"), "TERM": "xterm-256color"},
		"cols": 120, "rows": 40,
		"meta": J{"taskId": taskID, "cwd": cwd, "remoteHost": nil, "fullscreen": false},
	})
	if err != nil {
		t.Fatalf("seed run for task %d: %v", taskID, err)
	}
	// The route that re-attaches the daemon's sessions, so the host adopts one it did not spawn.
	API(t, "POST", "/api/internal/restore", nil)
	return runID, pid
}

// Fixture is SeedFixture's repo → task → column → live run.
type Fixture struct {
	Repo, Task V
	Column     string
	RunID      int64
	Pid        int
}

// SeedFixture is repo → task → column move → live run, in one call ("" column = in_progress).
func SeedFixture(t testing.TB, title, column string) Fixture {
	t.Helper()
	if column == "" {
		column = "in_progress"
	}
	repo := SeedRepo(t, "")
	task := SeedTask(t, title, repo.Get("id").Int())
	MoveTask(t, task.Get("id").Int(), column)
	runID, pid := SeedRun(t, task.Get("id").Int(), "")
	return Fixture{Repo: repo, Task: task, Column: column, RunID: runID, Pid: pid}
}

// RunCron runs a cron job (by key) to completion and returns once a run started AFTER the call has
// ended, so it saw every write made before it. RunNow is fire-and-forget, and a run already in flight
// (the job's own schedule) began before those writes: wait that one out, then start ours.
func RunCron(t testing.TB, key string) {
	t.Helper()
	job := Get(t, "/api/v2/cron-jobs").Get("items").Find(func(j V) bool { return j.Get("key").Str() == key })
	if job.Null() {
		t.Fatalf("no cron job %s", key)
	}
	path := fmt.Sprintf("/api/v2/cron-jobs/%d", job.Get("id").Int())
	newest := func() V { return Get(t, path).Get("runs", 0) }
	for {
		Until(t, key+" to be idle", 30*time.Second, func() bool { return newest().Get("status").Str() != "running" })
		before := newest().Get("id").Int()
		r := Do(t, "POST", fmt.Sprintf("/api/v2/cron-jobs/%d/run", job.Get("id").Int()), nil)
		if r.Status == 409 { // the schedule fired in between: wait it out, then go again
			continue
		}
		Status(t, r, 200, "run "+key)
		Until(t, key+" to run", 30*time.Second, func() bool {
			n := newest()
			return n.Get("id").Int() > before && n.Get("status").Str() != "running"
		})
		return
	}
}

// ── the full board state the client's screens and the CLI goldens need ──

// Git runs git in dir as a fixed identity, failing t loudly — a silent fixture is a useless one.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=harness", "GIT_AUTHOR_EMAIL=harness@example.invalid",
		"GIT_COMMITTER_NAME=harness", "GIT_COMMITTER_EMAIL=harness@example.invalid")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output() // stdout only: a git warning must never land in a diff a test compares
	if err != nil {
		t.Fatalf("git %s in %s: %v: %s", strings.Join(args, " "), dir, err, stderr.String())
	}
	return string(out)
}

// Commit writes file in the repo at dir and commits it.
func Commit(t testing.TB, dir, file, contents, message string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	Git(t, dir, "add", file)
	Git(t, dir, "commit", "-q", "-m", message)
}

// MakeFixtureRepo is a throwaway git repo on `main` with one commit and no remote.
func MakeFixtureRepo(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("", fmt.Sprintf("sb-fixture-repo-%d-", os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	Git(t, dir, "init", "-q", "-b", "main")
	Commit(t, dir, "README.md", "# fixture repo\n", "initial")
	return dir
}

// SeedGitRepo registers a MakeFixtureRepo.
func SeedGitRepo(t testing.TB) (repo V, dir string) {
	t.Helper()
	dir = MakeFixtureRepo(t)
	return API(t, "POST", "/api/v2/repos", J{"path": dir}), dir
}

// ColumnIDs are the board's column ids, read from the API.
func ColumnIDs(t testing.TB) []string {
	t.Helper()
	var ids []string
	for _, c := range Get(t, "/api/v2/columns").Get("items").Arr() {
		ids = append(ids, c.Get("id").Str())
	}
	return ids
}

// SeedColumnTasks puts one task in every board column: column → task id.
func SeedColumnTasks(t testing.TB) map[string]int64 {
	t.Helper()
	by := map[string]int64{}
	for _, column := range ColumnIDs(t) {
		task := API(t, "POST", "/api/v2/tasks", J{"title": "Fixture — " + column})
		MoveTask(t, task.Get("id").Int(), column)
		by[column] = task.Get("id").Int()
	}
	return by
}

// Live is a task with a live session and a worktree carrying a commit.
type Live struct {
	TaskID       int64  `json:"taskId"`
	RepoID       int64  `json:"repoId"`
	RepoDir      string `json:"repoDir"`
	WorktreePath string `json:"worktreePath"`
	RunID        int64  `json:"runId"`
	Pid          int    `json:"pid"`
}

// SeedLiveWorktreeTask provisions a real worktree for a new task on repo (nil = a new SeedGitRepo),
// commits a file in it (the diff), moves it to in_progress and starts a SeedRun on it. The task
// takes a key of its own: the worktree root is keyed by it.
func SeedLiveWorktreeTask(t testing.TB, repo *V, repoDir string) Live {
	t.Helper()
	if repo == nil {
		r, dir := SeedGitRepo(t)
		repo, repoDir = &r, dir
	}
	task := API(t, "POST", "/api/v2/tasks", J{"title": "Fixture — live session", "jira_key": strings.ToUpper(Uniq("SBFIX"))})
	taskID := task.Get("id").Int()
	ws := API(t, "POST", "/api/v2/workspaces", J{"task_id": taskID, "repo_id": repo.Get("id").Int(), "use_worktree": true})
	wt := ws.Get("worktree_path").Str()
	if _, err := os.Stat(filepath.Join(wt, ".git")); wt == "" || err != nil {
		t.Fatalf("fixtures: no worktree provisioned for task %d", taskID)
	}
	Commit(t, wt, "written-by-the-agent.txt", "the agent's change\n", "the agent's commit")
	MoveTask(t, taskID, "in_progress")
	runID, pid := SeedRun(t, taskID, "")
	return Live{TaskID: taskID, RepoID: repo.Get("id").Int(), RepoDir: repoDir, WorktreePath: wt, RunID: runID, Pid: pid}
}

// FixtureContract is the outcome contract SeedProject's project delivers against.
var FixtureContract = []J{
	{"id": "D1", "statement": "The fixture project renders with a contract.", "acceptance": "GET /api/v2/projects/{id} returns a non-empty contract.", "demo": "Open /orchestrator and pick the fixture project."},
	{"id": "D2", "statement": "The fixture project renders with cards and a ledger.", "acceptance": "GET /api/v2/projects/{id}/events returns at least one row.", "demo": "Open the project's activity feed."},
}

// Project is SeedProject's result.
type Project struct {
	ProjectID int64   `json:"projectId"`
	RunID     int64   `json:"runId"`
	CardIDs   []int64 `json:"cardIds"`
	Contract  []J     `json:"contract"`
}

// SeedProject makes an Orchestrator project with a contract, two cards and a ledger row. No repos,
// so no keeper session launches; it stays in `planning`, so the dispatch loop leaves it alone. Cards
// go through /api/mcp/plan (the Planner's own tool); the contract has no HTTP path without a repo and
// a committed PRD, so it is merged into the epic's blob and waited for through the v2 read.
func SeedProject(t testing.TB) Project {
	t.Helper()
	project := API(t, "POST", "/api/v2/projects", J{"title": "Fixture project " + Uniq(""), "goal": "Give the M1 gates a project to render."})
	pid := project.Get("id").Int()
	runID, _ := SeedRun(t, pid, "")
	var cards []int64
	for i, card := range []J{
		{"feature_id": "F1", "title": "Fixture card — foundation", "delivers": A{"D1"}},
		{"feature_id": "F2", "title": "Fixture card — dependent", "delivers": A{"D2"}, "depends_on": A{"F1"}},
	} {
		card["action"] = "create_subtask"
		card["description"] = fmt.Sprintf("Fixture card %d.", i+1)
		card["verification"] = "Nothing to verify — this card exists to be rendered."
		res := API(t, "POST", fmt.Sprintf("/api/mcp/plan?run=%d", runID), card)
		if !res.Get("ok").Bool() {
			t.Fatalf("fixtures: create_subtask failed: %s", res)
		}
		cards = append(cards, res.Get("id").Int())
	}
	API(t, "PATCH", fmt.Sprintf("/api/v2/projects/%d", pid), J{"status": "planning"})

	meta := map[string]any{}
	_ = json.Unmarshal([]byte(Row(t, "SELECT orchestrator FROM task WHERE id = ?", pid).Get("orchestrator").Str()), &meta)
	meta["contract"] = FixtureContract
	b, _ := json.Marshal(meta)
	Exec(t, "UPDATE task SET orchestrator = ? WHERE id = ?", string(b), pid)
	Until(t, "the project's contract to read back through v2", 10*time.Second, func() bool {
		return Get(t, fmt.Sprintf("/api/v2/projects/%d", pid)).Get("contract").Len() > 0
	})
	// A filed blocker is a ledger row AND the Decision Inbox entry: one write, two fixtures.
	API(t, "POST", fmt.Sprintf("/api/v2/cards/%d/blockers", cards[1]), J{
		"type": "decision", "label": "Which way should the fixture go?",
		"question": "Which way should the fixture go? (nothing depends on the answer)",
	})
	return Project{ProjectID: pid, RunID: runID, CardIDs: cards, Contract: FixtureContract}
}

// SeedCustomTab configures a custom tab.
func SeedCustomTab(t testing.TB) V {
	t.Helper()
	return API(t, "POST", "/api/v2/custom-tabs", J{"id": Uniq("fixture-tab-"), "label": "Fixture Tab", "url": "https://example.invalid/fixture"})
}

// SeedUnreadNotification files one notification through the real flow, marks it unread (the create
// dedups for 30 s and may hand back a row someone read) and returns its row from the hub.
func SeedUnreadNotification(t testing.TB) V {
	t.Helper()
	created := API(t, "POST", "/api/v2/notifications/test", nil)
	API(t, "PATCH", "/api/v2/notifications", J{"unread_id": created.Get("id")})
	row := Get(t, "/api/v2/notifications?limit=500").Get("items").ByID(created.Get("id"))
	if row.Null() {
		t.Fatalf("fixtures: notification %s is not in the hub", created.Get("id"))
	}
	return row
}

// Slack is SeedQueuedSlackSend's result.
type Slack struct {
	ConversationID int64 `json:"conversationId"`
	QueuedSendID   int64 `json:"queuedSendId"`
}

// SeedQueuedSlackSend queues one Slack reply on a directly written conversation (no offline way to
// acquire one), with the send delay pushed to two hours so the sweep never fires it mid-run.
func SeedQueuedSlackSend(t testing.TB) Slack {
	t.Helper()
	API(t, "PATCH", "/api/v2/settings", J{"slack": J{"send_delay_minutes": 120}})
	key := Uniq("fixture-slack-")
	conv := Exec(t, `INSERT INTO slack_activity (dedup_key, kind, channel, channel_name, author, author_name, text, ts, thread_ts, messages)
		VALUES (?, 'mention', 'C0FIXTURE', 'fixture-channel', 'U0FIXTURE', 'Fixture User', ?, ?, ?, '[]')`,
		key, "A fixture mention, so the Send queue has something to hang off.", key+".000100", key+".000100")
	reply := API(t, "POST", fmt.Sprintf("/api/v2/slack/conversations/%d/replies", conv), J{"text": "A queued fixture reply — never actually sent.", "queued": true})
	return Slack{ConversationID: conv, QueuedSendID: reply.Get("queued_send", "id").Int()}
}

// SeedNavPlacement moves pages between the sidebar and the Toolbox (nil = /monitoring to the Toolbox).
func SeedNavPlacement(t testing.TB, placement J) V {
	t.Helper()
	if placement == nil {
		placement = J{"/monitoring": "toolbox"}
	}
	return API(t, "PATCH", "/api/v2/settings", J{"nav_placement": placement}).Get("nav_placement")
}

// PR is SeedOpenPr's result: an open PR needs real GitHub, so offline it is {available:false, reason}.
type PR struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	URL       string `json:"url,omitempty"`
	TaskID    int64  `json:"taskId,omitempty"`
	PR        any    `json:"pr,omitempty"`
}

// SeedOpenPr tracks and polls a real PR (url, else $STACKBOARD_FIXTURE_PR_URL) through an
// authenticated `gh`; with neither, it reports the fixture impossible rather than faking GitHub.
func SeedOpenPr(t testing.TB, url string) PR {
	t.Helper()
	if url == "" {
		url = os.Getenv("STACKBOARD_FIXTURE_PR_URL")
	}
	if url == "" {
		return PR{Reason: "no open PR fixture: an open PR with CI status needs a real GitHub PR and an " +
			"authenticated `gh` (the /api/v2/prs read is snapshot-only, and the snapshot " +
			"comes from the poller). Set STACKBOARD_FIXTURE_PR_URL to supply one."}
	}
	task := API(t, "POST", "/api/v2/tasks", J{"title": "Fixture — PR host"}).Get("id").Int()
	if r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/prs", task), J{"url": url}); r.Status/100 != 2 {
		return PR{Reason: fmt.Sprintf("%s could not be tracked: %d %.200s", url, r.Status, r.Text)}
	}
	pr := API(t, "POST", "/api/v2/prs", nil).Get("items").Find(func(p V) bool { return p.Get("url").Str() == url })
	if !pr.Get("snapshotted").Bool() {
		return PR{Reason: url + " was tracked but never snapshotted — is `gh` authenticated?"}
	}
	return PR{Available: true, URL: url, TaskID: task, PR: pr.Raw()}
}

// FullFixture is every fixture the client's screens need; its JSON is what the client reads.
type FullFixture struct {
	RepoID        int64            `json:"repoId"`
	RepoDir       string           `json:"repoDir"`
	ColumnTaskIDs map[string]int64 `json:"columnTaskIds"`
	Live          Live             `json:"live"`
	Project       Project          `json:"project"`
	CustomTabID   string           `json:"customTabId"`
	Notification  any              `json:"notification"`
	Slack         Slack            `json:"slack"`
	NavPlacement  any              `json:"navPlacement"`
	PR            PR               `json:"pr"`
}

// SeedFullFixture seeds everything, in one call. Slack stays disconnected on purpose.
func SeedFullFixture(t testing.TB) FullFixture {
	t.Helper()
	repo, dir := SeedGitRepo(t)
	f := FullFixture{RepoID: repo.Get("id").Int(), RepoDir: dir, ColumnTaskIDs: SeedColumnTasks(t)}
	f.Live = SeedLiveWorktreeTask(t, &repo, dir)
	f.Project = SeedProject(t)
	f.CustomTabID = SeedCustomTab(t).Get("id").Str()
	f.Notification = SeedUnreadNotification(t).Raw()
	f.Slack = SeedQueuedSlackSend(t)
	f.NavPlacement = SeedNavPlacement(t, nil).Raw()
	f.PR = SeedOpenPr(t, "")
	return f
}

// ClaudeProjectDir is the real ~/.claude/projects/<encoded> entry Claude Code keeps for abs: every
// char outside [a-zA-Z0-9] → '-' (its sanitizePath) — the temp dir's `_` included.
func ClaudeProjectDir(abs string) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude", "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(abs, "-"))
}

// CleanupFixture removes what the fixtures left OUTSIDE the run dir: the fixture repos (in the temp
// dir) and the ~/.claude/projects/<encoded> entry provisioning writes per checkout in the real home.
func CleanupFixture(repoDir string, live *Live) {
	memory := ClaudeProjectDir
	var dirs []string
	if live != nil {
		if live.WorktreePath != "" {
			dirs = append(dirs, filepath.Dir(live.WorktreePath), memory(live.WorktreePath))
		}
		if live.RepoDir != "" {
			dirs = append(dirs, memory(live.RepoDir), live.RepoDir)
		}
	}
	if repoDir != "" {
		dirs = append(dirs, memory(repoDir), repoDir)
	}
	for _, d := range dirs {
		_ = os.RemoveAll(d)
	}
}
