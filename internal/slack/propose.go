package slack

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/flows"
)

// The feed pass's step 5b (lib/action_items.ts proposeFromSlackActivity + lib/slack_reask.mjs): ask
// the slack_actions flow what each conversation the pass touched asks of the user, once per NEW
// message (a per-row watermark), each item pinned to the ONE message that asks it.

const (
	slackMaxPerPass = 10           // one-shots per pass, so a first run over a big feed is bounded
	reaskWindowSec  = 24 * 60 * 60 // a known thread is re-asked only for a message this recent
)

// ShouldAsk is shouldAskSlackConversation: a conversation discovered this pass always; a known one
// only when somebody else's newer message landed inside the re-ask window — or when it was never asked
// at all and is still inside the window the fetcher pulls (backfillSec).
func ShouldAsk(newestTS string, proposedTS *string, discovered bool, nowSec, backfillSec float64) bool {
	newest := tsFloat(newestTS)
	if newest == 0 {
		return false
	}
	if discovered {
		return true
	}
	proposed := 0.0
	if proposedTS != nil {
		proposed = tsFloat(*proposedTS)
	}
	if newest <= proposed {
		return false
	}
	if newest >= nowSec-reaskWindowSec {
		return true
	}
	return proposed == 0 && newest >= nowSec-backfillSec
}

var kindHint = map[string]string{
	"mention":       "You were @-mentioned in this thread.",
	"participating": "You replied in this thread earlier.",
	"dm":            "A direct message to you — the latest message is not yours, so it is waiting on you.",
	"channel": "A thread in a channel you WATCH. You are not in it and nobody named you, so decide who the ask " +
		"is ADDRESSED TO before anything else — which is not who it names. Addressed to the team or the " +
		"channel at large, with nobody on the hook — an unacked review request, an open question about " +
		"something the team owns — is yours to pick up. Addressed to one particular person who is not " +
		"you is THEIRS even when it names nobody: a back-and-forth between two other people, a question " +
		"put to whoever they were already talking to, an ask that person answered or took. Chatter and " +
		"announcements ask nothing.",
}

// authoredBy is `m.author === selfId` with JavaScript's null on both sides ("" = null here).
func authoredBy(m ThreadMessage, self string) bool {
	if m.Author == nil {
		return self == ""
	}
	return self != "" && *m.Author == self
}

// repliedSince: has the user written in the thread since ts? For a `reply` asked at ts, that IS the
// answer, whatever it said.
func repliedSince(msgs []ThreadMessage, self string, ts float64) bool {
	for _, m := range msgs {
		if m.Author != nil && *m.Author == self && tsFloat(m.TS) > ts {
			return true
		}
	}
	return false
}

// ProposeFromActivity is proposeFromSlackActivity(ids, insertedIDs, log): best-effort, off when the
// slack_actions agent is.
func (s *Service) ProposeFromActivity(ctx context.Context, ids, inserted []int64, logf func(string)) {
	if len(ids) == 0 || s.Items == nil {
		return
	}
	isNew := map[int64]bool{}
	for _, id := range inserted {
		isNew[id] = true
	}
	// Discoveries ahead of re-asks, newest first: the per-pass cap must reach today's threads.
	ids = slices.Clone(ids)
	slices.SortStableFunc(ids, func(a, b int64) int {
		if isNew[a] != isNew[b] {
			if isNew[b] {
				return 1
			}
			return -1
		}
		return cmp.Compare(b, a)
	})
	if a := s.agent(func(a agents.Agent) bool { return a.ID == "slack_actions" }); a == nil || !a.Enabled {
		return
	}
	var names []string
	if rows, err := s.DB.QueryContext(ctx, `SELECT name FROM repo ORDER BY name ASC`); err == nil {
		for rows.Next() {
			var n string
			if rows.Scan(&n) == nil {
				names = append(names, "- "+n)
			}
		}
		rows.Close()
	}
	repoList := strings.Join(names, "\n")
	if repoList == "" {
		repoList = "(none configured)"
	}
	self := s.Client.UserID(ctx)
	groups := s.MentionGroupHandles(ctx) // resolved ONCE per pass
	backfill := s.Client.View().Activity.FetchDays * 86400
	nowSec := float64(time.Now().UnixMilli()) / 1000
	proposed, asked := 0, 0
	for _, id := range ids {
		if asked >= slackMaxPerPass {
			break
		}
		it, _ := s.Store.Get(ctx, id)
		if it == nil {
			continue
		}
		msgs := ParseMessages(it.Messages)
		// The watermark is the newest message SOMEONE ELSE wrote: the user's own reply moves nothing.
		newest := "0"
		for _, m := range msgs {
			if !authoredBy(m, self) && tsFloat(m.TS) > tsFloat(newest) {
				newest = m.TS
			}
		}
		if !ShouldAsk(newest, it.ProposedTS, isNew[id], nowSec, backfill) {
			continue
		}
		asked++
		var hints []string
		if h := kindHint[it.Kind]; h != "" {
			hints = append(hints, h)
		}
		if self != "" {
			name := ""
			for _, m := range msgs {
				if authoredBy(m, self) {
					if m.AuthorName != nil && *m.AuthorName != "" {
						name = ` ("` + *m.AuthorName + `")`
					}
					break
				}
			}
			h := "You are <@" + self + ">" + name + " in this transcript. " +
				"Nothing you wrote, reported or filed is a request to you — a ticket, request or " +
				"alert whose reporter/author is you is YOUR ask of them, however it was relayed."
			if len(groups) > 0 {
				at := make([]string, len(groups))
				for i, g := range groups {
					at[i] = "@" + g
				}
				h += " You are a member of " + strings.Join(at, ", ") + " — a ping of " +
					"one of those groups is a ping of YOU, the same as naming you directly."
			}
			hints = append(hints, h)
		}
		steps := flows.RunBuiltin(ctx, "slack_actions", 0, flows.Values{"kind": strings.Join(hints, " "),
			"slack_conversation": BuildItemContext(it, true, self), "repos": repoList, "conversation_id": strconv.FormatInt(id, 10)})
		answer := steps["propose"]["text"]
		if answer == "" {
			logf(fmt.Sprintf("action items: conversation %d: no answer", id)) // re-asked next pass
			continue
		}
		// Stamped on a REPLY ("nothing" is an answer about these messages too), not on a write.
		_, _ = s.Store.exec(ctx, `UPDATE slack_activity SET proposed_ts = ? WHERE id = ?`, newest, id)
		var order []string
		byMessage := map[string][]actionitems.Proposal{}
		for _, p := range actionitems.ParseProposals(answer) {
			var cited *ThreadMessage
			if p.Message != nil && *p.Message >= 1 && int(*p.Message) <= len(msgs) {
				cited = &msgs[*p.Message-1]
			}
			// An ask the USER wrote is not an ask of them (a nag is not work owed).
			if cited != nil && cited.Author != nil && *cited.Author != "" && *cited.Author == self && (p.Kind == "reply" || p.Kind == "review_pr") {
				continue
			}
			ts := it.TS
			if cited != nil && cited.TS != "" {
				ts = cited.TS
			}
			if _, ok := byMessage[ts]; !ok {
				order = append(order, ts)
			}
			byMessage[ts] = append(byMessage[ts], p)
		}
		for _, ts := range order {
			ref := fmt.Sprintf("%d:%s", id, ts)
			if s.Items.HasProposalsFor(ctx, "slack", ref) { // the ask belongs to its message: settled
				continue
			}
			live := byMessage[ts]
			if self != "" { // a reply the user already wrote is not owed
				live = slices.DeleteFunc(slices.Clone(live), func(p actionitems.Proposal) bool {
					return p.Kind == "reply" && repliedSince(msgs, self, tsFloat(ts))
				})
			}
			if len(live) == 0 {
				continue
			}
			rows, err := s.Items.Propose(ctx, actionitems.ProposeInput{Source: "slack", SourceRef: ref, SourceLink: it.Permalink,
				Items: live, DedupeRefLike: fmt.Sprintf("%d:%%", id), AskedAt: int64(tsFloat(ts))})
			if err == nil {
				proposed += len(rows)
			}
		}
	}
	logf(fmt.Sprintf("action items: asked about %d conversation(s), proposed %d", asked, proposed))
}
