package costs

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/manager"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

var roleLabels = map[string]string{
	"keeper": "Keeper", "meeting": "Meeting copilot", "pr_review": "PR reviewer",
	"slack_reply": "Slack reply", "email_reply": "Email reply",
}

var kindLabels = map[string]string{
	"session": "Task agents", "service": "Service agents", "aux": "Extra panes", "manager": "Manager",
	"oneshot": "One-shots", "local": "Your own sessions", "other": "Unattributed",
}

// Totals is CostTotals.
type Totals struct {
	Tokens
	CostUSD        float64 `json:"cost_usd"`
	UnpricedTokens float64 `json:"unpriced_tokens"`
}

func (t *Totals) fold(model string, tk Tokens) {
	t.add(tk)
	t.CostUSD += CostOf(model, tk)
	if !IsPriced(model) {
		t.UnpricedTokens += tk.Input + tk.CacheWrite5m + tk.CacheWrite1h + tk.CacheRead + tk.Output
	}
}

var windowDays = map[string]int{"today": 1, "7d": 7, "30d": 30, "all": 0}

func dayKey(t time.Time) string { return t.Format("2006-01-02") }

// dayStart is local midnight of a YYYY-MM-DD.
func dayStart(day string) time.Time {
	t, err := time.ParseInLocation("2006-01-02", day, time.Local)
	if err != nil {
		return time.Time{}
	}
	return t
}

func windowStart(id string, now time.Time) string {
	days := windowDays[id]
	if days == 0 {
		return ""
	}
	return dayKey(time.Date(now.Year(), now.Month(), now.Day()-(days-1), 0, 0, 0, 0, time.Local))
}

func daySpan(from, to string) []string {
	var out []string
	for d := dayStart(from); dayKey(d) <= to; d = time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, time.Local) {
		out = append(out, dayKey(d))
	}
	return out
}

// ── attribution ─────────────────────────────────────────────────────────

type owner struct {
	kind   string
	taskID *int64
	label  string
}

type pathName struct{ path, name string }

type ownerIndex struct {
	bySession    map[string]owner
	byCwd        map[string]owner
	byTaskKey    map[string]int64
	repoPaths    []pathName // insertion order: the first containing repo wins in ownerOf
	worktreeRepo map[string]string
	managerCwd   string
	worktrees    string
}

func buildOwnerIndex(ctx context.Context, db *sql.DB) ownerIndex {
	idx := ownerIndex{bySession: map[string]owner{}, byCwd: map[string]owner{}, byTaskKey: map[string]int64{},
		worktreeRepo: map[string]string{}, managerCwd: manager.Cwd(), worktrees: paths.Worktrees()}
	each := func(q string, fn func(*sql.Rows)) {
		rows, err := db.QueryContext(ctx, q)
		if err != nil {
			return
		}
		defer rows.Close()
		for rows.Next() {
			fn(rows)
		}
	}
	each(`SELECT claude_session_id, task_id, role FROM agent_run WHERE claude_session_id IS NOT NULL`, func(r *sql.Rows) {
		var sid string
		var task int64
		var role *string
		if r.Scan(&sid, &task, &role) == nil {
			o := owner{kind: "session", taskID: &task, label: "agent"}
			if role != nil {
				o.label = *role
				if runs.IsStandingRole(*role) {
					o.kind = "service"
				}
			}
			idx.bySession[sid] = o
		}
	})
	each(`SELECT claude_session_id, task_id, label FROM aux_session WHERE claude_session_id IS NOT NULL`, func(r *sql.Rows) {
		var sid, label string
		var task int64
		if r.Scan(&sid, &task, &label) == nil {
			idx.bySession[sid] = owner{kind: "aux", taskID: &task, label: label}
		}
	})
	each(`SELECT claude_session_id, task_id FROM manager_run WHERE claude_session_id IS NOT NULL`, func(r *sql.Rows) {
		var sid string
		var task *int64
		if r.Scan(&sid, &task) == nil {
			idx.bySession[sid] = owner{kind: "manager", taskID: task, label: "Manager"}
		}
	})
	each(`SELECT w.task_id, w.worktree_path, r.name FROM workspace w JOIN repo r ON r.id = w.repo_id
        WHERE w.worktree_path IS NOT NULL`, func(r *sql.Rows) {
		var task int64
		var path, repo string
		if r.Scan(&task, &path, &repo) == nil {
			idx.byCwd[path] = owner{kind: "session", taskID: &task, label: "agent"}
			idx.worktreeRepo[path] = repo
		}
	})
	each(`SELECT id, jira_key FROM task`, func(r *sql.Rows) {
		var id int64
		var key string
		if r.Scan(&id, &key) == nil {
			idx.byTaskKey[key] = id
		}
	})
	each(`SELECT name, path FROM repo`, func(r *sql.Rows) {
		var p pathName
		if r.Scan(&p.name, &p.path) == nil {
			for i, x := range idx.repoPaths { // a Map.set on a repeated key keeps its first slot
				if x.path == p.path {
					idx.repoPaths[i].name = p.name
					return
				}
			}
			idx.repoPaths = append(idx.repoPaths, p)
		}
	})
	return idx
}

// rel is path.relative for absolute paths; ok=false when it cannot be computed.
func rel(base, target string) (string, bool) {
	r, err := filepath.Rel(base, target)
	if err != nil {
		return "", false
	}
	if r == "." {
		r = ""
	}
	return r, true
}

// within: child is parent, or inside it.
func within(parent, child string) bool {
	r, ok := rel(parent, child)
	return ok && (r == "" || !strings.HasPrefix(r, ".."))
}

func (idx ownerIndex) ownerOf(sid string, cwd *string) owner {
	if o, ok := idx.bySession[sid]; ok {
		return o
	}
	if cwd == nil || *cwd == "" {
		return owner{kind: "other", label: "unknown"}
	}
	c := *cwd
	if o, ok := idx.byCwd[c]; ok {
		return o
	}
	if c == idx.managerCwd {
		return owner{kind: "manager", label: "Manager"}
	}
	if r, ok := rel(idx.worktrees, c); ok && r != "" && !strings.HasPrefix(r, "..") {
		if id, ok := idx.byTaskKey[strings.Split(r, string(filepath.Separator))[0]]; ok && id != 0 {
			return owner{kind: "session", taskID: &id, label: "agent"}
		}
	}
	for _, p := range idx.repoPaths {
		if within(p.path, c) {
			return owner{kind: "local", label: p.name}
		}
	}
	return owner{kind: "other", label: c}
}

// repoOf is which codebase a session's spend belongs to; an unplaceable cwd is returned AS the path.
func (idx ownerIndex) repoOf(cwd *string) string {
	if cwd == nil || *cwd == "" {
		return "(unknown)"
	}
	c := *cwd
	if r, ok := idx.worktreeRepo[c]; ok {
		return r
	}
	if within(idx.worktrees, c) {
		r, _ := rel(idx.worktrees, c)
		if parts := strings.Split(r, string(filepath.Separator)); len(parts) > 1 && parts[1] != "" {
			return parts[1]
		}
	}
	if c == idx.managerCwd {
		return "(manager pool)"
	}
	best, bestName := "", ""
	for _, p := range idx.repoPaths {
		if within(p.path, c) && len(p.path) > len(best) {
			best, bestName = p.path, p.name
		}
	}
	if bestName != "" {
		return bestName
	}
	return c
}

// ── the report ──────────────────────────────────────────────────────────

type slice struct {
	kind    string
	taskID  *int64
	model   string
	day     string
	tokens  Tokens
	agentID string // one-shots only
	role    string // service slices only
	repo    string
}

// KindBucket is costKindBucketSchema.
type KindBucket struct {
	Kind   string  `json:"kind"`
	Label  string  `json:"label"`
	Totals *Totals `json:"totals"`
}

// Bucket is costBucketSchema.
type Bucket struct {
	ID     string  `json:"id"`
	Label  string  `json:"label"`
	Totals *Totals `json:"totals"`
}

type repoBucket struct {
	Bucket
	Path bool `json:"path"`
}

type modelBucket struct {
	Bucket
	Priced bool `json:"priced"`
}

type agentBucket struct {
	Bucket
	Calls int64 `json:"calls"`
}

type taskRow struct {
	TaskID   int64        `json:"task_id"`
	Key      string       `json:"key"`
	Title    string       `json:"title"`
	ColumnID string       `json:"column_id"`
	Totals   *Totals      `json:"totals"`
	ByKind   []KindBucket `json:"by_kind"`
}

type dayRow struct {
	Day          int64   `json:"day"`
	CostUSD      float64 `json:"cost_usd"`
	InputTokens  float64 `json:"input_tokens"`
	OutputTokens float64 `json:"output_tokens"`
}

// Report is costsSchema.
type Report struct {
	Window struct {
		ID    string `json:"id"`
		Start *int64 `json:"start"`
		End   int64  `json:"end"`
	} `json:"window"`
	Basis           string        `json:"basis"`
	SessionsScanned int64         `json:"sessions_scanned"`
	Totals          *Totals       `json:"totals"`
	CostMix         Mix           `json:"cost_mix"`
	ByKind          []KindBucket  `json:"by_kind"`
	ByRepo          []repoBucket  `json:"by_repo"`
	ByModel         []modelBucket `json:"by_model"`
	ByService       []Bucket      `json:"by_service"`
	ByTask          []taskRow     `json:"by_task"`
	ByDay           []dayRow      `json:"by_day"`
	ByAgent         []agentBucket `json:"by_agent"`
}

// grouped is groupBy: totals per key, keys in first-seen order (JS Map order — the sort's tie order).
type grouped[K comparable] struct {
	keys []K
	m    map[K]*Totals
}

func groupBy[K comparable](ss []slice, key func(slice) (K, bool)) grouped[K] {
	g := grouped[K]{m: map[K]*Totals{}}
	for _, s := range ss {
		k, ok := key(s)
		if !ok {
			continue
		}
		t, seen := g.m[k]
		if !seen {
			t = &Totals{}
			g.m[k] = t
			g.keys = append(g.keys, k)
		}
		t.fold(s.model, s.tokens)
	}
	return g
}

func byCost[T any](xs []T, totals func(T) *Totals) {
	sort.SliceStable(xs, func(i, j int) bool { return totals(xs[i]).CostUSD > totals(xs[j]).CostUSD })
}

func (s *Service) sessionSlices(ctx context.Context, window string, idx ownerIndex) ([]slice, int64) {
	rows, err := s.DB.QueryContext(ctx, `SELECT claude_session_id, cwd, by_day FROM session_cost`)
	if err != nil {
		return nil, 0
	}
	defer rows.Close()
	var out []slice
	var n int64
	for rows.Next() {
		var sid, byDay string
		var cwd *string
		if rows.Scan(&sid, &cwd, &byDay) != nil {
			continue
		}
		n++
		o := idx.ownerOf(sid, cwd)
		repo := idx.repoOf(cwd)
		for _, d := range ParseByDay(byDay).days {
			if window != "" && d.day < window {
				continue
			}
			for _, m := range d.models {
				sl := slice{kind: o.kind, taskID: o.taskID, model: m.model, day: d.day, tokens: *m.t, repo: repo}
				if o.kind == "service" {
					sl.role = o.label
				}
				out = append(out, sl)
			}
		}
	}
	return out, n
}

type agentCalls struct {
	keys []string
	n    map[string]int64
}

func (s *Service) oneshotSlices(ctx context.Context, window string) ([]slice, agentCalls) {
	calls := agentCalls{n: map[string]int64{}}
	rows, err := s.DB.QueryContext(ctx, `SELECT agent_id, task_id, started_at, model,
              input_tokens, cache_write_tokens, cache_read_tokens, output_tokens FROM oneshot_run`)
	if err != nil {
		return nil, calls
	}
	defer rows.Close()
	var out []slice
	for rows.Next() {
		var agent string
		var task *int64
		var started int64
		var model *string
		var in, cw, crd, outT *float64
		if rows.Scan(&agent, &task, &started, &model, &in, &cw, &crd, &outT) != nil {
			continue
		}
		day := dayKey(time.Unix(started, 0))
		if window != "" && day < window {
			continue
		}
		if _, ok := calls.n[agent]; !ok {
			calls.keys = append(calls.keys, agent)
		}
		calls.n[agent]++
		if deref(in)+deref(outT) <= 0 {
			continue // a cache hit, a failure, or a provider that reported no usage: counted, not billed
		}
		m := "unknown"
		if model != nil {
			m = *model
		}
		out = append(out, slice{kind: "oneshot", taskID: task, model: m, day: day, agentID: agent, repo: "(headless)",
			tokens: Tokens{Input: deref(in), CacheWrite5m: deref(cw), CacheRead: deref(crd), Output: deref(outT), Turns: 1}})
	}
	return out, calls
}

func deref(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// Service is the Costs report and the scan over one database.
type Service struct {
	DB       *sql.DB
	Settings func() settings.Settings

	mu       sync.Mutex
	lastScan time.Time
}

// Report is costReport(window).
func (s *Service) Report(ctx context.Context, windowID string) Report {
	now := time.Now()
	start := windowStart(windowID, now)
	idx := buildOwnerIndex(ctx, s.DB)
	var sessions []slice
	var scanned int64
	if s.Settings == nil || s.Settings().ExtensionEnabled("claude") {
		sessions, scanned = s.sessionSlices(ctx, start, idx)
	}
	oneshots, calls := s.oneshotSlices(ctx, start)
	all := append(sessions, oneshots...)

	r := Report{Basis: "anthropic_list_price", SessionsScanned: scanned, Totals: &Totals{}}
	r.Window.ID, r.Window.End = windowID, now.UnixMilli()
	if start != "" {
		ms := dayStart(start).UnixMilli()
		r.Window.Start = &ms
	}
	for _, sl := range all {
		r.Totals.fold(sl.model, sl.tokens)
	}

	kinds := groupBy(all, func(sl slice) (string, bool) { return sl.kind, true })
	r.ByKind = []KindBucket{}
	for _, k := range kinds.keys {
		r.ByKind = append(r.ByKind, KindBucket{k, kindLabels[k], kinds.m[k]})
	}
	byCost(r.ByKind, func(b KindBucket) *Totals { return b.Totals })

	repos := groupBy(all, func(sl slice) (string, bool) { return sl.repo, true })
	r.ByRepo = []repoBucket{}
	for _, k := range repos.keys {
		r.ByRepo = append(r.ByRepo, repoBucket{Bucket{k, k, repos.m[k]}, strings.HasPrefix(k, "/") || strings.HasPrefix(k, "~")})
	}
	byCost(r.ByRepo, func(b repoBucket) *Totals { return b.Totals })

	models := groupBy(all, func(sl slice) (string, bool) { return sl.model, true })
	r.ByModel = []modelBucket{}
	for _, k := range models.keys {
		t := models.m[k]
		m := costMix(k, t.Tokens)
		r.CostMix.Input += m.Input
		r.CostMix.CacheWrite += m.CacheWrite
		r.CostMix.CacheRead += m.CacheRead
		r.CostMix.Output += m.Output
		r.ByModel = append(r.ByModel, modelBucket{Bucket{k, k, t}, IsPriced(k)})
	}
	byCost(r.ByModel, func(b modelBucket) *Totals { return b.Totals })

	services := groupBy(all, func(sl slice) (string, bool) { return sl.role, sl.role != "" })
	r.ByService = []Bucket{}
	for _, k := range services.keys {
		label, ok := roleLabels[k]
		if !ok {
			label = k
		}
		r.ByService = append(r.ByService, Bucket{k, label, services.m[k]})
	}
	byCost(r.ByService, func(b Bucket) *Totals { return b.Totals })

	agents := groupBy(all, func(sl slice) (string, bool) { return sl.agentID, sl.agentID != "" })
	ids := append([]string{}, agents.keys...)
	for _, k := range calls.keys {
		if _, ok := agents.m[k]; !ok {
			ids = append(ids, k)
		}
	}
	r.ByAgent = []agentBucket{}
	for _, k := range ids {
		t := agents.m[k]
		if t == nil {
			t = &Totals{}
		}
		r.ByAgent = append(r.ByAgent, agentBucket{Bucket{k, k, t}, calls.n[k]})
	}
	sort.SliceStable(r.ByAgent, func(i, j int) bool {
		a, b := r.ByAgent[i], r.ByAgent[j]
		if a.Totals.CostUSD != b.Totals.CostUSD {
			return a.Totals.CostUSD > b.Totals.CostUSD
		}
		return a.Calls > b.Calls
	})

	// EVERY day in the window, not only the days something billed.
	days := groupBy(all, func(sl slice) (string, bool) { return sl.day, true })
	var dated []string
	for _, k := range days.keys {
		if k != "unknown" {
			dated = append(dated, k)
		}
	}
	sort.Strings(dated)
	r.ByDay = []dayRow{}
	if len(dated) > 0 {
		last, today := dated[len(dated)-1], dayKey(now)
		from, to := start, today
		if from == "" {
			from = dated[0]
		}
		if last > today {
			to = last
		}
		for _, d := range daySpan(from, to) {
			t := days.m[d]
			if t == nil {
				t = &Totals{}
			}
			r.ByDay = append(r.ByDay, dayRow{dayStart(d).UnixMilli(), t.CostUSD, t.Input + t.CacheWrite5m + t.CacheWrite1h + t.CacheRead, t.Output})
		}
	}

	r.ByTask = s.byTask(ctx, all)
	return r
}

func (s *Service) byTask(ctx context.Context, all []slice) []taskRow {
	perTask := groupBy(all, func(sl slice) (int64, bool) {
		if sl.taskID == nil {
			return 0, false
		}
		return *sl.taskID, true
	})
	type tk struct {
		id   int64
		kind string
	}
	perKind := groupBy(all, func(sl slice) (tk, bool) {
		if sl.taskID == nil {
			return tk{}, false
		}
		return tk{*sl.taskID, sl.kind}, true
	})
	type meta struct{ key, title, column string }
	metas := map[int64]meta{}
	if len(perTask.keys) > 0 {
		q := `SELECT id, jira_key, title, column_id FROM task WHERE id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(perTask.keys)), ",") + `)`
		args := make([]any, len(perTask.keys))
		for i, k := range perTask.keys {
			args[i] = k
		}
		if rows, err := s.DB.QueryContext(ctx, q, args...); err == nil {
			for rows.Next() {
				var id int64
				var m meta
				if rows.Scan(&id, &m.key, &m.title, &m.column) == nil {
					metas[id] = m
				}
			}
			rows.Close()
		}
	}
	out := []taskRow{}
	for _, id := range perTask.keys {
		m, ok := metas[id]
		if !ok {
			m = meta{key: fmt.Sprintf("#%d", id), title: "(deleted task)"}
		}
		row := taskRow{TaskID: id, Key: m.key, Title: m.title, ColumnID: m.column, Totals: perTask.m[id], ByKind: []KindBucket{}}
		for _, k := range perKind.keys {
			if k.id == id {
				row.ByKind = append(row.ByKind, KindBucket{k.kind, kindLabels[k.kind], perKind.m[k]})
			}
		}
		byCost(row.ByKind, func(b KindBucket) *Totals { return b.Totals })
		out = append(out, row)
	}
	byCost(out, func(r taskRow) *Totals { return r.Totals })
	return out
}

// SyncRunCosts is syncRunCosts: stamp each run's LIFETIME cost onto agent_run.cost_usd, writing only
// a row whose figure moved. Returns how many runs were priced.
func SyncRunCosts(ctx context.Context, db *sql.DB) (int, error) {
	rows, err := db.QueryContext(ctx, `SELECT r.id, c.by_day FROM agent_run r JOIN session_cost c ON c.claude_session_id = r.claude_session_id`)
	if err != nil {
		return 0, err
	}
	type priced struct {
		id   int64
		cost float64
	}
	var list []priced
	for rows.Next() {
		var p priced
		var byDay string
		if rows.Scan(&p.id, &byDay) != nil {
			continue
		}
		for _, d := range ParseByDay(byDay).days {
			for _, m := range d.models {
				p.cost += CostOf(m.model, *m.t)
			}
		}
		list = append(list, p)
	}
	rows.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, p := range list {
		if _, err := tx.ExecContext(ctx, `UPDATE agent_run SET cost_usd = ? WHERE id = ? AND cost_usd IS NOT ?`, p.cost, p.id, p.cost); err != nil {
			return 0, err
		}
	}
	return len(list), tx.Commit()
}

// GeminiSpendSince is geminiSpendSince: list-price USD of the one-shot calls since fromMs whose model
// resolves to a gemini rate — the part of the AI Studio gauge Google has not reported yet.
func GeminiSpendSince(ctx context.Context, db *sql.DB, fromMs int64) float64 {
	rows, err := db.QueryContext(ctx, `SELECT model, input_tokens, cache_write_tokens, cache_read_tokens, output_tokens
         FROM oneshot_run WHERE started_at >= ?`, floorDiv(fromMs, 1000))
	if err != nil {
		return 0
	}
	defer rows.Close()
	usd := 0.0
	for rows.Next() {
		var model *string
		var in, cw, crd, out *float64
		if rows.Scan(&model, &in, &cw, &crd, &out) != nil || model == nil || *model == "" || !strings.HasPrefix(RateKey(*model), "gemini-") {
			continue
		}
		usd += CostOf(*model, Tokens{Input: deref(in), CacheWrite5m: deref(cw), CacheRead: deref(crd), Output: deref(out)})
	}
	return usd
}

// Scan is the cron body and the route's refresh: scan, then price the runs.
func (s *Service) Scan(ctx context.Context) (ScanStats, int, error) {
	st, err := ScanTranscripts(ctx, s.DB)
	if err != nil {
		return st, 0, err
	}
	n, err := SyncRunCosts(ctx, s.DB)
	return st, n, err
}

// CronRun is builtin:cost-scan.
func (s *Service) CronRun(ctx context.Context, logf func(string)) error {
	st, n, err := s.Scan(ctx)
	if err != nil {
		return err
	}
	logf(fmt.Sprintf("files=%d rescanned=%d bytes=%d ms=%d runs_priced=%d", st.Files, st.Scanned, st.Bytes, st.Ms, n))
	return nil
}

const staleScan = 60 * time.Second

// Register mounts GET /api/v2/costs?window=&refresh=. window ∈ today|7d|30d|all, anything else 7d. With
// the claude harness on, ?refresh=1 or a scan older than 60 s rescans first; a scan failure serves what
// the last pass stored.
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("GET /api/v2/costs", api.Handle(func(r *http.Request) (any, error) {
		q := r.URL.Query()
		window := q.Get("window")
		if _, ok := windowDays[window]; !ok {
			window = "7d"
		}
		if s.Settings == nil || s.Settings().ExtensionEnabled("claude") {
			s.mu.Lock()
			due := q.Get("refresh") == "1" || time.Since(s.lastScan) > staleScan
			if due {
				s.lastScan = time.Now()
			}
			s.mu.Unlock()
			if due {
				if _, _, err := s.Scan(r.Context()); err != nil {
					log.Printf("[costs] scan: %v", err)
				}
			}
		}
		return s.Report(r.Context(), window), nil
	}))
}
