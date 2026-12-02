package tasks

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// CardBlocker is fileBlockerBody, parsed (trimmed; the contract already enforced its refines).
type CardBlocker struct {
	Type     string  `json:"type"`
	Label    string  `json:"label"`
	PRURL    *string `json:"pr_url"`
	Probe    *string `json:"probe"`
	Question *string `json:"question"`
}

var blockerTypes = map[string]bool{"external_pr": true, "external_condition": true, "decision": true}

// childBlockers is getChildMeta(card)?.blockers: ok=false when the task is not a cascade child card.
// Index i counts every parsed blocker, cleared ones included.
func childBlockers(orchestrator *string) (n int, ok bool) {
	if orchestrator == nil || *orchestrator == "" {
		return 0, false
	}
	var o struct {
		Kind     string            `json:"kind"`
		Blockers []json.RawMessage `json:"blockers"`
	}
	if json.Unmarshal([]byte(*orchestrator), &o) != nil || o.Kind != "child" {
		return 0, false
	}
	for _, raw := range o.Blockers {
		var b struct {
			Type  any `json:"type"`
			Label any `json:"label"`
		}
		if json.Unmarshal(raw, &b) != nil {
			continue
		}
		t, _ := b.Type.(string)
		if _, isStr := b.Label.(string); blockerTypes[t] && isStr {
			n++
		}
	}
	return n, true
}

func registerCards(mux *http.ServeMux, s *Service) {
	if s.Hooks.FileCardBlocker == nil || s.Hooks.ClearCardBlocker == nil {
		return
	}
	card := func(r *http.Request) (*Task, int, error) {
		raw := r.PathValue("id")
		id, ok := jsInt(raw)
		if !ok {
			return nil, 0, api.Invalid(fmt.Sprintf("card id must be an integer, got %q", raw), nil)
		}
		t, err := s.Get(r.Context(), id)
		if err != nil {
			return nil, 0, err
		}
		var n int
		if t != nil {
			n, ok = childBlockers(t.Orchestrator)
		}
		if t == nil || !ok {
			return nil, 0, api.Conflict(fmt.Sprintf("task %d is not a cascade card", id))
		}
		return t, n, nil
	}
	mux.HandleFunc("POST /api/v2/cards/{id}/blockers", api.Handle(func(r *http.Request) (any, error) {
		var b CardBlocker
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		t, _, err := card(r)
		if err != nil {
			return nil, err
		}
		b.Label = jsTrim(b.Label)
		for _, p := range []**string{&b.PRURL, &b.Probe, &b.Question} {
			if *p != nil {
				v := jsTrim(**p)
				*p = &v
			}
		}
		msg, err := s.Hooks.FileCardBlocker(r.Context(), t.ID, b)
		return map[string]string{"message": msg}, err
	}))
	mux.HandleFunc("PATCH /api/v2/cards/{id}/blockers/{index}", api.Handle(func(r *http.Request) (any, error) {
		var b struct {
			Answer *string `json:"answer"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		if raw := r.PathValue("id"); func() bool { _, ok := jsInt(raw); return !ok }() {
			return nil, api.Invalid(fmt.Sprintf("card id must be an integer, got %q", raw), nil)
		}
		rawIdx := r.PathValue("index")
		idx, ok := jsInt(rawIdx)
		if !ok || idx < 0 {
			return nil, api.Invalid(fmt.Sprintf("blocker index must be a non-negative integer, got %q", rawIdx), nil)
		}
		t, n, err := card(r)
		if err != nil {
			return nil, err
		}
		if idx >= int64(n) {
			return nil, api.NotFound(fmt.Sprintf("blocker %d on card %d", idx, t.ID))
		}
		if b.Answer != nil {
			v := jsTrim(*b.Answer)
			b.Answer = &v
		}
		cleared, err := s.Hooks.ClearCardBlocker(r.Context(), t.ID, int(idx), b.Answer)
		if err != nil {
			return nil, err
		}
		if !cleared {
			return nil, api.Conflict(fmt.Sprintf("blocker %d on card %d is already cleared", idx, t.ID))
		}
		return map[string]string{"message": "blocker cleared"}, nil
	}))
}
