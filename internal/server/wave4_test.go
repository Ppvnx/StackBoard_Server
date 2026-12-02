package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// mcpByID is toResolvedMcpServer by id: the extension gate, the launchable-row rule, the colab bridge
// and the playwright shared-login env merged over the row's own.
func TestMcpByID(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("STACKBOARD_DB", filepath.Join(dir, "db.sqlite"))
	p := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(p, []byte(`{"extensions":{"disabled":["memecho"]},"mcp":{"servers":[
		{"id":"memecho","transport":"stdio","command":"memecho"},
		{"id":"docs","transport":"http","url":""},
		{"id":"web","transport":"http","url":"https://mcp.example.invalid","oauth":{"client_id":"c"}},
		{"id":"colab","transport":"stdio","command":""},
		{"id":"playwright","transport":"stdio","command":"npx","args":["@playwright/mcp"],"env":{"A":"1"}}]}}`), 0o600)
	st, err := settings.Open(p, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	resolve := mcpByID(st.Get)
	for _, id := range []string{"memecho", "docs", "missing"} {
		if _, ok := resolve(id); ok {
			t.Errorf("%s: resolved, want skipped", id)
		}
	}
	if s, ok := resolve("web"); !ok || s.URL != "https://mcp.example.invalid" || string(s.OAuth) != `{"client_id":"c"}` {
		t.Errorf("web: %+v %v", s, ok)
	}
	if s, ok := resolve("colab"); !ok || len(s.Args) != 2 || s.Args[0] != "mcp" || s.Args[1] != "colab" {
		t.Errorf("colab should launch the bridge: %+v %v", s, ok)
	}
	s, ok := resolve("playwright")
	if !ok || s.Env["A"] != "1" || s.Env["PLAYWRIGHT_MCP_ISOLATED"] != "1" || s.Env["PLAYWRIGHT_MCP_STORAGE_STATE"] == "" {
		t.Errorf("playwright: %+v %v", s, ok)
	}
}
