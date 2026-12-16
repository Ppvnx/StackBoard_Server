package server

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/flows"
	"github.com/Ppvnx/StackBoard_Server/internal/github"
	"github.com/Ppvnx/StackBoard_Server/internal/hooks"
	"github.com/Ppvnx/StackBoard_Server/internal/managerctx"
	"github.com/Ppvnx/StackBoard_Server/internal/outbound"
	"github.com/Ppvnx/StackBoard_Server/internal/prclassify"
	"github.com/Ppvnx/StackBoard_Server/internal/priority"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// The adapters between Wave-3 packages whose signatures differ. Behaviour is each package's own.

// PRActions is github-outbound's PR classifier in the shape the hooks package takes: the agent-hooks
// sink's PostToolUse backstop, and `stackboard hook post`'s fail-closed deny while the host is down.
func PRActions() *hooks.PRActions {
	return &hooks.PRActions{BashAction: prclassify.BashAction, Attach: prclassify.Attach,
		HostDownDenyReason: prclassify.HostDownDenyReason}
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// sortedPairs orders a flow step's mapped inputs for renderTemplate.
// ponytail: TS renders in the mapping's insertion order, which a Go map does not keep; the order only
// matters when one input's value holds another's {placeholder}, which no builtin does.
func sortedPairs(in flows.Values) [][2]string {
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([][2]string, len(keys))
	for i, k := range keys {
		out[i] = [2]string{k, in[k]}
	}
	return out
}

// logOrder is the session-stop log entries' key order (the TS object literals').
var logOrder = []string{"event", "taskId", "transition", "judgeReason", "note"}

// logPairs turns a flows log entry into the hooks log's ordered key/value list.
func logPairs(e map[string]any) []any {
	keys := make([]string, 0, len(e))
	for k := range e {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := slices.Index(logOrder, keys[i]), slices.Index(logOrder, keys[j])
		if a < 0 {
			a = len(logOrder)
		}
		if b < 0 {
			b = len(logOrder)
		}
		if a != b {
			return a < b
		}
		return keys[i] < keys[j]
	})
	out := make([]any, 0, 2*len(keys))
	for _, k := range keys {
		out = append(out, k, e[k])
	}
	return out
}

// pendingOutbound is listPendingOutbound as the priority queue reads it.
func pendingOutbound(s *outbound.Service) []priority.OutboundRow {
	rows := s.Pending()
	out := make([]priority.OutboundRow, len(rows))
	for i, r := range rows {
		out[i] = priority.OutboundRow{Kind: r.Kind, Extension: r.Extension, ID: r.ID, TaskID: r.TaskID, Target: r.Target,
			Action: r.Action, Body: r.Body, CreatedAt: r.CreatedAt, GroupKey: outbound.GroupKey(r)}
	}
	return out
}

// selfReviewedAt is lib/self_review selfReviewedAt over a pr_snapshot's stored JSON columns, with the
// configured self-review words: epoch MS of login's standing self-LGTM, nil when there is none.
func selfReviewedAt(get func() settings.Settings, reviewsJSON, commentsJSON, lastCommitAt *string, login string) *int64 {
	var pr github.SelfReviewable
	if reviewsJSON != nil && json.Unmarshal([]byte(*reviewsJSON), &pr.Reviews) != nil {
		pr.Reviews = nil
	}
	if commentsJSON != nil && json.Unmarshal([]byte(*commentsJSON), &pr.Comments) != nil {
		pr.Comments = nil
	}
	pr.LastCommitAt = lastCommitAt
	var words []string
	arr, _ := get().Lookup("slack", "self_review_words").([]any)
	for _, w := range arr {
		if s, ok := w.(string); ok {
			words = append(words, s)
		}
	}
	at, ok := github.SelfReviewedAt(pr, login, github.SelfReviewRegex(words))
	if !ok {
		return nil
	}
	ms := int64(at)
	return &ms
}

// describeRow is what BBot Triage reads about a queue row before it proposes (triage.Service.Describe;
// an action item's own brief is the triage package's): a card as the Manager was shown it — summary,
// description, scratchpad, the transcript's tail, a pending question, earlier decisions — and a queued
// send as its target and words.
func describeRow(ctx context.Context, r priority.Row, d managerctx.Deps, out *outbound.Service) string {
	switch r.Kind {
	case "task":
		sections, err := managerctx.Build(ctx, d, managerctx.Notification{Title: r.Title, TaskID: r.TaskID},
			tasks.ContextCaps{TranscriptTailChars: 6000, DescriptionMaxChars: 2000, ScratchpadMaxChars: 1500})
		if err != nil {
			return ""
		}
		var parts []string
		for _, p := range sections.Pairs() {
			if strings.TrimSpace(p[1]) != "" {
				parts = append(parts, p[1])
			}
		}
		return strings.Join(parts, "\n\n")
	case "action_item", "notification":
		return ""
	}
	for _, o := range out.Pending() {
		if o.Kind != r.Kind || o.ID != r.RefID {
			continue
		}
		return "A queued " + o.Kind + " send, written by an agent and waiting for approval.\nTo: " + o.Target +
			"\nAction: " + o.Action + "\n\n" + o.Body
	}
	return ""
}
