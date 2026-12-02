package tasks

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// The JavaScript coercions are the v2 kit's (internal/api).
var (
	jsSpace  = api.JSSpace
	jsTrim   = api.JSTrim
	jsNumber = api.JSNumber
	jsInt    = api.JSInt
)

var slugJunk = regexp.MustCompile(`[^a-z0-9]+`)

// Slugify is lib/git.ts slugify: lower-case, runs of anything else → "-", no leading/trailing "-".
func Slugify(s string) string {
	return strings.Trim(slugJunk.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

// SessionTitleFor is sessionTitleFor: the auto-rename target for a fresh session.
func SessionTitleFor(t *Task) string { return Slugify(t.JiraKey + " " + t.Title) }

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

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// JSTrim is String.prototype.trim (zod's .trim()), for the sibling packages' handlers.
func JSTrim(s string) string { return api.JSTrim(s) }
