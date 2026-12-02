package git_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
)

// testdata/leaves.golden.json is what the TypeScript one-liners answer (testdata/leaves.golden.mjs,
// verbatim copies run under node). A mismatch means the Go port drifted from the host it replaces.
func TestLeavesMatchTheTypeScriptGolden(t *testing.T) {
	b, err := os.ReadFile("testdata/leaves.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g map[string][][2]string
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	for name, fn := range map[string]func(string) string{
		"slugify": git.Slugify, "shellQuote": git.ShellQuote, "encodeCwd": git.EncodeCwd, "owner": repos.OwnerRepoFromRemote,
	} {
		for _, c := range g[name] {
			if got := fn(c[0]); got != c[1] {
				t.Errorf("%s(%q) = %q, TS says %q", name, c[0], got, c[1])
			}
		}
	}
}
