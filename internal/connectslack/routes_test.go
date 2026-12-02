package connectslack

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func mount(t *testing.T, settingsJSON string) (*http.ServeMux, *settings.Store, *Nonce) {
	t.Helper()
	sp := filepath.Join(t.TempDir(), "settings.json")
	_ = os.WriteFile(sp, []byte(settingsJSON), 0o600)
	st, err := settings.Open(sp, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	n := &Nonce{}
	mux := http.NewServeMux()
	Register(mux, Deps{Settings: st, Nonce: n})
	return mux, st, n
}

func do(mux *http.ServeMux, method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = "localhost:9001"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func TestConnectSlackHandshake(t *testing.T) {
	mux, st, n := mount(t, `{"slack":{"oauth_broker_url":"https://broker.example/","bot_token":"old","default_channel":"eng"}}`)
	w := do(mux, "GET", "/slack/start", "")
	if w.Code != 302 {
		t.Fatal(w.Code)
	}
	loc, _ := url.Parse(w.Header().Get("Location"))
	if loc.Host != "broker.example" || loc.Path != "/slack/oauth/start" || loc.Query().Get("return_port") != "9001" {
		t.Fatalf("%s", loc)
	}
	state := loc.Query().Get("state")

	if w := do(mux, "POST", "/slack/connected", "{nope"); w.Code != 400 || !strings.Contains(w.Body.String(), "expected a JSON body") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := do(mux, "POST", "/slack/connected", `{"state":"guess","user_token":"xoxp-1"}`); w.Code != 400 || !strings.Contains(w.Body.String(), "Start again from Connect Slack") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := do(mux, "POST", "/slack/connected", `{"state":" `+state+` ","user_token":"  xoxp-1 ","team":"Acme"}`); w.Code != 200 || w.Body.String() != "{\"ok\":true,\"team\":\"Acme\"}\n" {
		t.Fatal(w.Code, w.Body.String()) // the wrong guess above did not burn it
	}
	s := st.Get()
	if s.Lookup("slack", "user_token") != "xoxp-1" || s.Lookup("slack", "bot_token") != "" || s.Lookup("slack", "default_channel") != "eng" {
		t.Fatalf("tokens written, the rest of the group kept: %s", settings.Stringify(s.Lookup("slack"), ""))
	}
	if n.Consume(state) {
		t.Fatal("a nonce is spent once")
	}

	page := do(mux, "GET", "/slack/connected", "")
	if page.Header().Get("Content-Type") != "text/html; charset=utf-8" || page.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(page.Body.String(), `history.replaceState(null, "", location.pathname);`) {
		t.Fatal("the page strips the fragment first")
	}
	cb := do(mux, "GET", "/api/slack/oauth/callback?code=abc&state=xyz", "")
	if cb.Code != 302 || cb.Header().Get("Location") != "https://broker.example/slack/oauth/callback?code=abc&state=xyz" {
		t.Fatal(cb.Code, cb.Header().Get("Location"))
	}
}

func TestConnectSlackWithdrawnAndUnconfigured(t *testing.T) {
	mux, _, n := mount(t, `{"extensions":{"disabled":["slack"]},"slack":{"oauth_broker_url":"https://b.example"}}`)
	v := n.Mint()
	for _, c := range [][2]string{{"GET", "/slack/start"}, {"GET", "/slack/connected"}, {"GET", "/api/slack/oauth/callback"}} {
		if w := do(mux, c[0], c[1], ""); w.Code != 404 || w.Body.String() != "Not Found" {
			t.Fatal(c, w.Code)
		}
	}
	if w := do(mux, "POST", "/slack/connected", `{"state":"`+v+`","user_token":"x"}`); w.Code != 404 {
		t.Fatal(w.Code)
	}
	if !n.Consume(v) {
		t.Fatal("a refused POST leaves the nonce unspent")
	}
	mux, _, _ = mount(t, `{}`)
	if w := do(mux, "GET", "/slack/start", ""); w.Code != 503 || !strings.Contains(w.Body.String(), "(Settings → Slack)") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := do(mux, "GET", "/api/slack/oauth/callback", ""); w.Code != 503 || strings.Contains(w.Body.String(), "Settings") {
		t.Fatal(w.Code, w.Body.String())
	}
}
