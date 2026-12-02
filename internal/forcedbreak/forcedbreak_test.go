package forcedbreak

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func TestClock(t *testing.T) {
	dir := t.TempDir()
	sp := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(sp, []byte(`{"extensions":{"config":{"forced-break":{"work_minutes":0.001,"break_minutes":1}}}}`), 0o600)
	st, _ := settings.Open(sp, settings.Options{})
	now := time.UnixMilli(1_000_000)
	inCall := false
	k := &Clock{File: File(filepath.Join(dir, "db.sqlite")), Settings: st.Get, HIDInputAt: func() int64 { return 0 },
		Now: func() time.Time { return now }, InMeetCall: func() bool { return inCall }}
	tick := func(ms int64) { now = now.Add(time.Duration(ms) * time.Millisecond) }

	s := k.Read("")
	if s.WorkMs != 60 || s.BreakMs != 60_000 || !s.Idle || s.OnBreak {
		t.Fatalf("fresh: %+v", s)
	}
	tick(100)
	if s = k.Read(""); !s.Idle || s.ElapsedMs != 0 {
		t.Fatalf("an open window is not work: %+v", s)
	}
	if s = k.Read("end_break"); s.Idle {
		t.Fatal("first input starts the stretch")
	}
	tick(100)
	if s = k.Read(""); !s.OnBreak || s.Held != nil || s.BreakLeftMs != 60_000 {
		t.Fatalf("due: %+v", s)
	}
	if s = k.Read("end_break"); s.OnBreak || s.ElapsedMs != 0 {
		t.Fatalf("ended: %+v", s)
	}
	tick(100)
	if s = k.Read("typing"); s.OnBreak || s.Held == nil || *s.Held != "typing" || s.ElapsedMs < 60 {
		t.Fatalf("held typing: %+v", s)
	}
	tick(20_000)
	inCall = true
	if s = k.Read(""); s.Held == nil || *s.Held != "meeting" {
		t.Fatalf("held meeting: %+v", s)
	}
	inCall = false
	tick(60_000)
	if s = k.Read(""); !s.Idle || s.ElapsedMs != 0 {
		t.Fatalf("a break's length untouched is the break: %+v", s)
	}
	// persisted: a fresh clock reads the file back.
	k2 := &Clock{File: k.File, Settings: st.Get, HIDInputAt: func() int64 { return 0 }, Now: func() time.Time { return now }}
	if s2 := k2.Read(""); s2.Idle != s.Idle {
		t.Fatal("persisted clock")
	}
	_ = os.WriteFile(sp, []byte(`{}`), 0o600)
	if s = k.Read(""); s.WorkMs != 30*60_000 || s.BreakMs != 5*60_000 {
		t.Fatalf("defaults: %+v", s)
	}
}
