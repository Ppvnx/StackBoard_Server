package outbound

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/prclassify"
)

// golden_guard.json is the TypeScript host's own lib/pr_actions.mjs + lib/outbound_guard.ts run over a
// command corpus. It is what proves the RE2 rewrites of the JS lookaheads.
type goldenGuard struct {
	Guard []struct {
		Cmd        string            `json:"cmd"`
		BashAction string            `json:"bash_action"`
		Slack      bool              `json:"slack"`
		Gmail      bool              `json:"gmail"`
		Jira       bool              `json:"jira"`
		Github     bool              `json:"github"`
		Self       bool              `json:"self"`
		Deny       map[string]string `json:"deny"`
	} `json:"guard"`
	Policy []struct {
		Action, Role, Policy, Deny, Attach string
	} `json:"policy"`
	Reasons []struct {
		Action   string `json:"action"`
		Bash     string `json:"bash"`
		HostDown string `json:"host_down"`
	} `json:"reasons"`
	Texts map[string]string `json:"texts"`
	Mcp   []struct {
		Tool  string `json:"tool"`
		Write bool   `json:"write"`
		Deny  bool   `json:"deny"`
	} `json:"mcp"`
}

var guardSets = map[string]map[string]bool{
	"all": nil, "none": {}, "slack": {"slack": true}, "gmail": {"gmail": true}, "jira": {"jira": true},
}

func loadGolden(t *testing.T) goldenGuard {
	t.Helper()
	b, err := os.ReadFile("testdata/golden_guard.json")
	if err != nil {
		t.Fatal(err)
	}
	var g goldenGuard
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestGuardMatchesTypeScript(t *testing.T) {
	g := loadGolden(t)
	if len(g.Guard) < 100 {
		t.Fatalf("corpus too small: %d", len(g.Guard))
	}
	for _, c := range g.Guard {
		if got := prclassify.BashAction(c.Cmd); got != c.BashAction {
			t.Errorf("BashAction(%q) = %q, TS %q", c.Cmd, got, c.BashAction)
		}
		checks := []struct {
			name string
			got  bool
			want bool
		}{
			{"slack", IsDirectSlackPostCommand(c.Cmd), c.Slack},
			{"gmail", IsDirectEmailSendCommand(c.Cmd), c.Gmail},
			{"jira", IsDirectJiraWriteCommand(c.Cmd), c.Jira},
			{"github", IsDirectGithubPublishCommand(c.Cmd), c.Github},
			{"self", IsSelfApproveCommand(c.Cmd), c.Self},
		}
		for _, k := range checks {
			if k.got != k.want {
				t.Errorf("%s(%q) = %v, TS %v", k.name, c.Cmd, k.got, k.want)
			}
		}
		for set, guarded := range guardSets {
			want := c.Deny[set]
			switch {
			case strings.HasPrefix(want, "pr:"):
				want = prclassify.BashDenyReason(strings.TrimPrefix(want, "pr:"))
			case want == "self":
				want = g.Texts["self_"+set]
			case want != "":
				want = g.Texts[want]
			}
			if got := DirectPostDenyReason(c.Cmd, guarded); got != want {
				t.Errorf("DirectPostDenyReason(%q, %s) = %q, TS %q", c.Cmd, set, got, want)
			}
		}
	}
}

func TestDenyTextsMatchTypeScript(t *testing.T) {
	g := loadGolden(t)
	for k, want := range map[string]string{"slack": SlackDenyReason, "gmail": EmailDenyReason, "jira": JiraDenyReason, "github": GithubDenyReason} {
		if g.Texts[k] != want {
			t.Errorf("%s deny text drifted:\n go %q\n ts %q", k, want, g.Texts[k])
		}
	}
	for set, guarded := range guardSets {
		if guarded == nil {
			guarded = AllGuarded()
		}
		if got := SelfApproveDenyReason(guarded); got != g.Texts["self_"+set] {
			t.Errorf("self-approve (%s):\n go %q\n ts %q", set, got, g.Texts["self_"+set])
		}
	}
	for _, r := range g.Reasons {
		if got := prclassify.BashDenyReason(r.Action); got != r.Bash {
			t.Errorf("BashDenyReason(%q):\n go %q\n ts %q", r.Action, got, r.Bash)
		}
		if got := prclassify.HostDownDenyReason(r.Action); got != r.HostDown {
			t.Errorf("HostDownDenyReason(%q):\n go %q\n ts %q", r.Action, got, r.HostDown)
		}
	}
}

func TestPolicyMatchesTypeScript(t *testing.T) {
	for _, p := range loadGolden(t).Policy {
		if got := prclassify.Policy(p.Action, p.Role); got != p.Policy {
			t.Errorf("Policy(%q, %q) = %q, TS %q", p.Action, p.Role, got, p.Policy)
		}
		if got := prclassify.PolicyDenyReason(p.Action, p.Role); got != p.Deny {
			t.Errorf("PolicyDenyReason(%q, %q) = %q, TS %q", p.Action, p.Role, got, p.Deny)
		}
		if got := prclassify.Attach(p.Action); got != p.Attach {
			t.Errorf("Attach(%q) = %q, TS %q", p.Action, got, p.Attach)
		}
	}
}

// The deny list is DERIVED from the action table: every action with a shell spelling is denied, and
// the deny names the `pr` tool and the action. `track` and `threads` have no shell spelling.
func TestDenySetEqualsActionSet(t *testing.T) {
	shellFor := map[string]string{
		"create": "gh pr create --title x", "edit": "gh pr edit 1 --body x", "ready": "gh pr ready 1",
		"draft": "gh pr ready 1 --undo", "reopen": "gh pr reopen 1", "merge": "gh pr merge --squash",
		"close": "gh pr close 1", "comment": "gh pr comment 1 --body x", "approve": "gh pr review --approve",
		"request_changes": "gh pr review --request-changes --body x",
		"reply":           "gh api -X POST repos/o/r/pulls/1/comments/2/replies -f body=x",
		"resolve":         `gh api graphql -f query='mutation { resolveReviewThread(input:{threadId:"x"}){ thread{ isResolved } } }'`,
	}
	for _, a := range prclassify.Actions {
		cmd, ok := shellFor[a]
		if a == "track" || a == "threads" {
			if ok {
				t.Fatalf("%s has no shell spelling", a)
			}
			continue
		}
		if !ok {
			t.Fatalf("action %q has no shell spelling in this test — add one", a)
		}
		if !IsDirectPRCommand(cmd) {
			t.Errorf("%s must be denied from Bash", a)
		}
		r := DirectPostDenyReason(cmd, nil)
		if !strings.Contains(r, "`pr` MCP tool") || !strings.Contains(r, `pr(action: "`) {
			t.Errorf("%s deny must name the tool: %q", a, r)
		}
	}
	if prclassify.BashAction("gh pr track 1") != "" {
		t.Error("track has no shell spelling")
	}
}

func TestDenyJSONShape(t *testing.T) {
	b, _ := json.Marshal(Deny("no"))
	if string(b) != `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"no"}}` {
		t.Fatalf("deny shape: %s", b)
	}
}

// isJiraMcpWrite over the TS corpus: the camelCase/snake_case word split is a lookahead in JS.
func TestJiraMCPWriteMatchesTypeScript(t *testing.T) {
	g := loadGolden(t)
	if len(g.Mcp) < 20 {
		t.Fatalf("mcp corpus too small: %d", len(g.Mcp))
	}
	for _, c := range g.Mcp {
		if got := IsJiraMCPWrite(c.Tool); got != c.Write {
			t.Errorf("IsJiraMCPWrite(%q) = %v, TS %v", c.Tool, got, c.Write)
		}
		if got := JiraMCPDenyReason(c.Tool, nil) != ""; got != c.Deny {
			t.Errorf("JiraMCPDenyReason(%q) = %v, TS %v", c.Tool, got, c.Deny)
		}
	}
	if JiraMCPDenyReason("mcp__claude_ai_Atlassian_MCP__createJiraIssue", map[string]bool{"slack": true}) != "" {
		t.Error("the Jira MCP deny is off with the Jira extension")
	}
}

// The Jira guard sees a write kept in a script (#4820): the base, the path and the method were three
// separate strings in a python file the agent wrote, and the command that ran it was `python3 -I
// split.py` (test/pr-actions.test.mjs).
func TestJiraGuardReadsTheScriptsACommandRuns(t *testing.T) {
	splitPy := strings.Join([]string{
		"import json, base64, subprocess",
		"TOK = open('/Users/x/.jira_token').read().strip()",
		"BASE = 'https://x.atlassian.net/rest/api/3'",
		"def call(method, path, body=None):",
		"    cmd = ['curl', '-sS', '-X', method, BASE + path]",
		"    return subprocess.run(cmd, input=json.dumps(body), capture_output=True, text=True).stdout",
		"new = call('POST', '/issue', {'fields': {'summary': 'mail'}})",
		"call('PUT', f'/issue/ABC-1717', {'fields': {'summary': 'email'}})",
	}, "\n")
	readPy := strings.Join([]string{
		"import json, subprocess",
		"BASE = 'https://x.atlassian.net/rest/api/3'",
		"out = subprocess.run(['curl', '-s', BASE + '/issue/ABC-1717'], capture_output=True).stdout",
		"print(json.loads(out)['fields']['summary'])",
	}, "\n")
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "split.py"), []byte(splitPy), 0o644)
	os.WriteFile(filepath.Join(dir, "read.py"), []byte(readPy), 0o644)
	jira := func(r string) bool { return strings.Contains(r, "jira_propose") }

	// Written inline (the heredoc the agent first ran).
	if r := DirectPostDenyReason("cd "+dir+"\ncat > split.py <<'EOF'\n"+splitPy+"\nEOF\npython3 -I split.py", nil); !jira(r) {
		t.Errorf("inline heredoc: %q", r)
	}
	// Running the file, from the session's cwd or after a cd.
	for _, c := range [][2]string{
		{"python3 -I split.py", dir},
		{"cd " + dir + " && python3 -I split.py", "/"},
		{"sed -n 5,16p split.py; python3 -I split.py", dir},
		{"cd " + dir + " && ./split.py", ""},
	} {
		if r := DirectPostDenyReason(c[0], nil, c[1]); !jira(r) {
			t.Errorf("%q in %q: %q", c[0], c[1], r)
		}
	}
	// Other ways to spell a write in code or on a CLI.
	for _, cmd := range []string{
		`python3 -c "import requests; requests.post('https://x.atlassian.net/rest/api/3/issue', json={})"`,
		`node -e "fetch('https://x.atlassian.net/rest/api/3/issue/ABC-1/comment', {method: 'POST', body: b})"`,
		`curl --json '{"body":"x"}' https://x.atlassian.net/rest/api/3/issue/ABC-1/comment`,
		`http PUT https://x.atlassian.net/rest/api/3/issue/ABC-1 summary=x`,
	} {
		if !IsDirectJiraWriteCommand(cmd) {
			t.Errorf("not a write: %s", cmd)
		}
	}
	// Reads stay open: a read-only script, a GET, a file only NAMED, a JQL search.
	for _, cmd := range []string{
		"python3 read.py", "cat split.py", "git add split.py",
		`curl -s -u "a@b.com:$T" "https://x.atlassian.net/rest/api/3/issue/ABC-1717?expand=renderedFields" | python3 -c "import json,sys; print(json.load(sys.stdin)['key'])"`,
		`curl -s -X POST https://x.atlassian.net/rest/api/3/search/jql -d '{"jql":"project=ABC"}'`,
		`curl -s https://x.atlassian.net/rest/api/3/issue/ABC-1 | grep -F summary; gh pr view 5 --json body,title`,
	} {
		if r := DirectPostDenyReason(cmd, nil, dir); r != "" {
			t.Errorf("a read was denied: %s → %q", cmd, r)
		}
	}
	// No file is read unless the caller passes the cwd; nothing is guarded with Jira off.
	if r := DirectPostDenyReason("python3 -I split.py", nil); r != "" {
		t.Errorf("read a file without a cwd: %q", r)
	}
	if r := DirectPostDenyReason("python3 -I split.py", map[string]bool{"slack": true, "gmail": true}, dir); r != "" {
		t.Errorf("guarded Jira with the extension off: %q", r)
	}
}

// A task's agent typing into another session is the way around message_session's approval; reading
// a queue, or any other CLI verb, is not.
func TestInjectGuard(t *testing.T) {
	for cmd, deny := range map[string]bool{
		`stackboard task inject 42 "rebase on main"`:                                    true,
		`echo hi | ~/.stackboard/bin/stackboard task inject 42 --stdin`:                 true,
		`stackboard task answer 9 1`:                                                    true,
		`stackboard task ans 9 1`:                                                       true,
		`stackboard api POST /api/v2/tasks/42/queue '{"message":"x"}'`:                  true,
		`stackboard api post /api/v2/tasks/42/queue/flush`:                              true,
		`curl -s -X POST "$STACKBOARD_URL/api/v2/tasks/$ID/queue" -d '{"message":"x"}'`: true,
		`curl -s localhost:8442/api/v2/terminals/t1/messages --json '{"text":"y"}'`:     true,
		`curl -X POST http://127.0.0.1:8442/api/v2/aux-sessions/3/messages -d '{}'`:     true,
		`curl -X POST http://127.0.0.1:8442/api/v2/chats/c9/messages -d '{}'`:           true,
		`curl -X POST http://127.0.0.1:8442/api/runs/12/feedback -d '{"data":"1"}'`:     true,
		`stackboard api POST /api/v2/runs/12/feedback '{"data":"1"}'`:                   true,
		`stackboard task show 42`:                                                       false,
		`stackboard task list`:                                                          false,
		`stackboard api GET /api/v2/tasks/42/queue`:                                     false,
		`curl -s "$STACKBOARD_URL/api/v2/tasks/42/queue"`:                               false,
		`curl -s -X POST "$STACKBOARD_URL/api/v2/tasks/42/queued-things" -d '{}'`:       false,
		`stackboard api POST /api/v2/session-messages '{"to":42,"message":"x"}'`:        false,
	} {
		if got := InjectDenyReasonFor(cmd) != ""; got != deny {
			t.Errorf("InjectDenyReasonFor(%q) denies = %v, want %v", cmd, got, deny)
		}
	}
	// The CLI's `api` verb is a write like curl's -X: approving your own queued message through it
	// is still self-approval, for every session.
	for _, cmd := range []string{
		`stackboard api POST /api/v2/session-messages/5/approve`,
		`stackboard api post /api/v2/slack/queue/1/approve`,
	} {
		if !IsSelfApproveCommand(cmd) {
			t.Errorf("IsSelfApproveCommand(%q) = false", cmd)
		}
	}
	if IsSelfApproveCommand(`stackboard api GET /api/v2/outbound/pending`) {
		t.Error("a read through the CLI is not a write")
	}

	// Except opens exactly the paths handed to it (a BBot Chat's claimed rows), matched whole.
	mine := []string{"/api/v2/session-messages/1/approve", "/api/v2/tasks/7/pr-act", "/api/v2/priority/defer"}
	for cmd, deny := range map[string]bool{
		`stackboard api POST /api/v2/session-messages/1/approve`:                                                    false,
		`curl -X POST "http://127.0.0.1:3000/api/v2/session-messages/1/approve"`:                                    false,
		`stackboard api POST /api/v2/tasks/7/pr-act '{"action":"merge"}'`:                                           false,
		`stackboard api POST /api/v2/session-messages/10/approve`:                                                   true, // not mine
		`stackboard api POST /api/v2/session-messages/1/approve-all`:                                                true, // a bulk form
		`stackboard api POST /api/v2/session-messages/1/approve/x`:                                                  true,
		`stackboard api POST /api/v2/session-messages/1/approve; stackboard api POST /api/v2/slack/queue/2/approve`: true,
	} {
		if got := IsSelfApproveCommand(Except(cmd, mine)); got != deny {
			t.Errorf("Except(%q) denies = %v, want %v", cmd, got, deny)
		}
	}

	// No agent opens a chat — a BBot Chat starting more BBot Chats; reading and a chat's own routes stay open.
	for cmd, deny := range map[string]bool{
		`stackboard api POST /api/v2/chats '{"agent":"bbot"}'`:                               true,
		`curl -s -X POST "$HOOK_BASE_URL/api/v2/chats" -d '{"agent":"bbot"}'`:                true,
		`curl -s localhost:8442/api/v2/chats -H 'content-type: application/json' -d @b.json`: true,
		`stackboard api GET /api/v2/chats`:                                                   false,
		`curl -s "$HOOK_BASE_URL/api/v2/chats?task_id=3"`:                                    false,
		`stackboard api POST /api/v2/chats/5/resize '{"cols":80,"rows":24}'`:                 false,
	} {
		if got := DirectPostDenyReason(cmd, nil) == ChatSpawnDenyReason; got != deny {
			t.Errorf("DirectPostDenyReason(%q) chat-spawn = %v, want %v", cmd, got, deny)
		}
	}
}
