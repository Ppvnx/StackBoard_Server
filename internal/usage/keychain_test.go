package usage

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func settingsFrom(t *testing.T, doc string) *settings.Store {
	t.Helper()
	p := filepath.Join(t.TempDir(), "settings.json")
	if doc != "" {
		_ = os.WriteFile(p, []byte(doc), 0o644)
	}
	st, err := settings.Open(p, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestSessionsNeedStoredLogin(t *testing.T) {
	for _, c := range []struct {
		doc  string
		want bool
	}{
		{"", true}, // the default claude-sub provider carries nothing of its own
		{`{"providers":[{"id":"a","label":"A","type":"claude-code","env":{"CLAUDE_CODE_OAUTH_TOKEN":"tok"}}]}`, false},
		{`{"providers":[{"id":"a","label":"A","type":"claude-code","env":{"ANTHROPIC_API_KEY":"  "}}]}`, true},
		{`{"providers":[{"id":"a","label":"A","type":"claude-code","env":{"CLAUDE_CODE_USE_BEDROCK":"1"}}]}`, false},
		{`{"extensions":{"disabled":["claude"]}}`, false},
	} {
		if got := SessionsNeedStoredLogin(settingsFrom(t, c.doc).Get()); got != c.want {
			t.Errorf("%s: got %v", c.doc, got)
		}
	}
}

func TestKeychainHealthEdges(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("keychain auth is macOS-only")
	}
	ctx := context.Background()
	d, err := db.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	st := settingsFrom(t, "")
	notify.Use(&notify.Service{DB: d, Bus: bus.New(), Settings: st.Get})
	defer notify.Use(nil)
	readable := false
	defer func(f func(context.Context) bool) { keychainReadable = f }(keychainReadable)
	keychainReadable = func(context.Context) bool { return readable }
	unread := func() (n int) {
		_ = d.QueryRow(`SELECT COUNT(*) FROM notification WHERE read_at IS NULL AND type = 'session_crashed' AND title LIKE ?`,
			keychainOnce+"%").Scan(&n)
		return
	}
	total := func() (n int) {
		_ = d.QueryRow(`SELECT COUNT(*) FROM notification WHERE title LIKE ?`, keychainOnce+"%").Scan(&n)
		return
	}
	k := &KeychainHealth{Settings: st.Get}
	run := func() { _ = k.Run(ctx, func(string) {}) }

	run()
	run()
	if unread() != 1 || total() != 1 {
		t.Fatalf("broken: ONE alert, not one per tick (unread %d, total %d)", unread(), total())
	}
	readable = true
	run()
	if unread() != 0 {
		t.Fatal("recovered: the alert is cleared")
	}
	readable = false
	_, _ = d.Exec(`UPDATE notification SET created_at = created_at - 60`) // past the hub's 30 s same-title dedup
	run()
	if unread() != 1 || total() != 2 {
		t.Fatalf("broken again: a fresh alert (unread %d, total %d)", unread(), total())
	}
	readable = true
	run()
	k2 := &KeychainHealth{Settings: settingsFrom(t,
		`{"providers":[{"id":"a","label":"A","type":"claude-code","env":{"CLAUDE_CODE_OAUTH_TOKEN":"tok"}}]}`).Get}
	readable = false
	_ = k2.Run(ctx, func(string) {})
	if unread() != 0 {
		t.Fatal("unreadable, but every provider has its own credential: no alert")
	}
}
