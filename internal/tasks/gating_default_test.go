package tasks

import (
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
)

// defaultOn is both the gate's Default and the wire's judge_default: one rule.
func TestDefaultOnFollowsTheFlowsRepoFilter(t *testing.T) {
	var flow agents.Flow
	for _, f := range agents.ResolveFlows(&agents.Settings{}) {
		if f.Builtin == "session_stop" {
			flow = f
		}
	}
	flow.Enabled = true
	flow.Conditions = &agents.Conditions{RepoIDs: []float64{7}}
	as := &agents.Settings{Flows: []agents.Flow{flow}}
	in, out := int64(7), int64(8)
	if !defaultOn(as, "judge", "session_stop", &in) {
		t.Fatal("a repo the flow admits should resolve On")
	}
	if defaultOn(as, "judge", "session_stop", &out) || defaultOn(as, "judge", "session_stop", nil) {
		t.Fatal("a repo outside the flow's filter (or none) should resolve Off")
	}
	flow.Enabled = false
	if defaultOn(&agents.Settings{Flows: []agents.Flow{flow}}, "judge", "session_stop", &in) {
		t.Fatal("a disabled flow should resolve Off")
	}
}
