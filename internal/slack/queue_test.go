package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

func f64(f float64) *float64 { return &f }

func TestFireAt(t *testing.T) {
	if FireAt(View{SendOnTimeout: "hold"}, 100) != nil {
		t.Fatal("hold is approval-only: no countdown at all")
	}
	for _, c := range []struct {
		delay *float64
		want  int64
	}{{nil, 700}, {f64(0), 100}, {f64(2.5), 250}, {f64(-3), 100}} {
		if got := FireAt(View{SendOnTimeout: "post", SendDelayMinutes: c.delay}, 100); got == nil || *got != c.want {
			t.Fatalf("delay %v: %v, want %d", c.delay, got, c.want)
		}
	}
}

func (h *harness) queued(t *testing.T, text string, taskID *int64, fireAt int64) int64 {
	t.Helper()
	res, err := h.db.Exec(`INSERT INTO slack_sent (task_id, channel, channel_name, text, status, fire_at) VALUES (?, 'C1', 'general', ?, 'pending', ?)`,
		taskID, text, fireAt)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestSweepPolicies(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, `{"slack":{"user_token":"xoxp-test","send_on_timeout":"hold"}}`)
	id := h.queued(t, "hello", nil, time.Now().Unix()-60)
	var logs []string
	logf := func(s string) { logs = append(logs, s) }
	_ = h.svc.Sweep(ctx, logf)
	if h.svc.Store.GetSent(ctx, id).Status != "pending" || logs[0] != "holding for approval" {
		t.Fatal("hold keeps an overdue row pending")
	}

	h = newHarness(t, `{"slack":{"user_token":"xoxp-test","send_on_timeout":"reject"}}`)
	id = h.queued(t, "hello", nil, time.Now().Unix()-60)
	logs = nil
	_ = h.svc.Sweep(ctx, logf)
	if h.svc.Store.GetSent(ctx, id).Status != "cancelled" || logs[0] != "rejected 1" {
		t.Fatalf("reject cancels the due row: %q", logs)
	}
}

func TestSendBadgesAtSendTime(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, `{"slack":{"user_token":"xoxp-test","send_on_timeout":"post","agent_post_suffix":"🤖 Reviewed by {me}"}}`)
	h.on("chat.postMessage", func(q map[string]string) any {
		return map[string]any{"ok": true, "channel": "C1ID", "ts": "1.5"}
	})
	var events atomic.Int32
	h.bus.On(bus.SlackQueueChanged, func(any) { events.Add(1) })
	id := h.queued(t, "the agent's words", nil, time.Now().Unix()-60)
	var logs []string
	_ = h.svc.Sweep(ctx, func(s string) { logs = append(logs, s) })
	row := h.svc.Store.GetSent(ctx, id)
	if row.Status != "sent" || row.Text != "the agent's words\n\n🤖 Reviewed by @me" || deref(row.TS) != "1.5" ||
		row.Channel != "C1ID" || deref(row.Permalink) != "https://x.slack.com/archives/C1ID/p1" {
		t.Fatalf("%+v", row)
	}
	if body := h.stand.bodies["chat.postMessage"][0]; !strings.Contains(body, `"text":"the agent's words\n\n🤖 Reviewed by @me"`) {
		t.Fatalf("the badge goes out with the post: %s", body)
	}
	if logs[0] != "sent 1, failed 0" || events.Load() == 0 {
		t.Fatalf("%q %d", logs, events.Load())
	}
	if h.svc.Approve(ctx, id) {
		t.Fatal("a row already sent cannot be sent twice")
	}
}

func TestReplyAgentPostsBareAndFinishes(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, `{"slack":{"user_token":"xoxp-test","agent_post_suffix":"🤖 Reviewed by {me}"}}`)
	h.on("chat.postMessage", func(map[string]string) any { return map[string]any{"ok": true, "channel": "C1", "ts": "2.0"} })
	task, err := h.svc.Tasks.Create(ctx, tasks.CreateInput{Title: "reply"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`INSERT INTO agent_run (task_id, role, status) VALUES (?, 'slack_reply', 'running')`, task.ID); err != nil {
		t.Fatal(err)
	}
	id := h.queued(t, "as the user", &task.ID, time.Now().Unix()+3600)
	if !h.svc.Approve(ctx, id) {
		t.Fatal("approve")
	}
	if row := h.svc.Store.GetSent(ctx, id); row.Text != "as the user" {
		t.Fatalf("a slack_reply message stays bare: %q", row.Text)
	}
	if got, _ := h.svc.Tasks.Get(ctx, task.ID); got.ColumnID != "done" {
		t.Fatalf("the reply agent's task is done once its message is out: %s", got.ColumnID)
	}
}

func TestApproveFailureIsFailedWithReason(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, "") // no token: refused before the network
	id := h.queued(t, "x", nil, time.Now().Unix()+3600)
	h.svc.Approve(ctx, id)
	row := h.svc.Store.GetSent(ctx, id)
	if row.Status != "failed" || deref(row.Error) != "slack user_token not configured" || len(h.stand.calls) != 0 {
		t.Fatalf("%+v", row)
	}
}

func TestFetchRetries429(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) <= 2 {
			w.Header().Set("Retry-After", "0.01")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	c := &Client{API: srv.URL + "/api/", unpaced: true}
	res, err := c.fetch(context.Background(), http.MethodGet, c.base()+"auth.test", nil, nil)
	if err != nil || res.status != 200 || n.Load() != 3 {
		t.Fatalf("%v %d %d", err, res.status, n.Load())
	}
	n.Store(-100) // always 429 now: handed back after Retry429 retries
	res, _ = c.fetch(context.Background(), http.MethodGet, c.base()+"auth.test", nil, nil)
	if res.status != 429 || n.Load() != -100+Retry429+1 {
		t.Fatalf("%d after %d calls", res.status, n.Load()+100)
	}
}

func TestPostMessageLinksMentions(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, `{"slack":{"user_token":"xoxp-test"}}`)
	member := func(id, name, display string) map[string]any {
		return map[string]any{"id": id, "name": name, "profile": map[string]any{"display_name": display, "real_name": display}}
	}
	h.on("users.list", func(map[string]string) any {
		return map[string]any{"ok": true, "members": []any{
			member("U1", "ninad.sakhardande", "Ninad Sakhardande"),
			member("U2", "leo.zhu", "Leo Zhu"),
			member("U3", "j.smith", "John Smith"),
			member("U4", "john.smith2", "John Smith"),
		}}
	})
	h.on("chat.postMessage", func(map[string]string) any { return map[string]any{"ok": true, "channel": "C1", "ts": "1.0"} })
	in := "@here @Channel. @oncall, hey @ninad.sakhardande. (@leo.zhu) :stackboard: Reviewed by @LeoZhu, @JohnSmith @nobody " +
		"ninad.sakhardande@x.com `@leo.zhu` <https://m.com/@leo.zhu|@leo.zhu> <@U9>"
	want := "<!here> <!channel>. <!subteam^S1>, hey <@U1>. (<@U2>) :stackboard: Reviewed by <@U2>, @JohnSmith @nobody " +
		"ninad.sakhardande@x.com `@leo.zhu` <https://m.com/@leo.zhu|@leo.zhu> <@U9>"
	if r := h.svc.Client.PostMessage(ctx, "C1", in, "", false); !r.OK {
		t.Fatal(r.Error)
	}
	var body struct{ Text string }
	_ = json.Unmarshal([]byte(h.stand.bodies["chat.postMessage"][0]), &body)
	if body.Text != want {
		t.Fatalf("\n got %q\nwant %q", body.Text, want)
	}
}
