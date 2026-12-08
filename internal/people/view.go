package people

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/jira"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// SlackUser is users.info as the Slack client answers it (nil = unknown).
type SlackUser struct {
	Name, Avatar, Email *string
	IsBot               bool
}

// Slack is the slice of the Slack client the view asks (the slack key's internal/slack.Client):
// the user's own id, one person's users.info (its 7-day slack_user cache included), and the ids of
// the user's group teammates — ONE request, ids only. Every method answers "nothing" with no token.
type Slack interface {
	UserID(ctx context.Context) (string, error)
	UserInfo(ctx context.Context, id string) SlackUser
	GroupTeammateIDs(ctx context.Context) ([]string, error)
	// Statuses is every member's set Slack status by user id (nil = unknown).
	Statuses(ctx context.Context) map[string]Status
}

// Service is the People view and its summary pass. One per process.
type Service struct {
	DB       *sql.DB
	Bus      *bus.Bus
	Settings func() settings.Settings
	// Enabled is extensionEnabled(id); nil reads settings.extensions.disabled.
	Enabled func(id string) bool
	Jira    *jira.Service // getMyself; nil = Jira says nothing
	Slack   Slack         // nil = Slack says nothing
	// GhLogins is the logged-in gh accounts (github.LoginsSync); the first is the user's.
	GhLogins func() []string
	// Ask overrides the summary model call (tests); nil = the people_summary flow (the cron) or the
	// agent directly (a click).
	Ask func(ctx context.Context, viaFlow bool, values [][2]string) (string, bool)

	mu       sync.Mutex
	cached   *Index
	cachedAt time.Time
	running  chan struct{} // a summary pass in flight; closed when it ends
}

const (
	windowDays = 90 // how far back any channel looks
	activeDays = 30 // tickets older than this are backlog, not load
	viewTTL    = 5 * time.Minute
)

// Status is a person's Slack status — "Out of office", :palm_tree: — as they set it. Until is epoch
// seconds; nil = until they clear it.
type Status struct {
	Text  string `json:"text"`
	Emoji string `json:"emoji"`
	Until *int64 `json:"until"`
}

// Channels are a person's counts per channel.
type Channels struct {
	Slack    int `json:"slack"`
	Github   int `json:"github"`
	Meetings int `json:"meetings"`
	Jira     int `json:"jira"`
}

// Load is how full someone's plate reads.
type Load struct {
	Active  int    `json:"active"`
	OpenPRs int    `json:"open_prs"`
	Label   string `json:"label"`
}

// Person is one card, dressed with its tier and summary on the way out.
type Person struct {
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	Avatar        *string        `json:"avatar"`
	Email         *string        `json:"email"`
	SlackID       *string        `json:"slack_id"`
	GithubLogin   *string        `json:"github_login"`
	JiraAccountID *string        `json:"jira_account_id"`
	IsMe          bool           `json:"is_me"`
	Team          bool           `json:"team"`
	Closeness     int            `json:"closeness"`
	Close         bool           `json:"close"`
	Why           []string       `json:"why"`
	WorkingOn     []WorkItem     `json:"working_on"`
	InSprint      bool           `json:"in_sprint"`
	Status        *Status        `json:"status"`
	Tier          string         `json:"tier"`
	Summary       *PersonSummary `json:"summary"`
	Load          Load           `json:"load"`
	Channels      Channels       `json:"channels"`
	// LastSeen is SECONDS on the wire, as the TS host serves it (its schema says ms; no presenter
	// converts it). Kept for parity — fix the client and the host together.
	LastSeen *int64 `json:"last_seen"`
}

// Sources says which of the four channels contributed.
type Sources struct {
	Jira     bool `json:"jira"`
	Slack    bool `json:"slack"`
	Github   bool `json:"github"`
	Meetings bool `json:"meetings"`
}

// Index is the assembled view plus what the merge knew: merge key → Person.ID (how a record is
// attributed to a card by the SAME rule that merged it), and the org suffixes.
type Index struct {
	Me       *Person
	People   []Person
	Sources  Sources
	Owner    map[string]string
	Suffixes []string
}

func (s *Service) enabled(id string) bool {
	if s.Enabled != nil {
		return s.Enabled(id)
	}
	return s.Settings().ExtensionEnabled(id)
}

func (s *Service) bus() *bus.Bus {
	if s.Bus != nil {
		return s.Bus
	}
	return bus.Default
}

// index is peopleIndex: the view, cached 5 minutes (refresh rebuilds it).
func (s *Service) index(ctx context.Context, refresh bool) *Index {
	s.mu.Lock()
	if !refresh && s.cached != nil && time.Since(s.cachedAt) < viewTTL {
		idx := s.cached
		s.mu.Unlock()
		return idx
	}
	s.mu.Unlock()
	idx := s.build(ctx)
	s.mu.Lock()
	s.cached, s.cachedAt = idx, time.Now()
	s.mu.Unlock()
	return idx
}

func since(days int) int64 { return time.Now().Unix() - int64(days)*86400 }

func ptr[T any](v T) *T { return &v }

var collator = collate.New(language.English)

func (s *Service) build(ctx context.Context) *Index {
	var records []Record
	var src Sources

	// 1. ME first, seeded with every identifier at once: the one person the merge must not split.
	if me := s.meRecord(ctx); me != nil {
		records = append(records, *me)
	}
	// 2. JIRA — the board's own mirror.
	work := newOrdered[jiraWork]()
	if s.enabled("jira") {
		work = s.jiraWork(ctx)
	}
	src.Jira = len(work.keys) > 0
	for _, id := range work.keys {
		w := work.m[id]
		records = append(records, Record{Name: w.name, Email: w.email, JiraAccountID: ptr(w.accountID), NameRank: ptr(RankJira),
			Channels: map[string]int{"jira": 0}, Sources: []string{"jira"}, LastSeen: ptr(w.lastSeen)})
	}
	// 3. SLACK — the feed's table, plus the user groups that say who is on the TEAM (ids only).
	if s.enabled("slack") {
		sl := s.slackPeople(ctx)
		src.Slack = len(sl) > 0
		records = append(records, sl...)
		for _, id := range s.teammateIDs(ctx) {
			records = append(records, Record{Name: id, NameRank: ptr(99), SlackID: ptr(id), Team: true, Sources: []string{"slack"}})
		}
	}
	// 4. GITHUB and 5. MEETINGS.
	gh := s.githubPeople(ctx)
	src.Github = len(gh) > 0
	records = append(records, gh...)
	meet := s.meetPeople()
	src.Meetings = len(meet) > 0
	records = append(records, meet...)

	suffixes := s.orgSuffixes(ctx)
	merged := MergeIdentities(records, suffixes)

	// Shared epics: needs the user's Jira identity, certain only once their names are one person.
	myEpics := map[string]bool{}
	for _, p := range merged {
		if p.IsMe && p.JiraAccountID != nil {
			if w, ok := work.m[*p.JiraAccountID]; ok {
				for _, e := range w.epics {
					myEpics[e] = true
				}
			}
			break
		}
	}
	for _, p := range merged {
		if p.IsMe || p.JiraAccountID == nil {
			continue
		}
		if w, ok := work.m[*p.JiraAccountID]; ok {
			n := 0
			for _, e := range w.epics {
				if myEpics[e] {
					n++
				}
			}
			p.Channels["jira"] = n
		}
	}

	// Machine accounts go BEFORE scoring, never after: whoever is left sets the denominator.
	real := s.withoutMachines(ctx, merged, src)
	s.nameTheUnnamed(ctx, real)

	prs := s.openPRCounts(ctx)
	sprint := map[string]bool{}
	if s.enabled("jira") {
		sprint = s.sprintAccounts(ctx)
	}
	var statuses map[string]Status
	if s.enabled("slack") && s.Slack != nil {
		statuses = s.Slack.Statuses(ctx)
	}
	now := time.Now().Unix()
	ScoreCloseness(real)
	keysOf := map[string][]string{}
	var scored []Person
	for _, p := range real {
		var w *jiraWork
		if p.JiraAccountID != nil {
			if x, ok := work.m[*p.JiraAccountID]; ok {
				w = &x
			}
		}
		login := ""
		if p.GithubLogin != nil {
			login = strings.ToLower(*p.GithubLogin)
		}
		id := p.Name
		for _, c := range []*string{p.Email, p.SlackID, p.GithubLogin} {
			if c != nil {
				id = *c
				break
			}
		}
		id = strings.ToLower(id)
		keysOf[id] = p.Keys
		person := Person{ID: id, Name: p.Name, Avatar: p.Avatar, Email: p.Email, SlackID: p.SlackID, GithubLogin: p.GithubLogin,
			JiraAccountID: p.JiraAccountID, IsMe: p.IsMe, Team: p.Team, Closeness: p.Closeness, Close: p.Close, Why: p.Why,
			WorkingOn: []WorkItem{}, InSprint: p.JiraAccountID != nil && sprint[*p.JiraAccountID],
			Channels: Channels{p.Channels["slack"], p.Channels["github"], p.Channels["meetings"], p.Channels["jira"]},
			LastSeen: p.LastSeen}
		if p.SlackID != nil {
			// An expired status can outlive Slack clearing it by the sweep's TTL.
			if st, ok := statuses[*p.SlackID]; ok && (st.Until == nil || *st.Until > now) {
				person.Status = &st
			}
		}
		active := 0
		if w != nil {
			person.WorkingOn, active = w.work, w.active
		}
		person.Load = Load{active, prs[login], LoadLabel(active)}
		// A name and nothing else is a caption artefact, not a colleague.
		if person.IsMe || person.Closeness > 0 || person.Team || active > 0 {
			scored = append(scored, person)
		}
	}
	slices.SortStableFunc(scored, func(a, b Person) int {
		if a.Closeness != b.Closeness {
			return b.Closeness - a.Closeness
		}
		return collator.CompareString(a.Name, b.Name)
	})
	idx := &Index{People: []Person{}, Sources: src, Owner: map[string]string{}, Suffixes: suffixes}
	for _, p := range scored {
		for _, k := range keysOf[p.ID] { // only people who made the page own anything
			idx.Owner[k] = p.ID
		}
		if p.IsMe {
			if idx.Me == nil {
				me := p
				idx.Me = &me
			}
			continue
		}
		idx.People = append(idx.People, p)
	}
	return idx
}

// ordered is a Map with JavaScript's insertion order.
type ordered[T any] struct {
	keys []string
	m    map[string]T
}

func newOrdered[T any]() ordered[T] { return ordered[T]{m: map[string]T{}} }

func (o *ordered[T]) put(k string, v T) {
	if _, ok := o.m[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.m[k] = v
}

// meRecord is the user's own identities, from the three places that each know one. Jira is asked
// live (one cached call, the only source of the account id); a failure leaves that half nil.
func (s *Service) meRecord(ctx context.Context) *Record {
	var self *jira.Self
	if s.enabled("jira") && s.Jira != nil {
		self = s.Jira.Myself(ctx)
	}
	var info *SlackUser
	slackID := ""
	if s.enabled("slack") && s.Slack != nil {
		if id, err := s.Slack.UserID(ctx); err == nil && id != "" {
			slackID = id
			u := s.Slack.UserInfo(ctx, id)
			info = &u
		}
	}
	var login *string
	if s.GhLogins != nil {
		if ls := s.GhLogins(); len(ls) > 0 {
			login = &ls[0]
		}
	}
	var name *string
	switch {
	case info != nil && info.Name != nil:
		name = info.Name
	case self != nil:
		name = &self.DisplayName
	default:
		name = login
	}
	if name == nil || *name == "" {
		return nil
	}
	r := &Record{Name: *name, GithubLogin: login, NameRank: ptr(RankJira), IsMe: true, Sources: []string{"jira", "slack", "github"}}
	switch {
	case self != nil && self.Email != nil:
		r.Email = self.Email
	case info != nil && info.Email != nil:
		r.Email = info.Email
	default:
		var v struct {
			Jira struct {
				Email string `json:"email"`
			} `json:"jira"`
		}
		_ = s.Settings().Decode(&v)
		if v.Jira.Email != "" {
			r.Email = &v.Jira.Email
		}
	}
	if slackID != "" {
		r.SlackID = &slackID
	}
	if self != nil {
		r.JiraAccountID = &self.AccountID
	}
	if info != nil && info.Name != nil && *info.Name != "" {
		r.NameRank = ptr(RankSlack)
	}
	if info != nil {
		r.Avatar = info.Avatar
	}
	return r
}

type jiraWork struct {
	accountID string
	name      string
	email     *string
	active    int
	lastSeen  int64
	tickets   []WorkTicket
	epics     []string
	work      []WorkItem
}

// jiraWork is everyone's LIVE work out of the Jira mirror: not archived, not finished, not an epic
// (an epic they own is a container), touched inside activeDays.
func (s *Service) jiraWork(ctx context.Context) ordered[jiraWork] {
	by := newOrdered[jiraWork]()
	rows, err := s.DB.QueryContext(ctx, `SELECT jira_assignee_account_id, jira_assignee_name, jira_assignee_email, jira_key, title,
	        jira_parent_key, updated_at
	   FROM task
	  WHERE jira_assignee_account_id IS NOT NULL AND archived = 0 AND column_id NOT IN ('done', 'obsolete')
	    AND jira_issue_type IS NOT 'Epic' AND updated_at >= ?
	  ORDER BY updated_at DESC`, since(activeDays))
	if err != nil {
		return by
	}
	for rows.Next() {
		var acc, key, title string
		var name, email, parent *string
		var updated int64
		if rows.Scan(&acc, &name, &email, &key, &title, &parent, &updated) != nil {
			continue
		}
		w, ok := by.m[acc]
		if !ok {
			w = jiraWork{accountID: acc, email: email, name: acc}
			if name != nil {
				w.name = *name
			} else if email != nil {
				w.name = *email
			}
		}
		w.active++
		w.lastSeen = max(w.lastSeen, updated)
		w.tickets = append(w.tickets, WorkTicket{key, title, parent, updated})
		by.put(acc, w)
	}
	rows.Close()
	epicTitles := map[string]string{}
	if er, err := s.DB.QueryContext(ctx, `SELECT jira_key, title FROM task WHERE jira_issue_type = 'Epic'`); err == nil {
		for er.Next() {
			var k, t string
			if er.Scan(&k, &t) == nil {
				epicTitles[k] = t
			}
		}
		er.Close()
	}
	for _, id := range by.keys {
		w := by.m[id]
		w.work = RollUpWork(w.tickets, epicTitles, 4)
		for _, t := range w.tickets {
			e := t.Key
			if t.ParentKey != nil {
				e = *t.ParentKey
			}
			if !slices.Contains(w.epics, e) {
				w.epics = append(w.epics, e)
			}
		}
		by.m[id] = w
	}
	return by
}

// sprintAccounts is whose tickets are in the active sprint (the mirror's jira_in_sprint flag).
func (s *Service) sprintAccounts(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT jira_assignee_account_id FROM task
	   WHERE jira_in_sprint = 1 AND archived = 0 AND jira_assignee_account_id IS NOT NULL`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out[id] = true
		}
	}
	return out
}

// message is one stored Slack message (slack_activity.messages, camelCase).
type message struct {
	Author       *string `json:"author"`
	AuthorName   *string `json:"authorName"`
	AuthorAvatar *string `json:"authorAvatar"`
	Text         *string `json:"text"`
	TS           *string `json:"ts"`
}

// parseMessages is slack_activity parseMessages: the stored thread, [] when absent or unreadable.
func parseMessages(raw *string) []message {
	if raw == nil || *raw == "" {
		return nil
	}
	var ms []message
	if json.Unmarshal([]byte(*raw), &ms) != nil {
		return nil
	}
	return ms
}

// slackPeople is who talks to you, out of the feed's own table: one count per conversation per
// person (a chatty thread is not a closer colleague). No network call — users.info is paced.
func (s *Service) slackPeople(ctx context.Context) []Record {
	rows, err := s.DB.QueryContext(ctx, `SELECT author, author_name, messages, created_at FROM slack_activity WHERE created_at >= ?`,
		since(windowDays))
	if err != nil {
		return nil
	}
	defer rows.Close()
	type who struct{ name, avatar *string }
	by := newOrdered[*Record]()
	for rows.Next() {
		var author, authorName, msgs *string
		var created int64
		if rows.Scan(&author, &authorName, &msgs, &created) != nil {
			continue
		}
		speakers := newOrdered[who]()
		if author != nil && *author != "" {
			speakers.put(*author, who{authorName, nil})
		}
		for _, m := range parseMessages(msgs) {
			if m.Author == nil || *m.Author == "" {
				continue
			}
			prev, ok := speakers.m[*m.Author]
			w := who{m.AuthorName, m.AuthorAvatar}
			if ok {
				if prev.name != nil {
					w.name = prev.name
				}
				if prev.avatar != nil {
					w.avatar = prev.avatar
				}
			}
			speakers.put(*m.Author, w)
		}
		for _, id := range speakers.keys {
			w := speakers.m[id]
			if acc, ok := by.m[id]; ok {
				acc.Channels["slack"]++
				if acc.Avatar == nil {
					acc.Avatar = w.avatar
				}
				// The first row that mentions someone does not always name them; without this the record
				// keeps the raw U… id and loses the name contest to Jira's legal name.
				if acc.Name == id && w.name != nil && *w.name != "" {
					acc.Name = *w.name
				}
				ls := max(*acc.LastSeen, created)
				acc.LastSeen = &ls
				continue
			}
			name := id
			if w.name != nil {
				name = *w.name
			}
			by.put(id, &Record{Name: name, NameRank: ptr(RankSlack), SlackID: ptr(id), Avatar: w.avatar,
				Channels: map[string]int{"slack": 1}, Sources: []string{"slack"}, LastSeen: ptr(created)})
		}
	}
	out := make([]Record, 0, len(by.keys))
	for _, k := range by.keys {
		out = append(out, *by.m[k])
	}
	return out
}

// teammateIDs is the user's Slack user groups — the team — best-effort (no scope: no team flags).
func (s *Service) teammateIDs(ctx context.Context) []string {
	if s.Slack == nil {
		return nil
	}
	ids, err := s.Slack.GroupTeammateIDs(ctx)
	if err != nil {
		return nil
	}
	return ids
}

// githubPeople is who shows up on the PRs the poller tracks — author, reviewer, commenter — one count
// per PR per person. GitHub's own `__typename: "Bot"` and a `[bot]` login never count.
func (s *Service) githubPeople(ctx context.Context) []Record {
	rows, err := s.DB.QueryContext(ctx, `SELECT author, reviews_json, comments_json, checked_at FROM pr_snapshot WHERE checked_at >= ?`,
		since(windowDays))
	if err != nil {
		return nil
	}
	defer rows.Close()
	by := newOrdered[*Record]()
	bump := func(login string, at int64, bot bool) {
		if login == "" || bot || strings.HasSuffix(login, "[bot]") {
			return
		}
		key := strings.ToLower(login)
		if acc, ok := by.m[key]; ok {
			acc.Channels["github"]++
			ls := max(*acc.LastSeen, at)
			acc.LastSeen = &ls
			return
		}
		by.put(key, &Record{Name: login, NameRank: ptr(RankGithub), GithubLogin: ptr(login), Channels: map[string]int{"github": 1},
			Sources: []string{"github"}, LastSeen: ptr(at)})
	}
	type seen struct {
		login string
		bot   bool
	}
	logins := func(raw *string) []seen {
		if raw == nil {
			return nil
		}
		var arr []struct {
			Author *struct {
				Login    string `json:"login"`
				Typename string `json:"__typename"`
			} `json:"author"`
		}
		if json.Unmarshal([]byte(*raw), &arr) != nil {
			return nil
		}
		o := newOrdered[bool]()
		for _, r := range arr {
			if r.Author != nil && r.Author.Login != "" {
				o.put(r.Author.Login, r.Author.Typename == "Bot")
			}
		}
		out := make([]seen, len(o.keys))
		for i, k := range o.keys {
			out[i] = seen{k, o.m[k]}
		}
		return out
	}
	for rows.Next() {
		var author, reviews, comments *string
		var checked int64
		if rows.Scan(&author, &reviews, &comments, &checked) != nil {
			continue
		}
		var all []seen
		if author != nil && *author != "" {
			all = append(all, seen{*author, false})
		}
		all = append(append(all, logins(reviews)...), logins(comments)...)
		done := map[string]bool{}
		for _, x := range all {
			if done[strings.ToLower(x.login)] {
				continue
			}
			done[strings.ToLower(x.login)] = true
			bump(x.login, checked, x.bot)
		}
	}
	out := make([]Record, 0, len(by.keys))
	for _, k := range by.keys {
		out = append(out, *by.m[k])
	}
	return out
}

// withoutMachines drops machine accounts BEFORE scoring. GitHub: an identity seen ONLY in pull
// requests is uncorroborated (CI and Terraform runners are ordinary Users with more PRs than any
// human). Slack: users.info.is_bot, asked only of the Slack-only uncorroborated. Both rules are gated
// on another source having ANSWERED, and an author Slack cannot resolve is KEPT.
func (s *Service) withoutMachines(ctx context.Context, merged []*Merged, src Sources) []*Merged {
	corroborated := func(p *Merged) bool {
		return p.IsMe || p.Team || p.JiraAccountID != nil || p.Channels["meetings"] > 0 || p.Channels["slack"] > 0
	}
	anyOther := src.Slack || src.Jira || src.Meetings
	var kept []*Merged
	for _, p := range merged {
		if !anyOther || corroborated(p) || p.Channels["github"] == 0 {
			kept = append(kept, p)
		}
	}
	bots := map[string]bool{}
	if s.Slack != nil {
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, p := range kept {
			if p.IsMe || p.SlackID == nil || *p.SlackID == "" || p.Team || p.JiraAccountID != nil || p.Channels["meetings"] > 0 {
				continue
			}
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				if s.Slack.UserInfo(ctx, id).IsBot {
					mu.Lock()
					bots[id] = true
					mu.Unlock()
				}
			}(*p.SlackID)
		}
		wg.Wait()
	}
	out := kept[:0:0]
	for _, p := range kept {
		if p.SlackID == nil || !bots[*p.SlackID] {
			out = append(out, p)
		}
	}
	return out
}

// nameTheUnnamed asks Slack about the few teammates nothing else on the board has named.
func (s *Service) nameTheUnnamed(ctx context.Context, people []*Merged) {
	if s.Slack == nil {
		return
	}
	var wg sync.WaitGroup
	for _, p := range people {
		if p.SlackID == nil || *p.SlackID == "" || p.Name != *p.SlackID {
			continue
		}
		wg.Add(1)
		go func(p *Merged) {
			defer wg.Done()
			info := s.Slack.UserInfo(ctx, *p.SlackID)
			if info.Name != nil && *info.Name != "" {
				p.Name = *info.Name
			}
			if p.Avatar == nil {
				p.Avatar = info.Avatar
			}
			if p.Email == nil {
				p.Email = info.Email
			}
		}(p)
	}
	wg.Wait()
}

// openPRCounts is open PRs per author login — the other half of the load numbers.
func (s *Service) openPRCounts(ctx context.Context) map[string]int {
	out := map[string]int{}
	rows, err := s.DB.QueryContext(ctx, `SELECT author, count(*) FROM pr_snapshot WHERE state = 'OPEN' AND author IS NOT NULL GROUP BY author`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var a string
		var n int
		if rows.Scan(&a, &n) == nil {
			out[strings.ToLower(a)] = n
		}
	}
	return out
}

var (
	speakerRe = regexp.MustCompile(`(?m)^\*\*(.+?)\*\*:`)
	stemDate  = regexp.MustCompile(`-(\d{4})-(\d{2})-(\d{2})T\d{2}-\d{2}-\d{2}$`)
	ownerRe   = regexp.MustCompile(`(?i)github\.com[:/]([^/]+)/`)
)

// meetingAt is the local noon of the date a transcript's file STEM ends with (read from the NAME, so
// a scan skips old calls without opening one); false when it carries none.
func meetingAt(file string) (time.Time, bool) {
	m := stemDate.FindStringSubmatch(strings.TrimSuffix(file, ".md"))
	if m == nil {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("2006-01-02T15:04:05", m[1]+"-"+m[2]+"-"+m[3]+"T12:00:00", time.Local)
	return t, err == nil
}

func meetFiles() []string {
	dir := paths.MeetDir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".md") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// meetPeople is who you are actually in calls with: each meeting counts a speaker once; `You` is
// the user and never a colleague.
func (s *Service) meetPeople() []Record {
	cutoff := time.Now().Add(-windowDays * 24 * time.Hour)
	by := newOrdered[*Record]()
	for _, f := range meetFiles() {
		at, ok := meetingAt(filepath.Base(f))
		if !ok || at.Before(cutoff) {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		speakers := newOrdered[bool]()
		for _, hit := range speakerRe.FindAllStringSubmatch(string(b), -1) {
			if name := strings.TrimFunc(hit[1], jsSpace); name != "" && name != "You" {
				speakers.put(name, true)
			}
		}
		secs := at.Unix()
		for _, name := range speakers.keys {
			key := strings.ToLower(name)
			if acc, ok := by.m[key]; ok {
				acc.Channels["meetings"]++
				ls := max(*acc.LastSeen, secs)
				acc.LastSeen = &ls
				continue
			}
			by.put(key, &Record{Name: name, NameRank: ptr(RankMeet), Channels: map[string]int{"meetings": 1},
				Sources: []string{"meet"}, LastSeen: ptr(secs)})
		}
	}
	out := make([]Record, 0, len(by.keys))
	for _, k := range by.keys {
		out = append(out, *by.m[k])
	}
	return out
}

// orgSuffixes is the org suffixes a GitHub login carries (`-acme`), from the repo owners the board
// already knows — never typed in.
func (s *Service) orgSuffixes(ctx context.Context) []string {
	var out []string
	rows, err := s.DB.QueryContext(ctx, `SELECT remote_url FROM repo WHERE remote_url IS NOT NULL`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var u string
		if rows.Scan(&u) != nil {
			continue
		}
		if m := ownerRe.FindStringSubmatch(u); m != nil {
			if suf := "-" + strings.ToLower(m[1]); !slices.Contains(out, suf) {
				out = append(out, suf)
			}
		}
	}
	return out
}
