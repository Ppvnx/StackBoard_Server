//go:build conformance

package conformance_test

// Which Bash command earns a `task_pr` row. The PostToolUse hook is the only writer of task_pr, and
// it gates on the command rather than on the output: read-only commands (`gh pr list`, a GET of the
// pulls endpoint) print PR urls from all over the place, and attaching those mis-attributes them to
// whatever task the session happens to be. An agent whose `gh` cannot resolve github.com falls back
// to curl against the REST API — that is how ABC-1445 opened widgets#6985 with nothing tracking it.
// A write to `repos/<o>/<r>/pulls` counts; a read of it does not.

import (
	"fmt"
	"sort"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestPrUrlRecord(t *testing.T) {
	const pr = "https://github.com/Acme/widgets/pull/6985"
	const other = "https://github.com/Acme/widgets/pull/1234"
	fx := SeedFixture(t, "PR url fixture", "")
	hook := func(command, stdout string) Res {
		return Do(t, "POST", fmt.Sprintf("/api/agent-hooks/PostToolUse?run=%d", fx.RunID), J{
			"tool_name": "Bash", "tool_input": J{"command": command},
			"tool_response": J{"stdout": stdout, "exit_code": 0},
		})
	}
	// `…/prs` only writes; the task's CI read is where its PR rows surface.
	urls := func() []string {
		var out []string
		for _, p := range Get(t, fmt.Sprintf("/api/v2/tasks/%d/ci", fx.Task.Get("id").Int())).Get("prs").Arr() {
			out = append(out, p.Get("url").Str())
		}
		sort.Strings(out)
		return out
	}

	t.Run("PR urls off the PostToolUse hook", func(t *testing.T) {
		t.Run("records the PR a curl POST to the pulls endpoint created", func(t *testing.T) {
			// The shape ABC-1445 actually ran: `gh` was unusable, so the agent POSTed the payload
			// itself and printed the response's html_url.
			res := hook(`curl -s --resolve api.github.com:443:140.82.114.5 -H "Authorization: Bearer $(gh auth token)" `+
				`-X POST https://api.github.com/repos/Acme/widgets/pulls -d @pr.json`, pr)
			Status(t, res, 200)
			Eq(t, urls(), A{pr})
		})

		t.Run("ignores a read of the same endpoint", func(t *testing.T) {
			// `GET …/pulls` lists every open PR in the repo — the mis-attribution the gate exists for.
			hook(`curl -s https://api.github.com/repos/Acme/widgets/pulls`, fmt.Sprintf(`[{"html_url":"%s"}]`, other))
			Eq(t, urls(), A{pr}, "the listed PR is not this task's")
		})

		t.Run("still records a plain gh pr create", func(t *testing.T) {
			hook(`gh pr create --fill --base master`, other+"\n")
			Eq(t, urls(), A{other, pr})
		})
	})
}
