package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The goldens are the TS server's own answers (mcp-servers/agent-state/server.mjs run under node
// against a stub host): tools/list per session config, and every tool's request + result. One scrub
// applies to them and to tools.json alike: mark_obsolete's example ticket key reads ABC-1234.

const testCwd = "/tmp/sb test/cwd" // a space and slashes: the query encoding is exercised

type hostStub struct {
	mu       sync.Mutex
	ext      golden
	next     golden
	requests []map[string]any
}

type golden struct {
	Status int `json:"status"`
	Body   any `json:"body"`
}

func (h *hostStub) serve(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		reply := h.next
		if r.URL.Path == "/api/v2/extensions/tools" {
			reply = h.ext
		} else {
			b, _ := io.ReadAll(r.Body)
			var body any
			if len(b) > 0 {
				_ = json.Unmarshal([]byte(strings.ReplaceAll(string(b), testCwd, "{CWD}")), &body)
			}
			u := strings.ReplaceAll(r.URL.RequestURI(), url.QueryEscape(testCwd), "{CWD}")
			h.requests = append(h.requests, map[string]any{"method": r.Method, "url": u, "body": body})
		}
		w.WriteHeader(reply.Status)
		if s, ok := reply.Body.(string); ok {
			io.WriteString(w, s)
		} else {
			json.NewEncoder(w).Encode(reply.Body)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func connect(t *testing.T, cfg Config) *sdk.ClientSession {
	t.Helper()
	ctx := context.Background()
	st, ct := sdk.NewInMemoryTransports()
	srv := NewServer(ctx, cfg)
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

var configs = map[string]struct {
	env Config
	ext golden
}{
	"base":            {Config{Meet: true, Orchestrator: true}, golden{404, map[string]any{}}},
	"noorch":          {Config{Meet: true}, golden{404, map[string]any{}}},
	"chat":            {Config{Meet: true, Chat: true, Orchestrator: true}, golden{404, map[string]any{}}},
	"chat_ext":        {Config{Meet: true, Chat: true}, golden{200, map[string]any{"items": []any{extEcho}, "disabled": []any{"email_post"}}}},
	"withdrawn_all":   {Config{Meet: true}, golden{200, map[string]any{"items": []any{extEcho}, "disabled": []any{"slack_post", "queue_pr_comment", "email_post", "jira_propose", "generate_image"}}}},
	"withdrawn_some":  {Config{Meet: true}, golden{200, map[string]any{"items": []any{}, "disabled": []any{"email_post", "jira_propose"}}}},
	"withdrawn_slack": {Config{Meet: true}, golden{200, map[string]any{"items": []any{}, "disabled": []any{"slack_post"}}}},
	"withdrawn_pr":    {Config{Meet: true}, golden{200, map[string]any{"items": []any{}, "disabled": []any{"queue_pr_comment"}}}},
}

var extEcho = map[string]any{"name": "ext_echo", "extension": "demo", "description": "Echo it back.", "input": json.RawMessage(
	`{"msg":{"type":"string","description":"What to echo","required":true},"n":{"type":"number"},` +
		`"flag":{"type":"boolean","description":"A flag"},"tags":{"type":"string[]","required":true}}`)}

func session(t *testing.T, name string, host *hostStub, srv *httptest.Server) *sdk.ClientSession {
	c := configs[name]
	host.ext = c.ext
	cfg := c.env
	cfg.HookBase, cfg.RunID, cfg.Cwd = srv.URL, "42", testCwd
	return connect(t, cfg)
}

// decode re-reads a value as plain JSON (so key order and Go types drop out of the comparison).
func decode(t *testing.T, v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func TestToolsListMatchesTS(t *testing.T) {
	raw, err := os.ReadFile("testdata/tools_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string][]map[string]any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	host := &hostStub{}
	srv := host.serve(t)
	for name := range configs {
		cs := session(t, name, host, srv)
		res, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]any{}
		var gotNames, wantNames []string
		for _, tool := range res.Tools {
			got[tool.Name] = decode(t, tool)
			gotNames = append(gotNames, tool.Name)
		}
		for _, w := range want[name] {
			delete(w, "execution") // the Go SDK has no tool.execution; absent means taskSupport "forbidden"
			n := w["name"].(string)
			wantNames = append(wantNames, n)
			if !reflect.DeepEqual(got[n], decode(t, w)) {
				g, _ := json.Marshal(got[n])
				x, _ := json.Marshal(w)
				t.Errorf("%s / %s:\n got %s\nwant %s", name, n, g, x)
			}
		}
		sort.Strings(gotNames)
		sort.Strings(wantNames)
		if !reflect.DeepEqual(gotNames, wantNames) {
			t.Errorf("%s: tools %v, want %v", name, gotNames, wantNames)
		}
	}
}

type call struct {
	Name     string           `json:"name"`
	Args     map[string]any   `json:"args"`
	Reply    golden           `json:"reply"`
	Requests []map[string]any `json:"requests"`
	Result   struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	} `json:"result"`
}

func TestToolCallsMatchTS(t *testing.T) {
	raw, err := os.ReadFile("testdata/calls_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g struct{ Calls, Ext, Down []call }
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	host := &hostStub{}
	srv := host.serve(t)
	run := func(cs *sdk.ClientSession, cases []call, checkRequests bool) {
		for i, c := range cases {
			host.mu.Lock()
			host.next, host.requests = c.Reply, []map[string]any{}
			host.mu.Unlock()
			res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: c.Name, Arguments: c.Args})
			if err != nil {
				t.Fatalf("%d %s: %v", i, c.Name, err)
			}
			text := res.Content[0].(*sdk.TextContent).Text
			if text != c.Result.Content[0].Text || res.IsError != c.Result.IsError {
				t.Errorf("%d %s %v:\n got %q (error %v)\nwant %q (error %v)", i, c.Name, c.Args, text, res.IsError,
					c.Result.Content[0].Text, c.Result.IsError)
			}
			if checkRequests && !reflect.DeepEqual(decode(t, host.requests), decode(t, c.Requests)) {
				t.Errorf("%d %s requests:\n got %v\nwant %v", i, c.Name, host.requests, c.Requests)
			}
		}
	}
	run(session(t, "base", host, srv), g.Calls, true)
	run(session(t, "withdrawn_all", host, srv), g.Ext, true)
	down := connect(t, Config{Meet: true, HookBase: "http://127.0.0.1:9", Orchestrator: true, Cwd: testCwd})
	run(down, g.Down, false)
}

// The stdio server exits 0 on stdin EOF (test/mcp-server-loads), and a chat session gets only the
// task-free tools (test/mcp-chat-tools): both pinned above through the same server.
func TestRunReturnsOnEOF(t *testing.T) {
	r, w, _ := os.Pipe()
	w.Close()
	old := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = old }()
	if err := Run(context.Background(), Config{HookBase: "http://127.0.0.1:9"}); err != nil {
		t.Fatalf("EOF must be a clean exit: %v", err)
	}
}

// A remote (SSH) session is never offered a tool that names a path on the host.
func TestRemoteOmitsHostPathTools(t *testing.T) {
	host := &hostStub{}
	srv := host.serve(t)
	host.ext = golden{404, map[string]any{}}
	for _, remote := range []bool{false, true} {
		cs := connect(t, Config{Remote: remote, HookBase: srv.URL, RunID: "42", Cwd: testCwd})
		res, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, tl := range res.Tools {
			got[tl.Name] = true
		}
		for _, n := range hostPathTools {
			if got[n] == remote {
				t.Errorf("remote=%v: %s offered=%v", remote, n, got[n])
			}
		}
		if !got["mark_pending_done"] {
			t.Errorf("remote=%v: lost the rest of the tools", remote)
		}
	}
}

// suggest_meet_questions is the meeting copilot's alone: no other session is offered it.
func TestMeetToolsOnlyForMeeting(t *testing.T) {
	host := &hostStub{}
	srv := host.serve(t)
	host.ext = golden{404, map[string]any{}}
	for _, meet := range []bool{false, true} {
		res, err := connect(t, Config{Meet: meet, HookBase: srv.URL, RunID: "42", Cwd: testCwd}).ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, tl := range res.Tools {
			got[tl.Name] = true
		}
		for _, n := range meetTools {
			if got[n] != meet {
				t.Errorf("meet=%v: %s offered=%v", meet, n, got[n])
			}
		}
		if !got["propose_action_items"] {
			t.Errorf("meet=%v: lost propose_action_items", meet)
		}
	}
}
