package flows

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// flow-match.test.mjs, pinned.
func TestMatchesSlackMessage(t *testing.T) {
	msg := Values{"channel": "C123", "message": "Integration tests failed"}
	with := func(k, v string) Values {
		m := Values{"channel": msg["channel"], "message": msg["message"]}
		m[k] = v
		return m
	}
	cases := []struct {
		c    *agents.Conditions
		v    Values
		want bool
	}{
		{nil, msg, true},
		{&agents.Conditions{}, msg, true},
		{&agents.Conditions{SlackChannel: "C123"}, msg, true},
		{&agents.Conditions{SlackChannel: "C999"}, msg, false},
		{&agents.Conditions{TextRegex: "Integration tests? failed"}, with("message", "FYI: integration test FAILED on main"), true},
		{&agents.Conditions{TextRegex: "Integration tests? failed"}, with("message", "deploy succeeded"), false},
		{&agents.Conditions{TextRegex: "(["}, msg, false},
		{&agents.Conditions{SlackChannel: "C123", TextRegex: "failed"}, msg, true},
		{&agents.Conditions{SlackChannel: "C123", TextRegex: "failed"}, with("channel", "C999"), false},
		{&agents.Conditions{SlackChannel: "C123", TextRegex: "failed"}, Values{"channel": "C123"}, false},
	}
	for i, c := range cases {
		if got := MatchesSlackMessage(c.c, c.v); got != c.want {
			t.Errorf("case %d: got %v", i, got)
		}
	}
}

func s(v string) *string { return &v }

func TestExecGatesAndOptional(t *testing.T) {
	var ran []string
	act := func(out Values, ok bool) ActionFunc {
		return func(_ context.Context, in Values, _ map[string]any, st Step) (bool, Values) {
			ran = append(ran, st.StepID+":"+in["x"])
			return ok, out
		}
	}
	RegisterAction("t_a", act(Values{"k": "v", "flag": "true"}, true))
	RegisterAction("t_fail", act(nil, false))
	RegisterAction("t_b", act(Values{"done": "1"}, true))
	e := &Engine{}
	step := func(id, action string, gate *agents.Gate, optional bool, mapping map[string]string) agents.Step {
		return agents.Step{ID: id, Ref: agents.StepRef{Kind: "action", ActionID: action}, Gate: gate, Optional: optional, Mapping: mapping}
	}

	f := agents.Flow{ID: "f", Name: "F", Steps: []agents.Step{
		step("a", "t_a", nil, false, map[string]string{"x": "event.in"}),
		step("gated_out", "t_b", &agents.Gate{Key: "flag", Equals: s("false")}, true, nil), // optional: skipped
		step("failing", "t_fail", nil, true, nil),                                          // optional: continue
		step("b", "t_b", &agents.Gate{Key: "missing", NotEquals: s("false")}, false, // fail-OPEN
			map[string]string{"x": "template:{k}-{in}-{unknown}"}),
		step("c", "t_b", &agents.Gate{Key: "nope"}, false, nil), // truthy gate fails: chain stops, ok stays true
		step("d", "t_b", nil, false, nil),
	}}
	r := e.exec(context.Background(), f, 0, Values{"in": "E"}, "", 0)
	if !reflect.DeepEqual(ran, []string{"a:E", "failing:", "b:v-E-{unknown}"}) {
		t.Fatalf("ran %v", ran)
	}
	if !r.ok || !r.firstOK || len(r.steps) != 2 {
		t.Fatalf("%+v", r)
	}

	// A required failure stops the chain and the flow is not ok.
	ran = nil
	f.Steps = []agents.Step{step("a", "t_fail", nil, false, nil), step("b", "t_b", nil, false, nil)}
	if r := e.exec(context.Background(), f, 0, Values{}, "", 0); r.ok || r.firstOK || len(ran) != 1 {
		t.Fatalf("%+v %v", r, ran)
	}
	// An unknown action is a failed step.
	f.Steps = []agents.Step{step("a", "nope", nil, false, nil)}
	if r := e.exec(context.Background(), f, 0, Values{}, "", 0); r.ok {
		t.Fatal("unknown action")
	}
}

func TestMissingAgentIsAFailedStep(t *testing.T) {
	dir := t.TempDir()
	st, _ := settings.Open(filepath.Join(dir, "settings.json"), settings.Options{})
	e := &Engine{Settings: st.Get}
	// A missing agent is a FAILED step: optional skips past it to the sink.
	var ran []string
	RegisterAction("t_sink", func(_ context.Context, _ Values, _ map[string]any, st Step) (bool, Values) {
		ran = append(ran, st.StepID)
		return true, nil
	})
	f := agents.Flow{ID: "g", Steps: []agents.Step{
		{ID: "ghost", Ref: agents.StepRef{Kind: "agent", AgentID: "no-such-agent"}, Optional: true},
		{ID: "sink", Ref: agents.StepRef{Kind: "action", ActionID: "t_sink"}},
	}}
	if r := e.exec(context.Background(), f, 0, Values{}, "", 0); !r.ok || !reflect.DeepEqual(ran, []string{"sink"}) {
		t.Fatalf("%+v %v", r, ran)
	}
}

func TestScheduleSweepCursor(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	st, _ := settings.Open(filepath.Join(dir, "settings.json"), settings.Options{})
	e := &Engine{Settings: st.Get, State: &State{DB: d}}
	var log []string
	if err := e.SweepScheduled(ctx, func(m string) { log = append(log, m) }); err != nil || len(log) != 1 || log[0] != "no scheduled flows" {
		t.Fatalf("%v", log)
	}
	if got := RenderTemplate("{a} {b} {}", Values{"a": "1", "": "x"}); got != "1 {b} x" {
		t.Fatalf("%q", got)
	}
	if !strings.Contains(tidy("a\n\n\n\nb  "), "a\n\nb") {
		t.Fatal("tidy")
	}
}
