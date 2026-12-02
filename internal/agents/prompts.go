package agents

import "embed"

// The builtin prompt texts, one file each, first copied byte-for-byte from the TS prompt modules.
// Editing a prompt = editing its file; no trailing newline is added.
//
//go:embed prompts/*.md
var promptFS embed.FS

// Prompt returns a builtin prompt text by name (the file under prompts/ without .md). An unknown name is
// a programming error and panics, which the builtin golden test catches.
func Prompt(name string) string {
	b, err := promptFS.ReadFile("prompts/" + name + ".md")
	if err != nil {
		panic("agents: no builtin prompt " + name)
	}
	return string(b)
}
