package tasks

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// jsWS is the character set JS's \s matches (RE2's \s is ASCII only).
const jsWS = `\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}`

// jsRe compiles a JS regex source with \s / \S widened to JS's whitespace set.
func jsRe(src string) *regexp.Regexp {
	var b strings.Builder
	inClass := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if c == '\\' && i+1 < len(src) {
			n := src[i+1]
			switch {
			case n == 's' && inClass:
				b.WriteString(jsWS)
			case n == 's':
				b.WriteString("[" + jsWS + "]")
			case n == 'S' && !inClass:
				b.WriteString("[^" + jsWS + "]")
			default:
				b.WriteByte(c)
				b.WriteByte(n)
			}
			i++
			continue
		}
		switch c {
		case '[':
			inClass = true
		case ']':
			inClass = false
		}
		b.WriteByte(c)
	}
	return regexp.MustCompile(b.String())
}

var (
	docURLRe   = jsRe(`https?://(?:[\w.-]+\.atlassian\.net/wiki/(?:spaces|x|display)/|docs\.google\.com/(?:document|spreadsheets|presentation)/d/|(?:[\w-]+\.)?notion\.so/)[^\s"'<>)\]\\]+`)
	anyURLRe   = jsRe(`^https?://\S+$`)
	queryRe    = regexp.MustCompile(`[?#]`)
	slashes    = regexp.MustCompile(`/+$`)
	httpScheme = regexp.MustCompile(`^http:`)
	gdocRe     = regexp.MustCompile(`^https://docs\.google\.com/(?:document|spreadsheets|presentation)/d/[^/]+`)
	// googleFileID: a canonical Google editor url's file id.
	googleFileID = regexp.MustCompile(`^https://docs\.google\.com/(?:document|spreadsheets|presentation)/d/([\w-]+)`)
)

// CanonicalDocURL is canonicalDocUrl: http(s) only; no query, no fragment, no trailing slash, https;
// a Google editor url cut at the document id. "" when it is not a url. UNIQUE(task_id,url) dedups on it.
func CanonicalDocURL(raw string) string {
	u := jsTrim(raw)
	if !anyURLRe.MatchString(u) {
		return ""
	}
	bare := httpScheme.ReplaceAllString(slashes.ReplaceAllString(queryRe.Split(u, 2)[0], ""), "https:")
	if g := gdocRe.FindString(bare); g != "" {
		return g
	}
	return bare
}

// DocURLsIn is docUrlsIn: the canonical document urls in a text, deduped, first-seen order. A
// `/wiki/spaces/…` url with no content id (a space's page LIST) is not a document — storing one made
// every later create "name" it and be refused.
func DocURLsIn(text string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, m := range docURLRe.FindAllString(text, -1) {
		u := CanonicalDocURL(m)
		if u == "" || (strings.Contains(u, "/wiki/spaces/") && ConfluenceContentID(u) == "") || seen[u] {
			continue
		}
		seen[u] = true
		out = append(out, u)
	}
	return out
}

// EnableGoogleDocsFor turns the built-in google-docs MCP server on for ONE task whose text (a
// reply's thread) names a Google doc: it is off board-wide, so the agent could not open the doc it
// was asked about. A task override, so a resumed session keeps it and the task's gear shows it.
func (s *Service) EnableGoogleDocsFor(ctx context.Context, taskID int64, text string) error {
	for _, u := range DocURLsIn(text) {
		if strings.HasPrefix(u, "https://docs.google.com/") {
			on := true
			return s.SetMCPOverride(ctx, taskID, "google-docs", &on)
		}
	}
	return nil
}

var (
	confluencePage = regexp.MustCompile(`/wiki/(?:spaces/[^/]+/)?(?:pages|database|whiteboard|folder|embed)/(?:[^/]+/)?(\d+)`)
	confluenceTiny = regexp.MustCompile(`/wiki/x/([A-Za-z0-9_-]+)$`)
)

// ConfluenceContentID is lib/confluence_url.mjs confluenceContentId: the content id a Confluence url
// names (`/pages/<id>/…`, `/pages/edit-v2/<id>`, or a `/wiki/x/<tiny>` short link), "" when none.
func ConfluenceContentID(u string) string {
	if m := confluencePage.FindStringSubmatch(u); m != nil {
		return m[1]
	}
	m := confluenceTiny.FindStringSubmatch(u)
	if m == nil {
		return ""
	}
	s := m[1]
	if len(s)%4 == 1 { // Node's lenient base64url drops a dangling sextet
		s = s[:len(s)-1]
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return ""
	}
	id := new(big.Int)
	for i := len(b) - 1; i >= 0; i-- {
		id.Lsh(id, 8).Or(id, big.NewInt(int64(b[i])))
	}
	if id.Sign() <= 0 {
		return ""
	}
	return id.String()
}

// tinyLink is Confluence's short link for a page id: the id as little-endian bytes, base64url.
func tinyLink(pageID string) string {
	id, ok := new(big.Int).SetString(pageID, 10)
	if !ok {
		return ""
	}
	var b []byte
	for ; id.Sign() > 0; id.Rsh(id, 8) {
		b = append(b, byte(new(big.Int).And(id, big.NewInt(0xff)).Int64()))
	}
	if len(b) == 0 {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

var (
	docToolRe = regexp.MustCompile(`(?i)atlassian|confluence|notion|google.?(?:docs|sheets|slides)`)
	docRead   = map[string]bool{"get": true, "read": true, "list": true, "search": true, "find": true, "fetch": true,
		"describe": true, "export": true, "download": true, "query": true, "view": true, "info": true}
	// docWrite outranks docRead: `findAndReplace` names a read verb but is a write.
	docWrite = map[string]bool{"replace": true, "update": true, "delete": true, "insert": true, "create": true,
		"append": true, "write": true, "edit": true, "set": true}
	curlWrite = jsRe(`(?:^|\s)(?:-X|--request)[=\s]*['"]?(?:POST|PUT|PATCH|DELETE)|(?:^|\s)(?:-d|--data(?:-raw|-binary|-urlencode)?)[=\s]`)
)

// toolWords is `name.split("__").pop().split(/[^A-Za-z]+|(?=[A-Z])/)`: words split on non-letters
// and before every capital (RE2 has no lookahead).
func toolWords(name string) []string {
	if i := strings.LastIndex(name, "__"); i >= 0 {
		name = name[i+2:]
	}
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	for _, r := range name {
		switch {
		case r >= 'A' && r <= 'Z':
			flush()
			cur.WriteRune(r)
		case r >= 'a' && r <= 'z':
			cur.WriteRune(r)
		default:
			flush()
		}
	}
	flush()
	return words
}

// IsDocWrite is isDocWrite: a doc-surface tool that is not one of its surface's READS (matched per
// word of the tool's own name, never as a substring; a write word wins), or a curl with a mutating
// method or a body. toolInput is the hook's raw tool_input.
func IsDocWrite(toolName string, toolInput json.RawMessage) bool {
	if docToolRe.MatchString(toolName) {
		read := false
		for _, w := range toolWords(toolName) {
			w = strings.ToLower(w)
			if docWrite[w] {
				return true
			}
			read = read || docRead[w]
		}
		return !read
	}
	var in struct {
		Command any `json:"command"`
	}
	_ = json.Unmarshal(toolInput, &in)
	cmd, ok := in.Command.(string)
	return ok && curlWrite.MatchString(cmd)
}

var googleDocIDs = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"spreadsheets", regexp.MustCompile(`(?:"spreadsheet_?[iI]d"\s*:\s*"|spreadsheets?/(?:d/)?)([\w-]{20,})`)},
	{"document", regexp.MustCompile(`(?:"document_?[iI]d"\s*:\s*"|documents?/(?:d/)?)([\w-]{20,})`)},
	{"presentation", regexp.MustCompile(`(?:"presentation_?[iI]d"\s*:\s*"|presentations?/(?:d/)?)([\w-]{20,})`)},
}

// GoogleDocURLs is googleDocUrls: the Google documents a call names BY ID, as canonical urls.
func GoogleDocURLs(text string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, g := range googleDocIDs {
		for _, m := range g.re.FindAllStringSubmatch(text, -1) {
			u := "https://docs.google.com/" + g.kind + "/d/" + m[1]
			if !seen[u] {
				seen[u] = true
				out = append(out, u)
			}
		}
	}
	return out
}

var (
	cwBase   = jsRe(`"base"\s*:\s*"(https?://[^"\s]+?/wiki)"`)
	cwWebui  = jsRe(`"webui"\s*:\s*"(/spaces/[^"\s]+)"`)
	cwTinyui = jsRe(`"tinyui"\s*:\s*"(/x/[^"\s]+)"`)
	cwAPI    = regexp.MustCompile(`(https?://[\w.-]+\.atlassian\.net/wiki)/(?:api/v2/pages|rest/api/content)(?:/(\d+))?`)
	cwDraft  = regexp.MustCompile(`[?&](?:draftId|pageId)=(\d+)`)
)

// ConfluenceWriteURL is confluenceWriteUrl: the ONE page a Confluence REST write touched — the
// response's `_links.base` + `webui` (or `tinyui`) first, else the page's own short link minted from
// the id in the request url (or a draftId/pageId in the answer). "" when neither names a page.
func ConfluenceWriteURL(command, answer string) string {
	base := sub(cwBase, answer)
	path := sub(cwWebui, answer)
	if path == "" {
		path = sub(cwTinyui, answer)
	}
	if base != "" && path != "" {
		return CanonicalDocURL(base + path)
	}
	api := cwAPI.FindStringSubmatch(command)
	if api == nil {
		return ""
	}
	id := api[2]
	if id == "" {
		id = sub(cwDraft, answer)
	}
	if id == "" {
		return ""
	}
	if tiny := tinyLink(id); tiny != "" {
		return CanonicalDocURL(api[1] + "/x/" + tiny)
	}
	return ""
}

func sub(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

// docKeys: everything that NAMES one document — the url, plus the Confluence content id or Google
// file id, because one page is routinely stored under two url spellings.
func docKeys(u string) []string {
	keys := []string{u}
	if strings.Contains(u, "/wiki/") {
		if id := ConfluenceContentID(u); id != "" {
			keys = append(keys, "confluence:"+id)
		}
	}
	if m := googleFileID.FindStringSubmatch(u); m != nil {
		keys = append(keys, "google:"+m[1])
	}
	return keys
}

var confluenceIDField = jsRe(`"(?:page|content)_?[iI]d"\s*:\s*"?(\d{3,})`)

func docKeysNamedBy(text string) map[string]bool {
	keys := map[string]bool{}
	urls := append(DocURLsIn(text), GoogleDocURLs(text)...)
	if u := ConfluenceWriteURL(text, ""); u != "" {
		urls = append(urls, u)
	}
	for _, u := range urls {
		for _, k := range docKeys(u) {
			keys[k] = true
		}
	}
	for _, m := range confluenceIDField.FindAllStringSubmatch(text, -1) {
		keys["confluence:"+m[1]] = true
	}
	return keys
}

var googleIDField = jsRe(`"(?:document|spreadsheet|presentation)_?[iI]d"\s*:\s*"([\w-]{20,})`)

// targetKeys: the documents a doc-surface tool call WRITES, by its own id argument (documentId,
// spreadsheetId, presentationId, pageId, contentId). A page it only LINKS — a `linkUrl`, a url in the
// body — is not being edited. Empty when the call names no id; then every document it names counts.
// ponytail: MCP tools only — a Bash line can chain curls, so it keeps every url it names.
func targetKeys(toolName, text string) map[string]bool {
	keys := map[string]bool{}
	if !docToolRe.MatchString(toolName) {
		return keys
	}
	for _, m := range googleIDField.FindAllStringSubmatch(text, -1) {
		keys["google:"+m[1]] = true
	}
	for _, m := range confluenceIDField.FindAllStringSubmatch(text, -1) {
		keys["confluence:"+m[1]] = true
	}
	return keys
}

// WrittenDocURLs: the documents a doc write CHANGED, off its input and its response — by the same
// target rule as the deny, so a page the call only links is not recorded on the task.
func WrittenDocURLs(toolName, input, answer string) []string {
	urls := append(DocURLsIn(input+answer), GoogleDocURLs(input+answer)...)
	urls = append(urls, ConfluenceWriteURL(input, answer))
	t := targetKeys(toolName, input)
	out := []string{}
	for _, u := range urls {
		if u == "" {
			continue
		}
		hit := len(t) == 0
		for _, k := range docKeys(u) {
			hit = hit || t[k]
		}
		if hit {
			out = append(out, u)
		}
	}
	return out
}

var (
	confluenceToolRe = regexp.MustCompile(`(?i)confluence|wiki`)
	confluenceAPIRe  = regexp.MustCompile(`/wiki/(?:api/v2/pages|rest/api/content)`)
	draftStatus      = jsRe(`(?i)status\\?"?\s*[:=]\s*\\?"?draft`)
	dataFile         = jsRe(`--?data(?:-raw|-binary|-urlencode)?[=\s]+@([^\s"'\\]+)`)
)

// saysDraft: the call declares Confluence's `status: draft` — in the call itself, or in the body file
// a curl `--data @file` sends (read from the session's cwd; this host is where the session runs).
func saysDraft(text, cwd string) bool {
	if draftStatus.MatchString(text) {
		return true
	}
	for _, m := range dataFile.FindAllStringSubmatch(text, -1) {
		p := m[1]
		if !filepath.IsAbs(p) {
			base := cwd
			if base == "" {
				base = "."
			}
			p = filepath.Join(base, p)
		}
		if b, err := os.ReadFile(p); err == nil && draftStatus.Match(b) {
			return true
		}
	}
	return false
}

// ConfluenceDraftDenyReason is CONFLUENCE_DRAFT_DENY_REASON, verbatim.
const ConfluenceDraftDenyReason = "StackBoard blocks PUBLISHING a Confluence page from an agent session. A published page is " +
	"readable by everyone in its space the moment it exists, so it is an outbound act with no " +
	`queue to park it in. Create it as a DRAFT instead — ` + "`" + `"status": "draft"` + "`" + ` in the create body — ` +
	"then say the draft is there and link it; the user publishes it. Writing a draft is free, " +
	"the edits after it included. To publish from a session, the user switches that document to " +
	`"write" in the Documents section of the task page.`

// jsStringify re-encodes raw JSON exactly as JSON.stringify(JSON.parse(raw)) would (key order and
// escapes), so the patterns below see the text the TypeScript gate saw. Absent/null reads as {}.
func jsStringify(raw json.RawMessage) string {
	v, err := settings.Parse(raw)
	if err != nil || v == nil {
		return "{}"
	}
	return string(settings.Stringify(v, ""))
}

// DocWriteDenyReason is docWriteDenyReason, run at PreToolUse on every tool: why this call may NOT
// change a document, or "" when it may. An agent may write Confluence DRAFTS freely and may not
// PUBLISH — nor change anything the task already has — unless the user switched that document to
// "write". Identity is by page id, so a grant on one row frees the PAGE under every spelling.
func (s *Service) DocWriteDenyReason(ctx context.Context, taskID int64, toolName string, toolInput json.RawMessage, cwd string) (string, error) {
	if !IsDocWrite(toolName, toolInput) {
		return "", nil
	}
	text := jsStringify(toolInput)
	confluence := confluenceToolRe.MatchString(toolName) || confluenceAPIRe.MatchString(text)
	if confluence && saysDraft(text, cwd) {
		return "", nil
	}
	named := docKeysNamedBy(text)
	if t := targetKeys(toolName, text); len(t) > 0 {
		named = t
	}
	docs, err := s.Documents(ctx, taskID)
	if err != nil {
		return "", err
	}
	writable := map[string]bool{}
	for _, d := range docs {
		if d.Permission == "write" {
			for _, k := range docKeys(d.URL) {
				writable[k] = true
			}
		}
	}
	var blocked []string
	for _, d := range docs {
		keys := docKeys(d.URL)
		hit, free := false, false
		for _, k := range keys {
			hit = hit || named[k]
			free = free || writable[k]
		}
		if hit && !free {
			if d.Title != nil {
				blocked = append(blocked, *d.Title)
			} else {
				blocked = append(blocked, d.URL)
			}
		}
	}
	if len(blocked) > 0 {
		return "StackBoard blocks editing a document this task already has: " + strings.Join(blocked, ", ") + ". " +
			"An agent may make its own documents, but changing one a teammate can already read is the " +
			`user's decision. Ask them to switch that document to "write" in the Documents section of ` +
			`the task page — or to use "Create a copy" there, which hands you a duplicate to work on ` +
			"and leaves the original alone.", nil
	}
	if confluence {
		for k := range named {
			if writable[k] {
				return "", nil
			}
		}
		return ConfluenceDraftDenyReason, nil
	}
	return "", nil
}

// ── the task_document rows ────────────────────────────────────────────────

// Document is one task_document row.
type Document struct {
	ID         int64
	URL        string
	Title      *string
	Permission string
	CopyOf     *int64
	CreatedAt  int64
}

// RecordDocument is recordTaskDocument: idempotent on (task, canonical url); a new row emits
// task.changed. True only for a new row.
func (s *Service) RecordDocument(ctx context.Context, taskID int64, rawURL string) (bool, error) {
	u := CanonicalDocURL(rawURL)
	if u == "" {
		return false, nil
	}
	n, err := s.exec(ctx, `INSERT OR IGNORE INTO task_document (task_id, url) VALUES (?, ?)`, taskID, u)
	if err != nil || n == 0 {
		return false, err
	}
	s.emit(bus.TaskChanged, bus.TaskRef{TaskID: taskID})
	return true, nil
}

// Documents is listTaskDocuments: oldest first.
func (s *Service) Documents(ctx context.Context, taskID int64) ([]Document, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, url, title, permission, copy_of, created_at FROM task_document
        WHERE task_id = ? ORDER BY created_at ASC, id ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Document{}
	for rows.Next() {
		var d Document
		if err := rows.Scan(&d.ID, &d.URL, &d.Title, &d.Permission, &d.CopyOf, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SetDocumentPermission is setTaskDocumentPermission (a user action). False when no such doc.
func (s *Service) SetDocumentPermission(ctx context.Context, taskID, docID int64, permission string) (bool, error) {
	n, err := s.exec(ctx, `UPDATE task_document SET permission = ? WHERE id = ? AND task_id = ?`, permission, docID, taskID)
	if err != nil || n == 0 {
		return false, err
	}
	s.emit(bus.TaskChanged, bus.TaskRef{TaskID: taskID})
	return true, nil
}

// RemoveDocument is removeTaskDocument: canonicalised first; always emits.
func (s *Service) RemoveDocument(ctx context.Context, taskID int64, rawURL string) error {
	u := CanonicalDocURL(rawURL)
	if u == "" {
		return nil
	}
	if _, err := s.exec(ctx, `DELETE FROM task_document WHERE task_id = ? AND url = ?`, taskID, u); err != nil {
		return err
	}
	s.emit(bus.TaskChanged, bus.TaskRef{TaskID: taskID})
	return nil
}

// jiraSite is jiraSiteHost(): the Jira site's host while Jira is configured, else "".
func (s *Service) jiraSite() string {
	v := s.view()
	if !s.Settings.Get().ExtensionEnabled("jira") || v.Jira.Host == "" || v.Jira.Email == "" || v.Jira.APIToken == "" {
		return ""
	}
	u, err := url.Parse(v.Jira.Host)
	if err != nil || u.Scheme == "" {
		return ""
	}
	return u.Host
}

// ResolveDocuments is resolveTaskDocuments: name every untitled row once (best-effort, in parallel)
// and answer the list. A row with a title is never asked about again.
func (s *Service) ResolveDocuments(ctx context.Context, taskID int64) ([]Document, error) {
	docs, err := s.Documents(ctx, taskID)
	if err != nil {
		return nil, err
	}
	site := s.jiraSite()
	var wg sync.WaitGroup
	for i := range docs {
		if docs[i].Title != nil {
			continue
		}
		wg.Add(1)
		go func(d *Document) {
			defer wg.Done()
			title := s.fetchDocTitle(ctx, d.URL, site)
			if title == "" {
				return
			}
			if _, err := s.exec(ctx, `UPDATE task_document SET title = ? WHERE id = ?`, title, d.ID); err == nil {
				d.Title = &title
			}
		}(&docs[i])
	}
	wg.Wait()
	return docs, nil
}

func (s *Service) fetchDocTitle(ctx context.Context, u, site string) string {
	var title string
	if site != "" && strings.Contains(u, "//"+site+"/") {
		if id := ConfluenceContentID(u); id != "" && s.Hooks.ConfluenceTitle != nil {
			title, _ = s.Hooks.ConfluenceTitle(ctx, id)
		}
		return title
	}
	if m := googleFileID.FindStringSubmatch(u); m != nil && s.Hooks.DriveName != nil {
		title, _ = s.Hooks.DriveName(ctx, m[1])
	}
	return title
}

// errNotCopyable is copyTaskDocument's refusal for a host it holds no credentials for.
var errNotCopyable = errors.New("StackBoard can only copy a Confluence page or a Google Docs/Sheets/Slides file — " +
	"it holds no credentials for this document's host. Copy it yourself and attach the copy.")

// CopyDocument is copyTaskDocument: a Confluence page becomes a DRAFT copy, a Google editor file a
// "Copy of …"; anything else is refused with a reason. The copy lands `write`, copy_of = the source.
// Every error is a reason for the user (the route answers 409).
func (s *Service) CopyDocument(ctx context.Context, taskID, docID int64) (*Document, error) {
	docs, err := s.Documents(ctx, taskID)
	if err != nil {
		return nil, err
	}
	var src *Document
	for i := range docs {
		if docs[i].ID == docID {
			src = &docs[i]
		}
	}
	if src == nil {
		return nil, errors.New("no such document on this task")
	}
	confluenceID := ""
	if site := s.jiraSite(); site != "" && strings.Contains(src.URL, "//"+site+"/") {
		confluenceID = ConfluenceContentID(src.URL)
	}
	google := googleFileID.FindStringSubmatch(src.URL)
	var copied string
	switch {
	case confluenceID != "":
		if s.Hooks.CopyConfluence != nil {
			copied, _ = s.Hooks.CopyConfluence(ctx, confluenceID)
		}
		if copied == "" {
			return nil, errors.New("Confluence refused the copy (check the Jira credentials).")
		}
	case google != nil:
		name := "Copy"
		if src.Title != nil {
			name = "Copy of " + *src.Title
		}
		if s.Hooks.CopyDrive == nil {
			return nil, errors.New("Google Drive is not connected")
		}
		id, err := s.Hooks.CopyDrive(ctx, google[1], name)
		if err != nil {
			return nil, err
		}
		copied = "https://docs.google.com/" + strings.Split(google[0], "/")[3] + "/d/" + id
	default:
		return nil, errNotCopyable
	}
	canonical := CanonicalDocURL(copied)
	if canonical == "" {
		return nil, errors.New("the copy's link is not a url: " + copied)
	}
	if _, err := s.exec(ctx, `INSERT INTO task_document (task_id, url, permission, copy_of) VALUES (?, ?, 'write', ?)
         ON CONFLICT(task_id, url) DO UPDATE SET permission = 'write', copy_of = excluded.copy_of`, taskID, canonical, src.ID); err != nil {
		return nil, err
	}
	s.emit(bus.TaskChanged, bus.TaskRef{TaskID: taskID})
	docs, err = s.Documents(ctx, taskID)
	if err != nil {
		return nil, err
	}
	for i := range docs {
		if docs[i].URL == canonical {
			return &docs[i], nil
		}
	}
	return nil, errors.New("the copy was not recorded")
}
