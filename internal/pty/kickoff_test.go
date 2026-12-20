package pty

import "testing"

// The kickoff marker is consumed by the run's next prompt, and only the kickoff it was sent reads as
// programmatic — a leftover one (the write failed, the harness sent no UserPromptSubmit for it) must
// not swallow the user's first real prompt.
func TestConsumeKickoffPrompt(t *testing.T) {
	q := &Queue{kickoff: map[int64]string{}}
	long := "Implement the card: add a retry to the uploader and cover it with a test"
	cases := []struct {
		kick, prompt string
		want         bool
	}{
		{long, long, true},
		{long, "Implement the card: add a retry\n  to the uploader and cover it with a test", true}, // reflowed
		{long, long[:45], true},   // cut by the harness
		{long, "continue", false}, // a leftover marker
		{"go", "go", true},
		{"Implement the card", "Implement", false}, // a short prefix is not the kickoff
	}
	for _, c := range cases {
		q.kickoff[1] = c.kick
		if got := q.ConsumeKickoffPrompt(1, c.prompt); got != c.want {
			t.Errorf("%q after %q: %v", c.prompt, c.kick, got)
		}
		if _, left := q.kickoff[1]; left {
			t.Error("the marker outlived the prompt")
		}
	}
	if q.ConsumeKickoffPrompt(1, long) {
		t.Error("no marker, no kickoff")
	}
}
