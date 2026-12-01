package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The strangler contract: ported routes are served here, everything else reaches the TypeScript host,
// and nothing from off this machine gets through until the token gate is ported.
func TestStrangler(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ts:"+r.Method+" "+r.URL.Path)
	}))
	defer ts.Close()
	h, err := New(Config{Upstream: ts.URL})
	if err != nil {
		t.Fatal(err)
	}

	get := func(method, path, remote string) (int, string) {
		req := httptest.NewRequest(method, path, nil)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	if code, body := get("GET", "/api/v2/healthz", "127.0.0.1:5000"); code != 200 || body == "" || body[:4] == "ts:G" {
		t.Errorf("ported route: %d %q", code, body)
	}
	if _, body := get("GET", "/api/v2/tasks", "127.0.0.1:5000"); body != "ts:GET /api/v2/tasks" {
		t.Errorf("unported route not forwarded: %q", body)
	}
	if _, body := get("POST", "/api/v2/healthz", "[::1]:5000"); body != "ts:POST /api/v2/healthz" {
		t.Errorf("unported METHOD of a ported path not forwarded: %q", body)
	}
	code, body := get("GET", "/api/v2/tasks", "203.0.113.9:5000")
	var e struct{ Error struct{ Code string } }
	_ = json.Unmarshal([]byte(body), &e)
	if code != 401 || e.Error.Code != "unauthorized" {
		t.Errorf("remote request got through the loopback guard: %d %q", code, body)
	}

	noUp, _ := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v2/tasks", nil)
	req.RemoteAddr = "127.0.0.1:1"
	noUp.ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Errorf("no upstream: unported route should 404, got %d", rec.Code)
	}
}
