package triage

import (
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
)

// A reply with no repo is filed and never started, so its Accept move must make BBot name one.
func TestAcceptMoveAsksForARepoWhenTheRowHasNone(t *testing.T) {
	body := func(it *actionitems.Item) map[string]any {
		for _, a := range Actions(row("action_item", 7, "item_reply", 100), it) {
			if a.Command[len(a.Command)-2] == "/api/v2/action-items/7/accept" {
				return a.Command[len(a.Command)-1].(map[string]any)
			}
		}
		t.Fatal("no Accept move")
		return nil
	}
	repo := int64(3)
	if b := body(&actionitems.Item{Kind: "reply"}); b["repo_id"] == nil {
		t.Errorf("reply, no repo: %v, want a repo_id to fill", b)
	}
	if b := body(&actionitems.Item{Kind: "reply", RepoID: &repo}); len(b) != 0 {
		t.Errorf("reply with a repo guess: %v, want {}", b)
	}
	if b := body(&actionitems.Item{Kind: "review_pr"}); len(b) != 0 {
		t.Errorf("review_pr: %v, want {} (the reviewer needs no repo)", b)
	}
}
