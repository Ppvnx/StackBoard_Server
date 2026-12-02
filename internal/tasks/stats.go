package tasks

import (
	"container/list"
	"context"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/columns"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
)

// ── the stats cache: 8 s TTL, 32-entry LRU keyed by the lower-cased "me" email ──

const (
	statsTTL    = 8 * time.Second
	statsLRUMax = 32
)

type statsEntry struct {
	key  string
	at   time.Time
	data *Stats
}

type statsCache struct {
	mu  sync.Mutex
	lru *list.List
	idx map[string]*list.Element
}

func (c *statsCache) clear() {
	c.mu.Lock()
	c.lru, c.idx = nil, nil
	c.mu.Unlock()
}

func (c *statsCache) get(key string) *Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	el := c.idx[key]
	if el == nil {
		return nil
	}
	e := el.Value.(*statsEntry)
	if time.Since(e.at) >= statsTTL {
		return nil
	}
	c.lru.MoveToBack(el)
	return e.data
}

func (c *statsCache) set(key string, data *Stats) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lru == nil {
		c.lru, c.idx = list.New(), map[string]*list.Element{}
	}
	if el := c.idx[key]; el != nil {
		c.lru.Remove(el)
	}
	c.idx[key] = c.lru.PushBack(&statsEntry{key, time.Now(), data})
	for c.lru.Len() > statsLRUMax {
		front := c.lru.Front()
		delete(c.idx, front.Value.(*statsEntry).key)
		c.lru.Remove(front)
	}
}

// ── the stats resource (statsSchema) ──────────────────────────────────────

type WindowStats struct {
	Done               int64  `json:"done"`
	PRs                int64  `json:"prs"`
	PRsMerged          int64  `json:"prs_merged"`
	Workflows          int64  `json:"workflows"`
	JudgeVerdicts      int64  `json:"judge_verdicts"`
	AgentRuntimeMs     int64  `json:"agent_runtime_ms"`
	AgentRuns          int64  `json:"agent_runs"`
	UserPrompts        int64  `json:"user_prompts"`
	InjectedPrompts    int64  `json:"injected_prompts"`
	MedianTimeToDoneMs *int64 `json:"median_time_to_done_ms"`
}

type windows struct {
	Today WindowStats `json:"today"`
	Week  WindowStats `json:"7d"`
	Month WindowStats `json:"30d"`
}

type dayCount struct {
	Day   int64 `json:"day"`
	Count int64 `json:"count"`
}

type dayValue struct {
	Day   int64  `json:"day"`
	Value *int64 `json:"value"`
}

type daily struct {
	Done               []dayCount `json:"done"`
	PRs                []dayCount `json:"prs"`
	PRsMerged          []dayCount `json:"prs_merged"`
	Workflows          []dayCount `json:"workflows"`
	AgentRuns          []dayCount `json:"agent_runs"`
	AgentRuntimeMs     []dayCount `json:"agent_runtime_ms"`
	UserPrompts        []dayCount `json:"user_prompts"`
	InjectedPrompts    []dayCount `json:"injected_prompts"`
	MedianTimeToDoneMs []dayValue `json:"median_time_to_done_ms"`
}

type columnCount struct {
	ColumnID string `json:"column_id"`
	Count    int64  `json:"count"`
}

type repoStat struct {
	Repo             string `json:"repo"`
	Active           int64  `json:"active"`
	Completed7d      int64  `json:"completed_7d"`
	PRsAllTime       int64  `json:"prs_all_time"`
	PRsMergedAllTime int64  `json:"prs_merged_all_time"`
}

// Stats is GET /api/v2/stats, already in wire units (spans and day keys in ms).
type Stats struct {
	ActiveSessions   int64         `json:"active_sessions"`
	TasksTotal       int64         `json:"tasks_total"`
	TasksDoneAllTime int64         `json:"tasks_done_all_time"`
	Windows          windows       `json:"windows"`
	Previous         windows       `json:"previous"`
	Daily            daily         `json:"daily"`
	ByColumn         []columnCount `json:"by_column"`
	ByRepo           []repoStat    `json:"by_repo"`
	DoneByDay14      []dayCount    `json:"done_by_day_14"`
}

var prRepoRe = regexp.MustCompile(`(?i)github\.com/([^/]+)/([^/]+)/pull/\d+`)
var ghRemoteRe = regexp.MustCompile(`(?i)github\.com[:/]([^/]+)/([^/]+)`)

// OwnerRepoFromRemote is lib/repos.ts ownerRepoFromRemote: "owner/repo" lower-cased, "" when the
// remote is not GitHub.
func OwnerRepoFromRemote(remote string) string {
	m := ghRemoteRe.FindStringSubmatch(strings.TrimSuffix(remote, ".git"))
	if m == nil {
		return ""
	}
	return strings.ToLower(m[1] + "/" + m[2])
}

// GetStats is getStats(meEmail): the board's numbers, scoped to tasks assigned to `me` when set,
// computed in one read transaction and cached (8 s, invalidated by every task write).
func (s *Service) GetStats(ctx context.Context, meEmail string) (*Stats, error) {
	key := strings.ToLower(meEmail)
	if st := s.stats.get(key); st != nil {
		return st, nil
	}
	if err := db.EnsureConcurrencySample(ctx, s.DB); err != nil {
		return nil, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	st, err := s.computeStats(ctx, tx, key)
	if err != nil {
		return nil, err
	}
	s.stats.set(key, st)
	return st, nil
}

func (s *Service) computeStats(ctx context.Context, q db.Querier, me string) (*Stats, error) {
	var firstErr error
	count := func(query string, args ...any) int64 {
		var n int64
		if err := q.QueryRowContext(ctx, query, args...).Scan(&n); err != nil && firstErr == nil {
			firstErr = err
		}
		return n
	}
	clock := time.Now().Unix()
	now := clock + 1
	const notEpic = `(LOWER(COALESCE(jira_issue_type, '')) != 'epic')`
	mine, mineArgs := `1=1`, []any{}
	joinT, mineT := ``, ``
	if me != "" {
		mine, mineArgs = `LOWER(COALESCE(jira_assignee_email, '')) = ?`, []any{me}
		joinT = `JOIN task t ON t.id = x.task_id`
		mineT = `AND LOWER(COALESCE(t.jira_issue_type, '')) != 'epic' AND LOWER(COALESCE(t.jira_assignee_email, '')) = ?`
	}
	taskWhere := notEpic + ` AND ` + mine
	done := `done_at >= ? AND done_at < ? AND column_id != 'obsolete' AND ` + taskWhere
	perTask := func(from, at string) string {
		return `SELECT COUNT(*) FROM ` + from + ` ` + joinT + ` WHERE ` + at + ` >= ? AND ` + at + ` < ? ` + mineT
	}
	qDone := `SELECT COUNT(*) FROM task WHERE ` + done
	qPRs := perTask("task_pr x", "x.created_at")
	qMerged := perTask("task_pr x JOIN pr_snapshot s ON s.url = x.url AND s.merged_at IS NOT NULL", "unixepoch(s.merged_at)")
	qWorkflows := perTask("task_workflow_run x", "x.created_at")
	qPrompts := perTask("user_prompt x", "x.created_at")
	qInjected := perTask("injected_prompt x", "x.created_at")
	qVerdicts := `SELECT COUNT(*) FROM task WHERE judge_last_at >= ? AND judge_last_at < ? AND ` + mine
	qRuns := `SELECT COUNT(*) FROM agent_run WHERE started_at >= ? AND started_at < ?`
	qMedianN := `SELECT COUNT(*) FROM task WHERE ` + done + ` AND first_in_progress_at IS NOT NULL`
	qMedianAt := `SELECT done_at - first_in_progress_at AS s FROM task WHERE ` + done +
		` AND first_in_progress_at IS NOT NULL ORDER BY s ASC LIMIT 1 OFFSET ?`

	aggregate := func(start, end int64) WindowStats {
		args := append([]any{start, end}, mineArgs...)
		w := WindowStats{
			Done: count(qDone, args...), PRs: count(qPRs, args...), PRsMerged: count(qMerged, args...),
			Workflows: count(qWorkflows, args...), JudgeVerdicts: count(qVerdicts, args...),
			AgentRuns: count(qRuns, start, end), UserPrompts: count(qPrompts, args...),
			InjectedPrompts: count(qInjected, args...),
		}
		secs, err := workingSecondsBetween(ctx, q, start, min(end, clock))
		if err != nil && firstErr == nil {
			firstErr = err
		}
		w.AgentRuntimeMs = int64(math.Round(secs * 1000))
		if eligible := count(qMedianN, args...); eligible > 0 {
			median := count(qMedianAt, append(args, (eligible-1)/2)...)
			v := max(0, median) * 1000
			w.MedianTimeToDoneMs = &v
		}
		return w
	}

	st := &Stats{}
	st.ActiveSessions = int64(len(s.liveRunIDs()))
	st.TasksTotal = count(`SELECT COUNT(*) FROM task WHERE archived = 0 AND `+taskWhere, mineArgs...)
	st.TasksDoneAllTime = count(`SELECT COUNT(*) FROM task WHERE done_at IS NOT NULL AND column_id != 'obsolete' AND `+taskWhere, mineArgs...)

	midnight := func(daysAgo int) time.Time {
		n := time.Now()
		return time.Date(n.Year(), n.Month(), n.Day()-daysAgo, 0, 0, 0, 0, time.Local)
	}
	dayStart := func(daysAgo int) int64 { return midnight(daysAgo).Unix() }
	today, week := dayStart(0), dayStart(6)
	st.Windows = windows{aggregate(today, now), aggregate(week, now), aggregate(dayStart(29), now)}
	st.Previous = windows{aggregate(dayStart(1), today), aggregate(dayStart(13), week), aggregate(dayStart(59), dayStart(29))}

	colRows, err := q.QueryContext(ctx, `SELECT column_id, COUNT(*) FROM task WHERE archived = 0 AND `+taskWhere+` GROUP BY column_id`, mineArgs...)
	if err != nil {
		return nil, err
	}
	byCol := map[string]int64{}
	for colRows.Next() {
		var c string
		var n int64
		if err := colRows.Scan(&c, &n); err != nil {
			colRows.Close()
			return nil, err
		}
		byCol[c] = n
	}
	colRows.Close()
	for _, id := range columns.IDs {
		st.ByColumn = append(st.ByColumn, columnCount{id, byCol[id]})
	}

	repos := map[string]*repoStat{}
	stat := func(name string) *repoStat {
		if repos[name] == nil {
			repos[name] = &repoStat{Repo: name}
		}
		return repos[name]
	}
	if live := s.liveRunIDs(); len(live) > 0 {
		args := make([]any, len(live))
		for i, id := range live {
			args[i] = id
		}
		rows, err := q.QueryContext(ctx, `SELECT r.name FROM workspace w JOIN repo r ON r.id = w.repo_id
          WHERE w.is_primary = 1 AND w.task_id IN (SELECT DISTINCT task_id FROM agent_run WHERE id IN (?`+strings.Repeat(",?", len(live)-1)+`))`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return nil, err
			}
			stat(name).Active++
		}
		rows.Close()
	}
	mineRepo := ""
	if me != "" {
		mineRepo = "AND LOWER(COALESCE(t.jira_assignee_email, '')) = ?"
	}
	rows, err := q.QueryContext(ctx, `SELECT r.name, COUNT(DISTINCT t.id) FROM task t
         JOIN workspace w ON w.task_id = t.id AND w.is_primary = 1
         JOIN repo r ON r.id = w.repo_id
        WHERE t.done_at >= ? AND LOWER(COALESCE(t.jira_issue_type, '')) != 'epic' `+mineRepo+`
        GROUP BY r.name`, append([]any{week}, mineArgs...)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name string
		var n int64
		if err := rows.Scan(&name, &n); err != nil {
			rows.Close()
			return nil, err
		}
		stat(name).Completed7d = n
	}
	rows.Close()
	bySlug := map[string]string{}
	rrows, err := q.QueryContext(ctx, `SELECT name, remote_url FROM repo ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	for rrows.Next() {
		var name string
		var remote *string
		if err := rrows.Scan(&name, &remote); err != nil {
			rrows.Close()
			return nil, err
		}
		if remote != nil {
			if slug := OwnerRepoFromRemote(*remote); slug != "" {
				bySlug[slug] = name
			}
		}
	}
	rrows.Close()
	prows, err := q.QueryContext(ctx, `SELECT p.url, CASE WHEN s.merged_at IS NOT NULL THEN 1 ELSE 0 END
         FROM task_pr p JOIN task t ON t.id = p.task_id
         LEFT JOIN pr_snapshot s ON s.url = p.url
        WHERE LOWER(COALESCE(t.jira_issue_type, '')) != 'epic' `+mineRepo, mineArgs...)
	if err != nil {
		return nil, err
	}
	for prows.Next() {
		var url string
		var merged int64
		if err := prows.Scan(&url, &merged); err != nil {
			prows.Close()
			return nil, err
		}
		name := url
		if m := prRepoRe.FindStringSubmatch(url); m != nil {
			name = m[2]
			if n, ok := bySlug[strings.ToLower(m[1]+"/"+m[2])]; ok {
				name = n
			}
		}
		r := stat(name)
		r.PRsAllTime++
		r.PRsMergedAllTime += merged
	}
	prows.Close()
	st.ByRepo = []repoStat{}
	for _, r := range repos {
		st.ByRepo = append(st.ByRepo, *r)
	}
	sort.Slice(st.ByRepo, func(i, j int) bool {
		a, b := st.ByRepo[i], st.ByRepo[j]
		if a.Active != b.Active {
			return a.Active > b.Active
		}
		if a.Completed7d != b.Completed7d {
			return a.Completed7d > b.Completed7d
		}
		if a.PRsAllTime != b.PRsAllTime {
			return a.PRsAllTime > b.PRsAllTime
		}
		// ponytail: localeCompare approximated as case-folded, then byte order.
		if la, lb := strings.ToLower(a.Repo), strings.ToLower(b.Repo); la != lb {
			return la < lb
		}
		return a.Repo < b.Repo
	})

	for i := 29; i >= 0; i-- {
		day := midnight(i).UnixMilli()
		w := aggregate(dayStart(i), dayStart(i-1))
		d := &st.Daily
		d.Done = append(d.Done, dayCount{day, w.Done})
		d.PRs = append(d.PRs, dayCount{day, w.PRs})
		d.PRsMerged = append(d.PRsMerged, dayCount{day, w.PRsMerged})
		d.Workflows = append(d.Workflows, dayCount{day, w.Workflows})
		d.AgentRuns = append(d.AgentRuns, dayCount{day, w.AgentRuns})
		d.AgentRuntimeMs = append(d.AgentRuntimeMs, dayCount{day, w.AgentRuntimeMs})
		d.UserPrompts = append(d.UserPrompts, dayCount{day, w.UserPrompts})
		d.InjectedPrompts = append(d.InjectedPrompts, dayCount{day, w.InjectedPrompts})
		d.MedianTimeToDoneMs = append(d.MedianTimeToDoneMs, dayValue{day, w.MedianTimeToDoneMs})
	}
	st.DoneByDay14 = st.Daily.Done[len(st.Daily.Done)-14:]
	return st, firstErr
}

func (s *Service) liveRunIDs() []int64 {
	if s.Sessions == nil {
		return nil
	}
	return s.Sessions.LiveRunIDs()
}

// ── concurrency (lib/concurrency.ts) ──────────────────────────────────────

const (
	sampleIntervalS     = 60
	sampleRetentionS    = 90 * 24 * 60 * 60
	defaultHeartbeatMs  = 90_000
	concurrencyPruneGap = time.Hour
)

// concurrency is the working-heartbeat map (which runs are mid-turn) and the sampler's state.
type concurrency struct {
	mu        sync.Mutex
	working   map[int64]time.Time
	parked    map[int64]bool
	lastPrune time.Time
	booted    bool
}

func (s *Service) heartbeat() time.Duration {
	if sec := s.view().Concurrency.WorkingHeartbeatSec; sec > 0 {
		return time.Duration(math.Floor(sec*1000)) * time.Millisecond
	}
	return defaultHeartbeatMs * time.Millisecond
}

// MarkRunWorking is markRunWorking: true while a turn is in flight (UserPromptSubmit), false on Stop.
// A real flip records a sample at once. Reports whether anything visible changed (the run left a
// permission park, or its working state flipped).
func (s *Service) MarkRunWorking(ctx context.Context, runID int64, working bool) bool {
	c := &s.conc
	hb := s.heartbeat()
	c.mu.Lock()
	wasParked := c.parked[runID]
	delete(c.parked, runID)
	ts, had := c.working[runID]
	wasWorking := had && time.Since(ts) < hb
	if c.working == nil {
		c.working = map[int64]time.Time{}
	}
	if working {
		c.working[runID] = time.Now()
	} else {
		delete(c.working, runID)
	}
	c.mu.Unlock()
	if wasWorking != working {
		_, _, _ = s.RecordSample(ctx)
	}
	return wasParked || wasWorking != working
}

// MarkRunAwaitingPermission parks a run on a permission dialog (not working, not idle).
func (s *Service) MarkRunAwaitingPermission(runID int64) {
	s.conc.mu.Lock()
	if s.conc.parked == nil {
		s.conc.parked = map[int64]bool{}
	}
	s.conc.parked[runID] = true
	s.conc.mu.Unlock()
}

// AwaitingPermission reports a permission park.
func (s *Service) AwaitingPermission(runID int64) bool {
	s.conc.mu.Lock()
	defer s.conc.mu.Unlock()
	return s.conc.parked[runID]
}

// ExtendRunWorking refreshes a live heartbeat (every hook of a working run), at most once a second.
func (s *Service) ExtendRunWorking(runID int64) {
	hb := s.heartbeat()
	c := &s.conc
	c.mu.Lock()
	defer c.mu.Unlock()
	ts, ok := c.working[runID]
	if !ok || time.Since(ts) < time.Second || time.Since(ts) >= hb {
		return
	}
	c.working[runID] = time.Now()
}

// WorkingRunIDs is workingRunIds: runs mid-turn, after dropping the dead and the expired.
func (s *Service) WorkingRunIDs() []int64 {
	live := map[int64]bool{}
	for _, id := range s.liveRunIDs() {
		live[id] = true
	}
	hb := s.heartbeat()
	c := &s.conc
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []int64{}
	for id, ts := range c.working {
		if !live[id] || time.Since(ts) >= hb {
			delete(c.working, id)
			continue
		}
		out = append(out, id)
	}
	for id := range c.parked {
		if !live[id] {
			delete(c.parked, id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// RecordSample is recordSample (builtin:concurrency-sample, and every working flip): open and
// working counts at this second, max-merged; samples older than 90 days pruned hourly.
func (s *Service) RecordSample(ctx context.Context) (open, working int, err error) {
	if err := db.EnsureConcurrencySample(ctx, s.DB); err != nil {
		return 0, 0, err
	}
	ts := time.Now().Unix()
	open, working = len(s.liveRunIDs()), len(s.WorkingRunIDs())
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO concurrency_sample (ts, count, working_count) VALUES (?, ?, ?)
       ON CONFLICT(ts) DO UPDATE SET
         count = MAX(count, excluded.count),
         working_count = MAX(COALESCE(working_count, 0), excluded.working_count)`, ts, open, working); err != nil {
		return 0, 0, err
	}
	s.conc.mu.Lock()
	prune := time.Since(s.conc.lastPrune) >= concurrencyPruneGap
	if prune {
		s.conc.lastPrune = time.Now()
	}
	s.conc.mu.Unlock()
	if prune {
		_, _ = s.DB.ExecContext(ctx, `DELETE FROM concurrency_sample WHERE ts < ?`, ts-sampleRetentionS)
	}
	return open, working, nil
}

// startSampler is startConcurrencySampler: the first call records one sample.
func (s *Service) startSampler(ctx context.Context) error {
	s.conc.mu.Lock()
	booted := s.conc.booted
	s.conc.booted = true
	s.conc.mu.Unlock()
	if booted {
		return db.EnsureConcurrencySample(ctx, s.DB)
	}
	_, _, err := s.RecordSample(ctx)
	return err
}

// workingSecondsBetween is getWorkingSecondsBetween: working-session-seconds in [start, end), each
// sample held until the next (at most two intervals; the last one interval).
func workingSecondsBetween(ctx context.Context, q db.Querier, start, endSec int64) (float64, error) {
	end := min(endSec, time.Now().Unix())
	if end <= start {
		return 0, nil
	}
	reach := int64(sampleIntervalS * 2)
	rows, err := q.QueryContext(ctx, `SELECT ts, working_count FROM concurrency_sample WHERE ts >= ? AND ts < ? ORDER BY ts ASC`, start-reach, end+reach)
	if err != nil {
		return 0, err
	}
	type sample struct{ ts, wc int64 }
	var ss []sample
	for rows.Next() {
		var x sample
		var wc *int64
		if err := rows.Scan(&x.ts, &wc); err != nil {
			rows.Close()
			return 0, err
		}
		x.wc = orZero(wc)
		ss = append(ss, x)
	}
	rows.Close()
	var total float64
	for i, cur := range ss {
		if cur.ts >= end {
			break
		}
		held := min(end, cur.ts+sampleIntervalS)
		if i+1 < len(ss) {
			held = min(ss[i+1].ts, cur.ts+reach)
		}
		if span := min(held, end) - max(cur.ts, start); span > 0 {
			total += float64(cur.wc * span)
		}
	}
	return total, nil
}

type concurrencyBucket struct {
	Start       int64   `json:"start"`
	PeakOpen    float64 `json:"peak_open"`
	AvgOpen     float64 `json:"avg_open"`
	PeakWorking float64 `json:"peak_working"`
	AvgWorking  float64 `json:"avg_working"`
}

// Concurrency is concurrencySchema.
type Concurrency struct {
	RangeMs              int64               `json:"range_ms"`
	BucketMs             int64               `json:"bucket_ms"`
	Buckets              []concurrencyBucket `json:"buckets"`
	PeakOpen             float64             `json:"peak_open"`
	AvgOpen              float64             `json:"avg_open"`
	PeakWorking          float64             `json:"peak_working"`
	AvgWorking           float64             `json:"avg_working"`
	CurrentOpen          int                 `json:"current_open"`
	CurrentWorking       int                 `json:"current_working"`
	CurrentWorkingRunIDs []int64             `json:"current_working_run_ids"`
	Samples              int                 `json:"samples"`
}

// ConcurrencyStats is getConcurrencyStats(rangeMs, bucketMs), in wire units.
func (s *Service) ConcurrencyStats(ctx context.Context, rangeMs, bucketMs int64) (*Concurrency, error) {
	if _, _, err := s.RecordSample(ctx); err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	start := now - rangeMs/1000
	rows, err := s.DB.QueryContext(ctx, `SELECT ts, count, working_count FROM concurrency_sample WHERE ts >= ? ORDER BY ts ASC`, start)
	if err != nil {
		return nil, err
	}
	type sample struct{ ts, count, wc int64 }
	var ss []sample
	for rows.Next() {
		var x sample
		var wc *int64
		if err := rows.Scan(&x.ts, &x.count, &wc); err != nil {
			rows.Close()
			return nil, err
		}
		x.wc = orZero(wc)
		ss = append(ss, x)
	}
	rows.Close()
	bucketSec := bucketMs / 1000
	n := max(1, int((rangeMs+bucketMs-1)/bucketMs))
	out := &Concurrency{RangeMs: rangeMs, BucketMs: bucketMs, Buckets: make([]concurrencyBucket, n)}
	sumOpen, sumWork, durs := make([]float64, n), make([]float64, n), make([]float64, n)
	for i := range out.Buckets {
		out.Buckets[i].Start = (start + int64(i)*bucketSec) * 1000
	}
	for i, r := range ss {
		endTs := now
		if i+1 < len(ss) {
			endTs = min(r.ts+sampleIntervalS*2, ss[i+1].ts)
		}
		dt := float64(max(0, endTs-r.ts))
		idx := min(n-1, max(0, int((r.ts-start)/bucketSec)))
		b := &out.Buckets[idx]
		b.PeakOpen = math.Max(b.PeakOpen, float64(r.count))
		b.PeakWorking = math.Max(b.PeakWorking, float64(r.wc))
		if r.wc >= 1 {
			sumOpen[idx] += float64(r.count) * dt
			sumWork[idx] += float64(r.wc) * dt
			durs[idx] += dt
		}
		out.PeakOpen = math.Max(out.PeakOpen, float64(r.count))
		out.PeakWorking = math.Max(out.PeakWorking, float64(r.wc))
	}
	var totOpen, totWork, totDur float64
	for i := range out.Buckets {
		if durs[i] > 0 {
			out.Buckets[i].AvgOpen = sumOpen[i] / durs[i]
			out.Buckets[i].AvgWorking = sumWork[i] / durs[i]
		}
		totOpen, totWork, totDur = totOpen+sumOpen[i], totWork+sumWork[i], totDur+durs[i]
	}
	if totDur > 0 {
		out.AvgOpen, out.AvgWorking = totOpen/totDur, totWork/totDur
	}
	out.CurrentOpen = len(s.liveRunIDs())
	out.CurrentWorkingRunIDs = s.WorkingRunIDs()
	out.CurrentWorking = len(out.CurrentWorkingRunIDs)
	out.Samples = len(ss)
	return out, nil
}
