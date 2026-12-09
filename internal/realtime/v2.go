package realtime

import (
	"database/sql"
	"encoding/json"
	"strconv"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
)

// Bus event → v2 resource: what GET /api/v2/events serves. Port of lib/api_v2/events.ts.

// target is what one bus payload resolves to, before it becomes a frame.
type target struct {
	resource  string
	id        json.RawMessage // raw JSON; nil = undefined (fails the schema), "null" = collection-wide
	change    string          // "" = updated
	projectID *int64          // only a card has one
}

// fields are the payload keys any mapper reads. Decoding them from the serialized payload lets a
// typed struct and a raw JSON payload (the strangler bridge) map through one path.
type fields struct {
	TaskID    json.RawMessage `json:"taskId"`
	RunID     json.RawMessage `json:"runId"`
	ID        json.RawMessage `json:"id"`
	ManagerID json.RawMessage `json:"managerId"`
	URL       json.RawMessage `json:"url"`
	PRURL     json.RawMessage `json:"prUrl"`
	Kind      any             `json:"kind"`
}

type mapper func(p *fields, r resolver) []target

var null = json.RawMessage("null")

func one(resource string, id json.RawMessage) []target {
	return []target{{resource: resource, id: id}}
}

func whole(resource string) mapper {
	return func(*fields, resolver) []target { return one(resource, null) }
}

func byTask(p *fields, r resolver) []target { return []target{r.task(p.TaskID)} }
func byRun(p *fields, _ resolver) []target  { return one("run", p.RunID) }
func byPR(p *fields, _ resolver) []target   { return one("pr", p.PRURL) }

// v2Map is every bus event, resolved to the v2 resource it changes. It is COMPLETE on purpose — a
// test fails when a bus.Events name has no row — so a new event cannot ride the bus without someone
// deciding whether the v2 client hears it. nil is that decision: the terminal transport, which
// rides the terminal WebSocket (the only carrier of the all-time byte offset).
var v2Map = map[string]mapper{
	// The task family. resolver.task decides task-vs-card per event.
	bus.TaskColumnChanged:          byTask,
	bus.TaskJudgeUpdated:           byTask,
	bus.TaskSessionRenamed:         byTask,
	bus.TaskChanged:                byTask,
	bus.TaskQueueChanged:           byTask,
	bus.TaskQueueFlushing:          byTask,
	bus.TaskPastebinChanged:        byTask,
	bus.TaskBackgroundTasksChanged: byTask,
	bus.TaskSubagentsChanged:       byTask,
	// The row is normally gone when this fires, so it reads as a task; TS still runs the lookup,
	// so a card deleted-but-not-yet-gone reads as a card. Kept identical.
	bus.TaskDeleted: func(p *fields, r resolver) []target {
		t := r.task(p.TaskID)
		t.change = "deleted"
		return []target{t}
	},
	// A PR snapshot change ALSO changes the /api/v2/prs collection: without the second frame a PR
	// opened while a client runs never shows its chip until the client restarts.
	bus.CISnapshotChanged: func(p *fields, r resolver) []target {
		if p.Kind == "pr" {
			return []target{r.task(p.TaskID), {resource: "pr", id: p.URL}}
		}
		return []target{r.task(p.TaskID)}
	},
	bus.ManagerDecision:         byTask,
	bus.ManagerDecisionsCleared: byTask,
	bus.ManagerDecisionsChanged: byTask,
	bus.ManagerTaskActive:       byTask,

	bus.RunLifecycle:       byRun,
	bus.RunIdle:            byRun,
	bus.RunMetaChanged:     byRun,
	bus.RunCompacted:       byRun,
	bus.RunComposerChanged: byRun,
	bus.RunInputLocked:     byRun,

	bus.OneshotRunCreated: func(p *fields, _ resolver) []target {
		return []target{{resource: "oneshot_run", id: p.ID, change: "created"}}
	},
	bus.ExtensionChanged: func(p *fields, _ resolver) []target { return one("extension", p.ID) },

	bus.AuxActivityChanged: func(p *fields, _ resolver) []target { return one("aux_session", p.ID) },
	bus.ChatChanged:        func(p *fields, _ resolver) []target { return one("chat", p.ID) },
	bus.ManagerAssigned:    func(p *fields, _ resolver) []target { return one("manager_session", p.ManagerID) },
	bus.ManagerPoolChanged: whole("manager_session"),

	// PRs are identified by URL, which is what GET /api/v2/prs keys on too.
	bus.PRMerged:         func(p *fields, _ resolver) []target { return one("pr", p.URL) },
	bus.PRMergeBlocked:   byPR,
	bus.PRReviewReceived: byPR,
	bus.CIFailedOnPR:     byPR,

	bus.NotificationCreated: func(p *fields, _ resolver) []target {
		return []target{{resource: "notification", id: p.ID, change: "created"}}
	},
	bus.NotificationResurfaced: func(p *fields, _ resolver) []target { return one("notification", p.ID) },
	bus.NotificationResolved:   whole("notification"),
	bus.NotificationRead:       whole("notification"),
	bus.NotificationSilenced:   whole("nag"),
	bus.NagState:               whole("nag"),

	bus.FolderChanged:          whole("folder"),
	bus.ScheduledChanged:       whole("scheduled"),
	bus.SlackQueueChanged:      whole("slack_queue"),
	bus.PRCommentQueueChanged:  whole("pr_comment_queue"),
	bus.JiraUpdateQueueChanged: func(p *fields, _ resolver) []target { return one("jira_update", p.TaskID) },
	bus.ActionItemChanged:      whole("action_item"),
	bus.PriorityChanged:        whole("priority"),
	bus.PeopleChanged:          whole("people"),
	bus.GmailChanged:           whole("gmail"),
	bus.GmailQueueChanged:      whole("gmail_queue"),
	bus.StatsDirty:             whole("stats"),
	bus.UsageChanged:           whole("usage"),
	bus.StatusChanged:          func(p *fields, _ resolver) []target { return one("status", p.ID) },
	bus.MeetChanged:            whole("meet"),
	bus.AuthRequestsChanged:    whole("sign_in_request"),
	bus.RepoChanged:            whole("repo"),

	// Terminal transport — the terminal WebSocket, never duplicated here.
	bus.PtyData:       nil,
	bus.SizeChallenge: nil,
}

// eventResources is lib/api_v2/schemas/events.ts eventResource: every member addresses a real v2
// endpoint (docs/api_v2/events.md has the table).
var eventResources = map[string]bool{
	"task": true, "card": true, "run": true, "oneshot_run": true, "aux_session": true, "chat": true,
	"manager_session": true, "notification": true, "pr": true, "folder": true, "scheduled": true,
	"slack_queue": true, "pr_comment_queue": true, "jira_update": true, "action_item": true,
	"priority": true, "people": true, "stats": true, "usage": true, "status": true, "nag": true,
	"meet": true, "gmail": true, "gmail_queue": true, "extension": true, "sign_in_request": true, "repo": true,
}

// frame is v2EventSchema, field order included.
type frame struct {
	Resource  string          `json:"resource"`
	ID        json.RawMessage `json:"id"`
	Change    string          `json:"change"`
	ProjectID *int64          `json:"project_id"`
	Event     string          `json:"event"`
	Data      json.RawMessage `json:"data"`
}

// toV2Frames returns the serialized SSE frames for one emit — none when the event is not on the
// stream. A frame that fails v2EventSchema is logged and dropped, never shipped and never thrown
// into the bus (TS toV2Events).
func toV2Frames(name string, payload any, tasks Tasks) [][]byte {
	m := v2Map[name]
	if m == nil {
		return nil
	}
	data, err := marshal(payload)
	if err != nil {
		logf("[api/v2/events] %s payload did not serialize: %v", name, err)
		return nil
	}
	var p fields
	_ = json.Unmarshal(data, &p) // a key of the wrong type stays unset and fails the schema below
	var out [][]byte
	for _, t := range m(&p, resolver{tasks}) {
		f := frame{Resource: t.resource, Change: t.change, ProjectID: t.projectID, Event: name, Data: data}
		if f.Change == "" {
			f.Change = "updated"
		}
		var ok bool
		if f.ID, ok = canonicalID(t.id); !ok || !eventResources[f.Resource] || name == "" ||
			(f.ProjectID != nil && *f.ProjectID <= 0) || len(data) == 0 || data[0] != '{' {
			logf("[api/v2/events] frame failed its declared schema: %s → %s id=%s", name, t.resource, t.id)
			continue
		}
		b, err := marshal(f)
		if err != nil {
			continue
		}
		out = append(out, sseFrame(f.Resource, b))
	}
	return out
}

// canonicalID checks an id against `z.union([id, slug]).nullable()` — null, a positive safe
// integer, or a non-empty string — and returns it as JSON.stringify would write it.
func canonicalID(raw json.RawMessage) (json.RawMessage, bool) {
	if raw == nil {
		return nil, false // undefined: a missing key
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil, false
	}
	switch v := v.(type) {
	case nil:
		return null, true
	case string:
		if v == "" {
			return nil, false
		}
		b, err := marshal(v)
		return b, err == nil
	case float64:
		if n, ok := positiveInt(v); ok {
			return json.RawMessage(strconv.FormatInt(n, 10)), true
		}
	}
	return nil, false
}

const maxSafeInt = 1<<53 - 1

func positiveInt(f float64) (int64, bool) {
	if f < 1 || f > maxSafeInt || f != float64(int64(f)) {
		return 0, false
	}
	return int64(f), true
}

// ── task vs card ──────────────────────────────────────────────────────────

// Tasks is the task-table lookup the card resolution needs.
type Tasks interface {
	// Task returns a task's raw `orchestrator` JSON blob and its `jira_parent_key` ("" for NULL).
	// Archived rows count (TS getTask falls through to them). ok is false when there is no row.
	Task(id int64) (orchestrator, jiraParentKey string, ok bool)
	// EpicID returns the unarchived task whose jira_key is key (TS listTasks().find, id order).
	EpicID(jiraKey string) (id int64, ok bool)
}

type resolver struct{ tasks Tasks }

// task resolves a task id to `task` or to the orchestrator `card` it is. The bus has no card
// event — a card IS a task, moved by the same task.column_changed a board drag emits — but a v2
// client refetches a card through GET /api/v2/projects/{project_id}. A task is a card when its
// orchestrator blob has kind "child" and its jira_parent_key names an existing, unarchived epic;
// an orphaned card (epic deleted) reads as a task again, since no v2 URL answers for it.
func (r resolver) task(raw json.RawMessage) target {
	t := target{resource: "task", id: raw}
	var f float64
	if r.tasks == nil || json.Unmarshal(raw, &f) != nil {
		return t
	}
	id, ok := positiveInt(f)
	if !ok {
		return t
	}
	orch, parent, ok := r.tasks.Task(id)
	if !ok || parent == "" || !isChild(orch) {
		return t
	}
	if epic, ok := r.tasks.EpicID(parent); ok {
		t.resource, t.projectID = "card", &epic
	}
	return t
}

// isChild is parseOrchestrator(raw)?.kind === "child".
func isChild(orchestrator string) bool {
	var o map[string]any
	return json.Unmarshal([]byte(orchestrator), &o) == nil && o["kind"] == "child"
}

// SQLTasks reads the task table directly (same schema as the TS host). A query error reads as
// "no such row", so the frame still ships, as a plain task.
func SQLTasks(db *sql.DB) Tasks { return sqlTasks{db} }

type sqlTasks struct{ db *sql.DB }

func (s sqlTasks) Task(id int64) (string, string, bool) {
	var orch, parent sql.NullString
	err := s.db.QueryRow(`SELECT orchestrator, jira_parent_key FROM task WHERE id = ?`, id).Scan(&orch, &parent)
	return orch.String, parent.String, err == nil
}

func (s sqlTasks) EpicID(key string) (int64, bool) {
	var id int64
	err := s.db.QueryRow(`SELECT id FROM task WHERE archived = 0 AND jira_key = ? ORDER BY id ASC LIMIT 1`, key).Scan(&id)
	return id, err == nil
}
