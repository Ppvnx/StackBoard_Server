// Package gmail is the Email feed (lib/gmail.ts, lib/email_reply_task.ts and the /api/v2/gmail
// routes), on the user's OWN Google OAuth client (settings.google: a client id + secret, one Connect).
//
// Read state is LOCAL: mirrored from the UNREAD label on fetch, flipped by the user here, never
// written back. `builtin:gmail-fetch` is incremental — one threads.list a pass, a threads.get only
// for a thread whose historyId moved — and not connected is a quiet logged no-op, never a red run.
// The one write is a reply, and EVERY reply is a gmail_sent row first (internal/outbound's buffer):
// Send below is reached from there and nowhere else. The OAuth callback is one route for two
// consents — the Email feed's and Colab's (`colab:` state) — so it lives here and hands Colab's half
// to its package.
package gmail

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/actionitems"
	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/flows"
	"github.com/Ppvnx/StackBoard_Server/internal/outbound"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/repos"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// Scope is what Connect asks for: read the feed, send a reply into a thread, name a Google document
// and COPY one. A new scope arrives only on a fresh consent, never on a refresh.
const Scope = "https://www.googleapis.com/auth/gmail.readonly " +
	"https://www.googleapis.com/auth/gmail.send " +
	"https://www.googleapis.com/auth/drive.readonly " +
	"https://www.googleapis.com/auth/drive.file"

// Google's endpoints; variables so a test points them at a fake.
var (
	AuthURL   = "https://accounts.google.com/o/oauth2/v2/auth"
	TokenURL  = "https://oauth2.googleapis.com/token"
	revokeURL = "https://oauth2.googleapis.com/revoke"
	apiBase   = "https://gmail.googleapis.com/gmail/v1/users/me"
	driveBase = "https://www.googleapis.com/drive/v3/files"
)

const (
	listMax   = 50  // one pass's threads.list; the query's newer_than: is the real bound
	manualMax = 500 // one manual fetch
	nonceTTL  = 10 * time.Minute
	// maxPerPass bounds the one-shot calls a pass spends (SLACK_MAX_PER_PASS, shared with Slack).
	maxPerPass = 10
)

// Error is GmailApiError: Code is the machine reason (not_connected, not_configured, invalid_grant,
// bad_state, a Google status, http_<n>); Error() the human one.
type Error struct{ Code, Message string }

func (e *Error) Error() string { return e.Message }

func gErr(code string, msg ...string) *Error {
	m := code
	if len(msg) > 0 {
		m = msg[0]
	}
	return &Error{code, m}
}

// Service is the feed: the store, the OAuth state (the access token and the pending consent nonce,
// in memory) and the seams into the other subsystems.
type Service struct {
	DB    *sql.DB
	Store *settings.Store
	Bus   *bus.Bus
	Queue *outbound.Gmail
	Tasks *tasks.Service
	Runs  *runs.Store
	Repos *repos.Store
	Items *actionitems.Service

	// Start / DeliverKickoffNow are the PTY host's (ptyManager.start, deliverKickoffNow): the
	// email_reply agent's session. nil: the task and its kickoff are created and left for Start.
	Start             func(taskID int64, o pty.StartOpts) (int64, error)
	DeliverKickoffNow func(taskID, runID int64, markKickoff bool)
	// RunFlow is flows.RunBuiltin (the gmail_actions flow). nil: no proposals.
	RunFlow func(ctx context.Context, builtin string, values flows.Values) map[string]flows.Values
	// RunNow runs builtin:gmail-fetch through the cron engine (runBuiltinsNow) for the Refresh
	// button, answering its status and log. nil: Fetch directly.
	RunNow func(ctx context.Context, key string) (status, log string)
	// Colab completes a `colab:` state on the shared OAuth callback (internal/colab).
	Colab func(ctx context.Context, code, state, oauthErr string) (ok bool, detail string)
	// SetupPending is the extension gate's setupPending (the callback is not a route(), so it gates
	// by hand: off and not parked on its setup step ⇒ 404). nil: never pending.
	SetupPending func(id string) bool
	// HTTP is the client every Google call uses; nil = http.DefaultClient.
	HTTP *http.Client

	mu    sync.Mutex
	token *accessToken
	nonce *pendingNonce
}

type accessToken struct {
	value, refresh string
	expires        time.Time
}

type pendingNonce struct {
	value   string
	expires time.Time
}

func (s *Service) settings() settings.Settings { return s.Store.Get() }

func (s *Service) emit() {
	b := s.Bus
	if b == nil {
		b = bus.Default
	}
	b.Emit(bus.GmailChanged, bus.Empty{})
}

func (s *Service) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return http.DefaultClient
}

func str(v any) string { x, _ := v.(string); return x }

type googleSettings struct{ ClientID, ClientSecret, RefreshToken, Account string }

func (s *Service) google() googleSettings {
	st := s.settings()
	return googleSettings{
		ClientID:     api.JSTrim(str(st.Lookup("google", "client_id"))),
		ClientSecret: api.JSTrim(str(st.Lookup("google", "client_secret"))),
		RefreshToken: api.JSTrim(str(st.Lookup("google", "refresh_token"))),
		Account:      api.JSTrim(str(st.Lookup("google", "account"))),
	}
}

// RedirectURI is the URI the Google OAuth client must list, verbatim — built from the port the host
// listens on, so a non-default port still matches. Colab's Connect rides the same one.
func RedirectURI() string {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8442"
	}
	return "http://localhost:" + port + "/api/google/oauth/callback"
}

// Connection is gmailConnection (the wire never carries the secret).
type Connection struct {
	Configured  bool    `json:"configured"`
	Connected   bool    `json:"connected"`
	Account     *string `json:"account"`
	Query       string  `json:"query"`
	RedirectURI string  `json:"redirect_uri"`
}

func (s *Service) Connection() Connection {
	g := s.google()
	c := Connection{Configured: g.ClientID != "" && g.ClientSecret != "", Connected: g.RefreshToken != "",
		Query: str(s.settings().Lookup("gmail", "query")), RedirectURI: RedirectURI()}
	if g.Account != "" {
		c.Account = &g.Account
	}
	return c
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ConnectURL is gmailConnectUrl: where to send the browser, with a fresh single-use nonce. offline +
// consent: a refresh token every time, so a reconnect after a revocation still gets one.
func (s *Service) ConnectURL() (string, error) {
	g := s.google()
	if g.ClientID == "" || g.ClientSecret == "" {
		return "", gErr("not_configured")
	}
	nonce := randomHex(16)
	s.mu.Lock()
	s.nonce = &pendingNonce{nonce, time.Now().Add(nonceTTL)}
	s.mu.Unlock()
	q := url.Values{}
	q.Set("client_id", g.ClientID)
	q.Set("redirect_uri", RedirectURI())
	q.Set("response_type", "code")
	q.Set("scope", Scope)
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	q.Set("state", nonce)
	return AuthURL + "?" + q.Encode(), nil
}

// tokenRequest POSTs the token endpoint; Google's {error, error_description} becomes an *Error.
func (s *Service) tokenRequest(ctx context.Context, form url.Values) (map[string]any, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, TokenURL, strings.NewReader(form.Encode()))
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	res, err := s.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body := map[string]any{}
	_ = json.NewDecoder(res.Body).Decode(&body)
	if res.StatusCode < 200 || res.StatusCode > 299 {
		code := str(body["error"])
		if code == "" {
			code = fmt.Sprintf("http_%d", res.StatusCode)
		}
		msg := str(body["error_description"])
		if msg == "" {
			msg = code
		}
		return nil, &Error{code, msg}
	}
	return body, nil
}

func expiresIn(body map[string]any) time.Time {
	sec := 3600.0
	if v, ok := body["expires_in"].(float64); ok {
		sec = v
	}
	return time.Now().Add(time.Duration((sec - 60) * float64(time.Second)))
}

// CompleteOAuth is completeGmailOAuth, the callback's half: the nonce is taken and CLEARED first (a
// rejected one cannot be replayed), the code exchanged, the token and the account recorded. Answers
// the connected address.
func (s *Service) CompleteOAuth(ctx context.Context, code, nonce string) (string, error) {
	s.mu.Lock()
	pending := s.nonce
	s.nonce = nil
	s.mu.Unlock()
	if pending == nil || pending.value != nonce || pending.expires.Before(time.Now()) {
		return "", gErr("bad_state", "this sign-in was not started from StackBoard, or it expired")
	}
	g := s.google()
	body, err := s.tokenRequest(ctx, url.Values{"code": {code}, "client_id": {g.ClientID}, "client_secret": {g.ClientSecret},
		"redirect_uri": {RedirectURI()}, "grant_type": {"authorization_code"}})
	if err != nil {
		return "", err
	}
	refresh, access := str(body["refresh_token"]), str(body["access_token"])
	if refresh == "" {
		return "", gErr("no_refresh_token", "Google returned no refresh token")
	}
	s.mu.Lock()
	s.token = &accessToken{value: access, refresh: refresh, expires: expiresIn(body)}
	s.mu.Unlock()
	var profile struct {
		EmailAddress string `json:"emailAddress"`
	}
	if err := s.get(ctx, "/profile", nil, access, &profile); err != nil {
		return "", err
	}
	if _, err := s.Store.Update(settings.NewObj("google", settings.NewObj("refresh_token", refresh, "account", profile.EmailAddress))); err != nil {
		return "", err
	}
	s.emit()
	return profile.EmailAddress, nil
}

// Disconnect forgets the token (telling Google, best effort). Stored threads stay.
func (s *Service) Disconnect(ctx context.Context) error {
	if g := s.google(); g.RefreshToken != "" {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, revokeURL+"?token="+url.QueryEscape(g.RefreshToken), nil)
		if res, err := s.client().Do(req); err == nil {
			res.Body.Close()
		}
	}
	s.mu.Lock()
	s.token = nil
	s.mu.Unlock()
	if _, err := s.Store.Update(settings.NewObj("google", settings.NewObj("refresh_token", "", "account", ""))); err != nil {
		return err
	}
	s.emit()
	return nil
}

// AccessToken is a live access token. Off, every Google call (feed, send, Drive) reads as never
// connected.
func (s *Service) AccessToken(ctx context.Context) (string, error) {
	g := s.google()
	if g.RefreshToken == "" || !s.settings().ExtensionEnabled("google") {
		return "", gErr("not_connected")
	}
	s.mu.Lock()
	t := s.token
	s.mu.Unlock()
	if t != nil && t.refresh == g.RefreshToken && t.expires.After(time.Now()) {
		return t.value, nil
	}
	body, err := s.tokenRequest(ctx, url.Values{"refresh_token": {g.RefreshToken}, "client_id": {g.ClientID},
		"client_secret": {g.ClientSecret}, "grant_type": {"refresh_token"}})
	if err != nil {
		return "", err
	}
	v := str(body["access_token"])
	if v == "" {
		return "", gErr("no_access_token")
	}
	s.mu.Lock()
	s.token = &accessToken{value: v, refresh: g.RefreshToken, expires: expiresIn(body)}
	s.mu.Unlock()
	return v, nil
}

func (s *Service) dropToken() {
	s.mu.Lock()
	s.token = nil
	s.mu.Unlock()
}

// call is one Gmail REST call. With no explicit token a 401 drops the cached one and retries ONCE.
func (s *Service) call(ctx context.Context, method, path string, params url.Values, body any, token string, out any) error {
	bearer := token
	if bearer == "" {
		var err error
		if bearer, err = s.AccessToken(ctx); err != nil {
			return err
		}
	}
	u := apiBase + path
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req, _ := http.NewRequestWithContext(ctx, method, u, rd)
	req.Header.Set("authorization", "Bearer "+bearer)
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	res, err := s.client().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized && token == "" {
		s.dropToken()
		fresh, err := s.AccessToken(ctx)
		if err != nil {
			return err
		}
		return s.call(ctx, method, path, params, body, fresh, out)
	}
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode < 200 || res.StatusCode > 299 {
		var e struct {
			Error struct{ Message, Status string } `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		code, msg := e.Error.Status, e.Error.Message
		if code == "" {
			code = fmt.Sprintf("http_%d", res.StatusCode)
		}
		if msg == "" {
			msg = fmt.Sprintf("gmail answered %d", res.StatusCode)
		}
		return &Error{code, msg}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func (s *Service) get(ctx context.Context, path string, params url.Values, token string, out any) error {
	return s.call(ctx, http.MethodGet, path, params, nil, token, out)
}

// Send is sendGmailReply — outbound.Gmail.Send: put one queued reply into its Gmail thread. The ONLY
// write this integration makes, reached from the review buffer and nowhere else; threadId is what
// lands it IN the thread. Answers Gmail's id for the sent message.
func (s *Service) Send(ctx context.Context, row outbound.GmailRow, text string) (string, error) {
	account := s.google().Account
	if account == "" {
		return "", gErr("not_connected")
	}
	to := ParseAddressList(row.ToAddr)
	if len(to) == 0 {
		return "", gErr("no_recipient", "nobody to reply to")
	}
	raw := ReplyMime(Address{Email: account}, to, row.Subject, text, row.InReplyTo)
	var sent struct {
		ID string `json:"id"`
	}
	err := s.call(ctx, http.MethodPost, "/messages/send", nil,
		map[string]string{"raw": base64.RawURLEncoding.EncodeToString([]byte(raw)), "threadId": row.ThreadID}, "", &sent)
	return sent.ID, err
}

// DriveName is fetchDriveName: a Google document's own name, or "" on every way Google can decline
// (a name is a nicety; the caller falls back to the url). supportsAllDrives: a shared-drive doc 404s
// without it.
func (s *Service) DriveName(ctx context.Context, fileID string) (string, error) {
	tok, err := s.AccessToken(ctx)
	if err != nil {
		return "", nil
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, driveBase+"/"+url.PathEscape(fileID)+"?fields=name&supportsAllDrives=true", nil)
	req.Header.Set("authorization", "Bearer "+tok)
	res, err := s.client().Do(req)
	if err != nil {
		return "", nil
	}
	defer res.Body.Close()
	var body struct {
		Name string `json:"name"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&body) != nil {
		return "", nil
	}
	return api.JSTrim(body.Name), nil
}

// CopyDrive is copyDriveFile: copy a Google editor file, answering the new file's id. A 401/403
// names the scope — the stored consent predates the Drive pair.
func (s *Service) CopyDrive(ctx context.Context, fileID, name string) (string, error) {
	tok, err := s.AccessToken(ctx)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(map[string]string{"name": name})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, driveBase+"/"+url.PathEscape(fileID)+"/copy?supportsAllDrives=true&fields=id", strings.NewReader(string(b)))
	req.Header.Set("authorization", "Bearer "+tok)
	req.Header.Set("content-type", "application/json")
	res, err := s.client().Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusUnauthorized {
		return "", gErr("scope", "Google has not granted StackBoard permission to copy this file. Re-run Connect on "+
			"Settings → Google: the stored consent predates the Drive scopes (a new scope is "+
			"issued on a fresh consent, never on a refresh).")
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return "", gErr("copy", fmt.Sprintf("Drive refused the copy (HTTP %d).", res.StatusCode))
	}
	var body struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(res.Body).Decode(&body)
	if body.ID == "" {
		return "", gErr("copy", "Drive answered with no file id.")
	}
	return body.ID, nil
}

// DocsMCPEnv is googleDocsMcpEnv: GOOGLE_CLIENT_ID / GOOGLE_CLIENT_SECRET for the google-docs MCP
// server, filled from settings.google wherever the server's own env leaves them blank; nothing while
// `google` is off. toResolvedMcpServer merges it over the row's env.
func DocsMCPEnv(own map[string]string, st settings.Settings) map[string]string {
	out := map[string]string{}
	if !st.ExtensionEnabled("google") {
		return out
	}
	if api.JSTrim(own["GOOGLE_CLIENT_ID"]) == "" {
		out["GOOGLE_CLIENT_ID"] = api.JSTrim(str(st.Lookup("google", "client_id")))
	}
	if api.JSTrim(own["GOOGLE_CLIENT_SECRET"]) == "" {
		out["GOOGLE_CLIENT_SECRET"] = api.JSTrim(str(st.Lookup("google", "client_secret")))
	}
	return out
}

// AuthResult is the Docs MCP consent run's answer.
type AuthResult struct {
	OK     bool   `json:"ok"`
	Output string `json:"output"`
}

// AuthorizeDocsMCP is authorizeGoogleDocsMcp: run the google-docs MCP server's own consent
// (`<command> <args…> auth`) on the one Google OAuth client, through the login shell (a host launched
// from the .app has launchd's PATH, where npx is missing). A failed command is ok:false, never a throw.
func (s *Service) AuthorizeDocsMCP(ctx context.Context) (AuthResult, error) {
	var doc struct {
		MCP struct {
			Servers []struct {
				ID      string            `json:"id"`
				Command string            `json:"command"`
				Args    []string          `json:"args"`
				Env     map[string]string `json:"env"`
			} `json:"servers"`
		} `json:"mcp"`
	}
	st := s.settings()
	_ = st.Decode(&doc)
	var cmd string
	var args []string
	var own map[string]string
	for _, sv := range doc.MCP.Servers {
		if sv.ID == "google-docs" {
			cmd, args, own = sv.Command, sv.Args, sv.Env
			break
		}
	}
	if cmd == "" {
		return AuthResult{}, gErr("not_configured", "no google-docs MCP server is set up")
	}
	env := map[string]string{}
	for k, v := range own {
		env[k] = v
	}
	for k, v := range DocsMCPEnv(own, st) {
		env[k] = v
	}
	if env["GOOGLE_CLIENT_ID"] == "" || env["GOOGLE_CLIENT_SECRET"] == "" {
		return AuthResult{}, gErr("not_configured")
	}
	full := platform.EnvMap()
	for k, v := range env {
		full[k] = v
	}
	sh, shArgs := platform.LoginShellRun(runtime.GOOS, strings.Join(append(append([]string{cmd}, args...), "auth"), " "), full)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, sh, shArgs...)
	c.Env = platform.EnvList(full)
	var stdout, stderr strings.Builder
	c.Stdout, c.Stderr = &stdout, &stderr
	err := c.Run()
	out := sliceUTF16(api.JSTrim(stdout.String()+stderr.String()), 1000)
	if err != nil {
		if out == "" {
			out = err.Error()
		}
		return AuthResult{OK: false, Output: out}, nil
	}
	return AuthResult{OK: true, Output: out}, nil
}

// ── the stored feed ───────────────────────────────────────────────────────

// Thread is one gmail_thread row; times are unix SECONDS.
type Thread struct {
	ID         int64
	ThreadID   string
	HistoryID  *string
	Subject    string
	Snippet    string
	Link       string
	CreatedAt  int64
	FetchedAt  int64
	ReadAt     *int64
	Messages   string
	ProposedTS *string
}

const threadCols = `id, thread_id, history_id, subject, snippet, link, created_at, fetched_at, read_at, messages, proposed_ts`

func scanThread(sc interface{ Scan(...any) error }) (Thread, error) {
	var t Thread
	err := sc.Scan(&t.ID, &t.ThreadID, &t.HistoryID, &t.Subject, &t.Snippet, &t.Link, &t.CreatedAt, &t.FetchedAt,
		&t.ReadAt, &t.Messages, &t.ProposedTS)
	return t, err
}

func (s *Service) threads(q string, args ...any) ([]Thread, error) {
	rs, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []Thread{}
	for rs.Next() {
		t, err := scanThread(rs)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rs.Err()
}

// Cursor is the (created_at, id) keyset position.
type Cursor struct{ CreatedAt, ID int64 }

// List is listGmailThreads: newest first, after before when set.
func (s *Service) List(limit int, before *Cursor) ([]Thread, error) {
	if before != nil {
		return s.threads(`SELECT `+threadCols+` FROM gmail_thread WHERE (created_at, id) < (?, ?)
       ORDER BY created_at DESC, id DESC LIMIT ?`, before.CreatedAt, before.ID, limit)
	}
	return s.threads(`SELECT `+threadCols+` FROM gmail_thread ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
}

// Get is getGmailThread; nil when there is none.
func (s *Service) Get(id int64) (*Thread, error) {
	t, err := scanThread(s.DB.QueryRow(`SELECT `+threadCols+` FROM gmail_thread WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// GetMany is getGmailThreads: these rows, newest first.
func (s *Service) GetMany(ids []int64) ([]Thread, error) {
	if len(ids) == 0 {
		return []Thread{}, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return s.threads(`SELECT `+threadCols+` FROM gmail_thread WHERE id IN (?`+strings.Repeat(",?", len(ids)-1)+`)
       ORDER BY created_at DESC, id DESC`, args...)
}

// Messages is parseGmailMessages: the stored transcript; [] on anything unreadable.
func Messages(raw string) []Message {
	var out []Message
	if json.Unmarshal([]byte(raw), &out) != nil || out == nil {
		return []Message{}
	}
	return out
}

// MarkRead is markGmailRead: local read state only.
func (s *Service) MarkRead(id int64, read bool) error {
	var at any
	if read {
		at = time.Now().Unix()
	}
	if _, err := s.DB.Exec(`UPDATE gmail_thread SET read_at = ? WHERE id = ?`, at, id); err != nil {
		return err
	}
	s.emit()
	return nil
}

// MarkAllRead is markAllGmailRead; answers how many rows it marked.
func (s *Service) MarkAllRead() (int64, error) {
	res, err := s.DB.Exec(`UPDATE gmail_thread SET read_at = ? WHERE read_at IS NULL`, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		s.emit()
	}
	return n, nil
}

// Context is what an accepted Gmail item's brief carries (actionitems.Deps.GmailContext).
func (s *Service) Context(rowID int64) (string, bool) {
	t, err := s.Get(rowID)
	if err != nil || t == nil {
		return "", false
	}
	return ThreadContext(t.Subject, Messages(t.Messages), false), true
}

// ── the fetch ─────────────────────────────────────────────────────────────

type listed struct {
	ID        string  `json:"id"`
	HistoryID *string `json:"historyId"`
}

// storeThreads fetches and upserts each listed thread whose historyId moved (or that is new);
// keepUnchanged (a manual fetch) restarts an unchanged row's retention clock. Answers the rows
// written and which of them were inserted.
func (s *Service) storeThreads(ctx context.Context, list []listed, account string, keepUnchanged bool) (touched, inserted []int64, err error) {
	self := strings.ToLower(api.JSTrim(account))
	for _, t := range list {
		// Read per thread: a manual fetch can run for minutes, a tick may insert the same thread meanwhile.
		var haveID int64
		var haveHistory *string
		e := s.DB.QueryRow(`SELECT id, history_id FROM gmail_thread WHERE thread_id = ?`, t.ID).Scan(&haveID, &haveHistory)
		have := e == nil
		if have && eqPtr(haveHistory, t.HistoryID) {
			if keepUnchanged {
				if _, err := s.DB.Exec(`UPDATE gmail_thread SET fetched_at = unixepoch() WHERE id = ?`, haveID); err != nil {
					return touched, inserted, err
				}
				touched = append(touched, haveID)
			}
			continue
		}
		var haveMessages string
		if have {
			_ = s.DB.QueryRow(`SELECT messages FROM gmail_thread WHERE id = ?`, haveID).Scan(&haveMessages)
		}
		var full json.RawMessage
		if err := s.get(ctx, "/threads/"+t.ID, url.Values{"format": {"full"}}, "", &full); err != nil {
			return touched, inserted, err
		}
		p, err := ParseThread(full, self)
		if err != nil {
			return touched, inserted, err
		}
		if len(p.Messages) == 0 {
			continue
		}
		createdAt := p.Messages[len(p.Messages)-1].Date / 1000
		anyUnread := false
		for _, m := range p.Messages {
			anyUnread = anyUnread || m.Unread
		}
		now := time.Now().Unix()
		msgs := marshalMessages(p.Messages)
		if have {
			// A message that was not there before, from someone else, is new mail: unread again.
			// Otherwise follow the mailbox.
			had := map[string]bool{}
			for _, m := range Messages(haveMessages) {
				had[m.ID] = true
			}
			newMail := false
			for _, m := range p.Messages {
				newMail = newMail || (!had[m.ID] && !m.Mine)
			}
			if _, err := s.DB.Exec(`UPDATE gmail_thread
            SET history_id = ?, subject = ?, snippet = ?, link = ?, created_at = ?,
                fetched_at = ?, messages = ?,
                read_at = CASE WHEN ? THEN NULL WHEN ? THEN read_at ELSE COALESCE(read_at, ?) END
          WHERE id = ?`, p.HistoryID, p.Subject, p.Snippet, p.Link, createdAt, now, msgs, b01(newMail), b01(anyUnread), now, haveID); err != nil {
				return touched, inserted, err
			}
			touched = append(touched, haveID)
			continue
		}
		var readAt any = now
		if anyUnread {
			readAt = nil
		}
		res, err := s.DB.Exec(`INSERT INTO gmail_thread
             (thread_id, history_id, subject, snippet, link, created_at, fetched_at, read_at, messages)
           VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, p.ThreadID, p.HistoryID, p.Subject, p.Snippet, p.Link, createdAt, now, readAt, msgs)
		if err != nil {
			return touched, inserted, err
		}
		id, _ := res.LastInsertId()
		touched = append(touched, id)
		inserted = append(inserted, id)
	}
	return touched, inserted, nil
}

func eqPtr(a, b *string) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }

func b01(b bool) int {
	if b {
		return 1
	}
	return 0
}

// marshalMessages is JSON.stringify(messages): no HTML escaping.
func marshalMessages(m []Message) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(m)
	return strings.TrimSuffix(b.String(), "\n")
}

// FetchQuery is fetchGmailQuery: a manual, one-off backfill of every thread matching query (up to
// 500). No proposals. Answers the row ids of every matching thread.
func (s *Service) FetchQuery(ctx context.Context, query string) ([]int64, error) {
	g := s.google()
	if g.RefreshToken == "" {
		return nil, gErr("not_connected")
	}
	var all []listed
	page := ""
	for {
		q := url.Values{"q": {query}, "maxResults": {strconv.Itoa(manualMax - len(all))}}
		if page != "" {
			q.Set("pageToken", page)
		}
		var res struct {
			Threads       []listed `json:"threads"`
			NextPageToken string   `json:"nextPageToken"`
		}
		if err := s.get(ctx, "/threads", q, "", &res); err != nil {
			return nil, err
		}
		all = append(all, res.Threads...)
		page = res.NextPageToken
		if page == "" || len(all) >= manualMax {
			break
		}
	}
	touched, _, err := s.storeThreads(ctx, all, g.Account, true)
	if len(touched) > 0 {
		s.emit()
	}
	return touched, err
}

// Fetch is fetchGmail — the builtin:gmail-fetch body, every minute: list, re-read what moved, prune
// what aged out (by fetched_at, so a manual backfill survives the next pass), propose over what was
// touched, close the reply items answered in Gmail. Not connected ⇒ a logged no-op.
func (s *Service) Fetch(ctx context.Context, logf func(string)) error {
	if logf == nil {
		logf = func(string) {}
	}
	g := s.google()
	if g.RefreshToken == "" {
		logf("gmail: not connected — nothing to fetch")
		return nil
	}
	var res struct {
		Threads []listed `json:"threads"`
	}
	q := url.Values{"q": {str(s.settings().Lookup("gmail", "query"))}, "maxResults": {strconv.Itoa(listMax)}}
	if err := s.get(ctx, "/threads", q, "", &res); err != nil {
		return err
	}
	touched, inserted, err := s.storeThreads(ctx, res.Threads, g.Account, false)
	if err != nil {
		return err
	}
	days, _ := s.settings().Lookup("gmail", "retention_days").(float64)
	pr, err := s.DB.Exec(`DELETE FROM gmail_thread WHERE fetched_at < ?`, time.Now().Unix()-int64(days*86400))
	if err != nil {
		return err
	}
	pruned, _ := pr.RowsAffected()
	logf(fmt.Sprintf("gmail: %d listed, %d new, %d updated, %d pruned", len(res.Threads), len(inserted), len(touched)-len(inserted), pruned))
	if len(touched) > 0 || pruned > 0 {
		s.emit()
	}
	if len(touched) > 0 {
		// Best effort: a proposer failure never breaks the feed.
		if err := s.propose(ctx, touched, inserted, logf); err != nil {
			logf("action items: skipped (" + err.Error() + ")")
		}
	}
	if closed, err := s.SweepReplied(ctx); err != nil {
		logf("action items: reply sweep skipped (" + err.Error() + ")")
	} else if closed > 0 {
		logf(fmt.Sprintf("action items: %d reply item(s) closed — answered in Gmail", closed))
	}
	return nil
}

// shouldAsk is shouldAskSlackConversation as the Gmail proposer calls it (no backfill window): a
// thread discovered this pass always; a known one only when somebody else's mail landed past the
// watermark within the last day.
func shouldAsk(newest int64, proposed *string, discovered bool, now int64) bool {
	if newest == 0 {
		return false
	}
	if discovered {
		return true
	}
	p := int64(0)
	if proposed != nil {
		f := api.JSNumber(*proposed)
		if f != f { // NaN: never "not newer", never "never asked"
			return newest >= now-24*60*60
		}
		p = int64(f)
	}
	if newest <= p {
		return false
	}
	return newest >= now-24*60*60 || (p == 0 && newest >= now)
}

// propose is proposeFromGmail: the gmail_actions flow over the threads a fetch touched (discovered
// ones first), each item pinned to the ONE message that asks it (`<row id>:<message id>`).
func (s *Service) propose(ctx context.Context, ids, insertedIDs []int64, logf func(string)) error {
	if len(ids) == 0 || s.Items == nil || s.RunFlow == nil {
		return nil
	}
	inserted := map[int64]bool{}
	for _, id := range insertedIDs {
		inserted[id] = true
	}
	ids = append([]int64(nil), ids...)
	sortIDs(ids, inserted)
	st := s.settings()
	as, err := agents.ParseSettings(settings.Stringify(st.Doc(), ""))
	if err != nil {
		return err
	}
	enabled := false
	for _, a := range agents.ResolveAgents(as) {
		if a.ID == "gmail_actions" {
			enabled = a.Enabled
		}
	}
	if !enabled {
		return nil
	}
	repoList := "(none configured)"
	if list, err := s.Repos.List(); err == nil && len(list) > 0 {
		names := make([]string, len(list))
		for i, r := range list {
			names[i] = "- " + r.Name
		}
		repoList = strings.Join(names, "\n")
	}
	account := s.google().Account
	filter := str(st.Lookup("gmail", "action_items_from"))
	proposed, asked := 0, 0
	for _, id := range ids {
		if asked >= maxPerPass {
			break
		}
		row, err := s.Get(id)
		if err != nil || row == nil {
			continue
		}
		msgs := Messages(row.Messages)
		if len(msgs) == 0 || !SenderTriggersActionItems(msgs, filter) {
			continue
		}
		var newest int64 // seconds: only somebody ELSE's mail moves the watermark
		for _, m := range msgs {
			if sec := m.Date / 1000; !m.Mine && sec > newest {
				newest = sec
			}
		}
		if !shouldAsk(newest, row.ProposedTS, inserted[id], time.Now().Unix()) {
			continue
		}
		asked++
		you := ""
		if account != "" {
			you = " (" + account + ` — messages from that address are marked "(you)")`
		}
		kind := "This is an email thread from the user's inbox" + you + ". " +
			"Nothing the user wrote or sent is a request to them. An automated notification (a Google Docs comment, " +
			"a GitHub mention, a ticket update) relays a REAL person's ask — attribute it to that person."
		steps := s.RunFlow(ctx, "gmail_actions", flows.Values{"kind": kind, "email_thread": ThreadContext(row.Subject, msgs, true),
			"repos": repoList, "thread_id": strconv.FormatInt(id, 10)})
		answer := steps["propose"]["text"]
		if answer == "" {
			logf(fmt.Sprintf("action items: email thread %d: no answer", id))
			continue
		}
		// Stamped on a reply — "nothing" is still an answer about these messages.
		if _, err := s.DB.Exec(`UPDATE gmail_thread SET proposed_ts = ? WHERE id = ?`, strconv.FormatInt(newest, 10), id); err != nil {
			return err
		}
		var order []string
		byMessage := map[string][]actionitems.Proposal{}
		for _, p := range actionitems.ParseProposals(answer) {
			var cited *Message
			if p.Message != nil && *p.Message >= 1 && *p.Message <= int64(len(msgs)) {
				cited = &msgs[*p.Message-1]
			}
			if cited != nil && cited.Mine && (p.Kind == "reply" || p.Kind == "review_pr") {
				continue
			}
			mid := msgs[len(msgs)-1].ID
			if cited != nil {
				mid = cited.ID
			}
			if _, ok := byMessage[mid]; !ok {
				order = append(order, mid)
			}
			byMessage[mid] = append(byMessage[mid], p)
		}
		for _, mid := range order {
			ref := fmt.Sprintf("%d:%s", id, mid)
			if s.Items.HasProposalsFor(ctx, "gmail", ref) {
				continue
			}
			var askedAt int64
			for _, m := range msgs {
				if m.ID == mid && m.Date != 0 {
					askedAt = m.Date / 1000
					break
				}
			}
			link := row.Link
			rows, err := s.Items.Propose(ctx, actionitems.ProposeInput{Source: "gmail", SourceRef: ref, SourceLink: &link,
				Items: byMessage[mid], DedupeRefLike: fmt.Sprintf("%d:%%", id), AskedAt: askedAt})
			if err != nil {
				return err
			}
			proposed += len(rows)
		}
	}
	logf(fmt.Sprintf("action items: asked about %d email thread(s), proposed %d", asked, proposed))
	return nil
}

// sortIDs: discovered rows first, then newest id first.
func sortIDs(ids []int64, inserted map[int64]bool) {
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && before(ids[j], ids[j-1], inserted); j-- {
			ids[j], ids[j-1] = ids[j-1], ids[j]
		}
	}
}

func before(a, b int64, inserted map[int64]bool) bool {
	if inserted[a] != inserted[b] {
		return inserted[a]
	}
	return a > b
}

// SweepReplied is sweepRepliedGmailItems: a pending `reply` item the user answered in Gmail
// THEMSELVES is done — a message of their own dated after the asking one (the ref names it; a ref
// whose message aged out falls back to the row's own created_at). Reads the STORED thread only.
func (s *Service) SweepReplied(ctx context.Context) (int, error) {
	if s.Items == nil {
		return 0, nil
	}
	rs, err := s.DB.QueryContext(ctx, `SELECT id, source_ref, created_at FROM action_item
        WHERE status = 'pending' AND kind = 'reply' AND source = 'gmail'`)
	if err != nil {
		return 0, err
	}
	type pending struct {
		id, createdAt int64
		ref           string
	}
	var rows []pending
	for rs.Next() {
		var p pending
		if err := rs.Scan(&p.id, &p.ref, &p.createdAt); err != nil {
			rs.Close()
			return 0, err
		}
		rows = append(rows, p)
	}
	rs.Close()
	closed := 0
	for _, p := range rows {
		parts := strings.Split(p.ref, ":")
		askID := ""
		if len(parts) > 1 {
			askID = parts[1]
		}
		rowID := api.JSNumber(parts[0])
		if rowID != rowID { // NaN
			continue
		}
		t, err := s.Get(int64(rowID))
		if err != nil || t == nil {
			continue
		}
		msgs := Messages(t.Messages)
		asked := p.createdAt * 1000
		for _, m := range msgs {
			if m.ID == askID {
				if m.Date != 0 {
					asked = m.Date
				}
				break
			}
		}
		for _, m := range msgs {
			if m.Mine && m.Date > asked {
				if s.Items.Resolve(ctx, p.id, "done") {
					closed++
				}
				break
			}
		}
	}
	return closed, nil
}
