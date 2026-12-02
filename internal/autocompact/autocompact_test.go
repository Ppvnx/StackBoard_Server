package autocompact

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func TestLastCacheTTL(t *testing.T) {
	turn := func(m5, h1 int, extra string) string {
		return fmt.Sprintf(`{"type":"assistant"%s,"message":{"usage":{"cache_creation":{"ephemeral_5m_input_tokens":%d,"ephemeral_1h_input_tokens":%d}}}}`, extra, m5, h1)
	}
	p := filepath.Join(t.TempDir(), "t.jsonl")
	write := func(lines ...string) { _ = os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644) }
	write(turn(0, 900, ""), turn(700, 0, ""))
	if got := LastCacheTTL(p); got != "5m" {
		t.Errorf("the LAST request decides: %q", got)
	}
	write(turn(700, 0, ""), turn(0, 900, ""), turn(500, 0, `,"isSidechain":true`))
	if got := LastCacheTTL(p); got != "1h" {
		t.Errorf("a subagent's 5m write is not the session's: %q", got)
	}
	write(`{"type":"user"}`)
	if LastCacheTTL(p) != "" || LastCacheTTL("") != "" || LastCacheTTL(p+".missing") != "" {
		t.Error("no cache write, no path, no file: unknown")
	}
	// Only the tail is read: a request before 256 KiB of later output is not seen.
	write(turn(0, 900, ""), `{"type":"user","pad":"`+strings.Repeat("x", transcriptTail)+`"}`)
	if got := LastCacheTTL(p); got != "" {
		t.Errorf("past the tail: %q", got)
	}
}

func TestIsClaudeIdleCompaction(t *testing.T) {
	ago := func(s int64) *int64 { v := time.Now().Unix() - s; return &v }
	if !IsClaudeIdleCompaction(ago(3600), "auto") || IsClaudeIdleCompaction(ago(5), "auto") ||
		IsClaudeIdleCompaction(ago(3600), "manual") || IsClaudeIdleCompaction(nil, "auto") {
		t.Error("only an auto compaction 10+ minutes after the last hook is Claude's idle one")
	}
}

func TestIdleCompactBlockReason(t *testing.T) {
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	sp := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(sp, []byte(`{"token_saving":{"auto_compact":{"enabled":true}}}`), 0o644)
	st, _ := settings.Open(sp, settings.Options{})
	s := st.Get()
	if r := IdleCompactBlockReason(d, s, "", true); r != "" {
		t.Errorf("on: %q", r)
	}
	if r := IdleCompactBlockReason(d, s, "worker", true); !strings.Contains(r, "orchestrator") {
		t.Errorf("a stage session: %q", r)
	}
	if r := IdleCompactBlockReason(d, s, "", false); !strings.Contains(r, "this task") {
		t.Errorf("task Off: %q", r)
	}
	// Once the scheduler seeds the cron row, the job's toggle is the master switch.
	if _, err := d.Exec(`INSERT INTO cron_job (key, kind, name, schedule, enabled) VALUES ('builtin:auto-compact', 'builtin', 'Auto-compact', '* * * * *', 0)`); err != nil {
		t.Fatal(err)
	}
	if r := IdleCompactBlockReason(d, s, "", true); !strings.Contains(r, "job is off") {
		t.Errorf("job off: %q", r)
	}
}

func TestCacheExpiryEdges(t *testing.T) {
	b := bus.New()
	nudges := 0
	b.On(bus.RunMetaChanged, func(any) { nudges++ })
	c := &Cache{Bus: b}
	old := time.Now().Unix() - 600
	if !IsCacheExpired(&old, 300) || IsCacheExpired(&old, 0) || IsCacheExpired(nil, 300) {
		t.Error("expired once idle >= ttl; never with no turn or no ttl")
	}
	c.MarkActive(1, 9) // never flagged: no nudge
	if !c.step(1, 9, &old, 300) || c.step(1, 9, &old, 300) {
		t.Error("the sweep nudges on the crossing only")
	}
	c.MarkActive(1, 9) // expired → active: nudge at once
	c.prune(nil)
	if nudges != 2 || len(c.expired) != 0 {
		t.Errorf("nudges %d, state %v", nudges, c.expired)
	}
}
