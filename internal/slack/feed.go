package slack

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The Activity feed's pass (lib/slack_activity.ts fetchActivity), run EVERY MINUTE by
// builtin:slack-activity — so a quiet minute must be cheap: discovery skips threads nothing new landed
// in (knownTs), the DM step reads only conversations whose newest indexed message moved since the last
// pass (dmSeen), and the late-reply re-poll is a per-MINUTE slice of the tracked set, hot first.

const (
	searchCount  = 100
	threadLimit  = 50
	dmSearchPage = 10 // runaway guard: the loop stops at the first short page
	repollPerMin = 15 // 30% of conversations.replies' 50/min
	repollMax    = 150
	hotDMPerPass = 10
	watchLimit   = 50
)

// repollSQL is step 3's slice of tracked threads (args: retention cutoff, cap): threads an action item
// is pending on FIRST, then stalest. CAST reads both `<id>:<ts>` and a legacy bare `<id>` ref.
const repollSQL = `SELECT channel, thread_ts, channel_name, kind FROM slack_activity a
          WHERE kind IN ('mention', 'participating', 'channel') AND thread_ts IS NOT NULL
            AND created_at >= ?
          ORDER BY EXISTS (
                     SELECT 1 FROM action_item i
                      WHERE i.status = 'pending' AND i.source = 'slack'
                        AND CAST(i.source_ref AS INTEGER) = a.id
                   ) DESC,
                   fetched_at ASC
          LIMIT ?`

// hotDMSQL is the DMs a pending `reply` item waits on (arg: cap), stalest first: re-read every pass,
// since a 👍 on the ask is never indexed by search.
const hotDMSQL = `SELECT channel FROM slack_activity a
                WHERE kind = 'dm'
                  AND EXISTS (
                        SELECT 1 FROM action_item i
                         WHERE i.status = 'pending' AND i.source = 'slack'
                           AND i.kind = 'reply'
                           AND CAST(i.source_ref AS INTEGER) = a.id
                      )
                ORDER BY fetched_at ASC
                LIMIT ?`

// syncMap is the DM step's per-conversation watermark (newest ts already judged).
type syncMap struct {
	mu sync.Mutex
	m  map[string]float64
}

func (s *syncMap) get(k string) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[k]
}

func (s *syncMap) set(k string, v float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]float64{}
	}
	s.m[k] = v
}

func errMsg(err error) string { return err.Error() }

var mpdmRe = regexp.MustCompile(`^mpdm-(.+?)-\d+$`)

// groupDMLabel is a group DM's `mpdm-a--b--c-1` → "a, b, c" (the raw name when it is not that shape).
func groupDMLabel(name string) *string {
	if name == "" {
		return nil
	}
	if m := mpdmRe.FindStringSubmatch(name); m != nil {
		s := strings.Join(strings.Split(m[1], "--"), ", ")
		return &s
	}
	return &name
}

// threadRoot is a match's thread root: thread_ts, else the permalink's ?thread_ts= (search omits
// thread_ts on a reply), else the match's own ts.
func threadRoot(m Match) string {
	if m.ThreadTS != "" {
		return m.ThreadTS
	}
	if parts := strings.Split(m.Permalink, "?"); len(parts) > 1 && parts[1] != "" {
		if q, err := url.ParseQuery(parts[1]); err == nil && q.Get("thread_ts") != "" {
			return q.Get("thread_ts")
		}
	}
	return m.TS
}

var cgID = regexp.MustCompile(`^[CG]`)

// isThreadChannelMatch: a `from:me` match that is a threaded message in a real channel (C/G, not a
// DM's D) — participating discovery is threads only.
func isThreadChannelMatch(m Match) bool {
	if !cgID.MatchString(m.channelID()) {
		return false
	}
	return m.ThreadTS != "" || strings.Contains(m.Permalink, "thread_ts=")
}

func normChannel(c string) string { return strings.ToLower(strings.TrimPrefix(trimmed(c), "#")) }

// buildThreadUpsert: the preview (author / text / created_at) tracks the LATEST message, so a
// resurfaced thread shows the new reply. permalink nil keeps the stored one (re-poll).
func buildThreadUpsert(channel string, channelName *string, threadTS, kind string, permalink *string, msgs []ThreadMessage, uid string) Upsert {
	u := Upsert{DedupKey: channel + ":" + threadTS, Kind: kind, Channel: channel, ChannelName: channelName,
		Permalink: permalink, TS: threadTS, ThreadTS: &threadTS, Messages: msgs}
	var latest int64
	for _, m := range msgs {
		latest = max(latest, tsNum(m.TS))
	}
	u.CreatedAt = latest
	if latest == 0 {
		u.CreatedAt = tsNum(threadTS)
	}
	if len(msgs) > 0 {
		last := msgs[len(msgs)-1]
		u.Author, u.AuthorName, u.Text = last.Author, last.AuthorName, last.Text
		u.LatestIsMine = last.Author != nil && *last.Author == uid
	}
	return u
}

// fetchThread is the full thread, or — when conversations.replies is unavailable — the match alone.
func (s *Service) fetchThread(ctx context.Context, channel, threadTS string, trigger Match) []ThreadMessage {
	if replies, err := s.Client.Replies(ctx, channel, threadTS, threadLimit); err == nil && len(replies) > 0 {
		return s.Client.toThreadMessages(ctx, replies)
	}
	var info UserInfo
	if trigger.User != "" {
		info = s.Client.UserInfo(ctx, trigger.User)
	}
	m := ThreadMessage{Author: strPtr(trigger.User), AuthorName: info.Name, AuthorAvatar: info.Avatar, Text: trigger.Text, TS: trigger.TS}
	if u := trimmed(trigger.Username); u != "" {
		m.AuthorName = &u
	}
	if m.TS == "" {
		m.TS = threadTS
	}
	return []ThreadMessage{m}
}

type group struct{ id, handle string }

// mentionGroups is resolveMentionUsergroups: the subteams a ping of which counts as a ping of ME —
// (members ∪ whitelist) − blacklist, by handle; any failure resolves to none (the feed still works).
func (s *Service) mentionGroups(ctx context.Context, uid string, whitelist, blacklist []string, logf func(string)) []group {
	wl, bl := handleSet(whitelist), handleSet(blacklist)
	groups, err := s.Client.Usergroups(ctx)
	if err != nil {
		logf("usergroups: list unavailable (" + errMsg(err) + ")")
	}
	members := 0
	var list []group
	seen := map[string]bool{}
	for _, g := range groups {
		h := ""
		if g.Handle != "" {
			h = normHandle(g.Handle)
		}
		if g.ID == "" || h == "" {
			continue
		}
		member := slices.Contains(g.Users, uid)
		if member {
			members++
		}
		if (member || wl[h]) && !bl[h] && !seen[g.ID] {
			seen[g.ID] = true
			list = append(list, group{g.ID, h})
		}
	}
	line := fmt.Sprintf("usergroups: %d member + %d whitelist − %d blacklist → %d tracked", members, len(wl), len(bl), len(list))
	if len(list) > 0 {
		hs := make([]string, len(list))
		for i, g := range list {
			hs[i] = g.handle
		}
		line += ": " + strings.Join(hs, ", ")
	}
	logf(line)
	return list
}

// MentionGroupHandles is mentionUsergroupHandles: the handles of the groups a ping of which is a
// ping of ME (the action-item proposer's anchor).
func (s *Service) MentionGroupHandles(ctx context.Context) []string {
	uid := s.Client.UserID(ctx)
	if uid == "" {
		return nil
	}
	a := s.Client.View().Activity
	var out []string
	for _, g := range s.mentionGroups(ctx, uid, a.UsergroupWhitelist, a.UsergroupBlacklist, func(string) {}) {
		out = append(out, g.handle)
	}
	return out
}

type discovered struct {
	channel     string
	channelName *string
	threadTS    string
	trigger     Match
	kind        string
	maxTS       int64
}

// FetchActivity is fetchActivity — one pass, in order: retention, discovery, the late-reply re-poll,
// DMs, the upserts, then (best-effort) action items and the slack.message flow trigger.
func (s *Service) FetchActivity(ctx context.Context, logf func(string)) error {
	uid := s.Client.UserID(ctx)
	if uid == "" {
		return errors.New("slack user_token not configured (set it in Settings)")
	}
	nowMs := time.Now().UnixMilli()
	since := math.Inf(1)
	if last := s.lastPassAt.Swap(nowMs); last != 0 {
		since = float64(nowMs-last) / 60_000
	}
	repollCap := int(min(repollMax, max(repollPerMin, math.Floor(repollPerMin*since+0.5))))
	a := s.Client.View().Activity
	dmCount := max(0, jsFloorOr(a.DMCount, 0))
	fetchDays := max(1, jsFloorOr(a.FetchDays, 7))
	retentionDays := max(1, jsFloorOr(a.RetentionDays, 30))
	nowSec := nowMs / 1000
	fetchCutoff := nowSec - fetchDays*86400
	retentionCutoff := nowSec - retentionDays*86400
	after := time.UnixMilli(nowMs - (fetchDays+1)*86_400_000).UTC().Format("2006-01-02")
	var upserts []Upsert

	// 1. Retention: idle conversations go first, so the re-poll touches live ones only. Linked rows stay.
	if n, err := s.Store.exec(ctx, `DELETE FROM slack_activity WHERE created_at < ? AND jira_key IS NULL`, retentionCutoff); err != nil {
		return err
	} else if n > 0 {
		logf(fmt.Sprintf("pruned: %d idle > %dd", n, retentionDays))
	}

	// Each tracked thread's newest stored message: a match at or below it is one we already have.
	knownTS := map[string]int64{}
	if rows, err := s.DB.QueryContext(ctx, `SELECT dedup_key, created_at FROM slack_activity WHERE thread_ts IS NOT NULL`); err == nil {
		for rows.Next() {
			var k string
			var c int64
			if rows.Scan(&k, &c) == nil {
				knownTS[k] = c
			}
		}
		rows.Close()
	}

	// 2. Discovery (last fetchDays days). First insertion wins the kind: mention > participating > channel.
	var threads []*discovered
	byKey := map[string]*discovered{}
	add := func(m Match, kind string) {
		ch := m.channelID()
		if ch == "" || m.TS == "" || strings.HasPrefix(m.channelName(), "mpdm-") { // group DMs: the DM path's
			return
		}
		root := threadRoot(m)
		if root == "" {
			root = m.TS
		}
		key := ch + ":" + root
		if prev := byKey[key]; prev != nil {
			prev.maxTS = max(prev.maxTS, tsNum(m.TS))
			return
		}
		d := &discovered{channel: ch, channelName: strPtr(m.channelName()), threadTS: root, trigger: m, kind: kind, maxTS: tsNum(m.TS)}
		threads = append(threads, d)
		byKey[key] = d
	}

	mentions, err := s.Client.Search(ctx, "<@"+uid+"> after:"+after, searchCount, 1)
	if err != nil {
		if IsCode(err, "missing_scope") {
			return errors.New("slack token is missing the search:read scope — re-authorize the Slack app to enable the activity feed")
		}
		logf("mentions: query failed: " + errMsg(err))
	}
	for _, m := range mentions {
		if m.User != "" && m.User == uid { // a match I authored is not a ping
			continue
		}
		add(m, "mention")
	}

	// Group (subteam) pings carry the group's id, never mine — search the id over the SAME window
	// (a current-day scope dropped every ping that landed while the host slept).
	tracked := s.mentionGroups(ctx, uid, a.UsergroupWhitelist, a.UsergroupBlacklist, logf)
	groupMatches := 0
	for _, g := range tracked {
		idRe := regexp.MustCompile(`(?i)<(?:!subteam\^|@)` + regexp.QuoteMeta(g.id) + `(?:\|[^>]*)?>`)
		ms, err := s.Client.Search(ctx, g.id+" after:"+after, searchCount, 1)
		if err != nil {
			logf("group @" + g.handle + ": query failed: " + errMsg(err))
			continue
		}
		for _, m := range ms {
			if (m.User != "" && m.User == uid) || !idRe.MatchString(m.Text+"\n"+messageBlocksText(m.Blocks)+"\n"+richTextBlocks(m.Blocks)) {
				continue
			}
			add(m, "mention")
			groupMatches++
		}
	}
	if len(tracked) > 0 {
		logf(fmt.Sprintf("group mentions (last %dd): %d groups → %d matched messages", fetchDays, len(tracked), groupMatches))
	}

	replied, err := s.Client.Search(ctx, "from:me after:"+after, searchCount, 1)
	if err != nil {
		logf("replied: query failed: " + errMsg(err))
	}
	for _, m := range replied {
		if isThreadChannelMatch(m) {
			add(m, "participating")
		}
	}

	// 2b. WATCHED channels: every thread, named or not (a review queue asks the CHANNEL). Last, so a
	// mention or reply keeps the stronger kind. ponytail: page 1 only — the re-poll picks up the tail.
	var watched []string
	for _, c := range a.Channels {
		if n := normChannel(c); n != "" && !slices.Contains(watched, n) {
			watched = append(watched, n)
		}
	}
	watchedMatches := 0
	for _, name := range watched {
		ms, err := s.Client.Search(ctx, "in:#"+name+" after:"+after, searchCount, 1)
		if err != nil {
			logf("channel #" + name + ": query failed: " + errMsg(err))
			continue
		}
		for _, m := range ms {
			if normChannel(m.channelName()) != name {
				continue
			}
			add(m, "channel")
			watchedMatches++
		}
	}
	if len(watched) > 0 {
		logf(fmt.Sprintf("watched channels (last %dd): %d → %d matched messages", fetchDays, len(watched), watchedMatches))
	}

	found := map[string]bool{}
	unchanged := 0
	kinds := map[string]int{}
	for _, t := range threads {
		kinds[t.kind]++
		key := t.channel + ":" + t.threadTS
		known, ok := knownTS[key]
		if !ok {
			known = -1
		}
		if known >= t.maxTS { // nothing newer: the re-poll's rotation still reads it for the silent reply
			unchanged++
			continue
		}
		msgs := s.fetchThread(ctx, t.channel, t.threadTS, t.trigger)
		upserts = append(upserts, buildThreadUpsert(t.channel, t.channelName, t.threadTS, t.kind, strPtr(t.trigger.Permalink), msgs, uid))
		found[key] = true
	}
	logf(fmt.Sprintf("discovered (last %dd): %d mentions + %d replied + %d watched → %d threads (%d unchanged, not re-read)",
		fetchDays, kinds["mention"], kinds["participating"], kinds["channel"], len(threads), unchanged))

	// 3. Re-poll tracked threads for late replies: a per-minute slice, threads an action item is
	// pending on FIRST, then stalest. CAST reads both `<id>:<ts>` and a legacy bare `<id>` ref.
	repolled := 0
	if err := func() error {
		rows, err := s.DB.QueryContext(ctx, repollSQL, retentionCutoff, repollCap)
		if err != nil {
			return err
		}
		type row struct {
			channel, threadTS, kind string
			name                    *string
		}
		var list []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.channel, &r.threadTS, &r.name, &r.kind); err != nil {
				rows.Close()
				return err
			}
			list = append(list, r)
		}
		rows.Close()
		for _, r := range list {
			if found[r.channel+":"+r.threadTS] || strings.HasPrefix(deref(r.name), "mpdm-") {
				continue // group DMs are the DM path's: re-upserting here would resurrect what step 4 healed
			}
			replies, err := s.Client.Replies(ctx, r.channel, r.threadTS, threadLimit)
			if err != nil || len(replies) == 0 {
				continue // best-effort — retry next run
			}
			upserts = append(upserts, buildThreadUpsert(r.channel, r.name, r.threadTS, r.kind, nil, s.Client.toThreadMessages(ctx, replies), uid))
			repolled++
		}
		return nil
	}(); err != nil {
		logf("repoll: skipped (" + errMsg(err) + ")")
	}
	if repolled > 0 {
		logf(fmt.Sprintf("repolled: %d tracked threads (slice %d)", repolled, repollCap))
	}

	// 4. DMs awaiting my reply.
	if dmCount > 0 {
		if dms, err := s.dmStep(ctx, uid, int(dmCount), after, fetchCutoff, a.ExcludeAppDMs, logf); err != nil {
			logf("dms: skipped (" + errMsg(err) + ")")
		} else {
			upserts = append(upserts, dms...)
		}
	}

	// 5. Upsert all.
	inserted, updated := 0, 0
	var insertedKeys, touchedKeys []string
	for _, u := range upserts {
		touchedKeys = append(touchedKeys, u.DedupKey)
		ins, err := s.Store.UpsertThread(ctx, u)
		if err != nil {
			return err
		}
		if ins {
			inserted++
			insertedKeys = append(insertedKeys, u.DedupKey)
		} else {
			updated++
		}
	}
	logf(fmt.Sprintf("upserted: %d new, %d existing", inserted, updated))

	// 5b. Action items: every conversation this pass touched is offered; the proposer's own watermark
	// decides. 5c. A pending reply the user answered in Slack is done — EVERY pass. Both best-effort.
	if len(touchedKeys) > 0 {
		safely(logf, "action items: skipped", func() {
			s.ProposeFromActivity(ctx, s.Store.IDsFor(ctx, touchedKeys), s.Store.IDsFor(ctx, insertedKeys), logf)
		})
	}
	safely(logf, "action items: reply sweep skipped", func() {
		if closed := s.SweepRepliedItems(ctx); closed > 0 {
			logf(fmt.Sprintf("action items: %d reply item(s) closed — answered in Slack", closed))
		}
	})

	// 6. The slack.message flow trigger rides this poll. Best-effort.
	safely(logf, "slack watch: skipped", func() { s.SweepFlowTriggers(ctx, logf) })
	return nil
}

// safely runs a best-effort step: a panic is logged as `<what> (<reason>)`, never the pass's failure.
func safely(logf func(string), what string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			logf(fmt.Sprintf("%s (%v)", what, r))
		}
	}()
	fn()
}

// jsFloorOr is Math.floor(v) || fb (a 0 or NaN reads as fb).
func jsFloorOr(v, fb float64) int64 {
	f := math.Floor(v)
	if f == 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return int64(fb)
	}
	return int64(f)
}

type dmCandidate struct {
	id, user, name string
	group          bool
	ts             float64
}

// dmStep is step 4. CANDIDATES come from `search.messages "is:dm after:<date>"`, never
// conversations.list (418 DMs ⇒ 429 around call 270, a stale tail every run); paged until a page is
// short or adds nothing. Incremental on dmSeen, except a DM a pending `reply` item rides on (a
// reaction is never indexed). A DM whose newest message is the user's own refreshes the row it has
// but never creates one.
func (s *Service) dmStep(ctx context.Context, uid string, dmCount int, after string, fetchCutoff int64, excludeApps bool, logf func(string)) ([]Upsert, error) {
	hot := map[string]bool{}
	rows, err := s.DB.QueryContext(ctx, hotDMSQL, hotDMPerPass)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var ch string
		if rows.Scan(&ch) == nil {
			hot[ch] = true
		}
	}
	rows.Close()

	var convos []dmCandidate
	have := map[string]bool{}
	for page := 1; page <= dmSearchPage; page++ {
		ms, err := s.Client.Search(ctx, "is:dm after:"+after, searchCount, page)
		if err != nil {
			logf("dms: search failed (" + errMsg(err) + ")")
			break
		}
		before := len(convos)
		for _, m := range ms {
			id := m.channelID()
			if id == "" || have[id] {
				continue
			}
			ts := tsFloat(m.TS)
			if !hot[id] && ts <= s.dmSeen.get(id) {
				continue
			}
			have[id] = true
			convos = append(convos, dmCandidate{id, m.Channel.User, m.Channel.Name, m.Channel.IsMPIM, ts})
		}
		if len(convos) == before || len(ms) < searchCount {
			break
		}
	}

	var out []Upsert
	awaiting, excluded, failed := 0, 0, 0
	for _, im := range convos {
		history, err := s.Client.History(ctx, im.id, max(2, dmCount))
		if err != nil {
			// COUNTED and logged: this used to swallow the 429s, so a stale DM read as an idle one.
			failed++
			logf("dms: " + im.id + " history failed (" + errMsg(err) + ")")
			continue
		}
		var latest *Reply
		if len(history) > 0 {
			latest = &history[0] // newest-first
		}
		seen := im.ts
		if latest != nil {
			seen = max(seen, tsFloat(latest.TS))
		}
		s.dmSeen.set(im.id, seen)
		if latest == nil {
			continue
		}
		key := "dm:" + im.id
		if excludeApps && latest.BotID != "" {
			if n, _ := s.Store.exec(ctx, `DELETE FROM slack_activity WHERE dedup_key = ?`, key); n > 0 {
				excluded++
			}
			continue
		}
		if latest.User == "" {
			continue
		}
		mine := latest.User == uid
		if mine {
			if existing, _ := s.Store.ByKey(ctx, key); existing == nil {
				continue
			}
		}
		if tsNum(latest.TS) < fetchCutoff {
			continue
		}
		if !mine {
			awaiting++
		}
		chrono := slices.Clone(history)
		slices.Reverse(chrono) // oldest-first for display
		// Fold in thread replies (history carries top-level messages only): merge by ts, a reply
		// replacing its own entry in place, then a stable sort on whole seconds.
		order := []string{}
		byTS := map[string]Reply{}
		put := func(r Reply) {
			if _, ok := byTS[r.TS]; !ok {
				order = append(order, r.TS)
			}
			byTS[r.TS] = r
		}
		for _, m := range chrono {
			put(m)
		}
		for _, m := range chrono {
			if m.LatestReply == "" {
				continue
			}
			root := m.ThreadTS
			if root == "" {
				root = m.TS
			}
			replies, err := s.Client.Replies(ctx, im.id, root, threadLimit)
			if err != nil {
				continue
			}
			for _, r := range replies {
				put(r)
			}
		}
		merged := make([]Reply, len(order))
		for i, k := range order {
			merged[i] = byTS[k]
		}
		sort.SliceStable(merged, func(i, j int) bool { return tsNum(merged[i].TS) < tsNum(merged[j].TS) })
		msgs := s.Client.toThreadMessages(ctx, merged)
		other := im.user
		if other == "" {
			other = latest.User
		}
		var otherName *string
		if other != "" {
			otherName = strPtr(s.Client.UserName(ctx, other))
		}
		label := otherName
		if im.group {
			label = groupDMLabel(im.name)
			// Heal: thread-keyed rows of this group DM are owned by dm:<channel> now.
			_, _ = s.Store.exec(ctx, `DELETE FROM slack_activity
                WHERE channel = ? AND kind IN ('mention', 'participating')
                  AND jira_key IS NULL`, im.id)
		}
		last := chrono[len(chrono)-1]
		out = append(out, Upsert{DedupKey: key, Kind: "dm", Channel: im.id, ChannelName: label, Author: strPtr(other),
			AuthorName: otherName, Text: last.Text, TS: last.TS, CreatedAt: tsNum(latest.TS), LatestIsMine: mine, Messages: msgs})
	}
	line := fmt.Sprintf("dms: %d with new messages → %d awaiting reply", len(convos), awaiting)
	if excludeApps {
		line += fmt.Sprintf(" (excluded %d app DMs)", excluded)
	}
	if failed > 0 {
		line += fmt.Sprintf(" (%d unreadable)", failed)
	}
	logf(line)
	return out, nil
}

// ── the slack.message flow trigger ────────────────────────────────────────

// WatchedFlowChannels is watchedFlowChannels: the channels enabled slack.message flows watch, deduped.
func (s *Service) WatchedFlowChannels() []string {
	as, err := agents.ParseSettings(settings.Stringify(s.settings().Doc(), ""))
	if err != nil {
		return nil
	}
	var out []string
	for _, f := range agents.ResolveFlows(as) {
		if !f.Enabled || f.Event != "slack.message" || f.Conditions == nil {
			continue
		}
		if c := trimmed(f.Conditions.SlackChannel); c != "" && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

func jsNum(f float64) string { return string(settings.Stringify(f, "")) }

// SweepFlowTriggers is sweepSlackFlowTriggers: per watched channel, the newest top-level messages
// plus the fresh replies of threads with new activity since the persisted cursor, each offered to the
// flow engine oldest first. The FIRST sweep of a channel seeds its cursor at now and fires nothing
// (never trigger on backlog); at most one message per channel per sweep fires; the cursor always
// advances past everything seen.
func (s *Service) SweepFlowTriggers(ctx context.Context, logf func(string)) {
	channels := s.WatchedFlowChannels()
	if len(channels) == 0 || s.Deps.FlowState == nil {
		return
	}
	nowSec := float64(time.Now().UnixMilli()) / 1000
	team := s.Client.TeamID(ctx) // once per SWEEP, not per message
	for _, channel := range channels {
		tag := "slack watch " + channel
		func() {
			defer func() {
				if r := recover(); r != nil {
					logf(fmt.Sprintf("%s: error — %v", tag, r))
				}
			}()
			parents, err := s.Client.History(ctx, channel, watchLimit)
			if err != nil {
				logf(tag + ": history failed: " + errMsg(err))
				return
			}
			key := "slack:" + channel
			stored := s.Deps.FlowState.Get(ctx, key)
			if stored == "" {
				seed := 0.0
				for _, m := range parents {
					seed = max(seed, tsFloat(m.TS))
				}
				s.Deps.FlowState.Set(ctx, key, jsNum(max(nowSec, seed)))
				logf(fmt.Sprintf("%s: cursor initialized (%d backlog messages ignored)", tag, len(parents)))
				return
			}
			cursor := tsFloat(stored)
			order := []string{}
			byTS := map[string]Reply{}
			put := func(r Reply) {
				if _, ok := byTS[r.TS]; !ok {
					order = append(order, r.TS)
				}
				byTS[r.TS] = r
			}
			threads := map[string][]Reply{}
			for _, m := range parents {
				put(m)
			}
			for _, m := range parents {
				if m.LatestReply == "" || tsFloat(m.LatestReply) <= cursor {
					continue
				}
				root := m.ThreadTS
				if root == "" {
					root = m.TS
				}
				replies, err := s.Client.Replies(ctx, channel, root, threadLimit)
				if err != nil {
					continue
				}
				threads[root] = replies
				for _, r := range replies {
					if tsFloat(r.TS) > cursor {
						put(r)
					}
				}
			}
			maxTS := 0.0
			var fresh []Reply
			for _, k := range order {
				m := byTS[k]
				maxTS = max(maxTS, tsFloat(m.TS))
				if tsFloat(m.TS) > cursor {
					fresh = append(fresh, m)
				}
			}
			sort.SliceStable(fresh, func(i, j int) bool { return tsFloat(fresh[i].TS) < tsFloat(fresh[j].TS) })
			for _, m := range fresh {
				threadTS := m.ThreadTS
				if threadTS == "" {
					threadTS = m.TS
				}
				thread := threads[threadTS]
				if len(thread) == 0 && m.ThreadTS != "" {
					thread, _ = s.Client.Replies(ctx, channel, threadTS, threadLimit)
				}
				link := channel + ":" + m.TS
				if team != "" {
					link = "slack://channel?team=" + team + "&id=" + channel + "&message=" + m.TS
				}
				author := m.Username
				if author == "" {
					author = m.User
				}
				var results []FlowResult
				if s.Deps.RunFlowsForEvent != nil {
					results = s.Deps.RunFlowsForEvent(ctx, "slack.message", map[string]string{"channel": channel,
						"message": matchableText(m), "thread": formatThreadText(thread), "permalink": link, "author": author, "ts": m.TS})
				}
				var fired, matched []string
				for _, r := range results {
					matched = append(matched, r.ID)
					if r.OK {
						fired = append(fired, r.ID)
					}
				}
				if len(results) > 0 {
					if len(fired) > 0 {
						logf(tag + ": ts " + m.TS + " → fired " + strings.Join(fired, ", "))
					} else {
						logf(tag + ": ts " + m.TS + " → " + strings.Join(matched, ", ") + " matched, did not complete")
					}
				}
				if len(fired) > 0 {
					break // a burst of ten alerts is one investigation, not ten
				}
			}
			if next := jsNum(max(maxTS, cursor)); next != stored {
				s.Deps.FlowState.Set(ctx, key, next)
			}
		}()
	}
}

// ── one conversation on demand ────────────────────────────────────────────

// Refetch is refetchThread: force-pull one conversation now (a thread's replies, or a DM's last
// dm_count messages) through the same upsert as the pass. nil when the row is gone; a Slack
// rejection is the error.
func (s *Service) Refetch(ctx context.Context, id int64) (*Activity, error) {
	it, err := s.Store.Get(ctx, id)
	if err != nil || it == nil {
		return nil, err
	}
	uid := s.Client.UserID(ctx)
	if it.ThreadTS != nil {
		replies, err := s.Client.Replies(ctx, it.Channel, *it.ThreadTS, threadLimit)
		if err != nil {
			return nil, err
		}
		if len(replies) > 0 {
			if _, err := s.Store.UpsertThread(ctx, buildThreadUpsert(it.Channel, it.ChannelName, *it.ThreadTS, it.Kind, nil,
				s.Client.toThreadMessages(ctx, replies), uid)); err != nil {
				return nil, err
			}
		}
	} else {
		n := max(2, int(jsFloorOr(s.Client.View().Activity.DMCount, 0)))
		history, err := s.Client.History(ctx, it.Channel, n)
		if err != nil {
			return nil, err
		}
		chrono := slices.Clone(history)
		slices.Reverse(chrono)
		u := Upsert{DedupKey: it.DedupKey, Kind: it.Kind, Channel: it.Channel, ChannelName: it.ChannelName, Author: it.Author,
			AuthorName: it.AuthorName, Text: it.Text, TS: it.TS, CreatedAt: it.CreatedAt, Messages: s.Client.toThreadMessages(ctx, chrono)}
		if len(chrono) > 0 {
			last := chrono[len(chrono)-1]
			if last.Text != "" {
				u.Text = last.Text
			}
			if last.TS != "" {
				u.TS = last.TS
			}
			if c := tsNum(last.TS); c != 0 {
				u.CreatedAt = c
			}
			u.LatestIsMine = last.User != "" && last.User == uid
		}
		if _, err := s.Store.UpsertThread(ctx, u); err != nil {
			return nil, err
		}
	}
	return s.Store.Get(ctx, id)
}

// ErrNotArchiveLink is addThreadByLink's refusal of a link that is not a Slack message link.
var ErrNotArchiveLink = errors.New("not a Slack message link")

// AddThreadByLink is addThreadByLink: attach the thread behind an archive link to a task — fetched
// (its first message is the true root, so a link to any reply resolves the whole thread), upserted
// like the feed's, then stamped with the task's key. Idempotent.
func (s *Service) AddThreadByLink(ctx context.Context, jiraKey, link string) (*Activity, error) {
	ch, ts, ok := ParseArchiveLink(link)
	if !ok {
		return nil, ErrNotArchiveLink
	}
	replies, err := s.Client.Replies(ctx, ch, ts, threadLimit)
	if err != nil {
		return nil, err
	}
	if len(replies) == 0 {
		return nil, errors.New("thread not found or not accessible")
	}
	root := replies[0].TS
	if root == "" {
		root = ts
	}
	uid := s.Client.UserID(ctx)
	if _, err := s.Store.UpsertThread(ctx, buildThreadUpsert(ch, nil, root, "participating", &link, s.Client.toThreadMessages(ctx, replies), uid)); err != nil {
		return nil, err
	}
	row, err := s.Store.ByKey(ctx, ch+":"+root)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, errors.New("failed to store thread")
	}
	if err := s.Store.SetJiraKey(ctx, row.ID, &jiraKey); err != nil {
		return nil, err
	}
	row.JiraKey = &jiraKey
	return row, nil
}

// ── links ─────────────────────────────────────────────────────────────────

// ListLinked is listLinkedActivity: every linked conversation, newest first — [] while Slack is off
// (no thread then reaches an agent's context or a written summary).
func (s *Service) ListLinked(ctx context.Context) ([]*Activity, error) {
	if !s.Client.Enabled() {
		return nil, nil
	}
	return s.Store.Linked(ctx)
}

// ReviewThread is prReviewThread: the channel thread a PR's review was asked in, found by
// the url inside its messages (newest first). The url must be followed by a non-digit: …/pull/75 is a
// prefix of …/pull/751. Any thread kind but a DM: a workflow-posted ask that @-mentions the user is
// stored as a `mention` (the feed keeps the stronger kind), not `channel`.
func (s *Service) ReviewThread(ctx context.Context, prURL string) *Activity {
	if prURL == "" {
		return nil
	}
	rows, err := s.Store.activities(ctx, `WHERE kind <> 'dm' AND messages LIKE '%' || ? || '%' ORDER BY created_at DESC LIMIT 10`, prURL)
	if err != nil {
		return nil
	}
	for _, r := range rows {
		msgs := deref(r.Messages)
		for i := 0; ; {
			j := strings.Index(msgs[i:], prURL)
			if j < 0 {
				break
			}
			end := i + j + len(prURL)
			if end >= len(msgs) || msgs[end] < '0' || msgs[end] > '9' {
				return r
			}
			i += j + 1
		}
	}
	return nil
}

// Link is a linked conversation reduced to what the task UI needs.
type Link struct {
	Href   string  `json:"href"`
	Label  string  `json:"label"`
	Thread *string `json:"thread"`
}

// ConversationLabel is conversationLabel: `#channel`, or a DM's peer.
func ConversationLabel(kind string, channelName, author, authorName *string) string {
	if kind == "dm" {
		return firstOf(authorName, author, "DM")
	}
	if channelName != nil && *channelName != "" {
		return "#" + *channelName
	}
	return "Slack"
}

// ToLink is toSlackLink: a slack:// deep link when the team is known, else the https permalink; nil
// when neither exists.
func ToLink(a *Activity, teamID string) *Link {
	message := a.TS
	if a.ThreadTS != nil {
		message = *a.ThreadTS
	}
	href := deref(a.Permalink)
	if teamID != "" && a.Channel != "" && message != "" {
		href = "slack://channel?team=" + teamID + "&id=" + a.Channel + "&message=" + message
	}
	if href == "" {
		return nil
	}
	return &Link{href, ConversationLabel(a.Kind, a.ChannelName, a.Author, a.AuthorName), a.ThreadTS}
}

// LinksByJiraKey is slackLinksByJiraKey: per task key, a link per linked conversation, falling back
// to the task's legacy permalink. web keeps https permalinks (a link written INTO a document must open
// for whoever reads it).
func (s *Service) LinksByJiraKey(ctx context.Context, keys []string, permalinks map[string]string, web bool) map[string][]Link {
	out := map[string][]Link{}
	if !s.Client.Enabled() {
		return out
	}
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	all, _ := s.Store.Linked(ctx)
	var linked []*Activity
	for _, r := range all {
		if r.JiraKey != nil && want[*r.JiraKey] {
			linked = append(linked, r)
		}
	}
	team := ""
	if !web && (len(linked) > 0 || len(permalinks) > 0) {
		team = s.Client.TeamID(ctx)
	}
	for _, r := range linked {
		if l := ToLink(r, team); l != nil {
			out[*r.JiraKey] = append(out[*r.JiraKey], *l)
		}
	}
	for _, k := range keys {
		if p := permalinks[k]; len(out[k]) == 0 && p != "" {
			href := AppLink(p, team)
			if href == "" {
				href = p
			}
			out[k] = []Link{{href, "Slack", nil}}
		}
	}
	return out
}
