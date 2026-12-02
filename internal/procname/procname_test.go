package procname

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ino is a file's identity (dev + inode), comparable with ==.
func ino(t *testing.T, p string) os.FileInfo {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi
}

// The rules test/process-name.test.mjs pins on lib/process_name.mjs.
func TestNamedExec(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	real := filepath.Join(dir, "realbin")
	write := func(p string, b []byte) { _ = os.Remove(p); _ = os.WriteFile(p, b, 0o755) }
	write(real, []byte{0xcf, 0xfa, 0xed, 0xfe, 1})

	if SessionLinkDir(bin, "claude") != filepath.Join(bin, "claude") || SessionLinkDir(bin, "/opt/tools/agy") != filepath.Join(bin, "agy") ||
		SessionLinkDir(bin, "we ird/../x") != filepath.Join(bin, "x") {
		t.Fatal("SessionLinkDir")
	}
	other := filepath.Join(dir, "otherbin")
	write(other, []byte{0xcf, 0xfa, 0xed, 0xfe, 2})
	la := NamedExec(real, SessionProcessName, SessionLinkDir(bin, "claude"))
	lb := NamedExec(other, SessionProcessName, SessionLinkDir(bin, "agy"))
	if la == lb || !os.SameFile(ino(t, la), ino(t, real)) {
		t.Fatal("one link per command")
	}

	named := NamedExec(real, "Named Thing", bin)
	if named != filepath.Join(bin, "Named Thing") || !os.SameFile(ino(t, named), ino(t, real)) || NamedExec(real, "Named Thing", bin) != named {
		t.Fatal("hardlink")
	}
	alias := filepath.Join(dir, "alias")
	_ = os.Symlink(real, alias)
	if !os.SameFile(ino(t, NamedExec(alias, "Via Alias", bin)), ino(t, real)) {
		t.Fatal("symlink resolved first")
	}
	NamedExec(real, "Upgraded", bin)
	write(real, []byte{0xcf, 0xfa, 0xed, 0xfe, 2})
	if !os.SameFile(ino(t, NamedExec(real, "Upgraded", bin)), ino(t, real)) {
		t.Fatal("upgrade replaces a stale link")
	}
	ents, _ := os.ReadDir(bin)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "Upgraded.") {
			t.Fatal("temp link left behind")
		}
	}
	script := filepath.Join(dir, "script")
	write(script, []byte("#!/bin/sh\necho hi\n"))
	if NamedExec(script, "Scripted", bin) != script {
		t.Fatal("#! script left alone")
	}
	if NamedExec(filepath.Join(dir, "missing"), "Nope", bin) != filepath.Join(dir, "missing") || NamedExec(real, "Nope", "/dev/null/bin") != real {
		t.Fatal("fallback")
	}
	_ = os.WriteFile(filepath.Join(dir, "plain"), []byte("x"), 0o644)
	if FindOnPath("realbin", "/nope:"+dir) != real || FindOnPath("plain", dir) != "" || FindOnPath("/x/y", "") != "/x/y" || FindOnPath("absent", dir) != "" {
		t.Fatal("FindOnPath")
	}
	if len(HostProcessName) > 31 || len(SessionProcessName) > 31 {
		t.Fatal("names fit 31 chars")
	}
}
