package pract

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/github"
)

var diffPR = regexp.MustCompile(`(?i)github\.com/([^/]+)/([^/]+)/pull/(\d+)`)

// patchFromFiles is the same patch reassembled from `pulls/{n}/files` (which paginates and carries the
// hunks per file). A file GitHub omits a patch for (binary, or individually too large) gets the line the
// client's parser already draws. ok false on any failure.
func patchFromFiles(ctx context.Context, url, token string) (string, bool) {
	m := diffPR.FindStringSubmatch(url)
	if m == nil {
		return "", false
	}
	out, err := github.Run(ctx, github.Opts{Token: token, Timeout: 120 * time.Second, MaxOut: 64 << 20},
		"api", "--paginate", "repos/"+m[1]+"/"+m[2]+"/pulls/"+m[3]+"/files?per_page=100")
	if err != nil {
		return "", false
	}
	var files []struct {
		Filename         string  `json:"filename"`
		PreviousFilename *string `json:"previous_filename"`
		Status           string  `json:"status"`
		Patch            *string `json:"patch"`
	}
	if json.Unmarshal([]byte(out), &files) != nil {
		return "", false
	}
	parts := make([]string, len(files))
	for i, f := range files {
		from := f.Filename
		if f.PreviousFilename != nil {
			from = *f.PreviousFilename
		}
		head := "diff --git a/" + from + " b/" + f.Filename
		if f.Patch == nil || *f.Patch == "" {
			parts[i] = head + "\nBinary files a/" + from + " and b/" + f.Filename + " differ"
			continue
		}
		a, b := "a/"+from, "b/"+f.Filename
		if f.Status == "added" {
			a = "/dev/null"
		}
		if f.Status == "removed" {
			b = "/dev/null"
		}
		parts[i] = head + "\n--- " + a + "\n+++ " + b + "\n" + *f.Patch
	}
	return strings.Join(parts, "\n"), true
}
