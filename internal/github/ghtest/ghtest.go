// Package ghtest is a fake `gh` for tests: a shell script that records each call's argv (and GH_TOKEN)
// and then runs a test-supplied body. It imports nothing of the host, so any package's tests can use
// it — point github.Bin at the path it returns.
package ghtest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Fake writes the fake gh into a temp dir and returns its path and its call log. script is a sh body;
// "$@" is the argv and $GH_TOKEN the token.
func Fake(t *testing.T, script string) (bin, logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "calls.log")
	bin = filepath.Join(dir, "gh")
	body := "#!/bin/sh\n" +
		"{ printf '%s' \"GH_TOKEN=${GH_TOKEN:-}\"; for a in \"$@\"; do printf '\\037%s' \"$a\"; done; printf '\\036'; } >> " + quote(logPath) + "\n" +
		script + "\n"
	if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, logPath
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Calls reads the log: one []string per call, "GH_TOKEN=<tok>" first, then the argv.
func Calls(t *testing.T, logPath string) [][]string {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for _, rec := range strings.Split(string(b), "\x1e") {
		if rec != "" {
			out = append(out, strings.Split(rec, "\x1f"))
		}
	}
	return out
}
