package daemon

import (
	"fmt"
	"strings"
	"testing"
)

// Goldens from Node's StringDecoder("utf8") (what node-pty decodes PTY output with): each case is
// the chunks written, then end(); each output is the code points of one write's result.
func TestDecoderMatchesNode(t *testing.T) {
	cases := []struct {
		chunks [][]byte
		want   []string
	}{
		{[][]byte{{0x61, 0xe2, 0x82}, {0xac, 0x62}}, []string{"61", "20ac 62", ""}},
		{[][]byte{{0xe2, 0x82, 0x41}}, []string{"fffd 41", ""}},
		{[][]byte{{0xff, 0x41}}, []string{"fffd 41", ""}},
		{[][]byte{{0xf0, 0x9f}, {0x98, 0x80}}, []string{"", "1f600", ""}},
		{[][]byte{{0xed, 0xa0, 0x80}}, []string{"fffd fffd fffd", ""}},
		{[][]byte{{0xc0, 0xaf}}, []string{"fffd fffd", ""}},
		{[][]byte{{0xf4, 0x90, 0x80, 0x80}}, []string{"fffd fffd fffd fffd", ""}},
		{[][]byte{{0xe0, 0x80, 0x80}}, []string{"fffd fffd fffd", ""}},
		{[][]byte{{0xf0, 0x9f, 0x98}}, []string{"", "fffd"}},
		{[][]byte{{0x80, 0x80, 0x41}}, []string{"fffd fffd 41", ""}},
		{[][]byte{{0xe2}, {0x82}, {0xac}}, []string{"", "", "20ac", ""}},
		{[][]byte{{0xf1, 0x80, 0x41}}, []string{"fffd 41", ""}},
	}
	for i, c := range cases {
		var d Decoder
		var got []string
		for _, ch := range c.chunks {
			got = append(got, cps(d.Decode(ch)))
		}
		got = append(got, cps(d.Flush()))
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("case %d: got %q want %q", i, got, c.want)
		}
	}
}

func cps(s string) string {
	var out []string
	for _, r := range s {
		out = append(out, fmt.Sprintf("%x", r))
	}
	return strings.Join(out, " ")
}

func TestUTF16Arithmetic(t *testing.T) {
	s := "a😀b" // 1 + 2 + 1 units
	if Len16(s) != 4 {
		t.Fatalf("Len16 = %d", Len16(s))
	}
	for n, want := range map[int]string{0: "", 1: "b", 2: "�b", 3: "😀b", 4: s, 9: s} {
		if got := Tail16(s, n); got != want {
			t.Errorf("Tail16(%d) = %q want %q", n, got, want)
		}
	}
	for k, want := range map[int]string{0: s, 1: "😀b", 2: "�b", 3: "b", 4: "", 9: ""} {
		if got := Drop16(s, k); got != want {
			t.Errorf("Drop16(%d) = %q want %q", k, got, want)
		}
	}
	for n, want := range map[int]string{0: "", 1: "a", 2: "a�", 3: "a😀", 9: s} {
		if got := Head16(s, n); got != want {
			t.Errorf("Head16(%d) = %q want %q", n, got, want)
		}
	}
}

func TestReplayAmortisedTrim(t *testing.T) {
	var r Replay
	chunk := strings.Repeat("x", 1000)
	var off int64
	for i := 0; i < 600; i++ { // 600k units: past 2x the cap once
		if got := r.Append(chunk); got != off {
			t.Fatalf("offset %d want %d", got, off)
		}
		off += 1000
	}
	if r.Total != 600_000 {
		t.Fatalf("total %d", r.Total)
	}
	if got := Len16(r.Read()); got != MaxReplay {
		t.Fatalf("read %d units, want the cap %d", got, MaxReplay)
	}
	if r.units > 2*MaxReplay {
		t.Fatalf("buffer above the high-water mark: %d", r.units)
	}
}
