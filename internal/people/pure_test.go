package people

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// golden is testdata/pure_golden.json: lib/people_merge.mjs and lib/people_summary_pure.mjs run over the
// cases in testdata/gen_pure_golden.mjs.
var golden struct {
	Normalise []struct {
		Name     *string
		Suffixes []string
		Out      string
	}
	Merge []struct {
		Records  []jsRecord
		Suffixes []string
		Out      []map[string]any
	}
	Score []struct {
		People []jsRecord
		Out    []struct {
			Closeness int
			Close     bool
			Why       []string
		}
	}
	Load   [][2]any
	Rollup []struct {
		Tickets []struct {
			Key       string
			Title     string
			ParentKey *string `json:"parent_key"`
			UpdatedAt int64   `json:"updated_at"`
		}
		Epics [][2]string
		Limit int
		Out   []WorkItem
	}
	Tiers []struct {
		ID       string
		InSprint bool `json:"in_sprint"`
		Cfg      *TierConfig
		Out      string
	}
	Budget []struct {
		Tier  string
		Items []Activity
		Out   []struct {
			Activity
			Ref string `json:"ref"`
		}
	}
	Hash []struct {
		Items []Activity
		Out   string
	}
	Render struct {
		People []struct {
			Tag   string
			Name  string
			Items []struct {
				Activity
				Ref string `json:"ref"`
			}
		}
		Out string
	}
	Parse []struct {
		Text string
		Max  int
		Out  [][2]json.RawMessage
	}
}

// jsRecord is a PersonRecord as the golden spells it.
type jsRecord struct {
	Name          string         `json:"name"`
	Email         *string        `json:"email"`
	SlackID       *string        `json:"slack_id"`
	GithubLogin   *string        `json:"github_login"`
	JiraAccountID *string        `json:"jira_account_id"`
	Avatar        *string        `json:"avatar"`
	NameRank      *int           `json:"name_rank"`
	Channels      map[string]int `json:"channels"`
	Sources       []string       `json:"sources"`
	LastSeen      *int64         `json:"last_seen"`
	IsMe          bool           `json:"is_me"`
	Team          bool           `json:"team"`
}

func (r jsRecord) record() Record {
	return Record{r.Name, r.Email, r.SlackID, r.GithubLogin, r.JiraAccountID, r.Avatar, r.NameRank, r.Channels, r.Sources, r.LastSeen, r.IsMe, r.Team}
}

func records(rs []jsRecord) []Record {
	out := make([]Record, len(rs))
	for i, r := range rs {
		out[i] = r.record()
	}
	return out
}

func init() {
	b, err := os.ReadFile("testdata/pure_golden.json")
	if err != nil {
		panic(err)
	}
	if err := json.Unmarshal(b, &golden); err != nil {
		panic(err)
	}
}

func TestNormaliseName(t *testing.T) {
	for _, c := range golden.Normalise {
		name := ""
		if c.Name != nil {
			name = *c.Name
		}
		if got := NormaliseName(name, c.Suffixes); got != c.Out {
			t.Errorf("%q %v: %q, want %q", name, c.Suffixes, got, c.Out)
		}
	}
}

// asJS renders a merged record the way the golden spells it, absent and false fields dropped.
func asJS(m *Merged) map[string]any {
	out := map[string]any{"name": m.Name, "keys": m.Keys, "channels": m.Channels, "sources": m.Sources}
	opt := map[string]*string{"email": m.Email, "slack_id": m.SlackID, "github_login": m.GithubLogin,
		"jira_account_id": m.JiraAccountID, "avatar": m.Avatar}
	for k, v := range opt {
		if v != nil {
			out[k] = *v
		}
	}
	if m.NameRank != nil {
		out["name_rank"] = *m.NameRank
	}
	if m.LastSeen != nil {
		out["last_seen"] = *m.LastSeen
	}
	if m.IsMe {
		out["is_me"] = true
	}
	if m.Team {
		out["team"] = true
	}
	return out
}

func normalizeJS(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	if m, ok := out.(map[string]any); ok { // undefined, null and false are all "absent" here
		for k, x := range m {
			if x == nil || x == false {
				delete(m, k)
			}
			if k == "keys" && x == nil {
				m[k] = []any{}
			}
		}
		if m["keys"] == nil {
			m["keys"] = []any{}
		}
		if m["sources"] == nil {
			m["sources"] = []any{}
		}
	}
	return out
}

func TestMergeIdentities(t *testing.T) {
	for i, c := range golden.Merge {
		got := MergeIdentities(records(c.Records), c.Suffixes)
		if len(got) != len(c.Out) {
			t.Fatalf("case %d: %d people, want %d", i, len(got), len(c.Out))
		}
		for j, m := range got {
			g, w := normalizeJS(asJS(m)), normalizeJS(c.Out[j])
			if !reflect.DeepEqual(g, w) {
				t.Errorf("case %d person %d:\n got %v\nwant %v", i, j, g, w)
			}
		}
	}
}

func TestScoreAndLoad(t *testing.T) {
	for i, c := range golden.Score {
		ms := make([]*Merged, len(c.People))
		for j, r := range c.People {
			ms[j] = &Merged{Record: r.record()}
		}
		ScoreCloseness(ms)
		for j, m := range ms {
			w := c.Out[j]
			if m.Closeness != w.Closeness || m.Close != w.Close || !reflect.DeepEqual(m.Why, append([]string{}, w.Why...)) {
				t.Errorf("case %d person %d: %d %v %v, want %+v", i, j, m.Closeness, m.Close, m.Why, w)
			}
		}
	}
	for _, c := range golden.Load {
		if got := LoadLabel(int(c[0].(float64))); got != c[1] {
			t.Errorf("load %v: %s", c[0], got)
		}
	}
}

func TestRollUpWork(t *testing.T) {
	for i, c := range golden.Rollup {
		var ts []WorkTicket
		for _, tk := range c.Tickets {
			ts = append(ts, WorkTicket{tk.Key, tk.Title, tk.ParentKey, tk.UpdatedAt})
		}
		epics := map[string]string{}
		for _, e := range c.Epics {
			epics[e[0]] = e[1]
		}
		got := RollUpWork(ts, epics, c.Limit)
		for j := range got {
			got[j].updatedAt = 0
		}
		if !reflect.DeepEqual(got, append([]WorkItem{}, c.Out...)) {
			t.Errorf("case %d: %+v, want %+v", i, got, c.Out)
		}
	}
}

func TestPickTier(t *testing.T) {
	for _, c := range golden.Tiers {
		cfg := TierConfig{}
		if c.Cfg != nil {
			cfg = *c.Cfg
		}
		if got := PickTier(c.ID, c.InSprint, cfg); got != c.Out {
			t.Errorf("%+v: %s", c, got)
		}
	}
}

func TestBudgetHashRender(t *testing.T) {
	for _, c := range golden.Budget {
		got := BudgetItems(c.Items, c.Tier)
		if len(got) != len(c.Out) {
			t.Fatalf("%s: %d items, want %d", c.Tier, len(got), len(c.Out))
		}
		for i, w := range c.Out {
			g := got[i]
			if g.Ref != w.Ref || g.Text != w.Activity.Text || g.Kind != w.Kind || g.Where != w.Where {
				t.Errorf("%s %d: %s %q, want %s %q", c.Tier, i, g.Ref, g.Text, w.Ref, w.Activity.Text)
			}
		}
	}
	for _, c := range golden.Hash {
		if got := HashItems(c.Items); got != c.Out {
			t.Errorf("hash %v: %s", c.Items, got)
		}
	}
	if got := RenderPeople(asked()); got != golden.Render.Out {
		t.Errorf("render:\n%s\nwant\n%s", got, golden.Render.Out)
	}
}

func asked() []Asked {
	var out []Asked
	for _, p := range golden.Render.People {
		a := Asked{Tag: p.Tag, Name: p.Name}
		for _, it := range p.Items {
			x := it.Activity
			x.Ref = it.Ref
			a.Items = append(a.Items, x)
		}
		out = append(out, a)
	}
	return out
}

func TestParseSummaries(t *testing.T) {
	for i, c := range golden.Parse {
		got, order := ParseSummaries(c.Text, asked(), c.Max)
		if len(order) != len(c.Out) {
			t.Errorf("case %d: %v, want %d people", i, order, len(c.Out))
			continue
		}
		for j, w := range c.Out {
			var tag string
			var want Summary
			_ = json.Unmarshal(w[0], &tag)
			_ = json.Unmarshal(w[1], &want)
			if order[j] != tag || !reflect.DeepEqual(got[tag], want) {
				t.Errorf("case %d %s: %+v, want %s %+v", i, order[j], got[order[j]], tag, want)
			}
		}
	}
}
