package gmail

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// golden_mime.json is lib/gmail_mime.mjs's own output over a synthetic corpus (testdata/gen.mjs).
type golden struct {
	Thread struct {
		Input  json.RawMessage `json:"input"`
		Self   string          `json:"self"`
		Output json.RawMessage `json:"output"`
	} `json:"thread"`
	ThreadNoSelf struct {
		Input  json.RawMessage `json:"input"`
		Output json.RawMessage `json:"output"`
	} `json:"thread_no_self"`
	ThreadEmpty struct {
		Input  json.RawMessage `json:"input"`
		Output json.RawMessage `json:"output"`
	} `json:"thread_empty"`
	Addresses  [][2]json.RawMessage `json:"addresses"`
	Lists      [][2]json.RawMessage `json:"lists"`
	HTML       [][2]string          `json:"html"`
	Entities   [][2]string          `json:"entities"`
	Subjects   [][2]string          `json:"subjects"`
	Words      [][2]string          `json:"words"`
	Format     [][2]json.RawMessage `json:"format"`
	Mime       [][2]json.RawMessage `json:"mime"`
	Recipients []json.RawMessage    `json:"recipients"`
	Context    []string             `json:"context"`
	Filters    [][3]json.RawMessage `json:"filters"`
}

func loadGolden(t *testing.T) golden {
	b, err := os.ReadFile("testdata/golden_mime.json")
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

// sameJSON compares a Go value with a golden by their decoded JSON.
func sameJSON(t *testing.T, what string, got any, want json.RawMessage) {
	t.Helper()
	gb, _ := json.Marshal(got)
	var a, b any
	_ = json.Unmarshal(gb, &a)
	_ = json.Unmarshal(want, &b)
	if !reflect.DeepEqual(a, b) {
		t.Errorf("%s:\n got %s\nwant %s", what, gb, want)
	}
}

func jstr(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

// parsedJSON is the parseThread object's shape.
func parsedJSON(p Parsed) map[string]any {
	return map[string]any{"thread_id": p.ThreadID, "history_id": p.HistoryID, "subject": p.Subject,
		"snippet": p.Snippet, "link": p.Link, "messages": p.Messages}
}

func TestParseThreadGolden(t *testing.T) {
	g := loadGolden(t)
	p, err := ParseThread(g.Thread.Input, g.Thread.Self)
	if err != nil {
		t.Fatal(err)
	}
	sameJSON(t, "thread", parsedJSON(p), g.Thread.Output)
	p, _ = ParseThread(g.ThreadNoSelf.Input, "")
	sameJSON(t, "thread, no self", parsedJSON(p), g.ThreadNoSelf.Output)
	p, _ = ParseThread(g.ThreadEmpty.Input, "x@y.z")
	sameJSON(t, "empty thread", parsedJSON(p), g.ThreadEmpty.Output)
}

func TestLeavesGolden(t *testing.T) {
	g := loadGolden(t)
	for _, c := range g.Addresses {
		sameJSON(t, "parseAddress "+jstr(c[0]), ParseAddress(jstr(c[0])), c[1])
	}
	for _, c := range g.Lists {
		sameJSON(t, "parseAddressList "+jstr(c[0]), ParseAddressList(jstr(c[0])), c[1])
	}
	for _, c := range g.HTML {
		if got := HTMLToText(c[0]); got != c[1] {
			t.Errorf("htmlToText %q:\n got %q\nwant %q", c[0], got, c[1])
		}
	}
	for _, c := range g.Entities {
		if got := DecodeEntities(c[0]); got != c[1] {
			t.Errorf("decodeEntities %q: got %q want %q", c[0], got, c[1])
		}
	}
	for _, c := range g.Subjects {
		if got := ReplySubject(c[0]); got != c[1] {
			t.Errorf("replySubject %q: got %q want %q", c[0], got, c[1])
		}
	}
	for _, c := range g.Words {
		if got := EncodeHeaderWord(c[0]); got != c[1] {
			t.Errorf("encodeHeaderWord %q: got %q want %q", c[0], got, c[1])
		}
	}
	for _, c := range g.Format {
		var a Address
		_ = json.Unmarshal(c[0], &a)
		if got := FormatAddress(&a); got != jstr(c[1]) {
			t.Errorf("formatAddress %s: got %q want %q", c[0], got, jstr(c[1]))
		}
	}
	for _, c := range g.Mime {
		var in struct {
			From      Address   `json:"from"`
			To        []Address `json:"to"`
			Subject   string    `json:"subject"`
			Text      string    `json:"text"`
			InReplyTo *string   `json:"inReplyTo"`
		}
		_ = json.Unmarshal(c[0], &in)
		if got := ReplyMime(in.From, in.To, in.Subject, in.Text, in.InReplyTo); got != jstr(c[1]) {
			t.Errorf("buildReplyMime %s:\n got %q\nwant %q", c[0], got, jstr(c[1]))
		}
	}
	p, _ := ParseThread(g.Thread.Input, "robin@example.com")
	p2, _ := ParseThread(g.Thread.Input, g.Thread.Self)
	for i, want := range g.Recipients {
		sameJSON(t, "replyRecipients", ReplyRecipients(&p2.Messages[i]), want)
	}
	for i, want := range g.Context[:2] {
		if got := ThreadContext(p2.Subject, p2.Messages, i == 0); got != want {
			t.Errorf("buildThreadContext numbered=%v:\n got %q\nwant %q", i == 0, got, want)
		}
	}
	if got := ThreadContext("", nil, false); got != g.Context[2] {
		t.Errorf("empty context %q", got)
	}
	for _, c := range g.Filters {
		var full, empty bool
		_ = json.Unmarshal(c[1], &full)
		_ = json.Unmarshal(c[2], &empty)
		if SenderTriggersActionItems(p.Messages, jstr(c[0])) != full || SenderTriggersActionItems(nil, jstr(c[0])) != empty {
			t.Errorf("senderTriggersActionItems %q", jstr(c[0]))
		}
	}
}

func TestAnswering(t *testing.T) {
	mine, theirs := Message{ID: "a", Mine: true}, Message{ID: "b"}
	if Answering([]Message{theirs, mine}).ID != "b" || Answering([]Message{mine}).ID != "a" || Answering(nil) != nil {
		t.Fatal("answering")
	}
}
