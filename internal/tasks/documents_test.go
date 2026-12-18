package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
)

// Linking a read-only page from a writable doc is not editing that page; writing the page still is.
func TestDocWriteDenyLinkIsNotTarget(t *testing.T) {
	s := testService(t, "{}")
	ctx := context.Background()
	res, err := s.DB.Exec(`INSERT INTO task (title, jira_key) VALUES ('gate', 'SB-1')`)
	if err != nil {
		t.Fatal(err)
	}
	taskID, _ := res.LastInsertId()
	for url, perm := range map[string]string{
		"https://docs.google.com/document/d/1YV56GMl1bDsQXVaPGzCL1AA8ZuTuKMmkobYdmw6Loik":     "write",
		"https://acme.atlassian.net/wiki/spaces/BAC/pages/7001/Retention+Decision":            "read",
		"https://docs.google.com/spreadsheets/d/1bXaHyJOtSX2PF7FbLW46BVdObU5Zgzb7xCChHzrxA0I": "read",
	} {
		if _, err := s.DB.Exec(`INSERT INTO task_document (task_id, url, permission) VALUES (?, ?, ?)`, taskID, url, perm); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		tool, input string
		deny        bool
	}{
		{"mcp__google-docs__applyTextStyle", `{"documentId":"1YV56GMl1bDsQXVaPGzCL1AA8ZuTuKMmkobYdmw6Loik","style":{"linkUrl":"https://acme.atlassian.net/wiki/spaces/BAC/pages/7001/Retention+Decision"}}`, false},
		{"mcp__google-docs__insertText", `{"documentId":"1YV56GMl1bDsQXVaPGzCL1AA8ZuTuKMmkobYdmw6Loik","text":"see https://docs.google.com/spreadsheets/d/1bXaHyJOtSX2PF7FbLW46BVdObU5Zgzb7xCChHzrxA0I"}`, false},
		{"mcp__atlassian__updateConfluencePage", `{"pageId":"7001","body":"see https://docs.google.com/document/d/1YV56GMl1bDsQXVaPGzCL1AA8ZuTuKMmkobYdmw6Loik"}`, true},
		{"Bash", `{"command":"curl -X PUT https://acme.atlassian.net/wiki/api/v2/pages/9 -d '{\"body\":\"https://acme.atlassian.net/wiki/spaces/BAC/pages/7001/x\"}'"}`, true},
	} {
		got, err := s.DocWriteDenyReason(ctx, taskID, c.tool, json.RawMessage(c.input), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if (got != "") != c.deny {
			t.Errorf("%s %s: deny=%q, want deny=%v", c.tool, c.input, got, c.deny)
		}
	}
}

// Go-only cases beyond the TS golden: a write word outranks a read word.
func TestIsDocWriteWriteWordWins(t *testing.T) {
	for name, want := range map[string]bool{
		"mcp__google-docs__findAndReplace":              true,
		"mcp__google-docs__findElement":                 false,
		"mcp__google-docs__listTabs":                    false,
		"mcp__google-docs__applyTextStyle":              true,
		"mcp__google-docs__replaceDocumentWithMarkdown": true,
	} {
		if got := IsDocWrite(name, nil); got != want {
			t.Errorf("IsDocWrite(%q) = %v, want %v", name, got, want)
		}
	}
}

// The recorder keeps the call's target and drops a page it only links.
func TestWrittenDocURLsSkipsLinks(t *testing.T) {
	doc := "https://docs.google.com/document/d/1YV56GMl1bDsQXVaPGzCL1AA8ZuTuKMmkobYdmw6Loik"
	link := "https://acme.atlassian.net/wiki/spaces/BAC/pages/7001/Retention+Decision"
	got := WrittenDocURLs("mcp__google-docs__applyTextStyle",
		`{"documentId":"1YV56GMl1bDsQXVaPGzCL1AA8ZuTuKMmkobYdmw6Loik","style":{"linkUrl":"`+link+`"}}`, "ok")
	if len(got) != 1 || got[0] != doc {
		t.Errorf("id target: got %v, want [%s]", got, doc)
	}
	// No id: every document named still counts (a url-addressed tool's url IS its target).
	got = WrittenDocURLs("mcp__notion__notion-update-page", `{"url":"https://www.notion.so/Spec-999"}`, "")
	if len(got) != 1 || got[0] != "https://www.notion.so/Spec-999" {
		t.Errorf("url target: got %v", got)
	}
}

func TestEnableGoogleDocsFor(t *testing.T) {
	s := testService(t, "{}")
	ctx := context.Background()
	n := 0
	overrides := func(text string) map[string]bool {
		n++
		res, err := s.DB.Exec(`INSERT INTO task (title, jira_key) VALUES ('reply', ?)`, fmt.Sprintf("SB-%d", n))
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		if err := s.EnableGoogleDocsFor(ctx, id, text); err != nil {
			t.Fatal(err)
		}
		var raw *string
		if err := s.DB.QueryRow(`SELECT mcp_overrides FROM task WHERE id = ?`, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return ParseMCPOverrides(raw)
	}
	// Slack wraps a link as <url|label>.
	if got := overrides("see <https://docs.google.com/document/d/1AbC_x-9/edit|POC plan>"); !got["google-docs"] {
		t.Errorf("a thread naming a Google doc: overrides %v, want google-docs on", got)
	}
	if got := overrides("see https://acme.atlassian.net/wiki/spaces/ENG/pages/123/Plan"); len(got) != 0 {
		t.Errorf("no Google doc: overrides %v, want none", got)
	}
}
