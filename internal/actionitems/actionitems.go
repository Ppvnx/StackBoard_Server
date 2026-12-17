// Package actionitems is lib/action_items.ts and /api/v2/action-items: what StackBoard proposes the
// user do next, and what it does when they say yes.
//
// A row sits `pending` until the user accepts, ticks (`done`) or dismisses it — deliberately NO
// auto-accept timer. A kind listed in `priority.auto_resolve` is never asked about: it is resolved
// at PROPOSAL time, per row, best-effort (a throwing accept leaves it pending), and not announced.
// (source, source_ref) is proposed over once (title dedup, case-insensitive); a `pr_url` is
// proposed over once ACROSS sources — except a `dismissed` row never suppresses, and a re-ask after
// a settled row's resolved_at is a NEW row carrying the old task; a folded proposal becomes an
// action_item_link. An ALERT (`alert_key`: every firing of one alert rule) is proposed over once the
// same way, task/other only — so a rule that fires daily is ONE item until the user settles it.
// Accept DOES the thing by kind: `task` ⇒ a board task (and, with a repo, its
// agent); `review_pr` ⇒ the open reviewer sent back, else a new one; `reply` ⇒ a SESSION on the
// thread — the item's `detail` is the ASK, never a message to send; `other` ⇒ a tick. `accepted`
// has no undo. Every status change routes through notify's EmitActionItemsChanged, which reads the
// announcement of an answered item: a card-less notification IS an item, and they live and die
// together.
package actionitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Item is one action_item row with its links. Timestamps are unix SECONDS.
type Item struct {
	ID         int64
	Kind       string // task | review_pr | reply | other
	Title      string
	Detail     string
	Source     string // meet | slack | session | gmail | extension | notification
	SourceRef  string
	SourceLink *string
	PRURL      *string
	PRTitle    *string
	PRAuthor   *string
	RepoID     *int64
	Status     string // pending | accepted | done | dismissed
	TaskID     *int64
	CreatedAt  int64
	ResolvedAt *int64
	Links      []Link
}

// Link is one more (source, source_ref) an item was raised from.
type Link struct {
	Source    string `json:"source"`
	SourceRef string `json:"source_ref"`
}

// Proposal is one proposed item (actionItemProposalSchema).
type Proposal struct {
	Kind    string  `json:"kind"`
	Title   string  `json:"title"`
	Detail  string  `json:"detail"`
	PRURL   *string `json:"pr_url"`
	Repo    *string `json:"repo"`
	Message *int64  `json:"message"`
}

// PRMeta is what GitHub says about a PR: did the user write it, its title and author. Unknown
// (gh missing, offline, a repo no account sees) is the zero value — and KEEPS the item.
type PRMeta struct {
	Mine          bool
	Title, Author *string
}

// ReplyInput is what a reply session is started from.
type ReplyInput struct {
	RowID         int64 // the slack_activity / gmail_thread row the ref names
	Title, Detail string
	RepoID        *int64
}

// Deps are the other subsystems' halves. Each is optional: nil behaves as the TS host does when
// that subsystem has nothing to say (or, for an accept path, refuses with a reason).
type Deps struct {
	// MeetingForCopilot (meet): the live meeting whose copilot runs on taskID.
	MeetingForCopilot func(taskID int64) (id, label string, ok bool)
	// PRMeta (github): `gh pr view <url> --json author,title` against every logged-in account.
	PRMeta func(ctx context.Context, url string) PRMeta
	// OpenPrReviewTask / RecheckPrReview / StartPrReview (github, lib/pr_review_task).
	OpenPrReviewTask func(ctx context.Context, url string) *int64
	RecheckPrReview  func(ctx context.Context, url, context string) *int64
	StartPrReview    func(ctx context.Context, url, context string) (taskID int64, err error)
	// StartSlackReply (slack) / StartEmailReply (google) / AcceptExtensionReply (extensions): the
	// reply session; an error leaves the row pending with its message.
	StartSlackReply      func(ctx context.Context, in ReplyInput) (int64, error)
	StartEmailReply      func(ctx context.Context, in ReplyInput) (int64, error)
	AcceptExtensionReply func(ctx context.Context, it *Item) (*int64, error)
	// Wake (agent-driver, lib/auto_start wake rule "action_item"): start an accepted task's agent.
	Wake func(ctx context.Context, taskID int64, prompt, reason string) error
	// Brief context per source (briefFor): the Slack thread, the email thread, the meeting transcript.
	SlackContext       func(conversationID int64) (text string, ok bool)
	GmailContext       func(threadRowID int64) (text string, ok bool)
	MeetTranscriptPath func(meetingID string) string
	// RunOneShot (mcp-oneshot) runs the slack_link agent for SuggestTaskLink.
	RunOneShot func(ctx context.Context, agentID, system, user string) (string, error)
	// SlackLinkAgent is the resolved slack_link agent's system prompt and user template.
	SlackLinkAgent func() (system, userTemplate string, ok bool)
	// GhLogins / PrVerdict (github) feed SweepReviewedPrItems.
	GhLogins  func(ctx context.Context) []string
	PrVerdict func(ctx context.Context, url string) (state string, approvers []string, ok bool)
}

// Service is the action-item store.
type Service struct {
	DB       *sql.DB
	Settings func() settings.Settings
	Notify   *notify.Service
	Tasks    *tasks.Service
	Deps     Deps
	// Triaged: is this KIND of item handed to BBot Triage? Then it is not auto-resolved — BBot's
	// proposal is what happens to it. nil = never.
	Triaged func(ctx context.Context, kind string) bool

	alertKeyCol sync.Once // db.EnsureActionItemAlertKey, on first use
}

func (s *Service) ensureAlertKey(ctx context.Context) {
	s.alertKeyCol.Do(func() {
		if err := db.EnsureActionItemAlertKey(ctx, s.DB); err != nil {
			log.Printf("[action-items] alert_key: %v", err)
		}
	})
}

// RecentLimit is how many resolved rows the list keeps beneath the pending ones.
const RecentLimit = 30

func (s *Service) changed(ctx context.Context) {
	if s.Notify != nil {
		s.Notify.EmitActionItemsChanged(ctx)
	}
}

func (s *Service) exec(ctx context.Context, q string, args ...any) int64 {
	res, err := s.DB.ExecContext(ctx, q, args...)
	if err != nil {
		log.Printf("[action-items] %v", err)
		return 0
	}
	n, _ := res.RowsAffected()
	return n
}

const cols = `id, kind, title, detail, source, source_ref, source_link, pr_url, pr_title, pr_author,
  repo_id, status, task_id, created_at, resolved_at`

func (s *Service) query(ctx context.Context, q string, args ...any) ([]*Item, error) {
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Item
	for rows.Next() {
		var it Item
		if err := rows.Scan(&it.ID, &it.Kind, &it.Title, &it.Detail, &it.Source, &it.SourceRef, &it.SourceLink,
			&it.PRURL, &it.PRTitle, &it.PRAuthor, &it.RepoID, &it.Status, &it.TaskID, &it.CreatedAt, &it.ResolvedAt); err != nil {
			return nil, err
		}
		it.Links = []Link{}
		out = append(out, &it)
	}
	return out, rows.Err()
}

// withLinks attaches each row's extra sources in one query.
func (s *Service) withLinks(ctx context.Context, items []*Item) []*Item {
	if len(items) == 0 {
		return items
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(items)), ",")
	args := make([]any, len(items))
	byID := map[int64]*Item{}
	for i, it := range items {
		args[i] = it.ID
		byID[it.ID] = it
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT item_id, source, source_ref FROM action_item_link WHERE item_id IN (`+ph+`)`, args...)
	if err != nil {
		return items
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var l Link
		if rows.Scan(&id, &l.Source, &l.SourceRef) == nil && byID[id] != nil {
			byID[id].Links = append(byID[id].Links, l)
		}
	}
	return items
}

// sourceLive: an item from a switched-off extension's source is not listed, queued or accepted.
func (s *Service) sourceLive(it *Item) bool {
	ext := map[string]string{"slack": "slack", "gmail": "google"}[it.Source]
	if it.Source == "extension" {
		ext, _, _ = strings.Cut(it.SourceRef, ":")
	}
	return ext == "" || s.Settings == nil || s.Settings().ExtensionEnabled(ext)
}

// List is listActionItems: pending newest first, then the 30 most recently resolved.
func (s *Service) List(ctx context.Context) ([]*Item, error) {
	pending, err := s.query(ctx, `SELECT `+cols+` FROM action_item WHERE status = 'pending' ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	recent, err := s.query(ctx, `SELECT `+cols+` FROM action_item WHERE status != 'pending' ORDER BY resolved_at DESC, id DESC LIMIT ?`, RecentLimit)
	if err != nil {
		return nil, err
	}
	var out []*Item
	for _, it := range append(pending, recent...) {
		if s.sourceLive(it) {
			out = append(out, it)
		}
	}
	return s.withLinks(ctx, out), nil
}

// Get is getActionItem; nil when absent.
func (s *Service) Get(ctx context.Context, id int64) *Item {
	items, err := s.query(ctx, `SELECT `+cols+` FROM action_item WHERE id = ?`, id)
	if err != nil || len(items) == 0 {
		return nil
	}
	return s.withLinks(ctx, items)[0]
}

// ProposeInput is one source's proposals.
type ProposeInput struct {
	Source, SourceRef string
	SourceLink        *string
	Items             []Proposal
	// DedupeRefLike widens the title gate past this one ref (a LIKE pattern, `<conversation>:%`).
	DedupeRefLike string
	// AskedAt is when the ask was made (unix seconds; 0 = now): a re-ask after a settled row's
	// resolution is new work.
	AskedAt int64
	// TaskID is the card the items are about, for a producer that knows it.
	TaskID int64
	// AlertKey names the alert this source is one firing of ("" = not an alert). Its task/other
	// proposals fold into the alert's open item exactly as a known pr_url folds.
	AlertKey string
}

type seen struct {
	id         int64
	status     string
	resolvedAt *int64
	taskID     *int64
	source     string // the row's own (source, source_ref): a fold never links a row to itself
	ref        string
}

// alertFoldable: a reply is owed per thread and a PR per PR, so only investigation-shaped asks fold.
func alertFoldable(kind string, prURL *string) bool {
	return (kind == "task" || kind == "other") && prURL == nil
}

// openAlert is the newest non-dismissed row for an alert key, if any.
func (s *Service) openAlert(ctx context.Context, key string, except int64) (seen, bool) {
	var sn seen
	err := s.DB.QueryRowContext(ctx, `SELECT id, status, resolved_at, source, source_ref FROM action_item
       WHERE alert_key = ? AND status != 'dismissed' AND id != ? ORDER BY id DESC LIMIT 1`, key, except).
		Scan(&sn.id, &sn.status, &sn.resolvedAt, &sn.source, &sn.ref)
	return sn, err == nil
}

// link folds (source, ref) into item sn — unless that IS the row's own source.
func (s *Service) link(ctx context.Context, sn seen, source, ref string) {
	if sn.source != source || sn.ref != ref {
		s.exec(ctx, `INSERT OR IGNORE INTO action_item_link (item_id, source, source_ref) VALUES (?, ?, ?)`, sn.id, source, ref)
	}
}

// Propose is proposeActionItems. Returns the rows written, in order (auto-resolved ones already
// stamped).
func (s *Service) Propose(ctx context.Context, in ProposeInput) ([]*Item, error) {
	s.ensureAlertKey(ctx)
	askedAt := in.AskedAt
	if askedAt == 0 {
		askedAt = time.Now().Unix()
	}
	var like any
	if in.DedupeRefLike != "" {
		like = in.DedupeRefLike
	}
	existing := map[string]bool{}
	rows, err := s.DB.QueryContext(ctx, `SELECT title FROM action_item
       WHERE source = ? AND (source_ref = ? OR (? IS NOT NULL AND source_ref LIKE ?))`, in.Source, in.SourceRef, like, in.DedupeRefLike)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var t string
		if rows.Scan(&t) == nil {
			existing[strings.ToLower(t)] = true
		}
	}
	rows.Close()
	prSeen := map[string]seen{}
	rows, err = s.DB.QueryContext(ctx, `SELECT id, pr_url, status, resolved_at, task_id FROM action_item
       WHERE pr_url IS NOT NULL AND status != 'dismissed'`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var sn seen
		var url string
		if rows.Scan(&sn.id, &url, &sn.status, &sn.resolvedAt, &sn.taskID) == nil {
			prSeen[strings.ToLower(url)] = sn
		}
	}
	rows.Close()
	repoIDs := map[string]int64{}
	if rr, err := s.DB.QueryContext(ctx, `SELECT id, name FROM repo`); err == nil {
		for rr.Next() {
			var id int64
			var name string
			if rr.Scan(&id, &name) == nil {
				if _, dup := repoIDs[strings.ToLower(name)]; !dup {
					repoIDs[strings.ToLower(name)] = id
				}
			}
		}
		rr.Close()
	}
	var alert seen
	alertHit := false
	if in.AlertKey != "" {
		alert, alertHit = s.openAlert(ctx, in.AlertKey, 0)
	}

	out := []*Item{}
	for _, p := range in.Items {
		title := strings.TrimSpace(p.Title)
		if title == "" || existing[strings.ToLower(title)] {
			continue
		}
		existing[strings.ToLower(title)] = true
		var prURL *string
		if p.PRURL != nil && strings.TrimSpace(*p.PRURL) != "" {
			u := strings.TrimSpace(*p.PRURL)
			prURL = &u
		}
		var sn seen
		var hit bool
		if prURL != nil {
			sn, hit = prSeen[strings.ToLower(*prURL)]
		}
		reAsk := hit && sn.status != "pending" && sn.resolvedAt != nil && askedAt > *sn.resolvedAt
		if hit && !reAsk {
			s.exec(ctx, `INSERT OR IGNORE INTO action_item_link (item_id, source, source_ref) VALUES (?, ?, ?)`, sn.id, in.Source, in.SourceRef)
			continue
		}
		kind := p.Kind
		if kind == "review_pr" && prURL == nil {
			kind = "other"
		}
		alertKey := "" // stored for every new row: NULL is left to rows from before the column
		if in.AlertKey != "" && alertFoldable(kind, prURL) {
			alertKey = in.AlertKey
			// The pr_url rule: an open item, or a settled one this ask predates, takes the firing.
			if alertHit && (alert.status == "pending" || alert.resolvedAt == nil || askedAt <= *alert.resolvedAt) {
				s.link(ctx, alert, in.Source, in.SourceRef)
				continue
			}
		}
		var prior *int64
		if kind == "review_pr" && prURL != nil && s.Deps.OpenPrReviewTask != nil {
			prior = s.Deps.OpenPrReviewTask(ctx, *prURL)
		}
		if prior == nil && reAsk {
			prior = sn.taskID
		}
		var meta PRMeta
		if kind == "review_pr" && prURL != nil && s.Deps.PRMeta != nil {
			meta = s.Deps.PRMeta(ctx, *prURL)
		}
		if meta.Mine {
			continue
		}
		// Already reviewed by you, or merged/closed: nothing to ask. The sweep would settle it, but only
		// on the next PR cron — after an auto_resolve accept has already spawned a reviewer.
		if kind == "review_pr" && prURL != nil && s.prItemVerdict(ctx, *prURL) != "" {
			continue
		}
		var repo *int64
		if p.Repo != nil {
			if id, ok := repoIDs[strings.ToLower(strings.TrimSpace(*p.Repo))]; ok && strings.TrimSpace(*p.Repo) != "" {
				repo = &id
			}
		}
		task := prior
		if task == nil && in.TaskID != 0 {
			t := in.TaskID
			task = &t
		}
		var id int64
		if err := s.DB.QueryRowContext(ctx, `INSERT INTO action_item
           (kind, title, detail, source, source_ref, source_link, pr_url, pr_title, pr_author, repo_id, task_id, alert_key)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
			kind, title, strings.TrimSpace(p.Detail), in.Source, in.SourceRef, in.SourceLink, prURL, meta.Title, meta.Author, repo, task, alertKey).Scan(&id); err != nil {
			return nil, err
		}
		if prURL != nil {
			prSeen[strings.ToLower(*prURL)] = seen{id: id, status: "pending", taskID: prior}
		}
		if alertKey != "" { // the firing's other asks fold into the row it just opened
			alert, alertHit = seen{id: id, status: "pending", source: in.Source, ref: in.SourceRef}, true
		}
		if it := s.Get(ctx, id); it != nil {
			out = append(out, it)
		}
	}
	s.autoResolve(ctx, out)
	if len(out) > 0 {
		s.changed(ctx)
	}
	return out, nil
}

// autoResolve does the kinds `priority.auto_resolve` says never to ask about (EMPTY by default).
func (s *Service) autoResolve(ctx context.Context, rows []*Item) {
	var table map[string]string
	if s.Settings != nil {
		var v struct {
			Priority struct {
				AutoResolve map[string]string `json:"auto_resolve"`
			} `json:"priority"`
		}
		_ = s.Settings().Decode(&v)
		table = v.Priority.AutoResolve
	}
	for i, r := range rows {
		action := table[r.Kind]
		if (action != "accept" && action != "dismiss") || (s.Triaged != nil && s.Triaged(ctx, r.Kind)) {
			continue // "off" (or unset): ask the user
		}
		var err error
		if action == "accept" {
			_, err = s.Accept(ctx, r.ID, nil, false)
		} else {
			s.Resolve(ctx, r.ID, "dismissed")
		}
		if err != nil {
			log.Printf("[action-items] could not auto-%s item %d: %v", action, r.ID, err)
			continue
		}
		if it := s.Get(ctx, r.ID); it != nil {
			rows[i] = it
		}
	}
}

// HasProposalsFor is hasProposalsFor: has this source been asked about (as a row or a link)?
func (s *Service) HasProposalsFor(ctx context.Context, source, ref string) bool {
	var one int
	if s.DB.QueryRowContext(ctx, `SELECT 1 FROM action_item WHERE source = ? AND source_ref = ? LIMIT 1`, source, ref).Scan(&one) == nil {
		return true
	}
	return s.DB.QueryRowContext(ctx, `SELECT 1 FROM action_item_link WHERE source = ? AND source_ref = ? LIMIT 1`, source, ref).Scan(&one) == nil
}

// LegacyPending is every pending row of a source written before alert_key existed, newest first:
// (id, source_ref) pairs for the producer that can tell which alert each is, to hand to KeyAlert.
func (s *Service) LegacyPending(ctx context.Context, source string) (ids []int64, refs []string) {
	s.ensureAlertKey(ctx)
	rows, err := s.DB.QueryContext(ctx, `SELECT id, source_ref FROM action_item
       WHERE source = ? AND status = 'pending' AND alert_key IS NULL ORDER BY id DESC`, source)
	if err != nil {
		return nil, nil
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var ref string
		if rows.Scan(&id, &ref) == nil {
			ids, refs = append(ids, id), append(refs, ref)
		}
	}
	return ids, refs
}

// KeyAlert stamps a legacy row's alert key — and when a newer pending item already holds that alert,
// folds the row into it as Propose would have: its sources linked there, the row dismissed (Reopen
// undoes it). Fed newest first, a backlog of one alert's firings collapses into its newest item.
func (s *Service) KeyAlert(ctx context.Context, id int64, key string) {
	var kind, source, ref string
	var prURL *string
	if s.DB.QueryRowContext(ctx, `SELECT kind, source, source_ref, pr_url FROM action_item WHERE id = ?`, id).
		Scan(&kind, &source, &ref, &prURL) != nil {
		return
	}
	if !alertFoldable(kind, prURL) {
		key = ""
	}
	s.exec(ctx, `UPDATE action_item SET alert_key = ? WHERE id = ?`, key, id)
	if key == "" {
		return
	}
	into, ok := s.openAlert(ctx, key, id)
	if !ok || into.status != "pending" {
		return
	}
	s.link(ctx, into, source, ref)
	s.exec(ctx, `UPDATE OR IGNORE action_item_link SET item_id = ? WHERE item_id = ?`, into.id, id)
	s.Resolve(ctx, id, "dismissed")
}

// ConvID is slackConvId / gmailRowId: the conversation (or thread row) a `<id>:<message>` ref names.
func ConvID(ref string) int64 {
	head, _, _ := strings.Cut(ref, ":")
	n, _ := strconv.ParseInt(head, 10, 64)
	return n
}

// ErrNotPending is the accept refusal for a row that is no longer pending.
var ErrNotPending = errors.New("not pending")

// Accept is acceptActionItem. repoID: nil = keep the row's repo (setRepo false), else the override
// (a nil *int64 with setRepo true clears it). The error's message is for the user; the row stays
// pending.
func (s *Service) Accept(ctx context.Context, id int64, repoID *int64, setRepo bool) (*Item, error) {
	row := s.Get(ctx, id)
	if row == nil || row.Status != "pending" || !s.sourceLive(row) {
		return nil, fmt.Errorf("action item %d is not pending", id)
	}
	repo := row.RepoID
	if setRepo {
		repo = repoID
	}
	var taskID *int64
	switch row.Kind {
	case "task":
		brief := s.BriefFor(row)
		in := tasks.CreateInput{Title: row.Title, Description: brief}
		if repo != nil {
			in.RepoIDs = []int64{*repo}
		}
		if row.Source == "slack" {
			in.SlackPermalink = row.SourceLink
		}
		t, err := s.Tasks.Create(ctx, in)
		if err != nil {
			return nil, err
		}
		_, _ = s.Tasks.SetPastebin(ctx, t.ID, brief)
		taskID = &t.ID
		if repo != nil {
			go s.startTaskAgent(t.ID, brief)
		}
	case "review_pr":
		if row.PRURL == nil {
			return nil, errors.New("this item names no PR to review")
		}
		brief := s.BriefFor(row)
		if s.Deps.RecheckPrReview != nil {
			taskID = s.Deps.RecheckPrReview(ctx, *row.PRURL, brief)
		}
		if taskID == nil {
			if s.Deps.StartPrReview == nil {
				return nil, errors.New("the PR reviewer is not available on this host")
			}
			t, err := s.Deps.StartPrReview(ctx, *row.PRURL, brief)
			if err != nil {
				return nil, err
			}
			taskID = &t
		}
		// The Slack ask the review came from, as a Create task link; a re-asked reviewer keeps its first.
		if row.Source == "slack" && row.SourceLink != nil {
			_ = s.Tasks.BackfillSlackPermalink(ctx, *taskID, *row.SourceLink)
		}
	case "reply":
		in := ReplyInput{RowID: ConvID(row.SourceRef), Title: row.Title, Detail: row.Detail, RepoID: repo}
		switch row.Source {
		case "gmail":
			if s.Deps.StartEmailReply == nil {
				return nil, errors.New("replying by email is not available on this host")
			}
			t, err := s.Deps.StartEmailReply(ctx, in)
			if err != nil {
				return nil, err
			}
			taskID = &t
		case "extension":
			if s.Deps.AcceptExtensionReply == nil {
				return nil, errors.New("the extension that raised this item is not loaded")
			}
			t, err := s.Deps.AcceptExtensionReply(ctx, row)
			if err != nil {
				return nil, err
			}
			taskID = t
		case "slack":
			if s.Deps.StartSlackReply == nil {
				return nil, errors.New("replying in Slack is not available on this host")
			}
			t, err := s.Deps.StartSlackReply(ctx, in)
			if err != nil {
				return nil, err
			}
			taskID = &t
		default:
			return nil, errors.New("a reply needs a Slack conversation or an email thread to reply into")
		}
	}
	s.exec(ctx, `UPDATE action_item SET status = 'accepted', task_id = ?, resolved_at = unixepoch() WHERE id = ?`, taskID, id)
	s.changed(ctx)
	return s.Get(ctx, id), nil
}

func (s *Service) startTaskAgent(taskID int64, brief string) {
	ctx := context.Background()
	err := func() error {
		if s.Tasks.Worktrees != nil {
			if err := s.Tasks.Worktrees.Provision(ctx, taskID); err != nil {
				return err
			}
		}
		if _, err := s.Tasks.Move(ctx, taskID, "in_progress"); err != nil {
			return err
		}
		if s.Deps.Wake != nil {
			return s.Deps.Wake(ctx, taskID, brief, "action item accepted")
		}
		return nil
	}()
	if err != nil {
		log.Printf("[action-items] could not start task %d: %v", taskID, err)
	}
}

// CloseTaskItemsForConversation is the Slack page's THREAD-WIDE gesture: every pending `task` item
// raised from (or folded in from) the conversation is accepted with that task.
func (s *Service) CloseTaskItemsForConversation(ctx context.Context, conversationID, taskID int64) int {
	ref := strconv.FormatInt(conversationID, 10)
	like := ref + ":%"
	ids := []int64{}
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT i.id FROM action_item i
         LEFT JOIN action_item_link l ON l.item_id = i.id AND l.source = 'slack'
        WHERE i.status = 'pending' AND i.kind = 'task'
          AND ( (i.source = 'slack' AND (i.source_ref = ? OR i.source_ref LIKE ?))
             OR (l.source_ref = ? OR l.source_ref LIKE ?) )`, ref, like, ref, like)
	if err != nil {
		return 0
	}
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	closed := 0
	for _, id := range ids {
		closed += int(s.exec(ctx, `UPDATE action_item SET status = 'accepted', task_id = ?, resolved_at = unixepoch()
           WHERE id = ? AND status = 'pending'`, taskID, id))
	}
	if closed > 0 {
		s.changed(ctx)
	}
	return closed
}

// CloseTaskItem closes ONE pending `task` row with the task created or linked for it (the Action
// Items pane's gesture — one item, never its siblings). False when gone, resolved, or not a task.
func (s *Service) CloseTaskItem(ctx context.Context, id, taskID int64) bool {
	if s.exec(ctx, `UPDATE action_item SET status = 'accepted', task_id = ?, resolved_at = unixepoch()
       WHERE id = ? AND status = 'pending' AND kind = 'task'`, taskID, id) == 0 {
		return false
	}
	s.changed(ctx)
	return true
}

// SetKind changes what accepting a PENDING row will do.
func (s *Service) SetKind(ctx context.Context, id int64, kind string) bool {
	if s.exec(ctx, `UPDATE action_item SET kind = ? WHERE id = ? AND status = 'pending'`, kind, id) == 0 {
		return false
	}
	s.changed(ctx)
	return true
}

// Resolve is resolveActionItem: stamp a pending row done/dismissed without doing anything.
func (s *Service) Resolve(ctx context.Context, id int64, status string) bool {
	if s.exec(ctx, `UPDATE action_item SET status = ?, resolved_at = unixepoch() WHERE id = ? AND status = 'pending'`, status, id) == 0 {
		return false
	}
	s.changed(ctx)
	return true
}

// Reopen is reopenActionItem: each undo is its own stamp's; `accepted` has none.
func (s *Service) Reopen(ctx context.Context, id int64, from string) bool {
	if s.exec(ctx, `UPDATE action_item SET status = 'pending', resolved_at = NULL WHERE id = ? AND status = ?`, id, from) == 0 {
		return false
	}
	s.changed(ctx)
	return true
}

// BriefFor is briefFor: the item, then where it came from.
func (s *Service) BriefFor(it *Item) string {
	parts := []string{}
	for _, p := range []string{it.Title, strings.TrimSpace(it.Detail)} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	link := ""
	if it.SourceLink != nil && *it.SourceLink != "" {
		link = " (" + *it.SourceLink + ")"
	}
	switch it.Source {
	case "slack":
		if s.Deps.SlackContext != nil {
			if ctx, ok := s.Deps.SlackContext(ConvID(it.SourceRef)); ok {
				parts = append(parts, "From this Slack conversation"+link+":\n\n"+ctx)
			}
		}
	case "meet":
		path := ""
		if s.Deps.MeetTranscriptPath != nil {
			path = s.Deps.MeetTranscriptPath(it.SourceRef)
		}
		parts = append(parts, "From the meeting whose transcript is at "+path+".")
	case "gmail":
		if s.Deps.GmailContext != nil {
			if ctx, ok := s.Deps.GmailContext(ConvID(it.SourceRef)); ok {
				parts = append(parts, "From this email thread"+link+":\n\n"+ctx)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// NotifyProposed is notifyProposed: one hub row for a batch the user is not looking at (a
// meeting's), folded into the first item. Auto-resolved rows are not news.
func (s *Service) NotifyProposed(ctx context.Context, rows []*Item, from string) {
	var pending []*Item
	for _, r := range rows {
		if r.Status == "pending" {
			pending = append(pending, r)
		}
	}
	if len(pending) == 0 || s.Notify == nil {
		return
	}
	plural := "s"
	if len(pending) == 1 {
		plural = ""
	}
	s.Notify.Create(ctx, notify.Opts{Category: "action_items", ActionItemID: pending[0].ID,
		Title: fmt.Sprintf("%d action item%s from %s", len(pending), plural, from)})
}

var (
	fenceHead = regexp.MustCompile("(?i)^```(?:json)?\\s*")
	fenceTail = regexp.MustCompile("\\s*```$")
)

// ParseProposals is parseProposals: a ```json fence stripped, `{items:[…]}` or a bare array, each
// item validated (actionItemProposalSchema) — anything else is "nothing".
func ParseProposals(raw string) []Proposal {
	text := fenceTail.ReplaceAllString(fenceHead.ReplaceAllString(strings.TrimSpace(raw), ""), "")
	var v any
	if json.Unmarshal([]byte(text), &v) != nil {
		return nil
	}
	list, ok := v.([]any)
	if !ok {
		if m, isObj := v.(map[string]any); isObj {
			list, _ = m["items"].([]any)
		}
	}
	var out []Proposal
	for _, x := range list {
		m, ok := x.(map[string]any)
		if !ok {
			continue
		}
		kind, _ := m["kind"].(string)
		title, _ := m["title"].(string)
		if (kind != "task" && kind != "review_pr" && kind != "reply" && kind != "other") || title == "" {
			continue
		}
		p := Proposal{Kind: kind, Title: title}
		if d, has := m["detail"]; has && d != nil {
			ds, ok := d.(string)
			if !ok {
				continue
			}
			p.Detail = ds
		}
		bad := false
		for _, k := range []string{"pr_url", "repo"} {
			switch v := m[k].(type) {
			case nil:
			case string:
				if k == "pr_url" {
					p.PRURL = &v
				} else {
					p.Repo = &v
				}
			default:
				bad = true
			}
		}
		switch v := m["message"].(type) {
		case nil:
		case float64:
			if v <= 0 || v != float64(int64(v)) {
				bad = true
			} else {
				n := int64(v)
				p.Message = &n
			}
		default:
			bad = true
		}
		if !bad {
			out = append(out, p)
		}
	}
	return out
}
