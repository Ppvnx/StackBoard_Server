package agents

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeStore stands in for internal/settings: it keeps the document, merges a patch top-level key by key
// (agents, launchers and default_launcher all replace wholesale in updateSettings), and reads back through
// the loader: agents and flows via StoredFromDisk, launchers via the lean-shape rule below. The settings
// package owns the real launcher normaliser (legacy shapes, the --model lift); none of that is exercised.
type fakeStore struct{ doc map[string]any }

func (f *fakeStore) get() ([]byte, error) {
	out := map[string]any{}
	for k, v := range f.doc {
		out[k] = v
	}
	out["agents"], out["flows"] = StoredFromDisk(f.doc)
	out["launchers"] = leanLaunchers(f.doc)
	return json.Marshal(out)
}

// leanLaunchers is getSettings' lean launcher shape: a provider unless a waterfall (an unknown one falls
// back to the first), cmd/model only when non-blank, judge_only only when true.
func leanLaunchers(doc map[string]any) []any {
	providers := listOf(doc["providers"])
	known := func(id any) bool {
		for _, p := range providers {
			if p.(map[string]any)["id"] == id {
				return true
			}
		}
		return false
	}
	out := []any{}
	for _, raw := range listOf(doc["launchers"]) {
		l := raw.(map[string]any)
		lean := map[string]any{"name": l["name"]}
		var wf []any
		for _, m := range listOf(l["waterfall"]) {
			if s := strings.TrimSpace(m.(string)); s != "" {
				wf = append(wf, s)
			}
		}
		if len(wf) == 0 {
			lean["provider"] = l["provider"]
			if !known(l["provider"]) {
				lean["provider"] = providers[0].(map[string]any)["id"]
			}
		} else {
			lean["waterfall"] = wf
		}
		if s, _ := l["cmd"].(string); strings.TrimSpace(s) != "" {
			lean["cmd"] = s
		}
		if s, _ := l["model"].(string); strings.TrimSpace(s) != "" {
			lean["model"] = strings.TrimSpace(s)
		}
		if l["judge_only"] == true {
			lean["judge_only"] = true
		}
		out = append(out, lean)
	}
	return out
}

func (f *fakeStore) patch(p json.RawMessage) error {
	var m map[string]any
	if err := json.Unmarshal(p, &m); err != nil {
		return err
	}
	for k, v := range m {
		f.doc[k] = v
	}
	return nil
}

func serve(t *testing.T, mux *http.ServeMux, method, path string, body any) (int, any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, path, rd))
	var out any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: %d %q", method, path, rec.Code, rec.Body.String())
	}
	return rec.Code, out
}

// adjustTS applies tsAgents to an agent, or each agent of a list, in a TS answer.
func adjustTS(v any) any {
	if x, ok := v.(map[string]any); ok {
		if items, ok := x["items"].([]any); ok {
			for _, it := range items {
				adjustTS(it)
			}
		}
		if _, isAgent := x["system_prompt"]; isAgent {
			tsAgents([]map[string]any{x})
		}
	}
	return v
}

// TestRoutesMatchTS replays request sequences that were run through the TS host's real route handlers
// (testdata/routes.json) and compares every status, answer and the settings left behind.
func TestRoutesMatchTS(t *testing.T) {
	var seqs []struct {
		Name    string         `json:"name"`
		Initial map[string]any `json:"initial"`
		Steps   []struct {
			Method string `json:"method"`
			Path   string `json:"path"`
			Req    any    `json:"req"`
			Status int    `json:"status"`
			Res    any    `json:"res"`
			Stored struct {
				Agents          []map[string]any `json:"agents"`
				Launchers       any              `json:"launchers"`
				DefaultLauncher string           `json:"default_launcher"`
			} `json:"stored"`
		} `json:"steps"`
	}
	loadGolden(t, "routes.json", &seqs)
	for _, seq := range seqs {
		store := &fakeStore{doc: seq.Initial}
		mux := http.NewServeMux()
		Register(mux, Deps{Settings: store.get, Patch: store.patch})
		for _, st := range seq.Steps {
			what := seq.Name + ": " + st.Method + " " + st.Path
			code, got := serve(t, mux, st.Method, st.Path, st.Req)
			if code != st.Status {
				t.Errorf("%s: status %d, want %d", what, code, st.Status)
			}
			eq(t, what+" → answer", got, adjustTS(st.Res))
			sa, _ := StoredFromDisk(store.doc)
			eq(t, what+" → stored agents", sa, tsAgents(st.Stored.Agents))
			eq(t, what+" → stored launchers", leanLaunchers(store.doc), st.Stored.Launchers)
			if store.doc["default_launcher"] != st.Stored.DefaultLauncher {
				t.Errorf("%s: default_launcher %v, want %s", what, store.doc["default_launcher"], st.Stored.DefaultLauncher)
			}
		}
	}
}

func TestReadOnlyWithoutPatch(t *testing.T) {
	store := &fakeStore{doc: map[string]any{"launchers": []any{}, "agents": []any{}}}
	mux := http.NewServeMux()
	Register(mux, Deps{Settings: store.get, OwnedEnabled: func(kind, name string) bool { return name != "slack_title" }})
	for _, p := range []string{"POST /api/v2/agents", "PATCH /api/v2/agents/judge", "DELETE /api/v2/launchers/x", "POST /api/v2/launchers/setup-token"} {
		method, path, _ := strings.Cut(p, " ")
		if _, pattern := mux.Handler(httptest.NewRequest(method, path, nil)); pattern != "" {
			t.Errorf("%s is served (pattern %q) with no Patch: it must stay with the TS host", p, pattern)
		}
	}
	code, got := serve(t, mux, "GET", "/api/v2/agents/slack_title", nil)
	if code != 404 {
		t.Errorf("an agent its extension withdraws must 404, got %d %v", code, got)
	}
	_, list := serve(t, mux, "GET", "/api/v2/agents", nil)
	for _, a := range list.(map[string]any)["items"].([]any) {
		if a.(map[string]any)["id"] == "slack_title" {
			t.Error("a withdrawn agent is listed")
		}
	}
	_, ls := serve(t, mux, "GET", "/api/v2/launchers", nil)
	if items := ls.(map[string]any)["items"]; items == nil {
		t.Error("launchers must answer [] for none, not null")
	}
}
