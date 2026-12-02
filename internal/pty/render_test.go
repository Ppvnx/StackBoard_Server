package pty

import (
	"encoding/json"
	"os"
	"testing"
)

// testdata/render_golden.json is lib/render_buffer.ts (xterm headless) over each case.
func TestRenderTextMatchesXterm(t *testing.T) {
	b, err := os.ReadFile("testdata/render_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Cases [][3]any `json:"cases"`
		Out   []string `json:"out"`
	}
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	for i, c := range g.Cases {
		got := RenderText(c[0].(string), int(c[1].(float64)), int(c[2].(float64)))
		if got != g.Out[i] {
			t.Errorf("case %d %q:\n got %q\nwant %q", i, c[0], got, g.Out[i])
		}
	}
}
