package settings

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func serve(s *Store, method, path, body string) (int, string) {
	mux := http.NewServeMux()
	Register(mux, s, RouteOptions{})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec.Code, rec.Body.String()
}

func TestRoutesGetAndDefaults(t *testing.T) {
	doc := `{"theme":"light","providers":[{"id":"p","label":"P","type":"codex","env":{}}],"launchers":[]}`
	s := testStore(t, &doc)
	code, body := serve(s, "GET", "/api/v2/settings", "")
	if code != 200 || !strings.Contains(body, `"theme":"light"`) || !strings.Contains(body, `"id":"p"`) {
		t.Fatalf("GET: %d %s", code, body)
	}
	code, body = serve(s, "GET", "/api/v2/settings?defaults", "")
	if code != 200 || !strings.Contains(body, `"theme":"dark"`) || !strings.Contains(body, `"id":"claude-sub"`) {
		t.Fatalf("GET ?defaults: %d %s", code, body)
	}
}

func TestUnparseableFile(t *testing.T) {
	good := `{"theme":"light","providers":[{"id":"p","label":"P","type":"codex","env":{}}]}`
	s := testStore(t, &good)
	if s.Get().Lookup("theme") != "light" {
		t.Fatal("first read")
	}
	if err := os.WriteFile(s.Path(), []byte("{ broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, body := serve(s, "GET", "/api/v2/settings", ""); code != 500 || !strings.Contains(body, `"code":"internal"`) {
		t.Errorf("GET on a broken file: %d %s", code, body)
	}
	// Callers with no error path keep the last good read.
	if s.Get().Lookup("theme") != "light" {
		t.Error("Get did not keep the last good read")
	}
	if code, _ := serve(s, "PATCH", "/api/v2/settings", `{"away":true}`); code != 500 {
		t.Errorf("PATCH on a broken file: %d", code)
	}
}

func TestHooksAndPruneLegacy(t *testing.T) {
	doc := `{"judge":{"enabled":false},"auto_start":{"manager":{}},"agents":[{"id":"x"}],"providers":[{"id":"p","label":"P","type":"codex","env":{}}]}`
	s := testStore(t, &doc)
	var normalized []string
	s.SetAgentHooks(AgentHooks{
		NormalizeAgents: func(raw []byte) []byte {
			normalized = append(normalized, string(raw))
			return []byte(`[{"id":"x","name":"X"}]`)
		},
		NormalizeFlows: func(raw []byte) []byte { return []byte(`[]`) },
		LegacyMigrationOverrides: func(parsed []byte) ([]byte, []byte) {
			return []byte(`[{"id":"judge"},{"id":"x"}]`), []byte(`[{"id":"session_stop"}]`)
		},
		ResolveAgents: func(Settings) []byte { return []byte(`[{"id":"resolved"}]`) },
		ResolveFlows:  func(Settings) []byte { return []byte(`[]`) },
	})
	got := s.Get()
	if a := string(Stringify(got.Lookup("agents"), "")); a != `[{"id":"x","name":"X"},{"id":"judge"}]` {
		t.Errorf("agents %s", a)
	}
	if f := string(Stringify(got.Lookup("flows"), "")); f != `[{"id":"session_stop"}]` {
		t.Errorf("flows %s", f)
	}
	if got.Lookup("judge") != nil || len(normalized) == 0 || normalized[0] != `[{"id":"x"}]` {
		t.Errorf("legacy key kept or hook not fed the stored array: %v", normalized)
	}
	if err := s.PruneLegacy(); err != nil {
		t.Fatal(err)
	}
	text, _ := os.ReadFile(s.Path())
	pruned, _ := Parse(text)
	if o := pruned.(*Obj); o.Has("judge") || o.Has("auto_start") {
		t.Errorf("legacy keys survived the prune")
	}
}

func TestPatchKeepsUnknownKeysAndSecrets(t *testing.T) {
	doc := `{"zz":1,"google":{"client_id":"a","refresh_token":"rt","account":"me"},"providers":[{"id":"p","label":"P","type":"codex","env":{}}]}`
	s := testStore(t, &doc)
	next, err := s.Patch([]byte(`{"google":{"refresh_token":"evil","client_secret":"cs"},"new_key":[1]}`))
	if err != nil {
		t.Fatal(err)
	}
	g := next.Get("google").(*Obj)
	if g.Get("refresh_token") != "rt" || g.Get("account") != "me" || g.Get("client_secret") != "cs" {
		t.Errorf("google %s", Stringify(g, ""))
	}
	if next.Get("zz") != 1.0 || next.Get("new_key") == undef {
		t.Errorf("unknown keys dropped: %s", Stringify(next, ""))
	}
	if p := s.Get().AutoCompactPrompt(); p != "/compact" {
		t.Errorf("AutoCompactPrompt %q", p)
	}
	if !s.Get().ExtensionEnabled("jira") {
		t.Error("ExtensionEnabled")
	}
}

// A file that still stores the Manager is rewritten once the registry's normalisers have dropped it.
func TestManagerLeftoversLeaveTheDisk(t *testing.T) {
	doc := `{"agents":[{"id":"manager","builtin":"manager"},{"id":"x"}],"flows":[{"id":"manager_notifications"}],"nav_placement":{"/manager":"toolbox","/cron":"hidden"},"providers":[{"id":"p","label":"P","type":"codex","env":{}}]}`
	s := testStore(t, &doc)
	s.SetAgentHooks(AgentHooks{
		NormalizeAgents: func([]byte) []byte { return []byte(`[{"id":"x"}]`) },
		NormalizeFlows:  func([]byte) []byte { return []byte(`[]`) },
	})
	s.Get()
	text, _ := os.ReadFile(s.Path())
	if strings.Contains(string(text), "manager") || !strings.Contains(string(text), `"id": "x"`) || !strings.Contains(string(text), `"/cron": "hidden"`) {
		t.Errorf("the file still stores the Manager, or lost an agent:\n%s", text)
	}
	// A file with nothing of the Manager's is left as it is.
	plain := `{"agents":[{"id":"x"}],"providers":[{"id":"p","label":"P","type":"codex","env":{}}]}`
	s = testStore(t, &plain)
	s.Get()
	if text, _ := os.ReadFile(s.Path()); string(text) != plain {
		t.Errorf("a file with no Manager in it was rewritten:\n%s", text)
	}
}

// cursor's (Grok Build's) /compact refuses instructions and compacts nothing; the queue matches both forms.
func TestAutoCompactPromptFor(t *testing.T) {
	doc := `{"token_saving":{"auto_compact":{"compact_instructions":" keep the plan "}},"providers":[{"id":"p","label":"P","type":"codex","env":{}}]}`
	s := testStore(t, &doc).Get()
	if p := s.AutoCompactPromptFor("claude"); p != "/compact keep the plan" {
		t.Errorf("claude %q", p)
	}
	if p := s.AutoCompactPromptFor("cursor"); p != "/compact" {
		t.Errorf("cursor %q", p)
	}
	if !s.IsAutoCompactPrompt("/compact") || !s.IsAutoCompactPrompt("/compact keep the plan") || s.IsAutoCompactPrompt("/compact other") {
		t.Error("IsAutoCompactPrompt")
	}
}
