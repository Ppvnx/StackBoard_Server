package actionitems

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

type wire struct {
	ID         int64   `json:"id"`
	Kind       string  `json:"kind"`
	Title      string  `json:"title"`
	Detail     string  `json:"detail"`
	Source     string  `json:"source"`
	SourceRef  string  `json:"source_ref"`
	SourceLink *string `json:"source_link"`
	PRURL      *string `json:"pr_url"`
	PRTitle    *string `json:"pr_title"`
	PRAuthor   *string `json:"pr_author"`
	RepoID     *int64  `json:"repo_id"`
	Status     string  `json:"status"`
	TaskID     *int64  `json:"task_id"`
	CreatedAt  int64   `json:"created_at"`
	ResolvedAt *int64  `json:"resolved_at"`
	Links      []Link  `json:"links"`
}

// Present is presentActionItem: seconds → ms.
func Present(it *Item) wire {
	links := it.Links
	if links == nil {
		links = []Link{}
	}
	return wire{it.ID, it.Kind, it.Title, it.Detail, it.Source, it.SourceRef, it.SourceLink, it.PRURL, it.PRTitle,
		it.PRAuthor, it.RepoID, it.Status, it.TaskID, api.Ms(it.CreatedAt), api.MsOrNull(it.ResolvedAt), links}
}

func presentAll(items []*Item) map[string][]wire {
	out := make([]wire, len(items))
	for i, it := range items {
		out[i] = Present(it)
	}
	return map[string][]wire{"items": out}
}

var digits = regexp.MustCompile(`^\d+$`)

// Routes serves /api/v2/action-items.
func Routes(mux *http.ServeMux, s *Service) {
	item := func(r *http.Request) (int64, *Item, error) {
		id, err := api.PathID(r, "id", "action item")
		if err != nil {
			return 0, nil, err
		}
		it := s.Get(r.Context(), id)
		if it == nil {
			return 0, nil, api.NotFound(fmt.Sprintf("action item %d", id))
		}
		return id, it, nil
	}
	pending := func(r *http.Request) (int64, *Item, error) {
		id, it, err := item(r)
		if err == nil && it.Status != "pending" {
			err = api.Conflict(fmt.Sprintf("action item %d is already %s", id, it.Status))
		}
		return id, it, err
	}
	reread := func(r *http.Request, id int64, fallback *Item) (any, error) {
		if it := s.Get(r.Context(), id); it != nil {
			return Present(it), nil
		}
		return Present(fallback), nil
	}

	mux.HandleFunc("GET /api/v2/action-items", api.Handle(func(r *http.Request) (any, error) {
		items, err := s.List(r.Context())
		if err != nil {
			return nil, err
		}
		return presentAll(items), nil
	}))

	// The propose_action_items MCP tool's door: the calling run's task decides the source.
	mux.HandleFunc("POST /api/v2/action-items", api.Handle(func(r *http.Request) (any, error) {
		ctx := r.Context()
		var b struct {
			Items []Proposal `json:"items"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		runParam := r.URL.Query().Get("run")
		var taskID int64
		found := false
		if digits.MatchString(runParam) {
			n, _ := strconv.ParseInt(runParam, 10, 64)
			found = s.DB.QueryRowContext(ctx, `SELECT task_id FROM agent_run WHERE id = ?`, n).Scan(&taskID) == nil
		}
		if !found {
			return nil, api.Invalid("couldn't resolve the calling session (?run=<id>)", nil)
		}
		in := ProposeInput{Source: "session", SourceRef: strconv.FormatInt(taskID, 10), Items: b.Items}
		meetingID, label, isMeeting := "", "", false
		if s.Deps.MeetingForCopilot != nil {
			meetingID, label, isMeeting = s.Deps.MeetingForCopilot(taskID)
		}
		if isMeeting {
			in.Source, in.SourceRef = "meet", meetingID
		}
		rows, err := s.Propose(ctx, in)
		if err != nil {
			return nil, err
		}
		if isMeeting {
			s.NotifyProposed(ctx, rows, label)
		}
		return presentAll(rows), nil
	}))

	mux.HandleFunc("PATCH /api/v2/action-items/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, it, err := pending(r)
		if err != nil {
			return nil, err
		}
		var b struct {
			Kind   *string `json:"kind"`
			TaskID *int64  `json:"task_id"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		if b.Kind == nil && b.TaskID == nil {
			return nil, api.Invalid("nothing to change — send `kind` or `task_id`", nil)
		}
		if b.Kind != nil {
			s.SetKind(r.Context(), id, *b.Kind)
		}
		if b.TaskID != nil {
			s.CloseTaskItem(r.Context(), id, *b.TaskID)
		}
		return reread(r, id, it)
	}))

	mux.HandleFunc("POST /api/v2/action-items/{id}/accept", api.Handle(func(r *http.Request) (any, error) {
		id, _, err := pending(r)
		if err != nil {
			return nil, err
		}
		raw, _ := io.ReadAll(r.Body)
		var b map[string]json.RawMessage
		_ = json.Unmarshal(raw, &b)
		var repo *int64
		repoRaw, setRepo := b["repo_id"]
		if setRepo {
			_ = json.Unmarshal(repoRaw, &repo)
		}
		it, err := s.Accept(r.Context(), id, repo, setRepo)
		if err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		return Present(it), nil
	}))

	resolve := func(status string) http.HandlerFunc {
		return api.Handle(func(r *http.Request) (any, error) {
			id, it, err := pending(r)
			if err != nil {
				return nil, err
			}
			s.Resolve(r.Context(), id, status)
			return reread(r, id, it)
		})
	}
	reopen := func(from string) http.HandlerFunc {
		return api.Handle(func(r *http.Request) (any, error) {
			id, it, err := item(r)
			if err != nil {
				return nil, err
			}
			if it.Status != from {
				return nil, api.Conflict(fmt.Sprintf("action item %d is %s, not %s", id, it.Status, from))
			}
			s.Reopen(r.Context(), id, from)
			return reread(r, id, it)
		})
	}
	mux.HandleFunc("POST /api/v2/action-items/{id}/done", resolve("done"))
	mux.HandleFunc("POST /api/v2/action-items/{id}/dismiss", resolve("dismissed"))
	mux.HandleFunc("POST /api/v2/action-items/{id}/undone", reopen("done"))
	mux.HandleFunc("POST /api/v2/action-items/{id}/undismiss", reopen("dismissed"))

	mux.HandleFunc("POST /api/v2/action-items/{id}/link-suggestion", api.Handle(func(r *http.Request) (any, error) {
		_, it, err := item(r)
		if err != nil {
			return nil, err
		}
		out, err := s.SuggestTaskLink(r.Context(), s.BriefFor(it))
		if err != nil {
			msg := strings.TrimSpace(err.Error())
			if msg == "" {
				msg = "the agent did not answer"
			}
			return nil, fmt.Errorf("%s", msg) // internal
		}
		return out, nil
	}))
}
