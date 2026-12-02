package meet

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// fakePTY is the PTY host as the copilot sees it.
type fakePTY struct {
	mu        sync.Mutex
	live      map[int64]int64
	started   []pty.StartOpts
	delivered []bool // markKickoff per delivery
	stopped   []int64
}

type rig struct {
	s   *Service
	db  *sql.DB
	pty *fakePTY
}

func newRig(t *testing.T, meetJSON string) *rig {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("STACKBOARD_MEET_DIR", filepath.Join(dir, "meet"))
	t.Setenv("STACKBOARD_DB", filepath.Join(dir, "db.sqlite"))
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if _, err := d.Exec(`INSERT INTO repo (id, name, path) VALUES (1, 'app', ?), (2, 'infra', ?)`, filepath.Join(dir, "app"), filepath.Join(dir, "infra")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(path, []byte(`{"meet":`+meetJSON+`}`), 0o600)
	st, err := settings.Open(path, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	f := &fakePTY{live: map[int64]int64{}}
	s := New(Deps{Settings: st.Get, Bus: b, Tasks: &tasks.Service{DB: d, Bus: b, Settings: st}, Runs: &runs.Store{DB: d},
		Repos:            &repos.Store{DB: d},
		LiveRunIDForTask: func(id int64) int64 { f.mu.Lock(); defer f.mu.Unlock(); return f.live[id] },
		Start: func(id int64, o pty.StartOpts) (int64, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.started = append(f.started, o)
			f.live[id] = 500 + id
			return 500 + id, nil
		},
		StopSilent:        func(runID int64) { f.mu.Lock(); defer f.mu.Unlock(); f.stopped = append(f.stopped, runID) },
		DeliverKickoffNow: func(_, _ int64, mark bool) { f.mu.Lock(); defer f.mu.Unlock(); f.delivered = append(f.delivered, mark) },
		GhLogins:          func() []string { return []string{"octocat"} },
	})
	return &rig{s, d, f}
}

func (r *rig) queue(t *testing.T, taskID int64) []string {
	q, err := r.s.Tasks.QueuedMessages(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func TestTranscriptStateMachine(t *testing.T) {
	r := newRig(t, `{"enabled":true,"suggest_every_sec":20,"repo_ids":[],"max_suggestion_chars":80}`)
	s := r.s
	code := "abc-defg-hij"
	if p := s.Ingest(code, nil, IngestOpts{}); len(p) != 0 || !s.InCall() {
		t.Fatal("a heartbeat starts the call")
	}
	title := code + code
	s.Ingest(code, nil, IngestOpts{Title: &title})
	if s.State().Title != nil {
		t.Fatal("the code alone is an unnamed call")
	}
	title = "B2B UpdatesB2B Updates"
	s.Ingest(code, nil, IngestOpts{Title: &title})
	if *s.State().Title != "B2B Updates" {
		t.Fatal(*s.State().Title)
	}
	s.Ingest(code, []Incoming{{"b1", "Alice", "we should ship the"}}, IngestOpts{})
	p := s.Ingest(code, []Incoming{{"b1", "Alice", "we should ship it today"}, {"b2", "Bob", "agreed"}, {"b3", "Bob", "  "}}, IngestOpts{})
	if strings.Join(p, ",") != "b1,b2" {
		t.Fatal(p)
	}
	s.Ingest(code, []Incoming{{"x1", "Carol", "move the"}}, IngestOpts{})
	s.Ingest(code, []Incoming{{"y1", "Carol", "move the"}}, IngestOpts{})         // a second script's twin
	s.Ingest(code, []Incoming{{"y1", "Carol", "move the standup"}}, IngestOpts{}) // refined through the twin's id
	st := s.State()
	var got []string
	for _, l := range st.Lines {
		got = append(got, l.ID+"="+l.Text)
		if *l.Sent {
			t.Fatal("no copilot: nothing is sent")
		}
	}
	if strings.Join(got, "|") != "b1=we should ship it today|b2=agreed|x1=move the standup" {
		t.Fatal(got)
	}
	if !regexp.MustCompile(`^abc-defg-hij-\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}$`).MatchString(*st.ID) {
		t.Fatal(*st.ID)
	}
	md, _ := os.ReadFile(TranscriptPath(*st.ID))
	if !strings.HasPrefix(string(md), "# Meet B2B Updates (abc-defg-hij) — ") || !strings.Contains(string(md), "**Alice**: we should ship it today\n**Bob**: agreed") {
		t.Fatal(string(md))
	}
	ms := s.Meetings()
	if len(ms) != 1 || !ms[0].Live || ms[0].LineCount != 3 {
		t.Fatalf("%+v", ms)
	}
	// left ends the call at once, and a stray left never starts one.
	s.Ingest(code, nil, IngestOpts{Left: true})
	if s.InCall() || s.Meeting(*st.ID).EndedAt == nil {
		t.Fatal("left did not end the call")
	}
	s.Ingest(code, nil, IngestOpts{Left: true})
	if s.InCall() {
		t.Fatal("a stray left started a call")
	}
	// The ended call is on record, no longer live.
	if d := s.Meeting(*st.ID); d == nil || d.Live || len(d.Lines) != 3 || d.EndedAt == nil {
		t.Fatalf("%+v", d)
	}
	if s.Meeting("../etc") != nil || s.Meeting(code+"-2000-01-01T00-00-00") != nil {
		t.Fatal("a bad or missing id is not found")
	}
}

func TestMarker(t *testing.T) {
	r := newRig(t, `{}`)
	if r.s.State().ExtensionSeenAt != nil || !strings.HasSuffix(r.s.State().ExtensionPath, "chrome-extension") {
		t.Fatal("unseen until hello")
	}
	r.s.MarkExtensionSeen()
	hint := "needs the Chrome switch"
	r.s.MarkAutoStart(false, &hint)
	r.s.MarkAutoStart(true, &hint)
	b, _ := os.ReadFile(filepath.Join(Dir(), "extension.json"))
	var m struct {
		SeenAt    *int64     `json:"seen_at"`
		AutoStart *AutoStart `json:"autostart"`
	}
	_ = json.Unmarshal(b, &m)
	if m.SeenAt == nil || m.AutoStart == nil || !m.AutoStart.OK || m.AutoStart.Hint != nil {
		t.Fatal(string(b))
	}
	// A fresh process reads it back.
	again := New(r.s.Deps)
	if st := again.State(); st.ExtensionSeenAt == nil || st.AutoStart == nil || !st.AutoStart.OK {
		t.Fatalf("%+v", st)
	}
}

func TestCopilotOneMessageInFlight(t *testing.T) {
	r := newRig(t, `{"enabled":true,"suggest_every_sec":20,"repo_ids":[1, 2],"max_suggestion_chars":20}`)
	s := r.s
	code := "abc-defg-hij"
	s.Ingest(code, []Incoming{{"b1", "Alice", "early line"}}, IngestOpts{})
	if !s.StartCopilot(context.Background(), code) {
		t.Fatal("not started")
	}
	st := s.State()
	if st.AgentTaskID == nil || len(r.pty.started) != 1 || r.pty.started[0].Role != "meeting" || !r.pty.delivered[0] {
		t.Fatalf("%+v %+v", st, r.pty.started)
	}
	taskID := *st.AgentTaskID
	task, _ := s.Tasks.Get(context.Background(), taskID)
	if task.Title != "Meet "+code || task.Description != copilotDesc+code || task.ColumnID != "in_progress" {
		t.Fatalf("%+v", task)
	}
	kickoff := r.queue(t, taskID)
	if len(kickoff) != 1 || !strings.Contains(kickoff[0], code) {
		t.Fatal(kickoff)
	}
	if !s.IsCopilotTask(taskID) {
		t.Fatal("the live call's copilot")
	}
	// Busy (reading memory) until its first Stop: a turn waits.
	s.mu.Lock()
	m := s.m
	m.touched["b1"] = nowMs() - 10_000
	s.inject(m)
	s.mu.Unlock()
	if len(r.pty.delivered) != 1 {
		t.Fatal("a turn went while the copilot was busy")
	}
	// The kickoff was consumed; the Stop frees it.
	_, _ = s.Tasks.ClearQueued(context.Background(), taskID)
	s.OnCopilotStop(taskID)
	s.mu.Lock()
	stop(m.injectTimer)
	m.injectTimer = nil
	s.inject(m)
	s.mu.Unlock()
	q := r.queue(t, taskID)
	if len(q) != 1 || !strings.HasPrefix(q[0], "Captions ") || !strings.Contains(q[0], "**Alice**: early line") ||
		!strings.Contains(q[0], "text under 20 characters") {
		t.Fatal(q)
	}
	if p := s.Ingest(code, nil, IngestOpts{}); len(p) != 0 {
		t.Fatal("b1 was handed over", p)
	}
	// Only the copilot's own suggestions; repeats dropped; clipped.
	if s.SetSuggestions(taskID+1, []Suggestion{{"x", "y"}}) {
		t.Fatal("another session spoke for the copilot")
	}
	if !s.SetSuggestions(taskID, []Suggestion{{"Alice: when does it ship to everyone?", "she said today"}, {" ", "blank"}, {"Bob: ok?", "x"}}) {
		t.Fatal("refused its own agent")
	}
	sug := s.State().Suggestions
	if len(sug) != 2 || sug[0].Text != "Alice: when does it…" {
		t.Fatalf("%+v", sug)
	}
	if !s.SetSuggestions(taskID, []Suggestion{{"bob:  OK ?!", "again"}}) || len(s.State().SuggestionHistory) != 1 || len(s.State().Suggestions) != 2 {
		t.Fatal("a repeat changed the call")
	}
	// The call ends: Done at once, the ask and the /compact queued, the session winding down.
	s.Ingest(code, nil, IngestOpts{Left: true})
	task, _ = s.Tasks.Get(context.Background(), taskID)
	q = r.queue(t, taskID)
	if task.ColumnID != "done" || len(q) < 2 || !strings.Contains(q[len(q)-2], "propose_action_items") || !strings.HasPrefix(q[len(q)-1], "/compact The call "+code) {
		t.Fatalf("%s %q", task.ColumnID, q)
	}
	if !s.IsCopilotTask(taskID) {
		t.Fatal("a winding copilot is still driven")
	}
	if id, _, ok := s.MeetingForCopilot(taskID); !ok || id != *st.ID {
		t.Fatal("the way-out ask files against the meeting")
	}
	off := s.Install(context.Background())
	defer off()
	s.bus().Emit(bus.RunCompacted, bus.RunRef{RunID: 500 + taskID, TaskID: taskID})
	time.Sleep(50 * time.Millisecond)
	if len(r.pty.stopped) != 1 || s.IsCopilotTask(taskID) {
		t.Fatal("run.compacted did not stop the winding copilot")
	}
	// The room's task is reused on the next call, resumed.
	s.Ingest(code, nil, IngestOpts{})
	r.pty.live = map[int64]int64{}
	s.StartCopilot(context.Background(), code)
	if id := s.State().AgentTaskID; id == nil || *id != taskID || r.pty.delivered[len(r.pty.delivered)-1] {
		t.Fatal("the copilot task is the ROOM's, for good")
	}
}

func TestOffOrNoRepoMeansNoAgent(t *testing.T) {
	for _, cfg := range []string{`{"enabled":false,"repo_ids":[1]}`, `{"enabled":true,"repo_ids":[]}`} {
		r := newRig(t, cfg)
		r.s.Ingest("abc-defg-hij", nil, IngestOpts{})
		r.s.StartCopilot(context.Background(), "abc-defg-hij")
		if r.s.State().AgentTaskID != nil || len(r.pty.started) != 0 {
			t.Fatal(cfg)
		}
	}
}

func TestSweepClosesStrandedCopilots(t *testing.T) {
	r := newRig(t, `{}`)
	res, _ := r.db.Exec(`INSERT INTO task (title, description, column_id, jira_key) VALUES ('Meet x', ?, 'in_progress', 'SB-9')`, copilotDesc+"x")
	id, _ := res.LastInsertId()
	r.pty.live[id] = 77
	if n := r.s.SweepTasks(); n != 1 || len(r.pty.stopped) != 1 {
		t.Fatal(n)
	}
	task, _ := r.s.Tasks.Get(context.Background(), id)
	if task.ColumnID != "done" {
		t.Fatal(task.ColumnID)
	}
}

func TestUndoubleAndIdeas(t *testing.T) {
	if UndoubleTitle("Sync Sync") != "Sync Sync" || UndoubleTitle("abab") != "ab" || UndoubleTitle("") != "" {
		t.Fatal("undouble")
	}
	if sameIdea("  Alice:  When?! ") != "alice: when" || clip("abcdef", 4) != "abc…" || clip("ab", 4) != "ab" {
		t.Fatal(sameIdea("  Alice:  When?! "), clip("abcdef", 4))
	}
}

func TestTwoInstancesInOneSecondDoNotShareFiles(t *testing.T) {
	r := newRig(t, `{"enabled":false}`)
	r.s.Ingest("abc-defg-hij", nil, IngestOpts{})
	first := *r.s.State().ID
	r.s.Ingest("abc-defg-hij", nil, IngestOpts{Left: true})
	r.s.Ingest("abc-defg-hij", nil, IngestOpts{})
	if second := *r.s.State().ID; second == first || !stem.MatchString(second) {
		t.Fatal(first, second)
	}
}
