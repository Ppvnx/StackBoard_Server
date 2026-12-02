package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/auth"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// isolate points every on-disk location at a temp dir, as the conformance harness does.
func isolate(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("STACKBOARD_DB", filepath.Join(dir, "state", "db.sqlite"))
	t.Setenv("STACKBOARD_SETTINGS", filepath.Join(dir, "state", "settings.json"))
}

func do(h http.Handler, method, path, remote, body string, hdr ...string) (int, string) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = remote
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// The strangler contract: ported routes are served here, everything else — and, while a TS host is
// behind us, the settings writes and event-coupled routes — reaches the TypeScript host.
func TestStrangler(t *testing.T) {
	isolate(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ts:"+r.Method+" "+r.URL.Path)
	}))
	defer ts.Close()
	h, err := New(Config{Upstream: ts.URL})
	if err != nil {
		t.Fatal(err)
	}
	const local = "127.0.0.1:5000"

	if code, body := do(h, "GET", "/api/v2/healthz", local, ""); code != 200 || strings.HasPrefix(body, "ts:") {
		t.Errorf("ported route: %d %q", code, body)
	}
	for _, path := range []string{"/api/v2/settings", "/api/v2/columns", "/api/v2/agents", "/api/v2/launchers"} {
		if code, body := do(h, "GET", path, local, ""); code != 200 || strings.HasPrefix(body, "ts:") {
			t.Errorf("GET %s should be served by Go: %d %.80q", path, code, body)
		}
	}
	if _, body := do(h, "GET", "/api/v2/not-ported", local, ""); body != "ts:GET /api/v2/not-ported" {
		t.Errorf("unported route not forwarded: %q", body)
	}
	if _, body := do(h, "POST", "/api/v2/healthz", "[::1]:5000", ""); body != "ts:POST /api/v2/healthz" {
		t.Errorf("unported METHOD of a ported path not forwarded: %q", body)
	}
	for _, rt := range []string{"PATCH /api/v2/settings", "POST /api/v2/setup/presets/standard/apply",
		"DELETE /api/v2/agents/judge", "PATCH /api/v2/launchers/x", "GET /api/v2/events",
		"GET /api/events/stream", "POST /api/v2/auth/requests", "POST /api/agent-hooks/Stop",
		"GET /api/v2/manager", "POST /api/v2/projects"} {
		method, path, _ := strings.Cut(rt, " ")
		if _, body := do(h, method, path, local, "{}"); body != "ts:"+rt {
			t.Errorf("%s must stay with the TS host while it is behind us: %.80q", rt, body)
		}
	}

	isolate(t)
	noUp, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := do(noUp, "GET", "/api/v2/not-ported", local, ""); code != 404 {
		t.Errorf("no upstream: unported route should 404, got %d", code)
	}
	if code, body := do(noUp, "PATCH", "/api/v2/settings", local, `{"terminal":{"font_size":15}}`); code != 200 || !strings.Contains(body, `"font_size":15`) {
		t.Errorf("standalone: Go owns settings writes: %d %.120q", code, body)
	}
	if code, body := do(noUp, "PATCH", "/api/v2/settings", local, `{"terminal":"x"}`); code != 400 || !strings.Contains(body, "invalid_request") {
		t.Errorf("bad settings body: %d %.120q", code, body)
	}
}

// The token gate is in front of every route, the strangler proxy included.
func TestGateWired(t *testing.T) {
	isolate(t)
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	const remote = "203.0.113.9:5000"
	if code, _ := do(h, "GET", "/api/v2/settings", remote, ""); code != 401 {
		t.Errorf("remote request without a token: %d, want 401", code)
	}
	tok, err := auth.NewTokens(paths.AuthTokens()).Mint("test device")
	if err != nil {
		t.Fatal(err)
	}
	if code, body := do(h, "GET", "/api/v2/settings", remote, "", "Authorization", "Bearer "+tok.Token); code != 200 {
		t.Errorf("remote request with a minted token: %d %.120q", code, body)
	}
}

// PATCH /api/v2/settings through the whole front (gate → contract → route) answers exactly what the
// TS host answered on the settings golden corpus: status, and on a 400 zod's issues in zod's order.
func TestSettingsPatchGoldenThroughFront(t *testing.T) {
	b, err := os.ReadFile("../settings/testdata/golden_patch.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name   string          `json:"name"`
		Base   *string         `json:"base"`
		Body   string          `json:"body"`
		Status int             `json:"status"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			isolate(t)
			if c.Base != nil {
				p := paths.Settings()
				_ = os.MkdirAll(filepath.Dir(p), 0o755)
				if err := os.WriteFile(p, []byte(*c.Base), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			h, err := New(Config{})
			if err != nil {
				t.Fatal(err)
			}
			code, body := do(h, "PATCH", "/api/v2/settings", "127.0.0.1:1", c.Body)
			if code != c.Status {
				t.Fatalf("status %d, TS %d: %.200s", code, c.Status, body)
			}
			if code != 400 {
				return
			}
			var want, got struct{ Error any }
			_ = json.Unmarshal(c.Error, &want.Error)
			_ = json.Unmarshal([]byte(body), &got)
			if !reflect.DeepEqual(got.Error, want.Error) {
				t.Errorf("error:\n  TS: %s\n  Go: %s", c.Error, body)
			}
		})
	}
}
