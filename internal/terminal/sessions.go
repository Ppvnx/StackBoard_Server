package terminal

import (
	"database/sql"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// The plumbing the session families' v2 routes share (app/api/v2/_sessions.ts): path ids, the
// ?task_id= filter, uploads into the session's cwd, and the two read-only lookups every family makes
// (a repo, a task's primary working directory).

var jsDecimal = regexp.MustCompile(`^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$`)

// JSNumber is JS Number(s) for the shapes a path segment or query value takes.
func JSNumber(s string) float64 {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0
	}
	if jsDecimal.MatchString(t) {
		f, _ := strconv.ParseFloat(t, 64)
		return f
	}
	if len(t) > 2 && t[0] == '0' {
		base := map[byte]int{'x': 16, 'X': 16, 'o': 8, 'O': 8, 'b': 2, 'B': 2}[t[1]]
		if base != 0 {
			if n, err := strconv.ParseUint(t[2:], base, 64); err == nil {
				return float64(n)
			}
		}
	}
	return math.NaN()
}

// IsInteger is Number.isInteger.
func IsInteger(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) && f == math.Trunc(f) }

// SessionID is the {id} path segment as an integer, or a 400 naming what it is.
func SessionID(r *http.Request, what string) (int64, error) {
	raw := r.PathValue("id")
	n := JSNumber(raw)
	if !IsInteger(n) {
		return 0, api.Invalid(what+` id must be an integer, got "`+raw+`"`, nil)
	}
	return int64(n), nil
}

// TaskIDFilter is the optional ?task_id= filter: nil when absent, a 400 when not an integer.
func TaskIDFilter(r *http.Request) (*int64, error) {
	q := r.URL.Query()
	if !q.Has("task_id") {
		return nil, nil
	}
	raw := q.Get("task_id")
	n := JSNumber(raw)
	if !IsInteger(n) {
		return nil, api.Invalid(`task_id must be an integer, got "`+raw+`"`, nil)
	}
	id := int64(n)
	return &id, nil
}

// Repo is the slice of a repo row the session families read.
type Repo struct {
	ID      int64
	Name    string
	Path    string
	SSHHost string
}

// GetRepo reads one repo row.
func GetRepo(db *sql.DB, id int64) (*Repo, error) {
	var r Repo
	var host sql.NullString
	err := db.QueryRow(`SELECT id, name, path, ssh_host FROM repo WHERE id = ?`, id).Scan(&r.ID, &r.Name, &r.Path, &host)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.SSHHost = host.String
	return &r, nil
}

// TaskCwd is where a task's ad-hoc sessions run (lib/tasks.ts resolveTaskCwd): the PRIMARY
// workspace's worktree, else its repo root. ok=false while no workspace is usable (a Backlog task),
// so the caller refuses rather than dropping the session in $HOME.
// ponytail: a read of tasks-workspaces' tables; switch to its resolver once that package lands.
func TaskCwd(db *sql.DB, taskID int64) (repo *Repo, cwd string, ok bool, err error) {
	rows, err := db.Query(`SELECT w.use_worktree, w.worktree_path, r.id, r.name, r.path, r.ssh_host
       FROM workspace w JOIN repo r ON r.id = w.repo_id
       WHERE w.task_id = ? ORDER BY w.is_primary DESC, w.id ASC`, taskID)
	if err != nil {
		return nil, "", false, err
	}
	defer rows.Close()
	for rows.Next() {
		var useWT int
		var wt, host sql.NullString
		var r Repo
		if err := rows.Scan(&useWT, &wt, &r.ID, &r.Name, &r.Path, &host); err != nil {
			return nil, "", false, err
		}
		r.SSHHost = host.String
		dir := r.Path
		if useWT != 0 && wt.String != "" {
			dir = wt.String
		}
		if dir != "" {
			return &r, dir, true, nil
		}
	}
	return nil, "", false, rows.Err()
}

// DroppedFile is one uploaded file.
type DroppedFile struct {
	Name string
	Data []byte
}

// PushDroppedFiles ships uploads to a session on an ssh host and returns the remote paths
// (agent-driver's remote runtime sets it). Nil: a remote session's upload is refused.
var PushDroppedFiles func(host, cwd string, files []DroppedFile) ([]string, error)

const dropDir = ".stackboard-drops"

// SaveUploads writes a multipart upload's `file` parts into <cwd>/.stackboard-drops (a name
// collision gets -1, -2 … rather than overwriting) and answers {paths}. A remote session's files
// ship to its host instead.
func SaveUploads(cwd string, r *http.Request, remoteHost string) (any, error) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		return nil, api.Invalid("expected multipart/form-data", nil)
	}
	var files []DroppedFile
	if r.MultipartForm != nil {
		for _, fh := range r.MultipartForm.File["file"] {
			f, err := fh.Open()
			if err != nil {
				continue
			}
			data, _ := io.ReadAll(f)
			f.Close()
			files = append(files, DroppedFile{Name: fh.Filename, Data: data})
		}
	}
	if len(files) == 0 {
		return nil, api.Invalid("no files", nil)
	}
	if remoteHost != "" {
		if PushDroppedFiles == nil {
			return nil, api.Conflict("uploads to a remote session are not available on this host")
		}
		paths, err := PushDroppedFiles(remoteHost, cwd, files)
		if err != nil {
			return nil, err
		}
		return map[string]any{"paths": paths}, nil
	}
	dir := filepath.Join(cwd, dropDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, api.Conflict(err.Error())
	}
	excludeDropsFromGit(cwd)
	paths := []string{}
	for _, f := range files {
		name := strings.NewReplacer("/", "_", `\`, "_").Replace(filepath.Base(f.Name))
		if name == "" || name == "." {
			name = "dropped"
		}
		target := uniquePath(dir, name)
		if err := os.WriteFile(target, f.Data, 0o644); err != nil {
			return nil, err
		}
		paths = append(paths, target)
	}
	return map[string]any{"paths": paths}, nil
}

// excludeDropsFromGit keeps the drop dir out of `git status` via info/exclude (never .gitignore —
// that is the repo's own file). Best-effort.
func excludeDropsFromGit(cwd string) {
	out, err := exec.Command("git", "-C", cwd, "rev-parse", "--git-path", "info/exclude").Output()
	rel := strings.TrimSpace(string(out))
	if err != nil || rel == "" {
		return
	}
	file := rel
	if !filepath.IsAbs(file) {
		file = filepath.Join(cwd, rel)
	}
	cur, _ := os.ReadFile(file)
	for _, l := range strings.Split(string(cur), "\n") {
		if l == dropDir+"/" {
			return
		}
	}
	_ = os.MkdirAll(filepath.Dir(file), 0o755)
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	prefix := ""
	if len(cur) > 0 && !strings.HasSuffix(string(cur), "\n") {
		prefix = "\n"
	}
	_, _ = f.WriteString(prefix + dropDir + "/\n")
}

func uniquePath(dir, name string) string {
	target := filepath.Join(dir, name)
	if _, err := os.Stat(target); err != nil {
		return target
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; i < 1000; i++ {
		c := filepath.Join(dir, stem+"-"+strconv.Itoa(i)+ext)
		if _, err := os.Stat(c); err != nil {
			return c
		}
	}
	return filepath.Join(dir, stem+"-"+strconv.FormatInt(time.Now().UnixMilli(), 10)+ext)
}

// OK is the {ok:true} answer.
var OK = map[string]bool{"ok": true}
