package settings

import (
	"math"
	"testing"
)

// Reference values printed by Node 22 (String(Number(x)), JSON.stringify).

func TestJSNumber(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{" 12 ", "12"}, {"0x1F", "31"}, {"0X1f", "31"}, {"0b101", "5"}, {"0o17", "15"}, {"1e3", "1000"},
		{".5", "0.5"}, {"5.", "5"}, {"", "0"}, {"abc", "NaN"}, {"1_000", "NaN"}, {"-0x10", "NaN"}, {"+5", "5"},
		{"Infinity", "Infinity"}, {"inf", "NaN"}, {"\u00a05\ufeff", "5"}, {"1e400", "Infinity"}, {"0x", "NaN"},
		{"  -.5e-2 ", "-0.005"},
		{nil, "0"}, {undef, "NaN"}, {true, "1"}, {[]any{}, "0"}, {[]any{7.0}, "7"}, {[]any{1.0, 2.0}, "NaN"}, {NewObj(), "NaN"},
	}
	for _, c := range cases {
		if got := jsString(jsNumber(c.in)); got != c.want {
			t.Errorf("Number(%#v) = %s, want %s", c.in, got, c.want)
		}
	}
}

func TestNumberString(t *testing.T) {
	cases := map[float64]string{
		1e21: "1e+21", 1e-7: "1e-7", 123456789012345680000: "123456789012345680000", 0.30000000000000004: "0.30000000000000004",
		math.Copysign(0, -1): "0", 1.5e-7: "1.5e-7", 0.000001: "0.000001", 5e-324: "5e-324",
		1.7976931348623157e308: "1.7976931348623157e+308", 100: "100", 1e20: "100000000000000000000",
	}
	for in, want := range cases {
		if got := numberString(in); got != want {
			t.Errorf("numberString(%v) = %s, want %s", in, got, want)
		}
	}
}

func TestObjOrderAndEscaping(t *testing.T) {
	v, err := Parse([]byte(`{"b":1,"2":2,"a":3,"1":4,"b":5,"4294967295":6,"01":7}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(Stringify(v, "")), `{"1":4,"2":2,"b":5,"a":3,"4294967295":6,"01":7}`; got != want {
		t.Errorf("order: %s, want %s", got, want)
	}
	if got, want := string(Stringify("\u2028<&>\u0007\"\\\b\f\n\r\t\u001f\u007f", "")), "\"\u2028<&>\\u0007\\\"\\\\\\b\\f\\n\\r\\t\\u001f\u007f\""; got != want {
		t.Errorf("escaping: %s, want %s", got, want)
	}
	// "a😀b".slice(0, 2) keeps the high surrogate alone; JSON.stringify prints it escaped.
	if got, want := string(Stringify(sliceUTF16("a\U0001F600b", 2), "")), `"a\ud83d"`; got != want {
		t.Errorf("lone surrogate: %s, want %s", got, want)
	}
	o := NewObj("x", undef, "y", []any{undef, 1.0}, "z", NewObj())
	if got, want := string(Stringify(o, "  ")), "{\n  \"y\": [\n    null,\n    1\n  ],\n  \"z\": {}\n}"; got != want {
		t.Errorf("indent/undefined: %q, want %q", got, want)
	}
}

func TestSpreadJSIsms(t *testing.T) {
	// {...{a:1}, ..."hi", ...[9], ...5, ...null}
	got := string(Stringify(merged(NewObj("a", 1.0), "hi", []any{9.0}, 5.0, nil), ""))
	if want := `{"0":9,"1":"i","a":1}`; got != want {
		t.Errorf("spread: %s, want %s", got, want)
	}
}

func TestMigratePrPromptText(t *testing.T) {
	gh := "gh p" + "r"
	in := "Run `" + gh + " create`, then `" + gh + " merge --squash`; read `" + gh + " view`."
	want := "Run `pr(action: \"create\", title: \"…\", body: \"…\")`, then `pr(action: \"merge\", method: \"squash\")`; read `" + gh + " view`."
	if got := MigratePrPromptText(in); got != want {
		t.Errorf("got %q", got)
	}
	if MigratePrPromptText(want) != want {
		t.Error("not idempotent")
	}
}
