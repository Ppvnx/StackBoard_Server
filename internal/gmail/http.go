package gmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/outbound"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Register mounts /api/v2/gmail (the feed, the connection, the outbound buffer's routes),
// POST /api/v2/google/mcp-auth and the shared Google OAuth callback.
func Register(mux *http.ServeMux, s *Service) {
	h := api.Handle
	mux.HandleFunc("GET /api/v2/gmail/connection", h(func(*http.Request) (any, error) { return s.Connection(), nil }))
	mux.HandleFunc("DELETE /api/v2/gmail/connection", h(func(r *http.Request) (any, error) {
		if err := s.Disconnect(r.Context()); err != nil {
			return nil, err
		}
		return s.Connection(), nil
	}))
	mux.HandleFunc("POST /api/v2/gmail/connection/url", h(func(*http.Request) (any, error) {
		u, err := s.ConnectURL()
		if err != nil {
			return nil, conflict(err)
		}
		return map[string]string{"url": u}, nil
	}))
	mux.HandleFunc("GET /api/v2/gmail/threads", h(s.listThreads))
	mux.HandleFunc("POST /api/v2/gmail/threads/fetch", h(func(r *http.Request) (any, error) {
		var body struct {
			Query string `json:"query"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		ids, err := s.FetchQuery(r.Context(), api.JSTrim(body.Query))
		if err != nil {
			return nil, conflict(err)
		}
		rows, err := s.GetMany(ids)
		if err != nil {
			return nil, err
		}
		return api.PagedCollection[threadWire]{Items: presentThreads(rows)}, nil
	}))
	mux.HandleFunc("POST /api/v2/gmail/threads/refresh", h(s.refresh))
	mux.HandleFunc("POST /api/v2/gmail/threads/read-all", h(func(*http.Request) (any, error) {
		n, err := s.MarkAllRead()
		return map[string]int64{"marked_read": n}, err
	}))
	mux.HandleFunc("GET /api/v2/gmail/threads/{id}", h(func(r *http.Request) (any, error) {
		t, err := s.mustThread(r)
		if err != nil {
			return nil, err
		}
		return presentThread(*t), nil
	}))
	mux.HandleFunc("PATCH /api/v2/gmail/threads/{id}", h(func(r *http.Request) (any, error) {
		t, err := s.mustThread(r)
		if err != nil {
			return nil, err
		}
		var body struct {
			Read *bool `json:"read"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		if body.Read != nil {
			if err := s.MarkRead(t.ID, *body.Read); err != nil {
				return nil, err
			}
		}
		if t, err = s.mustThread(r); err != nil {
			return nil, err
		}
		return presentThread(*t), nil
	}))
	mux.HandleFunc("POST /api/v2/gmail/threads/{id}/replies", h(s.compose))
	mux.HandleFunc("POST /api/v2/gmail/enqueue", h(s.enqueue))
	mux.HandleFunc("GET /api/v2/gmail/queue", h(func(*http.Request) (any, error) {
		rows, err := s.Queue.Pending()
		if err != nil {
			return nil, err
		}
		return api.Items(presentSent(rows)), nil
	}))
	mux.HandleFunc("GET /api/v2/gmail/sent", h(func(r *http.Request) (any, error) {
		p, err := api.ParsePageParams(r)
		if err != nil {
			return nil, err
		}
		c, err := parseCursor(p.Cursor)
		if err != nil {
			return nil, err
		}
		var before *outbound.Cursor
		if c != nil {
			before = &outbound.Cursor{CreatedAt: c.CreatedAt, ID: c.ID}
		}
		rows, err := s.Queue.List(p.Limit+1, before)
		if err != nil {
			return nil, err
		}
		pg := api.Page(rows, p.Limit, func(r outbound.GmailRow) string { return rowCursor(r.CreatedAt, r.ID) })
		return api.PagedCollection[sentWire]{Items: presentSent(pg.Items), NextCursor: pg.NextCursor}, nil
	}))
	mux.HandleFunc("POST /api/v2/gmail/queue/{id}/approve", h(func(r *http.Request) (any, error) {
		return s.decide(r, func(id int64) { s.Queue.Approve(r.Context(), id) })
	}))
	mux.HandleFunc("POST /api/v2/gmail/queue/{id}/cancel", h(func(r *http.Request) (any, error) {
		return s.decide(r, func(id int64) { s.Queue.Cancel(id) })
	}))
	mux.HandleFunc("POST /api/v2/google/mcp-auth", h(func(r *http.Request) (any, error) {
		res, err := s.AuthorizeDocsMCP(r.Context())
		if err != nil {
			return nil, conflict(err)
		}
		return res, nil
	}))
	mux.HandleFunc("GET /api/google/oauth/callback", s.callback)
}

// conflict is gmailConflict: a Gmail error as a 409 naming the fix.
func conflict(err error) error {
	var g *Error
	if !errors.As(err, &g) {
		return api.Conflict(err.Error())
	}
	switch g.Code {
	case "not_connected":
		return api.Conflict("Gmail is not connected — connect it on Settings → Google")
	case "not_configured":
		return api.Conflict("set the Google OAuth client id and secret on Settings → Google first")
	case "invalid_grant":
		return api.Conflict("Google no longer accepts the stored token — reconnect on Settings → Google")
	}
	return api.Conflict("gmail rejected the call: " + g.Message)
}

func (s *Service) mustThread(r *http.Request) (*Thread, error) {
	id, err := api.PathID(r, "id", "email thread")
	if err != nil {
		return nil, err
	}
	t, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, api.NotFound(fmt.Sprintf("email thread %d", id))
	}
	return t, nil
}

// ── wire ──────────────────────────────────────────────────────────────────

// WireMessage is gmailMessageSchema: the stored message minus message_id and reply_to.
type WireMessage struct {
	ID      string    `json:"id"`
	From    *Address  `json:"from"`
	To      []Address `json:"to"`
	Cc      []Address `json:"cc"`
	Subject string    `json:"subject"`
	Date    int64     `json:"date"`
	Snippet string    `json:"snippet"`
	Text    string    `json:"text"`
	HTML    *string   `json:"html"`
	Unread  bool      `json:"unread"`
	Mine    bool      `json:"mine"`
}

type threadWire struct {
	ID        int64         `json:"id"`
	ThreadID  string        `json:"thread_id"`
	Subject   string        `json:"subject"`
	Snippet   string        `json:"snippet"`
	Link      string        `json:"link"`
	CreatedAt int64         `json:"created_at"`
	FetchedAt int64         `json:"fetched_at"`
	ReadAt    *int64        `json:"read_at"`
	Messages  []WireMessage `json:"messages"`
}

func nonNil(a []Address) []Address {
	if a == nil {
		return []Address{}
	}
	return a
}

func presentThread(t Thread) threadWire {
	msgs := Messages(t.Messages)
	wire := make([]WireMessage, len(msgs))
	for i, m := range msgs {
		wire[i] = WireMessage{m.ID, m.From, nonNil(m.To), nonNil(m.Cc), m.Subject, m.Date, m.Snippet, m.Text, m.HTML, m.Unread, m.Mine}
	}
	return threadWire{t.ID, t.ThreadID, t.Subject, t.Snippet, t.Link, api.Ms(t.CreatedAt), api.Ms(t.FetchedAt), api.MsOrNull(t.ReadAt), wire}
}

func presentThreads(rows []Thread) []threadWire {
	out := make([]threadWire, len(rows))
	for i, t := range rows {
		out[i] = presentThread(t)
	}
	return out
}

type sentWire struct {
	ID            int64   `json:"id"`
	TaskID        *int64  `json:"task_id"`
	ThreadRowID   *int64  `json:"thread_row_id"`
	ThreadID      string  `json:"thread_id"`
	InReplyTo     *string `json:"in_reply_to"`
	ToAddr        string  `json:"to_addr"`
	Subject       string  `json:"subject"`
	Text          string  `json:"text"`
	Link          string  `json:"link"`
	SentMessageID *string `json:"sent_message_id"`
	Status        string  `json:"status"`
	FireAt        *int64  `json:"fire_at"`
	Error         *string `json:"error"`
	CreatedAt     int64   `json:"created_at"`
}

func presentSentRow(r outbound.GmailRow) sentWire {
	return sentWire{r.ID, r.TaskID, r.ThreadRowID, r.ThreadID, r.InReplyTo, r.ToAddr, r.Subject, r.Text, r.Link,
		r.SentMessageID, r.Status, api.MsOrNull(r.FireAt), r.Error, api.Ms(r.CreatedAt)}
}

func presentSent(rows []outbound.GmailRow) []sentWire {
	out := make([]sentWire, len(rows))
	for i, r := range rows {
		out[i] = presentSentRow(r)
	}
	return out
}

// rowCursor / parseCursor are rowCursor / parseRowCursor: "<created_at secs>.<id>".
func rowCursor(createdAt, id int64) string { return fmt.Sprintf("%d.%d", createdAt, id) }

func parseCursor(c *string) (*Cursor, error) {
	if c == nil {
		return nil, nil
	}
	dot := strings.LastIndex(*c, ".")
	bad := func() error {
		q, _ := json.Marshal(*c)
		return api.Invalid("invalid cursor: "+string(q), nil)
	}
	if dot < 0 {
		return nil, bad()
	}
	a, b := api.JSNumber((*c)[:dot]), api.JSNumber((*c)[dot+1:])
	if !isInt(a) || !isInt(b) {
		return nil, bad()
	}
	return &Cursor{int64(a), int64(b)}, nil
}

func isInt(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) && f == math.Trunc(f) }

var idsRe = regexp.MustCompile(`^\d+(,\d+)*$`)

// listThreads is GET /api/v2/gmail/threads: ?ids= is just those rows, one page; else a keyset page.
func (s *Service) listThreads(r *http.Request) (any, error) {
	q := api.NewQuery(r)
	limit, _ := q.Int("limit", api.IntRule{Min: api.I(1), Max: api.I(500), Default: api.I(100)})
	cursor, hasCursor := q.String("cursor", 0)
	details := []any{}
	for _, is := range q.Issues() {
		details = append(details, is)
	}
	ids, hasIDs := searchParam(r.URL.RawQuery, "ids")
	if hasIDs && !idsRe.MatchString(ids) {
		details = append(details, regexIssue{"string", "invalid_format", "regex", `/^\d+(,\d+)*$/`, []string{"ids"},
			`Invalid string: must match pattern /^\d+(,\d+)*$/`})
	}
	if len(details) > 0 {
		return nil, api.Invalid("bad query parameters", details)
	}
	if hasIDs {
		var list []int64
		for i, p := range strings.Split(ids, ",") {
			if i == 500 {
				break
			}
			n, _ := strconv.ParseInt(p, 10, 64)
			list = append(list, n)
		}
		rows, err := s.GetMany(list)
		if err != nil {
			return nil, err
		}
		return api.PagedCollection[threadWire]{Items: presentThreads(rows)}, nil
	}
	var cp *string
	if hasCursor {
		cp = &cursor
	}
	c, err := parseCursor(cp)
	if err != nil {
		return nil, err
	}
	rows, err := s.List(int(limit)+1, c)
	if err != nil {
		return nil, err
	}
	pg := api.Page(rows, int(limit), func(t Thread) string { return rowCursor(t.CreatedAt, t.ID) })
	return api.PagedCollection[threadWire]{Items: presentThreads(pg.Items), NextCursor: pg.NextCursor}, nil
}

// searchParam is URLSearchParams' last value for key: Go's own query parser DROPS a pair holding a
// semicolon (`ids=1;DROP`), which must reach the regex and be refused, not vanish.
func searchParam(raw, key string) (string, bool) {
	val, found := "", false
	for _, pair := range strings.Split(raw, "&") {
		k, v, _ := strings.Cut(pair, "=")
		if k, err := url.QueryUnescape(k); err != nil || k != key {
			continue
		}
		if d, err := url.QueryUnescape(v); err == nil {
			v = d
		}
		val, found = v, true
	}
	return val, found
}

// regexIssue is zod's raw issue for a failed .regex().
type regexIssue struct {
	Origin  string   `json:"origin"`
	Code    string   `json:"code"`
	Format  string   `json:"format"`
	Pattern string   `json:"pattern"`
	Path    []string `json:"path"`
	Message string   `json:"message"`
}

// refresh is POST /threads/refresh: a click is told what a schedule is not — 409 while disconnected,
// the cron run's own error as a 500 — then the first page.
func (s *Service) refresh(r *http.Request) (any, error) {
	if !s.Connection().Connected {
		return nil, conflict(gErr("not_connected"))
	}
	if s.RunNow != nil {
		if status, log := s.RunNow(r.Context(), "builtin:gmail-fetch"); status == "failed" {
			return nil, &api.Error{Code: api.CodeInternal, Message: cronErrorHint(log)}
		}
	} else if err := s.Fetch(r.Context(), nil); err != nil {
		return nil, err
	}
	p, err := api.ParsePageParams(r)
	if err != nil {
		return nil, errors.New(err.Error()) // gmailThreadsQuery.parse throws: a 500, as in TS
	}
	rows, err := s.List(p.Limit+1, nil)
	if err != nil {
		return nil, err
	}
	pg := api.Page(rows, p.Limit, func(t Thread) string { return rowCursor(t.CreatedAt, t.ID) })
	return api.PagedCollection[threadWire]{Items: presentThreads(pg.Items), NextCursor: pg.NextCursor}, nil
}

func cronErrorHint(log string) string {
	var lines []string
	for _, l := range strings.Split(log, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], "[cron] error:") {
			return strings.TrimSpace(strings.TrimPrefix(lines[i], "[cron] error:"))
		}
	}
	if len(lines) == 0 {
		return "refresh failed"
	}
	return lines[len(lines)-1]
}

// enqueueReply parks one reply to thread behind the buffer: to the newest message that is not the
// user's own (Reply-To, else From). Answers the row id and the To: header.
func (s *Service) enqueueReply(t *Thread, taskID *int64, text string) (int64, string, error) {
	msgs := Messages(t.Messages)
	answering := Answering(msgs)
	to := ReplyRecipients(answering)
	if len(to) == 0 {
		return 0, "", api.Invalid("that thread has no address to reply to", nil)
	}
	toAddr := JoinAddresses(to)
	var inReplyTo *string
	if answering != nil {
		inReplyTo = answering.MessageID
	}
	rowID := t.ID
	id, _, err := s.Queue.Enqueue(outbound.GmailInput{TaskID: taskID, ThreadRowID: &rowID, ThreadID: t.ThreadID,
		InReplyTo: inReplyTo, ToAddr: toAddr, Subject: ReplySubject(t.Subject), Text: text, Link: t.Link})
	return id, toAddr, err
}

// compose is the composer's POST /threads/{id}/replies: a queue and, with send_now, an approve —
// the same one code path to Gmail as an agent's email_post.
func (s *Service) compose(r *http.Request) (any, error) {
	t, err := s.mustThread(r)
	if err != nil {
		return nil, err
	}
	var body struct {
		Text    string `json:"text"`
		SendNow bool   `json:"send_now"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	id, _, err := s.enqueueReply(t, nil, body.Text)
	if err != nil {
		return nil, err
	}
	sent := body.SendNow && s.Queue.Approve(r.Context(), id)
	row, err := s.Queue.Get(id)
	if err != nil || row == nil {
		return nil, errors.New("the queued reply vanished")
	}
	return map[string]any{"queued_send": presentSentRow(*row), "sent": sent}, nil
}

var digits = regexp.MustCompile(`^\d+$`)

// enqueue is the email_post MCP tool's door: it names a THREAD, never an address.
func (s *Service) enqueue(r *http.Request) (any, error) {
	var body struct {
		Cwd    *string         `json:"cwd"`
		Thread json.RawMessage `json:"thread"`
		Text   string          `json:"text"`
	}
	if err := api.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	task := s.callingTask(r.Context(), r, body.Cwd)
	var shown string
	n := math.NaN()
	var asString string
	if json.Unmarshal(body.Thread, &asString) == nil {
		shown, n = asString, api.JSNumber(asString)
	} else if err := json.Unmarshal(body.Thread, &n); err == nil {
		shown = strconv.FormatFloat(n, 'f', -1, 64)
	}
	var t *Thread
	if isInt(n) {
		t, _ = s.Get(int64(n))
	}
	if t == nil {
		return nil, api.Invalid(fmt.Sprintf("no email thread %s — pass the id the kickoff names", shown), nil)
	}
	var taskID *int64
	if task != nil {
		taskID = &task.ID
	}
	_, to, err := s.enqueueReply(t, taskID, body.Text)
	if err != nil {
		return nil, err
	}
	return map[string]any{"queued": true, "to": to}, nil
}

// callingTask is the session's task: ?run= first, else the body's (or the query's) cwd.
func (s *Service) callingTask(ctx context.Context, r *http.Request, bodyCwd *string) *tasks.Task {
	if run := r.URL.Query().Get("run"); digits.MatchString(run) {
		id, _ := strconv.ParseInt(run, 10, 64)
		if rr, err := s.Runs.Get(id); err == nil && rr != nil {
			t, _ := s.Tasks.Get(ctx, rr.TaskID)
			return t
		}
	} // an unknown run falls through to the cwd, as TS does
	cwd := r.URL.Query().Get("cwd")
	if bodyCwd != nil {
		cwd = *bodyCwd
	}
	if cwd == "" {
		return nil
	}
	t, _ := s.Tasks.GetByCwd(ctx, cwd)
	return t
}

// decide is approve / cancel: 404 unknown, 409 unless pending, then the re-read row (a Gmail
// refusal is recorded ON the row, never thrown).
func (s *Service) decide(r *http.Request, act func(id int64)) (any, error) {
	id, err := api.PathID(r, "id", "queued reply")
	if err != nil {
		return nil, err
	}
	row, err := s.Queue.Get(id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, api.NotFound(fmt.Sprintf("queued reply %d", id))
	}
	if row.Status != "pending" {
		return nil, api.Conflict(fmt.Sprintf("queued reply %d is already %s", id, row.Status))
	}
	act(id)
	if again, err := s.Queue.Get(id); err == nil && again != nil {
		row = again
	}
	return presentSentRow(*row), nil
}

// callback is GET /api/google/oauth/callback — a plain page a person closes, for both consents
// that share the one registered redirect (the Email feed's, and Colab's `colab:` state).
func (s *Service) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	oauthErr, code, state := q.Get("error"), q.Get("code"), q.Get("state")
	owner := "google"
	if strings.HasPrefix(state, "colab:") {
		owner = "colab"
	}
	if !s.settings().ExtensionEnabled(owner) && (s.SetupPending == nil || !s.SetupPending(owner)) {
		w.Header().Set("content-type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("Not Found"))
		return
	}
	if owner == "colab" {
		ok, detail := false, "Colab is not available on this host"
		if s.Colab != nil {
			ok, detail = s.Colab(r.Context(), code, state, oauthErr)
		}
		if ok {
			page(w, 200, "Colab connected", detail+" You can close this tab.")
		} else {
			page(w, 400, "Colab was not connected", detail)
		}
		return
	}
	if oauthErr != "" {
		page(w, 400, "Gmail was not connected", "Google answered: "+oauthErr)
		return
	}
	if code == "" {
		page(w, 400, "Gmail was not connected", "No authorization code was returned.")
		return
	}
	account, err := s.CompleteOAuth(r.Context(), code, state)
	if err != nil {
		page(w, 400, "Gmail was not connected", err.Error())
		return
	}
	page(w, 200, "Gmail connected", "StackBoard can now read "+account+". You can close this tab — the Email page refreshes on its own.")
}

// esc is the page's own escaping: & < > only, as TS does.
var esc = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func page(w http.ResponseWriter, status int, title, body string) {
	w.Header().Set("content-type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>%s</title>`+
		`<body style="font:15px system-ui;margin:48px auto;max-width:520px;color:#222">`+
		`<h1 style="font-size:20px">%s</h1><p>%s</p></body>`, esc.Replace(title), esc.Replace(title), esc.Replace(body))
}
