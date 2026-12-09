// Package repos is the repo registry (lib/repos.ts): the checkouts StackBoard knows, local or on an
// ssh host; registering, scanning, tinting and deregistering them; "Sync with Remote" (sync.go); and
// the /api/v2/repos routes. It also implements presets.Repos, so a preset's repo setup works
// standalone.
package repos

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/presets"
)

// Repo is one registered checkout, hydrated (ci_ignore_checks parsed, current_branch read). It
// marshals as the v2 wire repo (repos.repoSchema): created_at in epoch MILLISECONDS.
type Repo struct {
	ID             int64
	Name           string
	Path           string
	DefaultBase    string
	RemoteURL      *string
	Color          *string
	CIIgnoreChecks []string
	CurrentBranch  *string // null for an ssh repo (the git would run locally) or a detached/unreadable one
	SSHHost        *string // nil: this machine
	CreatedAt      int64   // unix seconds, as stored
}

// Host is the ssh host, "" for a local repo.
func (r Repo) Host() string {
	if r.SSHHost == nil {
		return ""
	}
	return *r.SSHHost
}

func (r Repo) MarshalJSON() ([]byte, error) {
	checks := r.CIIgnoreChecks
	if checks == nil {
		checks = []string{}
	}
	return json.Marshal(struct {
		ID             int64    `json:"id"`
		Name           string   `json:"name"`
		Path           string   `json:"path"`
		DefaultBase    string   `json:"default_base"`
		RemoteURL      *string  `json:"remote_url"`
		Color          *string  `json:"color"`
		CIIgnoreChecks []string `json:"ci_ignore_checks"`
		CurrentBranch  *string  `json:"current_branch"`
		SSHHost        *string  `json:"ssh_host"`
		CreatedAt      int64    `json:"created_at"`
	}{r.ID, r.Name, r.Path, r.DefaultBase, r.RemoteURL, r.Color, checks, r.CurrentBranch, r.SSHHost, r.CreatedAt * 1000})
}

// Store reads and writes the repo table.
type Store struct {
	DB *sql.DB
	// Invalidate is lib/tasks invalidateTaskCache, run when a sync rewrites workspace paths; nil emits
	// stats.dirty alone.
	Invalidate func()
}

const repoCols = "id, name, path, default_base, remote_url, color, ci_ignore_checks, ssh_host, created_at"

type scanner interface{ Scan(dest ...any) error }

func scanRepo(sc scanner) (Repo, error) {
	var r Repo
	var checks sql.NullString
	err := sc.Scan(&r.ID, &r.Name, &r.Path, &r.DefaultBase, &r.RemoteURL, &r.Color, &checks, &r.SSHHost, &r.CreatedAt)
	r.CIIgnoreChecks = parseIgnoreChecks(checks.String)
	return r, err
}

// parseIgnoreChecks reads the stored JSON array as trimmed non-empty strings; [] on junk.
func parseIgnoreChecks(raw string) []string {
	out := []string{}
	if raw == "" {
		return out
	}
	var v []any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return out
	}
	for _, x := range v {
		if s, ok := x.(string); ok {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// hydrateLimit bounds the `git branch --show-current` spawned per local repo on every list.
const hydrateLimit = 8

func hydrate(rs []Repo) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, hydrateLimit)
	for i := range rs {
		if rs[i].SSHHost != nil {
			continue // the path lives on another machine; a local git can only fail
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(r *Repo) {
			defer func() { <-sem; wg.Done() }()
			if b := git.CurrentBranch(r.Path, ""); b != "" {
				r.CurrentBranch = &b
			}
		}(&rs[i])
	}
	wg.Wait()
}

// List is every repo, name-ordered, hydrated.
func (s *Store) List() ([]Repo, error) {
	rows, err := s.DB.Query("SELECT " + repoCols + " FROM repo ORDER BY name ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Repo{}
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	hydrate(out)
	return out, nil
}

// Get is one repo, hydrated; nil when there is none.
func (s *Store) Get(id int64) (*Repo, error) {
	r, err := scanRepo(s.DB.QueryRow("SELECT "+repoCols+" FROM repo WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	one := []Repo{r}
	hydrate(one)
	return &one[0], nil
}

// Row is one repo WITHOUT hydration (no git spawn): what provisioning and the worktree code need.
// nil when there is none.
func (s *Store) Row(id int64) (*Repo, error) {
	r, err := scanRepo(s.DB.QueryRow("SELECT "+repoCols+" FROM repo WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Identities is identity + tint for every repo with NO git spawn per row (repoIdentities).
func (s *Store) Identities() ([]presets.RepoIdentity, error) {
	rows, err := s.DB.Query("SELECT id, name, path, remote_url, color FROM repo ORDER BY name ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []presets.RepoIdentity{}
	for rows.Next() {
		var r presets.RepoIdentity
		if err := rows.Scan(&r.ID, &r.Name, &r.Path, &r.RemoteURL, &r.Color); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// AddTinted registers path (Add) and tints it (SetColor), answering the wire repo — presets.Repos.
func (s *Store) AddTinted(path, color string) (any, error) {
	r, err := s.Add(path, "")
	if err != nil {
		return nil, err
	}
	if err := s.SetColor(r.ID, &color); err != nil {
		return nil, err
	}
	got, err := s.Get(r.ID)
	if err != nil {
		return nil, err
	}
	if got == nil {
		return nil, fmt.Errorf("repo %d vanished", r.ID)
	}
	return *got, nil
}

// SetColor sets (nil clears) the tint.
func (s *Store) SetColor(id int64, color *string) error {
	_, err := s.DB.Exec("UPDATE repo SET color = ? WHERE id = ?", color, id)
	return s.changed(err)
}

// SetCIIgnoreChecks stores the trimmed non-empty names (NULL when none).
func (s *Store) SetCIIgnoreChecks(id int64, checks []string) error {
	clean := []string{}
	for _, c := range checks {
		if c = strings.TrimSpace(c); c != "" {
			clean = append(clean, c)
		}
	}
	var v any
	if len(clean) > 0 {
		b, _ := json.Marshal(clean)
		v = string(b)
	}
	_, err := s.DB.Exec("UPDATE repo SET ci_ignore_checks = ? WHERE id = ?", v, id)
	return s.changed(err)
}

// CIIgnoreChecksBySlug maps lowercased owner/repo → lowercased ignored check names, for every repo with
// a non-empty list. One SQL read, no git — the PR poller asks per tick.
func (s *Store) CIIgnoreChecksBySlug() (map[string]map[string]bool, error) {
	rows, err := s.DB.Query("SELECT remote_url, ci_ignore_checks FROM repo")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]bool{}
	for rows.Next() {
		var url, checks sql.NullString
		if err := rows.Scan(&url, &checks); err != nil {
			return nil, err
		}
		slug, list := OwnerRepoFromRemote(url.String), parseIgnoreChecks(checks.String)
		if slug == "" || len(list) == 0 {
			continue
		}
		set := map[string]bool{}
		for _, c := range list {
			set[strings.ToLower(c)] = true
		}
		out[slug] = set
	}
	return out, rows.Err()
}

var githubSlug = regexp.MustCompile(`(?i)github\.com[:/]([^/]+)/([^/]+)`)

// OwnerRepoFromRemote is a git remote as a lowercased "owner/repo" (ssh or https form), or "".
func OwnerRepoFromRemote(remote string) string {
	m := githubSlug.FindStringSubmatch(strings.TrimSuffix(remote, ".git"))
	if m == nil {
		return ""
	}
	return strings.ToLower(m[1] + "/" + m[2])
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Add registers a checkout, idempotent on (path, host). Local: path is resolved against the cwd and
// must hold a .git. Remote: path must be ABSOLUTE on the host and its .git is probed over ssh.
func (s *Store) Add(absPath, sshHost string) (*Repo, error) {
	host := strings.TrimSpace(sshHost)
	var p string
	if host != "" {
		p = strings.TrimSpace(absPath)
		if !strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "~") {
			return nil, fmt.Errorf("remote repo path must be absolute (got %q)", p)
		}
		if !git.RemoteExists(host, p+"/.git") {
			return nil, fmt.Errorf("%s:%s is not a git repo (no .git found)", host, p)
		}
	} else {
		var err error
		if p, err = filepath.Abs(absPath); err != nil {
			return nil, err
		}
		if _, err := os.Stat(filepath.Join(p, ".git")); err != nil {
			return nil, fmt.Errorf("%s is not a git repo", p)
		}
	}
	name := filepath.Base(p)
	if host != "" {
		name = path.Base(p) // a remote path is POSIX whatever this machine runs
	}
	base := git.DetectDefaultBranch(p, host, "origin")
	remote := git.RemoteURL(p, host)
	var id int64
	err := s.DB.QueryRow("SELECT id FROM repo WHERE path = ? AND COALESCE(ssh_host, '') = ?", p, host).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		res, err := s.DB.Exec("INSERT INTO repo (name, path, default_base, remote_url, ssh_host) VALUES (?, ?, ?, ?, ?)",
			name, p, base, strPtr(remote), strPtr(host))
		if err != nil {
			return nil, err
		}
		if id, err = res.LastInsertId(); err != nil {
			return nil, err
		}
		s.changed(nil)
	case err != nil:
		return nil, err
	}
	r, err := s.Get(id)
	if err == nil && r == nil {
		err = fmt.Errorf("repo %d vanished", id)
	}
	return r, err
}

// SetIdentity repoints a repo at a renamed checkout — name, path, remote URL and default branch in ONE
// write, since a partial apply would leave the row pointing at a path that no longer exists.
func (s *Store) SetIdentity(id int64, name, path string, remoteURL *string, defaultBase string) error {
	_, err := s.DB.Exec("UPDATE repo SET name = ?, path = ?, remote_url = ?, default_base = ? WHERE id = ?",
		name, path, remoteURL, defaultBase, id)
	return s.changed(err)
}

// ErrInUse is a delete the workspace FK (ON DELETE RESTRICT) refused.
var ErrInUse = errors.New("repo still has task workspaces attached; detach them first")

// Delete deregisters a repo (the checkout on disk is untouched). false: no such repo.
func (s *Store) Delete(id int64) (bool, error) {
	res, err := s.DB.Exec("DELETE FROM repo WHERE id = ?", id)
	if err != nil {
		if strings.Contains(strings.ToUpper(err.Error()), "FOREIGN KEY") {
			return false, ErrInUse
		}
		return false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		s.changed(nil)
	}
	return n > 0, nil
}

// PruneMissing drops LOCAL repos whose .git vanished (renamed or deleted in Finder) — such a row makes
// every sweep log `fatal: cannot change to …`. Remote repos are skipped (not checkable here), and so is
// one still attached to a task (warned, never orphaned). Called once per boot. Returns removed names.
func (s *Store) PruneMissing() ([]string, error) {
	rows, err := s.DB.Query("SELECT id, name, path FROM repo WHERE ssh_host IS NULL")
	if err != nil {
		return nil, err
	}
	type row struct {
		id         int64
		name, path string
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.name, &r.path); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, r)
	}
	rows.Close()
	removed := []string{}
	for _, r := range all {
		if _, err := os.Stat(filepath.Join(r.path, ".git")); err == nil {
			continue
		}
		var n int
		if err := s.DB.QueryRow("SELECT COUNT(*) FROM workspace WHERE repo_id = ?", r.id).Scan(&n); err != nil {
			return removed, err
		}
		if n > 0 {
			log.Printf("[repos] %q (%s) is gone from disk but has %d task workspace(s); leaving it registered", r.name, r.path, n)
			continue
		}
		if _, err := s.DB.Exec("DELETE FROM repo WHERE id = ?", r.id); err != nil {
			return removed, err
		}
		removed = append(removed, r.name)
	}
	if len(removed) > 0 {
		s.changed(nil)
	}
	return removed, nil
}

var skipDirs = map[string]bool{"node_modules": true, ".next": true, "dist": true, "build": true, ".cache": true, "Library": true}

// ScanForRepos walks parent (depth ≤ maxDepth) for checkouts: dot-dirs and the noise dirs are skipped,
// and the walk stops descending at a .git.
func ScanForRepos(parent string, maxDepth int) []string {
	found := []string{}
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if depth > maxDepth {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.Name() == ".git" {
				found = append(found, dir)
				return
			}
		}
		for _, e := range entries {
			n := e.Name()
			if strings.HasPrefix(n, ".") || skipDirs[n] {
				continue
			}
			sub := filepath.Join(dir, n)
			if fi, err := os.Stat(sub); err == nil && fi.IsDir() {
				walk(sub, depth+1)
			}
		}
	}
	root, _ := filepath.Abs(parent)
	walk(root, 0)
	return found
}

// ScanForReposRemote is the remote walk: ONE find over ssh (depth 6) pruning the same noise dirs.
func ScanForReposRemote(host, parent string, maxDepth int) []string {
	var prune []string
	for _, d := range []string{"node_modules", ".next", "dist", "build", ".cache", "Library"} {
		prune = append(prune, "-name "+d)
	}
	cmd := fmt.Sprintf(`find %s -maxdepth %d \( %s \) -prune -o -name .git -print 2>/dev/null`,
		git.ShellQuote(parent), maxDepth, strings.Join(prune, " -o "))
	out, err := git.RunRemote(host, cmd, 60*time.Second)
	if err != nil {
		return []string{}
	}
	seen := map[string]bool{}
	found := []string{}
	for _, l := range strings.Split(out, "\n") {
		t := strings.TrimSpace(l)
		if !strings.HasSuffix(t, "/.git") {
			continue
		}
		if p := strings.TrimSuffix(t, "/.git"); !seen[p] {
			seen[p] = true
			found = append(found, p)
		}
	}
	return found
}

// Scan registers every checkout under parent (local, or on host): a path already registered is
// skipped, as is one that fails to register.
func (s *Store) Scan(parent, host string) (added []Repo, skipped []string, err error) {
	var found []string
	if host != "" {
		found = ScanForReposRemote(host, parent, 6)
	} else {
		found = ScanForRepos(parent, 4)
	}
	added, skipped = []Repo{}, []string{}
	for _, p := range found {
		var n int
		q := "SELECT COUNT(*) FROM repo WHERE path = ?"
		args := []any{p}
		if host != "" {
			q += " AND COALESCE(ssh_host, '') = ?"
			args = append(args, host)
		}
		if err := s.DB.QueryRow(q, args...).Scan(&n); err != nil {
			return nil, nil, err
		}
		r, err := s.Add(p, host)
		if err != nil || n > 0 {
			skipped = append(skipped, p)
			continue
		}
		added = append(added, *r)
	}
	return added, skipped, nil
}

// changed tells every client the registry moved (repo.changed → a `repo` frame), so a repo added by
// the CLI, a scan or another client reaches every picker without a restart. Passes err through, and
// stays silent when the write failed.
func (s *Store) changed(err error) error {
	if err == nil {
		bus.Default.Emit(bus.RepoChanged, bus.Empty{})
	}
	return err
}

func (s *Store) invalidate() {
	if s.Invalidate != nil {
		s.Invalidate()
		return
	}
	bus.Default.Emit(bus.StatsDirty, bus.Empty{})
}
