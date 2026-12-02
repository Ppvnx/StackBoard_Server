package toolbox

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/contract"
)

func TestTokenIn(t *testing.T) {
	tok := "sk-ant-oat01-" + strings.Repeat("A", 30) + "_-" + strings.Repeat("b", 20)
	for name, c := range map[string]struct{ out, want string }{
		"plain":            {"Your token:\n" + tok + "\n\nStore this token securely.", tok},
		"cursor-broken":    {tok[:20] + "\n  " + tok[20:50] + " " + tok[50:] + "\nStore this token securely", tok},
		"tight sentinel":   {tok + "Storethistokensecurely", tok},
		"export sentinel":  {tok + "\nexport CLAUDE_CODE_OAUTH_TOKEN=…", tok},
		"won’t be shown":   {tok + " You won’t be able to see it again", tok},
		"too short":        {"sk-ant-oat01-short", ""},
		"nothing":          {"no token here", ""},
		"prose after only": {"sk-ant-", ""},
	} {
		if got := tokenIn(c.out); got != c.want {
			t.Errorf("%s: tokenIn = %q, want %q", name, got, c.want)
		}
	}
}

func TestFindURL(t *testing.T) {
	for in, want := range map[string]string{
		"Docs: https://docs.example.invalid/setup.\nhttps://claude.ai/oauth/authorize?x=1).": "https://claude.ai/oauth/authorize?x=1",
		"See https://docs.example.invalid/setup.":                                            "https://docs.example.invalid/setup",
		"nothing yet": "",
	} {
		if got := findURL(in); got != want {
			t.Errorf("findURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCleanAndUnwrap(t *testing.T) {
	raw := "\x1b[1mOpen\x1b[0m \x1b]8;;https://x.invalid\x1b\\link\x1b]8;;\x07\r\nhttps://claude.ai/oauth/auth\norize?code=true\n&state=1\n> Paste here"
	if got := clean([]byte(raw)); got != "Open link\nhttps://claude.ai/oauth/authorize?code=true&state=1\n> Paste here" {
		t.Fatalf("clean = %q", got)
	}
}

// fakeCLI stands in for `claude setup-token`: it prints a logo link, then the authorization URL, reads
// the pasted code from its TTY and answers with a token broken across lines — or an OAuth error.
func fakeCLI(onCode string) []string {
	return []string{"/bin/sh", "-c", `printf 'Browse to:\n\033[2mhttps://claude.ai/oauth/authorize?code=true&client_id=abc&state=xyz\033[0m\n\nDocs: https://docs.example.invalid/setup.\n\nPaste code here > '
read code
` + onCode + `
sleep 30`}
}

const okAnswer = `printf '\nYour token:\n\nsk-ant-oat01-ABCDEFGHIJ\nKLMNOPQRSTUVWXYZ abcdef\n\nStore this token securely.\n'`

func TestSetupTokenCapture(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no PTY")
	}
	st := &SetupTokens{Command: fakeCLI(okAnswer)}
	id, url, err := st.Start()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(id, "sut_") || url != "https://claude.ai/oauth/authorize?code=true&client_id=abc&state=xyz" {
		t.Fatalf("start = %q %q ", id, url)
	}
	if _, done, tr, ok := st.State(id); !ok || done || !strings.Contains(tr, "Paste code here") {
		t.Fatalf("status = %v %v %q", ok, done, tr)
	}
	tok, err := st.Submit(id, " the-code \n")
	if err != nil {
		t.Fatal(err)
	}
	if tok != "sk-ant-oat01-ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef" {
		t.Fatalf("token = %q", tok)
	}
	// Capturing the token hangs the CLI up, and its exit ends the session.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, _, ok := st.State(id); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the session outlived the captured token")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := st.Submit(id, "again"); err == nil || err.Error() != "session expired" {
		t.Fatalf("submit after = %v", err)
	}
}

func TestSetupTokenRejectsABadCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no PTY")
	}
	st := &SetupTokens{Command: fakeCLI(`printf '\nOAuth error: Invalid code. Please make sure the full code was copied\n'`)}
	id, _, err := st.Start()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = st.Submit(id, "wrong")
	e, ok := err.(*errTranscript)
	if !ok || e.msg != "OAuth error: Invalid code. Please make sure the full code was copied" {
		t.Fatalf("err = %#v", err)
	}
	if e.transcript == nil || !strings.Contains(*e.transcript, "Paste code here") {
		t.Fatalf("transcript = %v", e.transcript)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("waited out the timeout instead of reading the error")
	}
	st.Cancel(id)
	if _, _, _, ok := st.State(id); ok {
		t.Fatal("cancel left the session")
	}
}

func TestSetupTokenStartFailures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no PTY")
	}
	st := &SetupTokens{Command: []string{"/bin/sh", "-c", "echo 'claude: not logged in'; exit 3"}}
	if _, _, err := st.Start(); err == nil || err.Error() != "claude: not logged in" {
		t.Fatalf("an exiting CLI = %v", err)
	}
	st = &SetupTokens{Command: []string{"/nonexistent/claude-binary", "setup-token"}}
	if _, _, err := st.Start(); err == nil || err.Error() != "claude setup-token exited" {
		t.Fatalf("a missing CLI = %v", err)
	}
	if len(st.sessions) != 0 {
		t.Fatalf("a failed start left %d sessions", len(st.sessions))
	}
}

func call(t *testing.T, srv *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return res.StatusCode, out
}

func TestRoutes(t *testing.T) {
	t.Setenv("STACKBOARD_VALIDATE_RESPONSES", "1")
	mux := http.NewServeMux()
	Register(mux, &SetupTokens{})
	srv := httptest.NewServer(contract.Handler(mux))
	defer srv.Close()

	code, list := call(t, srv, "GET", "/api/v2/toolbox", "")
	if code != 200 {
		t.Fatalf("toolbox = %d %v", code, list)
	}
	items := list["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["id"] != "kill-playwright" || items[1].(map[string]any)["id"] != "kill-simulators" {
		t.Fatalf("items = %v", items)
	}
	for i, path := range []string{"/api/v2/toolbox/kill-playwright", "/api/v2/toolbox/kill-simulators"} {
		code, res := call(t, srv, "POST", path, `{"dry_run":true}`)
		if code != 200 || res["killed"] != float64(0) || res["matched"] != items[i].(map[string]any)["matched"] {
			t.Fatalf("%s dry run = %d %v", path, code, res)
		}
	}
	if code, _ := call(t, srv, "POST", "/api/v2/toolbox/kill-playwright", `{"dry_run":"yes"}`); code != 400 {
		t.Fatalf("a non-boolean dry_run = %d", code)
	}

	if code, _ := call(t, srv, "POST", "/api/v2/launchers/setup-token", `{}`); code != 400 {
		t.Fatalf("no action = %d", code)
	}
	if code, _ := call(t, srv, "POST", "/api/v2/launchers/setup-token", `{"action":"submit"}`); code != 400 {
		t.Fatalf("submit without fields = %d", code)
	}
	if code, e := call(t, srv, "POST", "/api/v2/launchers/setup-token", `{"action":"status","session_id":"sut_nope"}`); code != 404 || e["error"].(map[string]any)["message"] != `setup-token session "sut_nope" not found` {
		t.Fatalf("status unknown = %d %v", code, e)
	}
	code, res := call(t, srv, "POST", "/api/v2/launchers/setup-token", `{"action":"cancel","session_id":"sut_nope"}`)
	want := map[string]any{"session_id": "sut_nope", "url": nil, "token": nil, "done": true, "transcript": nil}
	if code != 200 || len(res) != len(want) {
		t.Fatalf("cancel = %d %v", code, res)
	}
	for k, v := range want {
		if res[k] != v {
			t.Fatalf("cancel[%s] = %v, want %v", k, res[k], v)
		}
	}
	code, e := call(t, srv, "POST", "/api/v2/launchers/setup-token", `{"action":"submit","session_id":"sut_nope","code":"c"}`)
	if code != 400 || e["error"].(map[string]any)["message"] != "session expired" {
		t.Fatalf("submit unknown = %d %v", code, e)
	}
	if d := e["error"].(map[string]any)["details"].(map[string]any); d["transcript"] != nil || len(d) != 1 {
		t.Fatalf("details = %v", d)
	}
}
