package gmail

// The pure half of the Gmail integration (lib/gmail_mime.mjs): a Gmail API thread (`threads.get`,
// format=full) into the stored shape the Email page renders and the action-items one-shot reads, and
// the RFC 5322 message a reply sends. No network, no DB, no settings — golden-tested against the TS
// module (testdata/golden_mime.json).

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Address is one `{name, email}`; Name nil = a bare address.
type Address struct {
	Name  *string `json:"name"`
	Email string  `json:"email"`
}

// Message is one stored message (GmailMessage) — message_id and reply_to included; the wire strips
// them (WireMessage).
type Message struct {
	ID        string    `json:"id"`
	MessageID *string   `json:"message_id"`
	From      *Address  `json:"from"`
	ReplyTo   *Address  `json:"reply_to"`
	To        []Address `json:"to"`
	Cc        []Address `json:"cc"`
	Subject   string    `json:"subject"`
	Date      int64     `json:"date"` // epoch ms, Gmail's internalDate
	Snippet   string    `json:"snippet"`
	Text      string    `json:"text"`
	HTML      *string   `json:"html"`
	Unread    bool      `json:"unread"`
	Mine      bool      `json:"mine"`
}

// Parsed is one thread as stored (parseThread).
type Parsed struct {
	ThreadID  string
	HistoryID *string
	Subject   string
	Snippet   string
	Link      string
	Messages  []Message
}

// The threads.get payload, as far as it is read.
type apiThread struct {
	ID        string       `json:"id"`
	HistoryID *string      `json:"historyId"`
	Snippet   *string      `json:"snippet"`
	Messages  []apiMessage `json:"messages"`
}

type apiMessage struct {
	ID           string   `json:"id"`
	LabelIDs     []string `json:"labelIds"`
	InternalDate *string  `json:"internalDate"`
	Snippet      *string  `json:"snippet"`
	Payload      *apiPart `json:"payload"`
}

type apiHeader struct {
	Name  *string `json:"name"`
	Value *string `json:"value"`
}

type apiPart struct {
	MimeType *string     `json:"mimeType"`
	Filename string      `json:"filename"`
	Headers  []apiHeader `json:"headers"`
	Body     *struct {
		Data string `json:"data"`
	} `json:"body"`
	Parts []*apiPart `json:"parts"`
}

// decodeBase64URL is Buffer.from(b64url, "base64"): padding optional, characters outside the
// alphabet (whitespace) skipped.
func decodeBase64URL(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '+', r == '/':
			return r
		case r == '-':
			return '+'
		case r == '_':
			return '/'
		}
		return -1
	}, s)
	if len(s)%4 == 1 { // a lone trailing sextet carries no whole byte
		s = s[:len(s)-1]
	}
	b, _ := base64.RawStdEncoding.DecodeString(s)
	return string(b)
}

// headerOf is a header's value, case-insensitively; nil when absent.
func headerOf(headers []apiHeader, name string) *string {
	lower := strings.ToLower(name)
	for _, h := range headers {
		n := ""
		if h.Name != nil {
			n = *h.Name
		}
		if strings.ToLower(n) == lower {
			return h.Value
		}
	}
	return nil
}

var (
	angleAddr = regexp.MustCompile(`^(.*?)<([^>]+)>\s*$`)
	quotedRe  = regexp.MustCompile(`^"(.*)"$`)
)

// ParseAddress: `"Ada Lovelace" <ada@example.com>` → {name, email}; a bare address keeps name nil;
// nothing resolvable → nil.
func ParseAddress(raw string) *Address {
	if raw == "" {
		return nil
	}
	s := api.JSTrim(raw)
	if m := angleAddr.FindStringSubmatch(s); m != nil {
		name := api.JSTrim(quotedRe.ReplaceAllString(api.JSTrim(m[1]), "$1"))
		a := &Address{Email: strings.ToLower(api.JSTrim(m[2]))}
		if name != "" {
			a.Name = &name
		}
		return a
	}
	if strings.Contains(s, "@") {
		s = strings.TrimSuffix(strings.TrimPrefix(s, "<"), ">")
		return &Address{Email: strings.ToLower(s)}
	}
	return nil
}

// ParseAddressList splits a comma-separated address header; commas inside a quoted display name
// stay with the name.
func ParseAddressList(raw string) []Address {
	out := []Address{}
	if raw == "" {
		return out
	}
	var cur strings.Builder
	quoted := false
	for _, ch := range raw {
		if ch == '"' {
			quoted = !quoted
		}
		if ch == ',' && !quoted {
			if a := ParseAddress(cur.String()); a != nil {
				out = append(out, *a)
			}
			cur.Reset()
		} else {
			cur.WriteRune(ch)
		}
	}
	if a := ParseAddress(cur.String()); a != nil {
		out = append(out, *a)
	}
	return out
}

// extractBodies: the FIRST text/plain and text/html bodies of a MIME tree; a part with a filename is
// an attachment, a nested multipart is walked.
func extractBodies(payload *apiPart) (text, html *string) {
	var walk func(p *apiPart)
	walk = func(p *apiPart) {
		if p == nil {
			return
		}
		if len(p.Parts) > 0 {
			for _, c := range p.Parts {
				walk(c)
			}
			return
		}
		if p.Filename != "" {
			return
		}
		mime := ""
		if p.MimeType != nil {
			mime = strings.ToLower(*p.MimeType)
		}
		data := ""
		if p.Body != nil && p.Body.Data != "" {
			data = decodeBase64URL(p.Body.Data)
		}
		if mime == "text/plain" && text == nil {
			text = &data
		} else if mime == "text/html" && html == nil {
			html = &data
		}
	}
	walk(payload)
	return
}

var (
	entityRe = regexp.MustCompile(`(?i)&(#x[0-9a-f]+|#\d+|[a-z]+);`)
	entities = map[string]string{"amp": "&", "lt": "<", "gt": ">", "quot": `"`, "apos": "'", "nbsp": " "}
)

// DecodeEntities: `&amp;` / `&#39;` / `&#x27;` → the character.
func DecodeEntities(s string) string {
	return entityRe.ReplaceAllStringFunc(s, func(m string) string {
		c := strings.ToLower(m[1 : len(m)-1])
		if strings.HasPrefix(c, "#x") {
			n, err := strconv.ParseInt(c[2:], 16, 64)
			if err != nil || n > 0x10FFFF {
				return m
			}
			return string(rune(n))
		}
		if strings.HasPrefix(c, "#") {
			n, err := strconv.ParseInt(c[1:], 10, 64)
			if err != nil || n > 0x10FFFF {
				return m
			}
			return string(rune(n))
		}
		if v, ok := entities[c]; ok {
			return v
		}
		return m
	})
}

var (
	htmlComment = regexp.MustCompile(`<!--(?s:.*?)-->`)
	htmlBlocks  = []*regexp.Regexp{ // /<(script|style|head)[\s\S]*?<\/\1>/gi, one tag at a time (RE2 has no \1)
		regexp.MustCompile(`(?is)<script.*?</script>`),
		regexp.MustCompile(`(?is)<style.*?</style>`),
		regexp.MustCompile(`(?is)<head.*?</head>`),
	}
	htmlLink     = regexp.MustCompile(`(?i)<a\b[^>]*href="([^"]*)"[^>]*>((?s:.*?))</a>`)
	htmlTag      = regexp.MustCompile(`<[^>]+>`)
	htmlBr       = regexp.MustCompile(`(?i)<br\s*/?>`)
	htmlBlockEnd = regexp.MustCompile(`(?i)</(p|div|tr|li|h[1-6]|blockquote|pre|table)>`)
	htmlLi       = regexp.MustCompile(`(?i)<li\b[^>]*>`)
	httpRe       = regexp.MustCompile(`(?i)^https?:`)
	hspace       = regexp.MustCompile("[ \t ]+")
	spaceNL      = regexp.MustCompile(` *\n *`)
	manyNL       = regexp.MustCompile(`\n{3,}`)
)

// HTMLToText is a readable plain text out of an HTML body — a regex pass, not a DOM. Links keep their
// target in brackets when the visible text is not already the URL.
func HTMLToText(html string) string {
	if html == "" {
		return ""
	}
	s := htmlComment.ReplaceAllString(html, "")
	s = stripBlocks(s)
	s = htmlLink.ReplaceAllStringFunc(s, func(m string) string {
		sm := htmlLink.FindStringSubmatch(m)
		label := api.JSTrim(htmlTag.ReplaceAllString(sm[2], ""))
		if label == "" {
			return ""
		}
		target := DecodeEntities(sm[1])
		if label == target || !httpRe.MatchString(target) {
			return label
		}
		return label + " (" + target + ")"
	})
	s = htmlBr.ReplaceAllString(s, "\n")
	s = htmlBlockEnd.ReplaceAllString(s, "\n")
	s = htmlLi.ReplaceAllString(s, "• ")
	s = htmlTag.ReplaceAllString(s, "")
	s = DecodeEntities(s)
	s = strings.ReplaceAll(s, "\r", "")
	s = hspace.ReplaceAllString(s, " ")
	s = spaceNL.ReplaceAllString(s, "\n")
	s = manyNL.ReplaceAllString(s, "\n\n")
	return api.JSTrim(s)
}

// stripBlocks is the one global, left-to-right pass of /<(script|style|head)[\s\S]*?<\/\1>/gi: at
// each position the earliest opening of any of the three wins, and its own closing tag ends it.
func stripBlocks(s string) string {
	var b strings.Builder
	for {
		best, bestEnd := -1, -1
		for _, re := range htmlBlocks {
			if loc := re.FindStringIndex(s); loc != nil && (best < 0 || loc[0] < best) {
				best, bestEnd = loc[0], loc[1]
			}
		}
		if best < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:best])
		s = s[bestEnd:]
	}
}

// ThreadLink is the Gmail URL that opens a thread in the browser.
func ThreadLink(threadID string) string { return "https://mail.google.com/mail/u/0/#all/" + threadID }

// ParseThread is parseThread: one threads.get payload → the stored thread. self is the connected
// account's address; a message from it is `mine`.
func ParseThread(raw []byte, self string) (Parsed, error) {
	var t apiThread
	if err := json.Unmarshal(raw, &t); err != nil {
		return Parsed{}, err
	}
	me := strings.ToLower(self)
	msgs := make([]Message, 0, len(t.Messages))
	for _, m := range t.Messages {
		var headers []apiHeader
		if m.Payload != nil {
			headers = m.Payload.Headers
		}
		text, html := extractBodies(m.Payload)
		var from, replyTo *Address
		if v := headerOf(headers, "From"); v != nil {
			from = ParseAddress(*v)
		}
		if v := headerOf(headers, "Reply-To"); v != nil {
			replyTo = ParseAddress(*v)
		}
		str := func(name string) string {
			if v := headerOf(headers, name); v != nil {
				return *v
			}
			return ""
		}
		msg := Message{
			ID:        m.ID,
			MessageID: headerOf(headers, "Message-Id"),
			From:      from,
			ReplyTo:   replyTo,
			To:        ParseAddressList(str("To")),
			Cc:        ParseAddressList(str("Cc")),
			Subject:   str("Subject"),
			HTML:      html,
			Mine:      from != nil && me != "" && from.Email == me,
		}
		if m.InternalDate != nil {
			msg.Date = int64(jsNumber(*m.InternalDate))
		}
		if m.Snippet != nil {
			msg.Snippet = DecodeEntities(*m.Snippet)
		}
		switch {
		case text != nil:
			msg.Text = *text
		case html != nil:
			msg.Text = HTMLToText(*html)
		}
		for _, l := range m.LabelIDs {
			if l == "UNREAD" {
				msg.Unread = true
			}
		}
		msgs = append(msgs, msg)
	}
	p := Parsed{ThreadID: t.ID, HistoryID: t.HistoryID, Link: ThreadLink(t.ID), Messages: msgs}
	for _, m := range msgs {
		if m.Subject != "" {
			p.Subject = m.Subject
			break
		}
	}
	if len(msgs) > 0 {
		p.Snippet = msgs[len(msgs)-1].Snippet
	} else if t.Snippet != nil {
		p.Snippet = DecodeEntities(*t.Snippet)
	}
	return p, nil
}

// ThreadContext is buildThreadContext: the thread as the one-shot (and an accepted item's brief)
// reads it — messages each with sender, moment and plain-text body clipped to 4000 UTF-16 units; the
// user's own marked "(you)".
func ThreadContext(subject string, msgs []Message, numbered bool) string {
	const clip = 4000
	if subject == "" {
		subject = "(no subject)"
	}
	lines := []string{"Subject: " + subject}
	for i, m := range msgs {
		who := "unknown"
		if m.From != nil {
			who = m.From.Email
			if m.From.Name != nil {
				who = *m.From.Name
			}
			if m.Mine {
				who += " (you)"
			}
		}
		at := ""
		if m.Date != 0 {
			at = " · " + time.UnixMilli(m.Date).UTC().Format("2006-01-02T15:04:05.000Z")
		}
		n := ""
		if numbered {
			n = fmt.Sprintf("[%d] ", i+1)
		}
		body := api.JSTrim(m.Text)
		if utf16Len(body) > clip {
			body = sliceUTF16(body, clip) + "…"
		}
		lines = append(lines, "", n+who+at+":", body)
	}
	return strings.Join(lines, "\n")
}

// SenderTriggersActionItems: does this thread hold a message from someone ELSE whose address
// contains one of the comma-separated filter terms (gmail.action_items_from)? Blank ⇒ every thread.
func SenderTriggersActionItems(msgs []Message, filter string) bool {
	var terms []string
	for _, t := range strings.Split(filter, ",") {
		if t = strings.ToLower(api.JSTrim(t)); t != "" {
			terms = append(terms, t)
		}
	}
	if len(terms) == 0 {
		return true
	}
	for _, m := range msgs {
		if m.Mine || m.From == nil || m.From.Email == "" {
			continue
		}
		email := strings.ToLower(m.From.Email)
		for _, t := range terms {
			if strings.Contains(email, t) {
				return true
			}
		}
	}
	return false
}

var mustQuote = regexp.MustCompile(`[",;:<>@]`)

// FormatAddress is a To:/From: value. A display name carrying `",;:<>@` is quoted (unless it went out
// as an encoded word), `"` escaped.
func FormatAddress(a *Address) string {
	if a == nil {
		return ""
	}
	if a.Name == nil || *a.Name == "" {
		return a.Email
	}
	enc := EncodeHeaderWord(*a.Name)
	if !strings.HasPrefix(enc, "=?") && mustQuote.MatchString(enc) {
		enc = `"` + strings.ReplaceAll(enc, `"`, `\"`) + `"`
	}
	return enc + " <" + a.Email + ">"
}

var (
	crlfRun  = regexp.MustCompile(`[\r\n]+`)
	nonASCII = regexp.MustCompile(`[^\x20-\x7e]`)
)

// EncodeHeaderWord is an RFC 2047 encoded word when the value holds anything outside printable
// ASCII; newlines folded to a space either way, so nothing can inject a header.
func EncodeHeaderWord(s string) string {
	v := api.JSTrim(crlfRun.ReplaceAllString(s, " "))
	if !nonASCII.MatchString(v) {
		return v
	}
	return "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(v)) + "?="
}

var rePrefix = regexp.MustCompile(`(?i)^re\s*:`)

// ReplySubject: "Q4 plan" → "Re: Q4 plan"; an existing Re: prefix is not doubled; blank → "Re:".
func ReplySubject(subject string) string {
	s := api.JSTrim(subject)
	if s == "" {
		return "Re:"
	}
	if rePrefix.MatchString(s) {
		return s
	}
	return "Re: " + s
}

// ReplyRecipients: its Reply-To when the sender named one, else its From. Reply, not reply-all.
func ReplyRecipients(m *Message) []Address {
	if m == nil {
		return []Address{}
	}
	if m.ReplyTo != nil {
		return []Address{*m.ReplyTo}
	}
	if m.From != nil {
		return []Address{*m.From}
	}
	return []Address{}
}

// Answering is the message a reply answers: the newest one from someone else, else the last.
func Answering(msgs []Message) *Message {
	for i := len(msgs) - 1; i >= 0; i-- {
		if !msgs[i].Mine {
			return &msgs[i]
		}
	}
	if len(msgs) == 0 {
		return nil
	}
	return &msgs[len(msgs)-1]
}

// JoinAddresses is a header value: the addresses, formatted, ", "-joined.
func JoinAddresses(as []Address) string {
	out := make([]string, len(as))
	for i := range as {
		out[i] = FormatAddress(&as[i])
	}
	return strings.Join(out, ", ")
}

// ReplyMime is buildReplyMime: the RFC 5322 message a reply sends — From, To, Subject (RFC 2047 when
// non-ASCII), In-Reply-To + References naming the answered Message-Id when known, a plain-text utf-8
// body in base64 wrapped at 76, CRLF line ends.
func ReplyMime(from Address, to []Address, subject, text string, inReplyTo *string) string {
	headers := []string{
		"From: " + FormatAddress(&from),
		"To: " + JoinAddresses(to),
		"Subject: " + EncodeHeaderWord(subject),
	}
	if inReplyTo != nil && *inReplyTo != "" {
		headers = append(headers, "In-Reply-To: "+*inReplyTo, "References: "+*inReplyTo)
	}
	headers = append(headers, "MIME-Version: 1.0", `Content-Type: text/plain; charset="UTF-8"`, "Content-Transfer-Encoding: base64")
	b64 := base64.StdEncoding.EncodeToString([]byte(crlf.ReplaceAllString(text, "\r\n")))
	var body strings.Builder
	for len(b64) >= 76 {
		body.WriteString(b64[:76] + "\r\n")
		b64 = b64[76:]
	}
	body.WriteString(b64)
	return strings.Join(headers, "\r\n") + "\r\n\r\n" + body.String()
}

var crlf = regexp.MustCompile(`\r?\n`)

// ── JavaScript string semantics ───────────────────────────────────────────

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

// sliceUTF16 is s.slice(0, n) in UTF-16 code units (a split surrogate pair is dropped whole).
func sliceUTF16(s string, n int) string {
	u := utf16.Encode([]rune(s))
	if len(u) <= n {
		return s
	}
	return string(utf16.Decode(u[:n]))
}

// jsNumber is Number(s) for a decimal string; NaN reads as 0 (a missing internalDate).
func jsNumber(s string) float64 {
	f, err := strconv.ParseFloat(api.JSTrim(s), 64)
	if err != nil {
		return 0
	}
	return f
}
