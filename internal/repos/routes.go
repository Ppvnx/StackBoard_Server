package repos

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
)

// Register mounts /api/v2/repos, /scan, /{id}, /{id}/branches and /{id}/sync. ghToken is passed to
// Sync (nil: gh's own login).
func Register(mux *http.ServeMux, s *Store, ghToken func(owner string) string) {
	h := handlers{s, ghToken}
	mux.HandleFunc("GET /api/v2/repos", api.Handle(h.list))
	mux.HandleFunc("POST /api/v2/repos", api.Handle(h.create))
	mux.HandleFunc("POST /api/v2/repos/scan", api.Handle(h.scan))
	mux.HandleFunc("GET /api/v2/repos/{id}", api.Handle(h.get))
	mux.HandleFunc("PATCH /api/v2/repos/{id}", api.Handle(h.update))
	mux.HandleFunc("DELETE /api/v2/repos/{id}", api.Handle(h.remove))
	mux.HandleFunc("GET /api/v2/repos/{id}/branches", api.Handle(h.branches))
	mux.HandleFunc("POST /api/v2/repos/{id}/sync", api.Handle(h.sync))
}

type handlers struct {
	s       *Store
	ghToken func(string) string
}

var notFoundRepo = api.NotFound("repo")

func (h handlers) list(*http.Request) (any, error) {
	items, err := h.s.List()
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items}, nil
}

// optHost is a body's ssh_host (nullish): "" when absent or null.
func optHost(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (h handlers) create(r *http.Request) (any, error) {
	var body struct {
		Path    string  `json:"path"`
		SSHHost *string `json:"ssh_host"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	added, err := h.s.Add(body.Path, optHost(body.SSHHost))
	if err != nil {
		return nil, api.Invalid(err.Error(), nil)
	}
	return added, nil
}

func (h handlers) scan(r *http.Request) (any, error) {
	var body struct {
		ParentDir string  `json:"parent_dir"`
		SSHHost   *string `json:"ssh_host"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	host := optHost(body.SSHHost)
	if host == "" {
		// The walk swallows a missing dir; "added 0, skipped 0" read as "you have no repos".
		dir, _ := filepath.Abs(body.ParentDir)
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			return nil, api.Invalid("directory does not exist: "+dir, nil)
		}
	}
	added, skipped, err := h.s.Scan(body.ParentDir, host)
	if err != nil {
		return nil, err
	}
	return map[string]any{"added": added, "skipped": skipped}, nil
}

func (h handlers) repo(r *http.Request) (*Repo, error) {
	id, err := PathID(r.PathValue("id"), "repo")
	if err != nil {
		return nil, err
	}
	repo, err := h.s.Get(id)
	if err != nil {
		return nil, err
	}
	if repo == nil {
		return nil, notFoundRepo
	}
	return repo, nil
}

func (h handlers) get(r *http.Request) (any, error) { return h.repo(r) }

// update is partial: an absent key is left alone, an explicit null colour clears it (the contract has
// already refused a malformed one, which must 400 — never silently clear the tint).
func (h handlers) update(r *http.Request) (any, error) {
	repo, err := h.repo(r)
	if err != nil {
		return nil, err
	}
	var body map[string]json.RawMessage
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	if raw, ok := body["ci_ignore_checks"]; ok {
		var checks []string
		if err := json.Unmarshal(raw, &checks); err != nil {
			return nil, api.Invalid("ci_ignore_checks must be an array of strings", nil)
		}
		if err := h.s.SetCIIgnoreChecks(repo.ID, checks); err != nil {
			return nil, err
		}
	}
	if raw, ok := body["color"]; ok {
		var color *string
		if err := json.Unmarshal(raw, &color); err != nil {
			return nil, api.Invalid("color must be a string or null", nil)
		}
		if err := h.s.SetColor(repo.ID, color); err != nil {
			return nil, err
		}
	}
	got, err := h.s.Get(repo.ID)
	if err != nil {
		return nil, err
	}
	if got == nil {
		return nil, notFoundRepo
	}
	return got, nil
}

func (h handlers) remove(r *http.Request) (any, error) {
	id, err := PathID(r.PathValue("id"), "repo")
	if err != nil {
		return nil, err
	}
	ok, err := h.s.Delete(id)
	if errors.Is(err, ErrInUse) {
		return nil, api.Conflict(err.Error())
	}
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, notFoundRepo
	}
	return map[string]bool{"deleted": true}, nil
}

// branches is ssh-aware, unlike the repo resource's current_branch (null for an ssh repo).
func (h handlers) branches(r *http.Request) (any, error) {
	repo, err := h.repo(r)
	if err != nil {
		return nil, err
	}
	host := repo.Host()
	var current *string
	if b := git.CurrentBranch(repo.Path, host); b != "" {
		current = &b
	}
	return map[string]any{
		"items":          git.ListBranches(repo.Path, host),
		"remote_items":   git.ListRemoteBranches(repo.Path, host),
		"current_branch": current,
	}, nil
}

// sync takes no body on purpose: every input is read from the remote.
func (h handlers) sync(r *http.Request) (any, error) {
	repo, err := h.repo(r)
	if err != nil {
		return nil, err
	}
	if repo.SSHHost != nil {
		return nil, api.Invalid("sync is not supported for remote (ssh) repos", nil)
	}
	res, err := h.s.Sync(repo.ID, h.ghToken)
	if err != nil {
		return nil, api.Invalid(err.Error(), nil)
	}
	return res, nil
}

// PathID is the v2 kit's pathId: z.coerce.number().int().positive(), else 400
// `invalid <what> id: "<raw>"`.
func PathID(raw, what string) (int64, error) {
	if n, ok := JSInt(raw); ok && n > 0 {
		return n, nil
	}
	q, _ := json.Marshal(raw)
	return 0, api.Invalid("invalid "+what+" id: "+string(q), nil)
}

// JSInt is JavaScript's Number(s) when it lands on an integer: whitespace-trimmed, "" is 0, 0x/0o/0b
// prefixes, exponents. ok is false for NaN, ±Infinity and fractions.
func JSInt(s string) (int64, bool) {
	s = strings.TrimFunc(s, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f' || r == 0xa0 || r == 0xfeff ||
			r == 0x1680 || (r >= 0x2000 && r <= 0x200a) || r == 0x2028 || r == 0x2029 || r == 0x202f || r == 0x205f || r == 0x3000
	})
	if s == "" {
		return 0, true
	}
	if len(s) > 2 && s[0] == '0' {
		base := 0
		switch s[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 0 {
			n, err := strconv.ParseUint(s[2:], base, 63)
			return int64(n), err == nil
		}
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-') {
			return 0, false // ParseFloat also takes "inf", "nan", "0x1p3", underscores — Number does not
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f != math.Trunc(f) || math.Abs(f) > 1<<53 {
		return 0, false
	}
	return int64(f), true
}
