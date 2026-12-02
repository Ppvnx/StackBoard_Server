package notify

import (
	"fmt"
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// wire is the notification resource (presentNotification): seconds → ms.
type wire struct {
	ID                    int64  `json:"id"`
	TaskID                *int64 `json:"task_id"`
	RunID                 *int64 `json:"run_id"`
	Type                  string `json:"type"`
	Title                 string `json:"title"`
	CreatedAt             int64  `json:"created_at"`
	ReadAt                *int64 `json:"read_at"`
	OrchestratorProjectID *int64 `json:"orchestrator_project_id"`
	ActionItemID          *int64 `json:"action_item_id"`
}

func present(n *Notification) wire {
	return wire{ID: n.ID, TaskID: n.TaskID, RunID: n.RunID, Type: n.Type, Title: n.Title,
		CreatedAt: api.Ms(n.CreatedAt), ReadAt: api.MsOrNull(n.ReadAt),
		OrchestratorProjectID: n.OrchestratorProjectID, ActionItemID: n.ActionItemID}
}

type deviceWire struct {
	ID        int64   `json:"id"`
	TokenTail string  `json:"token_tail"`
	Platform  string  `json:"platform"`
	Label     *string `json:"label"`
	CreatedAt int64   `json:"created_at"`
}

func presentDevice(d Device) deviceWire {
	return deviceWire{d.ID, tokenTail(d.Token), d.Platform, d.Label, api.Ms(d.CreatedAt)}
}

// Register serves /api/v2/notifications (the hub), /notifications/devices (FCM tokens) and
// /notifications/test (one notification through the REAL path, answering what FCM did).
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("GET /api/v2/notifications", api.Handle(func(r *http.Request) (any, error) {
		q := api.NewQuery(r)
		limit, _ := q.Int("limit", api.IntRule{Min: api.I(1), Max: api.I(500), Default: api.I(50)})
		taskID, _ := q.Int("task_id", api.IntRule{Positive: true})
		if err := q.Err(); err != nil {
			return nil, err
		}
		rows, err := s.List(r.Context(), int(limit), taskID)
		if err != nil {
			return nil, err
		}
		items := make([]wire, len(rows))
		for i, n := range rows {
			items[i] = present(n)
		}
		return map[string]any{"items": items, "unread": s.UnreadCount(r.Context())}, nil
	}))

	mux.HandleFunc("PATCH /api/v2/notifications", api.Handle(func(r *http.Request) (any, error) {
		var b struct {
			ReadAll    bool   `json:"read_all"`
			ReadID     *int64 `json:"read_id"`
			ReadTaskID *int64 `json:"read_task_id"`
			UnreadID   *int64 `json:"unread_id"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		ctx := r.Context()
		switch {
		case b.ReadAll:
			s.MarkAllRead(ctx)
		case b.ReadTaskID != nil:
			s.MarkTaskNotificationsRead(ctx, *b.ReadTaskID)
		case b.ReadID != nil:
			s.MarkRead(ctx, *b.ReadID)
		case b.UnreadID != nil:
			s.MarkUnread(ctx, *b.UnreadID)
		}
		return map[string]int64{"unread": s.UnreadCount(ctx)}, nil
	}))

	mux.HandleFunc("GET /api/v2/notifications/devices", api.Handle(func(r *http.Request) (any, error) {
		ds, err := s.Devices(r.Context())
		if err != nil {
			return nil, err
		}
		items := make([]deviceWire, len(ds))
		for i, d := range ds {
			items[i] = presentDevice(d)
		}
		return api.Items(items), nil
	}))

	mux.HandleFunc("POST /api/v2/notifications/devices", api.Handle(func(r *http.Request) (any, error) {
		var b struct {
			Token    string  `json:"token"`
			Platform *string `json:"platform"`
			Label    *string `json:"label"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		d, err := s.RegisterDevice(r.Context(), b.Token, b.Platform, b.Label)
		if err != nil {
			return nil, err
		}
		return presentDevice(*d), nil
	}))

	mux.HandleFunc("DELETE /api/v2/notifications/devices", api.Handle(func(r *http.Request) (any, error) {
		var b struct {
			ID    int64  `json:"id"`
			Token string `json:"token"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		if b.ID != 0 {
			if !s.RemoveDevice(r.Context(), b.ID, "") {
				return nil, api.NotFound("fcm device")
			}
		} else {
			s.RemoveDevice(r.Context(), 0, b.Token)
		}
		return map[string]bool{"deleted": true}, nil
	}))

	mux.HandleFunc("POST /api/v2/notifications/test", api.Handle(func(r *http.Request) (any, error) {
		var b struct {
			Type   string `json:"type"`
			TaskID *int64 `json:"taskId"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		ctx := r.Context()
		typ := b.Type
		if typ == "" {
			typ = "test"
		}
		var taskID int64
		if b.TaskID != nil {
			var one int
			if err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM task WHERE id = ?`, *b.TaskID).Scan(&one); err != nil {
				return nil, api.NotFound("task")
			}
			taskID = *b.TaskID
		}
		title := "Test Notification — This Is What StackBoard Alerts Look Like"
		if typ != "test" {
			title = fmt.Sprintf("Test Notification (%s) — This Is What StackBoard Alerts Look Like", typ)
		}
		created := s.Create(ctx, Opts{Category: typ, TaskID: taskID, Title: title, DeliverNow: true})
		if created == nil {
			return nil, api.Conflict(fmt.Sprintf("the %s notification category is muted, so nothing was written or sent", typ))
		}
		type out struct {
			wire
			FCM SendResult `json:"fcm"`
		}
		return out{present(created), s.DeliverPush(ctx, created)}, nil
	}))
}
