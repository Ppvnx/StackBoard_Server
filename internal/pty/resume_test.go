package pty

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResolveLocalResume(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cwd := "/work/sb.task"
	if ResolveLocalResume(cwd, "t") != "fresh" {
		t.Fatal("no pool: fresh")
	}
	pool := PoolDirForCwd(cwd)
	if !strings.HasSuffix(pool, "/.claude/projects/-work-sb-task") {
		t.Fatalf("pool %s", pool)
	}
	_ = os.MkdirAll(pool, 0o755)
	write := func(name, body string, age time.Duration) string {
		p := filepath.Join(pool, name+".jsonl")
		_ = os.WriteFile(p, []byte(body), 0o600)
		at := time.Now().Add(-age)
		_ = os.Chtimes(p, at, at)
		return p
	}
	write("u-1", `{"type":"user"}`+"\n", 0)
	if ResolveLocalResume(cwd, "u-1") != "resume" || ResolveLocalResume(cwd, "sb-1") != "fresh" {
		t.Fatal("a uuid resolves by file; an unheld title is fresh")
	}
	old := write("u-old", `{"type":"custom-title","customTitle":"sb-1"}`+"\n", time.Hour)
	if ResolveLocalResume(cwd, "sb-1") != "resume" {
		t.Fatal("one holder resumes")
	}
	// A re-title moves the holder: the LAST custom-title row wins.
	newer := write("u-new", `{"type":"custom-title","customTitle":"other"}`+"\n"+`{"type":"custom-title","customTitle":"sb-1"}`+"\n", 0)
	if ResolveLocalResume(cwd, "sb-1") != "resume" {
		t.Fatal("duplicates heal to a resume")
	}
	if got, _ := CurrentTitleOf(newer); got != "sb-1" {
		t.Fatalf("the newest keeps the title, got %q", got)
	}
	if got, _ := CurrentTitleOf(old); !strings.HasPrefix(got, "sb-1-cleared-") || len(got) != len("sb-1-cleared-20261202:010203") {
		t.Fatalf("the older is archived, got %q", got)
	}
	if ResolveLocalResume(cwd, "sb-1") != "resume" {
		t.Fatal("healed: one holder")
	}
	// A newer stub with no reply (a failed resume's fresh start) never takes the title from a conversation.
	talk := write("u-talk", `{"type":"custom-title","customTitle":"sb-2"}`+"\n"+`{"type":"assistant"}`+"\n", time.Hour)
	stub := write("u-stub", `{"type":"custom-title","customTitle":"sb-2"}`+"\n", 0)
	if ResolveLocalResume(cwd, "sb-2") != "resume" {
		t.Fatal("duplicates heal to a resume")
	}
	if got, _ := CurrentTitleOf(talk); got != "sb-2" {
		t.Fatalf("the conversation keeps the title, got %q", got)
	}
	if got, _ := CurrentTitleOf(stub); !strings.HasPrefix(got, "sb-2-cleared-") {
		t.Fatalf("the stub is archived, got %q", got)
	}
}

// Every name in a pool ends up held once, whatever made the duplicates, and archiving never mints one.
func TestSweepTitles(t *testing.T) {
	dir := t.TempDir()
	write := func(uuid, title string, age time.Duration, talked bool) string {
		p := filepath.Join(dir, uuid+".jsonl")
		body := `{"type":"custom-title","customTitle":"` + title + `"}` + "\n"
		if talked {
			body += `{"type":"assistant"}` + "\n"
		}
		_ = os.WriteFile(p, []byte(body), 0o600)
		at := time.Now().Add(-age)
		_ = os.Chtimes(p, at, at)
		return p
	}
	newest := write("a", "crossmorph", time.Hour, true)
	olds := []string{write("b", "CrossMorph", 9*24*time.Hour, true), write("c", "CrossMorph", 9*24*time.Hour, true),
		write("d", "CrossMorph", 0, false)} // a newer stub never beats a conversation
	arch := []string{write("e", "x-cleared-20261202:130420", 0, true), write("f", "x-cleared-20261202:130420", time.Hour, true)}
	out, kept := SweepTitles(dir, "", "")
	if kept != "" || len(out) != 4 {
		t.Fatalf("archived %+v kept %q", out, kept)
	}
	seen := map[string]bool{}
	for _, p := range append(append(olds, arch...), newest) {
		cur, _ := CurrentTitleOf(p)
		if seen[strings.ToLower(cur)] {
			t.Errorf("%s still shares %q", filepath.Base(p), cur)
		}
		seen[strings.ToLower(cur)] = true
	}
	if cur, _ := CurrentTitleOf(newest); cur != "crossmorph" {
		t.Errorf("the newest conversation keeps the name: %q", cur)
	}
	if cur, _ := CurrentTitleOf(arch[0]); cur != "x-cleared-20261202:130420" {
		t.Errorf("the newer archived copy keeps its name: %q", cur)
	}
	if cur, _ := CurrentTitleOf(arch[1]); cur != "x-cleared-20261202:130420-2" {
		t.Errorf("an archived duplicate gains a suffix: %q", cur)
	}
	// keep wins its title even from a newer holder, and before it holds it at all.
	if _, kept := SweepTitles(dir, "Crossmorph", "new-session"); kept != "Crossmorph" {
		t.Fatalf("kept %q", kept)
	}
	if cur, _ := CurrentTitleOf(newest); !strings.HasPrefix(cur, "crossmorph-cleared-") {
		t.Errorf("keep took the name: %q", cur)
	}
}

// Claude's reported pool dir wins over a guess that misses it, and survives a host bounce.
func TestLearnPoolDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := "/work/drifted"
	real := filepath.Join(home, ".claude", "projects", "claude-named-it-this")
	_ = os.MkdirAll(real, 0o755)
	_ = os.WriteFile(filepath.Join(real, "u-1.jsonl"), []byte(`{"type":"custom-title","customTitle":"sb-9"}`+"\n"), 0o600)
	if ResolveLocalResume(cwd, "sb-9") != "fresh" {
		t.Fatal("the guess alone misses Claude's dir")
	}
	LearnPoolDir(cwd, real)
	if PoolDirForCwd(cwd) != real || ResolveLocalResume(cwd, "sb-9") != "resume" {
		t.Fatalf("resume follows Claude: pool %s", PoolDirForCwd(cwd))
	}
	learned.file = "" // a host bounce: re-read from disk
	if PoolDirForCwd(cwd) != real {
		t.Fatal("the learned dir is kept across a bounce")
	}
	LearnPoolDir(cwd, guessPoolDir(cwd)) // the guess agrees again: nothing to keep
	learned.file = ""
	if PoolDirForCwd(cwd) != guessPoolDir(cwd) || len(learned.m) != 0 {
		t.Fatalf("an agreeing report drops the entry: %v", learned.m)
	}
}

func TestBackgroundHolders(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cwd := "/work/sb.task"
	pool := PoolDirForCwd(cwd)
	_ = os.MkdirAll(pool, 0o755)
	_ = os.WriteFile(filepath.Join(pool, "s-bg.jsonl"), []byte(`{"type":"custom-title","customTitle":"skycraft-1"}`+"\n"), 0o600)
	// `claude agents --json` as it read on 12-19: the held one, an exited one (no pid), an interactive
	// pane, and a same-named job in another project.
	agents := []byte(`[
		{"id":"62cc9577","pid":34558,"kind":"background","sessionId":"s-bg","name":"skycraft-1","state":"done"},
		{"id":"4c0a59c8","kind":"background","sessionId":"s-bg","name":"skycraft-1","state":"blocked"},
		{"pid":29028,"kind":"interactive","sessionId":"s-bg","name":"skycraft-1"},
		{"id":"b715bc9e","pid":1,"kind":"background","sessionId":"s-elsewhere","name":"skycraft-1"}]`)
	for _, title := range []string{"skycraft-1", "SkyCraft-1", "s-bg"} {
		if got := backgroundHolders(agents, cwd, title); len(got) != 1 || got[0].ID != "62cc9577" || got[0].Pid != 34558 {
			t.Fatalf("%s: %+v", title, got)
		}
	}
	if got := backgroundHolders(agents, cwd, "other"); len(got) != 0 {
		t.Fatalf("other title: %+v", got)
	}
	if got := backgroundHolders([]byte("not json"), cwd, "skycraft-1"); len(got) != 0 {
		t.Fatalf("bad json: %+v", got)
	}
}
