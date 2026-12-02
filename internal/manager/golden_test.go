package manager

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// testdata/golden.json is the TypeScript host's readManagerRun over testdata/transcript.jsonl
// (testdata/gen/gen.mjs). Where TS clips inside a surrogate pair it keeps a lone "\ud83d"; Go keeps
// U+FFFD in that one unit, which is also what decoding the golden's lone surrogate yields.
func TestReadRunGolden(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var g struct {
		Session string `json:"session"`
		Run     struct {
			SessionID string            `json:"sessionId"`
			StartedAt int64             `json:"startedAt"`
			EndedAt   int64             `json:"endedAt"`
			Messages  []json.RawMessage `json:"messages"`
		} `json:"run"`
	}
	b, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	src, _ := os.ReadFile("testdata/transcript.jsonl")
	if err := os.MkdirAll(projectDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir(), g.Session+".jsonl"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	run := ReadRun(g.Session)
	if run == nil {
		t.Fatal("ReadRun returned nil")
	}
	if run.SessionID != g.Run.SessionID || run.StartedAt != g.Run.StartedAt || run.EndedAt != g.Run.EndedAt {
		t.Fatalf("header: got %s %d %d", run.SessionID, run.StartedAt, run.EndedAt)
	}
	if len(run.Messages) != len(g.Run.Messages) {
		t.Fatalf("messages: got %d, want %d", len(run.Messages), len(g.Run.Messages))
	}
	for i, m := range run.Messages {
		var want, got any
		_ = json.Unmarshal(g.Run.Messages[i], &want)
		j, _ := json.Marshal(m)
		_ = json.Unmarshal(j, &got)
		wj, _ := json.Marshal(want)
		gj, _ := json.Marshal(got)
		if string(wj) != string(gj) {
			t.Errorf("message %d:\n got %s\nwant %s", i, gj, wj)
		}
	}
	for _, bad := range []string{"../escape", "short", g.Session[:30] + "/x"} {
		if ReadRun(bad) != nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	if ReadRun("eeeeeeee-0000-4000-8000-00000000000e") != nil {
		t.Error("a transcript not on disk is nil")
	}
}
