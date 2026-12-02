package adf

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// The golden is lib/markdown.ts markdownToAdf run over each case (node --experimental-strip-types).
// The second golden (testdata/gen/gen.mjs) adds the JS-whitespace edge cases (nbsp, U+3000 bullets).
func TestFromMarkdownMatchesTS(t *testing.T) {
	for _, f := range []string{"testdata/markdown_golden.json", "testdata/markdown_golden_md.json"} {
		t.Run(f, func(t *testing.T) { matchGolden(t, f) })
	}
}

func matchGolden(t *testing.T, file string) {
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		MD  string `json:"md"`
		ADF any    `json:"adf"`
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		out, _ := json.Marshal(FromMarkdown(c.MD))
		var got any
		_ = json.Unmarshal(out, &got)
		if !reflect.DeepEqual(got, c.ADF) {
			want, _ := json.Marshal(c.ADF)
			t.Errorf("%q:\n got %s\nwant %s", c.MD, out, want)
		}
	}
}

func TestTextExtraction(t *testing.T) {
	var doc any
	_ = json.Unmarshal([]byte(`{"type":"doc","content":[
		{"type":"heading","content":[{"type":"text","text":"H"}]},
		{"type":"paragraph","content":[{"type":"text","text":"a "},{"type":"text","text":"b","marks":[]}]},
		{"type":"bulletList","content":[{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"i"}]}]}]},
		{"type":"rule"},
		{"type":"codeBlock","content":[{"type":"text","text":"x"}]}]}`), &doc)
	if got := DescriptionText(doc); got != "H\na b\ni\nx" {
		t.Errorf("description %q", got)
	}
	if got := CommentText(doc); got != "H\na b\ni\n\nx\n" {
		t.Errorf("comment %q", got)
	}
	if DescriptionText("plain") != "plain" || CommentText("plain") != "" {
		t.Error("a bare string is a description, never a comment")
	}
}
