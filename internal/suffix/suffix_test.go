package suffix

import (
	"encoding/json"
	"os"
	"testing"
)

// golden_suffix.json is lib/agent_suffix.ts run over bodies × suffixes × accounts; `me` "" stands
// for null/undefined.
func TestWithMatchesTypeScript(t *testing.T) {
	b, err := os.ReadFile("testdata/golden_suffix.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Body, Suffix, Me, Out string }
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if got := With(c.Body, c.Suffix, c.Me); got != c.Out {
			t.Errorf("With(%q, %q, %q) = %q, TS %q", c.Body, c.Suffix, c.Me, got, c.Out)
		}
	}
}

// The seven cases of test/agent-suffix.test.mjs.
func TestWithCases(t *testing.T) {
	for _, c := range []struct{ body, suffix, me, want string }{
		{"ship it", "🤖 by a robot", "", "ship it\n\n🤖 by a robot"},
		{"ship it\n", "  ", "", "ship it\n"},
		{"ship it\n🤖 by a robot", "🤖 by a robot", "", "ship it\n🤖 by a robot"},
		{"   \n", "🤖 by a robot", "", "🤖 by a robot"},
		{"ship it", "🤖 Reviewed by {me}", "@octo", "ship it\n\n🤖 Reviewed by @octo"},
		{"ship it", ":claude: Reviewed by {me} :stackboard:", "", "ship it\n\n:claude: Reviewed :stackboard:"},
		{"ship it", "{me}", "", "ship it"},
		{"ship it\n\n🤖 Reviewed by @octo", "🤖 Reviewed by {me}", "@octo", "ship it\n\n🤖 Reviewed by @octo"},
		{"ship it\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)\n", "🤖 Reviewed by {me}", "@octo", "ship it\n\n🤖 Reviewed by @octo"},
	} {
		if got := With(c.body, c.suffix, c.me); got != c.want {
			t.Errorf("With(%q, %q, %q) = %q, want %q", c.body, c.suffix, c.me, got, c.want)
		}
	}
}
