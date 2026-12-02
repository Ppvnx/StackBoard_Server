package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Ppvnx/StackBoard_Server/internal/pty"
)

// loopback puts an `ssh` on PATH that runs the remote command HERE, with $HOME the fake remote's —
// so a test sees exactly what landed "on the host". `ssh -G` answers a fixed hostname.
func loopback(t *testing.T) (remoteHome, logFile string) {
	t.Helper()
	dir := t.TempDir()
	remoteHome, logFile = t.TempDir(), filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
echo "ssh $*" >> "` + logFile + `"
cmd=""; for a; do cmd=$a; done
case "$1" in -G) echo "hostname real.example"; exit 0;; esac
HOME="` + remoteHome + `" SHELL=/bin/sh exec /bin/sh -c "$cmd"
`
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", t.TempDir())
	return remoteHome, logFile
}

func bundle() fstest.MapFS {
	return fstest.MapFS{
		"hooks/statusline-command.sh":                   {Data: []byte("echo hi\n"), Mode: 0o755},
		"hooks/sub/settings.json":                       {Data: []byte("{}\n")},
		PrActionsFile:                                   {Data: []byte("export const x = 1;\n")},
		McpServerFile:                                   {Data: []byte("// server\n")},
		"unrelated/never-shipped.txt":                   {Data: []byte("no")},
		"mcp-servers/agent-state/server.mjs":            {Data: []byte("local only")},
		"hooks/langfuse/langfuse_hook.py":               {Data: []byte("print(1)\n")},
		"mcp-servers/agent-state/node_modules/x/x.json": {Data: []byte("{}")},
	}
}

func TestSyncShipsTheBundleOnceByHash(t *testing.T) {
	home, log := loopback(t)
	d := Deps{Bundle: bundle()}
	p, err := d.Sync("box-sync")
	if err != nil {
		t.Fatal(err)
	}
	rt := filepath.Join(home, ".stackboard", "agent-runtime")
	if p.RuntimeDir != rt || p.HooksDir != rt+"/hooks" || p.McpServerPath != rt+"/"+McpServerFile {
		t.Fatalf("paths %+v", p)
	}
	for _, rel := range []string{"hooks/statusline-command.sh", "hooks/sub/settings.json", "hooks/langfuse/langfuse_hook.py", PrActionsFile, McpServerFile} {
		if _, err := os.Stat(filepath.Join(rt, rel)); err != nil {
			t.Fatalf("%s did not land: %v", rel, err)
		}
	}
	for _, rel := range []string{"unrelated/never-shipped.txt", "mcp-servers/agent-state/server.mjs"} {
		if _, err := os.Stat(filepath.Join(rt, rel)); err == nil {
			t.Fatalf("%s shipped", rel)
		}
	}
	if st, _ := os.Stat(filepath.Join(rt, "hooks/statusline-command.sh")); st.Mode().Perm()&0o100 == 0 {
		t.Fatal("an executable hook lost its mode")
	}
	files, _ := bundleFiles(bundle())
	if b, _ := os.ReadFile(filepath.Join(rt, ".bundle-hash")); string(b) != bundleHash(files) || len(b) != 16 {
		t.Fatalf("marker %q", b)
	}
	tars := func() int { b, _ := os.ReadFile(log); return strings.Count(string(b), "-xzf -") }
	if tars() != 1 {
		t.Fatalf("%d transfers", tars())
	}
	if _, err := d.Sync("box-sync"); err != nil || tars() != 1 {
		t.Fatal("this process already pushed the hash")
	}
	mu.Lock()
	delete(synced, "box-sync") // a new host process: the remote marker answers
	mu.Unlock()
	if _, err := d.Sync("box-sync"); err != nil || tars() != 1 {
		t.Fatal("the remote's matching marker should skip the transfer")
	}
	changed := bundle()
	changed[McpServerFile] = &fstest.MapFile{Data: []byte("// server v2\n")}
	if _, err := (Deps{Bundle: changed}).Sync("box-sync"); err != nil || tars() != 2 {
		t.Fatal("a changed bundle must re-ship")
	}
	if b, _ := os.ReadFile(filepath.Join(rt, McpServerFile)); string(b) != "// server v2\n" {
		t.Fatal("stale server")
	}
	if _, err := (Deps{Bundle: fstest.MapFS{"hooks/x": {}}}).Sync("box-other"); err == nil || !strings.Contains(err.Error(), "remote runtime bundle") {
		t.Fatalf("a bundle without its server: %v", err)
	}
}

func TestPushSessionSettings(t *testing.T) {
	home, _ := loopback(t)
	rt := filepath.Join(home, "rt")
	_ = os.MkdirAll(rt, 0o755)
	p, err := PushSessionSettings("box-settings", rt, []byte(`{"hooks":{}}`))
	if err != nil || p != rt+"/session-settings.json" {
		t.Fatal(p, err)
	}
	if b, _ := os.ReadFile(p); string(b) != `{"hooks":{}}` {
		t.Fatalf("%q", b)
	}
}

func TestPushDroppedFiles(t *testing.T) {
	loopback(t)
	cwd := t.TempDir()
	if out, err := exec.Command("git", "-C", cwd, "init", "-q").CombinedOutput(); err != nil {
		t.Skipf("git: %s", out)
	}
	_ = os.MkdirAll(filepath.Join(cwd, dropDir), 0o755)
	_ = os.WriteFile(filepath.Join(cwd, dropDir, "a.txt"), []byte("old"), 0o644)
	paths, err := PushDroppedFiles("box-drop", cwd, []File{{"a.txt", []byte("one")}, {"dir/a.txt", []byte("two")}, {"../x/.env", []byte("e")}, {"", []byte("?")}, {".env", []byte("e2")}})
	if err != nil {
		t.Fatal(err)
	}
	d := cwd + "/" + dropDir + "/"
	want := []string{d + "a-1.txt", d + "a-2.txt", d + ".env", d + "dropped", d + ".env-1"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths %q", paths)
	}
	for p, body := range map[string]string{want[0]: "one", want[1]: "two", want[3]: "?", want[4]: "e2", d + "a.txt": "old"} {
		if b, _ := os.ReadFile(p); string(b) != body {
			t.Fatalf("%s = %q", p, b)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(cwd, ".git", "info", "exclude")); !strings.Contains(string(b), ".stackboard-drops/\n") {
		t.Fatalf("exclude %q", b)
	}
	// A second drop does not add the exclude line twice.
	if _, err := PushDroppedFiles("box-drop", cwd, []File{{"b", nil}}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(cwd, ".git", "info", "exclude")); strings.Count(string(b), ".stackboard-drops/") != 1 {
		t.Fatalf("exclude %q", b)
	}
}

func TestResolveResumeAndTheSeedsRunOnTheRemote(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node on PATH")
	}
	home, _ := loopback(t)
	cwd := "/w/repo.x"
	pool := filepath.Join(home, ".claude", "projects", "-w-repo-x")
	_ = os.MkdirAll(pool, 0o755)
	title := func(id, t string) {
		f, _ := os.OpenFile(filepath.Join(pool, id+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		f.WriteString(`{"type":"custom-title","customTitle":"` + t + `","sessionId":"` + id + `"}` + "\n")
		f.Close()
	}
	if got := ResolveResume("box-resume", cwd, "sb-1"); got != "fresh" {
		t.Fatalf("no holder: %s", got)
	}
	title("aaa", "sb-1")
	if got := ResolveResume("box-resume", cwd, "sb-1"); got != "resume" {
		t.Fatalf("one holder: %s", got)
	}
	title("bbb", "sb-1")
	if got := ResolveResume("box-resume", cwd, "sb-1"); got != "resume" {
		t.Fatalf("two holders: %s", got)
	}
	a, _ := os.ReadFile(filepath.Join(pool, "aaa.jsonl"))
	b, _ := os.ReadFile(filepath.Join(pool, "bbb.jsonl"))
	if strings.Count(string(a)+string(b), "sb-1-cleared-") != 1 {
		t.Fatalf("exactly one duplicate archived:\n%s\n%s", a, b)
	}

	EnsureBypassAccepted("box-seed")
	if s, _ := os.ReadFile(filepath.Join(home, ".claude", "settings.json")); !strings.Contains(string(s), `"skipDangerousModePermissionPrompt": true`) {
		t.Fatalf("bypass %s", s)
	}
	_ = os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"theme":"dark"}`), 0o644)
	EnsureFolderTrust("box-seed", []string{"/w/a", "/w/b"}, false)
	s, _ := os.ReadFile(filepath.Join(home, ".claude.json"))
	for _, want := range []string{`"theme": "dark"`, `"/w/b": {`, `"hasTrustDialogAccepted": true`, `"diffSidebarOpen": false`} {
		if !strings.Contains(string(s), want) {
			t.Fatalf("trust lacks %s: %s", want, s)
		}
	}
}

func TestResolveResumeFailsSafe(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\necho boom >&2\nexit 255\n"), 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", t.TempDir())
	if got := ResolveResume("box-down", "/w", "t"); got != "resume" {
		t.Fatalf("an unreachable host must not read as fresh: %s", got)
	}
}

func TestPrepareRefusesAHostThatIsNotReady(t *testing.T) {
	loopback(t)
	t.Setenv("PATH", filepath.Dir(must(exec.LookPath("ssh")))+":/usr/bin:/bin") // no claude, no gh
	_, err := Deps{Bundle: bundle()}.Prepare("box-notready", "", false)
	if err == nil || !strings.HasPrefix(err.Error(), "remote host box-notready not ready: remote is missing required tool(s): claude") ||
		!strings.HasSuffix(err.Error(), "Fix it in Settings → Repo Registry → Test connection.") {
		t.Fatalf("%v", err)
	}
	rt := Deps{}.Runtime()
	if rt.Prepare == nil || rt.Resume == nil || rt.Trust == nil {
		t.Fatal("a seam left nil")
	}
	var _ *pty.Remote = rt
}

func must(s string, err error) string {
	if err != nil {
		panic(err)
	}
	return s
}

func TestNodeNames(t *testing.T) {
	for in, want := range map[string][2]string{"a.txt": {"a.txt", ".txt"}, ".env": {".env", ""}, "x/y.tar.gz": {"y.tar.gz", ".gz"}, "dir/": {"dir", ""}, "noext": {"noext", ""}} {
		if b := nodeBase(in); b != want[0] || nodeExt(b) != want[1] {
			t.Errorf("%q → %q %q", in, b, nodeExt(b))
		}
	}
}
