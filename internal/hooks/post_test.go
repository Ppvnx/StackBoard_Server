package hooks

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A stub of the github port's classifier: `gh pr create` is a PR write, everything else is not.
var stubPR = &PRActions{
	BashAction: func(cmd string) string {
		if strings.HasPrefix(cmd, "gh pr create") {
			return "create"
		}
		return ""
	},
	Attach:             func(string) string { return "owned" },
	HostDownDenyReason: func(a string) string { return "host down: " + a },
}

const createPayload = `{"tool_name":"Bash","tool_input":{"command":"gh pr create --fill"}}`

func runPost(t *testing.T, base string, tmpl, body string, pr *PRActions, extra ...string) string {
	t.Helper()
	var out bytes.Buffer
	env := map[string]string{"HOOK_BASE_URL": base, "STACKBOARD_RUN_ID": "7"}
	if code := Post(append([]string{tmpl}, extra...), strings.NewReader(body), &out, func(k string) string { return env[k] }, pr); code != 0 {
		t.Fatalf("exit %d: a hook never fails a turn", code)
	}
	return out.String()
}

func TestPostRelaysOnlyAVerdict(t *testing.T) {
	var gotURL, gotBody string
	reply := `{"ok":true,"decision":"allow"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotURL, gotBody = r.URL.String(), string(b)
		_, _ = io.WriteString(w, reply)
	}))
	defer srv.Close()
	pre := "$HOOK_BASE_URL/api/agent-hooks/PreToolUse?run=$STACKBOARD_RUN_ID"
	if out := runPost(t, srv.URL, pre, createPayload, stubPR); out != "" {
		t.Errorf("an allow is not relayed (it would read as hook output): %q", out)
	}
	if gotURL != "/api/agent-hooks/PreToolUse?run=7" || gotBody != createPayload {
		t.Errorf("posted %s %s", gotURL, gotBody)
	}
	reply = string(denyJSON("queued instead"))
	if out := runPost(t, srv.URL, pre, createPayload, stubPR); out != reply {
		t.Errorf("deny relayed as %q", out)
	}
	reply = string(blockJSON("StackBoard: off"))
	if out := runPost(t, srv.URL, "$HOOK_BASE_URL/api/agent-hooks/PreCompact?run=$STACKBOARD_RUN_ID", `{}`, stubPR); out != reply {
		t.Errorf("block relayed as %q", out)
	}
}

func TestPostFailsClosedOnlyForAPRWriteWhileTheHostIsDown(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	down := "http://" + l.Addr().String()
	_ = l.Close()
	pre := "$HOOK_BASE_URL/api/agent-hooks/PreToolUse?run=$STACKBOARD_RUN_ID"
	if out := runPost(t, down, pre, createPayload, stubPR); out != string(denyJSON("host down: create")) {
		t.Errorf("a PR write with the host down: %q", out)
	}
	if out := runPost(t, down, pre, `{"tool_name":"Bash","tool_input":{"command":"ls"}}`, stubPR); out != "" {
		t.Errorf("any other command fails OPEN: %q", out)
	}
	if out := runPost(t, down, "$HOOK_BASE_URL/api/agent-hooks/PostToolUse?run=$STACKBOARD_RUN_ID", createPayload, stubPR); out != "" {
		t.Errorf("only PreToolUse decides: %q", out)
	}
	if out := runPost(t, down, pre, createPayload, nil); out != "" {
		t.Errorf("no classifier degrades to report-only: %q", out)
	}
	// The host answered, but not with a verdict: the same as unreachable for a PR write.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(502) }))
	defer srv.Close()
	if out := runPost(t, srv.URL, pre, createPayload, stubPR); out != string(denyJSON("host down: create")) {
		t.Errorf("a 502 with no verdict: %q", out)
	}
}

// --retry-refused re-posts while the host refuses the connection (a bounce), so a Stop is not lost.
func TestPostRetriesARefusedStop(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	_ = l.Close()
	got := make(chan string, 1)
	go func() {
		time.Sleep(1200 * time.Millisecond)
		l2, err := net.Listen("tcp", addr)
		if err != nil {
			return
		}
		_ = http.Serve(l2, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			got <- string(b)
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
	}()
	runPost(t, "http://"+addr, "$HOOK_BASE_URL/api/agent-hooks/Stop?run=$STACKBOARD_RUN_ID", `{"stop":1}`, nil, "--retry-refused")
	select {
	case b := <-got:
		if b != `{"stop":1}` {
			t.Errorf("retried body %q", b)
		}
	default:
		t.Error("the Stop was dropped instead of retried")
	}
}

func TestRunCLIEventShorthand(t *testing.T) {
	var gotURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gotURL = r.URL.String() }))
	defer srv.Close()
	env := map[string]string{"HOOK_BASE_URL": srv.URL, "STACKBOARD_RUN_ID": "9"}
	var out, errOut bytes.Buffer
	if code := RunCLI([]string{"SessionEnd"}, strings.NewReader("{}"), &out, &errOut, func(k string) string { return env[k] }, nil); code != 0 {
		t.Fatal(errOut.String())
	}
	if gotURL != "/api/agent-hooks/SessionEnd?run=9" {
		t.Errorf("posted to %s", gotURL)
	}
	if code := RunCLI([]string{"../x"}, nil, &out, &errOut, func(string) string { return "" }, nil); code != 2 {
		t.Error("a non-event is refused")
	}
}
