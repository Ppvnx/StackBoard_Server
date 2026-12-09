package git

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// worktreeAddTimeout: `git worktree add` checks out the whole tree, which for a big repo over ssh
// blows past ssh's 30 s default — and a timeout there killed the checkout mid-flight, stranding a
// remote session in $HOME at the trust dialog.
const worktreeAddTimeout = 5 * time.Minute

const fetchTimeout = 120 * time.Second

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// Slugify lowercases s and collapses every run of non-[a-z0-9] into one '-', trimmed at both ends.
func Slugify(s string) string {
	return strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

// BranchNameFor is a task's branch: <slug(prefix)>/<slug(key)>.
func BranchNameFor(prefix, key string) string { return Slugify(prefix) + "/" + Slugify(key) }

// WorktreePathFor is a task's worktree for one repo: <root>/<slug(key)>/<repo name>. The local root
// is paths.Worktrees() (STACKBOARD_WORKTREES) — the ONE place it is computed: the orphan GC reconciles
// that root against the host's DB, so a test host that resolved it from $HOME would delete every live
// checkout. A remote repo mirrors the layout under the remote user's $HOME.
func WorktreePathFor(key, repoName, host string) (string, error) {
	if host != "" {
		root, err := RemoteWorktreesRoot(host)
		if err != nil {
			return "", err
		}
		return path.Join(root, Slugify(key), repoName), nil
	}
	return filepath.Join(paths.Worktrees(), Slugify(key), repoName), nil
}

// WorktreeExists reports whether a VALID worktree is at p: its .git pointer is there. Trusting a
// stored status instead launched agents into a missing cwd.
func WorktreeExists(p, host string) bool {
	if host != "" {
		return RemoteExists(host, p+"/.git")
	}
	_, err := os.Stat(filepath.Join(p, ".git"))
	return err == nil
}

func mkdirParent(p, host string) error {
	if host != "" {
		_, err := RunRemote(host, "mkdir -p "+ShellQuote(path.Dir(p)), 0)
		return err
	}
	return os.MkdirAll(filepath.Dir(p), 0o777)
}

// FetchOrigin is a bounded, best-effort `git fetch origin` (an unreachable origin must not hang a
// provision; callers ignore the error).
func FetchOrigin(repoPath, host string) error {
	_, err := Run(repoPath, host, fetchTimeout, "fetch", "origin")
	return err
}

// Capture is captureLocalChanges' outcome.
type Capture struct {
	State  string // clean | captured | pushed-ahead | wrong-branch | failed
	Branch string // wrong-branch
	Detail string // failed
}

// CaptureLocalChanges commits + pushes the SOURCE checkout's local work so freshly cut worktrees
// (which branch from origin/<base>) see it — only when the checkout is ON the base branch. Never errs.
func CaptureLocalChanges(repoPath, base, host string) Capture {
	git := func(args ...string) (string, error) { return Run(repoPath, host, 0, args...) }
	out, err := git("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return Capture{State: "failed", Detail: err.Error()}
	}
	branch := strings.TrimSpace(out)
	out, err = git("status", "--porcelain")
	if err != nil {
		return Capture{State: "failed", Detail: err.Error()}
	}
	dirty := strings.TrimSpace(out) != ""
	_, originErr := git("rev-parse", "--verify", "refs/remotes/origin/"+base)
	pushAhead := func() (bool, error) {
		if originErr != nil {
			return false, nil // no remote base: worktrees cut from local, nothing to push
		}
		ahead, err := git("rev-list", "--count", "origin/"+base+"..HEAD")
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(ahead) == "0" {
			return false, nil
		}
		_, err = git("push", "origin", base)
		return err == nil, err
	}
	if !dirty {
		if branch == base {
			pushed, err := pushAhead()
			if err != nil {
				return Capture{State: "failed", Detail: err.Error()}
			}
			if pushed {
				return Capture{State: "pushed-ahead"}
			}
		}
		return Capture{State: "clean"}
	}
	if branch != base {
		return Capture{State: "wrong-branch", Branch: branch}
	}
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-m", "wip: capture local changes before orchestrator spawn"}} {
		if _, err := git(args...); err != nil {
			return Capture{State: "failed", Detail: err.Error()}
		}
	}
	if _, err := pushAhead(); err != nil {
		return Capture{State: "failed", Detail: err.Error()}
	}
	return Capture{State: "captured"}
}

// ReleaseBranchFromRoot switches the repo's OWN checkout back to base so a worktree can own the
// branch it was parked on — only on a CLEAN tree (uncommitted work is the user's). false = could not.
func ReleaseBranchFromRoot(repoPath, base, host string) bool {
	out, err := Run(repoPath, host, 0, "status", "--porcelain")
	if err != nil || strings.TrimSpace(out) != "" {
		return false
	}
	// Plain checkout: git DWIMs origin/<base> into a tracking branch on a fresh clone.
	_, err = Run(repoPath, host, 0, "checkout", base)
	return err == nil
}

// CreateWorktree materialises a worktree for branch at worktreePath. It bails only when a VALID
// worktree is already there; a bare dir is a leftover from an interrupted add and is cleared. A
// "failed" add may still have done work (over ssh a dropped connection reports failure while git ran
// on), so the retry re-checks state and picks the matching command.
func CreateWorktree(repoPath, worktreePath, branch, base, host string) error {
	if err := mkdirParent(worktreePath, host); err != nil {
		return err
	}
	if WorktreeExists(worktreePath, host) {
		return nil
	}
	if err := clearPartial(repoPath, worktreePath, host); err != nil {
		return err
	}
	add := func(args ...string) error {
		_, err := Run(repoPath, host, worktreeAddTimeout, append([]string{"worktree", "add"}, args...)...)
		return err
	}
	if BranchExists(repoPath, branch, host) {
		return add(worktreePath, branch)
	}
	if add(worktreePath, "-b", branch, "origin/"+base) == nil {
		return nil
	}
	if WorktreeExists(worktreePath, host) {
		return nil
	}
	if err := clearPartial(repoPath, worktreePath, host); err != nil {
		return err
	}
	if BranchExists(repoPath, branch, host) {
		return add(worktreePath, branch)
	}
	return add(worktreePath, "-b", branch, base)
}

// SyncDetachedWorktree pins a worktree, DETACHED, to refs/<ref> (the PR reviewer's pull/<n>/head) and
// brings it to that ref's CURRENT tip — meant for every provision. The ref is fetched into a named
// remote-tracking ref (FETCH_HEAD is one slot shared with every other fetch); -f drops local edits,
// since nothing in a reviewer's tree is anyone's work. Offline, the last fetched tip stands.
func SyncDetachedWorktree(repoPath, worktreePath, ref, host string) error {
	tracking := "origin/" + ref
	_, _ = Run(repoPath, host, fetchTimeout, "fetch", "origin", "+refs/"+ref+":refs/remotes/"+tracking)
	if WorktreeExists(worktreePath, host) {
		_, err := Run(worktreePath, host, 0, "checkout", "--detach", "-f", tracking)
		return err
	}
	if err := mkdirParent(worktreePath, host); err != nil {
		return err
	}
	if err := clearPartial(repoPath, worktreePath, host); err != nil {
		return err
	}
	_, err := Run(repoPath, host, worktreeAddTimeout, "worktree", "add", "--detach", worktreePath, tracking)
	return err
}

// clearPartial removes a leftover dir from an interrupted add and prunes its dangling registration.
func clearPartial(repoPath, worktreePath, host string) error {
	if host != "" {
		if !RemoteExists(host, worktreePath) {
			return nil
		}
		if _, err := RunRemote(host, "rm -rf "+ShellQuote(worktreePath), 0); err != nil {
			return err
		}
	} else {
		if _, err := os.Lstat(worktreePath); err != nil {
			return nil
		}
		if err := os.RemoveAll(worktreePath); err != nil {
			return err
		}
	}
	_, _ = Run(repoPath, host, 0, "worktree", "prune")
	return nil
}

// BranchExists reports whether refs/heads/<branch> exists.
func BranchExists(repoPath, branch, host string) bool {
	_, err := Run(repoPath, host, 0, "rev-parse", "--verify", "refs/heads/"+branch)
	return err == nil
}

// MoveWorktreeAndBranch migrates a worktree and its local branch to a new path/name (a task re-keyed,
// a repo renamed). The dir moves first — the op a live session's lock makes fail — so a clean failure
// leaves disk and DB untouched; the caller repoints the row only on success. A gone dir is skipped
// (the next provision recreates it); the rename only when old exists and new does not. The remote
// branch is never renamed — a pushed branch / open PR keeps its name.
// ponytail: no rollback if the move lands and the rename then fails (needs the new branch to appear
// between check and rename).
func MoveWorktreeAndBranch(repoPath, oldPath, newPath, oldBranch, newBranch, host string) error {
	if WorktreeExists(oldPath, host) {
		if err := mkdirParent(newPath, host); err != nil {
			return err
		}
		if _, err := Run(repoPath, host, 0, "worktree", "move", oldPath, newPath); err != nil {
			return err
		}
	}
	if oldBranch != newBranch && BranchExists(repoPath, oldBranch, host) && !BranchExists(repoPath, newBranch, host) {
		if _, err := Run(repoPath, host, 0, "branch", "-m", oldBranch, newBranch); err != nil {
			return err
		}
	}
	return nil
}

// RemoveWorktree runs `git worktree remove [--force]`. Locally errors are ignored (it may be gone
// already); remotely it is fired detached — a teardown of N remote worktrees must not be N serial ssh
// round trips, and createWorktree self-heals anything a failed removal leaves.
func RemoveWorktree(repoPath, worktreePath string, force bool, host string) {
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, worktreePath)
	if host != "" {
		q := make([]string, len(args))
		for i, a := range args {
			q[i] = ShellQuote(a)
		}
		spawnDetached("ssh", append(SSHOpts(), host, "git -C "+ShellQuote(repoPath)+" "+strings.Join(q, " "))...)
		return
	}
	_, _ = Run(repoPath, "", 0, args...)
}

func lines(out string) []string {
	var r []string
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if l != "" {
			r = append(r, l)
		}
	}
	return r
}

// ListBranches is the repo's local branches; [] on any failure.
func ListBranches(repoPath, host string) []string {
	out, err := Run(repoPath, host, 0, "branch", "--format=%(refname:short)")
	if err != nil {
		return []string{}
	}
	return orEmpty(lines(out))
}

// ListRemoteBranches is `git branch -r` verbatim (origin/HEAD included); [] on any failure.
func ListRemoteBranches(repoPath, host string) []string {
	out, err := Run(repoPath, host, 0, "branch", "-r", "--format=%(refname:short)")
	if err != nil {
		return []string{}
	}
	return orEmpty(lines(out))
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// CurrentBranch is the checked-out branch, or "" when detached, unreadable or missing.
func CurrentBranch(dir, host string) string {
	out, err := Run(dir, host, 0, "branch", "--show-current")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// CreateBranch cuts branch in the repo ROOT (this switches the user's own checkout): from
// origin/<base>, else <base>. An existing branch is refused.
func CreateBranch(repoPath, branch, base string) error {
	if BranchExists(repoPath, branch, "") {
		return fmt.Errorf("branch %q already exists in %s; choose a different branch name or delete the existing branch",
			branch, filepath.Base(repoPath))
	}
	if _, err := Run(repoPath, "", 0, "checkout", "-b", branch, "origin/"+base); err == nil {
		return nil
	}
	_, err := Run(repoPath, "", 0, "checkout", "-b", branch, base)
	return err
}

// DetectDefaultBranch is the remote's HEAD (refs/remotes/<remote>/HEAD), else a local main, then
// master, else "main".
func DetectDefaultBranch(repoPath, host, remote string) string {
	if remote == "" {
		remote = "origin"
	}
	if out, err := Run(repoPath, host, 0, "symbolic-ref", "refs/remotes/"+remote+"/HEAD"); err == nil {
		prefix := "refs/remotes/" + remote + "/"
		if s := strings.TrimSpace(out); strings.HasPrefix(s, prefix) && len(s) > len(prefix) {
			return s[len(prefix):]
		}
	}
	for _, c := range []string{"main", "master"} {
		if _, err := Run(repoPath, host, 0, "rev-parse", "--verify", c); err == nil {
			return c
		}
	}
	return "main"
}

// RemoteURL is `git remote get-url origin`, or "".
func RemoteURL(repoPath, host string) string {
	out, err := Run(repoPath, host, 0, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// ── diff / changed files (the task page's Files + Diff tabs) ───────────────────

// ChangedFile is one path in a diff with its +/- counts.
type ChangedFile struct {
	Path      string `json:"path"`
	Status    string `json:"status"` // added | modified | deleted | renamed | untracked
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

func statusOf(letter string) string {
	switch {
	case strings.HasPrefix(letter, "A"):
		return "added"
	case strings.HasPrefix(letter, "D"):
		return "deleted"
	case strings.HasPrefix(letter, "R"):
		return "renamed"
	}
	return "modified"
}

// resolveBaseRef: origin/<base> (worktrees branch off origin), else a local <base>, else "".
func resolveBaseRef(repoPath, base, host string) string {
	for _, ref := range []string{"origin/" + base, base} {
		if _, err := Run(repoPath, host, 0, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
			return ref
		}
	}
	return ""
}

func numOr0(s string) int {
	if s == "-" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n
}

// parseDiff merges `diff --numstat` and `--name-status` into one list, keyed on the post-rename path.
func parseDiff(numstat, nameStatus string) []ChangedFile {
	type ad struct{ a, d int }
	adds := map[string]ad{}
	for _, line := range strings.Split(numstat, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 3 || parts[len(parts)-1] == "" {
			continue
		}
		adds[parts[len(parts)-1]] = ad{numOr0(parts[0]), numOr0(parts[1])}
	}
	out := []ChangedFile{}
	for _, line := range strings.Split(nameStatus, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		p := parts[len(parts)-1]
		if p == "" {
			continue
		}
		n := adds[p]
		out = append(out, ChangedFile{Path: p, Status: statusOf(parts[0]), Additions: n.a, Deletions: n.d})
	}
	return out
}

// ChangedFiles is what changed in scope "branch" (vs the base, three-dot) or "working" (vs HEAD, plus
// untracked files). [] on any failure.
func ChangedFiles(dir, scope, base, host string) []ChangedFile {
	git := func(args ...string) (string, error) { return Run(dir, host, 0, args...) }
	both := func(rng string) ([]ChangedFile, error) {
		ns, err := git("diff", "--numstat", rng)
		if err != nil {
			return nil, err
		}
		st, err := git("diff", "--name-status", rng)
		if err != nil {
			return nil, err
		}
		return parseDiff(ns, st), nil
	}
	if scope == "branch" {
		ref := resolveBaseRef(dir, base, host)
		if ref == "" {
			return []ChangedFile{}
		}
		files, err := both(ref + "...HEAD")
		if err != nil {
			return []ChangedFile{}
		}
		return files
	}
	files, err := both("HEAD")
	if err != nil {
		return []ChangedFile{}
	}
	out, err := git("ls-files", "--others", "--exclude-standard")
	if err != nil {
		return []ChangedFile{}
	}
	for _, l := range strings.Split(out, "\n") {
		if p := strings.TrimSpace(l); p != "" {
			files = append(files, ChangedFile{Path: p, Status: "untracked"})
		}
	}
	return files
}

// ListTrackedFiles is `git ls-files`; [] on failure.
func ListTrackedFiles(dir, host string) []string {
	out, err := Run(dir, host, 0, "ls-files")
	if err != nil {
		return []string{}
	}
	r := []string{}
	for _, l := range strings.Split(out, "\n") {
		if p := strings.TrimSpace(l); p != "" {
			r = append(r, p)
		}
	}
	return r
}

// ListAllBranches is local + origin short names (HEAD dropped, origin/ stripped), deduped, sorted.
func ListAllBranches(dir, host string) []string {
	out, err := Run(dir, host, 0, "branch", "-a", "--format=%(refname:short)")
	if err != nil {
		return []string{}
	}
	set := map[string]bool{}
	for _, raw := range strings.Split(out, "\n") {
		b := strings.TrimSpace(raw)
		if b == "" || strings.Contains(b, "HEAD") {
			continue
		}
		set[strings.TrimPrefix(b, "origin/")] = true
	}
	r := make([]string, 0, len(set))
	for b := range set {
		r = append(r, b)
	}
	sort.Strings(r)
	return r
}

// DiffText is the unified diff for a scope, optionally one file. An untracked file in working scope
// diffs against /dev/null (local only). context > 0 is git's -U<n> (0 = git's default of 3).
// "" on any failure.
func DiffText(dir, scope, base, file, host string, context int) string {
	diff := []string{"diff"}
	if context > 0 {
		diff = append(diff, "-U"+strconv.Itoa(context))
	}
	if scope == "branch" {
		ref := resolveBaseRef(dir, base, host)
		if ref == "" {
			return ""
		}
		args := append(diff, ref+"...HEAD")
		if file != "" {
			args = append(args, "--", file)
		}
		out, err := Run(dir, host, 0, args...)
		if err != nil {
			return ""
		}
		return out
	}
	args := append(diff, "HEAD")
	if file != "" {
		args = append(args, "--", file)
	}
	out, err := Run(dir, host, 0, args...)
	if err != nil {
		return ""
	}
	if strings.TrimSpace(out) != "" || file == "" || host != "" {
		return out
	}
	// --no-index exits non-zero when the files differ; the diff is on stdout either way.
	text, _ := runLocal(0, nil, "git", append(append([]string{"-C", dir}, diff...), "--no-index", "--", "/dev/null", file)...)
	return text
}
