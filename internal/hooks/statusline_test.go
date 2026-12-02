package hooks

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// recorder is a host that records every POST (path + body).
func recorder(t *testing.T, reply string, status int) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, r.URL.String()+" "+string(b))
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), got...) }
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// The bar the .mjs drew for this input, byte for byte (captured from statusline-command.mjs).
func TestStatuslineDrawsTheBar(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	in := `{"model": {"id": "claude-opus-5[1m]", "display_name": "Opus 5"}, "workspace": {"current_dir": "/tmp/w/SB-2/a", "added_dirs": ["/tmp/w/SB-2/b"]}, "context_window": {"used_percentage": 72.5, "context_window_size": 1000000}, "effort": {"level": "high"}, "permissions": {"defaultMode": "bypassPermissions"}}`
	want := "\x1b[92m[T]\x1b[0m \x1b[2;3mMax\x1b[0m\x1b[2;37m | \x1b[0m\x1b[96mOpus 5\x1b[0m\x1b[2;3m@high\x1b[0m\x1b[2;3m@1M\x1b[0m\x1b[2;37m | \x1b[0m\x1b[93m██████████\x1b[0m\x1b[2;37m░░░░\x1b[0m \x1b[93m72%\x1b[0m\n" +
		"\x1b[92mUSER\x1b[0m\x1b[2;37m@\x1b[0m\x1b[94m/tmp/w/SB-2\x1b[0m\x1b[2;37m/{\x1b[0m\x1b[94ma\x1b[0m\x1b[2;37m|\x1b[0m\x1b[94mb\x1b[0m\x1b[2;37m}\x1b[0m\n" +
		"\x1b[91m▶▶ bypass permissions on\x1b[0m"
	var out bytes.Buffer
	env := envOf(map[string]string{"COLUMNS": "100", "STACKBOARD_LAUNCHER_NAME": "Max", "STACKBOARD_TRACING": "1", "STACKBOARD_SETTINGS": "/nonexistent"})
	if code := Statusline(strings.NewReader(in), &out, env); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := strings.Replace(out.String(), username(), "USER", 1); got != want {
		t.Errorf("bar\n got %q\nwant %q", got, want)
	}
	if got := clip("\x1b[94m"+strings.Repeat("x", 50), 37); got != "\x1b[94m"+strings.Repeat("x", 37)+"\x1b[0m" {
		t.Errorf("clip %q", got)
	}
}

func TestStatuslineReportsOncePerChange(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	srv, got := recorder(t, "{}", 200)
	env := envOf(map[string]string{"HOOK_BASE_URL": srv.URL, "STACKBOARD_RUN_ID": "99", "STACKBOARD_SETTINGS": "/nonexistent"})
	in := `{"model":{"display_name":"Opus 5","id":"claude-opus-5"},"context_window":{"used_percentage":42.4,"context_window_size":200000},"workspace":{"current_dir":"/tmp/sb-fixture"}}`
	for range 2 {
		Statusline(strings.NewReader(in), io.Discard, env)
	}
	want := map[string]bool{
		`/api/runs/context?run=99 {"cwd":"/tmp/sb-fixture","tokens":84800}`:                               true,
		`/api/runs/model?run=99 {"cwd":"/tmp/sb-fixture","modelId":"claude-opus-5","modelName":"Opus 5"}`: true,
	}
	if r := got(); len(r) != 2 || !want[r[0]] || !want[r[1]] {
		t.Errorf("reports %q", r)
	}
}

func TestStatuslineNamesABedrockARN(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	p := filepath.Join(t.TempDir(), "settings.json")
	_ = os.WriteFile(p, []byte(`{"providers":[{"env":{"ANTHROPIC_DEFAULT_SONNET_MODEL":"arn:x","ANTHROPIC_DEFAULT_SONNET_MODEL_NAME":"Sonnet (Bedrock)"}}]}`), 0o644)
	var out bytes.Buffer
	Statusline(strings.NewReader(`{"model":{"id":"arn:x","display_name":"arn:x"}}`), &out, envOf(map[string]string{"STACKBOARD_SETTINGS": p}))
	if s := out.String(); !strings.Contains(s, "Sonnet (Bedrock)") || strings.Contains(s, "arn:") {
		t.Errorf("bar %q", s)
	}
}
