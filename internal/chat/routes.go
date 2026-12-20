package chat

import (
	"fmt"
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/terminal"
)

// Register mounts /api/v2/chats.
func (m *Manager) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2/chats", api.Handle(func(r *http.Request) (any, error) {
		tid, err := terminal.TaskIDFilter(r)
		if err != nil {
			return nil, err
		}
		items := []Wire{}
		for _, c := range m.List() {
			if tid == nil || (c.TaskID != nil && *c.TaskID == *tid) {
				items = append(items, c)
			}
		}
		return map[string]any{"items": items}, nil
	}))
	mux.HandleFunc("POST /api/v2/chats", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			RepoID       *int64  `json:"repo_id"`
			TaskID       *int64  `json:"task_id"`
			Title        *string `json:"title"`
			LauncherName string  `json:"launcher_name"`
			Agent        string  `json:"agent"`
			Resume       string  `json:"resume"`
			New          bool    `json:"new"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		repoID := body.RepoID
		o := Opts{Title: body.Title, Resume: body.Resume, Agent: body.Agent, LauncherName: body.LauncherName, New: body.New}
		if body.TaskID != nil {
			repo, dir, ok, err := terminal.TaskCwd(m.d.DB, *body.TaskID)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, api.Invalid("task has no provisioned workspace yet", nil)
			}
			repoID, o.Cwd, o.TaskID = &repo.ID, dir, body.TaskID
		}
		if repoID == nil && body.Agent == "" {
			return nil, api.Invalid("repo_id, task_id or agent required", nil)
		}
		s, err := m.Start(repoID, o)
		if err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		return s.wire(), nil
	}))
	mux.HandleFunc("POST /api/v2/chats/{id}/messages", api.Handle(func(r *http.Request) (any, error) {
		var body struct {
			Text   string `json:"text"`
			Submit *bool  `json:"submit"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		id, err := terminal.SessionID(r, "chat")
		if err != nil {
			return nil, err
		}
		write := m.SubmitTo
		if body.Submit != nil && !*body.Submit {
			write = m.WriteTo
		}
		if !write(id, body.Text) {
			return nil, api.Conflict(fmt.Sprintf("chat %d is not active", id))
		}
		return terminal.OK, nil
	}))
	mux.HandleFunc("POST /api/v2/chats/{id}/resize", api.Handle(func(r *http.Request) (any, error) {
		var body struct{ Cols, Rows int }
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		id, err := terminal.SessionID(r, "chat")
		if err != nil {
			return nil, err
		}
		if !m.ResizeTo(id, body.Cols, body.Rows) {
			return nil, api.Conflict(fmt.Sprintf("chat %d is not active", id))
		}
		return terminal.OK, nil
	}))
	mux.HandleFunc("POST /api/v2/chats/{id}/stop", api.Handle(func(r *http.Request) (any, error) {
		id, err := terminal.SessionID(r, "chat")
		if err != nil {
			return nil, err
		}
		if !m.Stop(id) {
			return nil, api.NotFound(fmt.Sprintf("chat %d", id))
		}
		return terminal.OK, nil
	}))
	mux.HandleFunc("POST /api/v2/chats/{id}/uploads", api.Handle(func(r *http.Request) (any, error) {
		id, err := terminal.SessionID(r, "chat")
		if err != nil {
			return nil, err
		}
		cwd := m.Cwd(id)
		if cwd == "" {
			return nil, api.Conflict(fmt.Sprintf("chat %d is not active", id))
		}
		return terminal.SaveUploads(cwd, r, "")
	}))
}
