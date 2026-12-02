package worktrees

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// gcBatch caps each GC pass: removals are git (and ssh round trips for a remote repo), and draining
// hundreds at once would stall everything behind the provision lock. Hourly × 25 drains any
// realistic backlog in a day; a pass logs what it deferred.
const gcBatch = 25

// eligibleDone is the done-GC predicate: finished (done/obsolete) past the cutoff, still holding a
// worktree, with no RUNNING session (paused is not protected, as in TS).
const eligibleDone = `t.column_id IN ('done', 'obsolete')
	  AND w.worktree_path IS NOT NULL AND w.status <> 'removed'
	  AND COALESCE(t.done_at, t.updated_at) < ?
	  AND NOT EXISTS (SELECT 1 FROM agent_run r WHERE r.task_id = t.id AND r.status = 'running')`

// GCDone reclaims the worktrees of tasks finished more than keepDays ago (oldest first, gcBatch per
// pass, force-deprovisioned: a dirty finished worktree still goes). Worktrees once filled the disk
// (hundreds of GB) and every new card's `git worktree add` died on ENOSPC; a finished task's work is
// pushed, and provisioning re-creates the checkout if the task is ever dragged back. One failure never
// stops the pass. Returns how many tasks it reclaimed.
func (s *Service) GCDone(keepDays float64, logf func(string)) int {
	if logf == nil {
		logf = func(string) {}
	}
	if !(keepDays >= 0) {
		return 0
	}
	cutoff := time.Now().Unix() - int64(keepDays*86400)
	rows, err := s.DB.Query(`SELECT t.id, t.jira_key, MIN(COALESCE(t.done_at, t.updated_at)) AS at
	   FROM task t JOIN workspace w ON w.task_id = t.id
	  WHERE `+eligibleDone+`
	  GROUP BY t.id ORDER BY at`, cutoff)
	if err != nil {
		logf("worktree GC query failed: " + err.Error())
		return 0
	}
	type cand struct {
		id  int64
		key string
	}
	var all []cand
	for rows.Next() {
		var c cand
		var at int64
		if rows.Scan(&c.id, &c.key, &at) == nil {
			all = append(all, c)
		}
	}
	rows.Close()
	if len(all) == 0 {
		logf("No finished tasks past the retention window — nothing to reclaim.")
		return 0
	}
	batch := all
	if len(batch) > gcBatch {
		batch = batch[:gcBatch]
	}
	msg := fmt.Sprintf("%d finished task(s) past %sd; reclaiming %d this pass", len(all), jsNum(keepDays), len(batch))
	if len(all) > len(batch) {
		msg += fmt.Sprintf(" (%d deferred to later passes)", len(all)-len(batch))
	}
	logf(msg)
	done := 0
	for _, c := range batch {
		if err := s.reclaim(c.id, cutoff); err != nil {
			logf(fmt.Sprintf("skipped %s: %s", c.key, err))
			continue
		}
		done++
		logf("reclaimed " + c.key)
	}
	return done
}

// reclaim deprovisions one candidate under the lock, re-checking it is still eligible: between the
// candidate query and here the task may have been dragged back and re-provisioned.
func (s *Service) reclaim(taskID, cutoff int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM task t JOIN workspace w ON w.task_id = t.id
	   WHERE t.id = ? AND `+eligibleDone, taskID, cutoff).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	return s.deprovision(taskID, true)
}

// GCOrphans reconciles each worktrees root (local + every distinct repo ssh host) against the DB:
// a task-key dir no live workspace row points into is an orphan — its processes are killed and it is
// removed (detached, gcBatch per host). A failed remote removal still marks its row 'removed', so the
// disk is re-listed rather than the DB trusted. The keep-set is read and the root listed under the
// provision lock, so a provision cannot interleave (TS got that from its single event loop).
// ponytail: the detached rm itself can still race a same-second re-provision of a long-dead key; the
// next provision self-heals through CreateWorktree's partial-dir clear.
func (s *Service) GCOrphans(logf func(string)) int {
	if logf == nil {
		logf = func(string) {}
	}
	hosts := []string{""}
	seen := map[string]bool{"": true}
	if rows, err := s.DB.Query("SELECT ssh_host FROM repo WHERE ssh_host IS NOT NULL ORDER BY name ASC"); err == nil {
		for rows.Next() {
			var h string
			if rows.Scan(&h) == nil && !seen[h] {
				seen[h] = true
				hosts = append(hosts, h)
			}
		}
		rows.Close()
	}
	swept := 0
	for _, host := range hosts {
		swept += s.sweepHost(host, logf)
	}
	return swept
}

func (s *Service) sweepHost(host string, logf func(string)) int {
	label := host
	if label == "" {
		label = "local"
	}
	// The remote root needs ssh ($HOME, cached) before the lock: an unreachable host must not hold
	// provisions up for its connect timeout.
	root := paths.Worktrees()
	if host != "" {
		r, err := git.RemoteWorktreesRoot(host)
		if err != nil {
			logf(fmt.Sprintf("orphan sweep skipped %s: %s", label, err))
			return 0
		}
		root = r
	}
	var names []string
	var err error
	if host != "" {
		var out string
		if out, err = git.RunRemote(host, "ls -1 "+git.ShellQuote(root), 15*time.Second); err == nil {
			for _, n := range strings.Split(out, "\n") {
				if n != "" {
					names = append(names, n)
				}
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if host == "" {
		var entries []os.DirEntry
		if entries, err = os.ReadDir(root); err == nil {
			for _, e := range entries {
				names = append(names, e.Name())
			}
		}
	}
	if err != nil {
		logf(fmt.Sprintf("orphan sweep skipped %s: %s", label, err))
		return 0
	}
	keep, err := s.keepSet()
	if err != nil {
		logf(fmt.Sprintf("orphan sweep skipped %s: %s", label, err))
		return 0
	}
	var orphans []string
	for _, n := range names {
		d := filepath.Join(root, n)
		if host != "" {
			d = path.Join(root, n)
		}
		if !keep[d] {
			orphans = append(orphans, d)
		}
	}
	if len(orphans) == 0 {
		return 0
	}
	batch := orphans
	if len(batch) > gcBatch {
		batch = batch[:gcBatch]
	}
	for _, d := range batch {
		git.KillWorktreeProcesses(d, host)
	}
	git.RemoveWorktreeDirs(host, batch)
	msg := fmt.Sprintf("%s: sweeping %d orphaned worktree dir(s)", label, len(batch))
	if len(orphans) > len(batch) {
		msg += fmt.Sprintf(" (%d deferred to later passes)", len(orphans)-len(batch))
	}
	logf(msg)
	return len(batch)
}

// keepSet is the task-key dir (dirname of worktree_path) of every non-removed workspace.
func (s *Service) keepSet() (map[string]bool, error) {
	rows, err := s.DB.Query("SELECT DISTINCT worktree_path FROM workspace WHERE worktree_path IS NOT NULL AND status <> 'removed'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keep := map[string]bool{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		// A remote path is POSIX; path.Dir and filepath.Dir agree on it everywhere but Windows.
		keep[filepath.Dir(p)] = true
		keep[path.Dir(p)] = true
	}
	return keep, rows.Err()
}

// RunGC is builtin:worktree-gc (cron `17 * * * *`): the done pass, then the disk-vs-DB orphan pass.
func (s *Service) RunGC(logf func(string)) {
	keep := keepDays(s.Settings)
	if keep < 0 {
		logf("Worktree GC is disabled (keep_days = -1).")
		return
	}
	n := s.GCDone(keep, logf)
	o := s.GCOrphans(logf)
	logf(fmt.Sprintf("Reclaimed %d task worktree set(s); swept %d orphaned dir(s).", n, o))
}

// jsNum renders a float the way a JS template literal does (3, not 3.000000).
func jsNum(f float64) string {
	if f == float64(int64(f)) {
		return fmt.Sprintf("%d", int64(f))
	}
	return fmt.Sprintf("%g", f)
}
