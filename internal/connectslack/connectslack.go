// Package connectslack is Connect Slack: the host-owned OAuth nonce (lib/slack_oauth_nonce.mjs) and
// the three routes of the handshake — GET /slack/start, GET|POST /slack/connected (the only routes
// outside /api) and the legacy GET /api/slack/oauth/callback bounce.
//
// The broker holds the client secret and lands the browser on /slack/connected with the tokens in the
// URL FRAGMENT; the page posts them back and the host checks the nonce it minted. The nonce lives here,
// not in the client: debug and release builds keep different preference domains, and several installs
// claim the URL scheme.
package connectslack

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

const ttl = 10 * time.Minute

// Nonce is the ONE pending handshake (minting abandons the previous attempt).
type Nonce struct {
	mu    sync.Mutex
	value string
	at    time.Time
	now   func() time.Time
}

func (n *Nonce) clock() time.Time {
	if n.now != nil {
		return n.now()
	}
	return time.Now()
}

// Mint is mintSlackOauthNonce: 32 hex chars for one attempt.
func (n *Nonce) Mint() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	v := hex.EncodeToString(b[:])
	n.mu.Lock()
	n.value, n.at = v, n.clock()
	n.mu.Unlock()
	return v
}

// Consume is consumeSlackOauthNonce: true exactly once, for the nonce this host minted, within the
// TTL. Consumed on a MATCH only — burning it on a mismatch would let any page on this machine kill a
// handshake in flight by guessing once; the TTL is the defence against guessing. Expired ⇒ cleared.
func (n *Nonce) Consume(state string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.value == "" || state == "" {
		return false
	}
	if n.clock().Sub(n.at) > ttl {
		n.value = ""
		return false
	}
	if n.value != state {
		return false
	}
	n.value = ""
	return true
}

// Deps are what the routes read and write.
type Deps struct {
	Settings *settings.Store
	// SetupPending is extensions' setupPending("slack"): parked on a setup step, the routes stay up.
	SetupPending func(id string) bool
	Nonce        *Nonce // nil: a fresh one
}

// Register mounts the three routes.
func Register(mux *http.ServeMux, d Deps) {
	if d.Nonce == nil {
		d.Nonce = &Nonce{}
	}
	rt := &routes{d}
	mux.HandleFunc("GET /slack/start", rt.start)
	mux.HandleFunc("GET /slack/connected", rt.page)
	mux.HandleFunc("POST /slack/connected", rt.connected)
	mux.HandleFunc("GET /api/slack/oauth/callback", rt.callback)
}

type routes struct{ Deps }

// withdrawn is apiWithdrawn's rule by hand (these are not route()s): Slack's while it is on or parked
// on a setup step. Checked BEFORE the nonce, so a refused POST leaves it unspent.
func (rt *routes) withdrawn() bool {
	if rt.Settings.Get().ExtensionEnabled("slack") {
		return false
	}
	return rt.SetupPending == nil || !rt.SetupPending("slack")
}

func notFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain;charset=UTF-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, "Not Found")
}

func plainJSON(w http.ResponseWriter, code int, v any) { api.WriteJSON(w, code, v) }

func (rt *routes) broker() string {
	raw, _ := rt.Settings.Get().Lookup("slack", "oauth_broker_url").(string)
	return strings.TrimRight(api.JSTrim(raw), "/")
}

// start mints the nonce and 302s to the broker. return_port is the ONLY return shape the broker
// accepts (a return_url gets `400 return_port must be numeric`), and it comes back to THIS host.
func (rt *routes) start(w http.ResponseWriter, r *http.Request) {
	if rt.withdrawn() {
		notFound(w)
		return
	}
	base := rt.broker()
	if base == "" {
		plainJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "slack oauth_broker_url not configured (Settings → Slack)"})
		return
	}
	target, err := url.Parse(base + "/slack/oauth/start")
	if err != nil {
		api.WriteError(w, err)
		return
	}
	q := target.Query()
	q.Set("return_port", requestPort(r))
	q.Set("state", rt.Nonce.Mint())
	target.RawQuery = q.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// requestPort is `new URL(req.url).port || "8442"`: the Host header's port, empty for a default one.
func requestPort(r *http.Request) string {
	if _, port, err := net.SplitHostPort(r.Host); err == nil && port != "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		if (scheme == "http" && port != "80") || (scheme == "https" && port != "443") {
			return port
		}
	}
	return "8442"
}

// page serves the fragment-reading page: it strips the fragment (the tokens) from history FIRST, then
// posts {state, user_token, bot_token, team} back here.
func (rt *routes) page(w http.ResponseWriter, _ *http.Request) {
	if rt.withdrawn() {
		notFound(w)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, connectedPage)
}

// connected checks the nonce and writes the tokens. A POST without bot_token CLEARS the stored one
// (the merge writes "") — kept as the TS host does it.
func (rt *routes) connected(w http.ResponseWriter, r *http.Request) {
	if rt.withdrawn() {
		notFound(w)
		return
	}
	var body struct {
		State     *string `json:"state"`
		UserToken *string `json:"user_token"`
		BotToken  *string `json:"bot_token"`
		Team      *string `json:"team"`
	}
	b, _ := io.ReadAll(r.Body)
	if json.Unmarshal(b, &body) != nil {
		plainJSON(w, http.StatusBadRequest, map[string]string{"error": "expected a JSON body"})
		return
	}
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return api.JSTrim(*p)
	}
	if !rt.Nonce.Consume(str(body.State)) {
		plainJSON(w, http.StatusBadRequest, map[string]string{"error": "Could not verify this connection. Start again from Connect Slack."})
		return
	}
	user := str(body.UserToken)
	if user == "" {
		plainJSON(w, http.StatusBadRequest, map[string]string{"error": "no user token"})
		return
	}
	slack, _ := settings.Clone(rt.Settings.Get().Lookup("slack")).(*settings.Obj)
	if slack == nil {
		slack = settings.NewObj()
	}
	slack.Set("user_token", user)
	slack.Set("bot_token", str(body.BotToken))
	if _, err := rt.Settings.Update(settings.NewObj("slack", slack)); err != nil {
		api.WriteError(w, err)
		return
	}
	var team any
	if t := str(body.Team); t != "" {
		team = t
	}
	plainJSON(w, http.StatusOK, map[string]any{"ok": true, "team": team})
}

// callback bounces Slack's https redirect (terminated by the TLS proxy) to the broker's callback,
// every incoming query param verbatim (code, state, or error).
func (rt *routes) callback(w http.ResponseWriter, r *http.Request) {
	if rt.withdrawn() {
		notFound(w)
		return
	}
	base := rt.broker()
	if base == "" {
		plainJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "slack oauth_broker_url not configured"})
		return
	}
	target, err := url.Parse(base + "/slack/oauth/callback")
	if err != nil {
		api.WriteError(w, err)
		return
	}
	q := target.Query()
	for k, vs := range r.URL.Query() {
		q.Set(k, vs[len(vs)-1]) // searchParams.set per incoming pair: the last value of a repeat wins
	}
	target.RawQuery = q.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// connectedPage is app/slack/connected's page, verbatim.
const connectedPage = `<!doctype html><meta charset="utf-8"><title>Connecting Slack…</title>
<style>
  :root { color-scheme: light dark }
  body { font: 15px/1.6 ui-sans-serif, system-ui, sans-serif; margin: 0;
         display: grid; place-items: center; min-height: 100vh; text-align: center }
  main { max-width: 32rem; padding: 2rem }
  h1 { font-size: 1.25rem; margin: 0 0 .5rem }
  p { margin: .25rem 0; opacity: .8 }
  .bad { color: #c0392b }
</style>
<main><h1 id="t">Connecting Slack…</h1><p id="m">One moment.</p></main>
<script>
  var t = document.getElementById("t"), m = document.getElementById("m");
  function say(title, msg, bad) {
    t.textContent = title; m.textContent = msg;
    if (bad) m.className = "bad";
  }
  var p = new URLSearchParams(location.hash.slice(1));
  // Drop the fragment either way: it holds the tokens, and leaving it in the
  // address bar puts them in history and in whatever the next screenshot grabs.
  history.replaceState(null, "", location.pathname);
  if (p.get("error")) {
    say("Slack did not grant access", p.get("error"), true);
  } else if (!p.get("user_token")) {
    say("No user token", "Slack returned none — check the app's User Token Scopes.", true);
  } else {
    fetch(location.pathname, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        state: p.get("state") || "",
        user_token: p.get("user_token") || "",
        bot_token: p.get("bot_token") || "",
        team: p.get("team") || "",
      }),
    })
      .then(function (r) { return r.json().then(function (j) { return { ok: r.ok, j: j }; }); })
      .then(function (r) {
        if (!r.ok) return say("Could not connect Slack", r.j.error || "The host refused it.", true);
        say(r.j.team ? "Connected to " + r.j.team : "Slack connected", "You can close this page.");
      })
      .catch(function (e) { say("Could not reach StackBoard", String(e), true); });
  }
</script>`
