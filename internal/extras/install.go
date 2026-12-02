package extras

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// Installed is what an install produced: the entry a client then adds to settings.skills /
// settings.plugins. It is NOT added here — cloning and enabling are two decisions.
type Installed struct {
	ID     string  `json:"id"`
	Label  string  `json:"label"`
	Source string  `json:"source"` // absolute path of the local clone
	Kind   string  `json:"kind"`   // always "dir"
	Warn   *string `json:"warning"`
}

const gitTimeout = 120 * time.Second

var (
	shorthand = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)
	// JavaScript's \S, spelled out: RE2's \s is ASCII-only.
	gitURL     = regexp.MustCompile(`^(https?://|git@|ssh://|git://)[^\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]+$`)
	nameJunk   = regexp.MustCompile(`[^\w.-]`)
	trailGit   = regexp.MustCompile(`\.git$`)
	trailSlash = regexp.MustCompile(`/+$`)
)

// NormalizeURL is normalizeExtraUrl: owner/repo → its GitHub URL, a full git URL as is, anything else
// "". The URL reaches git as argv after `--`, and these two shapes cannot look like an option.
func NormalizeURL(raw string) string {
	s := strings.TrimSpace(raw)
	switch {
	case s == "":
		return ""
	case shorthand.MatchString(s):
		return "https://github.com/" + s + ".git"
	case gitURL.MatchString(s):
		return s
	}
	return ""
}

// DeriveName is deriveExtraName: owner + repo, not just repo — bare names collide (two "skills" repos
// would both land in, and later `git pull`, one directory).
func DeriveName(url string) string {
	u := trailSlash.ReplaceAllString(trailGit.ReplaceAllString(url, ""), "")
	parts := strings.FieldsFunc(u, func(r rune) bool { return r == '/' || r == ':' })
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	if name := nameJunk.ReplaceAllString(strings.Join(parts, "-"), "-"); name != "" {
		return name
	}
	return "extra"
}

// Install clones (or fast-forwards) a Skill/Plugin repo into ~/.stackboard/<group>/<owner-repo>.
// group is "skills" or "plugins" (the contract has checked it).
func Install(ctx context.Context, group, rawURL string) (*Installed, error) {
	url := NormalizeURL(rawURL)
	if url == "" {
		return nil, errors.New("expected a git URL or owner/repo (e.g. greensock/gsap-skills)")
	}
	name := DeriveName(url)
	parent := paths.Extras(group)
	dest := filepath.Join(parent, name)
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return nil, err
	}
	args := []string{"clone", "--depth", "1", "--", url, dest}
	if exists(filepath.Join(dest, ".git")) {
		args = []string{"-C", dest, "pull", "--ff-only"}
	}
	if out, err := git(ctx, args...); err != nil {
		return nil, errors.New("git: " + out)
	}

	label := name // prefer the canonical name from the plugin manifest, if present
	manifest := filepath.Join(dest, ".claude-plugin", "plugin.json")
	isPlugin := exists(manifest)
	if b, err := os.ReadFile(manifest); err == nil {
		var m struct{ Name any }
		if json.Unmarshal(b, &m) == nil {
			if n, ok := m.Name.(string); ok && n != "" {
				label = n
			}
		}
	}
	res := &Installed{ID: name, Label: label, Source: dest, Kind: "dir"}
	if !isPlugin && !exists(filepath.Join(dest, "skills")) && !exists(filepath.Join(dest, "SKILL.md")) {
		w := "Cloned, but no .claude-plugin/plugin.json or skills/ found — claude may not load it via --plugin-dir."
		res.Warn = &w
	}
	return res, nil
}

// git runs one command; on failure out is what it said (stderr, else stdout, else the error),
// whitespace-collapsed, its last 500 characters.
func git(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return strings.TrimSpace(stdout.String()), nil
	}
	out := stderr.String()
	if strings.TrimSpace(out) == "" {
		out = stdout.String()
	}
	if strings.TrimSpace(out) == "" {
		out = err.Error()
	}
	return sliceTail(collapse(out), 500), err
}
