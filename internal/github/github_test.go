package github

import (
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func sp(s string) *string { return &s }

func TestSelfReview(t *testing.T) {
	re := SelfReviewRegex([]string{"lgtm", " self-review ", ""})
	me := "octocat"
	c := func(login, body, at string) Comment { return Comment{&Author{Login: login}, sp(body), sp(at)} }
	if !IsSelfReviewed(SelfReviewable{Comments: []Comment{c(me, "LGTM", "2026-10-22T10:00:00Z")}}, me, re) {
		t.Error("the Quick Post comment counts")
	}
	if IsSelfReviewed(SelfReviewable{Comments: []Comment{c("someone", "LGTM", "2026-10-22T10:00:00Z")}}, me, re) {
		t.Error("someone else saying it does not")
	}
	if IsSelfReviewed(SelfReviewable{Comments: []Comment{c(me, "rebased", "2026-10-22T10:00:00Z")}}, me, re) {
		t.Error("an unrelated comment does not")
	}
	if IsSelfReviewed(SelfReviewable{Comments: []Comment{c(me, "unlgtmable", "2026-10-22T10:00:00Z")}}, me, re) {
		t.Error("a word inside a word does not")
	}
	pr := SelfReviewable{Comments: []Comment{c(me, "self-review done", "2026-10-22T10:00:00Z")}, LastCommitAt: sp("2026-10-22T11:00:00Z")}
	if IsSelfReviewed(pr, me, re) {
		t.Error("a later commit undoes it")
	}
	pr.LastCommitAt = sp("2026-10-22T09:00:00Z")
	if !IsSelfReviewed(pr, me, re) {
		t.Error("an earlier commit does not")
	}
	if IsSelfReviewed(pr, "", re) {
		t.Error("no login: cannot tell")
	}
	approved := SelfReviewable{Reviews: []Review{{Author: &Author{Login: me}, State: sp("approved")}}}
	if at, ok := SelfReviewedAt(approved, me, nil); !ok || at != 0 {
		t.Errorf("an APPROVED review with no stamp counts at 0: %v %v", at, ok)
	}
	if SelfReviewRegex([]string{" "}) != nil {
		t.Error("no words, no regex")
	}
}

func TestMergeInvolving(t *testing.T) {
	row := func(url, updated string) SearchRow {
		r := SearchRow{URL: url, UpdatedAt: sp(updated), Repository: &struct {
			NameWithOwner string `json:"nameWithOwner"`
		}{"Org/repo"}}
		return r
	}
	merged := MergeInvolving([]Search{
		{Relation: "mine", Rows: []SearchRow{row("b", "2026-01-01T00:00:00Z"), row("a", "2026-06-01T00:00:00Z"), row("c", "2026-06-01T00:00:00Z")}},
		{Relation: "team_review_requested", Team: "Org/a", Rows: []SearchRow{row("a", "x")}},
		{Relation: "team_review_requested", Team: "Org/b", Rows: []SearchRow{row("a", "x"), {Title: sp("no url")}}},
		{Relation: "team_review_requested", Team: "Org/a", Rows: []SearchRow{row("a", "x")}},
	})
	var urls []string
	for _, p := range merged {
		urls = append(urls, p.URL)
	}
	if !reflect.DeepEqual(urls, []string{"a", "c", "b"}) {
		t.Fatalf("order: %v", urls)
	}
	a := merged[0]
	if !a.Relations.Mine || !a.Relations.TeamReviewRequested || a.Relations.ReviewRequested {
		t.Errorf("relations: %+v", a.Relations)
	}
	if !reflect.DeepEqual(a.Teams, []string{"Org/a", "Org/b"}) || a.Repo != "Org/repo" {
		t.Errorf("teams/repo: %v %q", a.Teams, a.Repo)
	}
	bare := MergeInvolving([]Search{{Relation: "mine", Rows: []SearchRow{{URL: "u"}}}})[0]
	if bare.Author != nil || bare.Repo != "" || bare.CreatedAt != nil || len(bare.Labels) != 0 || len(bare.Teams) != 0 {
		t.Errorf("tolerant of missing fields: %+v", bare)
	}
	if got := MergeInvolving(nil); len(got) != 0 {
		t.Error("empty in, empty out")
	}
}

// Every logged-in account is you: a PR authored by the NON-active account is still "mine".
func TestFetchInvolvingSearchesEveryAccount(t *testing.T) {
	setAccountsForTest(&accountCache{at: time.Now(), byOwner: map[string]account{},
		logins: []string{"home", "work"}, tokens: []string{"tok-home", "tok-work"}})
	t.Cleanup(func() { setAccountsForTest(nil) })
	fakeGH(t, `case "$*" in
  *--author=@me*) echo "[{\"url\":\"https://github.com/o/r/pull/$GH_TOKEN\"}]" ;;
  *) echo "[]" ;;
esac`)
	var urls []string
	for _, p := range FetchInvolving(true) {
		if !p.Relations.Mine {
			t.Errorf("%s: not tagged mine", p.URL)
		}
		urls = append(urls, p.URL)
	}
	sort.Strings(urls)
	if want := []string{"https://github.com/o/r/pull/tok-home", "https://github.com/o/r/pull/tok-work"}; !reflect.DeepEqual(urls, want) {
		t.Fatalf("urls: %v", urls)
	}
}

func TestAccountsDiscoveryAndTokens(t *testing.T) {
	log := fakeGH(t, `case "$*" in
  "api user --jq .login") echo work ;;
  "auth status") echo "  ✓ Logged in to github.com account work (keyring)" ; echo "  ✓ Logged in to github.com account home (keyring)" >&2 ; exit 1 ;;
  "auth token --user work") echo tok-work ;;
  "auth token --user home") echo tok-home ;;
  "api user/orgs --paginate --jq .[].login") if [ "$GH_TOKEN" = tok-work ]; then echo Acme; echo Shared; else echo shared; echo Side; fi ;;
esac`)
	setAccountsForTest(nil)
	t.Cleanup(func() { setAccountsForTest(nil) })
	if got := Logins(); !reflect.DeepEqual(got, []string{"work", "home"}) {
		t.Fatalf("logins: %v", got)
	}
	// The active account needs no override; a secondary-only owner gets its token; first claim wins.
	for owner, want := range map[string]string{"acme": "", "ACME": "", "shared": "", "side": "tok-home", "home": "tok-home", "nobody": ""} {
		if got := TokenForOwner(owner); got != want {
			t.Errorf("TokenForOwner(%q) = %q, want %q", owner, got, want)
		}
	}
	// The sync twin answers the owner-matched token even for the active account.
	if got := TokenForOwnerSync("acme"); got != "tok-work" {
		t.Errorf("TokenForOwnerSync(acme) = %q", got)
	}
	if got := TokenForRemote("git@github.com:Side/repo.git"); got != "tok-home" {
		t.Errorf("TokenForRemote = %q", got)
	}
	if LoginForOwner("side") != "home" || LoginForOwner("nobody") != "work" || LoginForOwner("") != "work" {
		t.Error("LoginForOwner: owner-matched, else the active login")
	}
	n := len(calls(t, log))
	_ = Logins()
	if len(calls(t, log)) != n {
		t.Error("a fresh cache makes no further gh call")
	}
	// Stale: the sync reads still answer the old cache.
	acctNow = func() time.Time { return time.Now().Add(2 * time.Hour) }
	t.Cleanup(func() { acctNow = time.Now })
	if got := LoginsSync(); !reflect.DeepEqual(got, []string{"work", "home"}) {
		t.Errorf("stale LoginsSync answers the old cache: %v", got)
	}
	accounts() // drain the refresh it kicked while this test's fake gh is still installed
}

func TestLoginsSyncColdIsUnknown(t *testing.T) {
	fakeGH(t, "exit 1")
	setAccountsForTest(nil)
	t.Cleanup(func() { setAccountsForTest(nil) })
	if got := LoginsSync(); got != nil {
		t.Errorf("cold cache: %v", got)
	}
	accounts() // let the refresh it kicked land before the next test installs its own cache
}

func TestEnsureLabels(t *testing.T) {
	setAccountsForTest(&accountCache{at: time.Now(), byOwner: map[string]account{}})
	t.Cleanup(func() { setAccountsForTest(nil) })
	log := fakeGH(t, `case "$1 $2" in
  "pr list") echo '[{"url":"https://github.com/o/r/pull/1"}]' ;;
  "pr edit") case "$3" in *pull/3) exit 1 ;; esac ;;
  "label create") exit 1 ;;
esac`)
	got := EnsureLabels([]string{"https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2", "https://github.com/o/r/pull/3", "not a pr"}, "epic-x")
	if got != (LabelResult{Already: 1, Labeled: 1, Failed: 1}) {
		t.Fatalf("result: %+v", got)
	}
	var verbs []string
	for _, c := range calls(t, log) {
		verbs = append(verbs, strings.Join(c[1:3], " "))
	}
	want := []string{"pr list", "pr edit", "pr edit", "label create", "pr edit"}
	if !reflect.DeepEqual(verbs, want) {
		t.Errorf("calls: %v", verbs)
	}
}

func TestParseHelpers(t *testing.T) {
	if OwnerFromURL("https://github.com/Acme/x/pull/1") != "Acme" || OwnerFromURL("git@github.com:o/r.git") != "o" || OwnerFromURL("x") != "" {
		t.Error("OwnerFromURL")
	}
	if p, ok := ParsePR("https://github.com/o/r/pull/7/files"); !ok || p.Slug() != "o/r" || p.Number != "7" {
		t.Error("ParsePR")
	}
	if RepoFromPR("https://github.com/o/r/pull/7") != "o/r" || RepoFromPR("https://github.com/o/r/issues/7") != "" {
		t.Error("RepoFromPR")
	}
}
