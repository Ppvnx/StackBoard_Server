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
	issues, disc, acts := ParseSynthesis("x\r\n===TRENDS===\nstray\n### Disk fills\nKeys: A-1, A-2\nImpact: down\n\n### CPU\nKeys: A-3\n- Resolution: Resolved by PR\n===DISCUSSION===\n- one\n* two\n\n===ACTIONS===\n- do it\n")
	want := []IreIssue{{"Disk fills", []string{"A-1", "A-2"}, []string{"Impact: down"}}, {"CPU", []string{"A-3"}, []string{"Resolution: Resolved by PR"}}}
	if !reflect.DeepEqual(issues, want) || !reflect.DeepEqual(disc, []string{"one", "two"}) || !reflect.DeepEqual(acts, []string{"do it"}) {
		t.Errorf("got %+v %v %v", issues, disc, acts)
	}
}

func TestGenerateIRE(t *testing.T) {
	e := setup(t)
	epic := e.exec(`INSERT INTO task (title, jira_key, jira_issue_type) VALUES ('rotation', 'SB-90', 'Epic')`)
	a := e.exec(`INSERT INTO task (title, jira_key, jira_parent_key, column_id, description, archived) VALUES ('disk alert', 'SB-91', 'SB-90', 'done', 'disk filled', 1)`)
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
			return "===TRENDS===\n### Disks fill up\nKeys: SB-91, SB-404\nImpact: host down\nRoot cause: logs\nResolution: Resolved by PR\n===DISCUSSION===\n- why no alert\n===ACTIONS===\n- add a cleaner", nil
		}
		if r.TaskID == a {
			return "- root cause: logs\n- fixed by rotation", nil
		}
		return "", errors.New("model down")
	}
	e.o.d.PRBody = func(_ context.Context, url string) string { return "Root cause: logrotate was off on " + url }
	if err := e.o.generateIRE(t.Context(), epic); err != nil {
		t.Fatal(err)
	}
	md, _ := e.ts.Pastebin(t.Context(), epic)
	for _, want := range []string{"# Trends\n\n## Disks fill up\n- Links: SB-91 · [PR #7](https://github.com/o/r/pull/7)\n- Impact: host down\n- Root cause: logs\n- Resolution: Resolved by PR\n",
		"## cpu alert\n- Links: SB-92\n- cpu alert", "# Discussion points\n\n- why no alert", "# Action items\n\n- add a cleaner\n"} {
		if !strings.Contains(md, want) {
			t.Errorf("summary lacks %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "## disk alert") {
		t.Errorf("a grouped task is repeated on its own:\n%s", md)
	}
	joined := strings.Join(users, "\n---\n")
	if !strings.Contains(joined, "Description:\ndisk filled") || !strings.Contains(joined, "Root cause: logrotate was off on https://github.com/o/r/pull/7") || !strings.Contains(joined, "SB-91 [Done] disk alert: root cause: logs; fixed by rotation") {
		t.Errorf("stage inputs:\n%s", joined)
	}
}
