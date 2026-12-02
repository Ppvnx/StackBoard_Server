//go:build conformance

// Package cliv2 drives the REAL `stackboard` CLI as a child process against an isolated host.
//
// The CLI is not a convenience path: the Manager pool spawns sessions that triage the notification
// hub through it, so a broken CLI silently breaks an unattended flow. Two claims:
//
//  1. The output is byte-for-byte the goldens under golden/ (re-record with UPDATE_CLI_GOLDENS=1).
//  2. The Manager semantics (the x-stackboard-manager branches of the v2 task routes) hold.
//
// `stackboard restart` and `stackboard config` are deliberately not driven end to end: both reach the
// developer's machine before the server (config runs `gh api user` and `git config`; restart bounces
// the host). What they call is pinned instead: the endpoints, asserted against the real host, and the
// command surface via the --help golden.
package cliv2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestMain(m *testing.M) { Main(m) }

const (
	// goldenKey / goldenTitle: a task whose every rendered field is fixed, so its row pins the alignment.
	goldenKey   = "CLIV2-1"
	goldenTitle = "CLI v2 golden task"
)

type cliOut struct {
	code           int
	stdout, stderr string
}

// cli runs `stackboard <args> --url <url>` (H.BaseURL when url is "") with stdin closed. manager > 0
// runs it as that Manager (STACKBOARD_MANAGER_ID).
func cli(t *testing.T, args []string, manager int, expectFail bool, url string) cliOut {
	t.Helper()
	if url == "" {
		url = H.BaseURL
	}
	env := []string{"NO_COLOR=1"}
	for _, kv := range os.Environ() {
		switch k, _, _ := strings.Cut(kv, "="); k {
		case "STACKBOARD_URL", "STACKBOARD_INJECT_ONLY", "STACKBOARD_MANAGER_ID", "NO_COLOR":
		default:
			env = append(env, kv)
		}
	}
	if manager > 0 {
		env = append(env, fmt.Sprintf("STACKBOARD_MANAGER_ID=%d", manager))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, H.Bin, append(append([]string{}, args...), "--url", url)...)
	var stdout, stderr bytes.Buffer
	cmd.Env, cmd.Stdout, cmd.Stderr = env, &stdout, &stderr
	err := cmd.Run()
	out := cliOut{stdout: stdout.String(), stderr: stderr.String()}
	var exit *exec.ExitError
	switch {
	case err == nil:
		if expectFail {
			t.Fatalf("expected `stackboard %s` to fail, it exited 0", strings.Join(args, " "))
		}
	case errors.As(err, &exit):
		out.code = exit.ExitCode()
		if !expectFail {
			t.Fatalf("`stackboard %s` exited %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), out.code, out.stdout, out.stderr)
		}
	default:
		t.Fatalf("`stackboard %s`: %v", strings.Join(args, " "), err)
	}
	return out
}

// assertGolden compares against golden/<name>.txt, or writes it when re-recording.
func assertGolden(t *testing.T, name, text string) {
	t.Helper()
	file := filepath.Join("golden", name+".txt")
	if os.Getenv("UPDATE_CLI_GOLDENS") == "1" {
		_ = os.MkdirAll("golden", 0o755)
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("missing golden %s — re-record with UPDATE_CLI_GOLDENS=1", file)
	}
	if text != string(want) {
		t.Fatalf("output drifted from golden/%s.txt\n--- got ---\n%s\n--- want ---\n%s", name, text, want)
	}
}

// ── canonicalising output for the goldens ────────────────────────────────
//
// Only what genuinely varies between runs is replaced — row ids, relative times, counts, the fixture
// repo's temp path. Everything else, the COLUMN ALIGNMENT above all, is what the goldens pin. The id
// substitutions replace the padded FIELD, not just the number, so the columns still line up for ids
// up to four digits; beyond that a golden fails loudly rather than drifting silently.

type rewrite struct {
	re   *regexp.Regexp
	with string
}

var normalizers = []rewrite{
	{regexp.MustCompile(`(?m)^ {2}#\d+ *`), "  #ID  "}, // a task row's id field: `#<id>` padded to 5
	{regexp.MustCompile(`\[\d+\] *`), "[#]    "},       // a notification's id field: `[<id>]` padded to 6, + 1
	// Every other id mention — `task #12`, `run #5` — is inline, so its width carries no column.
	{regexp.MustCompile(`#\d+`), "#ID"},
	{regexp.MustCompile(`\b\d+[smhd] ago\b`), "<ago>"},
	{regexp.MustCompile(`\b\d+ unread\b`), "<n> unread"},
	{regexp.MustCompile(`\bshowing \d+\b`), "showing <n>"},
	{regexp.MustCompile(`(?m)^(\w[\w ]*) \((\d+)\)$`), "${1} (<n>)"},
	{regexp.MustCompile(`\b\d+ tasks?\b`), "<n> tasks"},
	{regexp.MustCompile(`\b\d+ messages? pending\b`), "<n> messages pending"},
	{regexp.MustCompile(`\b\d+k ctx\b`), "<n>k ctx"},
	// The fixture repo and its worktree live in temp dirs named per process.
	{regexp.MustCompile(`\S*sb-fixture-repo-[\w.-]+`), "<repo-dir>"},
	{regexp.MustCompile(`\S*[/\\]worktrees[/\\]\S*`), "<worktree>"},
	// The fixture task's key, and the branch cut from it (its prefix is the machine's default).
	{regexp.MustCompile(`(?i)\S*/sbfix[a-z0-9]+\b`), "<branch>"},
	{regexp.MustCompile(`(?i)\bSBFIX[A-Z0-9]+\b`), "<fixture-key>"},
	// Ids inside the commands the CLI suggests next ("set with: …").
	{regexp.MustCompile(`\b(task (?:status|show|conversation|pr|ci|inject|answer|decision)) \d+`), "${1} <id>"},
	// Absolute dates (`notifications show` prints toLocaleString()).
	{regexp.MustCompile(`\b\d{1,2}/\d{1,2}/\d{4}, \d{1,2}:\d{2}:\d{2}[\s\x{00A0}\x{202F}]?[AP]M\b`), "<date>"},
}

func normalize(text string) string {
	for _, r := range normalizers {
		text = r.re.ReplaceAllString(text, r.with)
	}
	return strings.TrimRightFunc(text, unicode.IsSpace) + "\n"
}

var bullet = regexp.MustCompile(`^[●○] `)

// keepStructureAnd keeps a list's structural lines plus the one row carrying marker: other rows (and
// their counts, which normalize tokenises) come from whatever else the host holds.
func keepStructureAnd(text, marker string) string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		row := strings.HasPrefix(line, "  #") || bullet.MatchString(strings.TrimSpace(line))
		if !row || strings.Contains(line, marker) {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func TestNormalize(t *testing.T) {
	got := normalize("  #7    CLIV2-1  x  updated 3m ago\n[12]  a\nBacklog (4)\n9 tasks (all)\ntask show 42 · run #5\n12/2/2025, 1:04:05 PM \n")
	want := "  #ID  CLIV2-1  x  updated <ago>\n[#]    a\nBacklog (<n>)\n<n> tasks (all)\ntask show <id> · run #ID\n<date>\n"
	if got != want {
		t.Errorf("normalize:\n got %q\nwant %q", got, want)
	}
	if got := keepStructureAnd("Backlog (2)\n  #1 A\n  #2 B mark\n● [3] x\n● [4] mark", "mark"); got != "Backlog (2)\n  #2 B mark\n● [4] mark" {
		t.Errorf("keepStructureAnd: %q", got)
	}
}

func task(t *testing.T, title string) V {
	t.Helper()
	return API(t, "POST", "/api/v2/tasks", J{"title": title})
}

func TestCLI(t *testing.T) {
	// The per-area helpers, not SeedFullFixture: a task in every column (so `task list` renders every
	// group), a repo, a live session and an unread notification.
	SeedColumnTasks(t)
	repo, repoDir := SeedGitRepo(t)
	live := SeedLiveWorktreeTask(t, &repo, repoDir)
	t.Cleanup(func() { CleanupFixture(repoDir, &live) })
	notification := SeedUnreadNotification(t)
	golden := API(t, "POST", "/api/v2/tasks", J{"title": goldenTitle, "jira_key": goldenKey})
	gid := fmt.Sprint(golden.Get("id").Int())
	liveID := fmt.Sprint(live.TaskID)

	t.Run("stackboard CLI — output is unchanged by the v2 migration", func(t *testing.T) {
		t.Run("--help renders the whole command surface", func(t *testing.T) {
			// No host (a port nothing listens on) reads every extension as on, so the WHOLE surface
			// prints. Help wraps to the terminal's width, which a pipe does not have: 80.
			assertGolden(t, "help", normalize(cli(t, []string{"--help"}, 0, false, "http://127.0.0.1:9").stdout))
		})

		t.Run("task list renders the board grouped by column", func(t *testing.T) {
			// Filter on the RAW text — the row ids the other rows are dropped by are exactly what
			// normalize tokenises away.
			out := cli(t, []string{"task", "list", "--all"}, 0, false, "")
			assertGolden(t, "task-list", normalize(keepStructureAnd(out.stdout, goldenKey)))
		})

		t.Run("task show renders a task with no session", func(t *testing.T) {
			assertGolden(t, "task-show", normalize(cli(t, []string{"task", "show", gid}, 0, false, "").stdout))
		})

		t.Run("task show renders a task with a worktree and a live run", func(t *testing.T) {
			assertGolden(t, "task-show-live", normalize(cli(t, []string{"task", "show", liveID}, 0, false, "").stdout))
		})

		t.Run("task create makes a task", func(t *testing.T) {
			assertGolden(t, "task-create", normalize(cli(t, []string{"task", "create", "A task the CLI made"}, 0, false, "").stdout))
		})

		t.Run("task status shows the current column, then moves it", func(t *testing.T) {
			assertGolden(t, "task-status-show", normalize(cli(t, []string{"task", "status", gid}, 0, false, "").stdout))
			moved := cli(t, []string{"task", "status", gid, "in_review", "the", "CLI", "said", "so"}, 0, false, "")
			assertGolden(t, "task-status-move", normalize(moved.stdout))
			Eq(t, Get(t, fmt.Sprintf("/api/v2/tasks/%s", gid)).Get("column_id"), "in_review")
		})

		t.Run("task inject queues a prompt", func(t *testing.T) {
			assertGolden(t, "task-inject", normalize(cli(t, []string{"task", "inject", gid, "look at this"}, 0, false, "").stdout))
			Eq(t, Get(t, fmt.Sprintf("/api/v2/tasks/%s/queue", gid)).Get("messages"), A{"look at this"})
		})

		t.Run("notifications list renders the hub", func(t *testing.T) {
			out := cli(t, []string{"notifications", "list", "--limit", "50"}, 0, false, "").stdout
			mark := fmt.Sprintf("[%d]", notification.Get("id").Int())
			// The hub is capped at 50 rows server-side: say so plainly if the fixture row aged out.
			True(t, strings.Contains(out, mark), fmt.Sprintf("notification #%d is no longer in the 50-row hub", notification.Get("id").Int()))
			assertGolden(t, "notifications-list", normalize(keepStructureAnd(out, mark)))
		})

		t.Run("notifications read marks one read", func(t *testing.T) {
			// A row of this test's own (see SeedNotification: the test route's title is deduped).
			id, _ := SeedNotification(t, 0, 0)
			assertGolden(t, "notifications-read", normalize(cli(t, []string{"notifications", "read", fmt.Sprint(id)}, 0, false, "").stdout))
			row := Get(t, "/api/v2/notifications?limit=500").Get("items").ByID(id)
			True(t, !row.Get("read_at").Null(), "the notification is still unread")
		})
	})

	t.Run("stackboard CLI — --json payloads keep their shape", func(t *testing.T) {
		parse := func(s string) V { return Parse([]byte(s)) }

		t.Run("task show --json is { task, latestRun, cacheExpired }", func(t *testing.T) {
			p := parse(cli(t, []string{"task", "show", gid, "--json"}, 0, false, "").stdout)
			Eq(t, p.Keys(), A{"cacheExpired", "latestRun", "task"})
			Eq(t, p.Get("task", "id"), golden.Get("id"))
			Eq(t, p.Get("task", "jira_key"), goldenKey)
			Eq(t, p.Get("latestRun"), nil)
			Eq(t, p.Get("cacheExpired"), false)
			// Timestamps are unix SECONDS here, as they have always been — v2 ships ms.
			True(t, p.Get("task", "created_at").Num() < 1e11, "created_at is not unix seconds")
			// Tri-state judge, re-encoded from v2's decoded mode.
			Eq(t, p.Get("task", "judge_enabled"), 1)
		})

		t.Run("task show --json carries the latest run for a live session", func(t *testing.T) {
			run := parse(cli(t, []string{"task", "show", liveID, "--json"}, 0, false, "").stdout).Get("latestRun")
			Eq(t, run.Get("id"), live.RunID)
			Eq(t, run.Get("status"), "running")
			True(t, run.Get("started_at").Num() < 1e11, "started_at is not unix seconds")
		})

		t.Run("task list --json is the lean projection", func(t *testing.T) {
			p := parse(cli(t, []string{"task", "list", "--all", "--json"}, 0, false, "").stdout)
			Eq(t, p.Keys(), A{"count", "filter", "scope", "tasks"})
			Eq(t, p.Get("scope"), "all")
			row := p.Get("tasks").Find(func(r V) bool { return r.Get("jiraKey").Str() == goldenKey })
			Eq(t, row.Keys(), A{"assigneeEmail", "column", "createdAt", "doneAt", "firstInProgressAt",
				"id", "issueType", "jiraKey", "lastPrompt", "repos", "session", "title", "updatedAt"})
		})

		t.Run("notifications list --json is { notifications, unread }", func(t *testing.T) {
			p := parse(cli(t, []string{"notifications", "list", "--limit", "500", "--json"}, 0, false, "").stdout)
			Eq(t, p.Keys(), A{"notifications", "unread"})
			row := p.Get("notifications").ByID(notification.Get("id"))
			Eq(t, row.Keys(), A{"created_at", "id", "orchestratorProjectId", "read_at", "run_id", "task_id", "title", "type"})
			True(t, row.Get("created_at").Num() < 1e11, "created_at is not unix seconds")
		})

		t.Run("task status --json and task inject --json keep their acks", func(t *testing.T) {
			Eq(t, parse(cli(t, []string{"task", "status", gid, "pending_done", "--json"}, 0, false, "").stdout), J{"ok": true})
			API(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%s/queue", gid), nil)
			inject := parse(cli(t, []string{"task", "inject", gid, "and", "this", "--json"}, 0, false, "").stdout)
			// `injected` is present only when the paste landed — the queued ack is `{ ok, messages }`.
			Eq(t, inject.Keys(), A{"messages", "ok"})
			Eq(t, inject.Get("messages"), A{"and this"})
			API(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%s/queue", gid), nil)
		})
	})

	t.Run("stackboard CLI — the Manager branches survived the move to v2", func(t *testing.T) {
		// A Manager id no pool session holds: the same shape a finished Manager's would be.
		const manager = 987654
		get := func(id V) V { return Get(t, fmt.Sprintf("/api/v2/tasks/%d", id.Int())) }

		t.Run("a Manager's `task status` stamps the verdict banner", func(t *testing.T) {
			tk := task(t, "Manager lane change").Get("id")
			cli(t, []string{"task", "status", fmt.Sprint(tk.Int()), "in_review", "handed", "to", "review"}, manager, false, "")
			after := get(tk)
			Eq(t, after.Get("column_id"), "in_review")
			Eq(t, after.Get("judge_last_source"), "manager")
			Eq(t, after.Get("judge_last_reason"), "handed to review")
			Eq(t, after.Get("judge_last_column"), "in_review")
		})

		t.Run("a reason-less Manager move still stamps, so no stale verdict is stranded", func(t *testing.T) {
			tk := task(t, "Manager lane change, no reason").Get("id")
			cli(t, []string{"task", "status", fmt.Sprint(tk.Int()), "awaiting_user_action"}, manager, false, "")
			after := get(tk)
			Eq(t, after.Get("judge_last_source"), "manager")
			Eq(t, after.Get("judge_last_reason"), "lane set by manager")
		})

		t.Run("a human move records no Manager verdict", func(t *testing.T) {
			tk := task(t, "Human lane change").Get("id")
			cli(t, []string{"task", "status", fmt.Sprint(tk.Int()), "in_review", "because", "I", "said"}, 0, false, "")
			after := get(tk)
			Eq(t, after.Get("column_id"), "in_review")
			Eq(t, after.Get("judge_last_source"), nil)
		})

		t.Run("a Manager may not park a card in in_testing without a live background task", func(t *testing.T) {
			tk := task(t, "No background task here").Get("id")
			out := cli(t, []string{"task", "status", fmt.Sprint(tk.Int()), "in_testing"}, manager, true, "")
			Eq(t, out.code, 1)
			Match(t, out.stderr, `in_testing requires a live background task`)
			Ne(t, get(tk).Get("column_id"), "in_testing")
			// A human drag is exempt — same task, same absent background task.
			cli(t, []string{"task", "status", fmt.Sprint(tk.Int()), "in_testing"}, 0, false, "")
			Eq(t, get(tk).Get("column_id"), "in_testing")
		})

		t.Run("a Manager's decision links to its run and lands in the verdict banner", func(t *testing.T) {
			tk := task(t, "Manager decision").Get("id")
			cli(t, []string{"task", "decision", fmt.Sprint(tk.Int()), "left", "it", "for", "the", "user"}, manager, false, "")
			items := Get(t, fmt.Sprintf("/api/v2/tasks/%d/decisions", tk.Int())).Get("items")
			Eq(t, items.Len(), 1)
			Eq(t, items.Get(0, "summary"), "left it for the user")
			// No live Manager run behind this id, so the link is null rather than wrong.
			Eq(t, items.Get(0, "manager_session_id"), nil)
			after := get(tk)
			Eq(t, after.Get("judge_last_source"), "manager")
			Eq(t, after.Get("judge_last_reason"), "left it for the user")
		})

		t.Run("--inject-only reports whether it reached the live composer", func(t *testing.T) {
			// The fixture's live session HAS a PTY, so the paste lands.
			out := cli(t, []string{"task", "inject", liveID, "--inject-only", "typed, not sent"}, manager, false, "")
			Match(t, out.stdout, `(?m)^injected into task #\d+ —`)
			// A task with no session falls back to the queue, and says so.
			parked := task(t, "No session to paste into").Get("id")
			queued := cli(t, []string{"task", "inject", fmt.Sprint(parked.Int()), "--inject-only", "queued instead"}, manager, false, "")
			Match(t, queued.stdout, `(?m)^queued for task #\d+ —`)
			fellBack := Get(t, fmt.Sprintf("/api/v2/tasks/%d/queue", parked.Int())).Get("messages", 0).Str()
			True(t, strings.HasPrefix(fellBack, "[Injected by a StackBoard Manager"))
			True(t, strings.HasSuffix(fellBack, "queued instead"))
		})
	})

	t.Run("stackboard CLI — a Manager-style triage, end to end", func(t *testing.T) {
		const manager = 987655

		// The flow the Manager pool actually runs, driven entirely through the CLI: a notification
		// arrives, the Manager reads the hub, opens the task behind it, replies to its agent, sets the
		// lane with a rationale, logs the decision and marks the notification read.
		t.Run("notification → task → inject → lane → decision → read", func(t *testing.T) {
			tk := task(t, "Triage me").Get("id").Int()
			id := fmt.Sprint(tk)
			nid, _ := SeedNotification(t, 0, 0)

			hub := Parse([]byte(cli(t, []string{"notifications", "list", "--limit", "500", "--json"}, manager, false, "").stdout))
			True(t, !hub.Get("notifications").ByID(nid).Null(), "the seeded notification is not in the hub the CLI printed")

			Match(t, cli(t, []string{"task", "show", id}, manager, false, "").stdout, `column:\s+backlog`)

			cli(t, []string{"task", "inject", id, "here", "is", "the", "answer"}, manager, false, "")
			// A Manager's message is labelled as automated triage before it reaches the agent.
			injected := Get(t, fmt.Sprintf("/api/v2/tasks/%d/queue", tk)).Get("messages", 0).Str()
			Match(t, injected, `(?s)^\[Injected by a StackBoard Manager — .*followed exactly\.\]\n\n`)
			True(t, strings.HasSuffix(injected, "here is the answer"))

			cli(t, []string{"task", "status", id, "awaiting_feedback", "waiting", "on", "the", "agent"}, manager, false, "")
			cli(t, []string{"task", "decision", id, "replied", "and", "parked", "it"}, manager, false, "")
			cli(t, []string{"notifications", "read", fmt.Sprint(nid)}, manager, false, "")

			after := Get(t, fmt.Sprintf("/api/v2/tasks/%d", tk))
			Eq(t, after.Get("column_id"), "awaiting_feedback")
			Eq(t, after.Get("judge_last_source"), "manager")
			// The decision is the LAST verdict recorded, so it wins the banner.
			Eq(t, after.Get("judge_last_reason"), "replied and parked it")
			Eq(t, Get(t, fmt.Sprintf("/api/v2/tasks/%d/decisions", tk)).Get("items").Len(), 1)
			True(t, !Get(t, "/api/v2/notifications?limit=500").Get("items").ByID(nid).Get("read_at").Null())
		})
	})

	t.Run("stackboard CLI — every StackBoard call is on /api/v2", func(t *testing.T) {
		// (The source grep for legacy routes is internal/cli's TestSourceNamesNoLegacyRoute.)
		t.Run("the endpoint `restart` bounces the host through answers what it prints from", func(t *testing.T) {
			// `dry_run` is the only way to exercise this without taking the host down; the CLI branches
			// on `supervised` and prints on `restarting`.
			res := API(t, "POST", "/api/v2/host/restart", J{"dry_run": true})
			Eq(t, res.Keys(), A{"restarting", "supervised", "trigger"})
			Eq(t, res.Get("restarting"), false)
			Eq(t, res.Get("supervised").Type(), "boolean")
		})

		t.Run("the settings read `config` opens with is the v2 one", func(t *testing.T) {
			settings := Get(t, "/api/v2/settings")
			// The wizard reads these four off the top level of the response.
			for _, key := range []string{"parent_dir", "branch_prefix", "jira", "providers"} {
				True(t, settings.Has(key), "settings."+key+" is missing")
			}
			Eq(t, settings.Get("providers").Type(), "array")
		})
	})
}
