package oneshot

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func init() { retryDelay = time.Millisecond }

// newRunner boots a runner over a temp DB and a settings file holding providers/launchers, with HOME and
// the DB dir isolated (the CLI path hardlinks under paths.Bin()).
func newRunner(t *testing.T, doc string) (*Runner, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("STACKBOARD_DB", filepath.Join(dir, "db.sqlite"))
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := settings.Open(path, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return Init(Deps{DB: d, Bus: bus.New(), Settings: store.Get}), d
}

func apiDoc(typ, base, model string) string {
	envKey := map[string]string{"anthropic-api": `"ANTHROPIC_BASE_URL":%q,"ANTHROPIC_API_KEY":"k"`,
		"openai-api": `"OPENAI_BASE_URL":%q,"OPENAI_API_KEY":"k"`}[typ]
	return fmt.Sprintf(`{"providers":[{"id":"p","type":%q,"env":{`+envKey+`}}],
		"launchers":[{"name":"api-sonnet","provider":"p","model":%q}],
		"default_launcher":"api-sonnet","launcher_roles":{"oneshot_easy":"api-sonnet","oneshot_medium":"api-sonnet"}}`,
		typ, base, model)
}

type stub struct {
	mu     sync.Mutex
	bodies []map[string]any
	hits   atomic.Int32
}

func (s *stub) serve(t *testing.T, answer func(n int, body map[string]any) (int, string)) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		s.mu.Lock()
		s.bodies = append(s.bodies, m)
		s.mu.Unlock()
		code, text := answer(int(s.hits.Add(1)), m)
		w.WriteHeader(code)
		io.WriteString(w, text)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func judgeAgent() agents.Agent {
	for _, a := range agents.BuiltinAgents() {
		if a.ID == "judge" {
			a.LauncherName = "api-sonnet"
			return a
		}
	}
	panic("no judge")
}

type row struct {
	AgentID            string
	OK, Cached         int
	Reason, Outputs    sql.NullString
	In, Out, CacheRead sql.NullInt64
	Launcher, Model    sql.NullString
	FlowID             sql.NullString
	TaskID             sql.NullInt64
}

func rows(t *testing.T, d *sql.DB) []row {
	t.Helper()
	rs, err := d.Query(`SELECT agent_id, ok, cached, reason, outputs, input_tokens, output_tokens, cache_read_tokens,
		launcher, model, flow_id, task_id FROM oneshot_run ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []row
	for rs.Next() {
		var r row
		if err := rs.Scan(&r.AgentID, &r.OK, &r.Cached, &r.Reason, &r.Outputs, &r.In, &r.Out, &r.CacheRead,
			&r.Launcher, &r.Model, &r.FlowID, &r.TaskID); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func TestParseOutputsMatchesTS(t *testing.T) {
	raw, err := os.ReadFile("testdata/parse_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Outputs []agents.OutputKey
		Raw     string
		Want    struct {
			OK      bool              `json:"ok"`
			Outputs map[string]string `json:"outputs"`
			Reason  string            `json:"reason"`
		}
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for i, c := range cases {
		got := ParseOutputs(c.Outputs, c.Raw)
		if got.OK != c.Want.OK || got.Reason != c.Want.Reason || (got.OK && !reflect.DeepEqual(got.Outputs, c.Want.Outputs)) {
			t.Errorf("case %d %q: got %+v, want %+v", i, c.Raw, got, c.Want)
		}
	}
}

func TestRenderTemplateIsSequentialInOrder(t *testing.T) {
	got := RenderTemplate("{a} {b} {c}", [][2]string{{"a", "{b}"}, {"b", "B"}})
	if got != "B B {c}" { // a value holding {b} is substituted by the later key; unknown {c} stays
		t.Fatalf("got %q", got)
	}
}

func TestRunAgentLogsCachesAndEmits(t *testing.T) {
	var s stub
	srv := s.serve(t, func(int, map[string]any) (int, string) {
		return 200, `{"content":[{"type":"text","text":"{\"column\":\"in_review\",\"reason\":\"opened PR\"}"}],
			"usage":{"input_tokens":10,"cache_read_input_tokens":4,"output_tokens":7}}`
	})
	r, d := newRunner(t, apiDoc("anthropic-api", srv.URL+"/", "m1"))
	var events []bus.OneshotRunCreatedPayload
	r.Bus.On(bus.OneshotRunCreated, func(p any) { events = append(events, p.(bus.OneshotRunCreatedPayload)) })
	inputs := [][2]string{{"transcript_user", "do it"}, {"transcript_assistant", "done"},
		{"manager_addendum", ""}, {"testing_constraint", ""}}
	for i := 0; i < 2; i++ {
		got := r.RunAgent(context.Background(), judgeAgent(), inputs, AgentOpts{TaskID: 7, FlowID: "session_stop"})
		if !got.OK || got.Outputs["column"] != "in_review" || got.Outputs["reason"] != "opened PR" {
			t.Fatalf("run %d: %+v", i, got)
		}
	}
	if s.hits.Load() != 1 {
		t.Fatalf("the second call should be a cache hit; server saw %d", s.hits.Load())
	}
	body := s.bodies[0]
	if body["model"] != "m1" || body["max_tokens"] != float64(256) || !strings.Contains(body["system"].(string), "StackBoard Judge") {
		t.Fatalf("request body %v", body)
	}
	got := rows(t, d)
	if len(got) != 2 || got[0].Cached != 0 || got[1].Cached != 1 || got[0].In.Int64 != 10 || got[0].CacheRead.Int64 != 4 ||
		got[1].In.Valid || got[0].FlowID.String != "session_stop" || got[0].TaskID.Int64 != 7 || got[0].Launcher.String != "api-sonnet" ||
		got[0].Outputs.String != `{"column":"in_review","reason":"opened PR"}` {
		t.Fatalf("rows %+v", got)
	}
	if len(events) != 2 || events[0].AgentID != "judge" || *events[0].TaskID != 7 {
		t.Fatalf("events %+v", events)
	}
}

func TestRunAgentFailedParseStillBills(t *testing.T) {
	var s stub
	srv := s.serve(t, func(int, map[string]any) (int, string) {
		return 200, `{"content":[{"type":"text","text":"I think it is in review"}],"usage":{"input_tokens":5,"output_tokens":2}}`
	})
	r, d := newRunner(t, apiDoc("anthropic-api", srv.URL, "m1"))
	got := r.RunAgent(context.Background(), judgeAgent(), nil, AgentOpts{})
	if got.OK || !strings.HasPrefix(got.Reason, "unparseable output JSON: I think") {
		t.Fatalf("%+v", got)
	}
	rs := rows(t, d)
	if len(rs) != 1 || rs[0].OK != 0 || rs[0].In.Int64 != 5 || rs[0].Outputs.Valid || !rs[0].Reason.Valid {
		t.Fatalf("%+v", rs)
	}
}

func TestRunTextAndCallByRole(t *testing.T) {
	var s stub
	long := strings.Repeat("x", 2500)
	srv := s.serve(t, func(int, map[string]any) (int, string) {
		b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "  " + long + "  "}}},
			"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 9, "prompt_tokens_details": map[string]any{"cached_tokens": 60}}})
		return 200, string(b)
	})
	_, d := newRunner(t, apiDoc("openai-api", srv.URL, "gpt-x"))
	text, err := Call(context.Background(), "oneshot_easy", "the prompt", Opts{AgentID: "ext:demo:title", System: "sys", TaskID: 3})
	if err != nil || text != long {
		t.Fatalf("%v %d", err, len(text))
	}
	body := s.bodies[0]
	if body["max_tokens"] != float64(1024) || body["model"] != "gpt-x" {
		t.Fatalf("%v", body)
	}
	rs := rows(t, d)
	var stored map[string]string
	_ = json.Unmarshal([]byte(rs[0].Outputs.String), &stored)
	if len(stored["text"]) != 2000 || rs[0].In.Int64 != 40 || rs[0].CacheRead.Int64 != 60 || rs[0].Out.Int64 != 9 {
		t.Fatalf("usage normalised and text clipped: %+v", rs[0])
	}
	if _, err := Call(context.Background(), "", "p", Opts{}); err == nil {
		t.Fatal("an unnamed call must be refused")
	}
}

func TestAnthropicRetriesOnlyTransients(t *testing.T) {
	for _, c := range []struct {
		status    int
		wantHits  int32
		wantError string
	}{
		{500, 2, "api error 500: boom"},
		{429, 2, "api error 429: boom"},
		{400, 1, "api error 400: boom"},
	} {
		var s stub
		srv := s.serve(t, func(int, map[string]any) (int, string) { return c.status, "  boom \n" })
		_, _, err := callAPI(context.Background(), srv.URL, "k", "m", "s", "u", time.Second, 10)
		if err == nil || err.Error() != c.wantError || s.hits.Load() != c.wantHits {
			t.Errorf("%d: err %v hits %d", c.status, err, s.hits.Load())
		}
	}
	var s stub
	srv := s.serve(t, func(int, map[string]any) (int, string) { time.Sleep(200 * time.Millisecond); return 200, "{}" })
	_, _, err := callAPI(context.Background(), srv.URL, "k", "m", "s", "u", 20*time.Millisecond, 10)
	if err == nil || err.Error() != "request timed out after 20ms" {
		t.Fatalf("timeout: %v", err)
	}
}

// The reasoning switches (test/judge-reasoning-budget): each gated on its provider, never beside
// response_format, Fireworks keeping reasoning with headroom and falling back ONCE.
func TestOpenAIReasoningSwitches(t *testing.T) {
	for _, c := range []struct{ base, model, want string }{
		{"https://openrouter.ai/api/v1", "m", `{"model":"m","max_tokens":256,"messages":[{"role":"system","content":"s"},{"role":"user","content":"u"}],"reasoning":{"enabled":false}}`},
		{"https://api.minimax.io/v1", "m", `{"model":"m","max_tokens":256,"messages":[{"role":"system","content":"s"},{"role":"user","content":"u"}],"thinking":{"type":"disabled"}}`},
		{"https://generativelanguage.googleapis.com/v1beta/openai", "g", `{"model":"g","max_tokens":256,"messages":[{"role":"system","content":"s"},{"role":"user","content":"u"}],"reasoning_effort":"none"}`},
		{"https://gateway.example/v1", "fireworks/accounts/x/models/y", `{"model":"fireworks/accounts/x/models/y","max_tokens":1280,"messages":[{"role":"system","content":"s"},{"role":"user","content":"u"}]}`},
		{"https://api.openai.com/v1", "m", `{"model":"m","max_tokens":256,"messages":[{"role":"system","content":"s"},{"role":"user","content":"u"}]}`},
	} {
		if got := string(openAIBody(c.base, c.model, "s", "u", 256, true, false)); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.base, got, c.want)
		}
	}
	if got := string(openAIBody("https://openrouter.ai", "m", "s", "u", 256, false, false)); strings.Contains(got, "reasoning") {
		t.Errorf("non-classifier calls send no switch: %s", got)
	}

	exhausted := `{"choices":[{"message":{"content":""},"finish_reason":"length"}],"usage":{"completion_tokens_details":{"reasoning_tokens":250}}}`
	var s stub
	srv := s.serve(t, func(n int, _ map[string]any) (int, string) {
		if n == 1 {
			return 200, exhausted
		}
		return 200, `{"choices":[{"message":{"content":"{\"column\":\"in_review\"}"}}]}`
	})
	raw, _, err := callOpenAI(context.Background(), srv.URL+"/fireworks", "k", "m", "s", "u", time.Second, 256, true)
	if err != nil || raw != `{"column":"in_review"}` {
		t.Fatalf("fallback: %q %v", raw, err)
	}
	if s.bodies[0]["max_tokens"] != float64(1280) || s.bodies[0]["reasoning_effort"] != nil ||
		s.bodies[1]["max_tokens"] != float64(256) || s.bodies[1]["reasoning_effort"] != "none" {
		t.Fatalf("bodies %v", s.bodies)
	}

	var o stub
	srv2 := o.serve(t, func(int, map[string]any) (int, string) { return 200, exhausted })
	_, _, err = callOpenAI(context.Background(), srv2.URL, "k", "m", "s", "u", time.Second, 256, true)
	if err == nil || err.Error() != "no answer within max_tokens=256 (finish_reason=length, 250 reasoning tokens)" || o.hits.Load() != 1 {
		t.Fatalf("other providers report the budget and stop: %v (%d hits)", err, o.hits.Load())
	}
}

// The CLI fallback: stdin closed at once, --safe-mode for a subscription seat, --bare otherwise, and
// agent teams off LAST in the --settings env (test/launcher-auth, test/agent-teams-off).
func TestCLIFallback(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fakeclaude")
	argsFile := filepath.Join(dir, "args")
	os.WriteFile(script, []byte("#!/bin/sh\ncat >/dev/null\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done > "+argsFile+
		"\necho '{\"result\":\" {\\\"column\\\":\\\"in_review\\\",\\\"reason\\\":\\\"r\\\"} \",\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}'\n"), 0o755)
	for _, c := range []struct {
		env, want, notWant string
	}{
		{`{}`, "--safe-mode", "--bare"},
		{`{"ANTHROPIC_API_KEY":"sk"}`, "--bare", "--safe-mode"},
	} {
		doc := fmt.Sprintf(`{"providers":[{"id":"sub","type":"claude-code","env":%s}],
			"launchers":[{"name":"claude-sub","provider":"sub","cmd":%q}],"default_launcher":"claude-sub"}`, c.env, script)
		r, d := newRunner(t, doc)
		a := judgeAgent()
		a.LauncherName = "claude-sub"
		got := r.RunAgent(context.Background(), a, nil, AgentOpts{Cwd: dir})
		if !got.OK || got.Outputs["column"] != "in_review" {
			t.Fatalf("%s: %+v", c.env, got)
		}
		args, _ := os.ReadFile(argsFile)
		lines := strings.Split(strings.TrimSpace(string(args)), "\n")
		joined := "\n" + string(args)
		if !strings.Contains(joined, "\n"+c.want+"\n") || strings.Contains(joined, "\n"+c.notWant+"\n") {
			t.Fatalf("%s: args %q", c.env, lines)
		}
		if settingsArg := lines[len(lines)-1]; !strings.HasSuffix(settingsArg, `"CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS":"0"}}`) {
			t.Fatalf("agent teams off last: %q", settingsArg)
		}
		if rs := rows(t, d); rs[0].In.Int64 != 3 {
			t.Fatalf("CLI usage: %+v", rs)
		}
	}
}

func TestFailureStreakAndRoute(t *testing.T) {
	r, d := newRunner(t, `{}`)
	ok := "x"
	r.record(entry{AgentID: "a", StartedAt: 100, OK: true, Text: &ok})
	st, _ := FailureStreak(context.Background(), d)
	if st.Failures != 0 {
		t.Fatalf("%+v", st)
	}
	for i := 0; i < FailThreshold; i++ {
		r.record(entry{AgentID: fmt.Sprintf("agent%d", i), StartedAt: int64(200 + i), Reason: fmt.Sprintf("down %d", i)})
	}
	st, _ = FailureStreak(context.Background(), d)
	if st.Failures != 3 || *st.Since != 200 || *st.Reason != "down 2" || *st.AgentID != "agent2" {
		t.Fatalf("%+v", st)
	}

	mux := http.NewServeMux()
	Register(mux, d)
	get := func(q string) (int, map[string]any) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v2/oneshot-runs"+q, nil))
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m
	}
	code, body := get("?limit=2")
	items := body["items"].([]any)
	first := items[0].(map[string]any)
	if code != 200 || len(items) != 2 || first["agent_id"] != "agent2" || first["ok"] != false ||
		first["started_at"] != float64(202000) || first["outputs"] != nil || first["reason"] != "down 2" {
		t.Fatalf("%d %v", code, body)
	}
	if _, has := first["input_tokens"]; has {
		t.Fatal("token columns are not on the wire")
	}
	code, body = get("?agent=a")
	if code != 200 || len(body["items"].([]any)) != 1 || body["items"].([]any)[0].(map[string]any)["outputs"].(map[string]any)["text"] != "x" {
		t.Fatalf("%v", body)
	}
	if code, body = get("?limit=0"); code != 400 || body["error"].(map[string]any)["code"] != "invalid_request" {
		t.Fatalf("%d %v", code, body)
	}
	if code, _ = get("?task_id=-1"); code != 400 {
		t.Fatal("task_id must be positive")
	}
}

func TestWatchHealthRaisesOncePastThresholdAndClears(t *testing.T) {
	r, d := newRunner(t, `{}`)
	events := make(chan string, 16)
	off := WatchHealth(r.Bus, d, func(title string) { events <- "raise:" + title }, func() { events <- "clear" })
	defer off()
	next := func() string {
		select {
		case e := <-events:
			return e
		case <-time.After(2 * time.Second):
			return "none"
		}
	}
	for i := 1; i <= FailThreshold; i++ {
		r.record(entry{AgentID: "judge", StartedAt: 1, Reason: "dial tcp: no such host"})
		if i == FailThreshold {
			if got := next(); got != "raise:Agent LLM calls failing — 3 in a row (judge: dial tcp: no such host)" {
				t.Fatalf("%q", got)
			}
		}
	}
	text := "ok"
	r.record(entry{AgentID: "judge", StartedAt: 2, OK: true, Text: &text})
	for got := next(); got != "clear"; got = next() {
		if got == "none" {
			t.Fatal("a call that got through must clear the standing row")
		}
	}
}
