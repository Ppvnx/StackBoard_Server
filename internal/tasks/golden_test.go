package tasks

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/db"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// golden.json is the TypeScript host's own output for the pure functions and the doc-write gate,
// recorded before that host was retired.
type golden struct {
	CanonicalDocURL     [][2]string       `json:"canonicalDocUrl"`
	DocURLsIn           []json.RawMessage `json:"docUrlsIn"`
	ConfluenceContentID [][2]string       `json:"confluenceContentId"`
	GoogleDocURLs       []json.RawMessage `json:"googleDocUrls"`
	IsDocWrite          []json.RawMessage `json:"isDocWrite"`
	ConfluenceWriteURL  [][3]string       `json:"confluenceWriteUrl"`
	CanonicalPRURL      [][2]string       `json:"canonicalPrUrl"`
	Slugify             [][2]string       `json:"slugify"`
	Deny                struct {
		Docs  [][3]*string      `json:"docs"`
		Files map[string]string `json:"files"`
		Cases []json.RawMessage `json:"cases"`
	} `json:"deny"`
	Signature struct {
		RepoID int64             `json:"repoId"`
		Cases  []json.RawMessage `json:"cases"`
	} `json:"signature"`
}

func loadGolden(t *testing.T) golden {
	t.Helper()
	b, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func tuple(t *testing.T, raw json.RawMessage, dst ...any) {
	t.Helper()
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil || len(parts) != len(dst) {
		t.Fatalf("bad tuple %s: %v", raw, err)
	}
	for i, p := range parts {
		if d, ok := dst[i].(*json.RawMessage); ok {
			*d = p
			continue
		}
		if err := json.Unmarshal(p, dst[i]); err != nil {
			t.Fatalf("tuple %s[%d]: %v", raw, i, err)
		}
	}
}

func TestGoldenPure(t *testing.T) {
	g := loadGolden(t)
	for _, c := range g.CanonicalDocURL {
		if got := CanonicalDocURL(c[0]); got != c[1] {
			t.Errorf("CanonicalDocURL(%q) = %q, TS %q", c[0], got, c[1])
		}
	}
	for _, c := range g.ConfluenceContentID {
		if got := ConfluenceContentID(c[0]); got != c[1] {
			t.Errorf("ConfluenceContentID(%q) = %q, TS %q", c[0], got, c[1])
		}
	}
	for _, raw := range g.DocURLsIn {
		var text string
		var want []string
		tuple(t, raw, &text, &want)
		if got := DocURLsIn(text); !reflect.DeepEqual(got, want) {
			t.Errorf("DocURLsIn(%q) = %q, TS %q", text, got, want)
		}
	}
	for _, raw := range g.GoogleDocURLs {
		var text string
		var want []string
		tuple(t, raw, &text, &want)
		if got := GoogleDocURLs(text); !reflect.DeepEqual(got, want) {
			t.Errorf("GoogleDocURLs(%q) = %q, TS %q", text, got, want)
		}
	}
	for _, raw := range g.IsDocWrite {
		var name string
		var input json.RawMessage
		var want bool
		tuple(t, raw, &name, &input, &want)
		if got := IsDocWrite(name, input); got != want {
			t.Errorf("IsDocWrite(%q, %s) = %v, TS %v", name, input, got, want)
		}
	}
	for _, c := range g.ConfluenceWriteURL {
		if got := ConfluenceWriteURL(c[0], c[1]); got != c[2] {
			t.Errorf("ConfluenceWriteURL(%q, %q) = %q, TS %q", c[0], c[1], got, c[2])
		}
	}
	for _, c := range g.CanonicalPRURL {
		if got := CanonicalPRURL(c[0]); got != c[1] {
			t.Errorf("CanonicalPRURL(%q) = %q, TS %q", c[0], got, c[1])
		}
	}
	for _, c := range g.Slugify {
		if got := Slugify(c[0]); got != c[1] {
			t.Errorf("Slugify(%q) = %q, TS %q", c[0], got, c[1])
		}
	}
}

// testService opens a migrated temp DB and a settings file holding settingsJSON.
func testService(t *testing.T, settingsJSON string) *Service {
	t.Helper()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	sp := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(sp, []byte(settingsJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := settings.Open(sp, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return &Service{DB: d, Settings: st}
}

func TestGoldenDocWriteDeny(t *testing.T) {
	g := loadGolden(t)
	s := testService(t, "{}")
	ctx := context.Background()
	res, err := s.DB.Exec(`INSERT INTO task (title, jira_key) VALUES ('gate', 'SB-1')`)
	if err != nil {
		t.Fatal(err)
	}
	taskID, _ := res.LastInsertId()
	for _, d := range g.Deny.Docs {
		if _, err := s.DB.Exec(`INSERT INTO task_document (task_id, url, permission, title) VALUES (?, ?, ?, ?)`, taskID, *d[0], *d[1], d[2]); err != nil {
			t.Fatal(err)
		}
	}
	cwd := t.TempDir()
	for f, c := range g.Deny.Files {
		if err := os.WriteFile(filepath.Join(cwd, f), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, raw := range g.Deny.Cases {
		var name, want string
		var input json.RawMessage
		tuple(t, raw, &name, &input, &want)
		got, err := s.DocWriteDenyReason(ctx, taskID, name, input, cwd)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("DocWriteDenyReason(%q, %s)\n got %q\n  TS %q", name, input, got, want)
		}
	}
}

func TestGoldenMCPSignature(t *testing.T) {
	g := loadGolden(t)
	ctx := context.Background()
	for i, raw := range g.Signature.Cases {
		var variant json.RawMessage
		var mcp, extra *string
		var want string
		tuple(t, raw, &variant, &mcp, &extra, &want)
		s := testService(t, string(variant))
		// Same ids as the generator's DB: task 1, repo g.Signature.RepoID (1), primary workspace.
		s.DB.Exec(`INSERT INTO task (title, jira_key) VALUES ('gate', 'SB-1')`)
		s.DB.Exec(`INSERT INTO repo (name, path) VALUES ('r', '/tmp/r')`)
		s.DB.Exec(`INSERT INTO workspace (task_id, repo_id, is_primary) VALUES (1, ?, 1)`, g.Signature.RepoID)
		got, err := s.MCPSignatureFor(ctx, &Task{ID: 1, MCPOverrides: mcp, ExtraOverrides: extra})
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("case %d (%s): MCPSignatureFor\n got %s\n  TS %s", i, strings.TrimSpace(string(variant))[:min(60, len(variant))], got, want)
		}
	}
}
