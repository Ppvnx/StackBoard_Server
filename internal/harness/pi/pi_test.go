package pi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

func TestLaunchArgs(t *testing.T) {
	if got := LaunchArgs("s1", "/x/pi-extension.mjs", "", nil); !reflect.DeepEqual(got, []string{"--session-id", "s1", "-e", "/x/pi-extension.mjs"}) {
		t.Fatalf("%q", got)
	}
	got := LaunchArgs("s1", "/e.mjs", "/p.md", []string{"/a", "/b"})
	want := []string{"--session-id", "s1", "-e", "/e.mjs", "--append-system-prompt", "/p.md", "--skill", "/a", "--skill", "/b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%q", got)
	}
}

func TestRunConfigFiles(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("STACKBOARD_DB", filepath.Join(tmp, "db", "db.sqlite"))
	srv := pty.McpServer{ID: "stackboard", Transport: "stdio", Command: "node", Args: []string{"/s.mjs"}}
	p, err := WriteRunConfig(7, RunConfig{HookBaseURL: "http://h", McpServers: []pty.McpServer{srv}, DisabledHooks: []string{"stop-report"}})
	if err != nil {
		t.Fatal(err)
	}
	if p != filepath.Join(tmp, "db", "pi-runs", "7.json") {
		t.Fatalf("path %s: run files live beside the database", p)
	}
	b, _ := os.ReadFile(p)
	exe, _ := json.Marshal(bin())
	want := "{\n  \"runId\": 7,\n  \"hookBaseUrl\": \"http://h\",\n  \"stackboardBin\": " + string(exe) + ",\n  \"mcpServers\": [\n    {\n      \"id\": \"stackboard\",\n      \"transport\": \"stdio\",\n      \"command\": \"node\",\n      \"args\": [\n        \"/s.mjs\"\n      ]\n    }\n  ],\n  \"disabledHooks\": [\n    \"stop-report\"\n  ]\n}"
	if string(b) != want {
		t.Fatalf("config:\n%s", b)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v: a config can carry tokens", st.Mode().Perm())
	}
	if pf, _ := WritePromptFile("7", "PROMPT"); func() string { b, _ := os.ReadFile(pf); return string(b) }() != "PROMPT" {
		t.Fatal("prompt file")
	}

	g, _ := WriteGuardConfig("chat/3", GuardConfig{HookBaseURL: "http://h", ActivityScope: "chat=3", ActivityEvents: []string{"SessionStart"}})
	if filepath.Base(g) != "chat_3.json" {
		t.Fatalf("guard key %s", g)
	}
	var guard map[string]any
	b, _ = os.ReadFile(g)
	_ = json.Unmarshal(b, &guard)
	if !reflect.DeepEqual(guard, map[string]any{"guardOnly": true, "hookBaseUrl": "http://h", "stackboardBin": bin(), "activityScope": "chat=3", "activityEvents": []any{"SessionStart"}}) {
		t.Fatalf("guard %v", guard)
	}

	old := filepath.Join(tmp, "db", "pi-runs", "1.json")
	_ = os.WriteFile(old, []byte("{}"), 0o600)
	stale := time.Now().Add(-15 * 24 * time.Hour)
	_ = os.Chtimes(old, stale, stale)
	if _, err := WriteRunConfig(8, RunConfig{HookBaseURL: "http://h"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("a fortnight-old run file survived")
	}
}

func msg(id string, parent any, role string, content any, extra map[string]any) string {
	m := map[string]any{"role": role, "content": content, "timestamp": 1}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(map[string]any{"type": "message", "id": id, "parentId": parent, "timestamp": "2026-11-21T00:00:00Z", "message": m})
	return string(b)
}

func text(s string) []map[string]any { return []map[string]any{{"type": "text", "text": s}} }

func TestSessionFilesAndTheActiveBranch(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(tmp, "agent"))
	cwd := filepath.Join(tmp, "proj")
	_ = os.MkdirAll(cwd, 0o755)
	dir := SessionDir(cwd)
	real, _ := filepath.EvalSymlinks(cwd)
	if !strings.HasSuffix(dir, "--"+strings.ReplaceAll(real[1:], "/", "-")+"--") {
		t.Fatalf("session dir %s: pi encodes the REAL cwd", dir)
	}
	_ = os.MkdirAll(dir, 0o755)
	file := filepath.Join(dir, "2026-11-21T00-00-00-000Z_s1.jsonl")
	lines := []string{
		`{"type":"session","version":3,"id":"s1"}`,
		msg("a1", nil, "system", "", nil),
		msg("u1", "a1", "user", text("first ask"), nil),
		msg("r1", "u1", "assistant", text("first answer"), nil),
		msg("u2", "r1", "user", "abandoned ask", nil),
		msg("r2", "u2", "assistant", text("abandoned answer"), nil),
		msg("u3", "r1", "user", text("live ask"), nil),
		msg("r3", "u3", "assistant", []map[string]any{{"type": "text", "text": "running"}, {"type": "toolCall", "name": "bash"}}, nil),
		msg("t3", "r3", "toolResult", text("out"), nil),
		msg("r4", "t3", "assistant", text("live answer"), nil),
		"{not json",
	}
	_ = os.WriteFile(file, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
	if SessionFile(cwd, "s1") != file || !SessionExists(cwd, "s1") || SessionExists(cwd, "s2") || SessionFile(cwd, " ") != "" {
		t.Fatal("session lookup")
	}
	if FindTranscript(cwd) != file {
		t.Fatal("FindTranscript")
	}
	if got := ExtractExchange(file); !reflect.DeepEqual(got, &Exchange{User: "live ask", Assistant: "running\nlive answer"}) {
		t.Fatalf("exchange %+v", got)
	}
	empty := filepath.Join(tmp, "empty.jsonl")
	_ = os.WriteFile(empty, []byte(msg("a", nil, "system", "", nil)+"\n"), 0o644)
	if ExtractExchange(empty) != nil || ExtractExchange(filepath.Join(tmp, "nope")) != nil || FindTranscript(filepath.Join(tmp, "elsewhere")) != "" {
		t.Fatal("null cases")
	}
}

func TestAgentDir(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	t.Setenv("PI_CODING_AGENT_DIR", "~/pi")
	if AgentDir() != "/home/u/pi" {
		t.Fatal(AgentDir())
	}
	t.Setenv("PI_CODING_AGENT_DIR", " ")
	if AgentDir() != "/home/u/.pi/agent" {
		t.Fatal(AgentDir())
	}
}
