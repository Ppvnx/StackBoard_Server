// Package alerts is Monitoring › Alerts (lib/alerts.ts): what is firing right now on every enabled
// alert source — the bundled Grafana and every installed extension's host.alerts — read LIVE on each
// GET. Each source is bounded at 15 s and fails on its own (a sources[].error, never a failed
// response). The only thing stored is what the reads saw: one alert_episode per firing episode, so
// EVERY READ IS A WRITE. builtin:alerts-watch files ONE `task` action item + ONE notification per episode.
package alerts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/grafana"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

const (
	sourceTimeout = 15 * time.Second
	historyDays   = 30
)

// Alert is alertSchema; field order is the stored episode JSON's.
type Alert struct {
	Source      string        `json:"source"`
	ID          string        `json:"id"`
	Title       string        `json:"title"`
	Severity    *string       `json:"severity"`
	Summary     string        `json:"summary"`
	Labels      *settings.Obj `json:"labels"`
	Annotations *settings.Obj `json:"annotations"`
	StartedAt   *int64        `json:"started_at"`
	URL         *string       `json:"url"`
	Brief       string        `json:"brief"`
}

// Source is one alert source. List answers raw rows (any JSON values), coerced here.
type Source struct {
	ID, Name string
	List     func(ctx context.Context) (any, error)
}

// SourceState is alertSourceSchema.
type SourceState struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Error *string `json:"error"`
}

// Ended is alertEndedSchema.
type Ended struct {
	Alert   Alert `json:"alert"`
	EndedAt int64 `json:"ended_at"`
}

// List is alertsSchema.
type List struct {
	Items   []Alert       `json:"items"`
	Sources []SourceState `json:"sources"`
	History []Ended       `json:"history"`
}

// Service reads the sources and keeps the episode table.
type Service struct {
	DB       *sql.DB
	Settings func() settings.Settings
	Grafana  *grafana.Client
	Items    *actionitems.Service
	// ExtensionSources are the live installed extensions' host.alerts (the extension registry); nil = none.
	ExtensionSources func() []Source
	Now              func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Brief is alertBrief: every fact as plain lines — the one wording of an alert.
func Brief(a Alert, sourceName string) string {
	head := a.Title
	if a.Severity != nil {
		head = "[" + *a.Severity + "] " + head
	}
	if a.Summary != "" {
		head += " — " + a.Summary
	}
	src := "Source: " + sourceName
	if a.StartedAt != nil {
		src += " · firing since " + time.UnixMilli(*a.StartedAt).UTC().Format("2006-01-02T15:04:05.000Z")
	}
	lines := []string{head, src}
	var labels []string
	for _, k := range keys(a.Labels) {
		if k != "alertname" && k != "severity" {
			v, _ := a.Labels.Get(k).(string)
			labels = append(labels, k+"="+v)
		}
	}
	if len(labels) > 0 {
		lines = append(lines, "Labels: "+strings.Join(labels, ", "))
	}
	for _, k := range keys(a.Annotations) {
		if k != "summary" {
			v, _ := a.Annotations.Get(k).(string)
			lines = append(lines, k+": "+v)
		}
	}
	if a.URL != nil {
		lines = append(lines, "Link: "+*a.URL)
	}
	return strings.Join(lines, "\n")
}

func keys(o *settings.Obj) []string {
	if o == nil {
		return nil
	}
	return o.Keys()
}

func strRecord(v any) *settings.Obj {
	out := settings.NewObj()
	if o, ok := v.(*settings.Obj); ok {
		for _, k := range o.Keys() {
			if s, ok := o.Get(k).(string); ok {
				out.Set(k, s)
			}
		}
	}
	return out
}

func strOrNull(v any) *string {
	if s, ok := v.(string); ok && s != "" {
		return &s
	}
	return nil
}

// jsString is String(n) for a finite number.
func jsString(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// coerce turns whatever a source answered into a row the schema accepts; nil when it has no id.
func coerce(raw any, src Source) *Alert {
	r, _ := raw.(*settings.Obj)
	if r == nil {
		r = settings.NewObj()
	}
	id := ""
	switch v := r.Get("id").(type) {
	case string:
		id = v
	case float64:
		id = jsString(v)
	}
	if id == "" {
		return nil
	}
	a := Alert{Source: src.ID, ID: id, Title: "Alert", Severity: strOrNull(r.Get("severity")),
		Labels: strRecord(r.Get("labels")), Annotations: strRecord(r.Get("annotations")), URL: strOrNull(r.Get("url"))}
	if t := strOrNull(r.Get("title")); t != nil {
		a.Title = *t
	}
	a.Summary, _ = r.Get("summary").(string)
	if f, ok := r.Get("started_at").(float64); ok && !math.IsInf(f, 0) && !math.IsNaN(f) {
		n := int64(math.Floor(f + 0.5)) // Math.round
		a.StartedAt = &n
	}
	a.Brief = Brief(a, src.Name)
	return &a
}

type read struct {
	src   Source
	items []Alert
	err   *string
}

func readSource(ctx context.Context, src Source) read {
	ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	type answer struct {
		v   any
		err error
	}
	ch := make(chan answer, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				ch <- answer{nil, fmt.Errorf("%v", p)}
			}
		}()
		v, err := src.List(ctx)
		ch <- answer{v, err}
	}()
	fail := func(msg string) read { return read{src: src, err: &msg} }
	select {
	case <-ctx.Done():
		return fail(fmt.Sprintf("no answer in %ds", int(sourceTimeout/time.Second)))
	case a := <-ch:
		if a.err != nil {
			return fail(a.err.Error())
		}
		rows, ok := a.v.([]any)
		if !ok {
			return fail("did not answer a list")
		}
		out := read{src: src, items: []Alert{}}
		for _, row := range rows {
			if al := coerce(row, src); al != nil {
				out.items = append(out.items, *al)
			}
		}
		return out
	}
}

// grafanaSource adapts the bundled Grafana client to a Source (rows as the JSON a source answers).
func (s *Service) grafanaSource() Source {
	return Source{ID: "grafana", Name: "Grafana", List: func(ctx context.Context) (any, error) {
		rows, err := s.Grafana.Alerts(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]any, len(rows))
		for i, r := range rows {
			o := settings.NewObj("id", r.ID, "title", r.Title, "summary", r.Summary, "labels", r.Labels, "annotations", r.Annotations)
			if r.Severity != nil {
				o.Set("severity", *r.Severity)
			}
			if r.StartedAt != nil {
				o.Set("started_at", float64(*r.StartedAt))
			}
			if r.URL != nil {
				o.Set("url", *r.URL)
			}
			out[i] = o
		}
		return out, nil
	}}
}

func (s *Service) sources() []Source {
	var out []Source
	if s.Grafana != nil && s.Settings().ExtensionEnabled("grafana") {
		out = append(out, s.grafanaSource())
	}
	if s.ExtensionSources != nil {
		out = append(out, s.ExtensionSources()...)
	}
	return out
}

// recordEpisodes keeps alert_episode in step with one read, in one transaction: every firing alert
// upserted (re-opened if it had ended), every open episode of a source that ANSWERED but no longer
// lists it ended now — a FAILED read ends nothing — and ended episodes older than 30 days dropped.
func (s *Service) recordEpisodes(ctx context.Context, reads []read) error {
	now := s.now().UnixMilli()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range reads {
		if r.err != nil {
			continue
		}
		firing := map[string]bool{}
		for _, a := range r.items {
			started := int64(0)
			if a.StartedAt != nil {
				started = *a.StartedAt
			}
			b, _ := json.Marshal(a)
			if _, err := tx.ExecContext(ctx, `INSERT INTO alert_episode (source, alert_id, started_at, alert) VALUES (?, ?, ?, ?)
     ON CONFLICT (source, alert_id, started_at) DO UPDATE SET alert = excluded.alert, ended_at = NULL`,
				a.Source, a.ID, started, string(b)); err != nil {
				return err
			}
			firing[a.ID+"\x00"+strconv.FormatInt(started, 10)] = true
		}
		rows, err := tx.QueryContext(ctx, `SELECT alert_id, started_at FROM alert_episode WHERE source = ? AND ended_at IS NULL`, r.src.ID)
		if err != nil {
			return err
		}
		type ep struct {
			id      string
			started int64
		}
		var open []ep
		for rows.Next() {
			var e ep
			if rows.Scan(&e.id, &e.started) == nil {
				open = append(open, e)
			}
		}
		rows.Close()
		for _, o := range open {
			if !firing[o.id+"\x00"+strconv.FormatInt(o.started, 10)] {
				if _, err := tx.ExecContext(ctx, `UPDATE alert_episode SET ended_at = ? WHERE source = ? AND alert_id = ? AND started_at = ?`,
					now, r.src.ID, o.id, o.started); err != nil {
					return err
				}
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM alert_episode WHERE ended_at < ?`, now-historyDays*86_400_000); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) history(ctx context.Context) ([]Ended, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT alert, ended_at FROM alert_episode WHERE ended_at IS NOT NULL ORDER BY ended_at DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Ended{}
	for rows.Next() {
		var raw string
		var e Ended
		if rows.Scan(&raw, &e.EndedAt) != nil || json.Unmarshal([]byte(raw), &e.Alert) != nil {
			continue
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// List is listAlerts: every enabled source's firing alerts, newest first, how each read went, and the
// episodes that have since ended.
func (s *Service) List(ctx context.Context) (List, error) {
	srcs := s.sources()
	reads := make([]read, len(srcs))
	done := make(chan struct{}, len(srcs))
	for i, src := range srcs {
		go func(i int, src Source) {
			reads[i] = readSource(ctx, src)
			done <- struct{}{}
		}(i, src)
	}
	for range srcs {
		<-done
	}
	if err := s.recordEpisodes(ctx, reads); err != nil {
		return List{}, err
	}
	out := List{Items: []Alert{}, Sources: []SourceState{}}
	for _, r := range reads {
		out.Items = append(out.Items, r.items...)
		out.Sources = append(out.Sources, SourceState{ID: r.src.ID, Name: r.src.Name, Error: r.err})
	}
	at := func(a Alert) int64 {
		if a.StartedAt == nil {
			return 0
		}
		return *a.StartedAt
	}
	sort.SliceStable(out.Items, func(i, j int) bool { return at(out.Items[i]) > at(out.Items[j]) })
	h, err := s.history(ctx)
	if err != nil {
		return List{}, err
	}
	out.History = h
	return out, nil
}

// Watch is builtin:alerts-watch: one action item + one notification per alert that STARTED firing.
// The item's ref is the firing EPISODE, and proposeActionItems never files a second item under a ref,
// so a still-firing alert files nothing on the next pass and a re-fire is a new ref — which folds into
// the alert's open item (AlertKey), filing anew only once the user has settled that one.
func (s *Service) Watch(ctx context.Context, logf func(string)) error {
	l, err := s.List(ctx)
	if err != nil {
		return err
	}
	for _, src := range l.Sources {
		if src.Error != nil {
			logf(src.Name + ": " + *src.Error)
		}
	}
	if s.Items == nil {
		return errors.New("alerts-watch: no action-item store")
	}
	filed := 0
	for _, a := range l.Items {
		started := int64(0)
		if a.StartedAt != nil {
			started = *a.StartedAt
		}
		rows, err := s.Items.Propose(ctx, actionitems.ProposeInput{Source: "extension",
			SourceRef:  fmt.Sprintf("%s:alert:%s:%d", a.Source, a.ID, started),
			SourceLink: a.URL,
			AlertKey:   fmt.Sprintf("%s:alert:%s", a.Source, a.ID), // a re-fire joins the open item
			Items:      []actionitems.Proposal{{Kind: "task", Title: "Investigate: " + a.Title, Detail: "Please investigate the following alert:\n\n" + a.Brief}}})
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			continue
		}
		filed++
		title := "Alert firing: " + a.Title
		if a.Summary != "" {
			title += " — " + a.Summary
		}
		notify.Create(ctx, notify.Opts{Category: "action_items", Title: title, ActionItemID: rows[0].ID})
	}
	logf(fmt.Sprintf("%d firing across %d source(s); %d new", len(l.Items), len(l.Sources), filed))
	return nil
}

// Register mounts GET /api/v2/alerts.
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("GET /api/v2/alerts", api.Handle(func(r *http.Request) (any, error) { return s.List(r.Context()) }))
}
