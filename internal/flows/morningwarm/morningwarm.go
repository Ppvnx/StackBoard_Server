// Package morningwarm is lib/morning_warm.ts and /api/v2/morning-warm/routines: claude.ai cloud
// routines (the Claude Code trigger API, a pinned beta) that warm the usage window on a schedule,
// firing with the machine asleep. StackBoard stores only the trigger ids
// (settings.morning_warm.trigger_ids); every verb answers the freshly fetched collection; a per-id
// fetch failure becomes that row's `error`; DELETE disconnects even when the remote delete fails.
package morningwarm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

const (
	triggersBeta = "oauth-2025-04-20,ccr-triggers-2026-01-30"
	envBeta      = "oauth-2025-04-20,ccr-byoc-2025-07-29"
	warmModel    = "claude-opus-4-8"
	warmPrompt   = "Reply with just: ok"
)

var warmTimes = []string{"07:00", "12:05"}

// Service talks to the trigger API.
type Service struct {
	Settings func() settings.Settings
	// Patch is updateSettings over a partial document.
	Patch func(patch json.RawMessage) error
	// Credentials is the local Claude Code login (agent-driver's claude_oauth): the OAuth token from
	// the OS keychain and the org uuid. "" for either = no login.
	Credentials func(ctx context.Context) (token, orgUUID string)
	// BaseURL overrides https://api.anthropic.com (tests).
	BaseURL string
	Client  *http.Client
}

// Routine is one warm routine (warmRoutineSchema).
type Routine struct {
	TriggerID    string  `json:"trigger_id"`
	Name         string  `json:"name"`
	Enabled      bool    `json:"enabled"`
	Time         *string `json:"time"`
	WeekdaysOnly bool    `json:"weekdays_only"`
	Cron         string  `json:"cron"`
	Prompt       string  `json:"prompt"`
	NextRunAt    *string `json:"next_run_at"`
	URL          string  `json:"url"`
	Error        string  `json:"error,omitempty"`
}

type trigger map[string]any

func (t trigger) str(k string) string { s, _ := t[k].(string); return s }

// message is job_config.ccr.events[0].data.message, or nil.
func (t trigger) message() map[string]any {
	jc, _ := t["job_config"].(map[string]any)
	ccr, _ := jc["ccr"].(map[string]any)
	events, _ := ccr["events"].([]any)
	if len(events) == 0 {
		return nil
	}
	ev, _ := events[0].(map[string]any)
	data, _ := ev["data"].(map[string]any)
	m, _ := data["message"].(map[string]any)
	return m
}

func (s *Service) base() string {
	if s.BaseURL != "" {
		return s.BaseURL
	}
	return "https://api.anthropic.com"
}

func (s *Service) do(ctx context.Context, method, path, beta string, body any) ([]byte, int, error) {
	token, org := "", ""
	if s.Credentials != nil {
		token, org = s.Credentials(ctx)
	}
	if token == "" || org == "" {
		return nil, 0, errors.New("No Claude Code login found — run `claude` and /login, then retry.")
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, method, s.base()+path, rd)
	req.Header.Set("authorization", "Bearer "+token)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", beta)
	req.Header.Set("x-organization-uuid", org)
	req.Header.Set("content-type", "application/json")
	c := s.Client
	if c == nil {
		c = http.DefaultClient
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return b, res.StatusCode, nil
}

func clip(b []byte) string {
	s := string(b)
	if r := []rune(s); len(r) > 200 {
		return string(r[:200])
	}
	return s
}

func (s *Service) triggerFetch(ctx context.Context, method, path string, body any) (trigger, error) {
	b, status, err := s.do(ctx, method, path, triggersBeta, body)
	if err != nil {
		return nil, err
	}
	if status == 401 {
		return nil, errors.New("Claude login expired — open any claude session to refresh, then retry.")
	}
	if status/100 != 2 {
		return nil, fmt.Errorf("trigger API %d: %s", status, clip(b))
	}
	var t trigger
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, err
	}
	if inner, ok := t["trigger"].(map[string]any); ok {
		return trigger(inner), nil
	}
	return t, nil
}

func triggerPath(id string) string { return "/v1/code/triggers/" + url.PathEscape(id) }

var hhmm = regexp.MustCompile(`^([01]?\d|2[0-3]):([0-5]\d)$`)

// cronFromLocal is a local HH:MM as a UTC 5-field cron, using TODAY's offset.
func cronFromLocal(t string, weekdaysOnly bool) (string, error) {
	m := hhmm.FindStringSubmatch(t)
	if m == nil {
		return "", fmt.Errorf("invalid time %q — expected HH:MM", t)
	}
	h, _ := strconv.Atoi(m[1])
	mi, _ := strconv.Atoi(m[2])
	now := time.Now()
	u := time.Date(now.Year(), now.Month(), now.Day(), h, mi, 0, 0, time.Local).UTC()
	dow := "*"
	if weekdaysOnly {
		dow = "1-5"
	}
	return fmt.Sprintf("%d %d * * %s", u.Minute(), u.Hour(), dow), nil
}

var simpleCron = regexp.MustCompile(`^(\d{1,2})\s+(\d{1,2})\s+\*\s+\*\s+(\*|1-5)$`)

// localFromCron is the inverse for a simple daily cron; ok false for anything fancier.
func localFromCron(expr string) (t string, weekdaysOnly, ok bool) {
	m := simpleCron.FindStringSubmatch(strings.TrimSpace(expr))
	if m == nil {
		return "", false, false
	}
	mi, _ := strconv.Atoi(m[1])
	h, _ := strconv.Atoi(m[2])
	now := time.Now().UTC()
	l := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).
		Add(time.Duration(h)*time.Hour + time.Duration(mi)*time.Minute).Local()
	return fmt.Sprintf("%02d:%02d", l.Hour(), l.Minute()), m[3] == "1-5", true
}

func toRoutine(t trigger) Routine {
	id := t.str("id")
	r := Routine{TriggerID: id, Name: t.str("name"), Cron: t.str("cron_expression"), URL: "https://claude.ai/code/routines/" + id}
	r.Enabled, _ = t["enabled"].(bool)
	if r.Cron != "" {
		if lt, wd, ok := localFromCron(r.Cron); ok {
			r.Time, r.WeekdaysOnly = &lt, wd
		}
	}
	if m := t.message(); m != nil {
		r.Prompt, _ = m["content"].(string)
	}
	if n := t.str("next_run_at"); n != "" {
		r.NextRunAt = &n
	}
	return r
}

// IDs are the connected trigger ids, trimmed, blanks dropped.
func (s *Service) IDs() []string {
	var out []string
	if arr, ok := s.Settings().Lookup("morning_warm", "trigger_ids").([]any); ok {
		for _, x := range arr {
			if id, ok := x.(string); ok && strings.TrimSpace(id) != "" {
				out = append(out, strings.TrimSpace(id))
			}
		}
	}
	return out
}

func (s *Service) rawIDs() []any {
	arr, _ := s.Settings().Lookup("morning_warm", "trigger_ids").([]any)
	if arr == nil {
		arr = []any{}
	}
	return arr
}

func (s *Service) setIDs(ids []string) error {
	b, _ := json.Marshal(map[string]any{"morning_warm": map[string]any{"trigger_ids": ids}})
	return s.Patch(b)
}

// Routines is getWarmRoutines: one live fetch per stored id; a failure becomes that row's error.
func (s *Service) Routines(ctx context.Context) []Routine {
	ids := s.IDs()
	out := make([]Routine, len(ids))
	done := make(chan struct{}, len(ids))
	for i, id := range ids {
		go func() {
			defer func() { done <- struct{}{} }()
			t, err := s.triggerFetch(ctx, http.MethodGet, triggerPath(id), nil)
			if err != nil {
				out[i] = Routine{TriggerID: id, URL: "https://claude.ai/code/routines/" + id, Error: err.Error()}
				return
			}
			out[i] = toRoutine(t)
		}()
	}
	for range ids {
		<-done
	}
	return out
}

// Update is updateWarmRoutine.
func (s *Service) Update(ctx context.Context, id string, enabled *bool, at *string, weekdays *bool, prompt *string) (Routine, error) {
	path := triggerPath(id)
	cur, err := s.triggerFetch(ctx, http.MethodGet, path, nil)
	if err != nil {
		return Routine{}, err
	}
	body := map[string]any{}
	if enabled != nil {
		body["enabled"] = *enabled
	}
	if at != nil || weekdays != nil {
		lt, wd, _ := localFromCron(cur.str("cron_expression"))
		t := lt
		if at != nil {
			t = *at
		}
		if t == "" {
			return Routine{}, errors.New("time is required (current schedule is not a daily time)")
		}
		w := true
		if weekdays != nil {
			w = *weekdays
		} else if lt != "" {
			w = wd
		}
		c, err := cronFromLocal(t, w)
		if err != nil {
			return Routine{}, err
		}
		body["cron_expression"] = c
	}
	if prompt != nil {
		m := cur.message()
		if m == nil {
			return Routine{}, errors.New("routine has no kickoff message to edit")
		}
		m["content"] = *prompt
		body["job_config"] = cur["job_config"]
	}
	if len(body) == 0 {
		return toRoutine(cur), nil
	}
	t, err := s.triggerFetch(ctx, http.MethodPost, path, body)
	if err != nil {
		return Routine{}, err
	}
	return toRoutine(t), nil
}

// Add is addWarmRoutine: clone the FIRST connected routine at a new time.
func (s *Service) Add(ctx context.Context, at string, weekdaysOnly bool) error {
	ids := s.IDs()
	if len(ids) == 0 {
		return errors.New("connect a first routine to clone from (create one with /schedule)")
	}
	tpl, err := s.triggerFetch(ctx, http.MethodGet, triggerPath(ids[0]), nil)
	if err != nil {
		return err
	}
	c, err := cronFromLocal(at, weekdaysOnly)
	if err != nil {
		return err
	}
	name := tpl.str("name")
	if name == "" {
		name = "Morning Warm"
	}
	created, err := s.triggerFetch(ctx, http.MethodPost, "/v1/code/triggers",
		map[string]any{"name": name, "cron_expression": c, "enabled": true, "job_config": tpl["job_config"]})
	if err != nil {
		return err
	}
	return s.setIDs(append(ids, created.str("id")))
}

func uuid() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// Bootstrap is bootstrapMorningWarm: two weekday routines (07:00, 12:05 local) on the first active
// cloud environment.
func (s *Service) Bootstrap(ctx context.Context) error {
	if len(s.IDs()) > 0 {
		return errors.New("Morning Warm is already set up — edit or remove the routines below.")
	}
	b, status, err := s.do(ctx, http.MethodGet, "/v1/environment_providers", envBeta, nil)
	if err != nil {
		return err
	}
	if status/100 != 2 {
		return fmt.Errorf("environments API %d: %s", status, clip(b))
	}
	var envs struct {
		Environments []struct {
			EnvironmentID string `json:"environment_id"`
			State         string `json:"state"`
		} `json:"environments"`
	}
	_ = json.Unmarshal(b, &envs)
	envID := ""
	for _, e := range envs.Environments {
		if e.State == "active" {
			envID = e.EnvironmentID
			break
		}
	}
	if envID == "" && len(envs.Environments) > 0 {
		envID = envs.Environments[0].EnvironmentID
	}
	if envID == "" {
		return errors.New("No cloud environment found — open https://claude.ai/code once to provision one, then retry.")
	}
	var ids []string
	for _, t := range warmTimes {
		c, _ := cronFromLocal(t, true)
		created, err := s.triggerFetch(ctx, http.MethodPost, "/v1/code/triggers", map[string]any{
			"name": "Morning Warm", "cron_expression": c, "enabled": true,
			"job_config": map[string]any{"ccr": map[string]any{
				"environment_id": envID, "session_context": map[string]any{"model": warmModel},
				"events": []any{map[string]any{"data": map[string]any{
					"uuid": uuid(), "session_id": "", "type": "user", "parent_tool_use_id": nil,
					"message": map[string]any{"content": warmPrompt, "role": "user"},
				}}},
			}},
		})
		if err != nil {
			return err
		}
		ids = append(ids, created.str("id"))
	}
	return s.setIDs(ids)
}

// Connect is connectWarmRoutine.
func (s *Service) Connect(ctx context.Context, id string) error {
	if _, err := s.triggerFetch(ctx, http.MethodGet, triggerPath(id), nil); err != nil {
		return err
	}
	ids := s.IDs()
	for _, x := range ids {
		if x == id {
			return nil
		}
	}
	return s.setIDs(append(ids, id))
}

// Remove is removeWarmRoutine: the remote delete is best-effort, the local disconnect always.
func (s *Service) Remove(ctx context.Context, id string) error {
	_, _ = s.triggerFetch(ctx, http.MethodDelete, triggerPath(id), nil)
	kept := []string{}
	for _, x := range s.IDs() {
		if x != id {
			kept = append(kept, x)
		}
	}
	return s.setIDs(kept)
}

// internal wraps an upstream failure as the v2 internal error carrying its message.
type internal struct{ error }

// Routes serves /api/v2/morning-warm/routines. A nil Patch leaves the writes unregistered.
func Routes(mux *http.ServeMux, s *Service) {
	all := func(r *http.Request) (any, error) {
		return map[string]any{"items": s.Routines(r.Context()), "trigger_ids": s.rawIDs()}, nil
	}
	mux.HandleFunc("GET /api/v2/morning-warm/routines", api.Handle(all))
	mux.HandleFunc("GET /api/v2/morning-warm/routines/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathSlug(r, "id", "routine id")
		if err != nil {
			return nil, err
		}
		for _, x := range s.Routines(r.Context()) {
			if x.TriggerID == id {
				return x, nil
			}
		}
		q, _ := json.Marshal(id)
		return nil, &api.Error{Code: api.CodeNotFound, Message: "routine " + string(q) + " not found"}
	}))
	if s.Patch == nil {
		return
	}
	mux.HandleFunc("POST /api/v2/morning-warm/routines", api.Handle(func(r *http.Request) (any, error) {
		var b struct {
			Action       string `json:"action"`
			Time         string `json:"time"`
			WeekdaysOnly *bool  `json:"weekdays_only"`
			TriggerID    string `json:"trigger_id"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		var err error
		switch b.Action {
		case "bootstrap":
			err = s.Bootstrap(r.Context())
		case "add":
			wd := b.WeekdaysOnly == nil || *b.WeekdaysOnly
			err = s.Add(r.Context(), b.Time, wd)
		default:
			err = s.Connect(r.Context(), b.TriggerID)
		}
		if err != nil {
			return nil, internal{err}
		}
		return all(r)
	}))
	mux.HandleFunc("PATCH /api/v2/morning-warm/routines/{id}", api.Handle(func(r *http.Request) (any, error) {
		var b struct {
			Enabled      *bool   `json:"enabled"`
			Time         *string `json:"time"`
			WeekdaysOnly *bool   `json:"weekdays_only"`
			Prompt       *string `json:"prompt"`
		}
		if err := api.ReadJSON(r, &b); err != nil {
			return nil, err
		}
		id, err := api.PathSlug(r, "id", "routine id")
		if err != nil {
			return nil, internal{err}
		}
		out, err := s.Update(r.Context(), id, b.Enabled, b.Time, b.WeekdaysOnly, b.Prompt)
		if err != nil {
			return nil, internal{err}
		}
		return out, nil
	}))
	mux.HandleFunc("DELETE /api/v2/morning-warm/routines/{id}", api.Handle(func(r *http.Request) (any, error) {
		id, err := api.PathSlug(r, "id", "routine id")
		if err != nil {
			return nil, internal{err}
		}
		if err := s.Remove(r.Context(), id); err != nil {
			return nil, internal{err}
		}
		return map[string]bool{"deleted": true}, nil
	}))
}
