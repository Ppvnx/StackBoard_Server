package worktrees

import (
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
)

// Register mounts /api/v2/workspaces and /api/v2/workspaces/{id}.
func Register(mux *http.ServeMux, s *Service) {
	h := handlers{s}
	mux.HandleFunc("GET /api/v2/workspaces", api.Handle(h.list))
	mux.HandleFunc("POST /api/v2/workspaces", api.Handle(h.create))
	mux.HandleFunc("GET /api/v2/workspaces/{id}", api.Handle(h.get))
	mux.HandleFunc("PATCH /api/v2/workspaces/{id}", api.Handle(h.update))
	mux.HandleFunc("DELETE /api/v2/workspaces/{id}", api.Handle(h.remove))
}

type handlers struct{ s *Service }

var notFoundWorkspace = api.NotFound("workspace")

// list is every workspace on the board (archived tasks' are invisible); ?task_id= narrows it and a
// task that does not exist is a 404.
func (h handlers) list(r *http.Request) (any, error) {
	var taskID int64
	if q := r.URL.Query(); q.Has("task_id") {
		id, err := repos.PathID(q.Get("task_id"), "task")
		if err != nil {
			return nil, err
		}
		ok, err := h.s.taskExists(id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, api.NotFound("task")
		}
		taskID = id
	}
	items, err := h.s.OnBoard(taskID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items}, nil
}

// create attaches a repo to a task, elects it primary if the task has none, and provisions EAGERLY so
// the client's paths reflect reality. Idempotent: an attached repo returns its workspace. A failed
// provision is a 400 with git's message; the row stays (status failed) for a retry or a DELETE.
func (h handlers) create(r *http.Request) (any, error) {
	var body struct {
		TaskID        int64  `json:"task_id"`
		RepoID        int64  `json:"repo_id"`
		UseWorktree   *bool  `json:"use_worktree"`
		BaseBranch    string `json:"base_branch"`
		CreateBranch  bool   `json:"create_branch"`
		NewBranchName string `json:"new_branch_name"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	ok, err := h.s.taskExists(body.TaskID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, api.NotFound("task")
	}
	repo, err := h.s.Repos.Row(body.RepoID)
	if err != nil {
		return nil, err
	}
	if repo == nil {
		return nil, api.NotFound("repo")
	}
	useWorktree := body.UseWorktree == nil || *body.UseWorktree
	id, err := h.s.Attach(body.TaskID, body.RepoID, useWorktree, body.BaseBranch, body.CreateBranch, body.NewBranchName)
	if err != nil {
		return nil, api.Invalid(err.Error(), nil) // CreateBranch refused an existing branch: client-fixable
	}
	ws, err := h.s.ForTask(body.TaskID)
	if err != nil {
		return nil, err
	}
	if !anyPrimary(ws) {
		if _, err := h.s.SetPrimary(body.TaskID, id); err != nil {
			return nil, err
		}
	}
	if err := h.s.Provision(r.Context(), body.TaskID); err != nil {
		return nil, api.Invalid(err.Error(), nil)
	}
	w, err := h.s.Find(id)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, notFoundWorkspace
	}
	return w, nil
}

func anyPrimary(ws []Workspace) bool {
	for _, w := range ws {
		if w.IsPrimary {
			return true
		}
	}
	return false
}

func (h handlers) find(r *http.Request) (*Workspace, error) {
	id, err := repos.PathID(r.PathValue("id"), "workspace")
	if err != nil {
		return nil, err
	}
	w, err := h.s.Find(id)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, notFoundWorkspace
	}
	return w, nil
}

func (h handlers) get(r *http.Request) (any, error) { return h.find(r) }

// update elects this workspace its task's primary (demoting the incumbent). Idempotent.
func (h handlers) update(r *http.Request) (any, error) {
	w, err := h.find(r)
	if err != nil {
		return nil, err
	}
	var body struct {
		IsPrimary *bool `json:"is_primary"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	if body.IsPrimary != nil && *body.IsPrimary {
		if _, err := h.s.SetPrimary(w.TaskID, w.ID); err != nil {
			return nil, err
		}
	}
	got, err := h.s.Find(w.ID)
	if err != nil {
		return nil, err
	}
	if got == nil {
		return nil, notFoundWorkspace
	}
	return got, nil
}

// remove detaches the repo (the worktree on disk stays for the GC) and re-elects a primary if needed.
func (h handlers) remove(r *http.Request) (any, error) {
	w, err := h.find(r)
	if err != nil {
		return nil, err
	}
	if _, err := h.s.Detach(w.TaskID, w.ID); err != nil {
		return nil, err
	}
	rest, err := h.s.ForTask(w.TaskID)
	if err != nil {
		return nil, err
	}
	if len(rest) > 0 && !anyPrimary(rest) {
		if _, err := h.s.SetPrimary(w.TaskID, rest[0].ID); err != nil {
			return nil, err
		}
	}
	return map[string]bool{"deleted": true}, nil
}
