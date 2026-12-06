package git

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf16"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
)

// Claude project dirs (lib/memory.ts). Claude Code keys a session's history and memory/ by its cwd,
// so every worktree of a repo would start with an empty memory. Instead each worktree's project dir
// is a link (a symlink; a directory junction on Windows, which needs no privilege) to the repo's
// CANONICAL one. Always under $HOME/.claude/projects — not STACKBOARD_CLAUDE_PROJECTS, which only
// redirects the costs reader.

// EncodeCwd is Claude Code's project-dir name for a cwd (its sanitizePath): every UTF-16 unit outside
// [a-zA-Z0-9] becomes '-' — `_` too, so ~/dev/StackBoard_Client is `-Users-…-StackBoard-Client`.
// Mirroring only '/' and '.' looked in a dir that never exists, and every resume there started fresh.
// ponytail: Claude also cuts a name past 200 chars and appends a hash; no StackBoard cwd is that long.
func EncodeCwd(abs string) string {
	var b strings.Builder
	for _, r := range abs {
		if 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' {
			b.WriteRune(r)
		} else {
			b.WriteString(strings.Repeat("-", utf16.RuneLen(r)))
		}
	}
	return b.String()
}

func projectsRoot() string { return filepath.Join(paths.Home(), ".claude", "projects") }

// CanonicalProjectDir is the repo's own project dir.
func CanonicalProjectDir(repoPath string) string {
	return filepath.Join(projectsRoot(), EncodeCwd(repoPath))
}

// WorktreeProjectDir is the project dir Claude Code would use inside a worktree.
func WorktreeProjectDir(worktree string) string {
	return filepath.Join(projectsRoot(), EncodeCwd(worktree))
}

// Link states. The symlink_* names cover a junction too.
const (
	LinkCorrect = "symlink_correct"
	LinkWrong   = "symlink_wrong"
	LinkRealDir = "real_dir"
	LinkMissing = "missing"
)

// LinkInfo is a worktree project dir's state relative to the canonical one.
type LinkInfo struct {
	WorktreeProjectDir  string
	CanonicalProjectDir string
	State               string
	Target              string // set for the two link states
}

// samePath: POSIX byte-exact after resolving; Windows case- and separator-insensitive (a junction's
// readlink comes back in another case, and "wrong" would delete and recreate a good link forever).
func samePath(goos, a, b string) bool { return platform.SamePath(goos, a, b) }

// LinkState is which of the four states link is in. Lstat, never Stat: Stat follows a link whose
// target was deleted and reports "missing", and creating it then trips over EEXIST.
func LinkState(goos, link, target string) (state, linkTarget string) {
	fi, err := os.Lstat(link)
	if err != nil {
		return LinkMissing, ""
	}
	isLink := fi.Mode()&fs.ModeSymlink != 0 || (goos == "windows" && fi.Mode()&fs.ModeIrregular != 0)
	if !isLink {
		return LinkRealDir, ""
	}
	t, err := os.Readlink(link)
	if err != nil {
		return LinkRealDir, ""
	}
	if samePath(goos, t, target) {
		return LinkCorrect, t
	}
	return LinkWrong, t
}

// InspectLink is a local worktree's project-dir state.
func InspectLink(repoPath, worktree string) LinkInfo {
	c, w := CanonicalProjectDir(repoPath), WorktreeProjectDir(worktree)
	st, t := LinkState(runtime.GOOS, w, c)
	return LinkInfo{WorktreeProjectDir: w, CanonicalProjectDir: c, State: st, Target: t}
}

// LinkWorktree points the worktree's project dir at the canonical one (created with memory/). A real
// dir already there is migrated in first, canonical winning a name collision — history is never lost.
func LinkWorktree(repoPath, worktree string) error {
	c, w := CanonicalProjectDir(repoPath), WorktreeProjectDir(worktree)
	if err := os.MkdirAll(filepath.Join(c, "memory"), 0o777); err != nil {
		return err
	}
	switch st, _ := LinkState(runtime.GOOS, w, c); st {
	case LinkCorrect:
		return nil
	case LinkWrong:
		if err := os.Remove(w); err != nil {
			return err
		}
	case LinkRealDir:
		if err := migrateDir(w, c); err != nil {
			return err
		}
		if err := os.Remove(w); err != nil {
			return fmt.Errorf("failed to remove existing worktree project dir: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(w), 0o777); err != nil {
		return err
	}
	return linkDir(c, w)
}

// migrateDir moves every entry of src into dst. A stale `memory` symlink (an older design) is dropped;
// on a collision canonical wins and the src copy goes.
func migrateDir(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		from, to := filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())
		fi, err := os.Lstat(from)
		if err != nil {
			return err
		}
		if e.Name() == "memory" && fi.Mode()&fs.ModeSymlink != 0 {
			if err := os.Remove(from); err != nil {
				return err
			}
			continue
		}
		if _, err := os.Stat(to); err == nil {
			_ = os.Remove(from) // only an empty dir or a file goes — anything else is left, never lost
			continue
		}
		if err := os.Rename(from, to); err != nil {
			return err
		}
	}
	return nil
}

// RenameCanonicalProjectDir follows a repo DIRECTORY rename: the canonical dir moves to the name the
// new path encodes to (merging into an existing one, canonical winning), so history and memory/
// survive. Something unmigratable left behind stays where it is.
func RenameCanonicalProjectDir(oldRepoPath, newRepoPath string) error {
	from, to := CanonicalProjectDir(oldRepoPath), CanonicalProjectDir(newRepoPath)
	if from == to {
		return nil
	}
	if _, err := os.Stat(from); err != nil {
		return nil
	}
	if _, err := os.Stat(to); errors.Is(err, fs.ErrNotExist) {
		return os.Rename(from, to)
	}
	if err := migrateDir(from, to); err != nil {
		return err
	}
	_ = os.Remove(from)
	return nil
}

// UnlinkWorktreeProjectDir drops the link a MOVED worktree left behind (only ever a pointer); a real
// directory is left alone.
func UnlinkWorktreeProjectDir(repoPath, worktree string) error {
	w := WorktreeProjectDir(worktree)
	if st, _ := LinkState(runtime.GOOS, w, CanonicalProjectDir(repoPath)); st == LinkCorrect || st == LinkWrong {
		return os.Remove(w)
	}
	return nil
}

// ── remote twins (one ssh round trip each) ───────────────────────────────────

// RemoteProjectDir is the project dir for abs under host's $HOME.
func RemoteProjectDir(host, abs string) (string, error) {
	home, err := RemoteHome(host)
	if err != nil {
		return "", err
	}
	return home + "/.claude/projects/" + EncodeCwd(abs), nil
}

// InspectRemoteLink is InspectLink on host. It feeds a display surface, so ssh trouble degrades to
// "missing" (with ~-relative paths when even $HOME is unknown) instead of an error.
func InspectRemoteLink(host, repoPath, worktree string) LinkInfo {
	c, err1 := RemoteProjectDir(host, repoPath)
	w, err2 := RemoteProjectDir(host, worktree)
	if err1 != nil || err2 != nil {
		return LinkInfo{
			WorktreeProjectDir:  "~/.claude/projects/" + EncodeCwd(worktree),
			CanonicalProjectDir: "~/.claude/projects/" + EncodeCwd(repoPath),
			State:               LinkMissing,
		}
	}
	W := ShellQuote(w)
	out, err := RunRemote(host, "if [ -L "+W+" ]; then echo L; readlink "+W+"; elif [ -e "+W+" ]; then echo D; else echo M; fi", 0)
	info := LinkInfo{WorktreeProjectDir: w, CanonicalProjectDir: c, State: LinkMissing}
	if err != nil {
		return info
	}
	out = strings.TrimSpace(out)
	switch {
	case strings.HasPrefix(out, "L"):
		parts := strings.SplitN(out, "\n", 3)
		if len(parts) > 1 {
			info.Target = strings.TrimSpace(parts[1])
		}
		info.State = LinkWrong
		if info.Target == c {
			info.State = LinkCorrect
		}
	case out == "D":
		info.State = LinkRealDir
	}
	return info
}

// LinkRemoteWorktree is LinkWorktree on host, in one script: same canonical dir, migrate (canonical
// wins) and link.
func LinkRemoteWorktree(host, repoPath, worktree string) error {
	c, err := RemoteProjectDir(host, repoPath)
	if err != nil {
		return err
	}
	w, err := RemoteProjectDir(host, worktree)
	if err != nil {
		return err
	}
	script := strings.Join([]string{
		"C=" + ShellQuote(c),
		"W=" + ShellQuote(w),
		`mkdir -p "$C/memory"`,
		`if [ -L "$W" ]; then`,
		`  [ "$(readlink "$W")" = "$C" ] || ln -sfn "$C" "$W"`,
		`elif [ -d "$W" ]; then`,
		`  for f in "$W"/* "$W"/.[!.]*; do`,
		`    { [ -e "$f" ] || [ -L "$f" ]; } || continue`,
		`    if [ -e "$C/$(basename "$f")" ]; then rm -rf "$f"; else mv "$f" "$C/"; fi`,
		`  done`,
		`  rmdir "$W" && ln -s "$C" "$W"`,
		`else`,
		`  mkdir -p "$(dirname "$W")" && ln -s "$C" "$W"`,
		`fi`,
	}, "\n")
	_, err = RunRemote(host, script, 0)
	return err
}
