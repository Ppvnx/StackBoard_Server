// Package jira is the two-way Jira mirror — lib/jira.ts, lib/jira_sync.ts and
// lib/jira_update_queue.ts — and its /api/v2/{jira,jira-updates} routes.
//
// The rules the rest of the host relies on:
//   - Every Jira call asks Configured first (the Jira EXTENSION switched on, and a host, email and
//     API token set), so an unconfigured host never opens a socket.
//   - `SB-` keys are local-only and never round-trip to Jira: every hook, link comment, propose and
//     backfill checks it.
//   - OnColumnChange is the ONE seam every board move reaches Jira through; every Jira failure in it
//     is swallowed, because the board move already happened.
//   - Nothing an agent writes reaches a ticket except through the update queue (updates.go), and the
//     epic and status checks there run at queue time AND again at apply.
package jira

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"github.com/Ppvnx/StackBoard_Server/internal/adf"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Creds are the three every Jira call needs.
type Creds struct{ Host, Email, APIToken string }

// Service is the Jira mirror. Build one per process and Use it.
type Service struct {
	DB       *sql.DB
	Bus      *bus.Bus
	Settings *settings.Store
	Tasks    *tasks.Service
	// Enabled is extensionEnabled(id) (the extension system's predicate); nil reads
	// settings.extensions.disabled directly.
	Enabled func(id string) bool
	// HTTP is the client every Jira request rides; nil = one with a 30 s timeout.
	HTTP *http.Client

	// TaskContext is lib/ireSummary buildTaskContext (the orchestrator's): the task rendered through
	// the jira_update agent's template. nil = the template unfilled.
	TaskContext func(t *tasks.Task, status, template, slack string) string
	// SlackContext is the Slack feed's conversations linked to a task key, each rendered by
	// buildItemContext, joined by a blank line (listLinkedActivity → buildItemContext). nil = none.
	SlackContext func(ctx context.Context, taskKey string) string

	mu           sync.Mutex
	myself       *Self
	sprintFields map[string]*string // host → the Sprint custom field id (nil = the site has none)
	activeSprint *sprintCache
	lastFullPass time.Time // only a COMPLETED full pass advances it; zero after boot
}

type sprintCache struct {
	id *int64
	at time.Time
}

var std atomic.Pointer[Service]

// Use makes s the process's Jira mirror, behind the package-level OnColumnChange.
func Use(s *Service) { std.Store(s) }

// Default is the Service Use installed (nil before).
func Default() *Service { return std.Load() }

// OnColumnChange is the Jira mirror of a board move — THE seam every move reaches Jira through (the
// task routes, the agent-hooks sink's transitions and SurfaceStop, the PTY's stuck-park, the judge's
// resolve_lane, a session start, the Slack "Create task"). Blocking (it talks to Jira); callers fire
// it in a goroutine. reason is the blocked lane's reason ("" = none).
func OnColumnChange(taskID int64, column, reason string) {
	if s := Default(); s != nil {
		s.OnColumnChange(taskID, column, reason)
	}
}

// ── settings ──────────────────────────────────────────────────────────────

type jiraView struct {
	Enabled                        bool              `json:"enabled"`
	Host                           string            `json:"host"`
	Email                          string            `json:"email"`
	APIToken                       string            `json:"api_token"`
	ProjectKey                     string            `json:"project_key"`
	BoardID                        any               `json:"board_id"`
	StatusMap                      map[string]string `json:"status_map"`
	LinkedTaskCommentTemplate      string            `json:"linked_task_comment_template"`
	CreatedTaskDescriptionTemplate string            `json:"created_task_description_template"`
	AgentCommentSuffix             string            `json:"agent_comment_suffix"`
	BlockedCommentTemplate         string            `json:"blocked_comment_template"`
	UpdateDelayMinutes             any               `json:"update_delay_minutes"`
	UpdateOnTimeout                string            `json:"update_on_timeout"`
	UpdateOnDone                   bool              `json:"update_on_done"`
}

func (s *Service) settings() settings.Settings { return s.Settings.Get() }

func (s *Service) view() jiraView {
	var v struct {
		Jira jiraView `json:"jira"`
	}
	_ = s.settings().Decode(&v) // best-effort: a mistyped field reads as its zero value
	return v.Jira
}

func (v jiraView) creds() Creds { return Creds{v.Host, v.Email, v.APIToken} }

// boardID is settings.jira.board_id as a number (0 = unset).
func (v jiraView) boardID() int64 {
	if f, ok := v.BoardID.(float64); ok {
		return int64(f)
	}
	return 0
}

func (s *Service) enabled(id string) bool {
	if s.Enabled != nil {
		return s.Enabled(id)
	}
	return s.settings().ExtensionEnabled(id)
}

// configured is jiraConfigured: the extension on, and a host, email and token set.
func (s *Service) configured(c Creds) bool {
	return s.enabled("jira") && c.Host != "" && c.Email != "" && c.APIToken != ""
}

// Configured is isJiraConfigured: the three every write needs, with the extension on.
func (s *Service) Configured() bool { return s.configured(s.view().creds()) }

func (s *Service) bus() *bus.Bus {
	if s.Bus != nil {
		return s.Bus
	}
	return bus.Default
}

var defaultHTTP = &http.Client{Timeout: 30 * time.Second}

func (s *Service) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return defaultHTTP
}

// errNotConfigured is jiraFetch's refusal, verbatim: the routes and tests match on it.
var errNotConfigured = errors.New("jira not configured")

// fetch is jiraFetch: one authenticated Jira call (c nil = the configured credentials). A non-2xx
// answer is the error `jira <status>: <first 300 chars of the body>`; the body is returned on 2xx.
func (s *Service) fetch(ctx context.Context, method, path string, body any, c *Creds) ([]byte, error) {
	if c == nil {
		v := s.view().creds()
		c = &v
	}
	if !s.configured(*c) {
		return nil, errNotConfigured
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.Host, "/")+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("authorization", "Basic "+basic(*c))
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "application/json")
	res, err := s.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, fmt.Errorf("jira %d: %s", res.StatusCode, head16(string(out), 300))
	}
	return out, nil
}

func basic(c Creds) string {
	return base64.StdEncoding.EncodeToString([]byte(c.Email + ":" + c.APIToken))
}

// fetchJSON is fetch + decode into dst.
func (s *Service) fetchJSON(ctx context.Context, method, path string, body any, c *Creds, dst any) error {
	b, err := s.fetch(ctx, method, path, body, c)
	if err != nil {
		return err
	}
	if dst == nil {
		return nil
	}
	return json.Unmarshal(b, dst)
}

// head16 is String.prototype.slice(0, n): the first n UTF-16 code units.
func head16(s string, n int) string {
	u := utf16.Encode([]rune(s))
	if len(u) <= n {
		return s
	}
	return string(utf16.Decode(u[:n]))
}

// esc is encodeURIComponent.
func esc(s string) string {
	e := strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
	for _, c := range []string{"!", "'", "(", ")", "*"} {
		e = strings.ReplaceAll(e, url.QueryEscape(c), c)
	}
	return e
}

func issuePath(key string) string { return "/rest/api/3/issue/" + esc(key) }

func isLocalKey(key string) bool { return strings.HasPrefix(key, "SB-") }

func jsTrim(s string) string { return strings.TrimFunc(s, api.JSSpace) }

// ── Confluence (same site, same basic auth) ───────────────────────────────

// SiteHost is jiraSiteHost: the Jira site's host while Jira is configured, else "".
func (s *Service) SiteHost() string {
	v := s.view()
	if !s.configured(v.creds()) {
		return ""
	}
	u, err := url.Parse(v.Host)
	if err != nil {
		return ""
	}
	return u.Host
}

// ConfluenceTitle is fetchConfluenceTitle: v2 /pages/{id} (the only API that names a DRAFT), then v1
// /content/{id} (the only one that names a database, whiteboard or folder from the id alone); "" when
// neither names it.
func (s *Service) ConfluenceTitle(ctx context.Context, contentID string) (string, error) {
	for _, p := range []string{"/wiki/api/v2/pages/" + contentID, "/wiki/rest/api/content/" + contentID} {
		var d struct {
			Title string `json:"title"`
		}
		if s.fetchJSON(ctx, http.MethodGet, p, nil, nil, &d) == nil {
			if t := jsTrim(d.Title); t != "" {
				return t, nil
			}
		}
	}
	return "", nil
}

// CopyConfluencePage is copyConfluencePage: a DRAFT copy of the page, answering its SHORT link ("" =
// refused). A draft because an unreviewed copy must not appear in the space's page tree.
func (s *Service) CopyConfluencePage(ctx context.Context, contentID string) (string, error) {
	var src struct {
		Title   *string `json:"title"`
		SpaceID string  `json:"spaceId"`
		Body    struct {
			Storage struct {
				Value string `json:"value"`
			} `json:"storage"`
		} `json:"body"`
	}
	if s.fetchJSON(ctx, http.MethodGet, "/wiki/api/v2/pages/"+contentID+"?body-format=storage", nil, nil, &src) != nil || src.SpaceID == "" {
		return "", nil
	}
	title := contentID
	if src.Title != nil {
		title = *src.Title
	}
	var made struct {
		ID    string `json:"id"`
		Links struct {
			Base, Tinyui, Editui, Webui string
		} `json:"_links"`
	}
	err := s.fetchJSON(ctx, http.MethodPost, "/wiki/api/v2/pages", map[string]any{
		"spaceId": src.SpaceID, "status": "draft", "title": "Copy of " + title,
		"body": map[string]any{"representation": "storage", "value": src.Body.Storage.Value},
	}, nil, &made)
	if err != nil {
		return "", nil
	}
	// The short link FIRST: a draft's editui and webui are both `/pages/resumedraft.action?draftId=<id>`,
	// and a document url is stored without its query (CanonicalDocURL) — which leaves
	// `/wiki/pages/resumedraft.action`, a link to Confluence's own draft list rather than to the copy.
	// `tinyui` names the page in the path, the same link the recording side stores for a draft.
	path := made.Links.Tinyui
	if path == "" {
		path = made.Links.Editui
	}
	if path == "" {
		path = made.Links.Webui
	}
	if made.ID == "" || made.Links.Base == "" || path == "" {
		return "", nil
	}
	return made.Links.Base + path, nil
}

// ── connection test, statuses ─────────────────────────────────────────────

// Status is one workflow status.
type Status struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Category string `json:"category"`
}

var collator = collate.New(language.English)

// ProjectStatuses is fetchProjectStatuses: every status across the project's issue types, deduped by
// name, sorted by name (localeCompare).
func (s *Service) ProjectStatuses(ctx context.Context, projectKey string, c Creds) ([]Status, error) {
	var data []struct {
		Statuses []struct {
			ID             string `json:"id"`
			Name           string `json:"name"`
			StatusCategory *struct {
				Key  *string `json:"key"`
				Name *string `json:"name"`
			} `json:"statusCategory"`
		} `json:"statuses"`
	}
	if err := s.fetchJSON(ctx, http.MethodGet, "/rest/api/3/project/"+esc(projectKey)+"/statuses", nil, &c, &data); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []Status{}
	for _, it := range data {
		for _, st := range it.Statuses {
			if seen[st.Name] {
				continue
			}
			seen[st.Name] = true
			cat := ""
			if sc := st.StatusCategory; sc != nil {
				if sc.Name != nil {
					cat = *sc.Name
				} else if sc.Key != nil {
					cat = *sc.Key
				}
			}
			out = append(out, Status{st.ID, st.Name, cat})
		}
	}
	slices.SortStableFunc(out, func(a, b Status) int { return collator.CompareString(a.Name, b.Name) })
	return out, nil
}

// Self is getMyself: the configured user's identity.
type Self struct {
	AccountID   string
	DisplayName string
	Email       *string
}

type myselfWire struct {
	AccountID    string  `json:"accountId"`
	DisplayName  string  `json:"displayName"`
	EmailAddress *string `json:"emailAddress"`
}

// TestConnection is testConnection: /myself with the given credentials.
func (s *Service) TestConnection(ctx context.Context, c Creds) (Self, error) {
	var m myselfWire
	if err := s.fetchJSON(ctx, http.MethodGet, "/rest/api/3/myself", nil, &c, &m); err != nil {
		return Self{}, err
	}
	return Self{m.AccountID, m.DisplayName, m.EmailAddress}, nil
}

// Myself is getMyself: cached for the process lifetime once Jira answers with an account id (a
// credential change needs a restart, as in TS); nil when Jira is unreachable or unconfigured.
func (s *Service) Myself(ctx context.Context) *Self {
	s.mu.Lock()
	me := s.myself
	s.mu.Unlock()
	if me != nil {
		return me
	}
	var m myselfWire
	if err := s.fetchJSON(ctx, http.MethodGet, "/rest/api/3/myself", nil, nil, &m); err != nil || m.AccountID == "" {
		return nil
	}
	me = &Self{m.AccountID, m.DisplayName, m.EmailAddress}
	s.mu.Lock()
	s.myself = me
	s.mu.Unlock()
	return me
}

// ── issues ────────────────────────────────────────────────────────────────

// Issue is lib/jira.ts JiraIssue.
type Issue struct {
	Key               string
	Summary           string
	Description       string
	StatusName        string
	StatusCategory    string // new | indeterminate | done
	IssueType         string
	ParentKey         *string
	AssigneeAccountID *string
	AssigneeName      *string
	AssigneeEmail     *string
	InSprint          bool // fetchProjectIssues only
}

type issueWire struct {
	Key    string                     `json:"key"`
	Fields map[string]json.RawMessage `json:"fields"`
}

func (w issueWire) issue(sprintField string) Issue {
	var f struct {
		Summary     string `json:"summary"`
		Description any    `json:"description"`
		Status      *struct {
			Name           string `json:"name"`
			StatusCategory *struct {
				Key string `json:"key"`
			} `json:"statusCategory"`
		} `json:"status"`
		IssueType *struct {
			Name string `json:"name"`
		} `json:"issuetype"`
		Parent *struct {
			Key *string `json:"key"`
		} `json:"parent"`
		Assignee *struct {
			AccountID    *string `json:"accountId"`
			DisplayName  *string `json:"displayName"`
			EmailAddress *string `json:"emailAddress"`
		} `json:"assignee"`
	}
	raw, _ := json.Marshal(w.Fields)
	_ = json.Unmarshal(raw, &f)
	is := Issue{Key: w.Key, Summary: f.Summary, Description: jsTrim(adf.DescriptionText(f.Description))}
	if f.Status != nil {
		is.StatusName = f.Status.Name
		if f.Status.StatusCategory != nil {
			is.StatusCategory = f.Status.StatusCategory.Key
		}
	}
	if f.IssueType != nil {
		is.IssueType = f.IssueType.Name
	}
	if f.Parent != nil {
		is.ParentKey = f.Parent.Key
	}
	if a := f.Assignee; a != nil {
		is.AssigneeAccountID, is.AssigneeName, is.AssigneeEmail = a.AccountID, a.DisplayName, a.EmailAddress
	}
	if sprintField != "" {
		var sprints []struct {
			State string `json:"state"`
		}
		_ = json.Unmarshal(w.Fields[sprintField], &sprints) // every sprint it was ever in; "active" is now
		is.InSprint = slices.ContainsFunc(sprints, func(sp struct {
			State string `json:"state"`
		}) bool {
			return sp.State == "active"
		})
	}
	return is
}

// FetchIssue is fetchIssue.
func (s *Service) FetchIssue(ctx context.Context, key string) (*Issue, error) {
	var w issueWire
	if err := s.fetchJSON(ctx, http.MethodGet, issuePath(key)+"?fields=summary,description,status,assignee,issuetype,parent", nil, nil, &w); err != nil {
		return nil, err
	}
	is := w.issue("")
	return &is, nil
}

// ProjectIssuesJQL is projectIssuesJql. A full pass (since 0) mirrors what the board is FOR — the
// ACTIVE sprint, the user's own tickets and every active (not done) epic; an incremental one stays
// project-wide on purpose (it is the only pass that sees a ticket LEAVE that scope). The ORDER BY keeps search/jql's paging stable.
func ProjectIssuesJQL(projectKey string, sinceMinutes float64) string {
	scope := ` AND ((sprint in openSprints() AND sprint not in futureSprints()) OR assignee = currentUser() OR (issuetype = Epic AND statusCategory != Done))`
	if sinceMinutes > 0 {
		scope = fmt.Sprintf(` AND updated >= "-%dm"`, int64(math.Ceil(sinceMinutes)))
	}
	return `project = "` + projectKey + `"` + scope + ` ORDER BY updated DESC`
}

// sprintFieldID is the site's Sprint custom field id, looked up once per host ("" = none).
func (s *Service) sprintFieldID(ctx context.Context, c Creds) (string, error) {
	s.mu.Lock()
	cached, ok := s.sprintFields[c.Host]
	s.mu.Unlock()
	if ok {
		if cached == nil {
			return "", nil
		}
		return *cached, nil
	}
	var fields []struct {
		ID     string `json:"id"`
		Schema *struct {
			Custom string `json:"custom"`
		} `json:"schema"`
	}
	if err := s.fetchJSON(ctx, http.MethodGet, "/rest/api/3/field", nil, &c, &fields); err != nil {
		return "", err
	}
	var id *string
	for _, f := range fields {
		if f.Schema != nil && f.Schema.Custom == "com.pyxis.greenhopper.jira:gh-sprint" {
			id = &f.ID
			break
		}
	}
	s.mu.Lock()
	if s.sprintFields == nil {
		s.sprintFields = map[string]*string{}
	}
	s.sprintFields[c.Host] = id
	s.mu.Unlock()
	if id == nil {
		return "", nil
	}
	return *id, nil
}

// FetchProjectIssues is fetchProjectIssues: the pass's issues (≤ 20 pages of 100).
func (s *Service) FetchProjectIssues(ctx context.Context, projectKey string, c Creds, sinceMinutes float64) ([]Issue, error) {
	sprintField, err := s.sprintFieldID(ctx, c)
	if err != nil {
		return nil, err
	}
	fields := "summary,description,status,assignee,issuetype,parent"
	if sprintField != "" {
		fields += "," + sprintField
	}
	issues := []Issue{}
	next := ""
	for page := 0; page < 20; page++ {
		q := "jql=" + url.QueryEscape(ProjectIssuesJQL(projectKey, sinceMinutes)) + "&fields=" + url.QueryEscape(fields) + "&maxResults=100"
		if next != "" {
			q += "&nextPageToken=" + url.QueryEscape(next)
		}
		var data struct {
			Issues        []issueWire `json:"issues"`
			NextPageToken string      `json:"nextPageToken"`
			IsLast        bool        `json:"isLast"`
		}
		if err := s.fetchJSON(ctx, http.MethodGet, "/rest/api/3/search/jql?"+q, nil, &c, &data); err != nil {
			return nil, err
		}
		for _, w := range data.Issues {
			issues = append(issues, w.issue(sprintField))
		}
		if data.IsLast || data.NextPageToken == "" {
			break
		}
		next = data.NextPageToken
	}
	return issues, nil
}

// CreateArgs is createIssue's input.
type CreateArgs struct {
	Summary, Description string
	IssueType            string // "" = Task
	ParentKey            string // the epic to file under ("" = none)
	SlackPermalink       string // links a {slack_link} placeholder in Description
}

// CreateIssue is createIssue: file one in the configured project, self-assigned, added to the active
// sprint (best-effort). A {slack_link} in the description becomes a clickable permalink; with no
// permalink the placeholder is dropped rather than shown literally.
func (s *Service) CreateIssue(ctx context.Context, a CreateArgs) (string, error) {
	v := s.view()
	if !s.configured(v.creds()) {
		return "", errNotConfigured
	}
	if v.ProjectKey == "" {
		return "", errors.New("jira project_key not set in settings")
	}
	const placeholder = "{slack_link}"
	permalink := jsTrim(a.SlackPermalink)
	desc := []adf.Node{}
	if jsTrim(a.Description) != "" {
		if permalink != "" && strings.Contains(a.Description, placeholder) {
			desc = []adf.Node{{"type": "paragraph", "content": splitLinked(a.Description, placeholder, permalink)}}
		} else if text := strings.ReplaceAll(a.Description, placeholder, ""); jsTrim(text) != "" {
			desc = []adf.Node{adf.Paragraph(text)}
		}
	}
	issueType := a.IssueType
	if issueType == "" {
		issueType = "Task"
	}
	me := s.Myself(ctx)
	fields := map[string]any{
		"project":     map[string]any{"key": v.ProjectKey},
		"summary":     a.Summary,
		"description": adf.Doc{Type: "doc", Version: 1, Content: desc},
		"issuetype":   map[string]any{"name": issueType},
	}
	if p := jsTrim(a.ParentKey); p != "" {
		fields["parent"] = map[string]any{"key": p}
	}
	if me != nil {
		fields["assignee"] = map[string]any{"accountId": me.AccountID}
	}
	var made struct {
		Key string `json:"key"`
	}
	if err := s.fetchJSON(ctx, http.MethodPost, "/rest/api/3/issue", map[string]any{"fields": fields}, nil, &made); err != nil {
		return "", err
	}
	// Scrum boards only render the active sprint; a Kanban board has none and this is a no-op.
	_, _ = s.ensureInActiveSprint(ctx, made.Key)
	return made.Key, nil
}

// splitLinked splits text on placeholder, putting a link node to href in each gap; empty parts are
// dropped (ADF rejects an empty text node).
func splitLinked(text, placeholder, href string) []adf.Node {
	parts := strings.Split(text, placeholder)
	out := []adf.Node{}
	for i, p := range parts {
		if p != "" {
			out = append(out, adf.Node{"type": "text", "text": p})
		}
		if i < len(parts)-1 {
			out = append(out, adf.Link(href))
		}
	}
	return out
}

// statusName is fetchStatusName: the issue's current status name.
func (s *Service) statusName(ctx context.Context, key string) (string, error) {
	var d struct {
		Fields struct {
			Status struct {
				Name string `json:"name"`
			} `json:"status"`
		} `json:"fields"`
	}
	err := s.fetchJSON(ctx, http.MethodGet, issuePath(key)+"?fields=status", nil, nil, &d)
	return d.Fields.Status.Name, err
}

type transition struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	To   *struct {
		Name *string `json:"name"`
	} `json:"to"`
}

func (s *Service) transitions(ctx context.Context, key string) ([]transition, error) {
	var d struct {
		Transitions []transition `json:"transitions"`
	}
	err := s.fetchJSON(ctx, http.MethodGet, issuePath(key)+"/transitions", nil, nil, &d)
	return d.Transitions, err
}

// transitionIssue moves the issue to the status settings.jira.status_map names for column — skipped
// when it is already there (several columns map to one status; a no-op transition would still write
// "In Progress → In Progress" into the ticket's history).
func (s *Service) transitionIssue(ctx context.Context, key, column string) (bool, error) {
	v := s.view()
	if !s.configured(v.creds()) {
		return false, nil
	}
	target := v.StatusMap[column]
	if target == "" {
		return false, nil
	}
	if cur, err := s.statusName(ctx, key); err == nil && cur != "" &&
		strings.ToLower(jsTrim(cur)) == strings.ToLower(jsTrim(target)) {
		return false, nil
	}
	ts, err := s.transitions(ctx, key)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(ts, func(t transition) bool { return strings.ToLower(t.Name) == strings.ToLower(target) })
	if i < 0 {
		// A status_map name the workflow lacks fails silently otherwise: the card moves, the ticket never does.
		names := make([]string, len(ts))
		for j, t := range ts {
			names[j] = `"` + t.Name + `"`
		}
		offered := strings.Join(names, ", ")
		if offered == "" {
			offered = "none"
		}
		log.Printf(`[jira] %s: no transition to "%s" — Jira offers: %s (fix jira.status_map in Settings)`, key, target, offered)
		return false, nil
	}
	_, err = s.fetch(ctx, http.MethodPost, issuePath(key)+"/transitions", map[string]any{"transition": map[string]any{"id": ts[i].ID}}, nil)
	return err == nil, err
}

// TransitionIssueToStatus is transitionIssueToStatus: move the issue to the status NAMED (a `status`
// row names a status, not a column), matched on the transition's name or where it leads. Already there
// ⇒ true with no call; no transition reaches it ⇒ an error naming what Jira offers.
func (s *Service) TransitionIssueToStatus(ctx context.Context, key, status string) (bool, error) {
	if !s.Configured() {
		return false, nil
	}
	want := strings.ToLower(jsTrim(status))
	cur, err := s.statusName(ctx, key)
	if err != nil {
		return false, err
	}
	if strings.ToLower(jsTrim(cur)) == want {
		return true, nil
	}
	ts, err := s.transitions(ctx, key)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(ts, func(t transition) bool {
		return strings.ToLower(t.Name) == want || (t.To != nil && t.To.Name != nil && strings.ToLower(*t.To.Name) == want)
	})
	if i < 0 {
		names := make([]string, len(ts))
		for j, t := range ts {
			n := t.Name
			if t.To != nil && t.To.Name != nil {
				n = *t.To.Name
			}
			names[j] = `"` + n + `"`
		}
		offered := strings.Join(names, ", ")
		if offered == "" {
			offered = "none"
		}
		return false, fmt.Errorf(`no transition to "%s" — Jira offers: %s`, status, offered)
	}
	_, err = s.fetch(ctx, http.MethodPost, issuePath(key)+"/transitions", map[string]any{"transition": map[string]any{"id": ts[i].ID}}, nil)
	return err == nil, err
}

// put is one PUT /issue/{key} of fields; false = Jira not configured.
func (s *Service) put(ctx context.Context, key string, fields map[string]any) (bool, error) {
	if !s.Configured() {
		return false, nil
	}
	_, err := s.fetch(ctx, http.MethodPut, issuePath(key), map[string]any{"fields": fields}, nil)
	return err == nil, err
}

// UpdateIssueParent is updateIssueParent: set (or clear, "") the issue's parent epic.
func (s *Service) UpdateIssueParent(ctx context.Context, key, parent string) (bool, error) {
	var p any
	if parent != "" {
		p = map[string]any{"key": parent}
	}
	return s.put(ctx, key, map[string]any{"parent": p})
}

// UpdateIssueSummary is updateIssueSummary.
func (s *Service) UpdateIssueSummary(ctx context.Context, key, summary string) (bool, error) {
	return s.put(ctx, key, map[string]any{"summary": summary})
}

// UpdateIssueDescription is updateIssueDescription: replace the description with prebuilt ADF.
func (s *Service) UpdateIssueDescription(ctx context.Context, key string, content []adf.Node) (bool, error) {
	return s.put(ctx, key, map[string]any{"description": adf.Doc{Type: "doc", Version: 1, Content: nonNil(content)}})
}

// CommentAdfOnIssue is commentAdfOnIssue: post a comment whose body is prebuilt ADF.
func (s *Service) CommentAdfOnIssue(ctx context.Context, key string, content []adf.Node) (bool, error) {
	if !s.Configured() {
		return false, nil
	}
	_, err := s.fetch(ctx, http.MethodPost, issuePath(key)+"/comment",
		map[string]any{"body": adf.Doc{Type: "doc", Version: 1, Content: nonNil(content)}}, nil)
	return err == nil, err
}

// PostMarkdownComment is commentAdfOnIssue(key, markdownToAdf(md).content): false = not configured.
func (s *Service) PostMarkdownComment(ctx context.Context, key, markdown string) (bool, error) {
	return s.CommentAdfOnIssue(ctx, key, adf.FromMarkdown(markdown).Content)
}

func nonNil(c []adf.Node) []adf.Node {
	if c == nil {
		return []adf.Node{}
	}
	return c
}

// Comment is one issue comment.
type Comment struct {
	ID, Author, Created, Body string
}

type commentsWire struct {
	Comments []json.RawMessage `json:"comments"`
}

// FetchComments is fetchComments: the issue's comments, oldest first, read live (nothing mirrored);
// none when Jira is not configured.
func (s *Service) FetchComments(ctx context.Context, key string) ([]Comment, error) {
	if !s.Configured() {
		return nil, nil
	}
	var d commentsWire
	if err := s.fetchJSON(ctx, http.MethodGet, issuePath(key)+"/comment?maxResults=100", nil, nil, &d); err != nil {
		return nil, err
	}
	out := make([]Comment, 0, len(d.Comments))
	for _, raw := range d.Comments {
		var c struct {
			ID     string `json:"id"`
			Author *struct {
				DisplayName *string `json:"displayName"`
			} `json:"author"`
			Created string `json:"created"`
			Body    any    `json:"body"`
		}
		_ = json.Unmarshal(raw, &c)
		author := "Unknown"
		if c.Author != nil && c.Author.DisplayName != nil {
			author = *c.Author.DisplayName
		}
		out = append(out, Comment{c.ID, author, c.Created, jsTrim(adf.CommentText(c.Body))})
	}
	return out, nil
}

// ── Slack-link comments and description links ─────────────────────────────

// AppendSlackLinkToIssue is appendSlackLinkToIssue: add "Slack thread: <permalink>" to the issue's
// description, keeping its ADF; idempotent ("skipped" when the permalink is already in it).
func (s *Service) AppendSlackLinkToIssue(ctx context.Context, key, permalink string) (string, error) {
	link := jsTrim(permalink)
	if link == "" {
		return "skipped", nil
	}
	var d struct {
		Fields struct {
			Description json.RawMessage `json:"description"`
		} `json:"fields"`
	}
	if err := s.fetchJSON(ctx, http.MethodGet, issuePath(key)+"?fields=description", nil, nil, &d); err != nil {
		return "", err
	}
	raw := d.Fields.Description
	var doc struct {
		Content []any `json:"content"`
	}
	if len(raw) > 0 && string(raw) != "null" {
		if strings.Contains(jsonText(raw), link) {
			return "skipped", nil
		}
		_ = json.Unmarshal(raw, &doc)
	}
	content := append(doc.Content, adf.Node{"type": "paragraph", "content": []adf.Node{{"type": "text", "text": "Slack thread: "}, adf.Link(link)}})
	if _, err := s.fetch(ctx, http.MethodPut, issuePath(key), map[string]any{"fields": map[string]any{
		"description": map[string]any{"type": "doc", "version": 1, "content": content}}}, nil); err != nil {
		return "", err
	}
	return "added", nil
}

// jsonText is JSON.stringify of a decoded value: the text a substring search runs over (Jira's
// escaping, e.g. of "/", is not what JSON.stringify writes).
func jsonText(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	b, _ := marshalNoEscape(v)
	return string(b)
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), err
}

func (s *Service) comments(ctx context.Context, key string) ([]json.RawMessage, error) {
	var d commentsWire
	err := s.fetchJSON(ctx, http.MethodGet, issuePath(key)+"/comment?maxResults=100", nil, nil, &d)
	return d.Comments, err
}

// CommentSlackLinkOnIssue is commentSlackLinkOnIssue: the "linked-task" comment (Settings → Jira)
// with {slack_link} a clickable permalink (appended when the template omits it). An empty template is
// the feature off; idempotent over the issue's existing comments.
func (s *Service) CommentSlackLinkOnIssue(ctx context.Context, key, permalink string) (string, error) {
	link := jsTrim(permalink)
	if link == "" {
		return "skipped", nil
	}
	v := s.view()
	if !s.configured(v.creds()) {
		return "skipped", nil
	}
	tmpl := jsTrim(v.LinkedTaskCommentTemplate)
	if tmpl == "" {
		return "skipped", nil
	}
	cs, err := s.comments(ctx, key)
	if err != nil {
		return "", err
	}
	for _, c := range cs {
		if strings.Contains(jsonText(c), link) {
			return "skipped", nil
		}
	}
	var content []adf.Node
	if strings.Contains(tmpl, "{slack_link}") {
		content = splitLinked(tmpl, "{slack_link}", link)
	} else {
		content = []adf.Node{{"type": "text", "text": tmpl + " "}, adf.Link(link)}
	}
	if _, err := s.fetch(ctx, http.MethodPost, issuePath(key)+"/comment", map[string]any{"body": adf.Doc{Type: "doc", Version: 1,
		Content: []adf.Node{{"type": "paragraph", "content": content}}}}, nil); err != nil {
		return "", err
	}
	return "added", nil
}

// RemoveSlackLinkCommentFromIssue is removeSlackLinkCommentFromIssue: delete every comment carrying
// the permalink (the link side's own match), answering how many.
func (s *Service) RemoveSlackLinkCommentFromIssue(ctx context.Context, key, permalink string) (int, error) {
	link := jsTrim(permalink)
	if link == "" || !s.Configured() {
		return 0, nil
	}
	cs, err := s.comments(ctx, key)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range cs {
		if !strings.Contains(jsonText(c), link) {
			continue
		}
		var id struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(c, &id)
		if _, err := s.fetch(ctx, http.MethodDelete, issuePath(key)+"/comment/"+esc(id.ID), nil, nil); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// ── sprints and boards ────────────────────────────────────────────────────

// activeSprintID is getActiveSprintIdForProject (cached 60 s): the configured board's — else the
// project's first scrum board's — active sprint; nil = none (Kanban, or sprints off).
func (s *Service) activeSprintID(ctx context.Context, projectKey string) (*int64, error) {
	s.mu.Lock()
	c := s.activeSprint
	s.mu.Unlock()
	if c != nil && time.Since(c.at) < time.Minute {
		return c.id, nil
	}
	remember := func(id *int64) (*int64, error) {
		s.mu.Lock()
		s.activeSprint = &sprintCache{id, time.Now()}
		s.mu.Unlock()
		return id, nil
	}
	v := s.view()
	board := v.boardID()
	if board == 0 {
		var d struct {
			Values []struct {
				ID int64 `json:"id"`
			} `json:"values"`
		}
		if err := s.fetchJSON(ctx, http.MethodGet, "/rest/agile/1.0/board?projectKeyOrId="+esc(projectKey)+"&type=scrum", nil, nil, &d); err != nil {
			return nil, err
		}
		if len(d.Values) > 0 {
			board = d.Values[0].ID
		}
	}
	if board == 0 {
		return remember(nil)
	}
	// A raw call: a board without sprints answers 400, which means "no active sprint", not an error.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimSuffix(v.Host, "/")+"/rest/agile/1.0/board/"+strconv.FormatInt(board, 10)+"/sprint?state=active", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("authorization", "Basic "+basic(v.creds()))
	req.Header.Set("accept", "application/json")
	res, err := s.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return remember(nil)
	}
	var d struct {
		Values []struct {
			ID int64 `json:"id"`
		} `json:"values"`
	}
	if err := json.NewDecoder(res.Body).Decode(&d); err != nil {
		return nil, err
	}
	if len(d.Values) == 0 {
		return remember(nil)
	}
	return remember(&d.Values[0].ID)
}

// ensureInActiveSprint is ensureIssueInActiveSprint: whether the issue is now in the active sprint
// (false: no project key, or no active sprint).
func (s *Service) ensureInActiveSprint(ctx context.Context, key string) (bool, error) {
	v := s.view()
	if v.ProjectKey == "" {
		return false, nil
	}
	id, err := s.activeSprintID(ctx, v.ProjectKey)
	if err != nil || id == nil || *id == 0 {
		return false, err
	}
	if _, err := s.fetch(ctx, http.MethodPost, "/rest/agile/1.0/sprint/"+strconv.FormatInt(*id, 10)+"/issue",
		map[string]any{"issues": []string{key}}, nil); err != nil {
		return false, err
	}
	return true, nil
}

// BoardVisibleIssueKeys is fetchBoardVisibleIssueKeys: the keys Greenhopper's xboard shows (Kanban's
// "Days in Done" and quick filters honoured — what the user sees in Jira).
func (s *Service) BoardVisibleIssueKeys(ctx context.Context, boardID int64, projectKey string, c Creds) (map[string]bool, error) {
	var d struct {
		IssuesData struct {
			Issues []struct {
				Key string `json:"key"`
			} `json:"issues"`
		} `json:"issuesData"`
	}
	if err := s.fetchJSON(ctx, http.MethodGet, "/rest/greenhopper/1.0/xboard/work/allData.json?rapidViewId="+
		strconv.FormatInt(boardID, 10)+"&selectedProjectKey="+esc(projectKey), nil, &c, &d); err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for _, is := range d.IssuesData.Issues {
		keys[is.Key] = true
	}
	return keys, nil
}

// FindBoardID is findBoardIdForProject: the project's first board (0 = none).
func (s *Service) FindBoardID(ctx context.Context, projectKey string, c Creds) (int64, error) {
	var d struct {
		Values []struct {
			ID int64 `json:"id"`
		} `json:"values"`
	}
	if err := s.fetchJSON(ctx, http.MethodGet, "/rest/agile/1.0/board?projectKeyOrId="+esc(projectKey), nil, &c, &d); err != nil {
		return 0, err
	}
	if len(d.Values) == 0 {
		return 0, nil
	}
	return d.Values[0].ID, nil
}
