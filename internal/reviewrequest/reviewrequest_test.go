package reviewrequest

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/slack"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

func TestAskThenReaskThenCC(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	sp := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(sp, []byte(`{"slack":{"user_token":"xoxp-t","default_channel":"eng-reviews",
	  "message_template":"review <{pr_link}|{pr_title}>","reask_message_template":"bump {pr_link}"}}`), 0o600)
	st, _ := settings.Open(sp, settings.Options{})

	var mu sync.Mutex
	var posts []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch strings.TrimPrefix(r.URL.Path, "/api/") {
		case "chat.postMessage":
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			mu.Lock()
			posts = append(posts, m)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"ok":true,"channel":"CREV","ts":"100.000200"}`)
		case "chat.getPermalink":
			_, _ = io.WriteString(w, `{"ok":true,"permalink":"https://x.slack.com/archives/CREV/p100000200"}`)
		case "auth.test":
			_, _ = io.WriteString(w, `{"ok":true,"team_id":"T1","user_id":"UME"}`)
		}
	}))
	defer srv.Close()

	ts := &tasks.Service{DB: d, Bus: bus.New(), Settings: st}
	sl := slack.New(d, st.Get, bus.New(), ts, &runs.Store{DB: d}, nil)
	sl.Client.API = srv.URL + "/api/"
	var comments, readied []string
	rr := &Service{Tasks: ts, Slack: sl, PRTitle: func(context.Context, string) string { return "Fix :bug:" },
		Comment: func(_ context.Context, _, body string) error { comments = append(comments, body); return nil },
		Ready:   func(_ context.Context, _ *tasks.Task, url string) { readied = append(readied, url) }}
	task, _ := ts.Create(ctx, tasks.CreateInput{Title: "t"})
	pr := "https://github.com/acme/app/pull/9"

	if _, err := rr.Ask(ctx, task.ID, pr, ""); err == nil || v2(task.ID, err).(*api.Error).Code != api.CodeInvalid {
		t.Fatalf("an untracked PR is refused: %v", err)
	}
	if _, err := rr.CC(ctx, task.ID, pr, "<@everyone>"); err == nil || err.Error() != "bad user id" {
		t.Fatal(err)
	}
	if _, err := ts.AttachPR(ctx, task.ID, pr, "write", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rr.CC(ctx, task.ID, pr, "U123"); err == nil || !strings.Contains(err.Error(), "ask for review first") {
		t.Fatalf("no thread yet: %v", err)
	}

	// The PR the first ask goes out about is a DRAFT, which is offered to nobody.
	if _, err := d.Exec(`INSERT INTO pr_snapshot (url, is_draft) VALUES (?, 1)`, pr); err != nil {
		t.Fatal(err)
	}

	a, err := rr.Ask(ctx, task.ID, pr, "")
	if err != nil {
		t.Fatal(err)
	}
	if *a.Permalink != "slack://channel?team=T1&id=CREV&message=100.000200" || *a.Channel != "CREV" {
		t.Fatalf("%+v", a)
	}
	if posts[0]["channel"] != "eng-reviews" || posts[0]["text"] != "review <"+pr+"|Fix :​bug:>" || posts[0]["thread_ts"] != nil {
		t.Fatalf("first ask is a top-level post: %v", posts[0])
	}
	if len(comments) != 1 || !strings.HasPrefix(comments[0], "<!-- stackboard:ask-review -->\n👀 Asked for review in [#eng-reviews](https://x.slack.com/archives/CREV/p100000200)") {
		t.Fatalf("the first ask comments on the PR: %q", comments)
	}

	if len(readied) != 1 || readied[0] != pr {
		t.Fatalf("asking for review takes the draft out of draft: %v", readied)
	}

	// Out of draft now: the re-ask has nothing to flip.
	if _, err := d.Exec(`UPDATE pr_snapshot SET is_draft = 0 WHERE url = ?`, pr); err != nil {
		t.Fatal(err)
	}
	if _, err := rr.Ask(ctx, task.ID, pr, ""); err != nil {
		t.Fatal(err)
	}
	if len(readied) != 1 {
		t.Fatalf("a PR already open is never readied again: %v", readied)
	}
	if posts[1]["channel"] != "CREV" || posts[1]["thread_ts"] != "100.000200" || posts[1]["reply_broadcast"] != true || posts[1]["text"] != "bump "+pr {
		t.Fatalf("a re-ask replies in the thread, broadcast: %v", posts[1])
	}
	if len(comments) != 1 {
		t.Fatal("a re-ask never comments twice")
	}

	if _, err := rr.CC(ctx, task.ID, pr, "U123"); err != nil {
		t.Fatal(err)
	}
	if posts[2]["text"] != "cc: <@U123>" || posts[2]["thread_ts"] != "100.000200" || posts[2]["reply_broadcast"] != true {
		t.Fatalf("%v", posts[2])
	}
	var n int
	_ = d.QueryRow(`SELECT COUNT(*) FROM slack_sent WHERE task_id = ? AND status = 'sent'`, task.ID).Scan(&n)
	if n != 3 {
		t.Fatalf("every post is in the sent log: %d", n)
	}

	// A TRACKED PR (task_tracking_pr) is the task's too: asked about, never readied (not owned).
	other := "https://github.com/acme/app/pull/10"
	if err := ts.TrackPR(ctx, task.ID, other); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO pr_snapshot (url, is_draft) VALUES (?, 1)`, other); err != nil {
		t.Fatal(err)
	}
	if _, err := rr.Ask(ctx, task.ID, other, ""); err != nil {
		t.Fatalf("a tracked PR can be asked about: %v", err)
	}
	if len(readied) != 1 {
		t.Fatalf("a tracked draft is not ours to un-draft: %v", readied)
	}
}
