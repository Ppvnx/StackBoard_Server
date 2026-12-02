package settings

import "testing"

func issuesValue(issues []Issue) []any {
	out := make([]any, len(issues))
	for i, x := range issues {
		out[i] = NewObj("path", x.Path, "message", x.Message)
	}
	return out
}

// zod 4's own messages for the issue kinds the settings schemas can raise (printed by Node 22 + zod 4.4).
func TestSchemaMessages(t *testing.T) {
	s := zObject{fields: []field{
		req("a", zInt{}), req("b", zInt{}), opt("c", zArray{zStr}), req("d", zUnion{zStr, zNumber{}, zBool{}}),
		opt("e", zNullable{zSlug}), req("f", configGroup), req("g", zInt{}), req("h", zEnum{"x", "y"}),
	}}
	v, _ := Parse([]byte(`{"a":1.5,"b":"x","c":null,"d":{},"e":"","f":[1],"g":1152921504606846976,"h":"z"}`))
	var c zctx
	s.parse(&c, v, nil)
	got := Stringify(issuesValue(c.issues), "")
	want := `[{"path":"a","message":"Invalid input: expected int, received number"},` +
		`{"path":"b","message":"Invalid input: expected number, received string"},` +
		`{"path":"c","message":"Invalid input: expected array, received null"},` +
		`{"path":"d","message":"Invalid input"},` +
		`{"path":"e","message":"Too small: expected string to have >=1 characters"},` +
		`{"path":"f","message":"Invalid input: expected record, received array"},` +
		`{"path":"g","message":"Too big: expected int to be <=9007199254740991"},` +
		`{"path":"h","message":"Invalid option: expected one of \"x\"|\"y\""}]`
	if string(got) != want {
		t.Errorf("issues:\n got  %s\n want %s", got, want)
	}
}
