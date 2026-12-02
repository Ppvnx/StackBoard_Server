// Package procname decides what Activity Monitor calls a StackBoard process — the port of
// lib/process_name.mjs. The name a process shows under is its EXECUTABLE FILE's name, so a session
// is exec'd through a HARDLINK named "StackBoard Sessions" of whatever its launcher command
// resolves to: the same inode (same bytes, same signature, no copy), refreshed on every spawn so an
// upgrade is picked up next launch while a running session keeps the inode it started on.
package procname

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// The kernel keeps 31 characters of a name; both fit.
const (
	HostProcessName    = "StackBoard Server"
	SessionProcessName = "StackBoard Sessions"
)

// NamedExec is the path to exec execPath under name: dir/name, a hardlink of the real binary, made or
// refreshed as needed. execPath itself when the link cannot be made (another volume, an unwritable
// dir, a missing file) or the target is a #! script.
func NamedExec(execPath, name, dir string) string {
	real, err := filepath.EvalSymlinks(execPath)
	if err != nil || isScript(real) {
		return execPath
	}
	src, err := os.Stat(real)
	if err != nil {
		return execPath
	}
	target := filepath.Join(dir, name)
	if cur, err := os.Stat(target); err == nil && os.SameFile(cur, src) { // dev + inode
		return target
	}
	if os.MkdirAll(dir, 0o755) != nil {
		return execPath
	}
	// link + rename: two spawns at once never see a half-made or missing link.
	tmp := fmt.Sprintf("%s.%d.%d", target, os.Getpid(), time.Now().UnixNano())
	if os.Link(real, tmp) != nil {
		return execPath
	}
	if os.Rename(tmp, target) != nil {
		os.Remove(tmp)
		return execPath
	}
	return target
}

var unsafeWord = regexp.MustCompile(`[^\w.-]`)

// SessionLinkDir is the directory a session's link lives in: one per launcher COMMAND under binDir.
// A shared link was re-pointed at whichever harness spawned last — and a running Claude session
// re-execs its own path for its bundled tools, so every live session's grep ran the other harness.
func SessionLinkDir(binDir, word string) string {
	parts := regexp.MustCompile(`[\\/]`).Split(word, -1)
	base := parts[len(parts)-1]
	if base == "" {
		base = "cli"
	}
	return filepath.Join(binDir, unsafeWord.ReplaceAllString(base, "_"))
}

func isScript(file string) bool {
	f, err := os.Open(file)
	if err != nil {
		return true // unreadable: let the exec fail on its own path
	}
	defer f.Close()
	head := make([]byte, 2)
	n, _ := f.Read(head)
	return n == 2 && string(head) == "#!"
}

// FindOnPath is `which`: the first executable file called name on pathEnv; a name with a path
// separator is itself; "" when nothing answers.
func FindOnPath(name, pathEnv string) string {
	if strings.ContainsAny(name, `/\`) {
		return name
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		c := filepath.Join(dir, name)
		if fi, err := os.Stat(c); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return c
		}
	}
	return ""
}
