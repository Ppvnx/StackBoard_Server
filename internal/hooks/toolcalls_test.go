package hooks

import "testing"

// The TypeScript host's lib/tool_calls.ts filterCommandForLog, run on these inputs (whitelist grep,
// ls, "git status", cat). ok=false is its null: nothing logged.
func TestFilterCommandForLogMatchesTS(t *testing.T) {
	wl := []string{"grep", "ls", "git status", "cat"}
	type want struct {
		out string
		ok  bool
	}
	cases := map[string]want{
		"":                        {"", false},
		"  ":                      {"", false},
		"ls -la":                  {"", false},
		"ls && rm -rf x":          {"rm -rf x", true},
		"git status -s; git push": {"git push", true},
		"grep x | wc -l":          {"grep x | wc -l", true},
		"grep x | sh":             {"grep x | sh", true},
		"cat f > out":             {"cat f > out", true},
		"echo $(rm -rf /)":        {"echo $(rm -rf /)", true},
		"ls 'a && b'":             {"", false},
		`ls "a; b" && npm test`:   {"npm test", true},
		`a\&&b`:                   {`a\&&b`, true},
		"ls\nnpm i":               {"npm i", true},
		"cat `x`":                 {"cat `x`", true},
		"ls & git status":         {"", false},
		"git  status":             {"", false},
		"ls || cat x":             {"", false},
	}
	for in, w := range cases {
		if out, ok := FilterCommandForLog(in, wl); out != w.out || ok != w.ok {
			t.Errorf("%q → (%q, %v), want (%q, %v)", in, out, ok, w.out, w.ok)
		}
	}
	if out, ok := FilterCommandForLog("rm x", nil); out != "rm x" || !ok {
		t.Errorf("an empty whitelist logs everything verbatim, got (%q, %v)", out, ok)
	}
}
