package slack

import (
	"encoding/json"
	"testing"
)

// Goldens are lib/slack_activity.ts's own flatteners run by node over the same input.
const flattenInput = `{"text":"fallback","user":"U7","blocks":[
 {"type":"rich_text","elements":[
  {"type":"rich_text_section","elements":[
   {"type":"text","text":"Hi "},{"type":"user","user_id":"U1"},{"type":"text","text":" see "},
   {"type":"link","url":"https://e.x","text":"docs"},{"type":"link","url":"https://bare.x"},
   {"type":"text","text":"bold","style":{"bold":true,"italic":true}},{"type":"text","text":"c","style":{"code":true}},
   {"type":"usergroup","usergroup_id":"S9"},{"type":"channel","channel_id":"C9"},{"type":"broadcast","range":"here"},
   {"type":"emoji","name":"tada"},{"type":"text","text":"x","style":{"strike":true}}]},
  {"type":"rich_text_section","elements":[]},
  {"type":"rich_text_section","elements":[]},
  {"type":"rich_text_list","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"one"}]},
   {"type":"rich_text_section","elements":[{"type":"text","text":"  "}]}]},
  {"type":"rich_text_preformatted","elements":[{"type":"text","text":"code()"}]},
  {"type":"rich_text_quote","elements":[{"type":"text","text":"quoted"}]}]},
 {"type":"section","text":{"text":"  *Sec*  "},"fields":[{"text":"f1"},{"text":" "}]},
 {"type":"header","text":{"text":"Head"}},
 {"type":"context","elements":[{"type":"mrkdwn","text":"ctx"}]}],
 "attachments":[{"pretext":"pre","title":"T","text":"body","fallback":"fb","fields":[{"title":"k","value":"v"}],
  "blocks":[{"type":"context","elements":[{"text":{"text":"inner"}}]}]}]}`

func TestFlattenMatchesTS(t *testing.T) {
	var m Reply
	if err := json.Unmarshal([]byte(flattenInput), &m); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, got, want string }{
		{"richTextBlocks", richTextBlocks(m.Blocks), "Hi <@U1> see <https://e.x|docs><https://bare.x|https://bare.x>_*bold*_`c`<!subteam^S9><#C9>@here:tada:~x~\n\n• one\n```\ncode()\n```\n> quoted"},
		{"messageBlocksText", messageBlocksText(m.Blocks), "*Sec*\nf1\nHead"},
		{"blocksText", blocksText(m.Blocks), "*Sec*\nf1\nHead\nctx"},
		{"matchableText", matchableText(m), "fallback\n*Sec*\nf1\nHead\npre\nT\nbody\nfb\ninner\nk\nv"},
		{"formatThreadText", formatThreadText([]Reply{m, {Username: "bot"}}), "U7: fallback\n*Sec*\nf1\nHead\npre\nT\nbody\nfb\ninner\nk\nv\nbot: "},
	} {
		if c.got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, c.got, c.want)
		}
	}
}

func TestTemplates(t *testing.T) {
	if got := EscapeText("pin :memory: <a> & b"); got != "pin :\u200bmemory: &lt;a&gt; &amp; b" {
		t.Fatal(got)
	}
	if got := RenderMessage("<{pr_link}|{pr_title}> {repo} {jira_key} {x}", "https://g/p/1", "Fix :bug:", "app", "AB-1"); got != "<https://g/p/1|Fix :\u200bbug:> app AB-1 {x}" {
		t.Fatal(got)
	}
	if got := RenderAskReviewComment("[{channel_name}]({channel_link}) {pr_title}", "u", "a :b:", "", "", "#eng", nil); got != "[#eng](#eng) a :b:" {
		t.Fatal(got)
	}
	if ch, ts, ok := ParseArchiveLink("https://acme.slack.com/archives/C0123ABCDE/p1781188291804539?thread_ts=1"); !ok || ch != "C0123ABCDE" || ts != "1781188291.804539" {
		t.Fatal(ch, ts, ok)
	}
	if _, _, ok := ParseArchiveLink("https://example.com/nope"); ok {
		t.Fatal("not an archive link")
	}
	if got := AppLink("https://acme.slack.com/archives/C1/p1781188291804539", "T1"); got != "slack://channel?team=T1&id=C1&message=1781188291.804539" {
		t.Fatal(got)
	}
	if AppLink("https://acme.slack.com/archives/C1/p1781188291804539", "") != "" {
		t.Fatal("no team, no deep link")
	}
}

func TestParseCursor(t *testing.T) {
	s := func(v string) *string { return &v }
	if c, err := ParseCursor(s("1781800000.42")); err != nil || c.CreatedAt != 1781800000 || c.ID != 42 {
		t.Fatal(c, err)
	}
	for _, bad := range []string{"nonsense", "1.x", "1.5.x", "a.1"} {
		if _, err := ParseCursor(s(bad)); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	if c, err := ParseCursor(nil); c != nil || err != nil {
		t.Fatal("no cursor, no bound")
	}
}
