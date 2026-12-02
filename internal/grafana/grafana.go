// Package grafana is the bundled `grafana` extension (lib/grafana.ts): a Grafana's firing alerts read
// LIVE from its built-in Alertmanager as an alert source, the `grafana` probe, and Sign in — which mints
// a Viewer service-account token in a signed-in browser tab and keeps the cookies that get a request
// past any SSO gate in front of Grafana. A redirect (the gate's lapsed session), 401 or 403 is a
// standing fault: ONE unread notification whose button signs in again, cleared by the next good read.
package grafana

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Lapsed is the standing fault's stable title head (its `once`).
const Lapsed = "Grafana's sign-in has lapsed"

const notConnected = "not signed in — press Sign in on the Grafana card (Extensions)"

type config struct {
	url, token, cookie string
	ignore             [][2]string
}

var trailingSlashes = regexp.MustCompile(`/+$`)

func trimURL(v any) string {
	s, _ := v.(string)
	return trailingSlashes.ReplaceAllString(strings.TrimSpace(s), "")
}

func readConfig(s settings.Settings) *config {
	get := func(k string) any { return s.Lookup("extensions", "config", "grafana", k) }
	c := &config{url: trimURL(get("url"))}
	c.token, _ = get("token").(string)
	c.token = strings.TrimSpace(c.token)
	c.cookie, _ = get("cookie").(string)
	ignore, _ := get("ignore").(string)
	for _, p := range strings.Split(ignore, ",") {
		kv := strings.Split(p, "=")
		if len(kv) == 2 && strings.TrimSpace(kv[0]) != "" {
			c.ignore = append(c.ignore, [2]string{strings.TrimSpace(kv[0]), strings.TrimSpace(kv[1])})
		}
	}
	if c.url == "" || c.token == "" {
		return nil
	}
	return c
}

// Row is an alert row before the host stamps source and brief (the alerts package's coercion input).
type Row struct {
	ID          string
	Title       string
	Severity    *string
	Summary     string
	Labels      *settings.Obj
	Annotations *settings.Obj
	StartedAt   *int64
	URL         *string
}

// visible drops Grafana's own `__` bookkeeping keys and any non-string value.
func visible(v any) *settings.Obj {
	out := settings.NewObj()
	o, ok := v.(*settings.Obj)
	if !ok {
		return out
	}
	for _, k := range o.Keys() {
		if s, ok := o.Get(k).(string); ok && !strings.HasPrefix(k, "__") {
			out.Set(k, s)
		}
	}
	return out
}

func str(o *settings.Obj, k string) string { s, _ := o.Get(k).(string); return s }

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

// FromAlertmanager is fromAlertmanager: Alertmanager v2 alerts → rows; one without a fingerprint is dropped.
func FromAlertmanager(rows []any) []Row {
	var out []Row
	for _, raw := range rows {
		a, ok := raw.(*settings.Obj)
		if !ok {
			continue
		}
		fp, _ := a.Get("fingerprint").(string)
		if fp == "" {
			continue
		}
		labels, ann := visible(a.Get("labels")), visible(a.Get("annotations"))
		r := Row{ID: fp, Title: firstNonEmpty(str(labels, "alertname"), "Grafana alert"),
			Summary: firstNonEmpty(str(ann, "summary"), str(ann, "description")), Labels: labels, Annotations: ann}
		if sev := firstNonEmpty(str(labels, "severity"), str(labels, "priority")); sev != "" {
			r.Severity = &sev
		}
		if s, _ := a.Get("startsAt").(string); s != "" {
			if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
				ms := t.UnixMilli()
				r.StartedAt = &ms
			}
		}
		if u, _ := a.Get("generatorURL").(string); u != "" {
			r.URL = &u
		}
		out = append(out, r)
	}
	return out
}

// Client reads one host's Grafana.
type Client struct {
	Settings func() settings.Settings
	HTTP     *http.Client // nil = a 10 s client that never follows a redirect
	// SignIn is the headless-approval browser's evaluateAfterSignIn (lib/sso_browser.mjs): open url in
	// the profile, wait until expression answers non-null, return it and the cookies for cookiesFor.
	SignIn func(ctx context.Context, r SignInRequest) SignInResult
	// SetConfig is setExtensionConfig("grafana", patch) — the extension system's config write.
	SetConfig func(patch map[string]any) error
	// ProfileDir is the grafana-browser Chrome profile beside the database.
	ProfileDir string
}

// SignInRequest / SignInResult are evaluateAfterSignIn's contract.
type SignInRequest struct {
	URL, ProfileDir, Expression, CookiesFor string
}

type SignInResult struct {
	OK      bool
	Detail  string
	Value   json.RawMessage
	Cookies []Cookie
}

type Cookie struct{ Name, Value string }

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second,
		// A gate in front of Grafana answers a lapsed session with a redirect to its sign-in page.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func lapsed(ctx context.Context, u string) {
	notify.Create(ctx, notify.Opts{Category: "action_items", Title: Lapsed + " — StackBoard is not reading " + u + "'s alerts.",
		Once: Lapsed, FixTitle: "Sign in to Grafana again",
		Body: u + " sent StackBoard's requests to its sign-in page, so new alerts are not arriving. Sign in opens it in a browser window.",
		Link: "/api/v2/grafana/connect"})
}

// Alerts is grafanaAlerts: the firing alerts, or an error worded for the tab.
func (c *Client) Alerts(ctx context.Context) ([]Row, error) {
	cfg := readConfig(c.Settings())
	if cfg == nil {
		return nil, errors.New(notConnected)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		cfg.url+"/api/alertmanager/grafana/api/v2/alerts?active=true&silenced=false&inhibited=false", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("authorization", "Bearer "+cfg.token)
	req.Header.Set("accept", "application/json")
	if cfg.cookie != "" {
		req.Header.Set("cookie", cfg.cookie)
	}
	res, err := c.http().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode >= 300 && res.StatusCode < 400:
		lapsed(ctx, cfg.url)
		return nil, fmt.Errorf("%s sent the request to a sign-in page — press Sign in on the Grafana card again", cfg.url)
	case res.StatusCode == 401 || res.StatusCode == 403:
		lapsed(ctx, cfg.url)
		return nil, fmt.Errorf("%s answered %d — press Sign in on the Grafana card again", cfg.url, res.StatusCode)
	case res.StatusCode < 200 || res.StatusCode > 299:
		return nil, fmt.Errorf("%s answered %d", cfg.url, res.StatusCode)
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	v, err := settings.Parse(b)
	if err != nil {
		return nil, err
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%s did not answer an alert list", cfg.url)
	}
	notify.Create(ctx, notify.Opts{Category: "action_items", Once: Lapsed, ClearOnce: true})
	var out []Row
	for _, r := range FromAlertmanager(list) {
		ignored := false
		for _, kv := range cfg.ignore {
			if str(r.Labels, kv[0]) == kv[1] && r.Labels.Has(kv[0]) {
				ignored = true
				break
			}
		}
		if !ignored {
			out = append(out, r)
		}
	}
	return out, nil
}

// Probe is checkGrafana: the sign-in is what lapses silently, so it asks for the alerts themselves.
func (c *Client) Probe(ctx context.Context) (ok bool, detail, hint string) {
	cfg := readConfig(c.Settings())
	if cfg == nil {
		return false, "not signed in", "Press Sign in on the Grafana card (Extensions)."
	}
	rows, err := c.Alerts(ctx)
	if err != nil {
		return false, err.Error(), ""
	}
	return true, fmt.Sprintf("%s · %d firing", cfg.url, len(rows)), ""
}

// mintJS is the sign-in tab's page JS (verbatim): null until the tab is on origin and signed in to
// Grafana, then a fresh token on a Viewer service account named StackBoard (made once, reused after).
func mintJS(origin string) string {
	o, _ := json.Marshal(origin)
	return `(async () => {
  if (location.origin !== ` + string(o) + `) return null;
  const me = await fetch("/api/user", { headers: { accept: "application/json" } });
  if (!me.ok || !(me.headers.get("content-type") || "").includes("json")) return null;
  try {
    const h = { "content-type": "application/json", accept: "application/json" };
    const json = async (r) => { if (!r.ok) throw new Error(r.status + " from " + new URL(r.url).pathname); return r.json(); };
    const found = await json(await fetch("/api/serviceaccounts/search?perpage=100&query=StackBoard"));
    let sa = (found.serviceAccounts || []).find((s) => s.name === "StackBoard");
    if (!sa) sa = await json(await fetch("/api/serviceaccounts", { method: "POST", headers: h, body: JSON.stringify({ name: "StackBoard", role: "Viewer" }) }));
    const tok = await json(await fetch("/api/serviceaccounts/" + sa.id + "/tokens", { method: "POST", headers: h, body: JSON.stringify({ name: "stackboard-" + Date.now() }) }));
    return { token: tok.key };
  } catch (e) {
    return { error: String(e && e.message || e) };
  }
})()`
}

// Connect is connectGrafana: the card's Sign in and its setup step. Holds the request while the user
// signs in (up to ten minutes); ok=false keeps the step outstanding and detail says why.
func (c *Client) Connect(ctx context.Context, urlArg string) (ok bool, detail string) {
	u := trimURL(urlArg)
	if u == "" {
		u = trimURL(c.Settings().Lookup("extensions", "config", "grafana", "url"))
	}
	if u == "" {
		return false, "set the Grafana URL on the card first"
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return false, fmt.Sprintf("Invalid URL: %s", u)
	}
	origin := parsed.Scheme + "://" + parsed.Host
	if c.SignIn == nil {
		return false, "the sign-in browser is not available on this host"
	}
	out := c.SignIn(ctx, SignInRequest{URL: u, ProfileDir: c.ProfileDir, Expression: mintJS(origin), CookiesFor: origin + "/"})
	if !out.OK {
		return false, out.Detail
	}
	var v struct {
		Token *string `json:"token"`
		Error *string `json:"error"`
	}
	_ = json.Unmarshal(out.Value, &v)
	if (v.Error != nil && *v.Error != "") || v.Token == nil || *v.Token == "" {
		why := "no token"
		if v.Error != nil && *v.Error != "" {
			why = *v.Error
		}
		return false, "signed in, but the token could not be made: " + why
	}
	// Grafana's own session cookies stay behind: the token is Grafana's credential; what is kept is
	// whatever gets a request TO Grafana.
	var kept []string
	for _, ck := range out.Cookies {
		if !strings.HasPrefix(ck.Name, "grafana_") {
			kept = append(kept, ck.Name+"="+ck.Value)
		}
	}
	var cookie any
	if len(kept) > 0 {
		cookie = strings.Join(kept, "; ")
	}
	if c.SetConfig == nil {
		return false, "signed in, but the extension config cannot be written on this host"
	}
	if err := c.SetConfig(map[string]any{"url": u, "token": *v.Token, "cookie": cookie}); err != nil {
		return false, "signed in, but the token could not be stored: " + err.Error()
	}
	rows, err := c.Alerts(ctx)
	if err != nil {
		return false, "signed in, but reading the alerts failed: " + err.Error()
	}
	return true, fmt.Sprintf("signed in to %s · %d firing", u, len(rows))
}

// ProfileDir is the grafana-browser profile beside the database.
func ProfileDir(dbPath string) string { return filepath.Join(filepath.Dir(dbPath), "grafana-browser") }

// Register mounts POST /api/v2/grafana/connect. withdrawn is apiWithdrawn (nil = the extension switch).
func Register(mux *http.ServeMux, c *Client, withdrawn func(path string) bool) {
	mux.HandleFunc("POST /api/v2/grafana/connect", api.Handle(func(r *http.Request) (any, error) {
		off := !c.Settings().ExtensionEnabled("grafana")
		if withdrawn != nil {
			off = withdrawn(r.URL.Path)
		}
		if off {
			return nil, api.NotFound(r.URL.Path)
		}
		var body struct {
			URL string `json:"url"`
		}
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		ok, detail := c.Connect(r.Context(), body.URL)
		return map[string]any{"ok": ok, "detail": detail}, nil
	}))
}
