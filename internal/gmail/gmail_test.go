package gmail

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/flows"
	"github.com/Ppvnx/StackBoard_Server/internal/outbound"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// fakeGoogle is the token endpoint, the Gmail API and Drive, in one server. Threads are served from
// a map the test edits between passes.
type fakeGoogle struct {
	mu       sync.Mutex
	threads  map[string]map[string]any // id → threads.get payload
	gets     int
	sent     []map[string]string
	unauth   int // answer 401 this many times
	tokenFor []url.Values
}

func (f *fakeGoogle) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/token":
		_ = r.ParseForm()
		f.tokenFor = append(f.tokenFor, r.PostForm)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-1", "refresh_token": "rt-1", "expires_in": 3600})
		return
	case f.unauth > 0:
		f.unauth--
		w.WriteHeader(401)
		return
	case r.URL.Path == "/gmail/profile":
		_ = json.NewEncoder(w).Encode(map[string]string{"emailAddress": "robin@example.com"})
	case r.URL.Path == "/gmail/threads":
		var list []map[string]any
		for id, t := range f.threads {
			list = append(list, map[string]any{"id": id, "historyId": t["historyId"]})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"threads": list})
	case strings.HasPrefix(r.URL.Path, "/gmail/threads/"):
		f.gets++
		_ = json.NewEncoder(w).Encode(f.threads[strings.TrimPrefix(r.URL.Path, "/gmail/threads/")])
	case r.URL.Path == "/gmail/messages/send":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.sent = append(f.sent, body)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "sent-1"})
	case r.URL.Path == "/drive/doc1":
		_ = json.NewEncoder(w).Encode(map[string]string{"name": "  Q4 plan  "})
	case r.URL.Path == "/drive/doc1/copy":
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "copy-1"})
	case r.URL.Path == "/drive/locked/copy":
		w.WriteHeader(403)
	default:
		w.WriteHeader(404)
	}
}

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

func msg(id, from string, ms int64, unread bool, text string) map[string]any {
	labels := []string{}
	if unread {
		labels = append(labels, "UNREAD")
	}
	return map[string]any{"id": id, "labelIds": labels, "internalDate": fmt.Sprint(ms),
		"payload": map[string]any{"mimeType": "text/plain", "headers": []map[string]string{
			{"name": "From", "value": from}, {"name": "Subject", "value": "Q4 plan"}, {"name": "Message-Id", "value": "<" + id + "@x>"}},
			"body": map[string]string{"data": b64(text)}}}
}

type rig struct {
	s     *Service
	db    *sql.DB
	store *settings.Store
	g     *fakeGoogle
}

func newRig(t *testing.T, settingsJSON string) *rig {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	path := filepath.Join(t.TempDir(), "settings.json")
	if settingsJSON != "" {
		_ = os.WriteFile(path, []byte(settingsJSON), 0o600)
	}
	st, err := settings.Open(path, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	g := &fakeGoogle{threads: map[string]map[string]any{}}
	srv := httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(srv.Close)
	oldT, oldA, oldD := TokenURL, apiBase, driveBase
	TokenURL, apiBase, driveBase = srv.URL+"/token", srv.URL+"/gmail", srv.URL+"/drive"
	t.Cleanup(func() { TokenURL, apiBase, driveBase = oldT, oldA, oldD })
	b := bus.New()
	ts := &tasks.Service{DB: d, Bus: b, Settings: st}
	q := &outbound.Gmail{DB: d, Settings: st.Get, Bus: b}
	s := &Service{DB: d, Store: st, Bus: b, Queue: q, Tasks: ts, Runs: &runs.Store{DB: d}, Repos: &repos.Store{DB: d},
		Items: &actionitems.Service{DB: d, Settings: st.Get, Tasks: ts}}
	q.Send = s.Send
	q.FinishTask = s.FinishReply
	return &rig{s, d, st, g}
}

const connected = `{"google":{"client_id":"cid","client_secret":"sec","refresh_token":"rt-0","account":"robin@example.com"}}`

func TestConnectAndCallback(t *testing.T) {
	r := newRig(t, `{"google":{"client_id":" cid ","client_secret":"sec"}}`)
	t.Setenv("PORT", "9999")
	u, err := r.s.ConnectURL()
	if err != nil {
		t.Fatal(err)
	}
	pu, _ := url.Parse(u)
	if pu.Query().Get("client_id") != "cid" || pu.Query().Get("scope") != Scope || pu.Query().Get("prompt") != "consent" ||
		pu.Query().Get("redirect_uri") != "http://localhost:9999/api/google/oauth/callback" || len(pu.Query().Get("state")) != 32 {
		t.Fatal(u)
	}
	state := pu.Query().Get("state")
	if _, err := r.s.CompleteOAuth(context.Background(), "code", "forged"); err == nil || !strings.Contains(err.Error(), "not started from StackBoard") {
		t.Fatal(err)
	}
	// The nonce was consumed by the forged attempt: the real one no longer matches.
	if _, err := r.s.CompleteOAuth(context.Background(), "code", state); err == nil {
		t.Fatal("a nonce answers one callback")
	}
	u, _ = r.s.ConnectURL()
	pu, _ = url.Parse(u)
	acct, err := r.s.CompleteOAuth(context.Background(), "code", pu.Query().Get("state"))
	if err != nil || acct != "robin@example.com" {
		t.Fatal(acct, err)
	}
	c := r.s.Connection()
	if !c.Connected || c.Account == nil || *c.Account != "robin@example.com" {
		t.Fatalf("%+v", c)
	}
	if got := r.g.tokenFor[0].Get("grant_type"); got != "authorization_code" {
		t.Fatal(got)
	}
	if err := r.s.Disconnect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.s.Connection().Connected {
		t.Fatal("still connected")
	}
}

func TestNotConnectedWhileOff(t *testing.T) {
	r := newRig(t, `{"google":{"client_id":"cid","client_secret":"sec","refresh_token":"rt","account":"a@b.c"},"extensions":{"disabled":["google"]}}`)
	if _, err := r.s.AccessToken(context.Background()); err == nil || err.(*Error).Code != "not_connected" {
		t.Fatal(err)
	}
	if env := DocsMCPEnv(nil, r.store.Get()); len(env) != 0 {
		t.Fatal(env)
	}
}

func TestDocsMCPEnvFillsOnlyBlanks(t *testing.T) {
	r := newRig(t, connected)
	env := DocsMCPEnv(map[string]string{"GOOGLE_CLIENT_ID": "own"}, r.store.Get())
	if _, has := env["GOOGLE_CLIENT_ID"]; has || env["GOOGLE_CLIENT_SECRET"] != "sec" {
		t.Fatal(env)
	}
}

func readAt(t *testing.T, d *sql.DB, threadID string) *int64 {
	var at *int64
	if err := d.QueryRow(`SELECT read_at FROM gmail_thread WHERE thread_id = ?`, threadID).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

func TestFetchIncrementalReadStateAndPrune(t *testing.T) {
	r := newRig(t, connected)
	now := time.Now().UnixMilli()
	r.g.threads["t1"] = map[string]any{"id": "t1", "historyId": "1", "messages": []any{msg("m1", "Grace <grace@example.com>", now, true, "hi")}}
	r.g.threads["t2"] = map[string]any{"id": "t2", "historyId": "1", "messages": []any{msg("n1", "Ops <ops@example.com>", now, false, "fyi")}}
	var logs []string
	logf := func(s string) { logs = append(logs, s) }
	if err := r.s.Fetch(context.Background(), logf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "gmail: 2 listed, 2 new, 0 updated, 0 pruned") {
		t.Fatal(logs)
	}
	if readAt(t, r.db, "t1") != nil || readAt(t, r.db, "t2") == nil {
		t.Fatal("read state not mirrored from UNREAD")
	}
	// A quiet pass costs no threads.get.
	gets := r.g.gets
	_ = r.s.Fetch(context.Background(), nil)
	if r.g.gets != gets {
		t.Fatal("unchanged historyId re-read")
	}
	// The user's OWN reply moves t2 without re-opening it; somebody else's new mail does.
	r.g.threads["t2"] = map[string]any{"id": "t2", "historyId": "2", "messages": []any{
		msg("n1", "Ops <ops@example.com>", now, false, "fyi"), msg("n2", "robin@example.com", now+1000, false, "ok")}}
	_ = r.s.Fetch(context.Background(), nil)
	if readAt(t, r.db, "t2") == nil {
		t.Fatal("own mail re-opened the thread")
	}
	r.g.threads["t2"] = map[string]any{"id": "t2", "historyId": "3", "messages": []any{
		msg("n1", "Ops <ops@example.com>", now, false, "fyi"), msg("n2", "robin@example.com", now+1000, false, "ok"),
		msg("n3", "Ops <ops@example.com>", now+2000, false, "again")}}
	_ = r.s.Fetch(context.Background(), nil)
	if readAt(t, r.db, "t2") != nil {
		t.Fatal("new mail from someone else must re-open")
	}
	// Retention is by fetched_at.
	if _, err := r.db.Exec(`UPDATE gmail_thread SET fetched_at = 0 WHERE thread_id = 't1'`); err != nil {
		t.Fatal(err)
	}
	logs = nil
	_ = r.s.Fetch(context.Background(), logf)
	if !strings.Contains(strings.Join(logs, "\n"), "1 pruned") {
		t.Fatal(logs)
	}
}

func TestFetchNotConnectedIsQuiet(t *testing.T) {
	r := newRig(t, "")
	var logs []string
	if err := r.s.Fetch(context.Background(), func(s string) { logs = append(logs, s) }); err != nil || logs[0] != "gmail: not connected — nothing to fetch" {
		t.Fatal(err, logs)
	}
}

func TestSendThroughTheBufferAndRetryOn401(t *testing.T) {
	r := newRig(t, connected)
	r.g.unauth = 1
	id, _, err := r.s.Queue.Enqueue(outbound.GmailInput{ThreadID: "t9", ToAddr: `"Hopper, Grace" <grace@example.com>`, Subject: "Re: x", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if !r.s.Queue.Approve(context.Background(), id) {
		row, _ := r.s.Queue.Get(id)
		t.Fatalf("not sent: %+v %v", row, *row.Error)
	}
	if len(r.g.sent) != 1 || r.g.sent[0]["threadId"] != "t9" {
		t.Fatal(r.g.sent)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(r.g.sent[0]["raw"])
	if !strings.Contains(string(raw), `To: "Hopper, Grace" <grace@example.com>`) || !strings.Contains(string(raw), "From: robin@example.com") {
		t.Fatal(string(raw))
	}
	row, _ := r.s.Queue.Get(id)
	if row.Status != "sent" || row.SentMessageID == nil || *row.SentMessageID != "sent-1" {
		t.Fatalf("%+v", row)
	}
}

func TestSendNotConnectedRecordedOnRow(t *testing.T) {
	r := newRig(t, "")
	id, _, _ := r.s.Queue.Enqueue(outbound.GmailInput{ThreadID: "t", ToAddr: "a@b.c", Subject: "s", Text: "x"})
	r.s.Queue.Approve(context.Background(), id)
	row, _ := r.s.Queue.Get(id)
	if row.Status != "failed" || row.Error == nil || !strings.Contains(*row.Error, "not_connected") {
		t.Fatalf("%+v", row)
	}
}

func TestDrive(t *testing.T) {
	r := newRig(t, connected)
	if n, _ := r.s.DriveName(context.Background(), "doc1"); n != "Q4 plan" {
		t.Fatal(n)
	}
	if n, _ := r.s.DriveName(context.Background(), "missing"); n != "" {
		t.Fatal(n)
	}
	if id, err := r.s.CopyDrive(context.Background(), "doc1", "copy"); err != nil || id != "copy-1" {
		t.Fatal(id, err)
	}
	if _, err := r.s.CopyDrive(context.Background(), "locked", "copy"); err == nil || !strings.Contains(err.Error(), "Re-run Connect") {
		t.Fatal(err)
	}
}

func insertThread(t *testing.T, d *sql.DB, threadID string, msgs []Message) int64 {
	res, err := d.Exec(`INSERT INTO gmail_thread (thread_id, history_id, subject, link, created_at, fetched_at, messages)
    VALUES (?, '1', 'Q4 plan', 'https://mail.example/t', 1, 1, ?)`, threadID, marshalMessages(msgs))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

// A pending `reply` item the user answered in Gmail themselves closes; nothing else does. Message
// dates are epoch MILLIseconds, action_item.created_at is seconds — the fallback when the asking
// message aged out of the thread.
func TestSweepRepliedClosesOnlyAnswered(t *testing.T) {
	r := newRig(t, connected)
	grace := &Address{Email: "grace@example.com"}
	me := &Address{Email: "robin@example.com"}
	const T = int64(1_792_670_400_000) // the ask, in ms
	for _, c := range []struct {
		name    string
		msgs    []Message
		ask     string
		created int64 // the item's created_at, seconds
		closed  bool
	}{
		{"my reply after the ask", []Message{{ID: "m1", From: grace, Date: T}, {ID: "m2", From: me, Mine: true, Date: T + 60_000}}, "m1", T / 1000, true},
		{"my message from BEFORE the ask", []Message{{ID: "m0", From: me, Mine: true, Date: T - 60_000}, {ID: "m1", From: grace, Date: T}}, "m1", T / 1000, false},
		{"somebody else's later message", []Message{{ID: "m1", From: grace, Date: T}, {ID: "m2", From: grace, Date: T + 60_000}}, "m1", T / 1000, false},
		{"an aged-out ask falls back to created_at: mine from before", []Message{{ID: "m9", From: me, Mine: true, Date: T - 60_000}}, "gone", T / 1000, false},
		{"an aged-out ask falls back to created_at: mine from after", []Message{{ID: "m9", From: me, Mine: true, Date: T + 60_000}}, "gone", T / 1000, true},
	} {
		row := insertThread(t, r.db, c.name, c.msgs)
		res, err := r.db.Exec(`INSERT INTO action_item (kind, title, detail, source, source_ref, created_at) VALUES ('reply', 't', 'd', 'gmail', ?, ?)`,
			fmt.Sprintf("%d:%s", row, c.ask), c.created)
		if err != nil {
			t.Fatal(err)
		}
		item, _ := res.LastInsertId()
		if _, err := r.s.SweepReplied(context.Background()); err != nil {
			t.Fatal(err)
		}
		var status string
		_ = r.db.QueryRow(`SELECT status FROM action_item WHERE id = ?`, item).Scan(&status)
		if (status != "pending") != c.closed {
			t.Errorf("%s: status %q, closed want %v", c.name, status, c.closed)
		}
	}
}

func TestProposeAsksTheFlowAndPinsTheMessage(t *testing.T) {
	r := newRig(t, `{"google":{"account":"robin@example.com"},"gmail":{"action_items_from":"example.com"}}`)
	grace := &Address{Email: "grace@example.com"}
	now := time.Now().UnixMilli()
	id := insertThread(t, r.db, "a", []Message{{ID: "m1", From: grace, Date: now, Text: "can you confirm?"}})
	var asked flows.Values
	r.s.RunFlow = func(_ context.Context, builtin string, v flows.Values) map[string]flows.Values {
		asked = v
		return map[string]flows.Values{"propose": {"text": `{"items":[{"kind":"task","title":"Confirm the retry budget","detail":"Grace asked","message":1}]}`}}
	}
	var logs []string
	if err := r.s.propose(context.Background(), []int64{id}, []int64{id}, func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(asked["email_thread"], "[1] grace@example.com") || asked["thread_id"] != fmt.Sprint(id) {
		t.Fatal(asked)
	}
	var ref, ts string
	if err := r.db.QueryRow(`SELECT source_ref FROM action_item WHERE source = 'gmail'`).Scan(&ref); err != nil || ref != fmt.Sprintf("%d:m1", id) {
		t.Fatal(ref, err, logs)
	}
	_ = r.db.QueryRow(`SELECT proposed_ts FROM gmail_thread WHERE id = ?`, id).Scan(&ts)
	if ts != fmt.Sprint(now/1000) {
		t.Fatal(ts)
	}
	// Asked once: a second pass over the same, unmoved thread spends nothing.
	asked = nil
	_ = r.s.propose(context.Background(), []int64{id}, nil, func(string) {})
	if asked != nil {
		t.Fatal("re-asked an unmoved thread")
	}
}

func TestShouldAsk(t *testing.T) {
	now := int64(1_800_000_000)
	p := func(s string) *string { return &s }
	for _, c := range []struct {
		newest     int64
		proposed   *string
		discovered bool
		want       bool
	}{
		{0, nil, true, false}, {5, nil, true, true}, {now - 10, p(fmt.Sprint(now - 10)), false, false},
		{now - 10, p(fmt.Sprint(now - 20)), false, true}, {now - 90000, nil, false, false}, {now - 10, nil, false, true},
	} {
		if got := shouldAsk(c.newest, c.proposed, c.discovered, now); got != c.want {
			t.Errorf("%+v → %v", c, got)
		}
	}
}

func TestSearchParamKeepsWhatGoDrops(t *testing.T) {
	if v, ok := searchParam("limit=2&ids=1;DROP", "ids"); !ok || v != "1;DROP" {
		t.Fatal(v, ok)
	}
	if v, ok := searchParam("ids=1%2C2&ids=3", "ids"); !ok || v != "3" {
		t.Fatal(v)
	}
	if _, ok := searchParam("idsx=1", "ids"); ok {
		t.Fatal("prefix matched")
	}
}
