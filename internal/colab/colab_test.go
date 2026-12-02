package colab

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/gmail"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Pins test/colab-bridge.test.mjs and the Colab half of test/api-v2/colab.test.mjs.

func TestBridgeAnswersEveryRequestAndNoNotification(t *testing.T) {
	in := strings.NewReader("{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\nnot json\n{\"jsonrpc\":\"2.0\",\"id\":7,\"method\":\"tools/list\"}\n")
	var out bytes.Buffer
	if err := RunBridge(context.Background(), in, &out, "/nonexistent/adc.json"); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("%q", out.String())
	}
	var got struct {
		ID    int `json:"id"`
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(lines[0]), &got)
	if got.ID != 7 || got.Error.Code != -32603 || !strings.HasPrefix(got.Error.Message, "Colab is not connected — no credential at /nonexistent/adc.json (ENOENT)") {
		t.Fatal(lines[0])
	}
}

func TestReply(t *testing.T) {
	if got := Reply(json.RawMessage("1"), 200, "{\n \"jsonrpc\": \"2.0\", \"id\": 1, \"result\": {}\n}"); got != `{"jsonrpc":"2.0","id":1,"result":{}}` {
		t.Fatal(got)
	}
	got := Reply(json.RawMessage("2"), 403, "API not enabled")
	if got != `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"Colab MCP answered HTTP 403: API not enabled"}}` {
		t.Fatal(got)
	}
}

// The bridge through a fake Google: the refresh, a request passed through, a notification posted
// but unanswered, and the token cached across calls.
func TestBridgeRoundTrip(t *testing.T) {
	var tokens, posts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			tokens++
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "expires_in": 3600, "scope": Scope})
		case "/mcp":
			posts++
			if r.Header.Get("authorization") != "Bearer at" || r.Header.Get("x-goog-user-project") != "" {
				w.WriteHeader(401)
				return
			}
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			if m["id"] == nil {
				w.WriteHeader(202)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": m["id"], "result": map[string]any{"tools": []any{}}})
		}
	}))
	defer srv.Close()
	oldT, oldM := TokenURL, MCPURL
	TokenURL, MCPURL = srv.URL+"/token", srv.URL+"/mcp"
	defer func() { TokenURL, MCPURL = oldT, oldM; cached = nil }()
	cred := filepath.Join(t.TempDir(), "adc.json")
	_ = os.WriteFile(cred, []byte(`{"type":"authorized_user","client_id":"c","client_secret":"s","refresh_token":"r"}`), 0o600)
	in := strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":\"a\",\"method\":\"tools/list\"}\n{\"jsonrpc\":\"2.0\",\"method\":\"notifications/x\"}\n{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\"}")
	var out bytes.Buffer
	_ = RunBridge(context.Background(), in, &out, cred)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || posts != 3 {
		t.Fatalf("lines %q posts %d", lines, posts)
	}
	n := tokens
	if _, err := Auth(context.Background(), cred); err != nil || tokens != n {
		t.Fatal("the token is cached until it nears expiry", err)
	}
	ids := map[string]bool{}
	for _, l := range lines {
		var m map[string]json.RawMessage
		_ = json.Unmarshal([]byte(l), &m)
		ids[string(m["id"])] = true
	}
	if !ids[`"a"`] || !ids["2"] {
		t.Fatal(lines)
	}
}

func TestBrowserOpenArgv(t *testing.T) {
	u := "https://accounts.google.com/o/oauth2/v2/auth?a=1&b=2"
	for goos, want := range map[string][]string{"darwin": {"open", u}, "windows": {"cmd", "/c", "start", "", u}, "linux": {"xdg-open", u}} {
		if got := BrowserOpenArgv(goos, u); !reflect.DeepEqual(got, want) {
			t.Fatal(goos, got)
		}
	}
}

func newService(t *testing.T, doc string) *Service {
	dir := t.TempDir()
	t.Setenv("STACKBOARD_DB", filepath.Join(dir, "db.sqlite"))
	path := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(path, []byte(doc), 0o600)
	st, err := settings.Open(path, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return &Service{Store: st}
}

func TestConnectWithoutAClientSaysWhere(t *testing.T) {
	s := newService(t, `{}`)
	if o := s.Connect(context.Background()); o.OK || !strings.Contains(o.Detail, "Settings → Google") {
		t.Fatal(o)
	}
}

func TestCallbackNobodyWaitsOnWritesNothing(t *testing.T) {
	s := newService(t, `{}`)
	ok, detail := s.CompleteOAuth(context.Background(), "x", "colab:forged", "")
	if ok || detail != "this sign-in was not started from StackBoard, or it expired" {
		t.Fatal(detail)
	}
	if _, err := os.Stat(CredentialsPath()); err == nil {
		t.Fatal("a credential was written")
	}
}

// A pending Connect settled by its callback: the credential (0600), the MCP row once, the request
// released with ok.
func TestCompleteWritesCredentialAndRow(t *testing.T) {
	s := newService(t, `{"google":{"client_id":"cid","client_secret":"sec"},"mcp":{"servers":[]}}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("code") != "the-code" || r.PostForm.Get("grant_type") != "authorization_code" {
			w.WriteHeader(400)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"refresh_token": "rt", "scope": Scope + " openid email"})
	}))
	defer srv.Close()
	old := gmail.TokenURL
	gmail.TokenURL = srv.URL
	defer func() { gmail.TokenURL = old }()
	p := &pendingConnect{nonce: "n1", done: make(chan Outcome, 1)}
	s.pending = p
	if ok, d := s.CompleteOAuth(context.Background(), "the-code", "colab:n1", ""); !ok {
		t.Fatal(d)
	}
	if o := <-p.done; !o.OK {
		t.Fatal(o)
	}
	st, _ := os.Stat(CredentialsPath())
	b, _ := os.ReadFile(CredentialsPath())
	if st == nil || st.Mode().Perm() != 0o600 || !strings.Contains(string(b), `"type":"authorized_user"`) {
		t.Fatal(string(b))
	}
	if err := s.ensureRow(); err != nil { // a second Connect never re-adds it
		t.Fatal(err)
	}
	servers, _ := s.Store.Get().Lookup("mcp", "servers").([]any)
	if len(servers) != 1 || servers[0].(*settings.Obj).Get("command") != "stackboard" {
		t.Fatal(servers)
	}
	if MCPServer().Env["COLAB_CREDENTIALS"] != CredentialsPath() || MCPServer().Args[1] != "colab" {
		t.Fatal(MCPServer())
	}
}
