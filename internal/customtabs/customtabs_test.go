package customtabs

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/contract"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func host(t *testing.T, file string) *httptest.Server {
	t.Helper()
	t.Setenv("STACKBOARD_VALIDATE_RESPONSES", "1")
	s, err := settings.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	settings.Register(mux, s, settings.RouteOptions{})
	Register(mux, s)
	srv := httptest.NewServer(contract.Handler(mux))
	t.Cleanup(srv.Close)
	return srv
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

func TestCRUD(t *testing.T) {
	srv := host(t, filepath.Join(t.TempDir(), "settings.json"))

	code, created := call(t, srv, "POST", "/api/v2/custom-tabs", `{"label":"  Wiki ","url":" https://example.invalid ","icon":""}`)
	if code != 200 || !regexp.MustCompile(`^tab_[0-9a-f]{8}$`).MatchString(created["id"].(string)) {
		t.Fatalf("create = %d %v", code, created)
	}
	if created["label"] != "Wiki" || created["url"] != "https://example.invalid" || created["icon"] != nil {
		t.Fatalf("trimmed, and an empty icon dropped: %v", created)
	}
	id := created["id"].(string)

	code, patched := call(t, srv, "PATCH", "/api/v2/custom-tabs/"+id, `{"label":"Renamed","icon":"book"}`)
	if code != 200 || patched["label"] != "Renamed" || patched["url"] != "https://example.invalid" || patched["icon"] != "book" {
		t.Fatalf("patch = %d %v", code, patched)
	}
	_, list := call(t, srv, "GET", "/api/v2/custom-tabs", "")
	if items := list["items"].([]any); len(items) != 1 || items[0].(map[string]any)["label"] != "Renamed" {
		t.Fatalf("list = %v", list)
	}
	_, st := call(t, srv, "GET", "/api/v2/settings", "")
	if tabs := st["custom_tabs"].([]any); len(tabs) != 1 || tabs[0].(map[string]any)["id"] != id {
		t.Fatalf("settings.custom_tabs = %v", st["custom_tabs"])
	}

	if code, _ := call(t, srv, "POST", "/api/v2/custom-tabs", `{"id":"`+id+`","label":"x","url":"y"}`); code != 409 {
		t.Fatalf("duplicate = %d", code)
	}
	if code, e := call(t, srv, "POST", "/api/v2/custom-tabs", `{"label":"   ","url":"y"}`); code != 400 {
		t.Fatalf("blank-after-trim label = %d %v", code, e)
	}
	if code, _ := call(t, srv, "PATCH", "/api/v2/custom-tabs/nope", `{}`); code != 404 {
		t.Fatalf("patch unknown = %d", code)
	}
	if code, _ := call(t, srv, "POST", "/api/v2/custom-tabs", `{"url":"y"}`); code != 400 {
		t.Fatalf("missing label = %d", code)
	}

	if code, del := call(t, srv, "DELETE", "/api/v2/custom-tabs/"+id, ""); code != 200 || del["deleted"] != true {
		t.Fatalf("delete = %d %v", code, del)
	}
	if code, _ := call(t, srv, "GET", "/api/v2/custom-tabs/"+id, ""); code != 404 {
		t.Fatalf("gone = %d", code)
	}
}

// A stored tab's undeclared keys stay on disk through a PATCH but never ship.
func TestKeepsUnknownKeysOnDisk(t *testing.T) {
	file := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(file, []byte(`{"custom_tabs":[{"id":"t1","label":"A","url":"u","pinned":true}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := host(t, file)
	_, got := call(t, srv, "PATCH", "/api/v2/custom-tabs/t1", `{"url":"v"}`)
	if _, leaked := got["pinned"]; leaked || got["url"] != "v" {
		t.Fatalf("patch = %v", got)
	}
	b, _ := os.ReadFile(file)
	if !strings.Contains(string(b), `"pinned": true`) {
		t.Fatalf("the spread dropped a stored key:\n%s", b)
	}
}
