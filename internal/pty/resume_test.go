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
