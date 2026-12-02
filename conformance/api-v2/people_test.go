//go:build conformance

package apiv2

// The people group: who you work with, derived from what the board already has.
//
// What is worth pinning here is the DERIVATION, because every input is a table somebody else writes
// and nothing fails loudly when one stops arriving:
//
//   - a colleague's work comes out of the Jira mirror's `task.jira_assignee_*`, rolled up to EPICS
//     and never listed as tickets;
//   - a finished or stale ticket is not load (that distinction is the whole reason `load.active` is
//     believable);
//   - one person under a Jira name AND a GitHub login is ONE card — the merge is the piece whose
//     failure attributes one colleague's work to another;
//   - what somebody is WORKING ON is written by a model, from local rows only, and nothing it says
//     reaches the page without citing a row it was handed. The model here is a local stand-in that
//     cites everything plus one reference it invented.
//
// Seeded straight into the host's SQLite, because no `/api/v2` route sets an assignee: the Jira sync
// is the only writer and it needs a live Jira. Rows are inert data (no agent_run, no column move), so
// nothing here can wake the host's schedulers.

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

const (
	peopleDay     = 86_400
	peopleStandIn = "people-test-model"
)

func peopleNow() int64 { return time.Now().Unix() }

var (
	peopleBlock = regexp.MustCompile(`(?m)^## `)
	peopleRef   = regexp.MustCompile(`(?m)^\[([A-Z]\d+)\]`)
)

func peopleSeed(t *testing.T) {
	t.Helper()
	now := peopleNow()
	task := func(title, column, key string, acct, name, email any, issueType string, parent any, updated int64) {
		Exec(t, `INSERT INTO task (title, description, column_id, jira_key, jira_assignee_account_id,
		                           jira_assignee_name, jira_assignee_email, jira_issue_type,
		                           jira_parent_key, updated_at)
		         VALUES (?, '', ?, ?, ?, ?, ?, ?, ?, ?)`, title, column, key, acct, name, email, issueType, parent, updated)
	}
	// The epic two of Dana's tickets hang off — its TITLE is what a card shows.
	task("Checkout rewrite", "backlog", "PEO-100", nil, nil, nil, "Epic", nil, now)
	dana := func(title, column, key, issueType string, parent any, updated int64) {
		task(title, column, key, "acct-dana", "Dana Hughes", "dana.hughes@example.com", issueType, parent, updated)
	}
	dana("ship the cart", "in_progress", "PEO-1", "Task", "PEO-100", now)
	dana("ship the till", "backlog", "PEO-2", "Task", "PEO-100", now-peopleDay)
	dana("one-off", "backlog", "PEO-3", "Bug", nil, now-2*peopleDay)
	// Not load: one finished, one nobody has touched in three months.
	dana("shipped already", "done", "PEO-4", "Task", nil, now)
	dana("forgotten", "backlog", "PEO-5", "Task", nil, now-90*peopleDay)
	// A second person, with an open PR — and the GitHub login that must merge onto this same Jira
	// identity rather than becoming a second card.
	task("their thing", "backlog", "PEO-6", "acct-kim", "Kim Alvarez", "kim@example.com", "Task", nil, now)
	// An epic ASSIGNED to someone is a container, not a thing they are doing — counting it would put
	// every epic owner permanently at the top of the load ranking and list the epic twice on their
	// own card.
	dana("Dana's epic", "backlog", "PEO-200", "Epic", nil, now)
	pr := func(url, state, author, reviews string) {
		Exec(t, `INSERT INTO pr_snapshot (url, state, author, reviews_json, comments_json, checked_at)
		         VALUES (?, ?, ?, ?, '[]', ?)`, url, state, author, reviews, now)
	}
	pr("https://github.com/acme/app/pull/7", "OPEN", "kimalvarez", "[]")
	// The three shapes a machine account arrives in. Only the first is labelled by GitHub; the other
	// two are ordinary Users with more PRs than any human, and corroboration is the only thing that
	// tells them apart.
	pr("https://github.com/acme/app/pull/8", "MERGED", "terrateam-runner", Of(A{
		J{"author": J{"login": "github-actions", "__typename": "Bot"}},
		J{"author": J{"login": "dependabot[bot]", "__typename": "User"}},
	}).String())
	// Slack: Dana is first seen as a bare id (a thread stores `author_name` only for its trigger
	// author), and named only in a later row's messages. Jira calls her by a different name entirely
	// — the shape that put colleagues' legal names on the page.
	conv := func(key, messages string) {
		Exec(t, `INSERT INTO slack_activity (dedup_key, kind, channel, author, author_name, text, ts, messages, created_at)
		         VALUES (?, 'dm', 'D1', 'UDANA', NULL, '', '1', ?, ?)`, key, messages, now)
	}
	conv("peo-a", "[]")
	conv("peo-b", Of(A{J{"author": "UDANA", "authorName": "Dana Hughes", "authorAvatar": "a.png", "text": "hi", "ts": "2"}}).String())

	// ── what a summary is written from ──
	// Dana is in the active sprint, so she is read on her own; Kim is not.
	Exec(t, `UPDATE task SET jira_in_sprint = 1 WHERE jira_key IN ('PEO-1', 'PEO-2')`)
	// A message of hers from TODAY (the rows above carry epoch-second `ts`s, far outside any
	// window), in a thread somebody else opened.
	Exec(t, `INSERT INTO slack_activity (dedup_key, kind, channel, channel_name, author, author_name,
	                                     text, permalink, ts, messages, created_at)
	         VALUES ('peo-today', 'channel', 'C_PEO', 'checkout', 'UOTHER', 'Someone Else',
	                 'is the till landing this week?', 'https://example.slack.com/archives/C_PEO/p5', ?, ?, ?)`,
		fmt.Sprint(now-60),
		Of(A{
			J{"author": "UOTHER", "authorName": "Someone Else", "authorAvatar": nil, "text": "is the till landing this week?", "ts": fmt.Sprint(now - 60)},
			J{"author": "UDANA", "authorName": "Dana Hughes", "authorAvatar": nil, "text": "yes, the cart is blocked on it", "ts": fmt.Sprint(now - 30)},
		}).String(), now)
	Exec(t, `UPDATE pr_snapshot SET title = 'ship the till' WHERE url LIKE '%/pull/7'`)
	// A call she spoke in. The Meet copilot's transcripts are plain files under STACKBOARD_MEET_DIR,
	// dated by their stem — today's, so it never ages out.
	meetDir := filepath.Join(H.Dir, "meet")
	if err := os.MkdirAll(meetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcript := "# Meet Checkout sync (checkout) — today\n\n" +
		"**Dana Hughes**: the cart is blocked until the till lands\n" +
		"**Dana Hughes**: okay\n" +
		"**You**: noted, thanks for the update on that\n"
	name := fmt.Sprintf("checkout-%sT09-00-00.md", time.Now().UTC().Format("2006-01-02"))
	if err := os.WriteFile(filepath.Join(meetDir, name), []byte(transcript), 0o644); err != nil {
		t.Fatal(err)
	}
}

func peopleByName(people V, name string) V {
	return people.Find(func(p V) bool { return p.Get("name").Str() == name })
}

func TestPeople(t *testing.T) {
	peopleSeed(t)

	t.Run("GET /api/v2/people", func(t *testing.T) {
		t.Run("rolls a person's active tickets up to the epics they sit under", func(t *testing.T) {
			dana := peopleByName(Get(t, "/api/v2/people?refresh=1").Get("people"), "Dana Hughes")
			True(t, !dana.Null(), "the Jira mirror alone is enough to put someone on this page")
			var lines A
			for _, w := range dana.Get("working_on").Arr() {
				lines = append(lines, A{w.Get("title"), w.Get("count"), w.Get("is_epic")})
			}
			Eq(t, lines, A{A{"Checkout rewrite", 2, true}, A{"one-off", 1, false}},
				"two tickets under one epic are one line carrying its TITLE; an orphan is its own")
			Eq(t, dana.Get("email"), "dana.hughes@example.com")
			True(t, !dana.Get("working_on").Some(func(w V) bool { return w.Get("title").Str() == "Dana's epic" }),
				"an epic they OWN is a container, not a line of their work")
		})

		t.Run("counts only live tickets as load — done and stale are not a plate", func(t *testing.T) {
			dana := peopleByName(Get(t, "/api/v2/people").Get("people"), "Dana Hughes")
			Eq(t, dana.Get("load", "active"), 3, "done, stale and the epic they own are not load")
			Eq(t, dana.Get("load", "label"), "steady")
			Eq(t, dana.Get("load", "open_prs"), 0)
		})

		t.Run("merges a Jira name and the GitHub login that squashes it into one card", func(t *testing.T) {
			kim := regexp.MustCompile(`(?i)kim`)
			kims := Get(t, "/api/v2/people").Get("people").Filter(func(p V) bool {
				return kim.MatchString(p.Get("name").Str()) || p.Get("github_login").Str() == "kimalvarez"
			})
			Eq(t, len(kims), 1, "`Kim Alvarez` and `kimalvarez` are one person, not two cards")
			Eq(t, kims[0].Get("github_login"), "kimalvarez")
			Eq(t, kims[0].Get("jira_account_id"), "acct-kim")
			Eq(t, kims[0].Get("load", "open_prs"), 1, "their open PR rides along in the numbers")
		})

		t.Run("keeps machine accounts off a page about colleagues", func(t *testing.T) {
			var names []string
			for _, p := range Get(t, "/api/v2/people").Get("people").Arr() {
				names = append(names, p.Get("github_login").Str())
			}
			True(t, !slices.Contains(names, "github-actions"), "GitHub labels this one a Bot")
			True(t, !slices.Contains(names, "dependabot[bot]"), "and this one labels itself")
			True(t, !slices.Contains(names, "terrateam-runner"),
				"an ordinary User seen ONLY in pull requests is a service account, not a colleague")
			True(t, slices.Contains(names, "kimalvarez"), "corroborated by a Jira identity — kept")
		})

		t.Run("calls someone by the name you know them by, not the one Jira has", func(t *testing.T) {
			people := Get(t, "/api/v2/people").Get("people")
			dana := people.Find(func(p V) bool { return p.Get("slack_id").Str() == "UDANA" })
			True(t, !dana.Null(), "the Slack identity merged onto a person")
			Eq(t, dana.Get("name"), "Dana Hughes", "named by a later row, not left as `UDANA`")
			Eq(t, dana.Get("avatar"), "a.png", "and the portrait rides along")
			rawID := regexp.MustCompile(`^U[A-Z]+$`)
			True(t, !people.Some(func(p V) bool { return rawID.MatchString(p.Get("name").Str()) }),
				"no raw Slack id is ever shown as a name")
		})

		t.Run("says which sources answered, so an empty view is explicable", func(t *testing.T) {
			view := Get(t, "/api/v2/people")
			Eq(t, view.Get("sources", "jira"), true, "the board's Jira mirror has rows")
			Eq(t, view.Get("sources", "slack"), true, "the seeded conversation counts")
			Eq(t, view.Get("sources", "github"), true, "the PR snapshot counts")
			// Nobody is on the `team`: that needs Slack user groups, and the harness has no token to
			// read them with. That is the point of `sources` — a thin view is legible rather than
			// silently wrong.
			for _, p := range view.Get("people").Arr() {
				team := p.Get("team")
				True(t, team.Null() || team.Is(false) || team.Is(""), "nobody is on the team: "+team.String())
			}
		})

		t.Run("orders by closeness and never ranks the user among their own colleagues", func(t *testing.T) {
			view := Get(t, "/api/v2/people")
			people := view.Get("people")
			True(t, !people.Some(func(p V) bool { return p.Get("is_me").Bool() }), "`me` is served apart from the list")
			if me := view.Get("me"); !me.Null() {
				Eq(t, me.Get("close"), false, "the user is never their own close colleague")
			}
			var scores []float64
			for _, p := range people.Arr() {
				scores = append(scores, p.Get("closeness").Num())
			}
			True(t, slices.IsSortedFunc(scores, func(a, b float64) int { return cmp.Compare(b, a) }), "closest first: %v", scores)
		})
	})

	t.Run("what each person is working on", func(t *testing.T) {
		// A model that cites everything it was handed — and one reference it made up. One line per
		// person, which is the shape the agent is asked for.
		var mu sync.Mutex
		var calls []string
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			prompt := ""
			if len(body.Messages) > 0 {
				prompt = body.Messages[0].Content
			}
			mu.Lock()
			calls = append(calls, prompt)
			mu.Unlock()
			var lines []string
			for _, block := range peopleBlock.Split(prompt, -1)[1:] {
				p, _, _ := strings.Cut(block, " ")
				refs := []string{}
				for _, m := range peopleRef.FindAllStringSubmatch(block, -1) {
					refs = append(refs, m[1])
				}
				lines = append(lines, Of(J{
					"p":        p,
					"headline": fmt.Sprintf("on the checkout (%s)", p),
					"items":    A{J{"title": "Checkout", "summary": "Shipping it.", "refs": append(refs, "Z9")}},
				}).String())
			}
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(Of(J{"content": A{J{"type": "text", "text": strings.Join(lines, "\n")}}}).String()))
		}))

		// Point the `people_summary` agent at the stand-in, through a provider and a launcher that are
		// this file's ALONE: borrowing the shared `anthropic-api` provider lets another test repoint it
		// mid-pass. Called before EVERY pass, not once: a sibling restoring `providers` or `launchers`
		// from its own snapshot takes these two with it.
		standIn := func(t *testing.T) {
			t.Helper()
			s := Get(t, "/api/v2/settings")
			if !s.Get("providers").Some(func(p V) bool { return p.Get("id").Str() == peopleStandIn }) {
				providers := A{}
				for _, p := range s.Get("providers").Arr() {
					providers = append(providers, p)
				}
				providers = append(providers, J{"id": peopleStandIn, "label": "People test", "type": "anthropic-api",
					"env": J{"ANTHROPIC_BASE_URL": model.URL, "ANTHROPIC_API_KEY": "test"}})
				API(t, "PATCH", "/api/v2/settings", J{"providers": providers})
			}
			if !s.Get("launchers").Some(func(l V) bool { return l.Get("name").Str() == peopleStandIn }) {
				API(t, "POST", "/api/v2/launchers", J{"name": peopleStandIn, "provider": peopleStandIn, "model": "stand-in"})
			}
			API(t, "PATCH", "/api/v2/agents/people_summary", J{"launcher_name": peopleStandIn})
		}

		t.Cleanup(func() {
			API(t, "PATCH", "/api/v2/agents/people_summary", J{"launcher_name": ""})
			Do(t, "DELETE", fmt.Sprintf("/api/v2/launchers/%s", peopleStandIn), nil)
			providers := A{}
			for _, p := range Get(t, "/api/v2/settings").Get("providers").Arr() {
				if p.Get("id").Str() != peopleStandIn {
					providers = append(providers, p)
				}
			}
			API(t, "PATCH", "/api/v2/settings", J{"providers": providers, "people": J{"individual": A{}, "grouped": A{}}})
			model.Close()
		})

		// The view once a pass has LANDED. A pass whose call failed keeps what it had and asks again
		// next time (that is the product's own rule), so a pass something knocked the stand-in out
		// from under is simply run again.
		summarised := func(t *testing.T, landed func(V) bool) V {
			t.Helper()
			for attempt := 0; attempt < 5; attempt++ {
				standIn(t)
				Eq(t, Get(t, "/api/v2/people?refresh=1").Get("summarizing"), true, "a refresh starts a pass and says so")
				var view V
				for i := 0; i < 240; i++ {
					if view = Get(t, "/api/v2/people"); !view.Get("summarizing").Bool() {
						break
					}
					time.Sleep(250 * time.Millisecond)
				}
				if view.Get("summarizing").Bool() {
					t.Fatal("the summary pass never finished")
				}
				if landed == nil || landed(view) {
					return view
				}
			}
			t.Fatal("no pass reached the stand-in model")
			return V{}
		}
		about := func(name string) []string {
			mu.Lock()
			defer mu.Unlock()
			var out []string
			for _, c := range calls {
				if strings.Contains(c, "— "+name) {
					out = append(out, c)
				}
			}
			return out
		}
		kinds := func(person V) []string {
			var out []string
			for _, item := range person.Get("summary", "items").Arr() {
				for _, e := range item.Get("evidence").Arr() {
					if k := e.Get("kind").Str(); !slices.Contains(out, k) {
						out = append(out, k)
					}
				}
			}
			slices.Sort(out)
			return out
		}

		t.Run("reads the sprint one person at a time and everybody else in one call", func(t *testing.T) {
			find := func(view V) (V, V) {
				people := view.Get("people")
				return peopleByName(people, "Dana Hughes"),
					people.Find(func(p V) bool { return p.Get("github_login").Str() == "kimalvarez" })
			}
			dana, kim := find(summarised(t, func(view V) bool {
				d, k := find(view)
				return !d.Get("summary").Null() && !k.Get("summary").Null()
			}))
			Eq(t, dana.Get("in_sprint"), true)
			Eq(t, dana.Get("tier"), "individual", "a ticket in the active sprint is the default list")
			Eq(t, kim.Get("tier"), "group")

			hers := about("Dana Hughes")
			Eq(t, len(hers), 1)
			Eq(t, len(peopleBlock.FindAllString(hers[0], -1)), 1, "a call about her alone")
			shared := about("Kim Alvarez")
			Eq(t, len(shared), 1, "everybody else shares ONE call")
			True(t, !strings.Contains(shared[0], "Dana Hughes —"))

			Eq(t, kinds(dana), A{"meeting", "slack", "ticket"}, "all three local sources that hold her")
			sources := dana.Get("summary", "sources").Strs()
			slices.Sort(sources)
			Eq(t, sources, kinds(dana))
			evidence := dana.Get("summary", "items", 0, "evidence")
			var tickets []string
			for _, e := range evidence.Filter(func(e V) bool { return e.Get("kind").Str() == "ticket" }) {
				tickets = append(tickets, e.Get("where").Str())
			}
			slices.Sort(tickets)
			Eq(t, tickets, A{"PEO-1", "PEO-2"}, "her sprint — not the finished ticket, the stale one, or the epic she owns")
			byKind := func(k string) V { return evidence.Find(func(e V) bool { return e.Get("kind").Str() == k }) }
			Match(t, byKind("slack").Get("text").Str(),
				`^\(in a thread about: is the till landing this week\?\) yes, the cart is blocked on it$`,
				"her words, led by what the thread she answered was about")
			Eq(t, byKind("meeting").Get("text"), "the cart is blocked until the till lands",
				"what she said in the call — a one-word caption is not work")
			Eq(t, evidence.Len(), len(peopleRef.FindAllString(hers[0], -1)),
				"every record she was read from is cited; the reference the model invented is not")
			Eq(t, kinds(kim), A{"pr"}, "Kim's ticket is unstarted backlog — the PR is what they are on")
			Eq(t, kim.Get("summary", "items", 0, "evidence", 0, "text"), "Opened: ship the till (open)")
		})

		t.Run("asks again only about what changed", func(t *testing.T) {
			// HER calls, not all of them: the shared call's input is everyone else on the host, and
			// other tests seed people into it.
			before := len(about("Dana Hughes"))
			summarised(t, nil)
			Eq(t, len(about("Dana Hughes")), before, "nothing of hers moved, so nothing was asked")

			Exec(t, `INSERT INTO slack_activity (dedup_key, kind, channel, author, author_name, text, ts, messages, created_at)
			         VALUES ('peo-later', 'dm', 'D1', 'UDANA', 'Dana Hughes', 'the till landed, cart is unblocked', ?, '[]', ?)`,
				fmt.Sprint(peopleNow()), peopleNow())
			view := summarised(t, func(V) bool { return len(about("Dana Hughes")) > before })
			hers := about("Dana Hughes")
			Eq(t, len(hers), before+1, "one new message of Dana's is one call about Dana")
			Match(t, hers[len(hers)-1], `the till landed, cart is unblocked`)
			True(t, !peopleByName(view.Get("people"), "Dana Hughes").Get("summary").Null())
		})

		t.Run("lets the user move someone between the two runs", func(t *testing.T) {
			dana := "dana.hughes@example.com"
			API(t, "PATCH", "/api/v2/settings", J{"people": J{"individual": A{"kim@example.com"}, "grouped": A{dana}}})
			people := Get(t, "/api/v2/people").Get("people")
			Eq(t, people.ByID(dana).Get("tier"), "group", "a sprint-mate taken off the list")
			Eq(t, people.ByID("kim@example.com").Get("tier"), "individual", "and someone added to it")
		})
	})
}
