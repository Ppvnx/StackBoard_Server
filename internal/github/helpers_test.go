package github

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeGH installs a fake `gh` that appends its argv (one line, \x1f-separated) and GH_TOKEN to a log,
// then runs script (a sh body; "$*" is its argv) — and points Bin at it for the test.
func fakeGH(t *testing.T, script string) (logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "calls.log")
	bin := filepath.Join(dir, "gh")
	body := "#!/bin/sh\n" +
		"{ printf '%s' \"GH_TOKEN=${GH_TOKEN:-}\"; for a in \"$@\"; do printf '\\037%s' \"$a\"; done; printf '\\n'; } >> " + shq(logPath) + "\n" +
		script + "\n"
	if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	old := Bin
	Bin = bin
	t.Cleanup(func() { Bin = old })
	return logPath
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// calls reads the fake's log: each call's argv, with "GH_TOKEN=<tok>" first.
func calls(t *testing.T, logPath string) [][]string {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if l != "" {
			out = append(out, strings.Split(l, "\x1f"))
		}
	}
	return out
}
