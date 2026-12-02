package cli

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
)

// The CLI measures text as JavaScript does — in UTF-16 code units — because the goldens pin the
// column alignment `padEnd` and `truncate` produce, glyphs like … and — included.

func u16len(s string) int { return len(utf16.Encode([]rune(s))) }

// u16slice is s.slice(0, n) in UTF-16 units (a split surrogate prints as U+FFFD, as Node writes one).
func u16slice(s string, from, to int) string {
	u := utf16.Encode([]rune(s))
	if to > len(u) {
		to = len(u)
	}
	if from > to {
		return ""
	}
	return string(utf16.Decode(u[from:to]))
}

func truncate(s string, n int) string {
	if u16len(s) > n {
		return u16slice(s, 0, n-1) + "…"
	}
	return s
}

func padEnd(s string, n int) string {
	if l := u16len(s); l < n {
		return s + strings.Repeat(" ", n-l)
	}
	return s
}

func padStart(s string, n int) string {
	if l := u16len(s); l < n {
		return strings.Repeat(" ", n-l) + s
	}
	return s
}

// relTime is "12s ago" … "3d ago", or — for nothing.
func relTime(unixSeconds any) string {
	if !truthy(unixSeconds) {
		return "—"
	}
	secs := math.Max(0, math.Floor(float64(time.Now().UnixMilli())/1000-num(unixSeconds)))
	if secs < 60 {
		return fmt.Sprintf("%.0fs ago", secs)
	}
	mins := math.Floor(secs / 60)
	if mins < 60 {
		return fmt.Sprintf("%.0fm ago", mins)
	}
	hours := math.Floor(mins / 60)
	if hours < 24 {
		return fmt.Sprintf("%.0fh ago", hours)
	}
	return fmt.Sprintf("%.0fd ago", math.Floor(hours/24))
}

var windowRe = regexp.MustCompile(`(?i)^(\d+)\s*([hdw])?$`)

// parseWindow reads "7d", "48h", "2w" (a bare number is days) as seconds; ok false on garbage.
func parseWindow(s string) (float64, bool) {
	m := windowRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, false
	}
	n := jsNumber(m[1])
	switch strings.ToLower(m[2]) {
	case "h":
		return n * 3600, true
	case "w":
		return n * 604800, true
	}
	return n * 86400, true
}

// localeString is Date#toLocaleString() for ms. ponytail: en-US's layout, always — Node follows the
// machine's ICU locale, which this does not try to reproduce.
func localeString(ms float64) string {
	return time.UnixMilli(int64(ms)).Format("1/2/2006, 3:04:05 PM")
}

// isoString is Date#toISOString().
func isoString(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// jsFields is String#split(/\s+/).filter(Boolean).
func jsFields(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' })
}

// wrapText is a greedy word-wrap to width, hard-breaking any single token too long to fit.
func wrapText(text string, width int) []string {
	width = max(8, width)
	var out []string
	line := ""
	flush := func() {
		if line != "" {
			out = append(out, line)
			line = ""
		}
	}
	for _, word := range jsFields(text) {
		for u16len(word) > width {
			flush()
			out = append(out, u16slice(word, 0, width))
			word = u16slice(word, width, u16len(word))
		}
		switch {
		case line == "":
			line = word
		case u16len(line)+1+u16len(word) <= width:
			line += " " + word
		default:
			flush()
			line = word
		}
	}
	flush()
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

// encodeURIComponent escapes everything but A–Z a–z 0–9 - _ . ! ~ * ' ( ).
func encodeURIComponent(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
