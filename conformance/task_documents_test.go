//go:build conformance

package conformance_test

// Documents: what the PostToolUse hook records off a tool call, and the three v2 routes that serve the
// task page's Documents section.
//
// The measured thing is WHICH tool call earns a row. Only one that CHANGED a document does — an agent
// reads a dozen pages to write one, and a list of everything it opened buries the one that matters. A
// doc-surface tool call is a change unless its own name says it only READS, and a curl is one when it
// carries a mutating method or a body; a reference the user wants listed anyway is attached by hand.
//
// The other measured thing is that a call naming its document only BY ID still earns a row: an id
// rebuilds the canonical url, so "changed" and "recorded" do not come apart on how the tool happens
// to be shaped.
//
// A write's own response is read as well as its input, because it answers with the one page it wrote
// — and for a Confluence REST write that answer, split across `_links.base` + a relative
// `_links.webui`, is the only place the whole page url exists. When the response is truncated or
// redirected away, the page id in the request url, as Confluence's own `/wiki/x/…` short link, is all
// there is left to store.
//
// The other half is canonicalisation: `?tab=t.0`, `/edit`, a trailing slash and a `#heading` are four
// links to one Google Doc, and UNIQUE(task_id, url) only collapses them because the url is reduced
// before it is stored.

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

const (
	taskDocumentsConfluence = "https://acme.atlassian.net/wiki/spaces/BAC/pages/4015194180/Experiment+Deployment+in+widgets"
	taskDocumentsGDoc       = "https://docs.google.com/document/d/1OpXbxbQse1vw8MGwdA90WR6tM-QTVgIbifNDDLSQVvQ"
	taskDocumentsSheetID    = "1bXaHyJOtSX2PF7FbLW46BVdObU5Zgzb7xCChHzrxA0I"
	taskDocumentsSheet      = "https://docs.google.com/spreadsheets/d/" + taskDocumentsSheetID
	taskDocumentsReadOnly   = "3bXaHyJOtSX2PF7FbLW46BVdObU5Zgzb7xCChHzrxA0I"
)

// taskDocumentsDecision is a PreToolUse answer's permissionDecision ("" when it says nothing).
func taskDocumentsDecision(r Res) string {
	return r.JSON.Get("hookSpecificOutput", "permissionDecision").Str()
}

func TestTaskDocuments(t *testing.T) {
	fixture := SeedFixture(t, "Documents fixture", "")
	task := fixture.Task.Get("id").Int()
	docs := fmt.Sprintf("/api/v2/tasks/%d/documents", task)
	hook := func(t *testing.T, event string, payload J) Res {
		t.Helper()
		return Do(t, "POST", fmt.Sprintf("/api/agent-hooks/%s?run=%d", event, fixture.RunID), payload)
	}
	post := func(t *testing.T, payload J) { t.Helper(); hook(t, "PostToolUse", payload) }
	pre := func(t *testing.T, payload J) Res { t.Helper(); return hook(t, "PreToolUse", payload) }
	bash := func(command string) J { return J{"tool_name": "Bash", "tool_input": J{"command": command}} }
	urls := func(t *testing.T) []string {
		t.Helper()
		out := []string{}
		for _, d := range Get(t, docs).Get("items").Arr() {
			out = append(out, d.Get("url").Str())
		}
		return out
	}
	attach := func(t *testing.T, u string) V { t.Helper(); return API(t, "POST", docs, J{"url": u}).Get("items") }
	byURL := func(items V, u string) V { return items.Find(func(d V) bool { return d.Get("url").Str() == u }) }

	t.Run("recording from the hooks", func(t *testing.T) {
		t.Run("records the Confluence page a write curl answers with", func(t *testing.T) {
			// The request url is an endpoint and the page url is never whole in the body —
			// `_links.base` + a relative `_links.webui` is what the API gives.
			res := hook(t, "PostToolUse", J{
				"tool_name":  "Bash",
				"tool_input": J{"command": "curl -s -X PUT https://acme.atlassian.net/wiki/api/v2/pages/4015194180 -d @body.json"},
				"tool_response": J{
					"stdout":    `{"id":"4015194180","_links":{"webui":"/spaces/BAC/pages/4015194180/Experiment+Deployment+in+widgets","base":"https://acme.atlassian.net/wiki"}}`,
					"exit_code": 0,
				},
			})
			Eq(t, res.Status, 200)
			Eq(t, urls(t), []string{taskDocumentsConfluence})
		})

		t.Run("ignores the page it only read", func(t *testing.T) {
			// A WebFetch, and a GET of the same page's REST endpoint: both reads.
			post(t, J{"tool_name": "WebFetch", "tool_input": J{"url": taskDocumentsGDoc, "prompt": "what does this say about rollout?"}, "tool_response": J{"content": "…"}})
			post(t, J{
				"tool_name":     "Bash",
				"tool_input":    J{"command": "curl -s https://acme.atlassian.net/wiki/api/v2/pages/5557649460"},
				"tool_response": J{"stdout": `{"_links":{"webui":"/spaces/BAC/pages/5557649460/Read+Only","base":"https://acme.atlassian.net/wiki"}}`, "exit_code": 0},
			})
			Eq(t, urls(t), []string{taskDocumentsConfluence})
		})

		t.Run("stores one row for the four links that are one Google Doc", func(t *testing.T) {
			for _, link := range []string{taskDocumentsGDoc + "/edit?tab=t.0", taskDocumentsGDoc + "/edit#heading=h.abc", taskDocumentsGDoc + "/", taskDocumentsGDoc} {
				post(t, J{"tool_name": "mcp__claude_ai_Google_Docs__update", "tool_input": J{"url": link, "requests": A{}}})
			}
			Eq(t, urls(t), []string{taskDocumentsConfluence, taskDocumentsGDoc}, "every variant collapses onto the canonical url")
		})

		t.Run("ignores a link that is not a document", func(t *testing.T) {
			post(t, bash("curl -X POST https://github.com/Acme/widgets/pull/6317/comments -d '{}'"))
			Eq(t, urls(t), []string{taskDocumentsConfluence, taskDocumentsGDoc})
		})

		t.Run("never stores the Confluence REST endpoint an agent curls", func(t *testing.T) {
			// #4055 recorded eight "documents": seven were `/wiki/api/v2/…` endpoints, one still carrying
			// the unexpanded `$ep`. With no page id in it there is nothing to record at all.
			for _, cmd := range []string{
				"curl -s -X POST https://acme.atlassian.net/wiki/api/v2/pages -d @new.json",
				`curl -s -X PUT "https://acme.atlassian.net/wiki/api/v2/$ep" -d @body.json`,
			} {
				post(t, bash(cmd))
			}
			Eq(t, urls(t), []string{taskDocumentsConfluence, taskDocumentsGDoc})
		})

		t.Run("ignores a document a read's OUTPUT merely mentions", func(t *testing.T) {
			// A grep across the repo surfaces every doc link the code comments carry. None of them is a
			// page this task touched.
			post(t, J{
				"tool_name":     "Bash",
				"tool_input":    J{"command": "grep -rn 'http' docs/"},
				"tool_response": J{"stdout": "docs/architecture.md:12: see https://acme.atlassian.net/wiki/spaces/ENG/pages/1/Someone+Elses+Page\n", "exit_code": 0},
			})
			Eq(t, urls(t), []string{taskDocumentsConfluence, taskDocumentsGDoc})
		})

		t.Run("reads the url out of a doc-surface MCP write's response", func(t *testing.T) {
			// Atlassian's MCP takes a bare pageId — the url exists nowhere but the answer, and that
			// answer is one page, not a search across the repo.
			post(t, J{
				"tool_name":     "mcp__claude_ai_Atlassian_MCP__createConfluencePage",
				"tool_input":    J{"cloudId": "abc", "spaceId": "1", "title": "Rollout"},
				"tool_response": J{"content": `{"title":"Rollout","_links":{"webui":"https://acme.atlassian.net/wiki/spaces/BAC/pages/4015194181/Rollout"}}`},
			})
			True(t, slices.Contains(urls(t), "https://acme.atlassian.net/wiki/spaces/BAC/pages/4015194181/Rollout"))
		})

		t.Run("ignores the page a doc-surface MCP tool only fetched", func(t *testing.T) {
			post(t, J{
				"tool_name":     "mcp__claude_ai_Atlassian_MCP__getConfluencePage",
				"tool_input":    J{"cloudId": "abc", "pageId": "4015194182"},
				"tool_response": J{"content": `{"_links":{"webui":"https://acme.atlassian.net/wiki/spaces/BAC/pages/4015194182/Read"}}`},
			})
			True(t, !slices.ContainsFunc(urls(t), func(u string) bool { return strings.HasSuffix(u, "/4015194182/Read") }))
		})

		t.Run("records the sheet a tool named only by its id", func(t *testing.T) {
			// #4577 rewrote one sheet 49 times and listed nothing: this MCP takes a bare `spreadsheetId`
			// and answers in prose. Also the `read` hiding inside `writeSp[read]sheet` — a substring
			// match on the tool name reads this write as a read.
			post(t, J{
				"tool_name":     "mcp__google-docs__writeSpreadsheet",
				"tool_input":    J{"spreadsheetId": taskDocumentsSheetID, "range": "Services!F1:J37", "values": A{A{"Owner Group", "Development Status"}}},
				"tool_response": J{"content": "Successfully wrote 185 cells (37 rows, 5 columns) to range Services!F1:J37."},
			})
			True(t, slices.Contains(urls(t), taskDocumentsSheet))
		})

		t.Run("records a change that is not a verb anyone allowlisted", func(t *testing.T) {
			// The other five tools #4577 changed that same sheet with. Formatting, a new tab, a rename
			// and a dropdown are all edits; none says "write".
			for _, tool := range []string{"formatCells", "addSheet", "renameSheet", "setColumnWidths", "setDropdownValidation", "freezeRowsAndColumns"} {
				post(t, J{"tool_name": "mcp__google-docs__" + tool, "tool_input": J{"spreadsheetId": taskDocumentsSheetID, "sheetName": "Services", "bold": true}})
			}
			// Still ONE row: every variant canonicalises onto the same sheet url.
			n := 0
			for _, u := range urls(t) {
				if u == taskDocumentsSheet {
					n++
				}
			}
			Eq(t, n, 1)
		})

		t.Run("records a sheet through the connector, not just the Docs MCP", func(t *testing.T) {
			// Google's three editors are three connectors; naming only Docs left every sheet and every
			// slide deck outside the allowlist.
			post(t, J{
				"tool_name":     "mcp__claude_ai_Google_Sheets__update_cells",
				"tool_input":    J{"spreadsheet_id": "2bXaHyJOtSX2PF7FbLW46BVdObU5Zgzb7xCChHzrxA0I", "values": A{}},
				"tool_response": J{"content": "updated"},
			})
			True(t, slices.Contains(urls(t), "https://docs.google.com/spreadsheets/d/2bXaHyJOtSX2PF7FbLW46BVdObU5Zgzb7xCChHzrxA0I"))
		})

		t.Run("still ignores the sheet it only read", func(t *testing.T) {
			// The read half of the same MCP — and `confluence_search`, whose read verb is the LAST word
			// of its name, not the first.
			before := urls(t)
			for _, c := range []struct {
				tool  string
				input J
			}{
				{"mcp__google-docs__readSpreadsheet", J{"spreadsheetId": taskDocumentsReadOnly}},
				{"mcp__google-docs__getSpreadsheetInfo", J{"spreadsheetId": taskDocumentsReadOnly}},
				{"mcp__google-docs__listTables", J{"spreadsheetId": taskDocumentsReadOnly}},
				{"mcp__claude_ai_Atlassian_Rovo__confluence_search", J{"query": taskDocumentsReadOnly}},
			} {
				post(t, J{"tool_name": c.tool, "tool_input": c.input})
			}
			Eq(t, urls(t), before)
		})

		t.Run("falls back to the page id when the write's answer is gone", func(t *testing.T) {
			// #4588 edited a TDD four times and listed nothing: `_links` sits after the page body, so a
			// truncated or redirected response loses it. The id in the request url is the page's, and
			// Confluence's short link is that id in base64url — a link that opens.
			post(t, J{
				"tool_name":     "Bash",
				"tool_input":    J{"command": `curl -s -o /dev/null -w "%{http_code}" -X PUT --data @payload.json https://acme.atlassian.net/wiki/api/v2/pages/5639569409`},
				"tool_response": J{"stdout": "200\n", "exit_code": 0},
			})
			// 5639569409 → bytes 01 00 25 50 01 → "AQAlUAE", the `_links.tinyui` the API itself answers
			// with for that page.
			True(t, slices.Contains(urls(t), "https://acme.atlassian.net/wiki/x/AQAlUAE"))
		})

		t.Run("records a draft, whose webui names no page", func(t *testing.T) {
			// A draft answers `"webui":"/pages/resumedraft.action?draftId=…"` — no `/spaces/…` path at
			// all — so `tinyui` is what gets stored.
			post(t, J{
				"tool_name":  "Bash",
				"tool_input": J{"command": "curl -s -X PUT https://acme.atlassian.net/wiki/api/v2/pages -d @d.json"},
				"tool_response": J{
					"stdout":    `{"id":"5639569410","_links":{"webui":"/pages/resumedraft.action?draftId=5639569410","tinyui":"/x/AgAlUAE","base":"https://acme.atlassian.net/wiki"}}`,
					"exit_code": 0,
				},
			})
			True(t, slices.Contains(urls(t), "https://acme.atlassian.net/wiki/x/AgAlUAE"))
		})

		t.Run("records a create whose response went to a file", func(t *testing.T) {
			// #4865: no id in a create's url, no `base` in what it printed — only the relative `webui`,
			// whose `draftId=` is the new page's id.
			post(t, J{
				"tool_name":     "Bash",
				"tool_input":    J{"command": "curl -s -X POST https://acme.atlassian.net/wiki/api/v2/pages --data @r.json > resp.json"},
				"tool_response": J{"stdout": "5639569411 draft Retro /pages/resumedraft.action?draftId=5639569411&draftShareId=b7d1\n", "exit_code": 0},
			})
			True(t, slices.Contains(urls(t), "https://acme.atlassian.net/wiki/x/AwAlUAE"))
		})

		t.Run("stores one row for the page, not two", func(t *testing.T) {
			// The request url and the response both name page 4015194180; the titled `/spaces/…` url
			// wins and the short link is not recorded beside it.
			True(t, !slices.Contains(urls(t), "https://acme.atlassian.net/wiki/x/RABT7w"))
		})
	})

	t.Run("the documents routes", func(t *testing.T) {
		const notes = "https://www.notion.so/Design-Notes-abc123"

		t.Run("attaches a link by hand, doc host or not", func(t *testing.T) {
			// The allowlist governs what gets recorded AUTOMATICALLY. What counts as this task's reading
			// is the user's call — here a Figma file no hook would ever record.
			True(t, !byURL(attach(t, "https://www.figma.com/design/xyz/Board?node-id=1"), "https://www.figma.com/design/xyz/Board").Null())
		})

		t.Run("refuses something that is not a link", func(t *testing.T) {
			Eq(t, Do(t, "POST", docs, J{"url": "the design doc"}).Status, 400)
		})

		t.Run("removes a document by its canonical url", func(t *testing.T) {
			attach(t, notes+"?pvs=4")
			True(t, slices.Contains(urls(t), notes))
			left := API(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d/documents?url=%s", task, url.QueryEscape(notes)), nil)
			True(t, byURL(left.Get("items"), notes).Null())
		})
	})

	// The permission half: an agent may write Confluence DRAFTS freely, and may not publish — nor change
	// anything already published — unless the user switched that row to `write`. On every other doc
	// surface the older rule stands: a create runs, an edit of a document the task already has does not.
	//
	// A published page is readable by its whole space the moment it exists, so it is the one outbound
	// act with no queue to park it in. A draft is not that, which is why writing one is free and
	// Google's editors, which have no draft state, get no such latitude. The gate runs at PreToolUse on
	// EVERY tool, not just Bash, and reuses the recording side's own classifier so a call cannot be a
	// write here and a read there.
	t.Run("document permissions", func(t *testing.T) {
		const page = "https://acme.atlassian.net/wiki/spaces/BAC/pages/7001/Retention+Decision"
		docID := byURL(attach(t, page), page).Get("id").Int()
		patchDoc := func(t *testing.T, id int64, permission string) V {
			t.Helper()
			return API(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d/documents/%d", task, id), J{"permission": permission}).Get("items")
		}
		putPage := bash("curl -X PUT https://acme.atlassian.net/wiki/api/v2/pages/7001 -d @b.json")

		t.Run("files every row as read — a document the agent made included", func(t *testing.T) {
			items := Get(t, docs).Get("items")
			True(t, items.Len() > 0)
			for _, d := range items.Arr() {
				Eq(t, d.Get("permission"), "read", d.Get("url").Str())
				Eq(t, d.Get("copy_of"), nil)
			}
		})

		t.Run("denies a curl that would change a document this task has", func(t *testing.T) {
			r := pre(t, bash("curl -X PUT https://acme.atlassian.net/wiki/api/v2/pages/7001 -d @body.json"))
			Eq(t, taskDocumentsDecision(r), "deny", r.Text)
			reason := r.JSON.Get("hookSpecificOutput", "permissionDecisionReason").Str()
			Match(t, reason, `Retention Decision|7001`)
			Match(t, reason, `write`)
		})

		t.Run("denies the same change made through a doc-surface MCP tool", func(t *testing.T) {
			// No url anywhere in the call — the page id is what names it, exactly as the recording side
			// reads it.
			r := pre(t, J{"tool_name": "mcp__atlassian__updateConfluencePage", "tool_input": J{"pageId": "7001", "body": "new text"}})
			Eq(t, taskDocumentsDecision(r), "deny", r.Text)
		})

		t.Run("lets a READ of that same document through", func(t *testing.T) {
			for _, payload := range []J{
				bash("curl -s https://acme.atlassian.net/wiki/api/v2/pages/7001"),
				{"tool_name": "mcp__atlassian__getConfluencePage", "tool_input": J{"pageId": "7001"}},
			} {
				Ne(t, taskDocumentsDecision(pre(t, payload)), "deny", Of(payload).String())
			}
		})

		t.Run("denies a CREATE that would PUBLISH the page", func(t *testing.T) {
			// A created page is readable by its space the moment it exists. `status` is optional on the
			// v2 create and defaults to `current` — absent is published.
			for _, payload := range []J{
				{"tool_name": "mcp__atlassian__createConfluencePage", "tool_input": J{"spaceKey": "BAC", "title": "Findings", "body": "…"}},
				bash(`curl -s -X POST https://acme.atlassian.net/wiki/api/v2/pages -d '{"spaceId":"123","title":"Findings","body":{"storage":{"value":"<p>…</p>"}}}'`),
			} {
				r := pre(t, payload)
				Eq(t, taskDocumentsDecision(r), "deny", Of(payload).String())
				Match(t, r.JSON.Get("hookSpecificOutput", "permissionDecisionReason").Str(), `(?i)draft`)
			}
		})

		t.Run("lets a DRAFT create through, however the status is spelled", func(t *testing.T) {
			for _, payload := range []J{
				{"tool_name": "mcp__atlassian__createConfluencePage", "tool_input": J{"spaceKey": "BAC", "title": "Findings", "body": "…", "status": "draft"}},
				bash(`curl -s -X POST https://acme.atlassian.net/wiki/api/v2/pages -d '{"spaceId":"123","status":"draft","title":"Findings"}'`),
			} {
				Ne(t, taskDocumentsDecision(pre(t, payload)), "deny", Of(payload).String())
			}
		})

		t.Run("reads the status out of the --data @file body", func(t *testing.T) {
			// How a page body is actually sent: a gate that only reads the visible command denies every
			// real create. The hook runs on this host in the session's own cwd — #4588 wrote exactly
			// this file.
			dir := t.TempDir()
			decision := func() string {
				return taskDocumentsDecision(pre(t, J{"cwd": dir, "tool_name": "Bash",
					"tool_input": J{"command": "curl -s -X POST https://acme.atlassian.net/wiki/api/v2/pages --data @payload.json"}}))
			}
			_ = os.WriteFile(filepath.Join(dir, "payload.json"), []byte(`{"title":"T","status":"current"}`), 0o644)
			Eq(t, decision(), "deny", "a published body in a file is still published")
			_ = os.WriteFile(filepath.Join(dir, "payload.json"), []byte(`{"title":"T","status":"draft"}`), 0o644)
			Ne(t, decision(), "deny", "and a draft one is a draft")
		})

		t.Run("denies publishing onto a page the task has never seen", func(t *testing.T) {
			// `blocked` only covers pages the task HAS, so an edit of someone else's published page used
			// to run on its first touch and only be refused once PostToolUse had filed the row.
			r := pre(t, bash("curl -X PUT https://acme.atlassian.net/wiki/api/v2/pages/9999 -d @b.json"))
			Eq(t, taskDocumentsDecision(r), "deny", r.Text)
		})

		t.Run("lets the agent go on editing its own DRAFT", func(t *testing.T) {
			// A draft that may be written once is a draft for nothing: the create and the edits after it
			// are one flow. 7001 is this task's document, at `read`.
			r := pre(t, bash(`curl -X PUT https://acme.atlassian.net/wiki/api/v2/pages/7001 -d '{"status":"draft","title":"Retention Decision","version":{"number":2}}'`))
			Ne(t, taskDocumentsDecision(r), "deny", r.Text)
		})

		t.Run("lets a Google create through — those hosts have no draft state", func(t *testing.T) {
			r := pre(t, J{"tool_name": "mcp__google-docs__createDocument", "tool_input": J{"title": "Findings"}})
			Ne(t, taskDocumentsDecision(r), "deny", r.Text)
		})

		t.Run("lets a draft CREATE through when it prints the space's page prefix", func(t *testing.T) {
			// The create's own output line reduces to the space's page LIST once the trailing slash is
			// dropped. Recorded as a row (#4507) that prefix made every later create look like an edit
			// of a document the task already had, so no page could be made.
			cmd := `curl -s -X POST https://acme.atlassian.net/wiki/api/v2/pages -d '{"status":"draft","title":"Findings"}' ` +
				`| python3 -c "print('https://acme.atlassian.net/wiki/spaces/BAC/pages/'+d['id'])"`
			r := pre(t, bash(cmd))
			Ne(t, taskDocumentsDecision(r), "deny", r.Text)
			post(t, bash(cmd))
			True(t, !slices.Contains(urls(t), "https://acme.atlassian.net/wiki/spaces/BAC/pages"), "a page list is not a document")
		})

		t.Run("PATCH grants write, and the same call takes it back", func(t *testing.T) {
			Eq(t, patchDoc(t, docID, "write").ByID(docID).Get("permission"), "write")
			Ne(t, taskDocumentsDecision(pre(t, putPage)), "deny", "write means write")
			Eq(t, patchDoc(t, docID, "read").ByID(docID).Get("permission"), "read")
		})

		t.Run("a grant on one row frees the PAGE, not just that spelling", func(t *testing.T) {
			// One page, two stored urls: the titled path and Confluence's own short link. #4507 granted
			// write on one row and stayed blocked, because the gate matched rows, not pages.
			const tiny = "https://acme.atlassian.net/wiki/x/WRs" // 7001, little-endian
			tinyID := byURL(attach(t, tiny), tiny).Get("id").Int()
			denied := func() bool {
				return taskDocumentsDecision(pre(t, J{"tool_name": "mcp__atlassian__updateConfluencePage", "tool_input": J{"pageId": "7001", "body": "new text"}})) == "deny"
			}
			True(t, denied(), "both rows read")
			patchDoc(t, docID, "write")
			True(t, !denied(), "a grant on the titled row frees the short link too")
			patchDoc(t, docID, "read")
			patchDoc(t, tinyID, "write")
			True(t, !denied(), "and the grant on the short link frees the titled row")

			patchDoc(t, tinyID, "read")
			API(t, "DELETE", fmt.Sprintf("/api/v2/tasks/%d/documents?url=%s", task, url.QueryEscape(tiny)), nil)
		})

		t.Run("404s a PATCH of a document this task does not have", func(t *testing.T) {
			Eq(t, Do(t, "PATCH", fmt.Sprintf("/api/v2/tasks/%d/documents/999999", task), J{"permission": "write"}).Status, 404)
		})

		t.Run("refuses to copy a document on a host it holds no credentials for", func(t *testing.T) {
			// Notion: nothing here can read the page, so the honest answer is a refusal.
			const spec = "https://www.notion.so/Spec-999"
			id := byURL(attach(t, spec), spec).Get("id").Int()
			r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/documents/%d/copy", task, id), nil)
			Eq(t, r.Status, 409)
			Match(t, r.JSON.Get("error", "message").Str(), `Confluence page or a Google`)
		})

		t.Run("reports the Confluence copy it could not make rather than claiming one", func(t *testing.T) {
			// The harness host has no Jira credentials, so the copy fails — and says so.
			r := Do(t, "POST", fmt.Sprintf("/api/v2/tasks/%d/documents/%d/copy", task, docID), nil)
			Eq(t, r.Status, 409)
			Match(t, r.JSON.Get("error", "message").Str(), `Confluence refused|credentials`)
		})
	})
}
