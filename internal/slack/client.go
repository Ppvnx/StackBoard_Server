// Package slack is lib/slack.ts, lib/slack_activity.ts and lib/slack_queue.ts: the Slack Web API
// client (every request paced), the Activity feed (the every-minute incremental pass), the send queue
// (the review buffer every automated post parks in) and their /api/v2/slack routes.
//
// An empty user token — or the slack extension switched off — short-circuits every call BEFORE any
// network I/O, and nothing is cached on an empty token: the conformance suite exercises every unhappy
// path that way, with no Slack at all.
package slack

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Client is the one Slack client of the process. Pacing and the caches live on it, so build ONE and
// share it: two clients double the effective rate (the 429 backoff is then the only safety net).
type Client struct {
	Settings func() settings.Settings
	DB       *sql.DB // the slack_user cache; nil = in-memory only
	HTTP     *http.Client
	// API is the Web API base ("" = https://slack.com/api/). Tests point it at a stand-in.
	API string

	mu        sync.Mutex
	pace      map[string]float64 // method → epoch ms of the slot most recently claimed
	team      *tokenVal[*string]
	self      *selfID
	teammates *teammates
	subteams  *tokenVal[map[string]string]
	emoji     *tokenVal[[]Emoji]
	users     map[string]UserInfo
	statuses  *statusSweep
	unpaced   bool // tests only: a stand-in Slack has no rate limit to respect
}

type tokenVal[T any] struct {
	token string
	val   T
}

type selfID struct {
	token          string
	userID, handle *string
}

type statusSweep struct {
	token string
	at    time.Time
	by    map[string]Status
	ids   map[string]string // lowercased mention key (username, or display/real name sans spaces) → user id
}

type teammates struct {
	token   string
	at      time.Time
	members []Member
}

// APIError is SlackApiError: a Web API call that came back {ok:false}; Code is Slack's `error`.
type APIError struct{ Code string }

func (e *APIError) Error() string { return "slack: " + e.Code }

// IsCode reports whether err is a Slack rejection with code.
func IsCode(err error, code string) bool {
	var e *APIError
	return errors.As(err, &e) && e.Code == code
}

// View is the slice of settings.json this package reads — fresh on every call (tests PATCH and
// expect the next call to see it).
type View struct {
	UserToken                string            `json:"user_token"`
	BotToken                 string            `json:"bot_token"`
	OAuthBrokerURL           string            `json:"oauth_broker_url"`
	DefaultChannel           string            `json:"default_channel"`
	ChannelOverrides         map[string]string `json:"channel_overrides"`
	AgentPostSuffix          string            `json:"agent_post_suffix"`
	SendDelayMinutes         *float64          `json:"send_delay_minutes"`
	SendOnTimeout            string            `json:"send_on_timeout"`
	MessageTemplate          string            `json:"message_template"`
	ReaskMessageTemplate     string            `json:"reask_message_template"`
	AskReviewCommentTemplate string            `json:"ask_review_comment_template"`
	ReviewWorkflows          json.RawMessage   `json:"review_workflows"`
	Activity                 struct {
		DMCount            float64  `json:"dm_count"`
		FetchDays          float64  `json:"fetch_days"`
		RetentionDays      float64  `json:"retention_days"`
		ExcludeAppDMs      bool     `json:"exclude_app_dms"`
		UsergroupWhitelist []string `json:"usergroup_whitelist"`
		UsergroupBlacklist []string `json:"usergroup_blacklist"`
		Channels           []string `json:"channels"`
	} `json:"activity"`
}

// ViewOf decodes s's `slack` group (a field of the wrong type reads as its zero value).
func ViewOf(s settings.Settings) View {
	var v View
	if raw := s.Lookup("slack"); raw != nil {
		_ = json.Unmarshal(settings.Stringify(raw, ""), &v)
	}
	return v
}

func (c *Client) settings() settings.Settings {
	if c.Settings == nil {
		return settings.Settings{}
	}
	return c.Settings()
}

// View is the current `slack` settings group.
func (c *Client) View() View { return ViewOf(c.settings()) }

// Enabled is extensionEnabled("slack").
func (c *Client) Enabled() bool { return c.settings().ExtensionEnabled("slack") }

// Token is slackToken(): the user token, "" while the slack extension is off.
func (c *Client) Token() string {
	s := c.settings()
	if !s.ExtensionEnabled("slack") {
		return ""
	}
	return api.JSTrim(ViewOf(s).UserToken)
}

func (c *Client) base() string {
	if c.API != "" {
		return strings.TrimSuffix(c.API, "/") + "/"
	}
	return "https://slack.com/api/"
}

var defaultHTTP = &http.Client{Timeout: 60 * time.Second}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTP
}

func sleep(ctx context.Context, ms float64) error {
	if ms <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(time.Duration(ms * float64(time.Millisecond)))
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func nowMs() float64 { return float64(time.Now().UnixMilli()) }

func (c *Client) claim(method string) float64 {
	if c.unpaced {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pace == nil {
		c.pace = map[string]float64{}
	}
	return ClaimSlot(c.pace, method, nowMs())
}

func (c *Client) backoff(method, retryAfter string) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pace == nil {
		c.pace = map[string]float64{}
	}
	return Backoff(c.pace, method, retryAfter, nowMs())
}

// response is a fetched answer: its status and its body, read whole.
type response struct {
	status int
	body   []byte
}

func (r response) ok() bool { return r.status >= 200 && r.status < 300 }

// decode is `await res.json().catch(() => ({}))`: a body that is not JSON reads as {}.
func (r response) decode(v any) bool { return json.Unmarshal(r.body, v) == nil }

// fetch is slackFetch: EVERY Slack request goes through here — paced to the method's documented rate
// limit, and on a 429 the method's whole queue backs off past retry-after before a retry (at most
// Retry429, then the 429 is handed back). The body is re-sent from bytes on each attempt.
//
// ponytail: limits are per workspace+method and this process is the token's only client, so the
// state needs no cross-process coordination; a second host sharing the token leans on the backoff.
func (c *Client) fetch(ctx context.Context, method, rawURL string, header http.Header, body []byte) (response, error) {
	m := MethodOf(rawURL)
	for attempt := 0; ; attempt++ {
		if err := sleep(ctx, c.claim(m)); err != nil {
			return response{}, err
		}
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
		if err != nil {
			return response{}, err
		}
		for k, v := range header {
			req.Header[k] = v
		}
		res, err := c.http().Do(req)
		if err != nil {
			return response{}, err
		}
		b, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			return response{}, err
		}
		if res.StatusCode != http.StatusTooManyRequests || attempt >= Retry429 {
			return response{res.StatusCode, b}, nil
		}
		if err := sleep(ctx, c.backoff(m, res.Header.Get("retry-after"))); err != nil {
			return response{}, err
		}
	}
}

func bearer(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }

func jsonHeader(token string) http.Header {
	h := http.Header{"Content-Type": {"application/json; charset=utf-8"}}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	return h
}

// marshal is JSON.stringify for a request body (no HTML escaping).
func marshal(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimRight(b.Bytes(), "\n")
}

// get calls a GET method and decodes its {ok, error, …} answer into out; a non-ok answer is an
// *APIError (Slack's code, "unknown" when it gave none or the body was not JSON).
func (c *Client) get(ctx context.Context, token, method string, q url.Values, out any) error {
	u := c.base() + method
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	res, err := c.fetch(ctx, http.MethodGet, u, bearer(token), nil)
	if err != nil {
		return err
	}
	return okOr(res, out)
}

func okOr(res response, out any) error {
	var head struct {
		OK    bool    `json:"ok"`
		Error *string `json:"error"`
	}
	res.decode(&head)
	if !head.OK {
		code := "unknown"
		if head.Error != nil {
			code = *head.Error
		}
		return &APIError{code}
	}
	if out != nil {
		res.decode(out)
	}
	return nil
}

// ── channels and templates ────────────────────────────────────────────────

// ChannelForRepo is channelForRepo: the repo's override, else the default ("" = none configured).
func (c *Client) ChannelForRepo(repoName string) string {
	v := c.View()
	if repoName != "" {
		if o := api.JSTrim(v.ChannelOverrides[repoName]); o != "" {
			return o
		}
	}
	return api.JSTrim(v.DefaultChannel)
}

var emojiCode = regexp.MustCompile(`(?i):([a-z0-9_+-]+):`)

// EscapeText is escapeSlackText: `& < >` HTML-escaped, and a U+200B after the opening colon of a
// `:word:` so Slack does not turn it into an emoji (which fragments a surrounding <url|label>).
func EscapeText(s string) string {
	s = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
	return emojiCode.ReplaceAllString(s, ":​$1:")
}

// RenderMessage is renderMessage: {pr_link}, {pr_title} (escaped), {repo}, {jira_key}; missing
// values render as "".
func RenderMessage(template, prLink, prTitle, repo, jiraKey string) string {
	return replaceAll(template, "{pr_link}", prLink, "{pr_title}", EscapeText(prTitle), "{repo}", repo, "{jira_key}", jiraKey)
}

// replaceAll is a chain of String.replaceAll calls, in order (a later placeholder is also replaced
// inside an earlier value, as the TS chain does).
func replaceAll(s string, pairs ...string) string {
	for i := 0; i+1 < len(pairs); i += 2 {
		s = strings.ReplaceAll(s, pairs[i], pairs[i+1])
	}
	return s
}

// RenderAskReviewComment is renderAskReviewComment: RenderMessage's placeholders (title NOT escaped —
// it is GitHub markdown) plus {channel_name} and {channel_link} (falling back to the name).
func RenderAskReviewComment(template, prLink, prTitle, repo, jiraKey, channelName string, channelLink *string) string {
	link := channelName
	if channelLink != nil {
		link = *channelLink
	}
	return replaceAll(template, "{pr_link}", prLink, "{pr_title}", prTitle, "{repo}", repo, "{jira_key}", jiraKey,
		"{channel_name}", channelName, "{channel_link}", link)
}

// RenderCreatedTaskReply is renderCreatedTaskReply: {jira_key}, {jira_title} (escaped), {jira_link}.
func RenderCreatedTaskReply(template, jiraKey, jiraTitle, jiraLink string) string {
	return replaceAll(template, "{jira_key}", jiraKey, "{jira_title}", EscapeText(jiraTitle), "{jira_link}", jiraLink)
}

var archiveRe = regexp.MustCompile(`(?i)/archives/([A-Z0-9]+)/p(\d+)`)

// ParseArchiveLink pulls the channel id and message ts out of a Slack archive permalink
// (…/archives/<CHANNEL>/p<seconds><6-digit micros>); ok false when it is not one.
func ParseArchiveLink(link string) (channel, ts string, ok bool) {
	m := archiveRe.FindStringSubmatch(link)
	if m == nil || len(m[2]) < 7 {
		return "", "", false
	}
	d := m[2]
	return m[1], d[:len(d)-6] + "." + d[len(d)-6:], true
}

// AppLink is slackAppLink: an https archive permalink as a slack:// deep link (the desktop app,
// not a lingering browser tab); "" without a team id or an archive link.
func AppLink(permalink, teamID string) string {
	if permalink == "" || teamID == "" {
		return ""
	}
	ch, ts, ok := ParseArchiveLink(permalink)
	if !ok {
		return ""
	}
	return "slack://channel?team=" + teamID + "&id=" + ch + "&message=" + ts
}

// ── posting ───────────────────────────────────────────────────────────────

// SendResult is SlackSendResult.
type SendResult struct {
	OK        bool
	Channel   string
	TS        string
	Permalink *string
	Error     string
}

// PostMessage is postMessage: chat.postMessage under the USER token (so it reads as the requester),
// threaded when threadTS is set (broadcast too with replyBroadcast), then a best-effort permalink.
func (c *Client) PostMessage(ctx context.Context, channel, text, threadTS string, replyBroadcast bool) SendResult {
	token := c.Token()
	if token == "" {
		return SendResult{Error: "slack user_token not configured"}
	}
	if channel == "" {
		return SendResult{Error: "no channel configured"}
	}
	body := map[string]any{"channel": channel, "text": c.Mentions(ctx, text), "unfurl_links": true}
	if threadTS != "" {
		body["thread_ts"] = threadTS
		if replyBroadcast {
			body["reply_broadcast"] = true
		}
	}
	res, err := c.fetch(ctx, http.MethodPost, c.base()+"chat.postMessage", jsonHeader(token), marshal(body))
	if err != nil {
		return SendResult{Error: err.Error()}
	}
	var out struct {
		OK      bool    `json:"ok"`
		Error   *string `json:"error"`
		TS      *string `json:"ts"`
		Channel *string `json:"channel"`
	}
	if json.Unmarshal(res.body, &out) != nil {
		return SendResult{Error: fmt.Sprintf("slack: non-json response (status %d)", res.status)}
	}
	if !out.OK {
		return SendResult{Error: "slack: " + or(out.Error, "unknown")}
	}
	ch, ts := or(out.Channel, channel), or(out.TS, "")
	r := SendResult{OK: true, Channel: ch, TS: ts}
	var p struct {
		OK        bool   `json:"ok"`
		Permalink string `json:"permalink"`
	}
	if c.get(ctx, token, "chat.getPermalink", url.Values{"channel": {ch}, "message_ts": {ts}}, &p) == nil && p.Permalink != "" {
		r.Permalink = &p.Permalink
	}
	return r
}

func or(p *string, fb string) string {
	if p == nil {
		return fb
	}
	return *p
}

// TriggerWorkflow fires a Slack WORKFLOW webhook (hooks.slack.com/triggers/…) with payload as its
// variables. No token — the URL is the credential — but still through fetch for the 429 backoff.
func (c *Client) TriggerWorkflow(ctx context.Context, rawURL string, payload []byte) error {
	if _, err := url.ParseRequestURI(rawURL); err != nil {
		return err
	}
	res, err := c.fetch(ctx, http.MethodPost, rawURL, jsonHeader(""), payload)
	if err != nil {
		return err
	}
	var out struct {
		OK    *bool   `json:"ok"`
		Error *string `json:"error"`
	}
	res.decode(&out)
	if !res.ok() || (out.OK != nil && !*out.OK) {
		return errors.New("slack workflow: " + or(out.Error, fmt.Sprintf("status %d", res.status)))
	}
	return nil
}

// AddReaction is addReaction: react to a message as the user. Best-effort and never an error —
// `already_reacted` is the wanted state.
func (c *Client) AddReaction(ctx context.Context, channel, ts, name string) {
	token := c.Token()
	if token == "" || channel == "" || ts == "" {
		return
	}
	res, err := c.fetch(ctx, http.MethodPost, c.base()+"reactions.add", jsonHeader(token),
		marshal(map[string]string{"channel": channel, "timestamp": ts, "name": name}))
	if err != nil {
		log.Printf("[slack] reactions.add :%s: failed: %v", name, err)
		return
	}
	var out struct {
		OK    bool    `json:"ok"`
		Error *string `json:"error"`
	}
	res.decode(&out)
	if !out.OK && or(out.Error, "") != "already_reacted" {
		log.Printf("[slack] reactions.add :%s: %s", name, or(out.Error, "unknown"))
	}
}

// OpenIM is openImChannel: the D… channel of a DM with a U…/W… user (conversations.open, im:write);
// ok false on any failure, so the caller falls back to the original value.
func (c *Client) OpenIM(ctx context.Context, userID string) (string, bool) {
	token := c.Token()
	if token == "" {
		return "", false
	}
	res, err := c.fetch(ctx, http.MethodPost, c.base()+"conversations.open", jsonHeader(token),
		marshal(map[string]string{"users": userID}))
	if err != nil {
		return "", false
	}
	var out struct {
		OK      bool `json:"ok"`
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	if res.decode(&out) && out.OK && out.Channel.ID != "" {
		return out.Channel.ID, true
	}
	return "", false
}

// ── identity (auth.test, cached by token) ─────────────────────────────────

func (c *Client) authTest(ctx context.Context, token string) (teamID, userID, handle *string) {
	res, err := c.fetch(ctx, http.MethodPost, c.base()+"auth.test", bearer(token), nil)
	if err != nil {
		return
	}
	var j struct {
		OK     bool `json:"ok"`
		TeamID any  `json:"team_id"`
		UserID any  `json:"user_id"`
		User   any  `json:"user"`
	}
	if json.Unmarshal(res.body, &j) != nil || !j.OK {
		return
	}
	if s, ok := j.TeamID.(string); ok {
		teamID = &s
	}
	if s, ok := j.UserID.(string); ok {
		userID = &s
	}
	if s, ok := j.User.(string); ok && s != "" {
		handle = &s
	}
	return
}

// TeamID is slackTeamId: the workspace id (T…), for slack:// deep links; "" without a usable token.
func (c *Client) TeamID(ctx context.Context) string {
	token := c.Token()
	if token == "" {
		return ""
	}
	c.mu.Lock()
	if t := c.team; t != nil && t.token == token {
		c.mu.Unlock()
		return deref(t.val)
	}
	c.mu.Unlock()
	team, _, _ := c.authTest(ctx, token)
	c.mu.Lock()
	c.team = &tokenVal[*string]{token, team}
	c.mu.Unlock()
	return deref(team)
}

// UserID is slackUserId: the token owner (U…); "" means "the token is not usable".
func (c *Client) UserID(ctx context.Context) string {
	token := c.Token()
	if token == "" {
		return ""
	}
	c.mu.Lock()
	if s := c.self; s != nil && s.token == token {
		c.mu.Unlock()
		return deref(s.userID)
	}
	c.mu.Unlock()
	_, uid, handle := c.authTest(ctx, token)
	c.mu.Lock()
	c.self = &selfID{token, uid, handle}
	c.mu.Unlock()
	return deref(uid)
}

// SelfHandle is slackSelfHandle: the token owner's handle (auth.test `user`) — who an approved post's
// badge says reviewed it. Shares UserID's round trip and cache.
func (c *Client) SelfHandle(ctx context.Context) string {
	c.UserID(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.self == nil {
		return ""
	}
	return deref(c.self.handle)
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ── reads ─────────────────────────────────────────────────────────────────

// Match is one search.messages match (SlackSearchMatch). Channel stands in for a
// conversations.list entry — the DM step's candidate source.
type Match struct {
	Type    string `json:"type"`
	Channel *struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		User   string `json:"user"`
		IsIM   bool   `json:"is_im"`
		IsMPIM bool   `json:"is_mpim"`
	} `json:"channel"`
	User      string  `json:"user"`
	Username  string  `json:"username"`
	TS        string  `json:"ts"`
	ThreadTS  string  `json:"thread_ts"`
	Text      string  `json:"text"`
	Blocks    []Block `json:"blocks"` // an alert bot's (Rootly's) group ping lives here, its `text` empty
	Permalink string  `json:"permalink"`
}

func (m Match) channelID() string {
	if m.Channel == nil {
		return ""
	}
	return m.Channel.ID
}

func (m Match) channelName() string {
	if m.Channel == nil {
		return ""
	}
	return m.Channel.Name
}

// Search is searchMessages (search.messages, search:read). page is 1-based; matches are newest
// first. A non-ok answer is an *APIError, so missing_scope is told apart from an empty result.
func (c *Client) Search(ctx context.Context, query string, count, page int) ([]Match, error) {
	token := c.Token()
	if token == "" {
		return nil, &APIError{"not_configured"}
	}
	u := fmt.Sprintf("%ssearch.messages?query=%s&count=%d&page=%d&sort=timestamp&sort_dir=desc",
		c.base(), encodeURIComponent(query), count, page)
	res, err := c.fetch(ctx, http.MethodPost, u, bearer(token), nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Messages struct {
			Matches []Match `json:"matches"`
		} `json:"messages"`
	}
	if err := okOr(res, &out); err != nil {
		return nil, err
	}
	return out.Messages.Matches, nil
}

// encodeURIComponent is JavaScript's: everything but A–Z a–z 0–9 - _ . ! ~ * ' ( ) is %-escaped.
func encodeURIComponent(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// RichEl is a rich_text element/run (SlackRichEl): sections and lists nest another `elements`
// level; leaf text/link runs carry the content; mention runs carry their referent id.
type RichEl struct {
	Type  string  `json:"type"`
	Text  textish `json:"text"`
	URL   string  `json:"url"`
	Style *struct {
		Bold, Italic, Strike, Code bool
	} `json:"style"`
	Elements    []RichEl `json:"elements"`
	UserID      string   `json:"user_id"`
	UsergroupID string   `json:"usergroup_id"`
	ChannelID   string   `json:"channel_id"`
	Range       string   `json:"range"`
	Name        string   `json:"name"`
}

// textish is a `text` that is either a string or {text}.
type textish struct {
	S     string
	IsSet bool
}

func (t *textish) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*t = textish{s, true}
		return nil
	}
	var o struct {
		Text *string `json:"text"`
	}
	if json.Unmarshal(b, &o) == nil && o.Text != nil {
		*t = textish{*o.Text, true}
	}
	return nil
}

// Block is a Block Kit block — only the text-bearing fields the feed flattens.
type Block struct {
	Type string `json:"type"`
	Text *struct {
		Text string `json:"text"`
	} `json:"text"`
	Fields []struct {
		Text string `json:"text"`
	} `json:"fields"`
	Elements []RichEl `json:"elements"`
}

// Attachment is a message attachment (legacy fields + Block Kit).
type Attachment struct {
	Color     string  `json:"color"`
	Pretext   string  `json:"pretext"`
	Title     string  `json:"title"`
	TitleLink string  `json:"title_link"`
	Text      string  `json:"text"`
	Fallback  string  `json:"fallback"`
	Fields    []Field `json:"fields"`
	Blocks    []Block `json:"blocks"`
}

// Field is a legacy attachment field.
type Field struct {
	Title string `json:"title"`
	Value string `json:"value"`
}

// Reply is one message of a thread or channel (SlackReply).
type Reply struct {
	User        string       `json:"user"`
	Username    string       `json:"username"`
	Text        string       `json:"text"`
	TS          string       `json:"ts"`
	ThreadTS    string       `json:"thread_ts"`
	LatestReply string       `json:"latest_reply"`
	Attachments []Attachment `json:"attachments"`
	Blocks      []Block      `json:"blocks"`
	BotID       string       `json:"bot_id"`
	Reactions   []struct {
		Name  string   `json:"name"`
		Users []string `json:"users"`
	} `json:"reactions"`
}

func (c *Client) messages(ctx context.Context, method string, q url.Values) ([]Reply, error) {
	token := c.Token()
	if token == "" {
		return nil, &APIError{"not_configured"}
	}
	var out struct {
		Messages []Reply `json:"messages"`
	}
	if err := c.get(ctx, token, method, q, &out); err != nil {
		return nil, err
	}
	return out.Messages, nil
}

// Replies is conversationsReplies: a thread's messages (needs a *:history scope).
func (c *Client) Replies(ctx context.Context, channel, ts string, limit int) ([]Reply, error) {
	return c.messages(ctx, "conversations.replies", url.Values{"channel": {channel}, "ts": {ts}, "limit": {fmt.Sprint(limit)}})
}

// History is conversationsHistory: a channel's or DM's recent messages, newest first.
func (c *Client) History(ctx context.Context, channel string, limit int) ([]Reply, error) {
	return c.messages(ctx, "conversations.history", url.Values{"channel": {channel}, "limit": {fmt.Sprint(limit)}})
}

// Usergroup is a subteam from usergroups.list.
type Usergroup struct {
	ID     string   `json:"id"`
	Handle string   `json:"handle"`
	Name   string   `json:"name"`
	Users  []string `json:"users"`
}

// Usergroups is usergroupsList (usergroups:read; missing_scope surfaces as an *APIError).
func (c *Client) Usergroups(ctx context.Context) ([]Usergroup, error) {
	token := c.Token()
	if token == "" {
		return nil, &APIError{"not_configured"}
	}
	var out struct {
		Usergroups []Usergroup `json:"usergroups"`
	}
	if err := c.get(ctx, token, "usergroups.list", url.Values{"include_users": {"true"}, "include_disabled": {"false"}}, &out); err != nil {
		return nil, err
	}
	return out.Usergroups, nil
}

// UserInfo is a user's display name, avatar, email (the People join key) and is_bot — the ONLY
// reliable way to tell an app from a colleague. Each nil when unresolved.
type UserInfo struct {
	Name, Avatar, Email *string
	IsBot               *bool
}

const userRowTTL = 7 * 86_400

func (c *Client) storedUser(id string) (UserInfo, bool) {
	if c.DB == nil {
		return UserInfo{}, false
	}
	var u UserInfo
	var bot sql.NullInt64
	err := c.DB.QueryRow(`SELECT name, avatar, email, is_bot FROM slack_user WHERE id = ? AND fetched_at >= ?`,
		id, time.Now().Unix()-userRowTTL).Scan(&u.Name, &u.Avatar, &u.Email, &bot)
	if err != nil {
		return UserInfo{}, false
	}
	if bot.Valid {
		b := bot.Int64 != 0
		u.IsBot = &b
	}
	return u, true
}

func (c *Client) storeUser(id string, u UserInfo) {
	if c.DB == nil {
		return
	}
	var bot any
	if u.IsBot != nil {
		bot = 0
		if *u.IsBot {
			bot = 1
		}
	}
	_, _ = c.DB.Exec(`INSERT INTO slack_user (id, name, avatar, email, is_bot, fetched_at)
         VALUES (?, ?, ?, ?, ?, unixepoch())
         ON CONFLICT(id) DO UPDATE SET name = excluded.name, avatar = excluded.avatar,
           email = excluded.email, is_bot = excluded.is_bot, fetched_at = excluded.fetched_at`,
		id, u.Name, u.Avatar, u.Email, bot) // a cache that cannot write is still a cache
}

func firstNonBlank(ss ...string) *string {
	for _, s := range ss {
		if t := api.JSTrim(s); t != "" {
			return &t
		}
	}
	return nil
}

// UserInfo is userInfo: users.info behind a per-process map and the on-disk slack_user cache (7-day
// TTL). Only a real answer is stored — a null row would pin a failed lookup for a week.
func (c *Client) UserInfo(ctx context.Context, id string) UserInfo {
	if id == "" {
		return UserInfo{}
	}
	c.mu.Lock()
	if u, ok := c.users[id]; ok {
		c.mu.Unlock()
		return u
	}
	c.mu.Unlock()
	if u, ok := c.storedUser(id); ok {
		c.remember(id, u)
		return u
	}
	token := c.Token()
	if token == "" {
		return UserInfo{}
	}
	var info UserInfo
	var j struct {
		User *struct {
			Name     string `json:"name"`
			RealName string `json:"real_name"`
			IsBot    *bool  `json:"is_bot"`
			Profile  struct {
				DisplayName string `json:"display_name"`
				RealName    string `json:"real_name"`
				Image72     string `json:"image_72"`
				Image48     string `json:"image_48"`
				Email       string `json:"email"`
			} `json:"profile"`
		} `json:"user"`
	}
	if c.get(ctx, token, "users.info", url.Values{"user": {id}}, &j) == nil && j.User != nil {
		p := j.User.Profile
		info.Name = firstNonBlank(p.DisplayName, p.RealName, j.User.RealName, j.User.Name)
		info.Avatar = firstNonBlank(p.Image72, p.Image48)
		if e := firstNonBlank(p.Email); e != nil {
			l := strings.ToLower(*e)
			info.Email = &l
		}
		bot := j.User.IsBot != nil && *j.User.IsBot
		info.IsBot = &bot
	}
	c.remember(id, info)
	if info.Name != nil || info.IsBot != nil {
		c.storeUser(id, info)
	}
	return info
}

func (c *Client) remember(id string, u UserInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.users == nil {
		c.users = map[string]UserInfo{}
	}
	c.users[id] = u
}

// Status is a member's Slack status (profile.status_*). Until is epoch seconds, 0 = no expiry.
type Status struct {
	Text, Emoji string
	Until       int64
}

const statusTTL = 15 * time.Minute

// Statuses is every member's set status (id → status), from the members sweep — a status is "who is
// out today", so users.info's 7-day cache would pin it. Nil with no token.
func (c *Client) Statuses(ctx context.Context) map[string]Status {
	if sw := c.members(ctx); sw != nil {
		return sw.by
	}
	return nil
}

// mentionRe finds a `@handle` outside a code span/block and a `<…>` token (those alternatives match
// first and are left alone). The handle needs a non-word, non-`/` before it, so an email address or
// a medium.com/@x URL is not one.
var mentionRe = regexp.MustCompile("(?s)```.*?```|`[^`\n]*`|<[^>]*>|(^|[^\\w/])@([A-Za-z0-9][\\w.-]*)")

// Mentions rewrites each `@handle` to the token Slack pings — the only form chat.postMessage links,
// since Slack dropped link_names for users: @here/@channel/@everyone → `<!here>`…; a member — their
// username (@ninad.sakhardande) or display/real name with its spaces dropped (@LeoZhu, only when one
// member has it) → `<@U…>`; a usergroup handle (@oncall) → `<!subteam^S…>`. A trailing `.`, `-` or
// `_` that is not part of the handle stays as text; an unknown handle stays as typed.
func (c *Client) Mentions(ctx context.Context, text string) string {
	if !strings.Contains(text, "@") {
		return text
	}
	var users map[string]string
	if sw := c.members(ctx); sw != nil {
		users = sw.ids
	}
	var groups map[string]string // handle → id, built on the first handle no member has
	return mentionRe.ReplaceAllStringFunc(text, func(m string) string {
		sub := mentionRe.FindStringSubmatch(m)
		pre, h := sub[1], sub[2]
		for _, k := range []string{h, strings.TrimRight(h, ".-_")} {
			key, rest := strings.ToLower(k), h[len(k):]
			if key == "" {
				continue
			}
			if key == "here" || key == "channel" || key == "everyone" {
				return pre + "<!" + key + ">" + rest
			}
			if id := users[key]; id != "" {
				return pre + "<@" + id + ">" + rest
			}
			if groups == nil {
				groups = map[string]string{}
				for id, handle := range c.subteamHandles(ctx) {
					groups[strings.ToLower(handle)] = id
				}
			}
			if id := groups[key]; id != "" {
				return pre + "<!subteam^" + id + ">" + rest
			}
		}
		return m
	})
}

// members is ONE paged users.list sweep held statusTTL — statuses and mention handles both come from
// it; asking users.info per person is ~80 paced calls where users.list is a page per 1000 members. A
// failed sweep keeps the last good one; nil with no token.
func (c *Client) members(ctx context.Context) *statusSweep {
	token := c.Token()
	if token == "" {
		return nil
	}
	c.mu.Lock()
	prev := c.statuses
	c.mu.Unlock()
	if prev != nil && prev.token == token && time.Since(prev.at) < statusTTL {
		return prev
	}
	by := map[string]Status{}
	ids := map[string]string{}
	named := map[string][]string{} // squashed display/real name → the ids that carry it
	cursor := ""
	for {
		var j struct {
			Members []struct {
				ID      string `json:"id"`
				Name    string `json:"name"`
				Deleted bool   `json:"deleted"`
				Profile struct {
					Text        string `json:"status_text"`
					Emoji       string `json:"status_emoji"`
					Until       int64  `json:"status_expiration"`
					DisplayName string `json:"display_name"`
					RealName    string `json:"real_name"`
				} `json:"profile"`
			} `json:"members"`
			Meta struct {
				Next string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		q := url.Values{"limit": {"1000"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		if c.get(ctx, token, "users.list", q, &j) != nil {
			if prev != nil && prev.token == token {
				return prev
			}
			return nil
		}
		for _, m := range j.Members {
			p := m.Profile
			if p.Text != "" || p.Emoji != "" {
				by[m.ID] = Status{p.Text, p.Emoji, p.Until}
			}
			if m.Deleted {
				continue
			}
			if m.Name != "" {
				ids[strings.ToLower(m.Name)] = m.ID
			}
			for _, n := range []string{p.DisplayName, p.RealName} {
				k := strings.ToLower(strings.Join(strings.Fields(n), ""))
				if l := named[k]; k != "" && (len(l) == 0 || l[len(l)-1] != m.ID) {
					named[k] = append(l, m.ID)
				}
			}
		}
		if cursor = j.Meta.Next; cursor == "" {
			break
		}
	}
	for k, l := range named {
		if _, taken := ids[k]; !taken && len(l) == 1 { // a username wins; a shared name pings nobody
			ids[k] = l[0]
		}
	}
	sw := &statusSweep{token, time.Now(), by, ids}
	c.mu.Lock()
	c.statuses = sw
	c.mu.Unlock()
	return sw
}

// UserName is userName: just the display name ("" when unresolved).
func (c *Client) UserName(ctx context.Context, id string) string {
	return deref(c.UserInfo(ctx, id).Name)
}

// Member is a pickable teammate (SlackMember).
type Member struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func normHandle(h string) string { return strings.ToLower(strings.TrimPrefix(api.JSTrim(h), "@")) }

func handleSet(list []string) map[string]bool {
	out := map[string]bool{}
	for _, h := range list {
		if n := normHandle(h); n != "" {
			out[n] = true
		}
	}
	return out
}

// GroupTeammateIDs is groupTeammateIds: everyone in the user groups I count as mine ((members ∪
// whitelist) − blacklist, by normalised handle) — ONE request. Excludes me. An *APIError when the
// token cannot read groups.
func (c *Client) GroupTeammateIDs(ctx context.Context) ([]string, error) {
	if c.Token() == "" {
		return nil, &APIError{"not_configured"}
	}
	uid := c.UserID(ctx)
	if uid == "" {
		return nil, &APIError{"not_configured"}
	}
	groups, err := c.Usergroups(ctx)
	if err != nil {
		return nil, err
	}
	a := c.View().Activity
	wl, bl := handleSet(a.UsergroupWhitelist), handleSet(a.UsergroupBlacklist)
	seen := map[string]bool{}
	var ids []string
	for _, g := range groups {
		h := ""
		if g.Handle != "" {
			h = normHandle(g.Handle)
		}
		member := false
		for _, u := range g.Users {
			if u == uid {
				member = true
			}
		}
		if !((member || wl[h]) && !bl[h]) {
			continue
		}
		for _, u := range g.Users {
			if !seen[u] {
				seen[u] = true
				ids = append(ids, u)
			}
		}
	}
	out := ids[:0]
	for _, id := range ids {
		if id != uid { // never offer to cc myself
			out = append(out, id)
		}
	}
	return out, nil
}

const teammatesTTL = 10 * time.Minute

// Teammates is listGroupTeammates: GroupTeammateIDs with names (users.info, cached), sorted by name,
// cached 10 minutes per token.
func (c *Client) Teammates(ctx context.Context) ([]Member, error) {
	token := c.Token()
	if token == "" {
		return nil, &APIError{"not_configured"}
	}
	c.mu.Lock()
	if t := c.teammates; t != nil && t.token == token && time.Since(t.at) < teammatesTTL {
		c.mu.Unlock()
		return t.members, nil
	}
	c.mu.Unlock()
	ids, err := c.GroupTeammateIDs(ctx)
	if err != nil {
		return nil, err
	}
	members := make([]Member, 0, len(ids))
	for _, id := range ids {
		name := c.UserName(ctx, id)
		if name == "" {
			name = id
		}
		members = append(members, Member{id, name})
	}
	col := collate.New(language.English)
	sort.SliceStable(members, func(i, j int) bool { return col.CompareString(members[i].Name, members[j].Name) < 0 })
	c.mu.Lock()
	c.teammates = &teammates{token, time.Now(), members}
	c.mu.Unlock()
	return members, nil
}

// SubteamHandle is subteamHandle: a subteam id (S…) → its handle, for labelling a bare
// `<!subteam^S…>`. The map is cached per token; any failure leaves it empty.
func (c *Client) SubteamHandle(ctx context.Context, id string) string {
	if id == "" {
		return ""
	}
	return c.subteamHandles(ctx)[id]
}

// subteamHandles is every usergroup id → handle; nil with no token.
func (c *Client) subteamHandles(ctx context.Context) map[string]string {
	token := c.Token()
	if token == "" {
		return nil
	}
	c.mu.Lock()
	if s := c.subteams; s != nil && s.token == token {
		c.mu.Unlock()
		return s.val
	}
	c.mu.Unlock()
	m := map[string]string{}
	if groups, err := c.Usergroups(ctx); err == nil {
		for _, g := range groups {
			if g.ID != "" && g.Handle != "" {
				m[g.ID] = g.Handle
			}
		}
	}
	c.mu.Lock()
	c.subteams = &tokenVal[map[string]string]{token, m}
	c.mu.Unlock()
	return m
}

var httpURL = regexp.MustCompile(`^https?://`)

// Emoji is one custom workspace emoji.
type Emoji struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// CustomEmoji is customEmoji: the workspace's custom `:name:` images (emoji.list, emoji:read) in
// Slack's order, alias chains resolved (depth ≤ 5) and only http(s) images kept. Cached per token;
// empty on any failure.
func (c *Client) CustomEmoji(ctx context.Context) []Emoji {
	token := c.Token()
	if token == "" {
		return []Emoji{}
	}
	c.mu.Lock()
	if e := c.emoji; e != nil && e.token == token {
		c.mu.Unlock()
		return e.val
	}
	c.mu.Unlock()
	out := []Emoji{}
	if res, err := c.fetch(ctx, http.MethodGet, c.base()+"emoji.list", bearer(token), nil); err == nil {
		doc, _ := settings.Parse(res.body) // ordered: Object.entries' order, integer-like names first
		if o, ok := doc.(*settings.Obj); ok && o.Get("ok") == true {
			if raw, ok := o.Get("emoji").(*settings.Obj); ok {
				var resolve func(name string, depth int) string
				resolve = func(name string, depth int) string {
					v, _ := raw.Get(name).(string)
					if depth > 5 || v == "" {
						return ""
					}
					if strings.HasPrefix(v, "alias:") {
						return resolve(v[6:], depth+1)
					}
					if httpURL.MatchString(v) {
						return v
					}
					return ""
				}
				for _, name := range raw.Keys() {
					if u := resolve(name, 0); u != "" {
						out = append(out, Emoji{name, u})
					}
				}
			}
		}
	}
	c.mu.Lock()
	c.emoji = &tokenVal[[]Emoji]{token, out}
	c.mu.Unlock()
	return out
}
