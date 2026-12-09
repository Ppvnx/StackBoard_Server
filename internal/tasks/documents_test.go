package tasks

import "testing"

// Go-only cases beyond the TS golden: a write word outranks a read word.
func TestIsDocWriteWriteWordWins(t *testing.T) {
	for name, want := range map[string]bool{
		"mcp__google-docs__findAndReplace":              true,
		"mcp__google-docs__findElement":                 false,
		"mcp__google-docs__listTabs":                    false,
		"mcp__google-docs__applyTextStyle":              true,
		"mcp__google-docs__replaceDocumentWithMarkdown": true,
	} {
		if got := IsDocWrite(name, nil); got != want {
			t.Errorf("IsDocWrite(%q) = %v, want %v", name, got, want)
		}
	}
}
