package presets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// RepoState is one of a preset's repos as it stands on THIS machine, so the setup assistant offers
// the one button that applies: nothing, Link, or Clone.
type RepoState struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Color  string `json:"color"`
	Path   string `json:"path"`   // where it is, or where cloning would put it: <parent_dir>/<name>
	Status string `json:"status"` // registered | on_disk | missing
	Tinted bool   `json:"tinted"` // registered AND already carrying Color
}

var githubSlug = regexp.MustCompile(`(?i)github\.com[:/]([^/]+)/([^/]+)`)

// ownerRepoFromRemote is lib/repos.ts ownerRepoFromRemote: "owner/repo", lowercased, or "".
func ownerRepoFromRemote(remote string) string {
	m := githubSlug.FindStringSubmatch(strings.TrimSuffix(remote, ".git"))
	if m == nil {
		return ""
	}
	return strings.ToLower(m[1] + "/" + m[2])
}

func (s *Service) parentDir() string {
	v, _ := s.Store.Get().Lookup("parent_dir").(string)
	return v
}

// RepoStates resolves a preset's repos against this machine: matched by remote slug FIRST (a checkout
// cloned under another name is still that repo), then by name or by the path cloning would use.
func (s *Service) RepoStates(p Preset) ([]RepoState, error) {
	out := []RepoState{}
	if len(p.Repos) == 0 {
		return out, nil
	}
	var registered []RepoIdentity
	if s.Repos != nil {
		var err error
		if registered, err = s.Repos.Identities(); err != nil {
			return nil, err
		}
	}
	parent := s.parentDir()
	for _, r := range p.Repos {
		slug := ownerRepoFromRemote(r.URL)
		var row *RepoIdentity
		for i, x := range registered {
			if slug != "" && x.RemoteURL != nil && ownerRepoFromRemote(*x.RemoteURL) == slug {
				row = &registered[i]
				break
			}
		}
		if row == nil {
			for i, x := range registered {
				if x.Name == r.Name || x.Path == filepath.Join(parent, r.Name) {
					row = &registered[i]
					break
				}
			}
		}
		st := RepoState{Name: r.Name, URL: r.URL, Color: r.Color}
		switch {
		case row != nil:
			st.Path, st.Status, st.Tinted = row.Path, "registered", row.Color != nil && *row.Color == r.Color
		default:
			st.Path, st.Status = filepath.Join(parent, r.Name), "missing"
			if isCheckout(st.Path) {
				st.Status = "on_disk"
			}
		}
		out = append(out, st)
	}
	return out, nil
}

func isCheckout(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

// cloneTimeout: a big repo on a slow network. ponytail: the clone runs inside the request (the client
// spins the row); a background job on the bus is the upgrade path if that bites.
const cloneTimeout = 15 * time.Minute

// SetupRepo sets one preset repo up: cloned when it is not here, registered either way, and tinted.
// linkPath is a checkout the user already has elsewhere — given one, nothing is ever cloned.
func (s *Service) SetupRepo(p Preset, name, linkPath string) (any, error) {
	var entry *Repo
	for i := range p.Repos {
		if p.Repos[i].Name == name {
			entry = &p.Repos[i]
			break
		}
	}
	if entry == nil {
		return nil, fmt.Errorf("preset %s has no repo %q", p.ID, name)
	}
	if s.Repos == nil {
		return nil, errors.New("repo registry unavailable")
	}
	dest := strings.TrimSpace(linkPath)
	if dest == "" {
		dest = filepath.Join(s.parentDir(), name)
	}
	if !isCheckout(dest) {
		if linkPath != "" {
			return nil, fmt.Errorf("%s is not a git repo", dest)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), cloneTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", "clone", entry.URL, dest)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			// Node's execFile message, which is what the row prints.
			return nil, fmt.Errorf("Command failed: git clone %s %s\n%s", entry.URL, dest, stderr.String())
		}
	}
	return s.Repos.AddTinted(dest, entry.Color)
}
