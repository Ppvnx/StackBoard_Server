package outbound

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/prclassify"
)

// golden_guard.json is the TypeScript host's own lib/pr_actions.mjs + lib/outbound_guard.ts run over a
// command corpus (testdata/gen/gen.mjs). It is what proves the RE2 rewrites of the JS lookaheads.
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
