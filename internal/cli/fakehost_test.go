package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHost is a canned /api/v2 host: every route the CLI reads or writes, answering fixed bodies whose
// timestamps sit a fixed distance before now (so relative times render the same on every run). It
// records the requests it saw, for the tests that assert what the CLI sent.
type fakeHost struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []string // "METHOD path body"
	sess []string // each request's x-stackboard-session
	off  []string // extension ids reported enabled:false
	// Set after newFakeHost to answer a test's own pending question, run or settings.
	question, run, settings string
}

func newFakeHost(t *testing.T, off ...string) *fakeHost {
	now := time.Now().UnixMilli()
	// 20 s past each mark keeps every relative time ("10m ago") clear of a unit boundary, whatever the
	// rounding to seconds and the few ms between the fixture and the render.
	ago := func(d time.Duration) string { return fmt.Sprint(now - d.Milliseconds() - 20_000) }
	h := &fakeHost{off: off}
	task := func(id, key, title, col, extra string) string {
		return `{"id":` + id + `,"title":"` + title + `","jira_key":` + key + `,"column_id":"` + col + `","judge_mode":"default",` +
			`"judge_last_at":null,"jira_assignee_email":"dev@example.com","jira_issue_type":"Task","claude_session_id":null,` +
			`"last_user_prompt":null,"first_in_progress_at":null,"done_at":null,"created_at":` + ago(72*time.Hour) +
			`,"updated_at":` + ago(5*time.Minute) + `,"workspaces":[]` + extra + `}`
	}
	tasks := map[string]string{
		"7": `{"id":7,"title":"Wire the importer — and a title long enough to be truncated by the table","jira_key":"EX-7",` +
			`"column_id":"in_progress","judge_mode":"on","judge_last_at":` + ago(time.Hour) + `,"jira_assignee_email":"Dev@Example.com",` +
			`"jira_issue_type":"Story","claude_session_id":"importer-work","last_user_prompt":"keep going",` +
			`"first_in_progress_at":` + ago(26*time.Hour) + `,"done_at":null,"created_at":` + ago(96*time.Hour) +
			`,"updated_at":` + ago(2*time.Minute) + `,"workspaces":[{"repo_name":"api","branch_name":"dev/ex-7","worktree_path":"/tmp/wt/ex-7/api","repo_path":"/tmp/api","is_primary":1},` +
			`{"repo_name":"web","branch_name":null,"worktree_path":null,"repo_path":"/tmp/web","is_primary":0},{"repo_name":"api","branch_name":"x","worktree_path":null,"repo_path":null,"is_primary":0}]}`,
		"8":  task("8", `"EX-8"`, "Ship it", "done", ""),
		"9":  task("9", `null`, "Someone else's", "backlog", ""),
		"10": task("10", `"EX-10"`, "Odd lane", "obsolete", ""),
	}
	tasks["8"] = strings.Replace(tasks["8"], `"done_at":null`, `"done_at":`+ago(48*time.Hour), 1)
	tasks["9"] = strings.Replace(tasks["9"], `"dev@example.com"`, `"other@example.com"`, 1)
	run := `{"id":70,"task_id":7,"status":"running","context_tokens":48600,"session":{"pid":4242},"started_at":` + ago(3*time.Hour) +
		`,"ended_at":null,"last_activity_at":` + ago(10*time.Minute) + `,"compacted_at":null,"cleared_at":null}`
	question := `{"question":{"questions":[{"header":"Pick a fruit","question":"Which one?","multiSelect":false,"options":[` +
		`{"label":"Apple","description":"crisp"},{"label":"Pear"},{"label":"Plum","description":""}]}]}}`
	notifs := `{"items":[` +
		`{"id":11,"task_id":7,"run_id":70,"type":"ask_user_question","title":"Task 7 asks which fruit — a title well over fifty characters long","created_at":` + ago(90*time.Second) + `,"read_at":null,"orchestrator_project_id":null},` +
		`{"id":12,"task_id":null,"run_id":null,"type":"pr_merged","title":"Merged","created_at":` + ago(5*time.Hour) + `,"read_at":` + ago(4*time.Hour) + `,"orchestrator_project_id":3},` +
		`{"id":13,"task_id":8,"run_id":null,"type":"custom_kind_beyond_18","title":"Short","created_at":` + ago(50*time.Hour) + `,"read_at":null,"orchestrator_project_id":null}` +
		`],"unread":2}`
	ci := `{"prs":[{"url":"https://example.invalid/pr/5","number":5,"title":"Importer","state":"OPEN","review_decision":"APPROVED","mergeable":"MERGEABLE",` +
		`"checks":{"passed":4,"failed":1,"pending":0},"ask_review_posted":true,"ask_review_slack_url":null,"ask_review_channel":"#reviews"},` +
		`{"url":"https://example.invalid/pr/6","number":null,"title":null,"state":null,"review_decision":null,"mergeable":null,` +
		`"checks":{"passed":0,"failed":0,"pending":2},"ask_review_posted":false,"ask_review_slack_url":null,"ask_review_channel":null}],` +
		`"runs":[{"url":"https://example.invalid/run/1","status":"completed","conclusion":"failure","name":"test","workflow_name":"CI","created_at":1764680645000},` +
		`{"url":"https://example.invalid/run/2","status":"in_progress","conclusion":null,"name":"lint","workflow_name":null,"created_at":null}]}`

	mux := http.NewServeMux()
	j := func(code int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
		}
	}
	mux.HandleFunc("GET /api/v2/auth/tokens", j(200, `{"tokens":[{"id":"tk_1","name":"laptop","created_at":1764680645000}]}`))
	mux.HandleFunc("POST /api/v2/auth/tokens", j(201, `{"id":"tk_2","name":"phone","token":"sbt_example_secret","created_at":1764680645000}`))
	mux.HandleFunc("DELETE /api/v2/auth/tokens/{id}", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("GET /api/v2/notifications", j(200, notifs))
	mux.HandleFunc("PATCH /api/v2/notifications", j(200, `{"unread":1}`))
	mux.HandleFunc("GET /api/v2/tasks", func(w http.ResponseWriter, r *http.Request) {
		j(200, `{"items":[`+tasks["9"]+`,`+tasks["7"]+`,`+tasks["8"]+`,`+tasks["10"]+`]}`)(w, r)
	})
	mux.HandleFunc("GET /api/v2/tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		if t, ok := tasks[r.PathValue("id")]; ok {
			j(200, t)(w, r)
			return
		}
		j(404, `{"error":{"code":"not_found","message":"task `+r.PathValue("id")+` not found","details":null}}`)(w, r)
	})
	mux.HandleFunc("PATCH /api/v2/tasks/{id}", j(200, tasks["7"]))
	mux.HandleFunc("GET /api/v2/runs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("task_id") == "7" {
			j(200, `{"items":[`+run+`],"next_cursor":null}`)(w, r)
			return
		}
		j(200, `{"items":[],"next_cursor":null}`)(w, r)
	})
	override := func(set *string, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if *set != "" {
				body = *set
			}
			j(200, body)(w, r)
		}
	}
	mux.HandleFunc("GET /api/v2/runs/{id}", override(&h.run, run))
	mux.HandleFunc("GET /api/v2/runs/{id}/question", override(&h.question, question))
	mux.HandleFunc("GET /api/v2/settings", override(&h.settings, `{"parent_dir":"/tmp","branch_prefix":"dev","terminal":{"prompt_cache_ttl_sec":300},`+
		`"jira":{"email":"DEV@example.com","enabled":false,"sync_interval_min":5},"slack":{"user_token":""},`+
		`"providers":[{"id":"claude-api","type":"anthropic-api","env":{"ANTHROPIC_API_KEY":"","ANTHROPIC_BASE_URL":"https://api.example.invalid"}}],`+
		`"mcp":{"servers":[{"label":"local tool","command":"/Users/someone/bin/tool"}]}}`))
	mux.HandleFunc("PATCH /api/v2/settings", j(200, `{}`))
	mux.HandleFunc("GET /api/v2/status", j(200, `{"items":[{"id":"git","ok":true,"detail":"git 2.50"},{"id":"claude","ok":true,"detail":"2.1.0"},`+
		`{"id":"codex","ok":false,"detail":"not installed","hint":"install the Codex CLI"},{"id":"gh","ok":false,"detail":"not logged in"},`+
		`{"id":"slack","ok":false,"detail":"no token"}]}`))
	mux.HandleFunc("GET /api/v2/setup/presets", j(200, `{"items":[{"id":"generic","label":"Generic","description":"no team defaults","applied":true,"hints":{},"repos":[],"checks":[]},`+
		`{"id":"team","label":"Team","description":"a team's gateway","applied":false,"hints":{"api_key_label":"Gateway key"},"repos":[],"checks":[]}]}`))
	mux.HandleFunc("GET /api/v2/extensions", func(w http.ResponseWriter, r *http.Request) {
		var rows []string
		for _, id := range []string{"claude", "jira", "slack"} {
			on := "true"
			for _, o := range h.off {
				if o == id {
					on = "false"
				}
			}
			rows = append(rows, `{"id":"`+id+`","enabled":`+on+`}`)
		}
		j(200, `{"items":[`+strings.Join(rows, ",")+`]}`)(w, r)
	})
	mux.HandleFunc("GET /api/v2/tasks/{id}/ci", j(200, ci))
	mux.HandleFunc("GET /api/v2/tasks/{id}/tracking-prs", j(200, `{"items":[{"url":"https://example.invalid/pr/7","number":7,"title":"Upstream fix",`+
		`"state":"OPEN","review_decision":"REVIEW_REQUIRED","mergeable":null,"checks":{"passed":1,"failed":0,"pending":0},`+
		`"is_tracking":true,"ask_review":{"posted":false,"slack_url":null,"channel":null,"asked_at":null}}]}`))
	mux.HandleFunc("POST /api/v2/repos", j(201, `{"id":3,"path":"/tmp/repo","name":"repo"}`))
	mux.HandleFunc("POST /api/v2/tasks", j(201, task("42", `null`, "Hello world", "backlog", "")))
	mux.HandleFunc("POST /api/v2/tasks/{id}/start", j(200, `{"id":99,"task_id":42,"status":"running"}`))
	mux.HandleFunc("POST /api/v2/tasks/{id}/queue", j(200, `{"messages":["first","second"],"injected":false}`))
	mux.HandleFunc("GET /api/runs/{id}/buffer", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("format") == "text" {
			j(200, `{"text":"$ make test\nok  \tall green","running":true}`)(w, r)
			return
		}
		j(200, `{"data":"\u001b[1mraw\u001b[0m bytes","running":false,"offset":12}`)(w, r)
	})
	mux.HandleFunc("POST /api/runs/{id}/feedback", j(200, `{"ok":true}`))
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.reqs = append(h.reqs, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+string(b)))
		h.sess = append(h.sess, r.Header.Get("x-stackboard-session"))
		h.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *fakeHost) requests() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.reqs...)
}
