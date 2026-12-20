package langfuse

import "testing"

func TestGrokTraces(t *testing.T) {
	up := func(us, kind, rest string) string {
		return `{"timestamp_us":` + us + `,"params":{"update":{"sessionUpdate":"` + kind + `"` + rest + `}}}`
	}
	text := func(s string) string { return `,"content":{"type":"text","text":"` + s + `"}` }
	lines := []string{
		up("1000000", "user_message_chunk", text("hi")),
		up("2000000", "agent_message_chunk", text("hello")),
		up("3000000", "user_message_chunk", text("list")),
		up("4000000", "tool_call", `,"title":"ls","rawInput":{"command":"ls"}`),
		up("5000000", "agent_message_chunk", text("two files")),
	}
	tr := GrokTraces(lines, "s1", 9, "grok-code-fast")
	if len(tr) != 2 {
		t.Fatalf("%d traces", len(tr))
	}
	last := tr[1]
	if last.Key != "grok:s1:1" || last.Input != "list" || last.Output != "two files" || len(last.Observations) != 3 {
		t.Errorf("%+v", last)
	}
	root, gen, tool := last.Observations[0], last.Observations[1], last.Observations[2]
	if root.Start != 3000 || root.End != 5000 || gen.Model != "grok-code-fast" || gen.Type != "generation" || tool.Name != `[tool: ls] {"command":"ls"}` {
		t.Errorf("root %+v gen %+v tool %+v", root, gen, tool)
	}
}
