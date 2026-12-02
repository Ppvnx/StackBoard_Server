package people

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/flows"
	"github.com/Ppvnx/StackBoard_Server/internal/oneshot"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

const (
	summaryDays = 14 // a fortnight: what someone finished last week is still theirs
	parallel    = 3  // individual calls in flight at once
	// ponytail: the group run is ONE call, so its roster has a ceiling — the first eighty with anything
	// recent. Past that, batch the run.
	groupMax = 80
)

// PersonSummary is what someone is working on, as last written for them (generated_at in ms).
type PersonSummary struct {
	Headline    string        `json:"headline"`
	Items       []WrittenItem `json:"items"`
	Sources     []string      `json:"sources"`
	GeneratedAt int64         `json:"generated_at"`
}

// WrittenItem is one stored item with the records it was written from.
type WrittenItem struct {
	Title    string     `json:"title"`
	Summary  string     `json:"summary"`
	Evidence []Activity `json:"evidence"`
}

// View is GET /api/v2/people.
type View struct {
	Me          *Person  `json:"me"`
	People      []Person `json:"people"`
	Sources     Sources  `json:"sources"`
	Summarizing bool     `json:"summarizing"`
}

type summaryRow struct {
	personID, tier, headline, items, sources, hash string
	generatedAt                                    int64
}

func (s *Service) rows(ctx context.Context) map[string]summaryRow {
	out := map[string]summaryRow{}
	rs, err := s.DB.QueryContext(ctx, `SELECT person_id, tier, headline, items, sources, input_hash, generated_at FROM person_summary`)
	if err != nil {
		return out
	}
	defer rs.Close()
	for rs.Next() {
		var r summaryRow
		if rs.Scan(&r.personID, &r.tier, &r.headline, &r.items, &r.sources, &r.hash, &r.generatedAt) == nil {
			out[r.personID] = r
		}
	}
	return out
}

func (s *Service) tierConfig() TierConfig {
	var v struct {
		People TierConfig `json:"people"`
	}
	_ = s.Settings().Decode(&v)
	return v.People
}

// Summarizing reports a pass in flight.
func (s *Service) Summarizing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running != nil
}

// View is peopleView: the derived view (cached 5 minutes), each person dressed with their tier and
// the summary last written for them — both read fresh, so a toggle and a finished pass show at once.
func (s *Service) View(ctx context.Context, refresh bool) View {
	idx := s.index(ctx, refresh)
	cfg := s.tierConfig()
	stored := map[string]*PersonSummary{}
	for id, r := range s.rows(ctx) {
		var items []WrittenItem
		if json.Unmarshal([]byte(r.items), &items) != nil || len(items) == 0 {
			continue // a bookmark (asked, nothing citable came back), not a summary
		}
		sum := &PersonSummary{Headline: r.headline, Items: items, Sources: []string{}, GeneratedAt: r.generatedAt * 1000}
		_ = json.Unmarshal([]byte(r.sources), &sum.Sources)
		stored[id] = sum
	}
	dress := func(p Person) Person {
		p.Tier = PickTier(p.ID, p.InSprint, cfg)
		p.Summary = stored[p.ID]
		return p
	}
	v := View{People: make([]Person, len(idx.People)), Sources: idx.Sources, Summarizing: s.Summarizing()}
	if idx.Me != nil {
		me := dress(*idx.Me)
		v.Me = &me
	}
	for i, p := range idx.People {
		v.People[i] = dress(p)
	}
	return v
}

// Start is summarizePeople: one pass over everybody, coalesced — a second caller gets the pass in
// flight. viaFlow is the cron's door (the people_summary flow, so its canvas toggle is real); a click
// calls the agent directly, because a run started by a click is not a flow. people.changed fires when
// it starts and when it ends. The returned channel closes when the pass is over.
func (s *Service) Start(viaFlow bool, logf func(string)) <-chan struct{} {
	s.mu.Lock()
	if s.running != nil {
		ch := s.running
		s.mu.Unlock()
		return ch
	}
	ch := make(chan struct{})
	s.running = ch
	s.mu.Unlock()
	if logf == nil {
		logf = func(string) {}
	}
	s.bus().Emit(bus.PeopleChanged, bus.Empty{})
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logf(fmt.Sprintf("people summary: %v", r))
			}
			s.mu.Lock()
			s.running = nil
			s.mu.Unlock()
			close(ch)
			s.bus().Emit(bus.PeopleChanged, bus.Empty{})
		}()
		s.pass(context.Background(), viaFlow, logf)
	}()
	return ch
}

type job struct {
	person Person
	items  []Activity
}

// hashOf is a run's input as one hash — the people in it and everything said of them.
func hashOf(jobs []job) string {
	var all []Activity
	for _, j := range jobs {
		for _, it := range j.items {
			it.Where = j.person.ID + "|" + it.Where
			all = append(all, it)
		}
	}
	return HashItems(all)
}

func (s *Service) agent() agents.Agent {
	as, err := agents.ParseSettings(settings.Stringify(s.Settings().Doc(), ""))
	if err != nil {
		as = &agents.Settings{}
	}
	for _, a := range agents.ResolveAgents(as) {
		if a.ID == "people_summary" {
			return a
		}
	}
	return agents.Agent{ID: "people_summary"}
}

func (s *Service) pass(ctx context.Context, viaFlow bool, logf func(string)) {
	a := s.agent()
	if !a.Enabled {
		logf("people summary: agent disabled")
		return
	}
	idx := s.index(ctx, false)
	activity := s.collect(ctx, idx)
	cfg := s.tierConfig()
	var alone, rest []job
	everyone := idx.People
	if idx.Me != nil {
		everyone = append([]Person{*idx.Me}, everyone...)
	}
	for _, p := range everyone {
		raw := activity[p.ID]
		if len(raw) == 0 {
			continue
		}
		if tier := PickTier(p.ID, p.InSprint, cfg); tier == TierIndividual {
			alone = append(alone, job{p, BudgetItems(raw, tier)})
		} else {
			rest = append(rest, job{p, BudgetItems(raw, tier)})
		}
	}
	if len(rest) > groupMax {
		rest = rest[:groupMax]
	}
	// Somebody with nothing recent has nothing to be summarised from: their summary goes.
	have := s.rows(ctx)
	live := map[string]bool{}
	for _, j := range append(append([]job{}, alone...), rest...) {
		live[j.person.ID] = true
	}
	for id := range have {
		if !live[id] {
			_, _ = s.DB.ExecContext(ctx, `DELETE FROM person_summary WHERE person_id = ?`, id)
		}
	}
	run := func(jobs []job, tier string) bool {
		hash := hashOf(jobs)
		stale := false
		for _, j := range jobs {
			if r, ok := have[j.person.ID]; !ok || r.tier != tier || r.hash != hash {
				stale = true
				break
			}
		}
		if !stale {
			return false
		}
		asked := make([]Asked, len(jobs))
		for i, j := range jobs {
			asked[i] = Asked{Tag: "P" + strconv.Itoa(i+1), Name: j.person.Name, Items: j.items}
		}
		text, ok := s.ask(ctx, a, viaFlow, [][2]string{{"people", RenderPeople(asked)},
			{"max_items", strconv.Itoa(Budgets[tier].MaxItems)}, {"today", time.Now().UTC().Format("2006-01-02")}})
		if !ok { // flow off, launcher down, a timeout: the last summary stands and the next pass asks again
			return false
		}
		parsed, _ := ParseSummaries(text, asked, Budgets[tier].MaxItems)
		for i, j := range jobs {
			var p *Summary
			if got, ok := parsed[asked[i].Tag]; ok {
				p = &got
			}
			var had *summaryRow
			if r, ok := have[j.person.ID]; ok {
				had = &r
			}
			s.store(ctx, j, tier, hash, p, had)
		}
		return true
	}
	calls := 0
	for i := 0; i < len(alone); i += parallel {
		batch := alone[i:min(i+parallel, len(alone))]
		var wg sync.WaitGroup
		var mu sync.Mutex
		for _, j := range batch {
			wg.Add(1)
			go func(j job) {
				defer wg.Done()
				if run([]job{j}, TierIndividual) {
					mu.Lock()
					calls++
					mu.Unlock()
				}
			}(j)
		}
		wg.Wait()
	}
	if len(rest) > 0 && run(rest, TierGroup) {
		calls++
	}
	logf(fmt.Sprintf("people summary: %d individual, %d grouped, %d call(s)", len(alone), len(rest), calls))
}

// ask is the model call: the people_summary flow's `summarise` step (the cron), or the agent itself
// (a click). false = no answer.
func (s *Service) ask(ctx context.Context, a agents.Agent, viaFlow bool, values [][2]string) (string, bool) {
	if s.Ask != nil {
		return s.Ask(ctx, viaFlow, values)
	}
	if viaFlow {
		in := flows.Values{}
		for _, kv := range values {
			in[kv[0]] = kv[1]
		}
		text, ok := flows.RunBuiltin(ctx, "people_summary", 0, in)["summarise"]["text"]
		return text, ok
	}
	r := oneshot.Default()
	if r == nil {
		return "", false
	}
	out := r.RunAgent(ctx, a, values, oneshot.AgentOpts{})
	if !out.OK {
		return "", false
	}
	text, ok := out.Outputs["text"]
	return text, ok
}

// store writes one person's answer. Asked, but nothing citable came back: what was there stands (it
// was cited when written) and only the tier and hash move, so an unchanged input is not asked again.
func (s *Service) store(ctx context.Context, j job, tier, hash string, parsed *Summary, had *summaryRow) {
	if parsed == nil && had != nil {
		_, _ = s.DB.ExecContext(ctx, `UPDATE person_summary SET tier = ?, input_hash = ? WHERE person_id = ?`, tier, hash, j.person.ID)
		return
	}
	byRef := map[string]Activity{}
	for _, it := range j.items {
		byRef[it.Ref] = it
	}
	items := []WrittenItem{}
	headline := ""
	if parsed != nil {
		headline = parsed.Headline
		for _, it := range parsed.Items {
			ev := make([]Activity, len(it.Refs))
			for i, ref := range it.Refs {
				ev[i] = byRef[ref]
			}
			items = append(items, WrittenItem{it.Title, it.Summary, ev})
		}
	}
	var kinds []string
	for _, it := range j.items {
		if !slices.Contains(kinds, it.Kind) {
			kinds = append(kinds, it.Kind)
		}
	}
	ib, _ := json.Marshal(items)
	sb, _ := json.Marshal(kinds)
	_, _ = s.DB.ExecContext(ctx, `INSERT INTO person_summary (person_id, tier, headline, items, sources, input_hash, generated_at)
	   VALUES (?, ?, ?, ?, ?, ?, unixepoch())
	   ON CONFLICT(person_id) DO UPDATE SET
	     tier = excluded.tier, headline = excluded.headline, items = excluded.items,
	     sources = excluded.sources, input_hash = excluded.input_hash, generated_at = excluded.generated_at`,
		j.person.ID, tier, headline, string(ib), string(sb), hash)
}

// ── the five local sources ────────────────────────────────────────────────

// collect is everyone's recent activity by Person.ID — local reads only, each record attributed by
// the merge's own keys (Index.Owner); a record of the user's own goes in under "me".
func (s *Service) collect(ctx context.Context, idx *Index) map[string][]Activity {
	by := map[string][]Activity{}
	add := func(key string, it Activity) {
		id := idx.Owner[key]
		if key == "me" {
			id = ""
			if idx.Me != nil {
				id = idx.Me.ID
			}
		}
		if id == "" || strings.TrimFunc(it.Text, jsSpace) == "" {
			return
		}
		by[id] = append(by[id], it)
	}
	cutoff := time.Now().Add(-summaryDays * 24 * time.Hour).UnixMilli()
	if s.enabled("jira") {
		s.tickets(ctx, add, cutoff)
	}
	if s.enabled("slack") {
		s.slackActivity(ctx, add, cutoff)
	}
	s.pulls(ctx, add, cutoff)
	s.meetings(add, cutoff, idx)
	if s.enabled("google") {
		s.mail(ctx, add, cutoff)
	}
	return by
}

type adder func(key string, it Activity)

// tickets: in the active sprint, in flight, or finished inside the window — NEVER by updated_at,
// which the sync rewrites every pass.
func (s *Service) tickets(ctx context.Context, add adder, cutoff int64) {
	var v struct {
		Jira struct {
			Host string `json:"host"`
		} `json:"jira"`
	}
	_ = s.Settings().Decode(&v)
	host := strings.TrimSuffix(v.Jira.Host, "/")
	epics := map[string]string{}
	if er, err := s.DB.QueryContext(ctx, `SELECT jira_key, title FROM task WHERE jira_issue_type = 'Epic'`); err == nil {
		for er.Next() {
			var k, t string
			if er.Scan(&k, &t) == nil {
				epics[k] = t
			}
		}
		er.Close()
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT jira_assignee_account_id, jira_key, title, description, column_id, jira_parent_key,
	        updated_at, done_at
	   FROM task
	  WHERE jira_assignee_account_id IS NOT NULL AND archived = 0 AND jira_issue_type IS NOT 'Epic'
	    AND (jira_in_sprint = 1 OR column_id NOT IN ('done', 'obsolete', 'backlog')
	         OR (column_id IN ('done', 'obsolete') AND done_at >= ?))`, cutoff/1000)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var account, key, title, column string
		var desc, parent *string
		var updated int64
		var done *int64
		if rows.Scan(&account, &key, &title, &desc, &column, &parent, &updated, &done) != nil {
			continue
		}
		state := strings.ReplaceAll(column, "_", " ")
		if parent != nil && epics[*parent] != "" {
			state += `; part of "` + epics[*parent] + `"`
		}
		text := title + " (" + state + ")"
		if desc != nil && strings.TrimFunc(*desc, jsSpace) != "" {
			text += " — " + *desc
		}
		var link *string
		if host != "" {
			link = ptr(host + "/browse/" + key)
		}
		at := updated
		if (column == "done" || column == "obsolete") && done != nil && *done != 0 {
			at = *done
		}
		add("jira:"+account, Activity{Kind: "ticket", Where: key, Text: text, Link: link, At: ptr(at * 1000)})
	}
}

// conversationLabel is slack_activity conversationLabel.
func conversationLabel(kind string, channelName, author, authorName *string) string {
	if kind == "dm" {
		switch {
		case authorName != nil:
			return *authorName
		case author != nil:
			return *author
		}
		return "DM"
	}
	if channelName != nil && *channelName != "" {
		return "#" + *channelName
	}
	return "Slack"
}

func head16(s string, n int) string {
	u := utf16.Encode([]rune(s))
	if len(u) <= n {
		return s
	}
	return string(utf16.Decode(u[:n]))
}

// slackActivity: what they wrote in the threads and DMs the feed holds — one record per conversation
// per person, led by what the thread is about when they did not open it.
func (s *Service) slackActivity(ctx context.Context, add adder, cutoff int64) {
	rows, err := s.DB.QueryContext(ctx, `SELECT kind, channel_name, author, author_name, text, permalink, ts, messages
	   FROM slack_activity WHERE fetched_at >= ?`, cutoff/1000)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var kind, text, ts string
		var channelName, author, authorName, permalink, msgs *string
		if rows.Scan(&kind, &channelName, &author, &authorName, &text, &permalink, &ts, &msgs) != nil {
			continue
		}
		thread := parseMessages(msgs)
		if len(thread) == 0 {
			thread = []message{{Author: author, AuthorName: authorName, Text: &text, TS: &ts}}
		}
		opener := thread[0]
		type said struct {
			name  *string
			texts []string
			at    int64
		}
		by := newOrdered[*said]()
		for _, m := range thread {
			if m.Author == nil || *m.Author == "" || m.Text == nil || strings.TrimFunc(*m.Text, jsSpace) == "" || m.TS == nil {
				continue
			}
			sec, err := strconv.ParseFloat(strings.TrimFunc(*m.TS, jsSpace), 64)
			at := int64(sec * 1000)
			if err != nil || float64(at) < float64(cutoff) {
				continue
			}
			acc, ok := by.m[*m.Author]
			if !ok {
				acc = &said{name: m.AuthorName}
				by.put(*m.Author, acc)
			}
			acc.texts = append(acc.texts, *m.Text)
			acc.at = max(acc.at, at)
		}
		for _, a := range by.keys {
			sd := by.m[a]
			about := ""
			if opener.Author == nil || *opener.Author != a {
				ot := ""
				if opener.Text != nil {
					ot = *opener.Text
				}
				about = "(in a thread about: " + head16(ot, 120) + ") "
			}
			add("slack:"+a, Activity{Kind: "slack", Where: conversationLabel(kind, channelName, author, authorName), Who: sd.name,
				Text: about + strings.Join(sd.texts, " / "), Link: permalink, At: ptr(sd.at)})
		}
	}
}

var prURL = regexp.MustCompile(`github\.com/([^/]+/[^/]+)/pull/(\d+)`)

func prLabel(url string) string {
	if m := prURL.FindStringSubmatch(url); m != nil {
		return m[1] + "#" + m[2]
	}
	return url
}

// pulls: the pull requests they opened, and the ones they reviewed or commented on.
func (s *Service) pulls(ctx context.Context, add adder, cutoff int64) {
	rows, err := s.DB.QueryContext(ctx, `SELECT url, title, author, state, reviews_json, comments_json, checked_at
	   FROM pr_snapshot WHERE checked_at >= ?`, cutoff/1000)
	if err != nil {
		return
	}
	defer rows.Close()
	logins := func(raw *string) []string {
		if raw == nil {
			return nil
		}
		var arr []struct {
			Author *struct {
				Login string `json:"login"`
			} `json:"author"`
		}
		if json.Unmarshal([]byte(*raw), &arr) != nil {
			return nil
		}
		var out []string
		for _, r := range arr {
			if r.Author != nil && r.Author.Login != "" {
				out = append(out, r.Author.Login)
			}
		}
		return out
	}
	for rows.Next() {
		var url string
		var title, author, state, reviews, comments *string
		var checked int64
		if rows.Scan(&url, &title, &author, &state, &reviews, &comments, &checked) != nil {
			continue
		}
		t := url
		if title != nil {
			t = *title
		}
		base := Activity{Kind: "pr", Where: prLabel(url), Link: ptr(url), At: ptr(checked * 1000)}
		if author != nil && *author != "" {
			st := "open"
			if state != nil {
				st = strings.ToLower(*state)
			}
			it := base
			it.Who, it.Text = author, "Opened: "+t+" ("+st+")"
			add("gh:"+strings.ToLower(*author), it)
		}
		var others []string
		for _, l := range append(logins(reviews), logins(comments)...) {
			if !slices.Contains(others, l) {
				others = append(others, l)
			}
		}
		by := "a"
		if author != nil {
			by = *author
		}
		for _, l := range others {
			if author != nil && l == *author {
				continue
			}
			it := base
			it.Who, it.Text = ptr(l), "Reviewed "+by+" pull request: "+t
			add("gh:"+strings.ToLower(l), it)
		}
	}
}

var titleHash = regexp.MustCompile(`^#[\t\n\v\f\r \x{a0}\x{feff}]*`)

var captionLine = regexp.MustCompile(`^\*\*(.+?)\*\*:[\t\n\v\f\r \x{a0}\x{feff}]*(.*)$`)

// meetings: what they said in the calls the Meet copilot transcribed — one record per meeting per
// speaker; a caption of a word or two is not work.
//
// ponytail: a record is the speaker's lines joined and then clipped, so a long call keeps what they
// said FIRST; extract per transcript once and cache it if summaries miss what was said late.
func (s *Service) meetings(add adder, cutoff int64, idx *Index) {
	for _, f := range meetFiles() {
		at, ok := meetingAt(filepath.Base(f))
		if !ok || at.UnixMilli() < cutoff {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		lines := strings.Split(string(b), "\n")
		title := strings.Split(titleHash.ReplaceAllString(lines[0], ""), " — ")[0]
		if title == "" {
			title = filepath.Base(f)
		}
		said := newOrdered[[]string]()
		for _, line := range lines {
			hit := captionLine.FindStringSubmatch(line)
			if hit == nil || len(utf16.Encode([]rune(hit[2]))) < 25 {
				continue
			}
			who := strings.TrimFunc(hit[1], jsSpace)
			said.put(who, append(said.m[who], hit[2]))
		}
		ms := at.UnixMilli()
		for _, speaker := range said.keys {
			it := Activity{Kind: "meeting", Where: title, Who: ptr(speaker), Text: strings.Join(said.m[speaker], " "), At: ptr(ms)}
			if speaker == "You" {
				add("me", it)
			} else {
				add("name:"+NormaliseName(speaker, idx.Suffixes), it)
			}
		}
	}
}

// mail: the mail they sent that the Email feed holds (a notification address owns no card, so
// machine mail falls out by itself).
func (s *Service) mail(ctx context.Context, add adder, cutoff int64) {
	rows, err := s.DB.QueryContext(ctx, `SELECT subject, link, messages FROM gmail_thread WHERE fetched_at >= ?`, cutoff/1000)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var subject, link, msgs *string
		if rows.Scan(&subject, &link, &msgs) != nil || msgs == nil {
			continue
		}
		var ms []struct {
			From *struct {
				Email string  `json:"email"`
				Name  *string `json:"name"`
			} `json:"from"`
			Date    float64 `json:"date"`
			Subject string  `json:"subject"`
			Text    string  `json:"text"`
			Snippet string  `json:"snippet"`
		}
		if json.Unmarshal([]byte(*msgs), &ms) != nil {
			continue
		}
		for _, m := range ms {
			if m.From == nil || m.From.Email == "" || !(m.Date >= float64(cutoff)) {
				continue
			}
			where := "Email"
			switch {
			case subject != nil && *subject != "":
				where = *subject
			case m.Subject != "":
				where = m.Subject
			}
			who := m.From.Name
			if who == nil {
				who = ptr(m.From.Email)
			}
			text := m.Text
			if text == "" {
				text = m.Snippet
			}
			add("email:"+strings.ToLower(m.From.Email), Activity{Kind: "email", Where: where, Who: who, Text: text, Link: link,
				At: ptr(int64(m.Date))})
		}
	}
}
