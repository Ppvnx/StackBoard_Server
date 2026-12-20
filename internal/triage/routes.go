package triage

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/priority"
)

// Action is one of a row's usual moves, as a command line BBot can put in a proposal as it stands:
// the ids are the row's own, and a `<…>` is the one thing left for it to fill.
type Action struct {
	Label   string `json:"label"`
	Command []any  `json:"command"`
}

// sendPath is the review buffer's own route for a queued send (the client's approvalPath).
func sendPath(r priority.Row) string {
	id := strconv.FormatInt(r.RefID, 10)
	switch r.Kind {
	case "slack":
		return "/api/v2/slack/queue/" + id
	case "pr_comment":
		return "/api/v2/pr-comments/queue/" + id
	case "jira_update":
		return "/api/v2/jira-updates/" + id
	case "gmail":
		return "/api/v2/gmail/queue/" + id
	case "session_message":
		return "/api/v2/session-messages/" + id
	case "extension":
		if r.Extension != nil {
			return "/api/v2/extensions/" + *r.Extension + "/outbound/" + id
		}
	}
	return ""
}

// Actions is the menu for a row: what the app's own buttons do there. It is a convenience, not the
// vocabulary — any `task …` or `api …` line is a valid proposal — so a kind this switch has never
// heard of still gets Later, and BBot can still read its routes and propose over it.
func Actions(r priority.Row, item *actionitems.Item) []Action {
	id := strconv.FormatInt(r.RefID, 10)
	out := []Action{}
	add := func(label string, command ...any) { out = append(out, Action{label, command}) }
	type obj = map[string]any
	switch r.Kind {
	case "task":
		add("Send the card's agent a prompt — it gets it as soon as it is idle", "task", "inject", id, "<message>")
		add(`Answer the agent's question (only when a PENDING QUESTION is shown): the option's number; append "--text", "<words>" for a write-in`,
			"task", "answer", id, "<N>")
		add("Move the card: awaiting_feedback, in_review, in_testing, pending_done or awaiting_user_action",
			"task", "status", id, "<column>", "<why>")
		add("Move the card to Done", "api", "PATCH", "/api/v2/tasks/"+id, obj{"column_id": "done"})
		if r.PRURL != nil {
			act := "/api/v2/tasks/" + id + "/pr-act"
			add(`Comment on its PR — "LGTM" as the body is the user's own self-review`,
				"api", "POST", act, obj{"action": "comment", "url": *r.PRURL, "body": "<comment>"})
			add("Merge its PR", "api", "POST", act, obj{"action": "merge", "url": *r.PRURL})
			add("Ask for review in the repo's Slack channel (asked already ⇒ a nudge in the same thread)",
				"api", "POST", "/api/v2/tasks/"+id+"/review-request", obj{"url": *r.PRURL})
		}
		if r.Unread > 0 {
			add("Mark its notifications read", "api", "PATCH", "/api/v2/notifications", obj{"read_task_id": r.RefID})
		}
	case "action_item":
		base := "/api/v2/action-items/" + id
		accept := `Accept — does it, by kind: review_pr starts the reviewer, reply puts an agent on the thread, task files a card and starts its agent, other ticks it off. {"repo_id": N} picks the repo`
		body := obj{}
		// A reply or a task with no repo is filed and never started (a session needs a cwd), so the
		// move carries the repo for BBot to fill — `{}` read as "the agent is on it" and stopped there.
		if item != nil && item.RepoID == nil && (item.Kind == "reply" || item.Kind == "task") {
			accept += ` — this row has NO repo, and without one the ` + item.Kind + ` is filed but never starts: pick the repo it is about (stackboard api GET /api/v2/repos)`
			body = obj{"repo_id": "<repo id, a number>"}
		}
		add(accept, "api", "POST", base+"/accept", body)
		if item != nil && item.SourceLink != nil && strings.HasPrefix(*item.SourceLink, "/api/") {
			add("Run the item's own fix — the button its pane draws", "api", "POST", *item.SourceLink)
		}
		add("Change its kind (task | review_pr | reply | other) — then accept it in the same proposal",
			"api", "PATCH", base, obj{"kind": "<kind>"})
		add("Link it to the card that already does this — that closes the item",
			"api", "PATCH", base, obj{"task_id": "<task id, a number>"})
		add("Mark it done — the user already handled it", "api", "POST", base+"/done")
		add("Dismiss it — not worth doing", "api", "POST", base+"/dismiss")
	case "notification":
		add("Mark it read", "api", "PATCH", "/api/v2/notifications", obj{"read_id": r.RefID})
	default:
		if p := sendPath(r); p != "" {
			add("Send it now, as written", "api", "POST", p+"/approve")
			add("Cancel it — it is never sent", "api", "POST", p+"/cancel")
		}
	}
	if r.Kind != "extension" { // the defer body carries no extension (priority.Routes)
		add("Later — sink the row for an hour", "api", "POST", "/api/v2/priority/defer",
			obj{"kind": r.Kind, "ref_id": r.RefID, "deferred": true})
	}
	return out
}

type rowWire struct {
	Ref       string  `json:"ref"`
	Kind      string  `json:"kind"`
	Signal    string  `json:"signal"`
	Title     string  `json:"title"`
	Reason    string  `json:"reason"`
	TaskID    *int64  `json:"task_id"`
	PRURL     *string `json:"pr_url"`
	Extension *string `json:"extension"`
}

func wireOf(r priority.Row) rowWire {
	return rowWire{RefOf(r), r.Kind, r.Signal, r.Title, r.Reason, r.TaskID, r.PRURL, r.Extension}
}

// Detail is everything BBot reads about one row before it speaks.
type Detail struct {
	rowWire
	Context  string     `json:"context"`
	Actions  []Action   `json:"actions"`
	Previous []Proposal `json:"previous"`
	Notes    []Proposal `json:"notes"` // the user's rejection notes on every row: standing rules
}

// Show is a row's detail, or nil when the ref names nothing on the queue.
func (s *Service) Show(ctx context.Context, ref string, items *actionitems.Service) *Detail {
	row := s.Row(ctx, ref)
	if row == nil {
		return nil
	}
	var item *actionitems.Item
	text := ""
	if row.Kind == "action_item" && items != nil {
		if item = items.Get(ctx, row.RefID); item != nil {
			text = "Kind: " + item.Kind + " · raised from: " + item.Source + "\n\n" + items.BriefFor(item)
		}
	} else if s.Describe != nil {
		text = s.Describe(ctx, *row)
	}
	return &Detail{wireOf(*row), text, Actions(*row, item), s.On(ctx, ref), s.Notes(ctx)}
}

// Routes serves /api/v2/triage. items is what an action item's row is read from (nil: the row alone).
func Routes(mux *http.ServeMux, s *Service, items *actionitems.Service) {
	fail := func(err error) error {
		if errors.Is(err, errNotFound) {
			return api.NotFound("proposal")
		}
		return api.Conflict(err.Error())
	}
	state := func(r *http.Request) (any, error) {
		rows, err := s.Untriaged(r.Context())
		if err != nil {
			return nil, err
		}
		untriaged := make([]rowWire, len(rows))
		for i, row := range rows {
			untriaged[i] = wireOf(row)
		}
		enabled, supervised := s.Mode(r.Context())
		return map[string]any{"enabled": enabled, "supervised": supervised, "max_streak": s.MaxStreak(r.Context()),
			"kinds":     s.Kinds(r.Context()),
			"untriaged": untriaged, "items": s.List(r.Context()), "stats": s.Stats(r.Context())}, nil
	}
	mux.HandleFunc("GET /api/v2/triage", api.Handle(state))
	mux.HandleFunc("PATCH /api/v2/triage", api.Handle(func(r *http.Request) (any, error) {
		var b struct {
			Supervised *bool           `json:"supervised"`
			Kinds      map[string]bool `json:"kinds"`
			MaxStreak  *int            `json:"max_streak"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		if err := s.SetKinds(r.Context(), b.Kinds); err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		if b.MaxStreak != nil {
			if err := s.SetMaxStreak(r.Context(), *b.MaxStreak); err != nil {
				return nil, api.Invalid(err.Error(), nil)
			}
		}
		if b.Supervised != nil {
			if err := s.SetSupervised(r.Context(), *b.Supervised); err != nil {
				return nil, err
			}
		}
		return state(r)
	}))
	mux.HandleFunc("GET /api/v2/triage/rows/{ref}", api.Handle(func(r *http.Request) (any, error) {
		d := s.Show(r.Context(), r.PathValue("ref"), items)
		if d == nil {
			return nil, api.NotFound("queue row " + r.PathValue("ref"))
		}
		return d, nil
	}))
	mux.HandleFunc("POST /api/v2/triage", api.Handle(func(r *http.Request) (any, error) {
		var b struct {
			Ref      string  `json:"ref"`
			Summary  string  `json:"summary"`
			Reason   string  `json:"reason"`
			Commands [][]any `json:"commands"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		in := ProposeInput{Ref: strings.TrimSpace(b.Ref), Summary: b.Summary, Reason: b.Reason}
		for _, raw := range b.Commands {
			argv, err := Command(raw)
			if err != nil {
				return nil, api.Invalid(err.Error(), nil)
			}
			in.Commands = append(in.Commands, argv)
		}
		p, err := s.Propose(r.Context(), in)
		if err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		return p, nil
	}))
	mux.HandleFunc("POST /api/v2/triage/{id}/approve", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathID(r, "id", "proposal")
		if err != nil {
			return nil, err
		}
		p, err := s.Approve(r.Context(), id)
		if err != nil {
			return nil, fail(err)
		}
		return p, nil
	}))
	mux.HandleFunc("POST /api/v2/triage/{id}/reject", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathID(r, "id", "proposal")
		if err != nil {
			return nil, err
		}
		var b struct {
			Note string `json:"note"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		p, err := s.Reject(r.Context(), id, b.Note)
		if err != nil {
			return nil, fail(err)
		}
		return p, nil
	}))
}
