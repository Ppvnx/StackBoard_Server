package bus

import "encoding/json"

// The bus's events, one name and one payload type each — the port of lib/events.ts's
// StackboardEvents. JSON keys are reproduced EXACTLY, mixed casing included (notification.created
// is snake_case with three camelCase keys), because both SSE streams ship a payload verbatim and
// the client patches in place from it. Bus payloads keep DB units: `created_at` is unix seconds.
//
// Conventions: a TS `T | null` is a pointer with no omitempty (null still serializes); a TS
// optional `k?: T` is omitempty; a list is always sent as a list, never null (see MarshalJSON on
// the four payloads that carry one).
const (
	PRMerged                   = "pr.merged"
	CIFailedOnPR               = "ci.failed_on_pr"
	PRReviewReceived           = "pr.review_received"
	PRMergeBlocked             = "pr.merge_blocked"
	TaskColumnChanged          = "task.column_changed"
	FolderChanged              = "folder.changed"
	TaskJudgeUpdated           = "task.judge_updated"
	TaskSessionRenamed         = "task.session_renamed"
	TaskDeleted                = "task.deleted"
	TaskChanged                = "task.changed"
	TaskQueueChanged           = "task.queue_changed"
	TaskPastebinChanged        = "task.pastebin_changed"
	TaskBackgroundTasksChanged = "task.background_tasks_changed"
	TaskSubagentsChanged       = "task.subagents_changed"
	TaskQueueFlushing          = "task.queue_flushing"
	RunComposerChanged         = "run.composer_changed"
	ScheduledChanged           = "scheduled.changed"
	SlackQueueChanged          = "slack.queue_changed"
	PRCommentQueueChanged      = "pr_comment.queue_changed"
	JiraUpdateQueueChanged     = "jira_update.queue_changed"
	GmailChanged               = "gmail.changed"
	GmailQueueChanged          = "gmail.queue_changed"
	ActionItemChanged          = "action_item.changed"
	PriorityChanged            = "priority.changed"
	PeopleChanged              = "people.changed"
	UsageChanged               = "usage.changed"
	StatusChanged              = "status.changed"
	ExtensionChanged           = "extension.changed"
	RunLifecycle               = "run.lifecycle"
	ChatChanged                = "chat.changed"
	AuxActivityChanged         = "aux.activity_changed"
	RunMetaChanged             = "run.meta_changed"
	RunIdle                    = "run.idle"
	ManagerAssigned            = "manager.assigned"
	ManagerPoolChanged         = "manager.pool_changed"
	ManagerTaskActive          = "manager.task_active"
	RunCompacted               = "run.compacted"
	RunInputLocked             = "run.input_locked"
	CISnapshotChanged          = "ci.snapshot_changed"
	NotificationCreated        = "notification.created"
	NotificationResolved       = "notification.resolved"
	NotificationRead           = "notification.read"
	NotificationResurfaced     = "notification.resurfaced"
	ManagerDecision            = "manager.decision"
	ManagerDecisionsCleared    = "manager.decisions_cleared"
	ManagerDecisionsChanged    = "manager.decisions_changed"
	OneshotRunCreated          = "oneshot_run.created"
	NotificationSilenced       = "notification.silenced"
	NagState                   = "nag.state"
	StatsDirty                 = "stats.dirty"
	MeetChanged                = "meet.changed"
	AuthRequestsChanged        = "auth.requests_changed"
	RepoChanged                = "repo.changed"
	PtyData                    = "pty.data"
	SizeChallenge              = "size.challenge"
)

// Events is every event name with a zero value of its payload type, in lib/events.ts order. It is
// the ONE table: realtime's v2 mapping is tested against it, so a new event cannot be added here
// without someone deciding which stream it rides.
var Events = []struct {
	Name    string
	Payload any
}{
	{PRMerged, PRMergedPayload{}},
	{CIFailedOnPR, CIFailedOnPRPayload{}},
	{PRReviewReceived, PRReviewReceivedPayload{}},
	{PRMergeBlocked, PRMergeBlockedPayload{}},
	{TaskColumnChanged, TaskColumnChangedPayload{}},
	{FolderChanged, Empty{}},
	{TaskJudgeUpdated, TaskJudgeUpdatedPayload{}},
	{TaskSessionRenamed, TaskSessionRenamedPayload{}},
	{TaskDeleted, TaskRef{}},
	{TaskChanged, TaskRef{}},
	{TaskQueueChanged, TaskQueueChangedPayload{}},
	{TaskPastebinChanged, TaskPastebinChangedPayload{}},
	{TaskBackgroundTasksChanged, TaskRef{}},
	{TaskSubagentsChanged, TaskRef{}},
	{TaskQueueFlushing, TaskQueueFlushingPayload{}},
	{RunComposerChanged, RunComposerChangedPayload{}},
	{ScheduledChanged, Empty{}},
	{SlackQueueChanged, Pending{}},
	{PRCommentQueueChanged, Pending{}},
	{JiraUpdateQueueChanged, JiraUpdateQueueChangedPayload{}},
	{GmailChanged, Empty{}},
	{GmailQueueChanged, Pending{}},
	{ActionItemChanged, Pending{}},
	{PriorityChanged, PriorityChangedPayload{}},
	{PeopleChanged, Empty{}},
	{UsageChanged, Empty{}},
	{StatusChanged, StatusChangedPayload{}},
	{ExtensionChanged, ExtensionChangedPayload{}},
	{RunLifecycle, RunLifecyclePayload{}},
	{ChatChanged, ChatChangedPayload{}},
	{AuxActivityChanged, AuxActivityChangedPayload{}},
	{RunMetaChanged, RunRef{}},
	{RunIdle, RunRef{}},
	{ManagerAssigned, ManagerAssignedPayload{}},
	{ManagerPoolChanged, ManagerPoolChangedPayload{}},
	{ManagerTaskActive, ManagerTaskActivePayload{}},
	{RunCompacted, RunRef{}},
	{RunInputLocked, RunInputLockedPayload{}},
	{CISnapshotChanged, CISnapshotChangedPayload{}},
	{NotificationCreated, NotificationCreatedPayload{}},
	{NotificationResolved, NotificationResolvedPayload{}},
	{NotificationRead, NotificationReadPayload{}},
	{NotificationResurfaced, NotificationResurfacedPayload{}},
	{ManagerDecision, ManagerDecisionPayload{}},
	{ManagerDecisionsCleared, TaskRef{}},
	{ManagerDecisionsChanged, ManagerDecisionsChangedPayload{}},
	{OneshotRunCreated, OneshotRunCreatedPayload{}},
	{NotificationSilenced, NotificationSilencedPayload{}},
	{NagState, NagStatePayload{}},
	{StatsDirty, Empty{}},
	{MeetChanged, Empty{}},
	{AuthRequestsChanged, Empty{}},
	{RepoChanged, Empty{}},
	{PtyData, PtyDataPayload{}},
	{SizeChallenge, SizeChallengePayload{}},
}

// Empty is the payload of a pure nudge (TS `Record<string, never>`): it serializes as {}.
type Empty struct{}

// TaskRef is the payload of every event that names only a task.
type TaskRef struct {
	TaskID int64 `json:"taskId"`
}

// RunRef is the payload of every event that names only a run (and its task).
type RunRef struct {
	RunID  int64 `json:"runId"`
	TaskID int64 `json:"taskId"`
}

// Pending carries a queue's pending count, for a nav badge.
type Pending struct {
	Pending int64 `json:"pending"`
}

type PRMergedPayload struct {
	URL      string  `json:"url"`
	TaskID   int64   `json:"taskId"`
	MergedAt *string `json:"mergedAt"`
	Title    *string `json:"title"`
}

type CIFailedOnPRPayload struct {
	RunURL       string  `json:"runUrl"`
	WorkflowName *string `json:"workflowName"`
	TaskID       int64   `json:"taskId"`
	PRURL        *string `json:"prUrl"`
	PRTitle      *string `json:"prTitle"`
	JiraKey      string  `json:"jiraKey"`
}

type PRReviewReceivedPayload struct {
	TaskID         int64   `json:"taskId"`
	PRURL          string  `json:"prUrl"`
	PRTitle        *string `json:"prTitle"`
	JiraKey        string  `json:"jiraKey"`
	Feedback       string  `json:"feedback"`
	Reviewers      string  `json:"reviewers"`
	HandledThrough string  `json:"handledThrough"`
}

type PRMergeBlockedPayload struct {
	TaskID  int64   `json:"taskId"`
	PRURL   string  `json:"prUrl"`
	PRTitle *string `json:"prTitle"`
	JiraKey string  `json:"jiraKey"`
	Reason  string  `json:"reason"` // "conflicts" | "behind"
}

type TaskColumnChangedPayload struct {
	TaskID int64   `json:"taskId"`
	Column string  `json:"column"`
	From   *string `json:"from"`
}

type TaskJudgeUpdatedPayload struct {
	TaskID int64   `json:"taskId"`
	Column *string `json:"column"`
	Reason *string `json:"reason"`
	Source *string `json:"source"` // "judge" | "agent" | "auto" | "manager" | "user"
	At     *int64  `json:"at"`
}

type TaskSessionRenamedPayload struct {
	TaskID    int64   `json:"taskId"`
	SessionID *string `json:"sessionId"`
}

type TaskQueueChangedPayload struct {
	TaskID   int64    `json:"taskId"`
	Messages []string `json:"messages"`
}

func (p TaskQueueChangedPayload) MarshalJSON() ([]byte, error) {
	type plain TaskQueueChangedPayload
	p.Messages = list(p.Messages)
	return json.Marshal(plain(p))
}

type TaskPastebinChangedPayload struct {
	TaskID  int64  `json:"taskId"`
	Content string `json:"content"`
}

type TaskQueueFlushingPayload struct {
	TaskID int64  `json:"taskId"`
	FireAt *int64 `json:"fireAt"` // epoch ms, null when no flush is pending
}

type RunComposerChangedPayload struct {
	RunID   int64 `json:"runId"`
	TaskID  int64 `json:"taskId"`
	HasText bool  `json:"hasText"`
}

type JiraUpdateQueueChangedPayload struct {
	TaskID  int64 `json:"taskId"`
	Pending int64 `json:"pending"`
}

type PriorityChangedPayload struct {
	Ranked int64 `json:"ranked"`
}

type StatusChangedPayload struct {
	ID string `json:"id"`
	OK bool   `json:"ok"`
}

type ExtensionChangedPayload struct {
	ID string `json:"id"`
}

type RunLifecyclePayload struct {
	RunID  int64  `json:"runId"`
	TaskID int64  `json:"taskId"`
	Status string `json:"status"` // "running" | "exited" | "killed"
}

type ChatChangedPayload struct {
	ID int64 `json:"id"`
}

type AuxActivityChangedPayload struct {
	ID       int64  `json:"id"`
	TaskID   int64  `json:"taskId"`
	Activity string `json:"activity"` // "working" | "idle" | "needs_input"
}

type ManagerAssignedPayload struct {
	ManagerID         int64  `json:"managerId"`
	NotificationID    int64  `json:"notificationId"`
	NotificationTitle string `json:"notificationTitle"`
	FreshSpawn        bool   `json:"freshSpawn"`
}

type ManagerPoolChangedPayload struct {
	Busy int64 `json:"busy"`
}

type ManagerTaskActivePayload struct {
	TaskID int64 `json:"taskId"`
	Active bool  `json:"active"`
}

type RunInputLockedPayload struct {
	RunID  int64  `json:"runId"`
	TaskID int64  `json:"taskId"`
	Locked bool   `json:"locked"`
	Reason string `json:"reason"`
}

type CISnapshotChangedPayload struct {
	TaskID int64  `json:"taskId"`
	Kind   string `json:"kind"` // "pr" | "run"
	URL    string `json:"url"`
}

// NotificationCreatedPayload is the full new hub row. Its casing is mixed ON PURPOSE (the row's
// own columns, plus computed camelCase hints) and created_at/read_at are unix SECONDS.
type NotificationCreatedPayload struct {
	ID                    int64  `json:"id"`
	TaskID                *int64 `json:"task_id"`
	RunID                 *int64 `json:"run_id"`
	Type                  string `json:"type"`
	Title                 string `json:"title"`
	CreatedAt             int64  `json:"created_at"`
	ReadAt                *int64 `json:"read_at"`
	OrchestratorProjectID *int64 `json:"orchestratorProjectId"`
	ActionItemID          *int64 `json:"action_item_id"`
	Unread                int64  `json:"unread"`
	Toast                 bool   `json:"toast"`
	ToastSilent           bool   `json:"toastSilent"`
	ToastSound            string `json:"toastSound"`
}

type NotificationResolvedPayload struct {
	IDs    []int64 `json:"ids"`
	Unread int64   `json:"unread"`
	Source string  `json:"source,omitempty"` // "manager", or absent
}

func (p NotificationResolvedPayload) MarshalJSON() ([]byte, error) {
	type plain NotificationResolvedPayload
	p.IDs = list(p.IDs)
	return json.Marshal(plain(p))
}

type NotificationReadPayload struct {
	IDs    []int64 `json:"ids"`
	Unread int64   `json:"unread"`
}

func (p NotificationReadPayload) MarshalJSON() ([]byte, error) {
	type plain NotificationReadPayload
	p.IDs = list(p.IDs)
	return json.Marshal(plain(p))
}

type NotificationResurfacedPayload struct {
	ID     int64 `json:"id"`
	Unread int64 `json:"unread"`
}

// Decision is one Manager decision row as the bus carries it (created_at in unix seconds).
type Decision struct {
	ID               int64   `json:"id"`
	TaskID           int64   `json:"task_id"`
	NotificationID   *int64  `json:"notification_id"`
	Summary          string  `json:"summary"`
	ManagerSessionID *string `json:"manager_session_id"`
	CreatedAt        int64   `json:"created_at"`
}

type ManagerDecisionPayload struct {
	TaskID   int64    `json:"taskId"`
	Decision Decision `json:"decision"`
}

type ManagerDecisionsChangedPayload struct {
	TaskID    int64      `json:"taskId"`
	Decisions []Decision `json:"decisions"`
}

func (p ManagerDecisionsChangedPayload) MarshalJSON() ([]byte, error) {
	type plain ManagerDecisionsChangedPayload
	p.Decisions = list(p.Decisions)
	return json.Marshal(plain(p))
}

type OneshotRunCreatedPayload struct {
	ID      int64  `json:"id"`
	AgentID string `json:"agentId"`
	TaskID  *int64 `json:"taskId"`
}

type NotificationSilencedPayload struct {
	Seconds float64 `json:"seconds"` // a settings value, so not necessarily whole
}

type NagStatePayload struct {
	Playing        bool   `json:"playing"`
	Sound          string `json:"sound"`
	BackgroundOnly bool   `json:"backgroundOnly"`
}

// PtyDataPayload is one raw PTY output chunk. Offset is the byte position of its FIRST char in
// the session's all-time output. It rides the legacy stream only with ?pty=1, never /api/v2/events.
type PtyDataPayload struct {
	RunID  int64  `json:"runId"`
	Data   string `json:"data"`
	Offset int64  `json:"offset"`
}

type SizeChallengePayload struct {
	RunID          int64  `json:"runId"`
	ExceptViewerID string `json:"exceptViewerId,omitempty"`
}

// list turns a nil slice into an empty one: TS always emits an array, and a client patching in
// place from `data` must never read null where it expects a list.
func list[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
