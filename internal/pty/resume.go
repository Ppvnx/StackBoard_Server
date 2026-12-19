package pty

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// lib/sessionResume.ts: keeping `claude --resume <title>` unambiguous. A transcript's human title is
// its LAST `custom-title` row, and --resume resolves by it — well-defined only while exactly one
// transcript in the pool holds the title.

// LastCustomTitle is the last `custom-title` row's title in a JSONL text ("" when none).
func LastCustomTitle(text string) (string, bool) {
	title, ok := "", false
	for _, line := range strings.Split(text, "\n") {
		if !strings.Contains(line, `"customTitle"`) {
			continue
		}
		var r struct {
			Type        string `json:"type"`
			CustomTitle any    `json:"customTitle"`
		}
		if json.Unmarshal([]byte(line), &r) != nil { // a partial first line from a tail read
			continue
		}
		if s, isStr := r.CustomTitle.(string); r.Type == "custom-title" && isStr {
			title, ok = s, true
		}
	}
	return title, ok
}

// CurrentTitleOf reads a transcript's title from its last 256 KiB, falling back to the whole file only
// when a larger one shows none in its tail.
func CurrentTitleOf(path string) (string, bool) {
	const want = 256 * 1024
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", false
	}
	size := st.Size()
	start := max(0, size-want)
	buf := make([]byte, size-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && err != io.EOF {
		return "", false
	}
	title, ok := LastCustomTitle(string(buf[:n]))
	if !ok && size > want {
		if all, err := os.ReadFile(path); err == nil {
			title, ok = LastCustomTitle(string(all))
		}
	}
	return title, ok
}

// ClearedTitleFor is an archived title, `<title>-cleared-YYYYMMDD:HHMMSS` (local time).
func ClearedTitleFor(title string, at time.Time) string {
	return title + "-cleared-" + at.Format("20060102:150405")
}

// ResolveLocalResume decides how to honour `claude --resume <title>` for a LOCAL session, healing the
// pool first (SweepTitles): a title that IS a transcript filename (a per-run uuid) → "resume"; title
// still held after the sweep → "resume"; else "fresh" (the caller re-runs the first-launch /rename so
// the new session re-owns it).
func ResolveLocalResume(cwd, title string) string {
	dir := PoolDirForCwd(cwd)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "fresh"
	}
	for _, e := range entries {
		if e.Name() == title+".jsonl" {
			releaseBackground(cwd, title)
			return "resume"
		}
	}
	if _, kept := SweepTitles(dir, title, ""); title != "" && kept == title {
		releaseBackground(cwd, title)
		return "resume"
	}
	return "fresh"
}

// A session sent to Claude's own background (backgrounded from its TUI, or `claude --bg`) keeps its
// title in Claude's daemon even after its work is done, and `claude --resume <title>` refuses it —
// `"<title>" is running in the background (<id>)`, exit 1 — so the task failed every start until
// someone ran `claude stop` by hand (Deployment 1, 12-19). releaseBackground stops that job first;
// Claude keeps its conversation and the resume carries it on here.
func releaseBackground(cwd, title string) {
	out, err := exec.Command("claude", "agents", "--json").Output()
	if err != nil {
		return
	}
	for _, j := range backgroundHolders(out, cwd, title) {
		err := exec.Command("claude", "stop", j.ID).Run()
		log.Printf("[pty] stopped Claude background job %s (pid %d) holding %q so it resumes here: err=%v", j.ID, j.Pid, title, err)
		// `claude stop` returns before the process is gone; a resume in that window is refused again.
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end) && ledger.PidAlive(j.Pid); {
			time.Sleep(100 * time.Millisecond)
		}
	}
}

type bgJob struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	SessionID string `json:"sessionId"`
	Pid       int    `json:"pid"`
}

// backgroundHolders are the live background jobs in `claude agents --json` running title (a name or a
// session uuid) out of cwd's pool.
func backgroundHolders(agentsJSON []byte, cwd, title string) []bgJob {
	var jobs, held []bgJob
	_ = json.Unmarshal(agentsJSON, &jobs)
	for _, j := range jobs {
		if j.Kind == "background" && j.ID != "" && j.Pid > 0 &&
			(strings.EqualFold(j.Name, title) || j.SessionID == title) && TranscriptExists(cwd, j.SessionID) {
			held = append(held, j)
		}
	}
	return held
}

// Archived is a transcript SweepTitles re-titled.
type Archived struct{ UUID, From, To string }

type titled struct {
	path, uuid, title string
	mtime             time.Time
	talked            bool
}

// SweepTitles leaves every title in poolDir held by ONE transcript, compared without case (Claude's
// /resume picker matches that way, so `crossmorph` and `CrossMorph` read as one name). keep (a uuid)
// wins title even if it does not hold it yet; otherwise a title's winner is its best holder: one
// spelled exactly title, then one holding a conversation, then the newest. Every loser is re-titled
// `<title>-cleared-<stamp>` (an archived title gains `-2`, `-3`…), never to a name the pool holds.
// kept is the current title of title's winner ("" when none holds it).
// ponytail: reads every transcript's tail on each call (~100 MB for a 500-file pool); index the pool
// if that ever shows on a hook.
func SweepTitles(poolDir, title, keep string) (out []Archived, kept string) {
	entries, err := os.ReadDir(poolDir)
	if err != nil {
		return nil, ""
	}
	groups := map[string][]*titled{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		p := filepath.Join(poolDir, name)
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		if t, ok := CurrentTitleOf(p); ok && t != "" {
			k := strings.ToLower(t)
			groups[k] = append(groups[k], &titled{path: p, uuid: strings.TrimSuffix(name, ".jsonl"), title: t, mtime: st.ModTime()})
		}
	}
	taken := map[string]bool{}
	for k := range groups {
		taken[k] = true
	}
	now := time.Now()
	for k, g := range groups {
		mine := title != "" && k == strings.ToLower(title)
		win := g[0]
		switch {
		case mine && keep != "":
			win = &titled{uuid: keep, title: title}
		case len(g) > 1:
			win = best(g, title)
		}
		if mine {
			kept = win.title
		}
		for _, h := range g {
			if h.uuid == win.uuid {
				continue
			}
			to := h.title
			if !strings.Contains(to, "-cleared-") {
				to = ClearedTitleFor(to, now)
			}
			for n, base := 2, to; taken[strings.ToLower(to)]; n++ {
				to = fmt.Sprintf("%s-%d", base, n)
			}
			taken[strings.ToLower(to)] = true
			row, _ := json.Marshal(map[string]string{"type": "custom-title", "customTitle": to, "sessionId": h.uuid})
			if f, err := os.OpenFile(h.path, os.O_APPEND|os.O_WRONLY, 0); err == nil {
				if _, err := f.Write(append(row, '\n')); err == nil {
					out = append(out, Archived{h.uuid, h.title, to})
				}
				f.Close()
			}
		}
	}
	return out, kept
}

// best is a duplicated title's rightful holder. A stub a failed resume started fresh (no reply yet)
// is newer than the conversation it failed to find; newest-wins alone would archive the
// conversation and keep the empty stub.
func best(g []*titled, title string) *titled {
	for _, h := range g {
		h.talked = hasTurn(h.path)
	}
	slices.SortStableFunc(g, func(a, b *titled) int {
		if ea, eb := a.title == title, b.title == title; ea != eb {
			if ea {
				return -1
			}
			return 1
		}
		if a.talked != b.talked {
			if a.talked {
				return -1
			}
			return 1
		}
		return b.mtime.Compare(a.mtime)
	})
	return g[0]
}

// hasTurn: the transcript holds an assistant reply — a conversation, not a bare stub.
// ponytail: reads the whole file; only the few holders of one title are read.
func hasTurn(path string) bool {
	b, err := os.ReadFile(path)
	return err == nil && bytes.Contains(b, []byte(`"type":"assistant"`))
}

// Claude Code names a cwd's transcript pool itself; git.EncodeCwd only re-implements its rule. When
// the two disagreed (12-02: `_` kept), every resume looked in a dir that never existed and started
// fresh, silently, for days. So the host also takes Claude's word: each Claude SessionStart reports
// its transcript_path, and a pool dir other than the guess is remembered and answered by
// PoolDirForCwd from then on, kept in ~/.stackboard/claude-pool-dirs.json across host bounces. Only
// disagreements are kept, so the file is normally empty.
var learned struct {
	sync.Mutex
	file string            // where m was read from ("" = not yet; a test's HOME is its own)
	m    map[string]string // cwd → the pool dir Claude reported for it
}

// loadLearned reads the file once per location; call it under the lock.
func loadLearned() {
	if f := filepath.Join(paths.Dir(), "claude-pool-dirs.json"); learned.file != f {
		learned.file, learned.m = f, map[string]string{}
		if b, err := os.ReadFile(f); err == nil {
			_ = json.Unmarshal(b, &learned.m)
		}
	}
}

func learnedPoolDir(cwd string) string {
	learned.Lock()
	defer learned.Unlock()
	loadLearned()
	return learned.m[cwd]
}

// LearnPoolDir records the pool dir Claude reported for a session it launched in cwd (its
// SessionStart transcript_path's dir). One that is not the guess means git.EncodeCwd has drifted from
// Claude Code: logged, and resume follows Claude.
// ponytail: keyed by Claude's cwd string; a repo configured through a symlinked path would not match.
func LearnPoolDir(cwd, dir string) {
	if cwd == "" || dir == "" || dir == "." {
		return
	}
	guess := guessPoolDir(cwd)
	learned.Lock()
	defer learned.Unlock()
	loadLearned()
	switch old, had := learned.m[cwd]; {
	case dir == old, dir == guess && !had:
		return
	case dir == guess:
		delete(learned.m, cwd)
	default:
		log.Printf("[pty] Claude keeps %s's transcripts in %s, not %s — git.EncodeCwd has drifted from Claude Code; resume follows Claude", cwd, dir, guess)
		learned.m[cwd] = dir
	}
	b, _ := json.Marshal(learned.m)
	_ = os.MkdirAll(filepath.Dir(learned.file), 0o755)
	if tmp := learned.file + ".tmp"; os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, learned.file)
	}
}
