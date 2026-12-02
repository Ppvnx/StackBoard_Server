package remote

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Ppvnx/StackBoard_Server/internal/hooks"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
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
		"unrelated/never-shipped.txt":                   {Data: []byte("no")},
		"mcp-servers/agent-state/server.mjs":            {Data: []byte("local only")},
		"hooks/langfuse/langfuse_hook.py":               {Data: []byte("print(1)\n")},
		"mcp-servers/agent-state/node_modules/x/x.json": {Data: []byte("{}")},
	}
}

// fakeBinary is a stand-in stackboard binary, named for the platform it was asked for.
func fakeBinary(t *testing.T) func(goos, goarch string) (string, error) {
	dir := t.TempDir()
	return func(goos, goarch string) (string, error) {
		p := filepath.Join(dir, goos+"-"+goarch)
		return p, os.WriteFile(p, []byte("#!/bin/sh\necho "+goos+"-"+goarch+"\n"), 0o755)
	}
}

func TestSyncShipsTheBundleOnceByHash(t *testing.T) {
	home, log := loopback(t)
	d := Deps{Bundle: bundle(), Binary: fakeBinary(t)}
	p, err := d.Sync("box-sync")
	if err != nil {
		t.Fatal(err)
	}
	rt := filepath.Join(home, ".stackboard", "agent-runtime")
	if p.RuntimeDir != rt || p.HooksDir != rt+"/hooks" || p.Bin != rt+"/"+BinFile {
		t.Fatalf("paths %+v", p)
	}
	// The binary is built for the REMOTE's platform (uname there: this machine, through the loopback).
	if out, err := exec.Command(p.Bin).Output(); err != nil || strings.TrimSpace(string(out)) != runtime.GOOS+"-"+runtime.GOARCH {
		t.Fatalf("shipped binary: %q %v", out, err)
	}
	for _, rel := range []string{"hooks/statusline-command.sh", "hooks/sub/settings.json", "hooks/langfuse/langfuse_hook.py"} {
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
	files, _ := d.files(runtime.GOOS, runtime.GOARCH)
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
	changed["hooks/sub/settings.json"] = &fstest.MapFile{Data: []byte("{\"v\":2}\n")}
	if _, err := (Deps{Bundle: changed, Binary: d.Binary}).Sync("box-sync"); err != nil || tars() != 2 {
		t.Fatal("a changed bundle must re-ship")
	}
	if b, _ := os.ReadFile(filepath.Join(rt, "hooks/sub/settings.json")); string(b) != "{\"v\":2}\n" {
		t.Fatal("stale hooks")
	}
	if _, err := (Deps{Bundle: fstest.MapFS{"lib/x": {}}, Binary: d.Binary}).Sync("box-other"); err == nil || !strings.Contains(err.Error(), "remote runtime bundle") {
		t.Fatalf("a bundle without hooks/: %v", err)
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

// TestMain lets this test binary stand in for a remote's stackboard: Sync ships it, seed runs it there.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "remote-seed" {
		os.Exit(Seed(os.Args[2:], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

func TestResolveResumeAndTheSeedsRunOnTheRemote(t *testing.T) {
	home, _ := loopback(t)
	self := func(string, string) (string, error) { return os.Executable() }
	if _, err := (Deps{Bundle: bundle(), Binary: self}).Sync("box-resume"); err != nil {
		t.Fatal(err)
	}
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

	EnsureBypassAccepted("box-resume")
	if s, _ := os.ReadFile(filepath.Join(home, ".claude", "settings.json")); string(s) != "{\n  \"skipDangerousModePermissionPrompt\": true\n}" {
		t.Fatalf("bypass %s", s)
	}
	// A fresh host has no ~/.claude.json: trust creates it.
	EnsureFolderTrust("box-resume", []string{"/w/a"}, true)
	if s, _ := os.ReadFile(filepath.Join(home, ".claude.json")); !strings.Contains(string(s), `"/w/a": {`) || strings.Contains(string(s), "diffSidebarOpen") {
		t.Fatalf("trust on a fresh host: %s", s)
	}
	_ = os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"theme":"dark"}`), 0o644)
	EnsureFolderTrust("box-resume", []string{"/w/a", "/w/b"}, false)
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

func TestGoPlatform(t *testing.T) {
	for in, want := range map[[2]string][2]string{{"Linux", "x86_64"}: {"linux", "amd64"}, {"Linux", "aarch64"}: {"linux", "arm64"},
		{"Darwin", "arm64"}: {"darwin", "arm64"}, {"Linux", "armv7l"}: {"linux", "arm"}, {"FreeBSD", "amd64"}: {"freebsd", "amd64"}} {
		if goos, goarch := GoPlatform(in[0], in[1]); goos != want[0] || goarch != want[1] {
			t.Errorf("%v → %s/%s", in, goos, goarch)
		}
	}
}

func TestNodeNames(t *testing.T) {
	for in, want := range map[string][2]string{"a.txt": {"a.txt", ".txt"}, ".env": {".env", ""}, "x/y.tar.gz": {"y.tar.gz", ".gz"}, "dir/": {"dir", ""}, "noext": {"noext", ""}} {
		if b := nodeBase(in); b != want[0] || nodeExt(b) != want[1] {
			t.Errorf("%q → %q %q", in, b, nodeExt(b))
		}
	}
}

// The default bundle is the embedded runtime plus the real binary, and it RUNS where it lands: the
// transport fails closed on a PR write with the host down, and the MCP server answers.
func TestTheEmbeddedRuntimeShipsAndRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "stackboard")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/stackboard").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v %s", err, out)
	}
	home, _ := loopback(t)
	p, err := Deps{Binary: func(string, string) (string, error) { return bin, nil }}.Sync("box-embedded")
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"hooks/statusline-command.sh", "hooks/pi-extension.mjs", "hooks/settings.json", BinFile} {
		if _, err := os.Stat(filepath.Join(p.RuntimeDir, rel)); err != nil {
			t.Fatalf("%s did not land: %v", rel, err)
		}
	}
	if st, _ := os.Stat(filepath.Join(p.HooksDir, "statusline-command.sh")); st.Mode().Perm()&0o100 == 0 {
		t.Fatal("the statusline lost its mode")
	}
	if !strings.HasPrefix(p.RuntimeDir, home) {
		t.Fatalf("runtime %s is not on the remote", p.RuntimeDir)
	}
	hook := exec.Command(p.Bin, "hook", "post", "http://127.0.0.1:1/api/agent-hooks/PreToolUse?run=1")
	hook.Stdin = strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"gh pr create --fill"}}`)
	out, err := hook.Output()
	if err != nil || !strings.Contains(string(out), `"permissionDecision":"deny"`) {
		t.Fatalf("a PR write with the host down must be denied: %v %s", err, out)
	}
	if got := ResolveResume("box-embedded", "/w", "sb-1"); got != "fresh" {
		t.Fatalf("the shipped binary's remote-seed resume: %s", got)
	}
	mcp := exec.Command(p.Bin, "mcp", "agent-state")
	in, _ := mcp.StdinPipe()
	stdout, _ := mcp.StdoutPipe()
	if err := mcp.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = mcp.Wait() }()
	_, _ = io.WriteString(in, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`+"\n"+
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n"+`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n")
	sc := bufio.NewScanner(stdout)
	sc.Buffer(nil, 1<<22)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), `{"jsonrpc":"2.0","id":1,`) {
			if !strings.Contains(sc.Text(), `"mark_in_review"`) {
				t.Fatalf("tools/list: %s", sc.Text())
			}
			return
		}
	}
	t.Fatal("the MCP server never answered tools/list")
}

// The --settings file the hooks writer resolves for this host, re-pointed at the remote runtime: every
// exec-form `hook …` runs the remote's binary, every curl hook is untouched.
func TestRemoteSettingsRepointsTheTransport(t *testing.T) {
	dir := t.TempDir()
	st, err := settings.Open(filepath.Join(dir, "settings.json"), settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, goos := range []string{"darwin", "windows"} {
		w := &hooks.Writer{Dir: filepath.Join(dir, goos), Exe: "/local/bin/stackboard", HooksDir: "/local/hooks", GOOS: goos}
		local, err := os.ReadFile(w.Session(st.Get(), nil, true))
		if err != nil {
			t.Fatal(err)
		}
		out := string(remoteSettings(local, "/r/agent-runtime/bin/stackboard"))
		if strings.Contains(out, "/local/") {
			t.Fatalf("%s: a local path reached the remote:\n%s", goos, out)
		}
		flat := strings.Join(strings.Fields(out), "")
		if !strings.Contains(flat, `"command":"/r/agent-runtime/bin/stackboard","args":["hook","post","$HOOK_BASE_URL/api/agent-hooks/PreToolUse?run=$STACKBOARD_RUN_ID"]`) {
			t.Fatalf("%s: PreToolUse not re-pointed:\n%s", goos, out)
		}
		if goos == "darwin" && strings.Count(out, "cat | curl") != strings.Count(string(local), "cat | curl") {
			t.Fatal("a curl hook was touched")
		}
		if goos == "windows" && !strings.Contains(flat, `"statusLine":{"type":"command","command":"/r/agent-runtime/bin/stackboard","args":["hook","statusline"]}`) {
			t.Fatalf("the exec-form statusline runs the remote binary:\n%s", out)
		}
	}
	if got := remoteSettings([]byte("not json"), "/r/bin/stackboard"); string(got) != "not json" {
		t.Fatal("unparseable content is pushed as is")
	}
}
