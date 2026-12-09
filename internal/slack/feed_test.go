package slack

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/flows"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// stand is a stand-in Slack Web API: a handler per method, every call recorded.
type stand struct {
	mu      sync.Mutex
	calls   []string
	bodies  map[string][]string
	handler map[string]func(q map[string]string) any
}

func (f *stand) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == method {
			n++
		}
	}
	return n
}

func (f *stand) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/api/")
	b, _ := io.ReadAll(r.Body)
	q := map[string]string{}
	for k, v := range r.URL.Query() {
		q[k] = v[0]
	}
	var jb map[string]any
	if json.Unmarshal(b, &jb) == nil {
		for k, v := range jb {
			q[k] = fmt.Sprint(v)
		}
	}
	f.mu.Lock()
	f.calls = append(f.calls, method)
	if f.bodies == nil {
		f.bodies = map[string][]string{}
	}
	f.bodies[method] = append(f.bodies[method], string(b))
	h := f.handler[method]
	f.mu.Unlock()
	var out any = map[string]any{"ok": false, "error": "unknown_method"}
	if h != nil {
		out = h(q)
	}
	_ = json.NewEncoder(w).Encode(out)
}

type harness struct {
	svc   *Service
	db    *sql.DB
	stand *stand
	store *settings.Store
	bus   *bus.Bus
}

func newHarness(t *testing.T, settingsJSON string) *harness {
	t.Helper()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	sp := filepath.Join(dir, "settings.json")
	if settingsJSON != "" {
		if err := os.WriteFile(sp, []byte(settingsJSON), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st, err := settings.Open(sp, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	f := &stand{handler: map[string]func(map[string]string) any{
		"auth.test": func(map[string]string) any {
			return map[string]any{"ok": true, "user_id": "UME", "user": "me", "team_id": "T1"}
		},
		"users.info": func(q map[string]string) any {
			return map[string]any{"ok": true, "user": map[string]any{"name": strings.ToLower(q["user"]),
				"profile": map[string]any{"display_name": "Name " + q["user"], "image_72": "https://img/" + q["user"]}}}
		},
		"usergroups.list": func(map[string]string) any {
			return map[string]any{"ok": true, "usergroups": []any{map[string]any{"id": "S1", "handle": "oncall", "users": []any{"UME", "U2"}}}}
		},
		"chat.getPermalink": func(q map[string]string) any {
			return map[string]any{"ok": true, "permalink": "https://x.slack.com/archives/" + q["channel"] + "/p1"}
		},
	}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	b := bus.New()
	ts := &tasks.Service{DB: d, Bus: b, Settings: st}
	svc := New(d, st.Get, b, ts, &runs.Store{DB: d}, nil)
	svc.Client.API = srv.URL + "/api/"
	svc.Client.unpaced = true
	svc.Deps.FlowState = &flows.State{DB: d}
	return &harness{svc, d, f, st, b}
}

func (h *harness) on(method string, fn func(q map[string]string) any) {
	h.stand.mu.Lock()
	h.stand.handler[method] = fn
	h.stand.mu.Unlock()
}

func (h *harness) row(t *testing.T, key string) *Activity {
	t.Helper()
	a, err := h.svc.Store.ByKey(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func msg(user, ts, text string, extra ...map[string]any) map[string]any {
	m := map[string]any{"user": user, "ts": ts, "text": text}
	for _, e := range extra {
		for k, v := range e {
			m[k] = v
		}
	}
	return m
}

const tokenSettings = `{"slack":{"user_token":"xoxp-test","activity":{"dm_count":5,"fetch_days":7,"retention_days":10,
  "exclude_app_dms":true,"usergroup_whitelist":[],"usergroup_blacklist":[],"channels":["#Watch"]}}}`

func TestFetchActivityNoToken(t *testing.T) {
	h := newHarness(t, "")
	err := h.svc.FetchActivity(context.Background(), func(string) {})
	if err == nil || err.Error() != "slack user_token not configured (set it in Settings)" {
		t.Fatalf("%v", err)
	}
	if n := len(h.stand.calls); n != 0 {
		t.Fatalf("an empty token must short-circuit before any request, saw %d", n)
	}
}

func TestFetchActivityMissingScope(t *testing.T) {
	h := newHarness(t, tokenSettings)
	h.on("search.messages", func(map[string]string) any { return map[string]any{"ok": false, "error": "missing_scope"} })
	err := h.svc.FetchActivity(context.Background(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "search:read scope") {
		t.Fatalf("%v", err)
	}
}

func TestFetchActivityPass(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, tokenSettings)
	base := time.Now().Unix() - 3600
	ts := func(off int) string { return fmt.Sprintf("%d.000100", base+int64(off)) }
	root := ts(0)
	threadReplies := []any{
		msg("U2", root, "can <@UME> look?"),
		msg("U3", ts(5), "bump", map[string]any{"reactions": []any{map[string]any{"name": "+1", "users": []any{"UME"}}}}),
	}
	h.on("search.messages", func(q map[string]string) any {
		var matches []any
		switch {
		case strings.HasPrefix(q["query"], "<@UME>"):
			matches = []any{map[string]any{"channel": map[string]any{"id": "C1", "name": "general"}, "user": "U3", "ts": ts(5),
				"text": "bump <@UME>", "permalink": "https://x.slack.com/archives/C1/p1?thread_ts=" + root}}
		case strings.HasPrefix(q["query"], "S1 "):
			matches = []any{
				map[string]any{"channel": map[string]any{"id": "C2", "name": "ops"}, "user": "U4", "ts": ts(10), "text": "<!subteam^S1> help"},
				map[string]any{"channel": map[string]any{"id": "C2", "name": "ops"}, "user": "U4", "ts": ts(11), "text": "S1 is the group"},
				// An alert bot (Rootly) pings from a section block; its `text` is empty.
				map[string]any{"channel": map[string]any{"id": "C2", "name": "ops"}, "user": "U7", "ts": ts(12), "text": "",
					"blocks": []any{map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": "<!subteam^S1> lag alert"}}}},
			}
		case strings.HasPrefix(q["query"], "from:me"):
			matches = []any{map[string]any{"channel": map[string]any{"id": "C1", "name": "general"}, "user": "UME", "ts": ts(3),
				"thread_ts": root, "text": "on it"}}
		case strings.HasPrefix(q["query"], "in:#watch"):
			matches = []any{map[string]any{"channel": map[string]any{"id": "C3", "name": "watch"}, "user": "U5", "ts": ts(20), "text": "review pls"}}
		case strings.HasPrefix(q["query"], "is:dm"):
			matches = []any{map[string]any{"channel": map[string]any{"id": "D9", "user": "U6", "is_im": true}, "user": "U6", "ts": ts(30)}}
		}
		return map[string]any{"ok": true, "messages": map[string]any{"matches": matches}}
	})
	h.on("conversations.replies", func(q map[string]string) any {
		if q["channel"] == "C1" {
			return map[string]any{"ok": true, "messages": threadReplies}
		}
		return map[string]any{"ok": false, "error": "thread_not_found"} // the match alone stands in
	})
	h.on("conversations.history", func(q map[string]string) any {
		return map[string]any{"ok": true, "messages": []any{msg("U6", ts(30), "ping"), msg("UME", ts(25), "hi")}}
	})
	var logs []string
	logf := func(s string) { logs = append(logs, s) }
	if err := h.svc.FetchActivity(ctx, logf); err != nil {
		t.Fatal(err)
	}

	th := h.row(t, "C1:"+root)
	if th == nil || th.Kind != "mention" || deref(th.Permalink) != "https://x.slack.com/archives/C1/p1?thread_ts="+root {
		t.Fatalf("mention thread: %+v", th)
	}
	want := `[{"author":"U2","authorName":"Name U2","authorAvatar":"https://img/U2","text":"can <@UME|Name UME> look?","ts":"` + root +
		`"},{"author":"U3","authorName":"Name U3","authorAvatar":"https://img/U3","text":"bump","ts":"` + ts(5) + `","reacted":true}]`
	if deref(th.Messages) != want {
		t.Fatalf("messages:\n got %s\nwant %s", deref(th.Messages), want)
	}
	if th.CreatedAt != base+5 || deref(th.Author) != "U3" {
		t.Fatalf("the preview tracks the LATEST message: %+v", th)
	}
	if g := h.row(t, "C2:"+ts(10)); g == nil || g.Kind != "mention" || h.row(t, "C2:"+ts(11)) != nil {
		t.Fatal("a group ping is a mention; a stray use of the id is not")
	}
	if g := h.row(t, "C2:"+ts(12)); g == nil || g.Kind != "mention" {
		t.Fatal("a group ping in a bot's blocks is a mention")
	}
	if w := h.row(t, "C3:"+ts(20)); w == nil || w.Kind != "channel" {
		t.Fatal("a watched channel's thread is kind channel")
	}
	dm := h.row(t, "dm:D9")
	if dm == nil || dm.Kind != "dm" || deref(dm.ChannelName) != "Name U6" || dm.ThreadTS != nil || dm.CreatedAt != base+30 {
		t.Fatalf("dm: %+v", dm)
	}
	if !contains(logs, "upserted: 5 new, 0 existing") {
		t.Fatalf("logs: %q", logs)
	}

	// A quiet second pass: nothing newer than stored ⇒ no discovery re-read, no DM history read.
	replies, histories := h.stand.count("conversations.replies"), h.stand.count("conversations.history")
	logs = nil
	if err := h.svc.FetchActivity(ctx, logf); err != nil {
		t.Fatal(err)
	}
	if h.stand.count("conversations.history") != histories {
		t.Fatal("dmSeen: a DM whose newest message did not move is not re-read")
	}
	if !contains(logs, "discovered (last 7d): 3 mentions + 0 replied + 1 watched → 4 threads (4 unchanged, not re-read)") {
		t.Fatalf("logs: %q", logs)
	}
	if h.stand.count("conversations.replies") == replies {
		t.Fatal("the re-poll still rotates through tracked threads")
	}

	// Resurfacing: a newer message from someone else clears read_at; the user's own does not.
	_ = h.svc.Store.MarkRead(ctx, th.ID, true)
	threadReplies = append(threadReplies, msg("UME", ts(40), "done"))
	if err := h.svc.FetchActivity(ctx, logf); err != nil {
		t.Fatal(err)
	}
	if r := h.row(t, "C1:"+root); r.ReadAt == nil || r.CreatedAt != base+40 {
		t.Fatalf("my own reply refreshes without resurfacing: %+v", r)
	}
	threadReplies = append(threadReplies, msg("U2", ts(50), "thanks"))
	if err := h.svc.FetchActivity(ctx, logf); err != nil {
		t.Fatal(err)
	}
	if r := h.row(t, "C1:"+root); r.ReadAt != nil {
		t.Fatal("someone else's newer message resurfaces the thread")
	}
}

func TestDMNeverCreatedForMyOwnReply(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, tokenSettings)
	now := time.Now().Unix()
	h.on("search.messages", func(q map[string]string) any {
		var matches []any
		if strings.HasPrefix(q["query"], "is:dm") {
			matches = []any{map[string]any{"channel": map[string]any{"id": "D1", "user": "U6"}, "ts": fmt.Sprintf("%d.0", now-60)}}
		}
		return map[string]any{"ok": true, "messages": map[string]any{"matches": matches}}
	})
	h.on("conversations.history", func(map[string]string) any {
		return map[string]any{"ok": true, "messages": []any{msg("UME", fmt.Sprintf("%d.0", now-60), "answered")}}
	})
	if err := h.svc.FetchActivity(ctx, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if h.row(t, "dm:D1") != nil {
		t.Fatal("a DM answered by the user never CREATES a row")
	}
}

func TestDMHistoryFailuresAreCounted(t *testing.T) {
	h := newHarness(t, tokenSettings)
	now := time.Now().Unix()
	h.on("search.messages", func(q map[string]string) any {
		var matches []any
		if strings.HasPrefix(q["query"], "is:dm") {
			matches = []any{map[string]any{"channel": map[string]any{"id": "D2", "user": "U6"}, "ts": fmt.Sprintf("%d.0", now)}}
		}
		return map[string]any{"ok": true, "messages": map[string]any{"matches": matches}}
	})
	h.on("conversations.history", func(map[string]string) any { return map[string]any{"ok": false, "error": "ratelimited"} })
	var logs []string
	if err := h.svc.FetchActivity(context.Background(), func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	if !contains(logs, "dms: D2 history failed (slack: ratelimited)") ||
		!contains(logs, "dms: 1 with new messages → 0 awaiting reply (excluded 0 app DMs) (1 unreadable)") {
		t.Fatalf("logs: %q", logs)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestFlowTriggerSweep(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, `{"slack":{"user_token":"xoxp-test"},"flows":[{"id":"watch","name":"w","enabled":true,
	  "event":"slack.message","conditions":{"slackChannel":"C7"},"steps":[{"ref":{"kind":"agent","id":"x"}}]}]}`)
	if got := h.svc.WatchedFlowChannels(); len(got) != 1 || got[0] != "C7" {
		t.Fatalf("watched: %v", got)
	}
	now := float64(time.Now().Unix())
	history := []any{msg("U1", fmt.Sprintf("%.6f", now-100), "old alert")}
	h.on("conversations.history", func(map[string]string) any { return map[string]any{"ok": true, "messages": history} })
	var offered []map[string]string
	h.svc.Deps.RunFlowsForEvent = func(_ context.Context, event string, v map[string]string) []FlowResult {
		offered = append(offered, v)
		return []FlowResult{{ID: "watch", OK: true}}
	}
	var logs []string
	logf := func(s string) { logs = append(logs, s) }
	h.svc.SweepFlowTriggers(ctx, logf)
	if len(offered) != 0 || !contains(logs, "slack watch C7: cursor initialized (1 backlog messages ignored)") {
		t.Fatalf("the first sweep fires nothing: %v %q", offered, logs)
	}
	cursor := h.svc.Deps.FlowState.Get(ctx, "slack:C7")
	a, b := fmt.Sprintf("%.6f", now+5), fmt.Sprintf("%.6f", now+6)
	history = []any{msg("U1", b, "second"), msg("U1", a, "first", map[string]any{"attachments": []any{map[string]any{"title": "CI red"}}})}
	h.svc.SweepFlowTriggers(ctx, logf)
	if len(offered) != 1 || offered[0]["message"] != "first\nCI red" || offered[0]["permalink"] != "slack://channel?team=T1&id=C7&message="+a {
		t.Fatalf("oldest first, one firing per sweep: %v", offered)
	}
	if got := h.svc.Deps.FlowState.Get(ctx, "slack:C7"); got == cursor || tsFloat(got) != tsFloat(b) {
		t.Fatalf("the cursor advances past everything seen: %s → %s", cursor, got)
	}
}

func TestUpsertHealsReplyKeyedMentions(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, "")
	st := h.svc.Store
	if _, err := st.UpsertThread(ctx, Upsert{DedupKey: "C1:200.0", Kind: "mention", Channel: "C1", TS: "200.0", CreatedAt: 200}); err != nil {
		t.Fatal(err)
	}
	msgs := []ThreadMessage{{TS: "100.0"}, {TS: "200.0"}}
	ins, err := st.UpsertThread(ctx, buildThreadUpsert("C1", nil, "100.0", "mention", nil, msgs, "UME"))
	if err != nil || !ins {
		t.Fatal(ins, err)
	}
	if h.row(t, "C1:200.0") != nil {
		t.Fatal("the reply-keyed duplicate is healed away")
	}
}

func TestReviewThreadURLBoundary(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, "")
	pr := "https://github.com/acme/w/pull/75"
	for i, u := range []string{pr, pr + "1"} {
		m := MessagesJSON([]ThreadMessage{{Text: "<" + u + "|" + u + ">", TS: "1.0"}})
		if _, err := h.db.Exec(`INSERT INTO slack_activity (dedup_key, kind, channel, channel_name, text, permalink, ts, thread_ts, messages, created_at)
          VALUES (?, 'channel', 'C9', 'reviews', '', ?, ?, ?, ?, ?)`, fmt.Sprintf("C9:%d", i), fmt.Sprintf("https://p/%d", i), "1.0", "1.0", m, 1000+i); err != nil {
			t.Fatal(err)
		}
	}
	got := h.svc.ReviewThread(ctx, pr)
	if got == nil || deref(got.Permalink) != "https://p/0" {
		t.Fatalf("…/pull/751 must not answer for …/pull/75: %+v", got)
	}
}

// A workflow-posted ask names the user, so the feed stores its thread as a `mention`, not `channel`.
func TestReviewThreadFindsMentionKind(t *testing.T) {
	h := newHarness(t, "")
	pr := "https://github.com/acme/w/pull/7"
	m := MessagesJSON([]ThreadMessage{{Text: "review request from <@U1> <" + pr + "|" + pr + ">", TS: "1.0"}})
	if _, err := h.db.Exec(`INSERT INTO slack_activity (dedup_key, kind, channel, channel_name, text, permalink, ts, thread_ts, messages, created_at)
      VALUES ('C9:m', 'mention', 'C9', 'reviews', '', 'https://p/m', '1.0', '1.0', ?, 1000)`, m); err != nil {
		t.Fatal(err)
	}
	if got := h.svc.ReviewThread(context.Background(), pr); got == nil || deref(got.Permalink) != "https://p/m" {
		t.Fatalf("a mention-kind thread must answer: %+v", got)
	}
}

func TestMessagesJSONIsJSONStringify(t *testing.T) {
	// The golden is JSON.stringify's own output (node), not a guess.
	u1, ada, av := "U1", "Ada <a&b>", "https://x/a.png"
	msgs := []ThreadMessage{
		{Author: &u1, AuthorName: &ada, Text: "line sep \"q\" \\ \x01 é 😀 <@U2|Bob>", TS: "1781800000.000100"},
		{AuthorAvatar: &av, TS: "2.0", Attachments: []ThreadAttachment{{Text: "*t*"}}, Reacted: true},
	}
	want := "[{\"author\":\"U1\",\"authorName\":\"Ada <a&b>\",\"authorAvatar\":null,\"text\":\"line sep \\\"q\\\" \\\\ \\u0001 é 😀 <@U2|Bob>\",\"ts\":\"1781800000.000100\"},{\"author\":null,\"authorName\":null,\"authorAvatar\":\"https://x/a.png\",\"text\":\"\",\"ts\":\"2.0\",\"attachments\":[{\"color\":null,\"text\":\"*t*\"}],\"reacted\":true}]"
	if got := MessagesJSON(msgs); got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	back := ParseMessages(&want)
	if len(back) != 2 || !back[1].Reacted || back[0].Text != msgs[0].Text {
		t.Fatalf("round trip: %+v", back)
	}
}

// Everything downstream of the poll reads a row's STORED messages — SweepRepliedItems closes a pending
// `reply` off a message (or a 👍) of the user's own — so a thread or DM that is not re-read cannot
// close its item however fast the user answered. The ordering is the mechanism.
func TestRepollAndHotDMOrder(t *testing.T) {
	h := newHarness(t, tokenSettings)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := h.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	hotDMs := func(limit int) (out []string) {
		t.Helper()
		rows, err := h.db.Query(hotDMSQL, limit)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var ch string
			if err := rows.Scan(&ch); err != nil {
				t.Fatal(err)
			}
			out = append(out, ch)
		}
		return out
	}
	row := func(id int, kind, channel string, threadTS any, fetchedAt int) {
		exec(`INSERT INTO slack_activity (id, dedup_key, kind, channel, ts, thread_ts, created_at, fetched_at) VALUES (?, ?, ?, ?, '1', ?, 1000, ?)`,
			id, fmt.Sprintf("k%d", id), kind, channel, threadTS, fetchedAt)
	}
	item := func(status, kind, source, ref string) {
		exec(`INSERT INTO action_item (status, kind, title, source, source_ref) VALUES (?, ?, 't', ?, ?)`, status, kind, source, ref)
	}
	// threads (lower fetched_at = staler)
	row(1, "mention", "C1", "1.1", 10)       // stalest, cold
	row(2, "mention", "C2", "2.2", 90)       // freshest, HOT (ref carries the message ts)
	row(3, "channel", "C3", "3.3", 50)       // mid, HOT (legacy bare ref)
	row(4, "participating", "C4", "4.4", 20) // cold: its item is resolved
	row(5, "mention", "C5", "5.5", 30)       // cold: the matching ref is a GMAIL item
	item("pending", "other", "slack", "2:1781804052.238179")
	item("pending", "other", "slack", "3")
	item("done", "other", "slack", "4:1781804052.238179")
	item("pending", "other", "gmail", "5:198f2c0a1b2c3d4e")
	// DMs
	row(11, "dm", "D1", nil, 90) // freshest, HOT
	row(12, "dm", "D2", nil, 10) // stalest, HOT (legacy bare ref)
	row(13, "dm", "D3", nil, 20) // cold: its item is done
	row(15, "dm", "D5", nil, 1)  // cold: its pending item is a `task`, not a `reply`
	item("pending", "reply", "slack", "11:1781804052.238179")
	item("pending", "reply", "slack", "12")
	item("done", "reply", "slack", "13:1781804052.238179")
	item("pending", "task", "slack", "15:1781804052.238179")

	repoll := func(limit int) []string {
		var out []string
		rows, err := h.db.Query(repollSQL, 0, limit)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var ch, ts, kind string
			var name *string
			if err := rows.Scan(&ch, &ts, &name, &kind); err != nil {
				t.Fatal(err)
			}
			out = append(out, ch)
		}
		return out
	}
	// Hot first (stalest hot first within the tier), then the cold rotation; a small cap is spent on
	// the hot tier.
	if got := repoll(10); fmt.Sprint(got) != "[C3 C2 C1 C4 C5]" {
		t.Errorf("re-poll order %v", got)
	}
	if got := repoll(2); fmt.Sprint(got) != "[C3 C2]" {
		t.Errorf("capped re-poll %v", got)
	}
	if got := hotDMs(10); fmt.Sprint(got) != "[D2 D1]" {
		t.Errorf("hot DMs %v", got)
	}
	if got := hotDMs(1); fmt.Sprint(got) != "[D2]" {
		t.Errorf("the cap takes the stalest: %v", got)
	}
}
