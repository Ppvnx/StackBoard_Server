package judge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The exchanges the TS readers (lib/judge.ts, codex.ts, agy.ts, pi.ts) extract from the same fixtures.
func TestExchangesMatchTS(t *testing.T) {
	raw, err := os.ReadFile("testdata/exchanges_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]Exchange
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	abs, _ := filepath.Abs("testdata")
	for name, h := range map[string]string{"claude": "", "claude_long": "claude", "codex": "codex", "agy": "agy", "pi": "pi"} {
		got, err := ResolveExchange("/nowhere", Options{Harness: h, TranscriptPath: filepath.Join(abs, name+".jsonl")})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got != want[name] {
			t.Errorf("%s:\n got %.200q\nwant %.200q", name, got, want[name])
		}
	}
}

func TestResolveExchangeErrors(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	empty := filepath.Join(t.TempDir(), "x.jsonl")
	os.WriteFile(empty, []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"hi"}]}}`+"\n"), 0o644)
	for _, c := range []struct {
		o    Options
		want string
	}{
		{Options{TranscriptPath: "/gone.jsonl"}, "transcript_path not on disk: /gone.jsonl"},
		{Options{}, "no transcript found for cwd: /w"},
		{Options{Harness: "codex"}, "no codex transcript found for cwd: /w"},
		{Options{Harness: "pi", TranscriptPath: "/gone"}, "pi transcript_path not on disk: /gone"},
		{Options{TranscriptPath: empty}, "transcript has no user turn: " + empty},
		{Options{Harness: "agy", TranscriptPath: empty}, "agy transcript has no exchange"},
		{Options{RemoteHost: "box"}, "remote session (box) stop had no transcript_path"},
		{Options{RemoteHost: "box", TranscriptPath: "/t"}, "remote transcript unreadable or has no user turn: box:/t"},
	} {
		if _, err := ResolveExchange("/w", c.o); err == nil || err.Error() != c.want {
			t.Errorf("%+v: %v, want %q", c.o, err, c.want)
		}
	}
}

// With no transcript_path the Claude reader scans the cwd's pool for the newest file whose LAST cwd
// is this one; a remote transcript reads over ssh (tail -c) with the partial first line dropped.
func TestScanAndRemote(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := "/work/tree.a"
	pool := filepath.Join(home, ".claude", "projects", "-work-tree-a")
	os.MkdirAll(pool, 0o755)
	mine := `{"type":"user","cwd":"/work/tree.a","message":{"content":"mine"}}` + "\n"
	other := `{"type":"user","cwd":"/elsewhere","message":{"content":"other"}}` + "\n"
	os.WriteFile(filepath.Join(pool, "a.jsonl"), []byte(mine), 0o644)
	os.WriteFile(filepath.Join(pool, "b.jsonl"), []byte(other), 0o644) // newer, but another cwd
	got, err := ResolveExchange(cwd, Options{})
	if err != nil || got.User != "mine" {
		t.Fatalf("%+v %v", got, err)
	}

	ReadRemoteTail = func(host, path string, n int) (string, bool) {
		if host != "box" || path != "/r.jsonl" {
			return "", false
		}
		return `{"type":"user","message":{"content":"remote ask"}}` + "\n" +
			`{"type":"assistant","message":{"content":[{"type":"text","text":"remote answer"}]}}`, true
	}
	t.Cleanup(func() { ReadRemoteTail = nil })
	got, err = ResolveExchange(cwd, Options{RemoteHost: "box", TranscriptPath: "/r.jsonl"})
	if err != nil || got.User != "remote ask" || got.Assistant != "remote answer" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestDerivedInputs(t *testing.T) {
	a, c := DerivedInputs(true, false)
	if !strings.HasPrefix(a, "\n\nADDITIONAL TASK — Manager routing.") || !strings.HasSuffix(c, "pending_done if the work is wrapped up).\n\n") {
		t.Fatalf("%q %q", a, c)
	}
	if a, c = DerivedInputs(false, true); a != "" || c != "" {
		t.Fatalf("%q %q", a, c)
	}
}
