package priority

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

var spaces = regexp.MustCompile(`\s+`)

// renderCandidate is one line of the list the groomer is handed (the ask clipped to 400; it never
// ships on the wire).
func renderCandidate(c Candidate, now int64) string {
	age := now - c.Since
	if age < 0 {
		age = 0
	}
	waited := fmt.Sprintf("%dh", age/3600)
	if days := age / 86400; days >= 1 {
		waited = fmt.Sprintf("%dd", days)
	}
	lines := []string{c.ref() + " | " + c.Title, "  signal: " + c.Reason}
	if ask := sliceUTF16(strings.TrimSpace(spaces.ReplaceAllString(c.Detail, " ")), 400); ask != "" {
		lines = append(lines, "  ask: "+ask)
	}
	lines = append(lines, "  waiting: "+waited)
	if c.Unread != 0 {
		lines = append(lines, fmt.Sprintf("  unread notifications: %d", c.Unread))
	}
	if c.PRURL != nil && *c.PRURL != "" {
		lines = append(lines, "  pr: "+*c.PRURL)
	}
	return strings.Join(lines, "\n")
}

func sliceUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}

type ordered struct{ ref, why string }

// parseOrder is what the groomer answered: known refs only, deduped, in order — a model that
// invents a row cannot put it on the list.
func parseOrder(text string, known map[string]bool) []ordered {
	start, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return nil
	}
	var parsed struct {
		Order []map[string]any `json:"order"`
	}
	if json.Unmarshal([]byte(text[start:end+1]), &parsed) != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []ordered
	for _, row := range parsed.Order {
		ref, _ := row["ref"].(string)
		ref = strings.TrimSpace(ref)
		if !known[ref] || seen[ref] {
			continue
		}
		seen[ref] = true
		why, _ := row["why"].(string)
		out = append(out, ordered{ref, strings.TrimSpace(why)})
	}
	return out
}

// plateOf is what the groomer's decision depends on — refs, sentences, scores, unread; never ages.
func plateOf(rows []Candidate) string {
	plate := make([][]any, len(rows))
	for i, c := range rows {
		plate[i] = []any{c.ref(), c.Reason, c.Score, c.Unread}
	}
	b, _ := json.Marshal(plate)
	return string(b)
}

// Groom is one builtin:groom pass. It calls the model only when the PLATE changed; a disabled
// groomer clears the ranking (the static floor), fewer than two candidates clear it, and no or an
// unusable answer KEEPS the last ranking (the plate stays dirty, so the next tick retries).
func (s *Service) Groom(ctx context.Context, logf func(string)) error {
	enabled := false
	if s.Settings != nil {
		for _, a := range agentsOf(s) {
			if a.ID == "groomer" {
				enabled = a.Enabled
			}
		}
	}
	if !enabled {
		res, err := s.DB.ExecContext(ctx, `DELETE FROM priority_rank`)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			s.bus().Emit(bus.PriorityChanged, bus.PriorityChangedPayload{Ranked: 0})
		}
		s.setPlate("")
		logf("groomer: disabled")
		return nil
	}
	rows, err := s.Candidates(ctx)
	if err != nil {
		return err
	}
	plate := plateOf(rows)
	if s.plate() == plate {
		logf(fmt.Sprintf("groomer: plate unchanged (%d candidates), skipped", len(rows)))
		return nil
	}
	if len(rows) < 2 {
		if _, err := s.DB.ExecContext(ctx, `DELETE FROM priority_rank`); err != nil {
			return err
		}
		s.setPlate(plate)
		logf(fmt.Sprintf("groomer: %d candidate(s), nothing to rank", len(rows)))
		return nil
	}
	now := time.Now().Unix()
	lines := make([]string, len(rows))
	known := map[string]bool{}
	for i, c := range rows {
		lines[i] = renderCandidate(c, now)
		known[c.ref()] = true
	}
	text := ""
	if s.Deps.RunGroomer != nil {
		text = s.Deps.RunGroomer(ctx, strings.Join(lines, "\n\n"), len(rows))
	}
	if text == "" {
		logf("groomer: no answer — keeping the last ranking")
		return nil
	}
	order := parseOrder(text, known)
	if len(order) == 0 {
		logf("groomer: no usable order in the reply — keeping the last ranking")
		return nil
	}
	if err := db.WithTx(ctx, s.DB, func(q db.Querier) error {
		if _, err := q.ExecContext(ctx, `DELETE FROM priority_rank`); err != nil {
			return err
		}
		for i, o := range order {
			if _, err := q.ExecContext(ctx, `INSERT INTO priority_rank (ref, rank, reason, ranked_at) VALUES (?, ?, ?, ?)`, o.ref, i+1, o.why, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	s.setPlate(plate)
	s.bus().Emit(bus.PriorityChanged, bus.PriorityChangedPayload{Ranked: int64(len(order))})
	logf(fmt.Sprintf("groomer: ranked %d of %d", len(order), len(rows)))
	return nil
}

func (s *Service) plate() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPlate
}

func (s *Service) setPlate(p string) {
	s.mu.Lock()
	s.lastPlate = p
	s.mu.Unlock()
}

// rowWire is one queue row on the wire (ms timestamps; grouped defaults to 1; no detail).
type rowWire struct {
	Kind        string  `json:"kind"`
	Extension   *string `json:"extension"`
	RefID       int64   `json:"ref_id"`
	Title       string  `json:"title"`
	Reason      string  `json:"reason"`
	Signal      string  `json:"signal"`
	Action      *string `json:"action,omitempty"`
	GroomerNote *string `json:"groomer_note"`
	Score       float64 `json:"score"`
	TaskID      *int64  `json:"task_id"`
	PRURL       *string `json:"pr_url"`
	Unread      int64   `json:"unread"`
	Grouped     int64   `json:"grouped"`
	Since       int64   `json:"since"`
	Rank        *int64  `json:"rank"`
	RankedAt    *int64  `json:"ranked_at"`
	Deferred    bool    `json:"deferred"`
	Urgent      bool    `json:"urgent,omitempty"`  // a tag; absent when false
	Claimed     bool    `json:"claimed,omitempty"` // a BBot Chat has its card: BBot's row, not the badge's
}

func (s *Service) answer(r *http.Request) (any, error) {
	rows, err := s.List(r.Context())
	if err != nil {
		return nil, err
	}
	items := make([]rowWire, len(rows))
	for i, x := range rows {
		g := x.Grouped
		if g == 0 {
			g = 1
		}
		items[i] = rowWire{x.Kind, x.Extension, x.RefID, x.Title, x.Reason, x.Signal, x.Action, x.GroomerNote, x.Score,
			x.TaskID, x.PRURL, x.Unread, g, api.Ms(x.Since), x.Rank, api.MsOrNull(x.RankedAt), x.Deferred, x.Urgent, x.Claimed}
	}
	return map[string]any{"items": items, "rules": s.Rules(), "recent": s.NoteProcessed(r.Context(), rows)}, nil
}

// Routes serves GET /api/v2/priority (never calls a model; it WRITES priority_seen) and POST
// /api/v2/priority/defer. The defer body carries no extension, so an extension row's deferral is
// stored as `extension:<id>` — a silent no-op, kept as the TypeScript host has it (the body schema
// refuses the extra key).
func Routes(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("GET /api/v2/priority", api.Handle(s.answer))
	mux.HandleFunc("POST /api/v2/priority/defer", api.Handle(func(r *http.Request) (any, error) {
		var b struct {
			Kind         string `json:"kind"`
			RefID        int64  `json:"ref_id"`
			Deferred     bool   `json:"deferred"`
			DismissHours int64  `json:"dismiss_hours"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		if err := s.Defer(r.Context(), b.Kind, b.RefID, b.Deferred, b.DismissHours); err != nil {
			return nil, err
		}
		return s.answer(r)
	}))
}

func agentsOf(s *Service) []agents.Agent {
	as, err := agents.ParseSettings(settings.Stringify(s.Settings().Doc(), ""))
	if err != nil {
		return nil
	}
	return agents.ResolveAgents(as)
}
