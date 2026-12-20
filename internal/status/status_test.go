package status

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/ext"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Mirrors test/status-flip.test.mjs.
func TestFlipped(t *testing.T) {
	prev := map[string]bool{"a": true, "b": false}
	got := Flipped(prev, []Check{{ID: "a", OK: true, Detail: "moved"}, {ID: "b", OK: true}, {ID: "c", OK: false}})
	if len(got) != 2 || got[0] != (bus.StatusChangedPayload{ID: "b", OK: true}) || got[1] != (bus.StatusChangedPayload{ID: "c", OK: false}) {
		t.Fatal(got)
	}
}

func TestFirstSsoProfile(t *testing.T) {
	cfg := "[sso-session corp]\nsso_start_url = x\n# c\n[profile plain]\nregion=us\n[profile dev ]\nsso_session = corp\n"
	if got := firstSsoProfile(cfg); got != "dev" {
		t.Fatal(got)
	}
	if got := firstSsoProfile("[default]\nsso_start_url=x"); got != "default" {
		t.Fatal(got)
	}
}

func newService(t *testing.T, doc string) *Service {
	dir := t.TempDir()
	p := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(p, []byte(doc), 0o600)
	st, _ := settings.Open(p, settings.Options{})
	ext.Use(ext.New(ext.Deps{Settings: st})) // the registry is what says which extension owns a probe
	t.Cleanup(func() { ext.Use(nil) })
	return &Service{Settings: st.Get, Bus: bus.New()}
}

func TestRoundCoalesceMergeAndGates(t *testing.T) {
	s := newService(t, `{"extensions":{"disabled":["jira","grafana"]}}`)
	var runs atomic.Int32
	s.Probes = map[string]Probe{
		"grafana": func(context.Context) Check { return Check{ID: "grafana", OK: true} },
		"langfuse": func(context.Context) Check {
			runs.Add(1)
			time.Sleep(50 * time.Millisecond)
			return Check{ID: "langfuse", OK: true, Detail: "ok"}
		},
	}
	var mu sync.Mutex
	var flips []bus.StatusChangedPayload
	s.Bus.On(bus.StatusChanged, func(p any) { mu.Lock(); flips = append(flips, p.(bus.StatusChangedPayload)); mu.Unlock() })
	ids := s.CheckIDs()
	for _, id := range ids {
		if id == "jira" || id == "grafana" {
			t.Fatalf("a disabled extension's probe is not listed: %v", ids)
		}
	}
	if got := s.Run(context.Background(), []string{"jira", "grafana"}); len(got) != 0 {
		t.Fatal("a withdrawn probe never runs, even when named")
	}
	done := make(chan []Check, 2)
	for range 2 {
		go func() { done <- s.Refresh(context.Background(), []string{"langfuse"}) }()
	}
	<-done
	<-done
	if runs.Load() != 1 {
		t.Fatalf("coalesced: %d runs", runs.Load())
	}
	s.Refresh(context.Background(), []string{"git"})
	if s.Cached("langfuse") == nil || s.Cached("git") == nil || !s.Cached("git").OK {
		t.Fatal("a named refresh merges")
	}
	mu.Lock()
	n := len(flips)
	mu.Unlock()
	s.Refresh(context.Background(), []string{"langfuse"})
	mu.Lock()
	defer mu.Unlock()
	if len(flips) != n {
		t.Fatal("same verdict says nothing")
	}
}

// open-computer-use is listed only where BBot can use it: a Mac, with BBot Chat on.
func TestComputerUseListedOnlyWithBBotOnAMac(t *testing.T) {
	listed := func(doc string) bool { return slices.Contains(newService(t, doc).CheckIDs(), "open-computer-use") }
	if got := listed(`{}`); got != (runtime.GOOS == "darwin") {
		t.Fatalf("BBot on (the default), GOOS %s: listed=%v", runtime.GOOS, got)
	}
	if listed(`{"agents":[{"id":"bbot","enabled":false}]}`) {
		t.Fatal("BBot off: nothing to grant")
	}
}
