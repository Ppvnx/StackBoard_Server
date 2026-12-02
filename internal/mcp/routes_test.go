package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

type fakeOrch struct{ calls []string }

func (f *fakeOrch) note(s string) { f.calls = append(f.calls, s) }

func (f *fakeOrch) FinalizePRD(_ context.Context, id int64, prd string, d, p any) (string, error) {
	f.note("prd:" + prd)
	if prd == "" {
		return "", errors.New("No PRD found.")
	}
	return "docs/p.md", nil
}
func (f *fakeOrch) FinalizeDesign(_ context.Context, id int64, design string, assets []string) (string, []string, error) {
	f.note("design:" + strings.Join(assets, ","))
	return "docs/d.md", nil, nil
}
func (f *fakeOrch) CreateChildCard(_ context.Context, id int64, c ChildCard) (ChildCardResult, error) {
	f.note("card:" + c.CardType + ":" + strings.Join(c.DependsOn, ","))
	return ChildCardResult{JiraKey: "SB-9", FeatureID: c.FeatureID, Unresolved: []string{"F0"}}, nil
}
func (f *fakeOrch) FinalizePlan(_ context.Context, id int64, spec string) (string, error) {
	return "", errors.New("create at least one card with create_subtask before finalizing the plan")
}
func (f *fakeOrch) FinishReviewRound(_ context.Context, id int64, run *int64, phases []any) (map[string]any, error) {
	return map[string]any{"done": true, "round": 2}, nil
}
func (f *fakeOrch) FinishPrReview(_ context.Context, id int64, approved bool, summary string, run *int64, skip bool, reason, conf string) map[string]any {
	f.note("review:" + reason)
	return map[string]any{"message": "m"}
}
func (f *fakeOrch) FinishVerification(context.Context, int64, bool, string, *int64, []string, string) map[string]any {
	return nil
}
func (f *fakeOrch) FinishReportBlocked(_ context.Context, id int64, b Blocker, run *int64) map[string]any {
	f.note("blocked:" + b.Type + ":" + b.Question)
	return map[string]any{"message": "parked"}
}
func (f *fakeOrch) FinishActionResult(_ context.Context, id int64, s string, run *int64) map[string]any {
	f.note("action:" + s)
	return map[string]any{}
}
func (f *fakeOrch) FinishAudit(context.Context, int64, bool, string, *int64) map[string]any {
	return nil
}

type fakeSlack struct {
	linked []SlackConversation
	sent   []SlackSend
}

func (f *fakeSlack) Available() bool { return true }
func (f *fakeSlack) LinkedConversations(context.Context, string) []SlackConversation {
	return f.linked
}
func (f *fakeSlack) ChannelForRepo(string) string                      { return "" }
func (f *fakeSlack) OpenIM(_ context.Context, u string) (string, bool) { return "D" + u[1:], true }
func (f *fakeSlack) Enqueue(_ context.Context, s SlackSend) (int64, *int64, error) {
	f.sent = append(f.sent, s)
	at := int64(1700000000)
	return 11, &at, nil
}

func routeFixture(t *testing.T) (*http.ServeMux, *fakeOrch, *fakeSlack, int64, int64) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	ts := &tasks.Service{DB: d, Bus: bus.New()}
	task, err := ts.Create(context.Background(), tasks.CreateInput{Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	rs := &runs.Store{DB: d}
	run, err := rs.Create(task.ID, runs.CreateOpts{})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	o, s := &fakeOrch{}, &fakeSlack{}
	RegisterRoutes(mux, RouteDeps{Tasks: ts, Runs: rs, Slack: s, Orchestrator: o})
	return mux, o, s, task.ID, run.ID
}

func send(mux *http.ServeMux, method, url, body string) (int, map[string]any) {
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, url, strings.NewReader(body)))
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec.Code, m
}

func TestPastebinRoute(t *testing.T) {
	mux, _, _, _, run := routeFixture(t)
	q := "/api/mcp/pastebin?run=" + itoa(run)
	if code, m := send(mux, "POST", q, `{"content":"note 😀"}`); code != 200 || m["ok"] != true || m["content"] != "note 😀" {
		t.Fatalf("%d %v", code, m)
	}
	if code, m := send(mux, "GET", q, ""); code != 200 || m["content"] != "note 😀" {
		t.Fatalf("%d %v", code, m)
	}
	if code, m := send(mux, "POST", q, `{"content":5}`); code != 400 || m["error"] != "content (string) required" {
		t.Fatalf("%d %v", code, m)
	}
	if code, m := send(mux, "GET", "/api/mcp/pastebin?run=999&cwd=/nowhere", ""); code != 404 || m["error"] != "task not found" {
		t.Fatalf("%d %v", code, m)
	}
	if code, _ := send(mux, "GET", "/api/mcp/pastebin", ""); code != 404 {
		t.Fatal("no run, no cwd: 404")
	}
}

func TestStageRoutes(t *testing.T) {
	mux, o, _, _, run := routeFixture(t)
	r := "?run=" + itoa(run)
	cases := []struct {
		path, body string
		code       int
		want       map[string]any
	}{
		{"/api/mcp/prd", `{"prd":"# P"}`, 200, map[string]any{"ok": true, "path": "docs/p.md"}},
		{"/api/mcp/prd", `{}`, 400, map[string]any{"error": "No PRD found."}},
		{"/api/mcp/design", `{"assets":["a.png"," ",3]}`, 200, map[string]any{"ok": true, "path": "docs/d.md", "assets": []any{}}},
		{"/api/mcp/plan", `{"action":"create_subtask","feature_id":" F1 ","title":"t","card_type":"bogus","depends_on":["F0",""]}`, 200,
			map[string]any{"ok": true, "jiraKey": "SB-9", "featureId": "F1", "unresolved": []any{"F0"},
				"message": "Created card SB-9 (F1). Could not resolve dependencies F0 — create those cards first, then this one."}},
		{"/api/mcp/plan", `{"action":"create_subtask","title":"t"}`, 400, map[string]any{"error": "create_subtask needs a feature_id and a title"}},
		{"/api/mcp/plan", `{"action":"finalize","spec":"s"}`, 400, map[string]any{"error": "create at least one card with create_subtask before finalizing the plan"}},
		{"/api/mcp/plan", `{}`, 400, map[string]any{"error": "unknown action: undefined"}},
		{"/api/mcp/review-round", `{"phases":[]}`, 200, map[string]any{"ok": true, "done": true, "round": float64(2)}},
		{"/api/mcp/pr-review", `{"approved":"yes"}`, 400, map[string]any{"error": "report_pr_review needs a boolean `approved`"}},
		{"/api/mcp/pr-review", `{"approved":false,"reason":"defect"}`, 200, map[string]any{"ok": true, "message": "m"}},
		{"/api/mcp/verify", `{}`, 400, map[string]any{"error": "report_verification needs a boolean `passed`"}},
		{"/api/mcp/verify", `{"passed":true}`, 200, map[string]any{"ok": true}},
		{"/api/mcp/blocked", `{"type":"decision","label":"l"}`, 400, map[string]any{"error": "a decision blocker needs `question` (what the user must decide)"}},
		{"/api/mcp/blocked", `{"type":"external_pr","label":"l"}`, 400, map[string]any{"error": "an external_pr blocker needs `pr_url` (the PR the monitor should watch)"}},
		{"/api/mcp/blocked", `{"type":"nope","label":"l"}`, 400, map[string]any{"error": "report_blocked needs a `type` (external_pr | external_condition | decision) and a `label`"}},
		{"/api/mcp/blocked", `{"type":"decision","label":" l ","question":" q? "}`, 200, map[string]any{"ok": true, "message": "parked"}},
		{"/api/mcp/action-result", `{"summary":"  "}`, 400, map[string]any{"error": "report_action_result needs a `summary` (what you did + what you observed)"}},
		{"/api/mcp/action-result", `{"summary":" deployed "}`, 200, map[string]any{"ok": true}},
		{"/api/mcp/audit", `{"delivered":1}`, 400, map[string]any{"error": "finish_audit needs a boolean `delivered`"}},
	}
	for _, c := range cases {
		code, m := send(mux, "POST", c.path+r, c.body)
		if code != c.code || !reflect.DeepEqual(m, c.want) {
			t.Errorf("%s %s: %d %v, want %d %v", c.path, c.body, code, m, c.code, c.want)
		}
	}
	want := []string{"prd:# P", "prd:", "design:a.png", "card:code:F0", "review:", "blocked:decision:q?", "action:deployed"}
	if !reflect.DeepEqual(o.calls, want) {
		t.Errorf("calls %v, want %v", o.calls, want)
	}
	// resolution B never falls back to the QUERY cwd; every route 404s an unknown caller
	for _, p := range []string{"/api/mcp/audit", "/api/mcp/prd", "/api/mcp/review-round"} {
		if code, m := send(mux, "POST", p+"?run=999&cwd=/x", `{"delivered":true}`); code != 404 || m["error"] != "task not found" {
			t.Errorf("%s: %d %v", p, code, m)
		}
	}
}

func TestSlackRoute(t *testing.T) {
	mux, _, s, _, run := routeFixture(t)
	q := "/api/mcp/slack?run=" + itoa(run)
	if code, m := send(mux, "POST", q, `{"text":"  "}`); code != 400 || m["error"] != "text (non-empty string) required" {
		t.Fatalf("%d %v", code, m)
	}
	if code, m := send(mux, "POST", q, `{"text":"hi"}`); code != 400 || !strings.HasPrefix(m["error"].(string), "no channel given") {
		t.Fatalf("%d %v", code, m)
	}
	code, m := send(mux, "POST", q, `{"text":"hi","channel":"U0123456"}`)
	if code != 200 || m["channel"] != "D0123456" || m["queued"] != true || m["id"] != float64(11) || m["fireAt"] != float64(1700000000) {
		t.Fatalf("a user id opens a DM: %d %v", code, m)
	}
	if got := s.sent[0]; got.ChannelName != nil || *got.TaskKey == "" {
		t.Fatalf("a bare id has no display name: %+v", got)
	}

	s.linked = []SlackConversation{
		{Kind: "channel", Channel: "C1", ChannelName: "eng", Ts: "1.0", ThreadTs: "1.0", Permalink: "https://s/1"},
		{Kind: "dm", Channel: "D2", Author: "U9", AuthorName: "Sam", Ts: "2.0"},
	}
	if code, m = send(mux, "POST", q, `{"text":"hi"}`); code != 200 || m["channel"] != "C1" {
		t.Fatalf("defaults to the oldest linked thread: %d %v", code, m)
	}
	if last := s.sent[len(s.sent)-1]; *last.ThreadTs != "1.0" || *last.ChannelName != "eng" {
		t.Fatalf("%+v", last)
	}
	if code, m = send(mux, "POST", q, `{"text":"hi","thread_ts":"2.0"}`); code != 200 || m["channel"] != "D2" {
		t.Fatalf("%d %v", code, m)
	}
	if last := s.sent[len(s.sent)-1]; last.ThreadTs != nil || *last.ChannelName != "Sam" {
		t.Fatalf("%+v", last)
	}
	code, m = send(mux, "POST", q, `{"text":"hi","channel":"#random"}`)
	if code != 400 || m["error"] != `this task is linked to Slack — slack_post can only reply to a linked thread, and channel "#random" isn't one. `+
		`Reply to one of: #eng (thread_ts 1.0 https://s/1); DM with Sam (thread_ts 2.0). Omit channel and thread_ts to default to the oldest (#eng (thread_ts 1.0 https://s/1)).` {
		t.Fatalf("%d %v", code, m)
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }
