package ext

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// newHost is a registry over a temp settings file and an empty installed root.
func newHost(t *testing.T, settingsJSON string) (*Host, *[]Notification) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("STACKBOARD_EXTENSIONS", filepath.Join(dir, "extensions"))
	t.Setenv("STACKBOARD_DB", filepath.Join(dir, "db.sqlite"))
	sp := filepath.Join(dir, "settings.json")
	if settingsJSON != "" {
		if err := os.WriteFile(sp, []byte(settingsJSON), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st, err := settings.Open(sp, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var sent []Notification
	h := New(Deps{Settings: st, Bus: bus.New(), BundledDir: "/install/extensions",
		Notify: func(n Notification) { sent = append(sent, n) }})
	return h, &sent
}

func enabled(t *testing.T, h *Host, id string) bool {
	t.Helper()
	w, ok := h.Get(id)
	if !ok {
		t.Fatalf("%s is not listed", id)
	}
	return w.Enabled
}

func list(h *Host, path ...string) []string {
	return strList(h.settings().Lookup(append([]string{"extensions"}, path...)...))
}

func TestDefaultsAndBootWindow(t *testing.T) {
	h, sent := newHost(t, "")
	// Before the boot load nothing is written, yet the wire already agrees with the gate.
	for _, id := range []string{"slack", "google", "jira", "google-meet", "claude"} {
		if !enabled(t, h, id) {
			t.Errorf("%s: enabled is the default", id)
		}
	}
	for _, id := range []string{"agy", "codex", "pi", "langfuse", "grafana", "colab", "google-flow"} {
		if enabled(t, h, id) {
			t.Errorf("%s reads on before the gates ran", id)
		}
	}
	if w, _ := h.Get("colab"); !w.SetupPending || w.Dir != "/install/extensions/colab" || !w.Bundled {
		t.Errorf("colab wire = %+v", w)
	}

	h.Load(context.Background())
	disabled, defaulted := list(h, "disabled"), list(h, "defaulted")
	for _, id := range []string{"agy", "codex", "pi", "langfuse", "grafana", "claude-platform", "forced-break", "colab", "google-flow"} {
		if !slices.Contains(disabled, id) {
			t.Errorf("%s is not parked: %v", id, disabled)
		}
	}
	if slices.Contains(defaulted, "colab") || !slices.Contains(defaulted, "codex") {
		t.Errorf("defaulted = %v", defaulted)
	}
	if len(*sent) != 0 {
		t.Errorf("a never-set-up step nagged a fresh install: %+v", *sent)
	}

	// Parked ONCE: a user who switches a default-off one on keeps it on across every reload.
	if _, err := h.SetEnabled(context.Background(), "codex", true); err != nil {
		t.Fatal(err)
	}
	h.Load(context.Background())
	if !enabled(t, h, "codex") {
		t.Error("the reload switched codex back off")
	}
}

func TestSetupStep(t *testing.T) {
	h, _ := newHost(t, "")
	ctx := context.Background()
	h.Load(ctx)
	var e *api.Error
	if _, err := h.SetEnabled(ctx, "colab", true); !errors.As(err, &e) || e.Code != api.CodeConflict || e.Message != "colab has setup to finish first" {
		t.Fatalf("switching a pending step on: %v", err)
	}
	// A parked bundled extension's routes still answer: its setup button must not 404.
	if h.APIWithdrawn("/api/v2/colab/connect") {
		t.Error("a setup-pending extension's routes were withdrawn")
	}
	w, err := h.CompleteSetup(ctx, "colab")
	if err != nil || !w.Enabled || w.SetupPending {
		t.Fatalf("CompleteSetup = %+v, %v", w, err)
	}
	if _, err := h.CompleteSetup(ctx, "slack"); !errors.As(err, &e) || e.Code != api.CodeConflict {
		t.Errorf("a step-less setup: %v", err)
	}
	// Switching it off forgets nothing for a bundled one (no onDisable), and the Setup button on an
	// extension the user switched off by hand does not switch it back on.
	if _, err := h.SetEnabled(ctx, "colab", false); err != nil {
		t.Fatal(err)
	}
	if w, _ := h.CompleteSetup(ctx, "colab"); w.Enabled {
		t.Error("a Setup button is not a second power switch")
	}
	if !h.APIWithdrawn("/api/v2/colab/connect") {
		t.Error("switched off with its step done, colab's routes stay")
	}
}

func TestSetupReRaisedNotifies(t *testing.T) {
	// setup_done holds an OLDER version: the step was finished and an update re-raised it.
	h, sent := newHost(t, `{"extensions":{"setup_done":{"colab":0}}}`)
	h.Load(context.Background())
	if !slices.Contains(list(h, "disabled"), "colab") {
		t.Fatal("not parked")
	}
	if len(*sent) != 1 {
		t.Fatalf("notifications = %+v", *sent)
	}
	n := (*sent)[0]
	if n.Type != "extension_setup" || n.Title != "Colab needs one setup step before it can run — finish it on the Extensions page." ||
		n.Fix == nil || n.Fix.Title != "Finish Colab's setup: Connect Colab" || *n.Fix.Link != "/api/v2/colab/connect" {
		t.Errorf("notification = %+v %+v", n, n.Fix)
	}
}

func TestOwnedAndWithdrawn(t *testing.T) {
	h, _ := newHost(t, `{"extensions":{"disabled":["slack","jira"]}}`)
	cases := []struct {
		path string
		want bool
	}{
		{"/api/v2/slack/connection", true},
		{"/api/v2/slack", true},
		{"/api/v2/slackx", false},
		{"/api/v2/tasks/12/slack-threads", true}, // `*` is one segment
		{"/api/v2/tasks/12/slack-threads/3", true},
		{"/api/v2/tasks/12", false},
		{"/api/v2/jira/connection-test", true},
		{"/api/v2/tasks/9/jira-comments", true},
		{"/api/v2/gmail/threads", false},
	}
	for _, c := range cases {
		if got := h.APIWithdrawn(c.path); got != c.want {
			t.Errorf("APIWithdrawn(%s) = %v", c.path, got)
		}
	}
	if h.OwnedEnabled("jobs", "builtin:slack-activity") || h.OwnedEnabled("guards", "slack") || h.OwnedEnabled("agents", "slack_reply") {
		t.Error("an off extension's seams are still on")
	}
	if !h.OwnedEnabled("jobs", "builtin:groom") || !h.OwnedEnabled("guards", "gmail") || !h.JobEnabled("builtin:gmail-fetch") {
		t.Error("an unowned or on seam reads off")
	}
	if h.JobEnabled("builtin:jira-sync") || h.JobEnabled("ext:nobody:tick") {
		t.Error("JobEnabled")
	}
	if g := h.Guarded("slack", "gmail", "jira"); g["slack"] || !g["gmail"] || g["jira"] {
		t.Errorf("Guarded = %v", g)
	}
	items, disabled := h.Tools(map[string]bool{"email_post": true})
	if len(items) != 0 || !slices.Contains(disabled, "slack_post") || !slices.Contains(disabled, "jira_propose") ||
		!slices.Contains(disabled, "email_post") || slices.Contains(disabled, "generate_image") {
		t.Errorf("Tools = %v %v", items, disabled)
	}
}

// patchExtensions carries the members it is not changing (updateSettings replaces the group whole).
func TestPatchCarriesTheGroup(t *testing.T) {
	h, _ := newHost(t, `{"extensions":{"disabled":["slack"],"config":{"grafana":{"url":"https://g.example"}},"setup_done":{"colab":1},"defaulted":["codex"]}}`)
	if err := h.SetConfig(context.Background(), "langfuse", []byte(`{"url":"https://l.example","x":null}`)); err != nil {
		t.Fatal(err)
	}
	s := h.settings()
	if got := list(h, "disabled"); !slices.Equal(got, []string{"slack"}) {
		t.Errorf("disabled = %v", got)
	}
	if s.Lookup("extensions", "config", "grafana", "url") != "https://g.example" || s.Lookup("extensions", "config", "langfuse", "url") != "https://l.example" ||
		s.Lookup("extensions", "setup_done", "colab") != 1.0 || !slices.Equal(list(h, "defaulted"), []string{"codex"}) {
		t.Errorf("extensions = %s", settings.Stringify(s.Lookup("extensions"), ""))
	}
	if err := h.SetConfig(context.Background(), "langfuse", []byte(`{"url":null}`)); err != nil {
		t.Fatal(err)
	}
	if w, _ := h.Get("langfuse"); w.Config.Len() != 0 {
		t.Errorf("null did not remove the key: %s", settings.Stringify(w.Config, ""))
	}
}
