package github

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestPRMetaAndVerdict(t *testing.T) {
	setAccountsForTest(&accountCache{at: time.Now(), byOwner: map[string]account{"acme": {token: "tok-acme"}}, logins: []string{"Me"}})
	t.Cleanup(func() { setAccountsForTest(nil) })
	log := fakeGH(t, `case "$3 $5" in
  *pull/1\ author,title) echo '{"author":{"login":" me "},"title":" Fix it "}' ;;
  *pull/2\ author,title) echo '{"author":{"login":"them"},"title":""}' ;;
  *pull/1\ state,reviews) echo '{"state":"OPEN","reviews":[{"author":{"login":"Me"},"state":"APPROVED"},{"author":{"login":"x"},"state":"COMMENTED"},{"author":null,"state":"CHANGES_REQUESTED"}]}' ;;
  *) exit 1 ;;
esac`)
	ctx := context.Background()
	mine, title, author := PRMeta(ctx, "https://github.com/acme/app/pull/1")
	if !mine || title == nil || *title != "Fix it" || author == nil || *author != "me" {
		t.Fatalf("own PR: %v %v %v", mine, title, author)
	}
	if mine, title, author = PRMeta(ctx, "https://github.com/acme/app/pull/2"); mine || title != nil || *author != "them" {
		t.Fatalf("someone else's: %v %v %v", mine, title, author)
	}
	if mine, title, author = PRMeta(ctx, "https://github.com/acme/app/pull/3"); mine || title != nil || author != nil {
		t.Fatal("unknown keeps the item")
	}
	state, approvers, ok := PRVerdict(ctx, "https://github.com/acme/app/pull/1")
	if !ok || state != "OPEN" || !slices.Equal(approvers, []string{"me", ""}) {
		t.Fatalf("verdict: %v %q %v", ok, state, approvers)
	}
	if _, _, ok := PRVerdict(ctx, "https://github.com/acme/app/pull/3"); ok {
		t.Fatal("no answer is not a verdict")
	}
	if c := calls(t, log); len(c) != 5 || c[0][0] != "GH_TOKEN=tok-acme" {
		t.Fatalf("owner-matched token on every call: %v", c)
	}
}
