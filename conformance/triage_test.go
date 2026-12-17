//go:build conformance

package conformance_test

// BBot Triage end to end, on a real host: BBot has only the KINDS of row the user handed it; a
// proposal over one waits for the user while supervised — an approval RUNS its command (this binary's
// own CLI, against this host), a rejection runs nothing — and, unsupervised, runs the moment it is made.

import (
	"fmt"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestTriage(t *testing.T) {
	state := func() V { return Get(t, "/api/v2/triage") }
	ref := func(id int64) string { return fmt.Sprintf("action_item:%d", id) }
	isRef := func(id int64) func(V) bool { return func(r V) bool { return r.Get("ref").Is(ref(id)) } }
	itemStatus := func(id int64) string {
		return Get(t, "/api/v2/action-items").Get("items").Find(func(r V) bool { return r.Get("id").Is(id) }).Get("status").Str()
	}
	dismiss := func(id int64) J {
		return J{"ref": ref(id), "summary": "Dismiss it", "reason": "a harness row",
			"commands": []any{[]any{"api", "POST", fmt.Sprintf("/api/v2/action-items/%d/dismiss", id)}}}
	}

	t.Run("supervised: a proposal waits, an approval runs it, a rejection does not", func(t *testing.T) {
		s := state()
		True(t, s.Get("supervised").Bool(), "supervised until the user says otherwise")
		True(t, !s.Get("enabled").Bool(), "off until the user hands it a kind of row")
		kind := func(s V, id string) V { return s.Get("kinds").Find(func(k V) bool { return k.Get("id").Is(id) }) }
		True(t, !kind(s, "item_other").Get("bbot").Bool() && kind(s, "needs_lgtm").Get("reason").Str() != "",
			"every kind of row is listed, and the user has them all")

		yes, _ := SeedActionItem(t, "other")
		no, _ := SeedActionItem(t, "other")
		True(t, !state().Get("untriaged").Some(isRef(yes)), "a kind the user kept is not BBot's to triage")
		Eq(t, Do(t, "POST", "/api/v2/triage", dismiss(yes)).Status, 400, "nor to propose over")
		Eq(t, Do(t, "PATCH", "/api/v2/triage", J{"kinds": J{"no_such_kind": true}}).Status, 400)

		s = API(t, "PATCH", "/api/v2/triage", J{"kinds": J{"item_other": true}})
		True(t, s.Get("enabled").Bool() && kind(s, "item_other").Get("bbot").Bool() && !kind(s, "item_reply").Get("bbot").Bool(),
			"handing over one kind switches Triage on, for that kind")
		True(t, state().Get("untriaged").Some(isRef(yes)), "a pending row nobody has spoken on is untriaged")

		detail := Get(t, "/api/v2/triage/rows/"+ref(yes))
		True(t, detail.Get("actions").Len() > 0, "the row's usual moves are spelled out")

		p := API(t, "POST", "/api/v2/triage", dismiss(yes))
		Eq(t, p.Get("status"), "proposed")
		Eq(t, itemStatus(yes), "pending", "nothing ran")
		True(t, !state().Get("untriaged").Some(isRef(yes)), "spoken on ⇒ triaged")

		done := API(t, "POST", fmt.Sprintf("/api/v2/triage/%d/approve", p.Get("id").Int()), nil)
		Eq(t, done.Get("status"), "approved", done.Get("result").Str())
		Eq(t, itemStatus(yes), "dismissed", "the approved command ran against this host")

		p = API(t, "POST", "/api/v2/triage", dismiss(no))
		rejected := API(t, "POST", fmt.Sprintf("/api/v2/triage/%d/reject", p.Get("id").Int()), J{"note": "keep these"})
		Eq(t, rejected.Get("status"), "rejected")
		Eq(t, rejected.Get("result"), "keep these")
		Eq(t, itemStatus(no), "pending")
		Eq(t, Do(t, "POST", fmt.Sprintf("/api/v2/triage/%d/approve", p.Get("id").Int()), nil).Status, 409)
	})

	t.Run("the streak limit is the user's, 1 to 10", func(t *testing.T) {
		Eq(t, state().Get("max_streak"), 3, "three in a row until the user says otherwise")
		Eq(t, API(t, "PATCH", "/api/v2/triage", J{"max_streak": 5}).Get("max_streak"), 5)
		t.Cleanup(func() { API(t, "PATCH", "/api/v2/triage", J{"max_streak": 3}) })
		Eq(t, Do(t, "PATCH", "/api/v2/triage", J{"max_streak": 0}).Status, 400)
	})

	t.Run("a proposal cannot approve itself, and names a row that is on the queue", func(t *testing.T) {
		id, _ := SeedActionItem(t, "other")
		Eq(t, Do(t, "POST", "/api/v2/triage", J{"ref": ref(id), "summary": "x",
			"commands": []any{[]any{"api", "POST", "/api/v2/triage/1/approve"}}}).Status, 400)
		Eq(t, Do(t, "POST", "/api/v2/triage", J{"ref": "action_item:999999", "summary": "x"}).Status, 400)
	})

	t.Run("unsupervised: a proposal runs as it is made", func(t *testing.T) {
		API(t, "PATCH", "/api/v2/triage", J{"supervised": false})
		t.Cleanup(func() { API(t, "PATCH", "/api/v2/triage", J{"supervised": true}) })
		id, _ := SeedActionItem(t, "other")
		p := API(t, "POST", "/api/v2/triage", dismiss(id))
		Eq(t, p.Get("status"), "auto", p.Get("result").Str())
		Eq(t, itemStatus(id), "dismissed")
		True(t, state().Get("stats", "auto").Int() >= 1)
	})
}
