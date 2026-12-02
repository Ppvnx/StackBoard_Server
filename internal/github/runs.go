package github

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

type ghRun struct {
	Status, Conclusion, Name, CreatedAt, Event *string
}

type runRef struct{ url, runID string }

// fetchRuns is a repo's recent workflow runs in ONE REST call (created >= since), keyed by run id. The
// list payload has no separate workflow display name, so `name` fills both. Empty on any error (the
// run is retried next tick).
func fetchRuns(ctx context.Context, owner, repo, since string) map[string]ghRun {
	out := map[string]ghRun{}
	stdout, err := Run(ctx, Opts{Token: TokenForOwner(owner), Timeout: prFieldsTimeout, MaxOut: 16 << 20},
		"api", "-X", "GET", "/repos/"+owner+"/"+repo+"/actions/runs", "-f", "created=>="+since, "-F", "per_page=100",
		"--jq", "[.workflow_runs[] | {id, status, conclusion, name, event, created_at}]")
	if err != nil {
		return out
	}
	var items []struct {
		ID         *json.Number `json:"id"`
		Status     *string      `json:"status"`
		Conclusion *string      `json:"conclusion"`
		Name       *string      `json:"name"`
		CreatedAt  *string      `json:"created_at"`
		Event      *string      `json:"event"`
	}
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.UseNumber()
	if dec.Decode(&items) != nil {
		return out
	}
	for _, it := range items {
		if it.ID == nil {
			continue
		}
		out[it.ID.String()] = ghRun{it.Status, it.Conclusion, it.Name, it.CreatedAt, it.Event}
	}
	return out
}

func (p *Poller) runSnapshot(url string) (status, conclusion *string, ok bool) {
	var s, c sql.NullString
	if err := p.DB.QueryRow(`SELECT status, conclusion FROM run_snapshot WHERE url = ?`, url).Scan(&s, &c); err != nil {
		return nil, nil, false
	}
	if s.Valid {
		status = &s.String
	}
	if c.Valid {
		conclusion = &c.String
	}
	return status, conclusion, true
}

// TickRuns is one pass of builtin:ci-fetch: every tracked run still in flight (tracked within the last
// 6 h, no terminal snapshot) fetched with ONE call per repo (repos in parallel), run_snapshot kept
// fresh, and ci.snapshot_changed fanned to every task tracking a run whose status or conclusion moved.
func (p *Poller) TickRuns(ctx context.Context, logf func(string)) error {
	if logf == nil {
		logf = func(string) {}
	}
	rows, err := p.Tasks.ListAllWorkflowRuns(ctx)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		logf("No workflow runs tracked — nothing to poll.")
		return nil
	}
	cutoff := float64(p.clock().UnixMilli())/1000 - runRecentHours*3600
	byURL := map[string][]tasks.WorkflowRunRow{}
	var urlOrder []string
	for _, r := range rows {
		if float64(r.CreatedAt) < cutoff {
			continue
		}
		if st, c, ok := p.runSnapshot(r.URL); ok && (deref(st) == "completed" || c != nil) {
			continue
		}
		if _, ok := byURL[r.URL]; !ok {
			urlOrder = append(urlOrder, r.URL)
		}
		byURL[r.URL] = append(byURL[r.URL], r)
	}
	if len(byURL) == 0 {
		logf("No in-flight workflow runs to poll.")
		return nil
	}
	since := isoMillis(cutoff * 1000)
	type repoRuns struct {
		owner, repo string
		runs        []runRef
	}
	var repoOrder []string
	byRepo := map[string]*repoRuns{}
	for _, u := range urlOrder {
		m := runURLRe.FindStringSubmatch(u)
		if m == nil {
			continue
		}
		key := m[1] + "/" + m[2]
		e := byRepo[key]
		if e == nil {
			e = &repoRuns{owner: m[1], repo: m[2]}
			byRepo[key] = e
			repoOrder = append(repoOrder, key)
		}
		e.runs = append(e.runs, runRef{u, m[3]})
	}
	logf(fmt.Sprintf("Polling %d in-flight run(s) across %d repo(s)…", len(byURL), len(byRepo)))
	batches := make([]map[string]ghRun, len(repoOrder))
	var wg sync.WaitGroup
	for i, key := range repoOrder {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e := byRepo[key]
			batches[i] = fetchRuns(ctx, e.owner, e.repo, since)
		}()
	}
	wg.Wait()
	changed := 0
	for i, key := range repoOrder {
		for _, ref := range byRepo[key].runs {
			run, ok := batches[i][ref.runID]
			if !ok {
				continue
			}
			bs, bc, _ := p.runSnapshot(ref.url)
			if _, err := p.DB.Exec(`INSERT INTO run_snapshot (url, status, conclusion, checked_at, name, workflow_name, created_at_iso, event)
           VALUES (?, ?, ?, unixepoch(), ?, ?, ?, ?)
           ON CONFLICT(url) DO UPDATE SET status = excluded.status, conclusion = excluded.conclusion,
             checked_at = unixepoch(), name = excluded.name, workflow_name = excluded.workflow_name,
             created_at_iso = excluded.created_at_iso, event = excluded.event`,
				ref.url, run.Status, run.Conclusion, run.Name, run.Name, run.CreatedAt, run.Event); err != nil {
				log.Printf("[poller] run_snapshot %s: %v", ref.url, err)
			}
			if eqS(bs, run.Status) && eqS(bc, run.Conclusion) {
				continue
			}
			changed++
			for _, r := range byURL[ref.url] {
				p.bus().Emit(bus.CISnapshotChanged, bus.CISnapshotChangedPayload{TaskID: r.TaskID, Kind: "run", URL: ref.url})
			}
		}
	}
	logf(fmt.Sprintf("%d run(s) changed state.", changed))
	return nil
}

// Refresh runs both passes now (POST /api/v2/prs without a cron engine wired).
func (p *Poller) Refresh(ctx context.Context) {
	if err := p.TickPRs(ctx, nil); err != nil {
		log.Printf("[poller] pr-fetch: %v", err)
	}
	if err := p.TickRuns(ctx, nil); err != nil {
		log.Printf("[poller] ci-fetch: %v", err)
	}
}

// Tick is TickPRs best-effort with a bound — the re-poll a route runs after an action landed (a GitHub
// hiccup must not fail what already posted).
func (p *Poller) Tick(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := p.TickPRs(ctx, nil); err != nil {
		log.Printf("[poller] re-poll: %v", err)
	}
}
