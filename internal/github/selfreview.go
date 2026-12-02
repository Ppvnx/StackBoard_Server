package github

import (
	"math"
	"regexp"
	"strings"
	"time"
)

// Self-LGTM detection (lib/self_review.ts): the Auto Start CI-failure rule skips a PR the user has
// already signed off on themselves, until a later commit invalidates the sign-off.

// Author is a GraphQL actor as the snapshot stores it. Typename is nil when it was not fetched.
type Author struct {
	Login    string  `json:"login"`
	Typename *string `json:"__typename,omitempty"`
}

// Review is one PR review (reviews_json's element shape, key order included).
type Review struct {
	Author      *Author `json:"author"`
	State       *string `json:"state"`
	Body        *string `json:"body"`
	SubmittedAt *string `json:"submittedAt"`
}

// Comment is one PR-level comment (comments_json's element shape).
type Comment struct {
	Author    *Author `json:"author"`
	Body      *string `json:"body"`
	CreatedAt *string `json:"createdAt"`
}

// SelfReviewable is what the self-review test reads off a PR.
type SelfReviewable struct {
	Reviews      []Review
	Comments     []Comment
	LastCommitAt *string
}

// SelfReviewRegex is buildSelfReviewRegex: the configured words, escaped, as a case-insensitive
// whole-word alternation; nil when there are none.
func SelfReviewRegex(words []string) *regexp.Regexp {
	var esc []string
	for _, w := range words {
		if w = strings.TrimSpace(w); w != "" {
			esc = append(esc, regexp.QuoteMeta(w))
		}
	}
	if len(esc) == 0 {
		return nil
	}
	return regexp.MustCompile(`(?i)\b(?:` + strings.Join(esc, "|") + `)\b`)
}

// jsDateParse is Date.parse for the ISO stamps GitHub sends; ok false where JS answers NaN.
func jsDateParse(s string) (float64, bool) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return float64(t.UnixMilli()), true
	}
	return 0, false
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// IsSelfReviewed: login has self-LGTM'd the PR and no later commit has landed since.
func IsSelfReviewed(pr SelfReviewable, login string, re *regexp.Regexp) bool {
	_, ok := SelfReviewedAt(pr, login, re)
	return ok
}

// SelfReviewedAt is WHEN login last self-LGTM'd the PR (epoch ms; an unparseable stamp counts as 0),
// ok false when there is no standing self-review. An APPROVED review, or a review/comment body matching
// a configured word, is a signal; a commit after the latest signal invalidates it.
func SelfReviewedAt(pr SelfReviewable, login string, re *regexp.Regexp) (float64, bool) {
	if login == "" {
		return 0, false
	}
	last := math.Inf(-1)
	stamp := func(s *string) float64 {
		if s != nil {
			if t, ok := jsDateParse(*s); ok {
				return t
			}
		}
		return 0
	}
	for _, r := range pr.Reviews {
		if r.Author == nil || r.Author.Login != login {
			continue
		}
		word := re != nil && deref(r.Body) != "" && re.MatchString(*r.Body)
		if strings.ToUpper(deref(r.State)) == "APPROVED" || word {
			last = math.Max(last, stamp(r.SubmittedAt))
		}
	}
	for _, c := range pr.Comments {
		if c.Author == nil || c.Author.Login != login {
			continue
		}
		if re != nil && deref(c.Body) != "" && re.MatchString(*c.Body) {
			last = math.Max(last, stamp(c.CreatedAt))
		}
	}
	if math.IsInf(last, -1) {
		return 0, false
	}
	if pr.LastCommitAt != nil && *pr.LastCommitAt != "" {
		if t, ok := jsDateParse(*pr.LastCommitAt); ok && last > 0 && t > last {
			return 0, false
		}
	}
	return last, true
}
