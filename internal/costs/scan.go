package costs

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// modelTokens / dayTokens keep the stored by_day's key order (JS object insertion order), so a row Go
// rewrites is the row TS would have written.
type modelTokens struct {
	model string
	t     *Tokens
}

type dayTokens struct {
	day    string
	models []*modelTokens
}

// ByDay is `{day: {model: Tokens}}`, ordered.
type ByDay struct{ days []*dayTokens }

func (b *ByDay) at(day, model string) *Tokens {
	var d *dayTokens
	for _, x := range b.days {
		if x.day == day {
			d = x
			break
		}
	}
	if d == nil {
		d = &dayTokens{day: day}
		b.days = append(b.days, d)
	}
	for _, m := range d.models {
		if m.model == model {
			return m.t
		}
	}
	m := &modelTokens{model: model, t: &Tokens{}}
	d.models = append(d.models, m)
	return m.t
}

// ParseByDay is parseByDay: {} on anything that is not an object.
func ParseByDay(raw string) *ByDay {
	out := &ByDay{}
	v, err := settings.Parse([]byte(raw))
	o, ok := v.(*settings.Obj)
	if err != nil || !ok {
		return out
	}
	for _, day := range o.Keys() {
		models, ok := o.Get(day).(*settings.Obj)
		if !ok {
			continue
		}
		d := &dayTokens{day: day}
		for _, model := range models.Keys() {
			t := &Tokens{}
			if tok, ok := models.Get(model).(*settings.Obj); ok {
				f := func(k string) float64 { n, _ := tok.Get(k).(float64); return n }
				*t = Tokens{f("input"), f("cache_write_5m"), f("cache_write_1h"), f("cache_read"), f("output"), f("turns")}
			}
			d.models = append(d.models, &modelTokens{model, t})
		}
		out.days = append(out.days, d)
	}
	return out
}

// String is JSON.stringify(byDay).
func (b *ByDay) String() string {
	o := settings.NewObj()
	for _, d := range b.days {
		m := settings.NewObj()
		for _, x := range d.models {
			m.Set(x.model, settings.NewObj("input", x.t.Input, "cache_write_5m", x.t.CacheWrite5m, "cache_write_1h", x.t.CacheWrite1h,
				"cache_read", x.t.CacheRead, "output", x.t.Output, "turns", x.t.Turns))
		}
		o.Set(d.day, m)
	}
	return string(settings.Stringify(o, ""))
}

// TranscriptsRoot is ~/.claude/projects, or $STACKBOARD_CLAUDE_PROJECTS (a test host's fixture tree).
func TranscriptsRoot() string { return paths.ClaudeProjects() }

type scanResult struct {
	byDay           *ByDay
	cwd             *string
	firstTs, lastTs *int64
	lastRequestID   *string
	consumed        int64
}

func localDay(ms int64) string { return time.UnixMilli(ms).Format("2006-01-02") }

func finite(v any) float64 { n, _ := v.(float64); return n }

func utf16Len(b []byte) int { return len(utf16.Encode([]rune(string(b)))) }

// parseTimestamp is Date.parse for the ISO stamps Claude Code writes; ok=false = NaN.
func parseTimestamp(v any) (int64, bool) {
	s, ok := v.(string)
	if !ok || s == "" {
		return 0, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0, false
	}
	return t.UnixMilli(), true
}

// line is the JSON a usage line is read as; any-typed where TS checks typeof.
type line struct {
	Type      any `json:"type"`
	Cwd       any `json:"cwd"`
	RequestID any `json:"requestId"`
	UUID      any `json:"uuid"`
	Timestamp any `json:"timestamp"`
	Message   *struct {
		Model any            `json:"model"`
		Usage map[string]any `json:"usage"`
	} `json:"message"`
}

func str(v any) *string {
	if s, ok := v.(string); ok {
		return &s
	}
	return nil
}

// scanFile reads path from `from` bytes on, folding each new assistant turn into byDay. seed is the
// previous pass's last requestId (its blocks may straddle the offset and were counted). Lines are split
// on raw `\n` bytes; the tail after the last one is a line still being written, left for next pass.
func scanFile(path string, from int64, byDay *ByDay, seed *string) (scanResult, error) {
	seen := map[string]bool{}
	if seed != nil {
		seen[*seed] = true
	}
	res := scanResult{byDay: byDay, lastRequestID: seed, consumed: from}
	handle := func(text []byte) {
		if len(text) == 0 {
			return
		}
		if !bytes.Contains(text, []byte(`"usage"`)) {
			if res.cwd == nil && bytes.Contains(text, []byte(`"cwd"`)) && (len(text) < 4096 || utf16Len(text) < 4096) {
				var o struct {
					Cwd any `json:"cwd"`
				}
				if json.Unmarshal(text, &o) == nil {
					if s := str(o.Cwd); s != nil {
						res.cwd = s
					}
				}
			}
			return
		}
		var o line
		if json.Unmarshal(text, &o) != nil {
			return
		}
		if s := str(o.Cwd); s != nil {
			res.cwd = s
		}
		ts, tsOK := parseTimestamp(o.Timestamp)
		if tsOK {
			sec := floorDiv(ts, 1000)
			if res.firstTs == nil {
				res.firstTs = &sec
			}
			res.lastTs = &sec
		}
		if o.Message == nil || o.Message.Usage == nil || o.Type != "assistant" {
			return
		}
		usage := o.Message.Usage
		key := o.RequestID
		if key == nil {
			key = o.UUID
		}
		if k, ok := key.(string); ok && k != "" {
			res.lastRequestID = &k
			if seen[k] {
				return // the same response, written again as its next content block
			}
			seen[k] = true
		}
		model := "unknown"
		if s := str(o.Message.Model); s != nil {
			model = *s
		}
		day := "unknown"
		if tsOK {
			day = localDay(ts)
		}
		cache, _ := usage["cache_creation"].(map[string]any)
		write1h, write5m := finite(cache["ephemeral_1h_input_tokens"]), finite(cache["ephemeral_5m_input_tokens"])
		t := byDay.at(day, model)
		t.Input += finite(usage["input_tokens"])
		t.CacheRead += finite(usage["cache_read_input_tokens"])
		t.Output += finite(usage["output_tokens"])
		if write1h != 0 || write5m != 0 { // cache_creation is the authoritative split
			t.CacheWrite1h += write1h
			t.CacheWrite5m += write5m
		} else {
			t.CacheWrite5m += finite(usage["cache_creation_input_tokens"])
		}
		t.Turns++
	}
	f, err := os.Open(path)
	if err != nil {
		return res, err
	}
	defer f.Close()
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return res, err
	}
	r := bufio.NewReaderSize(f, 1<<16)
	for {
		b, err := r.ReadBytes('\n') // no line cap: tool results can be megabytes
		if err != nil {
			break // EOF: a partial tail stays for the next pass
		}
		handle(b[:len(b)-1])
		res.consumed += int64(len(b))
	}
	return res, nil
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

type transcript struct {
	id, path string
	size     int64
}

// listTranscripts is every <session id>.jsonl under the root. A symlinked project dir whose target is
// inside the root is skipped (lib/memory shares a repo's dir across its worktrees) — it is walked once.
func listTranscripts() []transcript {
	root := TranscriptsRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		realRoot = root
	}
	var out []transcript
	for _, e := range entries {
		dir := filepath.Join(root, e.Name())
		if e.Type()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(dir)
			if err != nil {
				continue
			}
			if strings.HasPrefix(target, realRoot+string(filepath.Separator)) {
				continue
			}
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".jsonl") {
				continue
			}
			p := filepath.Join(dir, f.Name())
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
				out = append(out, transcript{id: strings.TrimSuffix(f.Name(), ".jsonl"), path: p, size: st.Size()})
			}
		}
	}
	return out
}

// ScanStats is what a pass did, for the cron log.
type ScanStats struct {
	Files, Scanned int
	Bytes, Ms      int64
}

// ScanTranscripts is scanTranscripts: bring session_cost up to date, incremental by byte offset — an
// unchanged size is skipped, a file that SHRANK is rescanned from 0 with a fresh by_day and no seed.
func ScanTranscripts(ctx context.Context, db *sql.DB) (ScanStats, error) {
	t0 := time.Now()
	type prev struct {
		size           int64
		lastRequestID  *string
		cwd, byDayJSON *string
	}
	rows, err := db.QueryContext(ctx, `SELECT claude_session_id, scanned_bytes, last_request_id, cwd, by_day FROM session_cost`)
	if err != nil {
		return ScanStats{}, err
	}
	byID := map[string]prev{}
	for rows.Next() {
		var id string
		var p prev
		if rows.Scan(&id, &p.size, &p.lastRequestID, &p.cwd, &p.byDayJSON) == nil {
			byID[id] = p
		}
	}
	rows.Close()
	files := listTranscripts()
	st := ScanStats{Files: len(files)}
	for _, f := range files {
		row, had := byID[f.id]
		if had && row.size == f.size {
			continue // unchanged since the last pass: one stat
		}
		stale := had && row.size > f.size
		from, base, seed := int64(0), &ByDay{}, (*string)(nil)
		if had && !stale {
			from, seed = row.size, row.lastRequestID
			if row.byDayJSON != nil {
				base = ParseByDay(*row.byDayJSON)
			}
		}
		res, err := scanFile(f.path, from, base, seed)
		if err != nil {
			continue // unreadable: skipped this pass, as a failed stream would
		}
		st.Scanned++
		st.Bytes += res.consumed - from
		cwd := res.cwd
		if cwd == nil && had && !stale {
			cwd = row.cwd
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO session_cost
       (claude_session_id, path, cwd, scanned_bytes, last_request_id,
        started_at, ended_at, by_day, updated_at)
     VALUES (?, ?, ?, ?, ?, ?, ?, ?, unixepoch())
     ON CONFLICT(claude_session_id) DO UPDATE SET
       path = excluded.path,
       cwd = COALESCE(excluded.cwd, session_cost.cwd),
       scanned_bytes = excluded.scanned_bytes,
       last_request_id = excluded.last_request_id,
       started_at = COALESCE(session_cost.started_at, excluded.started_at),
       ended_at = COALESCE(excluded.ended_at, session_cost.ended_at),
       by_day = excluded.by_day,
       updated_at = unixepoch()`,
			f.id, f.path, cwd, res.consumed, res.lastRequestID, res.firstTs, res.lastTs, res.byDay.String()); err != nil {
			return st, err
		}
	}
	st.Ms = time.Since(t0).Milliseconds()
	return st, nil
}
