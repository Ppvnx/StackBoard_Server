package extras

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Expectations are lib/extras_install.ts's own answers (node --experimental-strip-types).
func TestNormalizeAndName(t *testing.T) {
	for _, c := range []struct{ in, url, name string }{
		{"greensock/gsap-skills", "https://github.com/greensock/gsap-skills.git", "greensock-gsap-skills"},
		{" anthropics/skills ", "https://github.com/anthropics/skills.git", "anthropics-skills"},
		{"not a repo", "", ""},
		{"https://github.com/a/b.git", "https://github.com/a/b.git", "a-b"},
		{"git@github.com:owner/repo.git", "git@github.com:owner/repo.git", "owner-repo"},
		{"ssh://git@host:22/x/y/", "ssh://git@host:22/x/y/", "x-y"},
		{"file:///tmp/x", "", ""},
		{"-oProxy=x/y", "", ""},
		{"a/b/c", "", ""},
		{"https://ex.invalid/a b", "", ""},
		{"git://h/only", "git://h/only", "h-only"},
		{"https://h/ü/ñ.git", "https://h/ü/ñ.git", "---"},
	} {
		u := NormalizeURL(c.in)
		if u != c.url {
			t.Errorf("NormalizeURL(%q) = %q, want %q", c.in, u, c.url)
			continue
		}
		if u != "" && DeriveName(u) != c.name {
			t.Errorf("DeriveName(%q) = %q, want %q", u, DeriveName(u), c.name)
		}
	}
}

func run(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
}

// A real clone, then a fast-forward, with the URL mapped onto a local repo through git's own
// url.<base>.insteadOf — so the test needs no network and HOME is a temp dir.
func TestInstall(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	src := filepath.Join(tmp, "src", "acme", "kit.git")
	gitconfig := filepath.Join(tmp, "gitconfig")
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", gitconfig)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "t")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "t@example.invalid")
	}
	if err := os.WriteFile(gitconfig, []byte("[url \"file://"+filepath.Join(tmp, "src")+"/\"]\n\tinsteadOf = https://github.com/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, ".claude-plugin", "plugin.json"), []byte(`{"name":"Acme Kit"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, src, "git", "init", "-q")
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-q", "-m", "one")

	got, err := Install(context.Background(), "plugins", "acme/kit")
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(home, ".stackboard", "plugins", "acme-kit")
	if *got != (Installed{ID: "acme-kit", Label: "Acme Kit", Source: dest, Kind: "dir"}) {
		t.Fatalf("install = %+v", got)
	}
	b, _ := json.Marshal(got)
	if string(b) != `{"id":"acme-kit","label":"Acme Kit","source":"`+dest+`","kind":"dir","warning":null}` {
		t.Fatalf("wire = %s", b)
	}
	// A second install fast-forwards the clone in place.
	if err := os.Remove(filepath.Join(src, ".claude-plugin", "plugin.json")); err != nil {
		t.Fatal(err)
	}
	run(t, src, "git", "commit", "-q", "-am", "two")
	got, err = Install(context.Background(), "plugins", "acme/kit")
	if err != nil {
		t.Fatal(err)
	}
	if got.Label != "acme-kit" || got.Warn == nil {
		t.Fatalf("after the pull, nothing loadable is left: %+v", got)
	}

	_, err = Install(context.Background(), "skills", "acme/missing")
	if err == nil || !strings.HasPrefix(err.Error(), "git: ") {
		t.Fatalf("a failing clone = %v", err)
	}
	if _, err := Install(context.Background(), "skills", "not a repo"); err == nil || !strings.HasPrefix(err.Error(), "expected a git URL") {
		t.Fatalf("a bad source = %v", err)
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestList(t *testing.T) {
	tmp := t.TempDir()
	home, repoA, repoB := filepath.Join(tmp, "home"), filepath.Join(tmp, "a"), filepath.Join(tmp, "b")
	write(t, filepath.Join(home, ".claude.json"), `{"mcpServers":{"zeta":{},"alpha":{}},"projects":{"`+repoA+`":{"disabledMcpjsonServers":["off"]}}}`)
	write(t, filepath.Join(home, ".claude", "mcp-needs-auth-cache.json"), `{"Gmail":{}}`)
	write(t, filepath.Join(home, ".claude", "settings.json"), `{"enabledPlugins":{"g@m":true,"no@m":false}}`)
	write(t, filepath.Join(home, ".claude", "skills", "pdf", "SKILL.md"), "")
	write(t, filepath.Join(home, ".claude", "skills", "stray.md"), "") // a file, not a skill dir
	write(t, filepath.Join(repoA, ".mcp.json"), `{"mcpServers":{"db":{},"off":{}}}`)
	write(t, filepath.Join(repoA, ".claude", "settings.json"), `{"enabledPlugins":{"x@m":true,"y@m":true,"g@m":true}}`)
	write(t, filepath.Join(repoA, ".claude", "settings.local.json"), `{"enabledPlugins":{"y@m":false,"z@m":1}}`)
	write(t, filepath.Join(repoB, ".claude", "skills", "deploy", "SKILL.md"), "")
	write(t, filepath.Join(repoB, ".mcp.json"), `{"mcpServers":["x"]}`) // Object.keys of an array: its indices

	got := List(home, []Repo{{"a", repoA}, {"b", repoB}, {"gone", filepath.Join(tmp, "nope")}})
	want := Tools{
		MCP:     []Item{{"zeta", "user"}, {"alpha", "user"}, {"db", "a"}, {"0", "b"}, {"Gmail", "claude.ai"}},
		Plugins: []Item{{"g@m", "user"}, {"x@m", "a"}, {"z@m", "a"}},
		Skills:  []Item{{"pdf", "user"}, {"deploy", "b"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	empty, _ := json.Marshal(List(filepath.Join(tmp, "nobody"), nil))
	if string(empty) != `{"mcp":[],"plugins":[],"skills":[]}` {
		t.Fatalf("nothing installed = %s", empty)
	}
}
