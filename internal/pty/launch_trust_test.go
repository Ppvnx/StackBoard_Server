package pty

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// BBot's folder gets computer-use switched on as /mcp → Enable would — once — and never over the user's
// own /mcp → Disable there.
func TestEnsureClaudeFolderTrustEnablesBuiltinMcp(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, ".claude.json")
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string { b, _ := os.ReadFile(path); return string(b) }

	write(`{"projects":{"/bbot":{"enabledMcpServers":["other"]}}}`)
	EnsureClaudeFolderTrust([]string{"/bbot"}, true, "computer-use")
	EnsureClaudeFolderTrust([]string{"/bbot"}, true, "computer-use")
	if got := read(); !strings.Contains(got, `"other",`) || strings.Count(got, `"computer-use"`) != 1 {
		t.Fatalf("want computer-use added once beside other: %s", got)
	}

	write(`{"projects":{"/bbot":{"disabledMcpServers":["computer-use"]}}}`)
	EnsureClaudeFolderTrust([]string{"/bbot"}, true, "computer-use")
	if got := read(); strings.Contains(got, "enabledMcpServers") {
		t.Fatalf("a server the user disabled must stay off: %s", got)
	}
}
