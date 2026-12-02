package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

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

func routeFixture(t *testing.T) (*http.ServeMux, *fakeSlack, int64, int64) {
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
	s := &fakeSlack{}
	RegisterRoutes(mux, RouteDeps{Tasks: ts, Runs: rs, Slack: s})
	return mux, s, task.ID, run.ID
}

func send(mux *http.ServeMux, method, url, body string) (int, map[string]any) {
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, url, strings.NewReader(body)))
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec.Code, m
}

func TestPastebinRoute(t *testing.T) {
	mux, _, _, run := routeFixture(t)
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

func TestSlackRoute(t *testing.T) {
	mux, s, _, run := routeFixture(t)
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
