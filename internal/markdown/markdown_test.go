package markdown

import (
	"encoding/json"
	"os"
	"testing"
)

// TestADFGolden pins ToADF to lib/markdown.ts markdownToAdf, key order included (testdata/gen).
func TestADFGolden(t *testing.T) {
	b, err := os.ReadFile("testdata/adf_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		MD  string          `json:"md"`
		ADF json.RawMessage `json:"adf"`
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		got, _ := json.Marshal(ToADF(c.MD))
		want, _ := json.Marshal(c.ADF) // a RawMessage marshals compacted, key order kept
		if string(got) != string(want) {
			t.Errorf("%q:\n got %s\nwant %s", c.MD, got, want)
		}
	}
}
