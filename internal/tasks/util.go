package tasks

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
)

// jsSpace is JS's String.prototype.trim whitespace set (WhiteSpace + LineTerminator).
func jsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}

// jsTrim is String.prototype.trim (zod's .trim() too).
func jsTrim(s string) string { return strings.TrimFunc(s, jsSpace) }

var slugJunk = regexp.MustCompile(`[^a-z0-9]+`)

// Slugify is lib/git.ts slugify: lower-case, runs of anything else → "-", no leading/trailing "-".
func Slugify(s string) string {
	return strings.Trim(slugJunk.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

// SessionTitleFor is sessionTitleFor: the auto-rename target for a fresh session.
func SessionTitleFor(t *Task) string { return Slugify(t.JiraKey + " " + t.Title) }

var (
	jsDecimal = regexp.MustCompile(`^[+-]?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?$`)
	jsRadix   = regexp.MustCompile(`^0([xXoObB])([0-9a-fA-F]+)$`)
)

// jsNumber is JS Number(string): trimmed, "" → 0, decimal/exponent, 0x/0o/0b, ±Infinity; else NaN.
func jsNumber(raw string) float64 {
	s := jsTrim(raw)
	switch s {
	case "":
		return 0
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	if m := jsRadix.FindStringSubmatch(s); m != nil {
		base := map[byte]int{'x': 16, 'X': 16, 'o': 8, 'O': 8, 'b': 2, 'B': 2}[m[1][0]]
		if n, err := strconv.ParseUint(m[2], base, 64); err == nil {
			return float64(n)
		}
		return math.NaN()
	}
	if !jsDecimal.MatchString(s) {
		return math.NaN()
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil && !math.IsInf(f, 0) {
		return math.NaN()
	}
	return f
}

// jsInt is `Number(raw)` passing Number.isInteger.
func jsInt(raw string) (int64, bool) {
	f := jsNumber(raw)
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || math.Abs(f) > 1<<62 {
		return 0, false
	}
	return int64(f), true
}

// PathID is the repos group's pathId: z.coerce.number().int().positive().
func PathID(raw string) (int64, bool) {
	n, ok := jsInt(raw)
	return n, ok && n > 0
}

// sliceUTF16 is JS s.slice(0, n): n UTF-16 code units, so a cap lands where the TS host's did.
func sliceUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n { // ponytail: JS would keep half a surrogate pair here; Go drops the whole rune
			return s[:i]
		}
		units += w
	}
	return s
}

// utf16Len is JS s.length.
func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// JSTrim is String.prototype.trim (zod's .trim()), for the sibling packages' handlers.
func JSTrim(s string) string { return jsTrim(s) }
