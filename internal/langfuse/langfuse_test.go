package langfuse

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/oneshot"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

type golden struct {
	Codex struct {
		Lines  []string   `json:"lines"`
		Bodies [][]string `json:"bodies"`
	} `json:"codex"`
	Agy struct {
		Lines  []string   `json:"lines"`
		Bodies [][]string `json:"bodies"`
		From2  []string   `json:"from2"`
	} `json:"agy"`
	Pi struct {
		Lines  []string   `json:"lines"`
		Bodies [][]string `json:"bodies"`
		FromU3 []string   `json:"fromU3"`
	} `json:"pi"`
	Oneshot []string        `json:"oneshot"`
	Big     []int           `json:"big"`
	Hook    json.RawMessage `json:"hook"`
	Env     json.RawMessage `json:"env"`
}

func load(t *testing.T) golden {
	b, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

// bodies is what sendLangfuseTrace posts for each trace, with the golden's user and task tags.
func bodies(ts []*Trace) [][]string {
	var out [][]string
	for _, t := range ts {
		cp := *t
		cp.UserID = "u-test"
		cp.Tags = append(append([]string{}, t.Tags...), "SB-7", "app")
		out = append(out, Bodies(&cp))
	}
	return out
}

func same(t *testing.T, what string, got, want [][]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d traces, want %d", what, len(got), len(want))
	}
	for i := range want {
		if len(got[i]) != len(want[i]) {
			t.Fatalf("%s[%d]: %d bodies, want %d", what, i, len(got[i]), len(want[i]))
		}
		for j := range want[i] {
			if got[i][j] != want[i][j] {
				t.Errorf("%s[%d][%d]:\n got %.600s\nwant %.600s", what, i, j, got[i][j], want[i][j])
			}
		}
	}
}

// TestGolden pins the three builders and the OTLP encoder byte-for-byte to lib/langfuse*.
func TestGolden(t *testing.T) {
	g := load(t)
	same(t, "codex", bodies(CodexTraces(g.Codex.Lines, "", 42)), g.Codex.Bodies)
	same(t, "agy", bodies(AgyTraces(g.Agy.Lines, "c1", 7, "", 0)), g.Agy.Bodies)
	same(t, "pi", bodies(PiTraces(g.Pi.Lines, "s1", 9, "")), g.Pi.Bodies)
	keys := func(ts []*Trace) []string {
		var out []string
		for _, x := range ts {
			out = append(out, x.Key)
		}
		return out
	}
	if k := keys(AgyTraces(g.Agy.Lines, "c1", 0, "", 2)); len(k) != len(g.Agy.From2) || k[0] != g.Agy.From2[0] {
		t.Fatal(k)
	}
	if k := keys(PiTraces(g.Pi.Lines, "s1", 0, "u3")); len(k) != len(g.Pi.FromU3) || k[0] != g.Pi.FromU3[0] {
		t.Fatal(k)
	}

	start := int64(1795000000)
	tr := OneshotTrace(oneshot.TraceEntry{AgentID: "judge", FlowID: "f1", TaskID: 7, StartedAt: start, DurationMs: 1234,
		Launcher: "api", Model: "claude-haiku-4-5", Usage: &oneshot.Usage{Input: 10, Output: 2, CacheRead: 0, CacheWrite: 5},
		OK: false, Reason: "bad json", System: "sys", User: "user text", Output: "raw answer"})
	same(t, "oneshot", bodies([]*Trace{tr}), [][]string{g.Oneshot})

	big := &Trace{Key: "big", Name: "big", Service: "codex"}
	for i := range 50 {
		o := &Obs{Key: "o" + jsString(float64(i)), Name: "x", Type: "span", Start: 1, End: 0.6, Input: repeat("y", 19000+i)}
		if i > 0 {
			o.ParentKey = "o0"
		}
		big.Observations = append(big.Observations, o)
	}
	bs := Bodies(big)
	if len(bs) != len(g.Big) {
		t.Fatalf("split: %d bodies want %d", len(bs), len(g.Big))
	}
	for i, b := range bs {
		if len(b) != g.Big[i] {
			t.Errorf("body %d: %d chars want %d", i, len(b), g.Big[i])
		}
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(p, []byte(`{"extensions":{"disabled":[],"config":{"langfuse":{"url":"https://lf.example.invalid/","public_key":"pk-lf-1","secret_key":"sk-lf-it's","user_id":"u-test"}}}}`), 0o600)
	st, _ := settings.Open(p, settings.Options{})
	if got := string(settings.Stringify(HookGroup(st.Get()), "")); got != compact(g.Hook) {
		t.Fatalf("hook:\n got %s\nwant %s", got, compact(g.Hook))
	}
	if got := string(settings.Stringify(ClaudeEnv(st.Get()), "")); got != compact(g.Env) {
		t.Fatalf("env: %s", got)
	}
	_ = os.WriteFile(p, []byte(`{"extensions":{"disabled":["langfuse"],"config":{"langfuse":{"url":"u","public_key":"p","secret_key":"s"}}}}`), 0o600)
	st2, _ := settings.Open(p, settings.Options{})
	if HookGroup(st2.Get()) != nil || ClaudeEnv(st2.Get()) != nil {
		t.Fatal("off adds nothing")
	}
}

func compact(raw json.RawMessage) string {
	v, _ := settings.Parse(raw)
	return string(settings.Stringify(v, ""))
}

func repeat(s string, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = s[0]
	}
	return string(b)
}
