package people

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

type fakeSlack struct {
	mu    sync.Mutex
	asked []string
	users map[string]SlackUser
	team  []string

	status map[string]Status
}

func (f *fakeSlack) UserID(context.Context) (string, error) { return "UME", nil }
func (f *fakeSlack) UserInfo(_ context.Context, id string) SlackUser {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, id)
	return f.users[id]
}
func (f *fakeSlack) GroupTeammateIDs(context.Context) ([]string, error) { return f.team, nil }
func (f *fakeSlack) Statuses(context.Context) map[string]Status         { return f.status }

func str(s string) *string { return &s }

// Bots are dropped by users.info.is_bot BEFORE scoring, and only the Slack-only uncorroborated are
// asked; a teammate nothing else names is named by Slack; a PR-only identity is a machine.
func TestMachinesGoBeforeScoring(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	st, err := settings.Open(filepath.Join(t.TempDir(), "settings.json"), settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("STACKBOARD_MEET_DIR", t.TempDir())
	now := time.Now().Unix()
	conv := `INSERT INTO slack_activity (dedup_key, kind, channel, author, author_name, text, ts, messages, created_at)
	         VALUES (?, 'channel', 'C1', ?, ?, '', '1', '[]', ?)`
	for i := 0; i < 40; i++ { // a loud alerting app: 40 threads
		_, _ = d.Exec(conv, "bot"+string(rune('a'+i%26))+string(rune('a'+i/26)), "UBOT", "Alerts", now)
	}
	_, _ = d.Exec(conv, "h1", "UHUMAN", "Ana Ruiz", now)
	_, _ = d.Exec(conv, "h2", "UHUMAN", "Ana Ruiz", now)
	_, _ = d.Exec(`INSERT INTO task (title, column_id, jira_key, jira_assignee_account_id, jira_assignee_name, updated_at)
	               VALUES ('x', 'backlog', 'ABC-1', 'acc-j', 'Jo Park', ?)`, now)
	_, _ = d.Exec(`INSERT INTO pr_snapshot (url, state, author, reviews_json, comments_json, checked_at)
	               VALUES ('https://github.com/acme/app/pull/1', 'OPEN', 'ci-runner', '[]', '[]', ?)`, now)
	sl := &fakeSlack{users: map[string]SlackUser{"UME": {Name: str("Sol Vega")}, "UBOT": {IsBot: true}, "UTEAM": {Name: str("Lee Mori")}}, team: []string{"UTEAM"}}
	gone := now - 60
	sl.status = map[string]Status{"UTEAM": {Text: "Vacationing", Emoji: ":palm_tree:"}, "UHUMAN": {Text: "Lunch", Until: &gone}}
	s := &Service{DB: d, Bus: bus.New(), Settings: st.Get, Slack: sl}
	idx := s.index(context.Background(), true)

	var names []string
	for _, p := range idx.People {
		names = append(names, p.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"Ana Ruiz", "Jo Park", "Lee Mori"}) {
		t.Fatalf("people %v", names)
	}
	for _, p := range idx.People {
		if p.Name == "Ana Ruiz" && (p.Closeness != 40 || !p.Close) {
			t.Errorf("with the bot gone the busiest human sets the bar: %+v", p)
		}
		if p.Name == "Lee Mori" && !p.Team {
			t.Error("a teammate is flagged")
		}
		if p.Name == "Lee Mori" && (p.Status == nil || p.Status.Text != "Vacationing") {
			t.Errorf("a set Slack status is shown: %+v", p.Status)
		}
		if p.Name == "Ana Ruiz" && p.Status != nil {
			t.Errorf("an expired status is not: %+v", p.Status)
		}
	}
	slices.Sort(sl.asked)
	if !slices.Equal(sl.asked, []string{"UBOT", "UHUMAN", "UME", "UTEAM"}) {
		t.Errorf("users.info asked about %v", sl.asked) // me, the two Slack-only authors, the unnamed teammate
	}
	if idx.Me == nil || !idx.Me.IsMe || idx.Me.SlackID == nil {
		t.Error("me is seeded from Slack", idx.Me)
	}
}
