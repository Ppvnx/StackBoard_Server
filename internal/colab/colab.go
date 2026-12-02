// Package colab is the bundled `colab` extension (lib/colab.ts, lib/colab_mcp.mjs and the
// mcp-servers/colab bridge): Google's hosted Colab MCP as a Settings → MCP row that resolves to a
// token-refreshing stdio bridge, its Connect button, the `colab` probe and the compute-unit balance.
//
// Connect rides the board's ONE Google OAuth client and its registered redirect, asking for the
// Colab scope alone (+openid email) — a separate token from the Email feed's, so neither consent
// narrows the other — and no quota project: the client's own project meters the calls. With Chrome
// it opens the consent page in a dedicated profile (colab-browser beside the database), and the same
// window then reads the balance off Colab's signup page; that sign-in is what later headless reads
// ride.
package colab

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/gmail"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/ssobrowser"
)

// Scope is the Colab grant; Connect also asks for `openid email` (the compute-unit endpoint answered
// 401 to a colaboratory-only token).
const Scope = "https://www.googleapis.com/auth/colaboratory"

const (
	waitConnect = 3 * time.Minute // how long Connect holds its request for the sign-in
	signupURL   = "https://colab.research.google.com/signup"
)

// balanceJS is the page JS the sign-in window and the headless reads evaluate: the balance the
// signup page prints, or null until it does. On the "Colab connected" callback page it moves on to
// the signup page, so Connect's one window ends where the balance is.
// ponytail: scrapes the page's own sentence (through its shadow roots) — the ceiling is Google
// rewording it; the page's GetUserInfo RPC is the upgrade.
var balanceJS = `(() => {
  if (document.title === "Colab connected") { location.replace(` + mustJSON(signupURL) + `); return null; }
  if (location.host !== "colab.research.google.com") return null;
  const out = [];
  const walk = (n) => { if (n.shadowRoot) walk(n.shadowRoot); for (const c of n.childNodes) c.nodeType === 3 ? out.push(c.textContent) : walk(c); };
  walk(document.body || document);
  const m = out.join(" ").replace(/\s+/g, " ").match(/You currently have ([\d.,]+) compute units/);
  return m ? Number(m[1].replace(/,/g, "")) : null;
})()`

func mustJSON(s string) string { b, _ := json.Marshal(s); return string(b) }

// Outcome is Connect's answer and the callback's.
type Outcome struct {
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// Balance is the compute-unit balance and when it was read (ms).
type Balance struct {
	Units float64
	At    int64
}

// Check is the `colab` probe's verdict (status_checks' Check).
type Check struct {
	ID, Label string
	OK        bool
	Detail    string
	Hint      string
}

// Service holds the one pending Connect, the in-flight balance read and its last failure.
type Service struct {
	Store *settings.Store
	// RefreshUsage triggers an unforced usage-snapshot rebuild (the sidebar picks the balance up now
	// rather than at the next tick). nil: nothing.
	RefreshUsage func()

	mu           sync.Mutex
	pending      *pendingConnect
	reading      chan struct{}
	lastBalance  *Balance
	balanceError string
}

type pendingConnect struct {
	nonce string
	done  chan Outcome
}

// CredentialsPath is colab-credentials.json beside the database (test-host isolation).
func CredentialsPath() string {
	return filepath.Join(filepath.Dir(paths.DB()), "colab-credentials.json")
}

func profileDir() string { return filepath.Join(filepath.Dir(paths.DB()), "colab-browser") }

// MCPServer is the bridge as a launch entry: this binary's `mcp colab`, reading the credential.
// toResolvedMcpServer answers it for the `colab` row (whose own command/args are display only).
func MCPServer() pty.McpServer {
	exe, err := os.Executable()
	if err != nil {
		exe = "stackboard"
	}
	return pty.McpServer{ID: "colab", Transport: "stdio", Command: exe, Args: []string{"mcp", "colab"},
		Env: map[string]string{"COLAB_CREDENTIALS": CredentialsPath()}}
}

// BrowserOpenArgv is browserOpenArgv: each platform's own opener for a URL.
func BrowserOpenArgv(goos, u string) []string {
	switch goos {
	case "darwin":
		return []string{"open", u}
	case "windows":
		return []string{"cmd", "/c", "start", "", u}
	}
	return []string{"xdg-open", u}
}

func (s *Service) settle(o Outcome) {
	s.mu.Lock()
	p := s.pending
	s.pending = nil
	s.mu.Unlock()
	if p != nil {
		p.done <- o
	}
}

func (s *Service) client() (id, secret string) {
	st := s.Store.Get()
	a, _ := st.Lookup("google", "client_id").(string)
	b, _ := st.Lookup("google", "client_secret").(string)
	return api.JSTrim(a), api.JSTrim(b)
}

// Connect is connectColab — the extension's setup action. Holds the request until the callback
// settles it or three minutes pass; a newer Connect settles an older one.
func (s *Service) Connect(context.Context) Outcome {
	id, secret := s.client()
	if id == "" || secret == "" {
		return Outcome{false, "Colab signs in through your Google OAuth client — add it on Settings → Google first."}
	}
	s.settle(Outcome{false, "a newer Connect replaced this one"})
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	nonce := hex.EncodeToString(b)
	q := url.Values{"client_id": {id}, "redirect_uri": {gmail.RedirectURI()}, "response_type": {"code"},
		"scope": {Scope + " openid email"}, "access_type": {"offline"}, "prompt": {"consent"}, "state": {"colab:" + nonce}}
	consent := gmail.AuthURL + "?" + q.Encode()
	p := &pendingConnect{nonce: nonce, done: make(chan Outcome, 1)}
	s.mu.Lock()
	s.pending = p
	s.mu.Unlock()
	timer := time.AfterFunc(waitConnect, func() { s.settleIf(p, Outcome{false, "no sign-in within three minutes — press Connect again"}) })
	defer timer.Stop()
	if ssobrowser.FindChrome(ssobrowser.ChromePaths) != "" {
		go func() {
			r := ssobrowser.EvaluateAfterSignIn(ssobrowser.Options{URL: consent, ProfileDir: profileDir(), Expression: balanceJS, Timeout: waitConnect})
			if r.OK {
				log.Printf("[colab] Connect window: read %v compute units", r.Value)
				if s.RefreshUsage != nil {
					s.RefreshUsage()
				}
				return
			}
			log.Printf("[colab] Connect window: %s", r.Detail)
			s.settleIf(p, Outcome{false, r.Detail})
		}()
	} else {
		argv := BrowserOpenArgv(runtime.GOOS, consent)
		if err := exec.Command(argv[0], argv[1:]...).Start(); err != nil {
			s.settleIf(p, Outcome{false, "could not open a browser: " + err.Error()})
		}
	}
	return <-p.done
}

// settleIf settles p only while it is still the pending Connect (a late timer or window is a no-op).
func (s *Service) settleIf(p *pendingConnect, o Outcome) {
	s.mu.Lock()
	if s.pending != p {
		s.mu.Unlock()
		return
	}
	s.pending = nil
	s.mu.Unlock()
	p.done <- o
}

// CompleteOAuth is completeColabOAuth, the shared callback's Colab half: a state that is not the
// pending one writes nothing; else exchange the code, require a refresh token and the Colab scope,
// write the credential (0600), add the MCP row once, release the waiting Connect.
func (s *Service) CompleteOAuth(ctx context.Context, code, state, oauthErr string) (bool, string) {
	s.mu.Lock()
	p := s.pending
	s.mu.Unlock()
	if p == nil || state != "colab:"+p.nonce {
		return false, "this sign-in was not started from StackBoard, or it expired"
	}
	o := s.complete(ctx, code, oauthErr)
	s.settleIf(p, o)
	return o.OK, o.Detail
}

func (s *Service) complete(ctx context.Context, code, oauthErr string) Outcome {
	if oauthErr != "" {
		return Outcome{false, "Google answered: " + oauthErr}
	}
	if code == "" {
		return Outcome{false, "no authorization code was returned"}
	}
	id, secret := s.client()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	form := url.Values{"code": {code}, "client_id": {id}, "client_secret": {secret}, "redirect_uri": {gmail.RedirectURI()},
		"grant_type": {"authorization_code"}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gmail.TokenURL, strings.NewReader(form.Encode()))
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return Outcome{false, err.Error()}
	}
	defer res.Body.Close()
	var t map[string]any
	_ = json.NewDecoder(res.Body).Decode(&t)
	str := func(k string) string { v, _ := t[k].(string); return v }
	if str("refresh_token") == "" {
		why := str("error_description")
		if why == "" {
			why = str("error")
		}
		if why == "" {
			why = "Google returned no refresh token"
		}
		return Outcome{false, why}
	}
	if !strings.Contains(fmt.Sprint(t["scope"]), Scope) {
		return Outcome{false, "the Colab permission was not granted"}
	}
	cred, _ := json.Marshal(struct {
		Type         string `json:"type"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		RefreshToken string `json:"refresh_token"`
	}{"authorized_user", id, secret, str("refresh_token")})
	if err := os.WriteFile(CredentialsPath(), cred, 0o600); err != nil {
		return Outcome{false, err.Error()}
	}
	_ = os.Chmod(CredentialsPath(), 0o600) // an existing file keeps its mode through WriteFile
	if err := s.ensureRow(); err != nil {
		log.Printf("[colab] could not add the MCP row: %v", err)
	}
	s.mu.Lock()
	s.balanceError = "" // a fresh sign-in: the old balance failure is history
	s.mu.Unlock()
	return Outcome{true, "Colab is connected — sessions started from now on get the Colab tools."}
}

// ensureRow adds the Settings → MCP row that makes Colab a per-session toggle — once, never over a
// row the user already has.
func (s *Service) ensureRow() error {
	mcp, _ := settings.Clone(s.Store.Get().Lookup("mcp")).(*settings.Obj)
	if mcp == nil {
		mcp = settings.NewObj()
	}
	servers, _ := mcp.Get("servers").([]any)
	for _, sv := range servers {
		if o, ok := sv.(*settings.Obj); ok && o.Get("id") == "colab" {
			return nil
		}
	}
	// command/args are display only: launches take MCPServer.
	row := settings.NewObj("id", "colab", "label", "Colab", "enabled", true, "transport", "stdio", "command", "stackboard",
		"args", []any{"mcp", "colab"})
	mcp.Set("servers", append(servers, row))
	_, err := s.Store.Update(settings.NewObj("mcp", mcp))
	return err
}

// Probe is checkColab: an AUTHENTICATED call (tools/list answers without a token) — get_subscription —
// plus the last balance read's failure, so a lapsed browser session is a fault too.
func (s *Service) Probe(ctx context.Context) Check {
	c := Check{ID: "colab", Label: "Colab", Hint: "Press Connect on the Colab card (Extensions) and sign in with Google."}
	if _, err := os.Stat(CredentialsPath()); err != nil {
		c.Detail = "not connected"
		return c
	}
	tok, err := Auth(ctx, CredentialsPath())
	if err != nil {
		c.Detail = err.Error()
		return c
	}
	status, text, err := Post(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_subscription","arguments":{}}}`), tok)
	if err != nil {
		c.Detail = err.Error()
		return c
	}
	var body struct {
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text *string `json:"text"`
			} `json:"content"`
			Structured struct {
				Tier any `json:"tier"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(text), &body); err != nil {
		c.Detail = err.Error()
		return c
	}
	if body.Result == nil || body.Result.IsError {
		c.Detail = fmt.Sprintf("Colab MCP answered HTTP %d", status)
		if body.Result != nil && len(body.Result.Content) > 0 && body.Result.Content[0].Text != nil {
			c.Detail = *body.Result.Content[0].Text
		}
		return c
	}
	tier := ""
	if body.Result.Structured.Tier != nil {
		tier = strings.ToLower(strings.Replace(fmt.Sprint(body.Result.Structured.Tier), "SUBSCRIPTION_TIER_", "", 1))
	}
	name := "?"
	if tier != "" {
		name = strings.ToUpper(tier[:1]) + tier[1:]
	}
	c.Detail = "connected · Colab " + name
	s.mu.Lock()
	be := s.balanceError
	s.mu.Unlock()
	if be != "" {
		c.Detail += ", but " + be
		return c
	}
	c.OK = true
	return c
}

// Balance is colabBalance: the compute units, read headless off the signup page on the session
// Connect left in the profile; nil while the extension is off, before a Connect that had Chrome, or
// when the session lapsed. One read at a time — two Chromes cannot share a profile.
func (s *Service) Balance(context.Context) *Balance {
	if !s.Store.Get().ExtensionEnabled("colab") {
		return nil
	}
	if _, err := os.Stat(profileDir()); err != nil {
		return nil
	}
	s.mu.Lock()
	if wait := s.reading; wait != nil {
		s.mu.Unlock()
		<-wait
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.lastBalance
	}
	done := make(chan struct{})
	s.reading = done
	s.mu.Unlock()
	r := ssobrowser.EvaluateAfterSignIn(ssobrowser.Options{URL: signupURL, ProfileDir: profileDir(), Expression: balanceJS,
		Headless: true, Timeout: 30 * time.Second})
	if !r.OK {
		log.Printf("[colab] balance read: %s", r.Detail)
	}
	s.mu.Lock()
	defer func() { s.reading = nil; close(done); s.mu.Unlock() }()
	if !strings.HasPrefix(r.Detail, "a sign-in window is already open") { // a busy profile is a Connect mid-sign-in
		switch {
		case r.OK:
			s.balanceError = ""
		case strings.HasPrefix(r.Detail, "no sign-in within"):
			s.balanceError = "the sidebar can't read your compute units — the Google sign-in in StackBoard's Colab browser has lapsed"
		default:
			s.balanceError = "the compute-unit balance read failed: " + r.Detail
		}
	}
	s.lastBalance = nil
	if r.OK {
		if n, ok := r.Value.(float64); ok {
			s.lastBalance = &Balance{Units: n, At: time.Now().UnixMilli()}
		}
	}
	return s.lastBalance
}

// Register mounts POST /api/v2/colab/connect.
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("POST /api/v2/colab/connect", api.Handle(func(r *http.Request) (any, error) {
		return s.Connect(r.Context()), nil
	}))
}

// sliceUTF16 is s.slice(0, n) in UTF-16 code units.
func sliceUTF16(s string, n int) string {
	u := utf16.Encode([]rune(s))
	if len(u) <= n {
		return s
	}
	return string(utf16.Decode(u[:n]))
}
