// Package autocompact is the per-session background rules (lib/auto_compact.ts) and the prompt-cache
// expiry tracking they drive (lib/cache_expiry.ts): the session sweep (cache-expiry edges + auto-close),
// auto-compact (`/compact` into idle, parked sessions) and the bg-task check (nudge a session parked
// on a live background task), plus how StackBoard's auto-compact governs Claude Code's OWN idle
// compaction (the spawn's idleCompaction and the PreCompact block).
package autocompact

import (
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// claudeIdleCompactMinIdle splits Claude's idle compaction from a context-full one. ponytail: Claude
// idle-compacts ~54m after the last request; a context-full auto-compact rides a request, seconds
// after a hook stamped last_activity_at. Revisit if Claude ever idle-compacts a 5m cache.
const claudeIdleCompactMinIdle = 10 * 60

// IsClaudeIdleCompaction: this PreCompact is Claude Code's own idle compaction (not a manual
// `/compact`, not a context-full auto-compact mid-turn).
func IsClaudeIdleCompaction(lastActivityAt *int64, trigger string) bool {
	return trigger == "auto" && lastActivityAt != nil && time.Now().Unix()-*lastActivityAt >= claudeIdleCompactMinIdle
}

// IdleCompactBlockReason is why Claude's idle compaction is OFF for a run, or "" when it is on —
// the spawn's idleCompaction and the PreCompact block. Only the sweep's explicit opt-outs apply: the
// master switch (the builtin:auto-compact cron job, seeded from the setting until its row exists), an
// orchestrator stage session, and a task set to Off.
func IdleCompactBlockReason(db *sql.DB, s settings.Settings, role string, taskEnabled bool) string {
	var enabled int64
	var on bool
	if err := db.QueryRow(`SELECT enabled FROM cron_job WHERE key = 'builtin:auto-compact'`).Scan(&enabled); err == nil {
		on = enabled == 1
	} else { // no row until the scheduler seeds it — seeded from this same setting
		on, _ = s.Lookup("token_saving", "auto_compact", "enabled").(bool)
	}
	if !on {
		return "StackBoard's Auto-compact job is off"
	}
	if role != "" {
		return "orchestrator stage sessions are never compacted"
	}
	if !taskEnabled { // tasks.AutoCompactEnabledFor
		return "Auto-compact is off for this task"
	}
	return ""
}

// transcriptTail bounds LastCacheTTL's read. ponytail: the last main-thread request sits at the end of
// the transcript at Stop; a tool result bigger than this hides it and the run keeps its last TTL.
const transcriptTail = 256 * 1024

// LastCacheTTL is which prompt cache ("5m" | "1h") the transcript's last main-thread request wrote,
// from its usage.cache_creation, or "" when the tail holds none. A subagent's request (isSidechain)
// is skipped: subagents default to 5m whatever the main thread gets.
func LastCacheTTL(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	n := min(st.Size(), transcriptTail)
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, st.Size()-n); err != nil && err != io.EOF {
		return ""
	}
	lines := strings.Split(string(buf), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if !strings.Contains(lines[i], `"cache_creation"`) {
			continue
		}
		var e struct {
			Type        string `json:"type"`
			IsSidechain bool   `json:"isSidechain"`
			Message     struct {
				Usage struct {
					CacheCreation map[string]float64 `json:"cache_creation"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(lines[i]), &e) != nil || e.Type != "assistant" || e.IsSidechain {
			continue // the tail's cut first line, or not the main thread
		}
		cc := e.Message.Usage.CacheCreation
		if cc["ephemeral_1h_input_tokens"] > 0 {
			return "1h"
		}
		if cc["ephemeral_5m_input_tokens"] > 0 {
			return "5m"
		}
	}
	return ""
}
