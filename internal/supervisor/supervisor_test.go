package supervisor

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestResolveTrigger(t *testing.T) {
	if got := ResolveTrigger("darwin", "8442"); got != (Trigger{Kind: "signal", Signal: "SIGUSR2"}) {
		t.Errorf("darwin: %+v", got)
	}
	if ResolveTrigger("linux", "8442").Kind != "signal" {
		t.Error("linux uses the signal")
	}
	w := ResolveTrigger("windows", "8442")
	if w.Kind != "channel" || w.Channel != `\\.\pipe\stackboard-restart-8442` {
		t.Errorf("windows: %+v", w)
	}
	if w.Channel == ResolveTrigger("windows", "8452").Channel {
		t.Error("the pipe is namespaced by port, so two hosts don't collide")
	}
}

func tmpSock(t *testing.T) string {
	dir, err := os.MkdirTemp("", "sbr") // short: a unix socket path is capped near 104 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

// The channel branch, exercised over a unix socket path: Windows runs the same accept/read loop
// over a named pipe.
func TestChannelTrigger(t *testing.T) {
	ch := tmpSock(t)
	reasons := make(chan string, 1)
	uninstall := installTrigger(Trigger{Kind: "channel", Channel: ch}, func(r string) { reasons <- r })
	defer uninstall()

	// A connection that doesn't say "restart" never bounces the host.
	c, err := net.Dial("unix", ch)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Write([]byte("hello"))
	c.Close()
	if err := RequestRestart(ch); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-reasons:
		if !strings.Contains(r, "/api/restart") {
			t.Errorf("reason %q names the trigger", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the restart message never fired")
	}
	select {
	case r := <-reasons:
		t.Errorf("fired twice (the stray connection counted?): %q", r)
	case <-time.After(200 * time.Millisecond):
	}
	if RequestRestart(tmpSock(t)) == nil {
		t.Error("no supervisor listening must be an error")
	}
}

func TestParsePids(t *testing.T) {
	if got := parsePids("123\n456\n123\n\nx\n-1\n"); len(got) != 2 || got[0] != 123 || got[1] != 456 {
		t.Errorf("parsePids: %v", got)
	}
	if got := listenerProbe("darwin", "8442"); strings.Join(got, " ") != "lsof -ti :8442 -sTCP:LISTEN" {
		t.Errorf("posix probe: %v", got)
	}
	if got := listenerProbe("windows", "8442"); got[0] != "powershell.exe" || !strings.Contains(got[4], "-LocalPort 8442 -State Listen") {
		t.Errorf("windows probe: %v", got)
	}
}

func post(t *testing.T, h http.Handler, path, body string) (int, map[string]any) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader(body)))
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec.Code, m
}

// Unsupervised (this test process): an answer, not an error. The supervised path runs in TestServe.
func TestRestartRoutesUnsupervised(t *testing.T) {
	mux := http.NewServeMux()
	Register(mux, "8442")
	code, body := post(t, mux, "/api/v2/host/restart", `{"dry_run":true}`)
	if code != 200 || body["trigger"] != ResolveTrigger(runtime.GOOS, "8442").Kind || body["restarting"] != false {
		t.Errorf("dry run: %d %v", code, body)
	}
	if runtime.GOOS != "windows" && body["supervised"] != false {
		t.Errorf("no supervisor here: %v", body)
	}
	if code, body := post(t, mux, "/api/v2/host/restart", ``); code != 200 || body["restarting"] != false {
		t.Errorf("unsupervised restart: %d %v", code, body)
	}
	if code, body := post(t, mux, "/api/v2/host/restart", `{"dry_run":"yes"}`); code != 400 ||
		!strings.Contains(mustJSON(body), `"path":"dry_run"`) {
		t.Errorf("bad body: %d %v", code, body)
	}
	if runtime.GOOS != "windows" {
		if code, body := post(t, mux, "/api/restart", ``); code != 409 || body["ok"] != false {
			t.Errorf("legacy unsupervised: %d %v", code, body)
		}
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestOpenLogRotates(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 7; i++ {
		f := filepath.Join(dir, "prod-2026010"+string(rune('0'+i))+"-000000.log")
		_ = os.WriteFile(f, nil, 0o644)
		at := time.Now().Add(time.Duration(i-10) * time.Minute)
		_ = os.Chtimes(f, at, at)
	}
	_ = os.WriteFile(filepath.Join(dir, "dev-1.log"), nil, 0o644)
	f := openLog(dir, "prod-")
	f.Close()
	if !regexp.MustCompile(`/prod-\d{8}-\d{6}\.log$`).MatchString(filepath.ToSlash(f.Name())) {
		t.Errorf("name %s", f.Name())
	}
	var prod int
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if strings.HasPrefix(e.Name(), "prod-") {
			prod++
		}
	}
	if prod != keepLogs {
		t.Errorf("%d prod logs kept, want %d", prod, keepLogs)
	}
	if _, err := os.Stat(filepath.Join(dir, "dev-1.log")); err != nil {
		t.Error("another prefix's logs are not ours to rotate")
	}
	if _, err := os.Stat(filepath.Join(dir, "prod-20260106-000000.log")); err != nil {
		t.Error("the newest old log survives")
	}
}

// The TypeScript host behind the strangler: bound to loopback on its own port, PORT = the public one.
func TestLegacyChild(t *testing.T) {
	root := t.TempDir()
	t.Setenv("STACKBOARD_HOOK_URL", "")
	c, err := legacyChild(&Legacy{Root: root, Port: 9000, Node: "/n/node"}, "dev", "8442")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/n/node", "--import", "file://" + filepath.ToSlash(filepath.Join(root, "scripts", "host-gate.mjs")),
		filepath.Join(root, "node_modules", "next", "dist", "bin", "next"), "dev", "-H", "127.0.0.1", "-p", "9000"}
	if strings.Join(c.argv, "|") != strings.Join(want, "|") || c.port != "9000" || c.dir != root {
		t.Errorf("legacy child %+v", c)
	}
	env := strings.Join(c.env, "\n")
	if !strings.Contains(env, "\nPORT=8442") || !strings.Contains(env, "\nSTACKBOARD_HOOK_URL=http://localhost:8442") {
		t.Error("the legacy host must name the public port in every URL it hands out")
	}
	if _, err := legacyChild(&Legacy{Root: root, Port: 9000}, "prod", "8442"); err == nil {
		t.Error("prod without a production build must refuse to start")
	}
	if (&Legacy{Port: 9000}).URL() != "http://127.0.0.1:9000" {
		t.Error("URL")
	}
}
