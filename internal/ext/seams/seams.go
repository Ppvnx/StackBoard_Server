// Package seams adapts the extension registry (internal/ext) to the seams the rest of the host left for
// it: the cron registry, the outbound union, presets, action items, the session spawn, the one-shot
// runner and the notification hub. Only internal/server imports it, so internal/ext itself imports none
// of those packages and nothing can cycle through it.
package seams

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/cron"
	"github.com/Ppvnx/StackBoard_Server/internal/ext"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/oneshot"
	"github.com/Ppvnx/StackBoard_Server/internal/outbound"
	"github.com/Ppvnx/StackBoard_Server/internal/presets"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// Cron is ext.Jobs over the cron engine's registry: `ext:<id>:<job>` rows seed and prune with it.
type Cron struct{}

func (Cron) Register(key, name, schedule string, run func(ctx context.Context, log func(string)) error) {
	cron.RegisterNamed(key, name, schedule, run)
}
func (Cron) Unregister(key string) { cron.Unregister(key) }

// Notify is host.notify → createNotification (`once`, and `fix` as a card-less action item).
func Notify(n ext.Notification) {
	o := notify.Opts{Category: n.Type, Title: n.Title, Once: n.Once}
	if n.TaskID != nil {
		o.TaskID = *n.TaskID
	}
	if n.Fix != nil {
		o.FixTitle, o.Body = n.Fix.Title, n.Fix.Detail
		if n.Fix.Link != nil {
			o.Link = *n.Fix.Link
		}
		if n.Fix.Key != "" { // per extension: two extensions' "okta" are two items
			o.FixKey = n.Ext + ":" + n.Fix.Key
		}
	}
	notify.Create(context.Background(), o)
}

// ClearNotify is host.clearNotify → clearOnce(type, once).
func ClearNotify(typ, once string) {
	if s := notify.Default(); s != nil {
		s.ClearOnce(context.Background(), typ, once)
	}
}

// OneShot is host.oneshot → runOneShot on the role's launcher, logged under ext:<id>:<name>.
func OneShot(ctx context.Context, q ext.OneShot) (string, error) {
	return oneshot.Call(ctx, q.Role, q.User, oneshot.Opts{AgentID: q.AgentID, TaskID: q.TaskID, System: q.System,
		MaxTokens: q.MaxTokens, Timeout: time.Duration(q.TimeoutMs) * time.Millisecond})
}

// Row is an action item as ActionItemRow (seconds), what an extension's hooks read.
func Row(it *actionitems.Item) map[string]any {
	links := it.Links
	if links == nil {
		links = []actionitems.Link{}
	}
	return map[string]any{"id": it.ID, "kind": it.Kind, "title": it.Title, "detail": it.Detail, "source": it.Source,
		"source_ref": it.SourceRef, "source_link": it.SourceLink, "pr_url": it.PRURL, "pr_title": it.PRTitle,
		"pr_author": it.PRAuthor, "repo_id": it.RepoID, "status": it.Status, "task_id": it.TaskID,
		"created_at": it.CreatedAt, "resolved_at": it.ResolvedAt, "links": links}
}

// Propose is host.proposeActionItems over the action-item service (source `extension`).
func Propose(items *actionitems.Service) func(ctx context.Context, ref string, link *string, raw json.RawMessage) (any, error) {
	return func(ctx context.Context, ref string, link *string, raw json.RawMessage) (any, error) {
		var proposals []actionitems.Proposal
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &proposals); err != nil {
				return nil, err
			}
		}
		rows, err := items.Propose(ctx, actionitems.ProposeInput{Source: "extension", SourceRef: ref, SourceLink: link, Items: proposals})
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, len(rows))
		for i, r := range rows {
			out[i] = Row(r)
		}
		return out, nil
	}
}

// AcceptReply is actionitems.Deps.AcceptExtensionReply.
func AcceptReply(h *ext.Host) func(ctx context.Context, it *actionitems.Item) (*int64, error) {
	return func(ctx context.Context, it *actionitems.Item) (*int64, error) {
		return h.AcceptReply(ctx, it.SourceRef, Row(it))
	}
}

// McpServers is pty StartDeps.ExtensionMcp.
func McpServers(h *ext.Host) func(kind string) []pty.McpServer {
	return func(kind string) []pty.McpServer {
		var out []pty.McpServer
		for _, s := range h.McpServers(kind) {
			out = append(out, pty.McpServer{ID: s.ID, Transport: s.Transport, Command: s.Command, Args: s.Args,
				Env: s.Env, URL: s.URL, Headers: s.Headers, OAuth: s.OAuth})
		}
		return out
	}
}

// Guarded is the outbound guard's destinations still guarded (`owns.guards` of an enabled extension).
func Guarded(h *ext.Host) map[string]bool {
	dests := make([]string, 0, len(outbound.Guards))
	for d := range outbound.Guards {
		dests = append(dests, d)
	}
	return h.Guarded(dests...)
}

// Outbound is outbound.Extensions: the extension buffers in the outbound union.
type Outbound struct{ H *ext.Host }

func (o Outbound) OutboundRows() []outbound.Row {
	var out []outbound.Row
	for _, r := range o.H.OutboundRows() {
		e := r.Extension
		out = append(out, outbound.Row{Kind: "extension", Extension: &e, ID: r.ID, TaskID: r.TaskID, Action: r.Action,
			Target: r.Target, Body: r.Body, Status: r.Status, FireAt: r.FireAt, Error: r.Error, CreatedAt: r.CreatedAt})
	}
	return out
}

func (o Outbound) DecideOutbound(ctx context.Context, id string, row int64, decision string) error {
	return o.H.DecideOutbound(ctx, id, row, decision)
}

// Presets is presets.Extensions: contributed presets, the switch and install-by-entry.
type Presets struct{ H *ext.Host }

func (p Presets) Presets() []presets.Preset {
	var out []presets.Preset
	for _, raw := range p.H.Presets() {
		var pr presets.Preset
		if err := json.Unmarshal(raw, &pr); err != nil {
			log.Printf("[ext] a contributed preset is not a preset: %v", err)
			continue
		}
		out = append(out, pr)
	}
	return out
}

func (p Presets) Get(id string) (enabled, ok bool) {
	w, ok := p.H.Get(id)
	return w.Enabled, ok
}

func (p Presets) Install(entry string) (string, bool, error) {
	w, err := p.H.Install(context.Background(), entry)
	return w.ID, w.Enabled, err
}

func (p Presets) SetEnabled(id string, on bool) error {
	_, err := p.H.SetEnabled(context.Background(), id, on)
	return err
}
