package orchestrator

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestParseSynthesis(t *testing.T) {
	trends, disc, acts := ParseSynthesis("x\r\n===TRENDS===\n a\n b \n===DISCUSSION===\n- one\n* two\n\n===ACTIONS===\n- do it\n")
	if trends != "a b" || !reflect.DeepEqual(disc, []string{"one", "two"}) || !reflect.DeepEqual(acts, []string{"do it"}) {
		t.Errorf("got %q %v %v", trends, disc, acts)
	}
}

func TestGenerateIRE(t *testing.T) {
	e := setup(t)
	epic := e.exec(`INSERT INTO task (title, jira_key, jira_issue_type) VALUES ('rotation', 'SB-90', 'Epic')`)
	a := e.exec(`INSERT INTO task (title, jira_key, jira_parent_key, column_id, description) VALUES ('disk alert', 'SB-91', 'SB-90', 'done', 'disk filled')`)
	e.exec(`INSERT INTO task (title, jira_key, jira_parent_key) VALUES ('cpu alert', 'SB-92', 'SB-90')`)
	if _, err := e.ts.RecordTaskPR(t.Context(), a, "https://github.com/o/r/pull/7"); err != nil {
		t.Fatal(err)
	}
	var users []string
	var mu sync.Mutex
	e.o.d.OneShot = func(_ context.Context, r OneShotRequest) (string, error) {
		mu.Lock()
		users = append(users, r.User)
		mu.Unlock()
		if r.AgentID == "ire_synth" {
			return "===TRENDS===\nDisks fill up.\n===DISCUSSION===\n- why no alert\n===ACTIONS===\n- add a cleaner", nil
		}
		if r.TaskID == a {
			return "- root cause: logs\n- fixed by rotation", nil
		}
		return "", errors.New("model down")
	}
	if err := e.o.generateIRE(t.Context(), epic); err != nil {
		t.Fatal(err)
	}
	md, _ := e.ts.Pastebin(t.Context(), epic)
	for _, want := range []string{"# Trends\n\nDisks fill up.\n", "## disk alert\n- root cause: logs\n- fixed by rotation\n- Links: SB-91 · [PR #7](https://github.com/o/r/pull/7)",
		"## cpu alert\n- cpu alert\n- Links: SB-92", "# Discussion points\n\n- why no alert", "# Action items\n\n- add a cleaner\n"} {
		if !strings.Contains(md, want) {
			t.Errorf("summary lacks %q:\n%s", want, md)
		}
	}
	joined := strings.Join(users, "\n---\n")
	if !strings.Contains(joined, "Description:\ndisk filled") || !strings.Contains(joined, "SB-91 [Done] disk alert: root cause: logs; fixed by rotation") {
		t.Errorf("stage inputs:\n%s", joined)
	}
}
