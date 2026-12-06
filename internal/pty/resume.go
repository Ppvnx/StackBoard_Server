package pty

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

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
// pool first: a title that IS a transcript filename (a per-run uuid) → "resume"; no holder → "fresh"
// (the caller re-runs the first-launch /rename so the new session re-owns it); one → "resume"; more →
// keep the newest by mtime that holds a conversation (else the newest), re-title the rest
// `<title>-cleared-<stamp>`, then "resume".
func ResolveLocalResume(cwd, title string) string {
	dir := PoolDirForCwd(cwd)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "fresh"
	}
	type holder struct {
		path, uuid string
		mtime      time.Time
		talked     bool
	}
	var holders []holder
	for _, e := range entries {
		if e.Name() == title+".jsonl" {
			return "resume"
		}
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		p := filepath.Join(dir, name)
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		if t, ok := CurrentTitleOf(p); !ok || t != title {
			continue
		}
		holders = append(holders, holder{path: p, uuid: strings.TrimSuffix(name, ".jsonl"), mtime: st.ModTime()})
	}
	switch len(holders) {
	case 0:
		return "fresh"
	case 1:
		return "resume"
	}
	// A stub a failed resume started fresh (no reply yet) is newer than the conversation it failed to
	// find; newest-wins alone would archive the conversation and resume the empty stub.
	for i := range holders {
		holders[i].talked = hasTurn(holders[i].path)
	}
	slices.SortStableFunc(holders, func(a, b holder) int {
		if a.talked != b.talked {
			if a.talked {
				return -1
			}
			return 1
		}
		return b.mtime.Compare(a.mtime)
	})
	archived := ClearedTitleFor(title, time.Now())
	for _, h := range holders[1:] {
		row, _ := json.Marshal(map[string]string{"type": "custom-title", "customTitle": archived, "sessionId": h.uuid})
		if f, err := os.OpenFile(h.path, os.O_APPEND|os.O_WRONLY, 0); err == nil {
			_, _ = f.Write(append(row, '\n'))
			f.Close()
		}
	}
	return "resume"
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
