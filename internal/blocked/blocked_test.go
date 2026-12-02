package blocked

import "testing"

// The rules test/blocked-lane.test.mjs pins on lib/blocked_comment.ts.
func TestCommentBody(t *testing.T) {
	const tmpl = "Blocked due to: {reason}"
	for _, c := range []struct{ reason, tmpl, want string }{
		{"waiting on OPS-412", tmpl, "Blocked due to: waiting on OPS-412"},
		{"", tmpl, ""},    // no reason: nothing to say
		{"   ", tmpl, ""}, // a blank one is no reason
		{"waiting on OPS-412", "", ""},
		{"waiting on OPS-412", "   ", ""}, // a cleared template turns the feature off
		{"anything", "This is parked.", "This is parked."},
		{"  x  ", " {reason} and {reason} ", "x and x"},
	} {
		if got := CommentBody(c.reason, c.tmpl); got != c.want {
			t.Errorf("CommentBody(%q, %q) = %q, want %q", c.reason, c.tmpl, got, c.want)
		}
	}
}
