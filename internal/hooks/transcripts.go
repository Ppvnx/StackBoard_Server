package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// ── the hook log (~/.stackboard/logs/hooks.jsonl) ───────────────────────────

// hookLogMax rotates the log to a single .1 generation; the size is checked every 256 writes.
const hookLogMax = 8 * 1024 * 1024

type hookLog struct {
	path   string
	mu     sync.Mutex
	writes atomic.Int64
}

// write appends {"ts": ISO, k: v, …} (alternating keys and values; a nil value is omitted, as
// JSON.stringify drops undefined). Best-effort: the logs dir may not exist.
func (l *hookLog) write(kv ...any) {
	if l.path == "" {
		return
	}
	o := settings.NewObj("ts", time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
	for i := 0; i+1 < len(kv); i += 2 {
		k, _ := kv[i].(string)
		switch v := kv[i+1].(type) {
		case nil:
		case *string:
			if v != nil {
				o.Set(k, *v)
			}
		case []string:
			a := make([]any, len(v))
			for j, s := range v {
				a[j] = s
			}
			o.Set(k, a)
		case int64:
			o.Set(k, float64(v))
		default:
			o.Set(k, v)
		}
	}
	line := append(settings.Stringify(o, ""), '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write(line)
	_ = f.Close()
	if l.writes.Add(1)%256 == 0 {
		if st, err := os.Stat(l.path); err == nil && st.Size() > hookLogMax {
			_ = os.Rename(l.path, l.path+".1")
		}
	}
}

// ── /goal ────────────────────────────────────────────────────────────────────

const goalMark = `"type":"goal_status"`

// hasActiveUnmetGoal: an active, unmet /goal is driving the session — its inter-turn Stops are not
// "waiting on you". The WHOLE transcript is scanned as BYTES (the active sentinel can sit far from
// EOF), walking at most 50 goal_status matches backward so a mention in prose cannot shadow the real
// entry. An unmet, non-failed last status drives, unless `/goal clear`'s stdout came after it.
// stop_hook_active is unreliable here.
func hasActiveUnmetGoal(path string) bool {
	if path == "" {
		return false
	}
	buf, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	from := len(buf)
	gsStart, unmet := -1, false
	for i := 0; i < 50; i++ {
		idx := bytes.LastIndex(buf[:min(max(from, 0)+len(goalMark), len(buf))], []byte(goalMark))
		if idx == -1 {
			break
		}
		start := bytes.LastIndexByte(buf[:idx], '\n') + 1
		end := bytes.IndexByte(buf[idx:], '\n')
		if end == -1 {
			end = len(buf)
		} else {
			end += idx
		}
		type status struct {
			Type   string `json:"type"`
			Met    *bool  `json:"met"`
			Failed *bool  `json:"failed"`
		}
		var entry struct {
			status
			Attachment *status `json:"attachment"`
		}
		var gs *status
		if json.Unmarshal(buf[start:end], &entry) == nil {
			switch {
			case entry.Attachment != nil && entry.Attachment.Type == "goal_status":
				gs = entry.Attachment
			case entry.Type == "goal_status":
				gs = &entry.status
			}
		}
		if gs != nil {
			gsStart = start
			unmet = gs.Met != nil && !*gs.Met && !(gs.Failed != nil && *gs.Failed)
			break
		}
		from = start - 1 // skip past this line, keep looking backward
	}
	if gsStart == -1 || !unmet {
		return false
	}
	return bytes.LastIndex(buf, []byte("<local-command-stdout>Goal cleared:")) <= gsStart
}

// ── /clear title archival ────────────────────────────────────────────────────

type archived struct{ uuid, to string }

func dirOf(p string) string { return filepath.Dir(p) }

// titleRow is the custom-title row appended to a transcript.
func titleRow(title, sessionID string) []byte {
	b, _ := marshalJS(struct {
		Type        string `json:"type"`
		CustomTitle string `json:"customTitle"`
		SessionID   string `json:"sessionId"`
	}{"custom-title", title, sessionID})
	return append(b, '\n')
}

func appendTo(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// archiveStaleTitleHolders re-titles every OTHER recent transcript in poolDir still holding title to
// `<title>-cleared-<stamp>`, so exactly one owns it and `--resume <title>` stays unambiguous — the
// self-healing backstop for a dropped SessionEnd:clear. keep is never touched; only files modified
// within 7 days are candidates.
func archiveStaleTitleHolders(poolDir, title, keep string) []archived {
	entries, err := os.ReadDir(poolDir)
	if err != nil {
		return nil
	}
	now := time.Now()
	cutoff := now.Add(-7 * 24 * time.Hour)
	var out []archived
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		uuid := strings.TrimSuffix(name, ".jsonl")
		if uuid == keep {
			continue
		}
		path := filepath.Join(poolDir, name)
		st, err := os.Stat(path)
		if err != nil || st.ModTime().Before(cutoff) {
			continue
		}
		if cur, ok := pty.CurrentTitleOf(path); !ok || cur != title {
			continue
		}
		to := pty.ClearedTitleFor(title, now)
		if appendTo(path, titleRow(to, uuid)) == nil {
			out = append(out, archived{uuid, to})
		}
	}
	return out
}

// archiveClearedTranscript is SessionEnd:clear: append the archived title to the DYING transcript —
// only when its basename uuid is the payload's session_id (which file SessionEnd names is not pinned
// down) — so the fresh session keeps the canonical title.
func (x *hook) archiveClearedTranscript() {
	p, task := x.p, x.task
	tp, sid := p.str("transcript_path"), p.str("session_id")
	if tp == "" || sid == "" {
		return
	}
	old := x.claudeSessionID()
	if p.has("session_title") && string(p.raw["session_title"]) != "null" {
		old = p.str("session_title")
	}
	if old = jsTrim(old); old == "" {
		return
	}
	to := pty.ClearedTitleFor(old, time.Now())
	base := strings.TrimSuffix(tp[strings.LastIndex(tp, "/")+1:], ".jsonl")
	if base != sid {
		x.log.write("event", x.event, "taskId", task.ID, "note", "transcript_path session_id mismatch, skipping rename",
			"basenameUuid", base, "sessionId", sid)
		return
	}
	if _, err := os.Stat(tp); err != nil {
		return
	}
	if err := appendTo(tp, titleRow(to, sid)); err != nil {
		x.log.write("event", x.event, "taskId", task.ID, "note", "failed to archive cleared transcript", "err", err.Error())
		return
	}
	x.log.write("event", x.event, "taskId", task.ID, "note", "archived /clear'd transcript title", "from", old, "to", to)
}

// ── `gh run <id>` → actions/runs urls ───────────────────────────────────────

var (
	ghRun      = regexp.MustCompile(`\bgh\s+run\b`)
	ghJobFlag  = regexp.MustCompile(`(?:--job|-j)(?:[=\s]+)\d+`)
	ghRunID    = regexp.MustCompile(`\b(\d{8,})\b`)
	ghRepoFlag = regexp.MustCompile(`(?:-R|--repo)[\s=]+([^\s/]+/[^\s/]+)`)
	ghRemote   = regexp.MustCompile(`github\.com[:/]([^/]+)/([^/.]+?)(?:\.git)?$`)
)

// ghRunURLs rebuilds the actions/runs urls a `gh run watch|view|rerun <id>` names by bare id: the repo
// from -R/--repo, else cwd's origin (2 s). A --job/-j id is not a run id; ids already recorded from
// the output (gh's canonical name) are skipped, so a stale-alias origin cannot double-record them.
func ghRunURLs(cmd, cwd string, skip map[string]bool) []string {
	if !ghRun.MatchString(cmd) {
		return nil
	}
	var ids []string
	for _, m := range ghRunID.FindAllStringSubmatch(ghJobFlag.ReplaceAllString(cmd, " "), -1) {
		if !skip[m[1]] {
			ids = append(ids, m[1])
		}
	}
	if len(ids) == 0 {
		return nil
	}
	ownerRepo := ""
	if m := ghRepoFlag.FindStringSubmatch(cmd); m != nil {
		ownerRepo = m[1]
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "git", "-C", cwd, "remote", "get-url", "origin").Output(); err == nil {
			if m := ghRemote.FindStringSubmatch(strings.TrimSpace(string(out))); m != nil {
				ownerRepo = m[1] + "/" + m[2]
			}
		}
	}
	if ownerRepo == "" {
		return nil
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = "https://github.com/" + ownerRepo + "/actions/runs/" + id
	}
	return out
}
