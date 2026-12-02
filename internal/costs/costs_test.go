package costs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/db"
)

type golden struct {
	Seed       []string          `json:"seed"`
	Files      map[string]string `json:"files"`
	Tail       string            `json:"tail"`
	Scan1      map[string]int    `json:"scan1"`
	AfterFirst []map[string]any  `json:"afterFirst"`
	Scan2      map[string]int    `json:"scan2"`
	AfterSec   []map[string]any  `json:"afterSecond"`
	Priced     int               `json:"priced"`
	RunCosts   []map[string]any  `json:"runCosts"`
	Report     map[string]any    `json:"report"`
	Gemini     float64           `json:"gemini"`
	RateKeys   map[string]string `json:"rateKeys"`
}

// TestGolden replays testdata/gen/gen.mjs's fixture (transcripts, board rows, a partial tail, a
// symlinked project dir) and compares every pass with what lib/claude_cost + lib/costs produced.
func TestGolden(t *testing.T) {
	prevLocal := time.Local
	time.Local = time.UTC
	defer func() { time.Local = prevLocal }()
	b, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	for k, want := range g.RateKeys {
		if got := RateKey(k); got != want {
			t.Errorf("RateKey(%q) = %q, want %q", k, got, want)
		}
	}

	tmp := t.TempDir()
	wt, repo, proj := filepath.Join(tmp, "worktrees"), filepath.Join(tmp, "repo"), filepath.Join(tmp, "projects")
	t.Setenv("STACKBOARD_WORKTREES", wt)
	t.Setenv("STACKBOARD_CLAUDE_PROJECTS", proj)
	sub := strings.NewReplacer("{WT}", wt, "{REPO}", repo).Replace
	unsub := strings.NewReplacer(proj, "{PROJ}", wt, "{WT}", repo, "{REPO}").Replace
	d, err := db.Open(filepath.Join(tmp, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := context.Background()
	if _, err := d.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	for _, q := range g.Seed {
		if _, err := d.Exec(sub(q)); err != nil {
			t.Fatal(q, err)
		}
	}
	for rel, content := range g.Files {
		p := filepath.Join(proj, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(sub(content)), 0o644)
	}
	appendTo := func(s string) {
		f, _ := os.OpenFile(filepath.Join(proj, "-wt-a/sess-a.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
		_, _ = f.WriteString(s)
		f.Close()
	}
	appendTo(g.Tail[:40])
	_ = os.Symlink(filepath.Join(proj, "-wt-a"), filepath.Join(proj, "-wt-a-link"))

	rows := func() []map[string]any {
		rs, err := d.Query(`SELECT claude_session_id, path, cwd, scanned_bytes, last_request_id, started_at, ended_at, by_day FROM session_cost ORDER BY claude_session_id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []map[string]any
		for rs.Next() {
			var id, path, byDay string
			var cwd, last *string
			var scanned int64
			var start, end *int64
			_ = rs.Scan(&id, &path, &cwd, &scanned, &last, &start, &end, &byDay)
			content, _ := os.ReadFile(path)
			row := map[string]any{"claude_session_id": id, "path": path, "cwd": cwd, "scanned_bytes": len(unsub(string(content[:scanned]))),
				"last_request_id": last, "started_at": start, "ended_at": end, "by_day": byDay}
			j, _ := json.Marshal(row)
			var m map[string]any
			_ = json.Unmarshal([]byte(unsub(string(j))), &m)
			out = append(out, m)
		}
		return out
	}
	same := func(what string, got, want any) {
		t.Helper()
		gj, _ := json.Marshal(got)
		wj, _ := json.Marshal(want)
		var gv, wv any
		_ = json.Unmarshal(gj, &gv)
		_ = json.Unmarshal(wj, &wv)
		if !reflect.DeepEqual(gv, wv) {
			t.Errorf("%s:\n got %s\nwant %s", what, gj, wj)
		}
	}

	st, err := ScanTranscripts(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	same("scan1", map[string]int{"files": st.Files, "scanned": st.Scanned}, g.Scan1)
	same("afterFirst", rows(), g.AfterFirst)
	appendTo(g.Tail[40:] + "\n" + g.Tail + "\n")
	st, _ = ScanTranscripts(ctx, d)
	same("scan2", map[string]int{"files": st.Files, "scanned": st.Scanned}, g.Scan2)
	same("afterSecond", rows(), g.AfterSec)

	n, err := SyncRunCosts(ctx, d)
	if err != nil || n != g.Priced {
		t.Fatal(n, err)
	}
	var runCosts []map[string]any
	rs, _ := d.Query(`SELECT id, cost_usd FROM agent_run ORDER BY id`)
	for rs.Next() {
		var id int64
		var c *float64
		_ = rs.Scan(&id, &c)
		runCosts = append(runCosts, map[string]any{"id": id, "cost_usd": c})
	}
	rs.Close()
	same("runCosts", runCosts, g.RunCosts)

	rep := (&Service{DB: d}).Report(ctx, "all")
	j, _ := json.Marshal(rep)
	var m map[string]any
	_ = json.Unmarshal([]byte(unsub(string(j))), &m)
	delete(m, "window")
	same("report", m, g.Report)
	if got := GeminiSpendSince(ctx, d, 0); got != g.Gemini {
		t.Errorf("gemini %v want %v", got, g.Gemini)
	}
}

func TestWindowSpansEveryDay(t *testing.T) {
	now := time.Date(2026, 3, 10, 15, 0, 0, 0, time.Local)
	if got := windowStart("7d", now); got != "2026-03-04" {
		t.Fatal(got)
	}
	if got := daySpan("2026-02-27", "2026-03-02"); strings.Join(got, ",") != "2026-02-27,2026-02-28,2026-03-01,2026-03-02" {
		t.Fatal(got)
	}
}
