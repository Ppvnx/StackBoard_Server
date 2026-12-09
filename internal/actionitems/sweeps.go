package actionitems

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// PrItemVerdict is prItemVerdict: the user reviewed it themselves ⇒ done; it settled with no
// review of theirs ⇒ dismissed; else "" (leave it). Reviewed is checked BEFORE settled. A COMMENTED
// review is not a verdict.
func PrItemVerdict(state string, approvers []string, logins map[string]bool) string {
	for _, a := range approvers {
		if logins[a] {
			return "done"
		}
	}
	if state == "MERGED" || state == "CLOSED" {
		return "dismissed"
	}
	return ""
}

// prItemVerdict is PrItemVerdict for one PR: "" while it still wants your review, or when GitHub
// cannot say (which keeps the item).
// ponytail: a re-request after your review (new commits) is skipped too, as the sweep already settles it.
func (s *Service) prItemVerdict(ctx context.Context, url string) string {
	if s.Deps.GhLogins == nil || s.Deps.PrVerdict == nil {
		return ""
	}
	state, approvers, ok := s.Deps.PrVerdict(ctx, url)
	if !ok {
		return ""
	}
	logins := map[string]bool{}
	for _, l := range s.Deps.GhLogins(ctx) {
		logins[strings.ToLower(l)] = true
	}
	return PrItemVerdict(state, approvers, logins)
}

func canonical(url string) string {
	if c := tasks.CanonicalPRURL(url); c != "" {
		return c
	}
	return strings.TrimSpace(url)
}

// ResolveReviewItemsForPr resolves every pending `review_pr` on url as done — the moment an approval
// leaves the host, rather than a poll later. Matched on the canonical url.
func (s *Service) ResolveReviewItemsForPr(ctx context.Context, url string) int {
	want := canonical(url)
	items, err := s.query(ctx, `SELECT `+cols+` FROM action_item WHERE status = 'pending' AND kind = 'review_pr' AND pr_url IS NOT NULL`)
	if err != nil {
		return 0
	}
	n := 0
	for _, it := range items {
		if canonical(*it.PRURL) == want && s.Resolve(ctx, it.ID, "done") {
			n++
		}
	}
	return n
}

// SweepReviewedPrItems resolves the pending `review_pr` items the user handled on GitHub by hand
// (rides the PR cron). One gh call per PENDING item; nothing for a board with none.
func (s *Service) SweepReviewedPrItems(ctx context.Context) int {
	items, err := s.query(ctx, `SELECT `+cols+` FROM action_item WHERE status = 'pending' AND kind = 'review_pr' AND pr_url IS NOT NULL`)
	if err != nil || len(items) == 0 || s.Deps.GhLogins == nil || s.Deps.PrVerdict == nil {
		return 0
	}
	logins := map[string]bool{}
	for _, l := range s.Deps.GhLogins(ctx) {
		logins[strings.ToLower(l)] = true
	}
	if len(logins) == 0 {
		return 0
	}
	n := 0
	for _, it := range items {
		state, approvers, ok := s.Deps.PrVerdict(ctx, *it.PRURL)
		if !ok {
			continue
		}
		for i := range approvers {
			approvers[i] = strings.ToLower(approvers[i])
		}
		if v := PrItemVerdict(state, approvers, logins); v != "" && s.Resolve(ctx, it.ID, v) {
			n++
		}
	}
	return n
}

// SweepStuckBackgroundTaskItems is builtin:session-sweep's stuck-background-task half: a card in a
// working column whose session has waited on background work past settings.stuck_bg_task.minutes
// gets ONE `other` item per card per wait (ref `<task>:bg:<bg_wait_since>`) plus a notification
// folded into it; a dismissed one comes back (a new row, a new notification) once the same wait has
// run another `minutes` past its dismissal; a pending one whose wait is over closes itself as
// dismissed.
func (s *Service) SweepStuckBackgroundTaskItems(ctx context.Context, logf func(string)) error {
	minutes := 30.0
	if s.Settings != nil {
		if m, ok := s.Settings().Lookup("stuck_bg_task", "minutes").(float64); ok && m > 0 {
			minutes = m
		}
	}
	type stuck struct {
		taskID, createdAt, waitSince int64
		bgID, jiraKey, title, column string
		description, command         *string
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT * FROM (
         SELECT b.task_id, b.bg_id, b.description, b.command, b.created_at, t.jira_key, t.title, t.column_id,
                (SELECT MAX(r.bg_wait_since) FROM agent_run r
                  WHERE r.task_id = b.task_id AND r.status IN ('running', 'paused')) AS wait_since
           FROM background_task b JOIN task t ON t.id = b.task_id
          WHERE t.column_id IN ('in_progress', 'in_testing')
            AND b.status NOT IN ('completed', 'killed', 'failed')
            AND COALESCE(b.type, '') != 'monitor')
        WHERE wait_since IS NOT NULL AND MAX(created_at, wait_since) <= unixepoch() - ?
        ORDER BY created_at`, int64(minutes*60))
	if err != nil {
		return err
	}
	var all []stuck
	byTask := map[int64][]stuck{}
	var order []int64
	for rows.Next() {
		var st stuck
		if err := rows.Scan(&st.taskID, &st.bgID, &st.description, &st.command, &st.createdAt, &st.jiraKey, &st.title, &st.column, &st.waitSince); err != nil {
			rows.Close()
			return err
		}
		all = append(all, st)
		if byTask[st.taskID] == nil {
			order = append(order, st.taskID)
		}
		byTask[st.taskID] = append(byTask[st.taskID], st)
	}
	rows.Close()
	refOf := func(st stuck) string { return fmt.Sprintf("%d:bg:%d", st.taskID, st.waitSince) }
	live := map[string]bool{}
	for _, st := range all {
		live[refOf(st)] = true
	}
	open, err := s.query(ctx, `SELECT `+cols+` FROM action_item WHERE status = 'pending' AND source = 'session' AND source_ref LIKE '%:bg:%'`)
	if err != nil {
		return err
	}
	for _, it := range open {
		if !live[it.SourceRef] && s.Resolve(ctx, it.ID, "dismissed") && logf != nil {
			logf(fmt.Sprintf("stuck-bg: closed item %d (%s)", it.ID, it.SourceRef))
		}
	}
	now := time.Now().Unix()
	minsSince := func(t int64) int64 { return (now - t) / 60 }
	for _, taskID := range order {
		list := byTask[taskID]
		st := list[0] // the oldest
		ref := refOf(st)
		// Still pending, or resolved under `minutes` ago: wait. A dismissed item comes back once the
		// same wait has run another `minutes` past it.
		var status string
		var resolvedAt *int64
		if s.DB.QueryRowContext(ctx, `SELECT status, resolved_at FROM action_item WHERE source = 'session' AND source_ref = ? ORDER BY id DESC LIMIT 1`,
			ref).Scan(&status, &resolvedAt) == nil {
			var at int64
			if resolvedAt != nil {
				at = *resolvedAt
			}
			if status == "pending" || float64(minsSince(at)) < minutes {
				continue
			}
		}
		mins := minsSince(st.waitSince)
		what := make([]string, len(list))
		for i, r := range list {
			name := r.bgID
			if r.command != nil && *r.command != "" {
				name = *r.command
			}
			if r.description != nil && *r.description != "" {
				name = *r.description
			}
			what[i] = fmt.Sprintf("%q (%dm)", name, minsSince(r.createdAt))
		}
		column := "In Progress"
		if st.column == "in_testing" {
			column = "In Testing"
		}
		howMany, verb := "a background task", "has"
		if len(list) > 1 {
			howMany, verb = strconv.Itoa(len(list))+" background tasks", "have"
		}
		detail := fmt.Sprintf("%s %s been running while %s — %s sits in %s, its agent waiting. Open the task to read the logs under Background tasks, and stop any that is hung there. Replying in the session closes this.",
			strings.Join(what, ", "), verb, st.jiraKey, st.title, column)
		if len(list) == 1 && st.description != nil && *st.description != "" && st.command != nil && *st.command != "" && *st.command != *st.description {
			detail += "\n\nCommand: " + *st.command
		}
		items, err := s.Propose(ctx, ProposeInput{Source: "session", SourceRef: ref, TaskID: taskID, Items: []Proposal{{
			Kind: "other", Title: fmt.Sprintf("%s has waited %dm on %s", st.jiraKey, mins, howMany), Detail: detail,
		}}})
		if err != nil {
			return err
		}
		if len(items) > 0 && items[0].Status == "pending" && s.Notify != nil {
			s.Notify.Create(ctx, notify.Opts{Category: "action_items", TaskID: taskID, Title: items[0].Title, ActionItemID: items[0].ID})
		}
		if logf != nil {
			logf(fmt.Sprintf("stuck-bg: raised %s (%dm, %d stuck)", ref, mins, len(list)))
		}
	}
	return nil
}

var linkedTask = regexp.MustCompile(`(?i)"?task"?\s*[:=]\s*"?(\d+|null)"?`)

// parseLinkedTaskID pulls the chosen task id out of the model's reply ({"task": 12}, task = "12", …).
func parseLinkedTaskID(text string) *int64 {
	m := linkedTask.FindStringSubmatch(text)
	if m == nil || strings.ToLower(m[1]) == "null" {
		return nil
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

// LinkSuggestion is suggestTaskLink's answer; all nil = no link.
type LinkSuggestion struct {
	TaskID  *int64  `json:"task_id"`
	TaskKey *string `json:"task_key"`
	Title   *string `json:"title"`
}

// SuggestTaskLink asks the `slack_link` agent which board task, if any, this text belongs to. A
// suggestion only — and an id the model could not have been offered is discarded.
func (s *Service) SuggestTaskLink(ctx context.Context, text string) (LinkSuggestion, error) {
	none := LinkSuggestion{}
	list, err := s.Tasks.ListLinkable(ctx, false)
	if err != nil || len(list) == 0 {
		return none, err
	}
	if s.Deps.RunOneShot == nil || s.Deps.SlackLinkAgent == nil {
		return none, fmt.Errorf("the link agent is not available on this host")
	}
	system, tpl, ok := s.Deps.SlackLinkAgent()
	if !ok {
		return none, fmt.Errorf("the slack_link agent is missing")
	}
	lines := make([]string, len(list))
	for i, t := range list {
		head := fmt.Sprintf("Task %d [%s]: %s", t.ID, t.JiraKey, t.Title)
		desc := strings.TrimSpace(regexp.MustCompile(`\s+`).ReplaceAllString(t.Description, " "))
		desc = sliceUTF16(desc, 400)
		if desc != "" {
			head += "\n  " + desc
		}
		lines[i] = head
	}
	user := strings.ReplaceAll(strings.ReplaceAll(tpl, "{slack_conversation}", text), "{tasks}", strings.Join(lines, "\n"))
	answer, err := s.Deps.RunOneShot(ctx, "slack_link", system, user)
	if err != nil {
		return none, err
	}
	guess := parseLinkedTaskID(answer)
	if guess == nil {
		return none, nil
	}
	for _, t := range list {
		if t.ID == *guess {
			key, title := t.JiraKey, t.Title
			return LinkSuggestion{TaskID: &t.ID, TaskKey: &key, Title: &title}, nil
		}
	}
	return none, nil
}

// sliceUTF16 is JS s.slice(0, n): n UTF-16 code units, never a split rune.
func sliceUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}
