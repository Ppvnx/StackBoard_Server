package cli

import (
	"bytes"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
)

func TestParseArgs(t *testing.T) {
	pos, flags := parseArgs([]string{"task", "answer", "7", "--text", "1=a", "--text=2=b", "--json", "--limit", "--all", "-h", "-x", "--url=http://h:1/"})
	if want := []string{"task", "answer", "7", "-x"}; !reflect.DeepEqual(pos, want) {
		t.Errorf("positional = %v", pos)
	}
	want := map[string]any{"text": []string{"1=a", "2=b"}, "json": true, "limit": true, "all": true, "help": true, "url": "http://h:1/"}
	if !reflect.DeepEqual(flags, want) {
		t.Errorf("flags = %#v", flags)
	}
	// Every other flag is last-wins; a value flag takes a value that is not itself a --flag.
	_, flags = parseArgs([]string{"--run", "3", "--run", "4", "--repo", "--worktree"})
	if flags["run"] != "4" || flags["repo"] != true || flags["worktree"] != true {
		t.Errorf("flags = %#v", flags)
	}
	// The base URL: --url, else $STACKBOARD_URL, else localhost:8442 — trailing slashes dropped.
	c := newCLI([]string{"--url", "http://h:1//"}, nil, nil, nil, func(string) string { return "http://env:2" })
	if c.base != "http://h:1" {
		t.Errorf("base = %q", c.base)
	}
	if c = newCLI(nil, nil, nil, nil, func(string) string { return "http://env:2" }); c.base != "http://env:2" {
		t.Errorf("base = %q", c.base)
	}
	if c = newCLI(nil, nil, nil, nil, func(string) string { return "" }); c.base != "http://localhost:8442" || c.basePort() != "8442" {
		t.Errorf("base = %q port %q", c.base, c.basePort())
	}
}

func TestStringifyIsJSONStringify(t *testing.T) {
	v, err := decodeJSON([]byte(`{"b":1,"a":[1.5,-0.25,1e21,100,{},[]],"s":"q\"\\\n\t\u0001 <&> \u2028 é","n":null,"z":{"y":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	// Node: JSON.stringify(JSON.parse(that)) — key order kept, only " \ and C0 controls escaped.
	want := `{"b":1,"a":[1.5,-0.25,1e+21,100,{},[]],"s":"q\"\\\n\t\u0001 <&> ` + "\u2028" + ` é","n":null,"z":{"y":true}}`
	if got := stringify(v, false); got != want {
		t.Errorf("compact\n got %s\nwant %s", got, want)
	}
	o := v.(*Obj)
	o.Set("b", undefined) // a key whose value is undefined is dropped
	o.Set("new", 2.0)     // a new key goes last
	if got := stringify(obj("x", o.Get("z"), "e", []any{}, "o", obj()), true); got != "{\n  \"x\": {\n    \"y\": true\n  },\n  \"e\": [],\n  \"o\": {}\n}" {
		t.Errorf("indented: %s", got)
	}
	if got := stringify(o, false); !strings.HasPrefix(got, `{"a":`) || !strings.HasSuffix(got, `,"new":2}`) {
		t.Errorf("spread semantics: %s", got)
	}
}

func TestJSNumberAndSlice(t *testing.T) {
	for in, want := range map[string]float64{"12": 12, " 7 ": 7, "": 0, "0x10": 16, "1e3": 1000, "Infinity": math.Inf(1)} {
		if got := jsNumber(in); got != want {
			t.Errorf("Number(%q) = %v, want %v", in, got, want)
		}
	}
	if n := jsNumber("abc"); n == n {
		t.Errorf("Number(abc) = %v, want NaN", n)
	}
	if jsNumber(true) != 1 {
		t.Error("Number(true) != 1")
	}
	a := []any{1, 2, 3}
	for n, want := range map[float64]int{2: 2, 0: 0, -1: 2, 9: 3, -9: 0} {
		if got := len(sliceN(a, n)); got != want {
			t.Errorf("slice(0, %v) has %d, want %d", n, got, want)
		}
	}
	if toSecs(1499.0) != 1.0 || toSecs(1500.0) != 2.0 || toSecs(nil) != nil {
		t.Error("toSecs is not Math.round(ms / 1000)")
	}
}

func TestUTF16Widths(t *testing.T) {
	// JS measures UTF-16 code units: an astral emoji is two, … is one.
	if got := truncate("ab😀cd", 4); got != "ab\uFFFD…" { // the split surrogate prints as U+FFFD, as Node writes one
		t.Errorf("truncate = %q", got)
	}
	if got := truncate("héllo", 5); got != "héllo" {
		t.Errorf("truncate = %q", got)
	}
	if got := padEnd("—", 3); got != "—  " {
		t.Errorf("padEnd = %q", got)
	}
	if got := padEnd("😀", 3); got != "😀 " {
		t.Errorf("padEnd = %q", got)
	}
	if got := wrapText("aaaaaaaaaaaa bb", 8); !reflect.DeepEqual(got, []string{"aaaaaaaa", "aaaa bb"}) {
		t.Errorf("wrapText = %q", got)
	}
}

func TestRelTimeAndWindow(t *testing.T) {
	now := float64(time.Now().Unix())
	for d, want := range map[float64]string{5: "5s ago", 125: "2m ago", 3*3600 + 9: "3h ago", 49 * 3600: "2d ago", -50: "0s ago"} {
		if got := relTime(now - d); got != want {
			t.Errorf("relTime(-%v) = %q, want %q", d, got, want)
		}
	}
	if relTime(nil) != "—" || relTime(0.0) != "—" {
		t.Error("an absent time is —")
	}
	for in, want := range map[string]float64{"7d": 604800, "48h": 172800, "2W": 1209600, "3": 259200, " 1 h ": 3600} {
		if got, ok := parseWindow(in); !ok || got != want {
			t.Errorf("parseWindow(%q) = %v %v", in, got, ok)
		}
	}
	if _, ok := parseWindow("soon"); ok {
		t.Error("garbage parsed")
	}
}

func TestLocaleString(t *testing.T) {
	// Node 22, LC_ALL=en_US.UTF-8 TZ=UTC: new Date(1764680645000).toLocaleString()
	if got := localeString(1764680645000); got != "12/2/2025, 1:04:05 PM" {
		t.Errorf("localeString = %q", got)
	}
}

// ── the CLI drives the host over /api/v2 only ─────────────────────────────

// The acceptance grep from conformance/cli-v2 ("the source names no legacy StackBoard route"), on
// this package: the only non-v2 /api/ paths are the three terminal-transport routes, the LAN-cert URL
// printed for a phone (never called), a gateway's own quota endpoint on another host, and the bare
// prefix the `api` verb checks the route its CALLER names against.
func TestSourceNamesNoLegacyRoute(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	var src strings.Builder
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		src.Write(b)
	}
	s := src.String()
	allowed := map[string]bool{"/api/events/stream": true, "/api/runs/": true, "/api/lan-https/cert": true, "/api/governance/virtual-keys/quota": true, "/api/": true}
	v2 := false
	for _, m := range regexp.MustCompile("[\"`](/api/[^\"`\\n]*)[\"`]").FindAllStringSubmatch(s, -1) {
		switch {
		case strings.HasPrefix(m[1], "/api/v2/"):
			v2 = true
		case !allowed[m[1]]:
			t.Errorf("a legacy StackBoard route is called: %s", m[1])
		}
	}
	if !v2 {
		t.Error("no /api/v2 paths found")
	}
	for _, m := range regexp.MustCompile(`"/api/runs/"\+[^"\n]*"(/[^"]*)"`).FindAllStringSubmatch(s, -1) {
		if !map[string]bool{"/buffer": true, "/buffer?format=text": true, "/feedback": true}[m[1]] {
			t.Errorf("a run route beyond the terminal transport: /api/runs/{id}%s", m[1])
		}
	}
}

// ── bounce: the row, the log, a lost terminal ─────────────────────────────

func TestBouncingVerbsAnnounceThemselves(t *testing.T) {
	b, _ := os.ReadFile("cli.go")
	for _, verb := range []string{"restart", "rebuild", "update"} {
		if !strings.Contains(string(b), `c.bouncing("`+verb+`"`) {
			t.Errorf("`stackboard %s` is not announced as a bounce", verb)
		}
	}
}

func TestBounceRowWhileRunning(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("STACKBOARD_PROCESSES", dir)
	t.Setenv("STACKBOARD_LOGS", filepath.Join(dir, "logs"))
	c := newCLI(nil, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, func(string) string { return "" })
	var seen []ledger.Record
	c.bouncing("restart", func() { seen = ledger.Read(dir) })
	if len(seen) != 1 || seen[0].Kind != "bounce" || seen[0].Verb != "restart" || seen[0].PID != os.Getpid() || seen[0].StartedAt == 0 {
		t.Fatalf("rows during the bounce = %+v", seen)
	}
	if _, err := os.Stat(filepath.Join(dir, "bounce-"+itoa(os.Getpid())+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a finished bounce left its row: %v", err)
	}
}

// A bounce that dies leaves its reason on disk: rebuild of a bundle whose `source` names nothing fails
// at the very first check — before the build, before the stop — and the log holds the banner, the
// reason (which only went to stderr) and the trailer written on the way out.
func TestBounceThatDiesLeavesItsReason(t *testing.T) {
	dir := t.TempDir()
	logs := filepath.Join(dir, "logs")
	t.Setenv("STACKBOARD_LOGS", logs)
	t.Setenv("STACKBOARD_DB", filepath.Join(dir, "db.sqlite"))
	t.Setenv("STACKBOARD_PROCESSES", "")
	if err := os.WriteFile(filepath.Join(dir, "bundle.json"), []byte(`{"source":"`+filepath.Join(dir, "nosuch")+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var errw bytes.Buffer
	c := newCLI([]string{"rebuild"}, strings.NewReader(""), &bytes.Buffer{}, &errw, func(string) string { return "" })
	c.rootDir = dir
	if code := c.run(); code != 1 {
		t.Fatalf("rebuild with no checkout exited %d", code)
	}
	ents, _ := os.ReadDir(logs)
	var written []string
	for _, e := range ents {
		if regexp.MustCompile(`^bounce-\d{8}-\d{6}\.log$`).MatchString(e.Name()) {
			written = append(written, e.Name())
		}
	}
	if len(written) != 1 {
		t.Fatalf("bounce logs = %v", written)
	}
	body, _ := os.ReadFile(filepath.Join(logs, written[0]))
	for _, re := range []string{`=== stackboard rebuild .* \(pid \d+\) ===`, `no checkout to rebuild from`, `=== stackboard rebuild exited code=1 `} {
		if !regexp.MustCompile(re).Match(body) {
			t.Errorf("bounce log lacks %s:\n%s", re, body)
		}
	}
	if !strings.Contains(errw.String(), "no checkout to rebuild from") {
		t.Errorf("stderr = %q", errw.String())
	}
	if rows := ledger.Read(filepath.Join(dir, "processes")); len(rows) != 0 {
		t.Errorf("the bounce row outlived the bounce: %+v", rows)
	}
}

// A dead terminal cannot kill a bounce: the child below writes into a pipe whose reader is gone, and
// must still run to the end (its marker file) and exit 0.
func TestBounceSurvivesLosingItsTerminal(t *testing.T) {
	if os.Getenv("SB_BOUNCE_EPIPE_CHILD") != "" {
		c := newCLI(nil, strings.NewReader(""), os.Stdout, os.Stderr, func(string) string { return "" })
		c.bouncing("restart", func() {
			for i := 0; i < 2000; i++ {
				c.log("a line the terminal will never read")
			}
			c.logErr("and one on stderr")
			_ = os.WriteFile(os.Getenv("SB_BOUNCE_EPIPE_CHILD"), []byte("done"), 0o644)
		})
		for _, h := range c.exitHooks { // what run() does on the way out
			h(0)
		}
		os.Exit(0)
	}
	if runtime.GOOS == "windows" {
		t.Skip("no SIGPIPE on Windows")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close() // the terminal is gone before the first write
	cmd := exec.Command(os.Args[0], "-test.run=^TestBounceSurvivesLosingItsTerminal$")
	cmd.Env = append(os.Environ(), "SB_BOUNCE_EPIPE_CHILD="+marker, "STACKBOARD_PROCESSES="+dir, "STACKBOARD_LOGS="+filepath.Join(dir, "logs"))
	cmd.Stdout, cmd.Stderr = w, w
	err = cmd.Run()
	w.Close()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				t.Fatalf("the bounce died of %v", ws.Signal())
			}
		}
		t.Fatalf("the bounce failed: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("the bounce did not run to the end")
	}
	logs, _ := filepath.Glob(filepath.Join(dir, "logs", "bounce-*.log"))
	if len(logs) != 1 {
		t.Fatalf("logs = %v", logs)
	}
	if b, _ := os.ReadFile(logs[0]); !strings.Contains(string(b), "and one on stderr") || !strings.Contains(string(b), "exited code=0") {
		t.Errorf("the log lost what the terminal could not show:\n%.300s", b)
	}
}

// ── lifecycle ─────────────────────────────────────────────────────────────

// Supervisor discovery is scoped to THIS host: a host row on another port (the test harness's own
// supervisor, say) is never taken for ours.
func TestHostRowsAreScopedToThisPort(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("STACKBOARD_PROCESSES", dir)
	row := ledger.RegisterProcessIn(dir, "host", ledger.Host{Port: 9555, Mode: "dev"})
	defer row.Unregister()
	ours := newCLI([]string{"--url", "http://127.0.0.1:9555"}, nil, nil, nil, func(string) string { return "" })
	theirs := newCLI([]string{"--url", "http://127.0.0.1:9556"}, nil, nil, nil, func(string) string { return "" })
	if got := ours.hostRows(); len(got) != 1 || got[0].Mode != "dev" {
		t.Errorf("our rows = %+v", got)
	}
	if got := theirs.hostRows(); len(got) != 0 {
		t.Errorf("another port's host was taken for ours: %+v", got)
	}
	// No listener holds 9555, so the row is a stale candidate — and only a candidate: start re-probes.
	if got := ours.staleSupervisors(); len(got) != 1 {
		t.Errorf("stale = %+v", got)
	}
}

// Staleness must PERSIST before a supervisor is reaped: one mid-recycle holds no listener either. A
// row that takes the port during the window drops out; one that stays portless is returned.
func TestStaleMustPersist(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("STACKBOARD_PROCESSES", dir)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	// Two "supervisors" on our port: a sleeper that never binds, and this test process, which binds the
	// port a second into the window — a recycle landing.
	sleeper := exec.Command("sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Skip("no sleep binary:", err)
	}
	defer sleeper.Process.Kill()
	writeRow := func(name string, pid int) {
		body := `{"kind":"host","pid":` + itoa(pid) + `,"started_at":1,"worker_pid":0,"port":` + itoa(port) + `,"mode":"prod","root":"/x"}`
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeRow("host-1.json", sleeper.Process.Pid)
	writeRow("host-2.json", os.Getpid())
	c := newCLI([]string{"--url", "http://127.0.0.1:" + itoa(port)}, nil, nil, nil, func(string) string { return "" })
	if got := c.staleSupervisors(); len(got) != 2 {
		t.Fatalf("both are stale at the first probe: %+v", got)
	}
	go func() {
		time.Sleep(time.Second)
		if l, err := net.Listen("tcp", "127.0.0.1:"+itoa(port)); err == nil {
			t.Cleanup(func() { l.Close() })
		}
	}()
	got := c.persistentStale(3*time.Second, 500*time.Millisecond)
	if len(got) != 1 || got[0].PID != sleeper.Process.Pid {
		t.Errorf("persistently stale = %+v, want only the sleeper", got)
	}
}

func TestNeedsBuild(t *testing.T) {
	dir := t.TempDir()
	if needsBuild(dir) {
		t.Error("a tree that is not a checkout (an installed bundle) never builds")
	}
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "cmd", "stackboard"), 0o755))
	must(os.MkdirAll(filepath.Join(dir, ".git", "refs", "heads"), 0o755))
	must(os.WriteFile(filepath.Join(dir, "go.mod"), nil, 0o644))
	must(os.WriteFile(filepath.Join(dir, "cmd", "stackboard", "main.go"), nil, 0o644))
	must(os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, ".git", "refs", "heads", "main"), nil, 0o644))
	if !needsBuild(dir) {
		t.Error("a checkout with no binary needs a build")
	}
	old := time.Now().Add(-time.Hour)
	must(os.Chtimes(filepath.Join(dir, ".git", "HEAD"), old, old))
	must(os.Chtimes(filepath.Join(dir, ".git", "refs", "heads", "main"), old, old))
	must(os.WriteFile(builtBinary(dir), nil, 0o755))
	if needsBuild(dir) {
		t.Error("a binary newer than HEAD is current")
	}
	must(os.Chtimes(filepath.Join(dir, ".git", "refs", "heads", "main"), time.Now().Add(time.Hour), time.Now().Add(time.Hour)))
	if !needsBuild(dir) {
		t.Error("a commit since the build (the branch ref moved) needs a rebuild")
	}
}

func TestLogsHelpers(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, age time.Duration, body string) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		_ = os.Chtimes(p, at, at)
	}
	write("prod-20261201-100000.log", 3*time.Hour, "old\n")
	write("build-20261201-110000.log", 2*time.Hour, "built\n")
	write("dev-20261201-120000.log", time.Hour, "a\nb\nc\n")
	write("https-standalone.log", 0, "not a server log\n")
	if got := latestServerLog(dir); filepath.Base(got) != "dev-20261201-120000.log" {
		t.Errorf("latest = %s", got)
	}
	if got := lastLines(filepath.Join(dir, "dev-20261201-120000.log"), 2); got != "b\nc\n" {
		t.Errorf("lastLines = %q", got)
	}
	for i := 0; i < 6; i++ {
		write("bounce-2026120"+itoa(i)+"-000000.log", time.Duration(i)*time.Minute, "")
	}
	rotateLogs(dir, "bounce", 4)
	left, _ := filepath.Glob(filepath.Join(dir, "bounce-*.log"))
	if len(left) != 4 {
		t.Errorf("rotate kept %d", len(left))
	}
}

// `stackboard logs` reads the bundle's REDIRECTED log directory (an installed .app is code-signed and
// never written into), through paths.Logs — never a join of its own.
func TestLogsFollowTheBundlesLogDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("STACKBOARD_LOGS", "")
	bundle := t.TempDir()
	if err := os.WriteFile(filepath.Join(bundle, "bundle.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	logs := filepath.Join(home, ".stackboard", "logs")
	_ = os.MkdirAll(logs, 0o755)
	_ = os.WriteFile(filepath.Join(logs, "prod-20261202-101010.log"), []byte("one\ntwo\nthree\n"), 0o644)
	var out bytes.Buffer
	c := newCLI([]string{"logs", "--no-follow", "--tail", "2"}, nil, &out, &bytes.Buffer{}, func(string) string { return "" })
	c.rootDir = bundle
	if code := c.run(); code != 0 {
		t.Fatalf("logs exited %d", code)
	}
	if want := filepath.Join(logs, "prod-20261202-101010.log") + "\ntwo\nthree\n"; out.String() != want {
		t.Errorf("logs printed %q, want %q", out.String(), want)
	}
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if !strings.HasSuffix(f, "_test.go") && regexp.MustCompile(`Join\(\s*\w+,\s*"logs"`).Match(b) {
			t.Errorf("%s joins its own logs directory — resolve it through paths.Logs", f)
		}
	}
}

// ── the desktop client ────────────────────────────────────────────────────

func TestClientApp(t *testing.T) {
	p := ClientPaths{RepoRoot: "/repo", Home: "/Users/x", LocalAppData: `C:\Users\x\AppData\Local`}
	if got := clientAppCandidates("darwin", p); !reflect.DeepEqual(got, []string{
		"/Applications/StackBoard.app",
		"/Users/x/Applications/StackBoard.app",
		"/repo/dist/StackBoard.app",
		"/repo/flutter_client/build/macos/Build/Products/Release/StackBoard.app",
	}) {
		t.Errorf("darwin = %v", got)
	}
	if got := clientAppCandidates("win32", p); !reflect.DeepEqual(got, []string{
		`C:\Users\x\AppData\Local\StackBoard\StackBoard.exe`,
		`/repo\flutter_client\build\windows\x64\runner\Release\StackBoard.exe`,
	}) {
		t.Errorf("win32 = %v", got)
	}
	if got := clientAppCandidates("linux", p); len(got) != 0 || clientBuildHint("linux") != "" {
		t.Errorf("linux = %v", got)
	}
	if got := clientAppCandidates("darwin", ClientPaths{}); !reflect.DeepEqual(got, []string{"/Applications/StackBoard.app"}) {
		t.Errorf("darwin, no bases = %v", got)
	}
	if got := clientAppCandidates("win32", ClientPaths{}); len(got) != 0 {
		t.Errorf("win32, no bases = %v", got)
	}
	if got := clientLaunchArgv("darwin", "/Applications/StackBoard.app"); !reflect.DeepEqual(got, []string{"open", "-a", "/Applications/StackBoard.app"}) {
		t.Errorf("darwin argv = %v", got)
	}
	if got := clientLaunchArgv("win32", `C:\x\StackBoard.exe`); !reflect.DeepEqual(got, []string{`C:\x\StackBoard.exe`}) {
		t.Errorf("win32 argv = %v", got)
	}
	if !strings.Contains(clientBuildHint("darwin"), "install.sh") || !strings.Contains(clientBuildHint("win32"), "flutter build windows") {
		t.Error("build hints")
	}
}

// ── setup's pure decisions ────────────────────────────────────────────────

func mustJSON(t *testing.T, s string) any {
	t.Helper()
	v, err := decodeJSON([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestAPIKeyFanOut(t *testing.T) {
	providers := items(mustJSON(t, `[
		{"id":"claude-api","env":{"ANTHROPIC_API_KEY":"","ANTHROPIC_BASE_URL":"https://gw.example.invalid/anthropic"}},
		{"id":"gw-openai","env":{"OPENAI_API_KEY":"","OPENAI_BASE_URL":"https://gw.example.invalid/openai"}},
		{"id":"openai","env":{"OPENAI_API_KEY":"","OPENAI_BASE_URL":"https://api.openai.example.invalid"}},
		{"id":"seat","env":{"CLAUDE_CODE_OAUTH_TOKEN":""}}
	]`))
	got := apiKeyFanOut(providers, "k")
	want := []envUpdate{{"claude-api", "ANTHROPIC_API_KEY", "k"}, {"gw-openai", "OPENAI_API_KEY", "k"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("fan-out = %+v", got)
	}
}

func TestHarnessRepoint(t *testing.T) {
	settings := mustJSON(t, `{
		"default_launcher":"opus",
		"launcher_roles":{"interactive_medium":"opus","interactive_hard":"gpt","judge":"api"},
		"launchers":[{"name":"opus","provider":"sub"},{"name":"judge","provider":"codex","judge_only":true},
			{"name":"gpt","provider":"codex"},{"name":"alias","waterfall":["gpt","opus"]},{"name":"api","provider":"anth"}],
		"providers":[{"id":"sub","type":"claude-code"},{"id":"codex","type":"codex"},{"id":"anth","type":"anthropic-api"}]
	}`)
	if launcherHarness(settings, "alias") != "codex" || launcherHarness(settings, "api") != "" {
		t.Error("launcherHarness")
	}
	rp := harnessRepoint(settings, []string{"codex"})
	if rp == nil || rp.from != "claude" || rp.to != "gpt" {
		t.Fatalf("repoint = %+v", rp)
	}
	if got := stringify(rp.patch, false); got != `{"default_launcher":"gpt","launcher_roles":{"interactive_medium":"gpt","interactive_hard":"gpt","judge":"api"}}` {
		t.Errorf("patch = %s", got)
	}
	if harnessRepoint(settings, []string{"claude"}) != nil || harnessRepoint(settings, nil) != nil {
		t.Error("a default whose harness works, or no working harness, is never touched")
	}
	exts := items(mustJSON(t, `[{"id":"codex","enabled":false}]`))
	checks := items(mustJSON(t, `[{"id":"claude","ok":true},{"id":"codex","ok":true},{"id":"pi","ok":false}]`))
	if got := harnessesReady(exts, checks); !reflect.DeepEqual(got, []string{"claude"}) {
		t.Errorf("ready = %v", got)
	}
}

func TestDevVerbsMovedToClient(t *testing.T) {
	for _, verb := range []string{"flutter", "fl", "package", "ios-release"} {
		var errw bytes.Buffer
		c := newCLI([]string{verb, "--release"}, nil, &bytes.Buffer{}, &errw, func(string) string { return "" })
		c.rootDir = t.TempDir() // no client checkout beside it
		if code := c.run(); code != 1 || !strings.Contains(errw.String(), "moved to the client repo") {
			t.Errorf("%s: exit %d, %q", verb, code, errw.String())
		}
	}
	c := newCLI([]string{"flutter", "test", "--name", "x"}, nil, nil, nil, func(string) string { return "" })
	if got := c.rawAfter("flutter"); !reflect.DeepEqual(got, []string{"test", "--name", "x"}) {
		t.Errorf("raw argv = %v", got)
	}
}

// With a client checkout found, the client's verbs run its own CLI — the raw argv, --help included,
// and its exit code; test and install only from inside one.
func TestClientHandOff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a shell-script stand-in for the client's CLI")
	}
	client := t.TempDir()
	_ = os.MkdirAll(filepath.Join(client, "flutter_client"), 0o755)
	_ = os.WriteFile(filepath.Join(client, "flutter_client", "pubspec.yaml"), nil, 0o644)
	tool := clientCLI(client) // a stand-in for it, echoing what it was handed
	_ = os.MkdirAll(filepath.Dir(tool[0]), 0o755)
	_ = os.WriteFile(tool[0], []byte("#!/bin/sh\necho \"$0 $*\"\nexit 3\n"), 0o755)
	t.Chdir(t.TempDir()) // outside any checkout
	run := func(env map[string]string, argv ...string) (string, int) {
		var out bytes.Buffer
		c := newCLI(argv, nil, &out, &bytes.Buffer{}, func(k string) string { return env[k] })
		c.rootDir = t.TempDir()
		code := c.run()
		return out.String(), code
	}
	handed := func(argv ...string) string {
		return tool[0] + " " + strings.Join(append(tool[1:], argv...), " ") + "\n"
	}
	env := map[string]string{"STACKBOARD_CLIENT": client}
	for _, argv := range [][]string{{"show", "--dev"}, {"open"}, {"flutter", "reload"}, {"fl", "analyze", "--help"}, {"package", "--no-notarize"}, {"ios-release"}} {
		if out, code := run(env, argv...); code != 3 || out != handed(argv...) {
			t.Errorf("%v: exit %d, %q", argv, code, out)
		}
	}
	if out, code := run(env, "test"); code != 1 || strings.Contains(out, tool[0]) {
		t.Errorf("test outside a client checkout went to it: exit %d, %q", code, out)
	}
	if err := exec.Command("git", "init", "-q", client).Run(); err != nil {
		t.Skip("no git:", err)
	}
	t.Chdir(client)
	real, _ := filepath.EvalSymlinks(client) // git names the checkout by its real path
	if out, code := run(nil, "test", "x_test.dart"); code != 3 || out != clientCLI(real)[0]+" test x_test.dart\n" {
		t.Errorf("test inside a client checkout: exit %d, %q", code, out)
	}
}

// setup with every answer left blank walks to the end on defaults: identity from `gh`, the harness
// step passing on the one working harness, Jira left off, and ONE settings write carrying it all.
func TestSetupOnDefaults(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a shell-script stand-in for gh")
	}
	bin := t.TempDir()
	gh := "#!/bin/sh\necho '{\"login\":\"example-dev\",\"email\":\"dev@example.com\",\"name\":\"Example Dev\"}'\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	host := newFakeHost(t)
	var out bytes.Buffer
	c := newCLI([]string{"setup", "--url", host.URL}, strings.NewReader(strings.Repeat("\n", 20)), &out, &bytes.Buffer{}, func(string) string { return "" })
	if code := c.run(); code != 0 {
		t.Fatalf("setup exited %d:\n%s", code, out.String())
	}
	for _, want := range []string{
		"0) Preset", "   1) Generic ✓ — no team defaults", "   Generic (unchanged)",
		"Every launcher runs with permissions bypassed",
		"   1) Claude CLI: ✓ 2.1.0", "   2) Codex CLI: ✗ not installed — install the Codex CLI", "   4) Pi CLI: ✗ not checked",
		"Branch prefix dev: ", "  ✗ GitHub CLI: not logged in", "Fix: run gh auth login",
		"  Email DEV@example.com: ", `Heads up: MCP "local tool" still point at another machine's paths`,
		"  – Jira: not configured (optional)", "  – Slack: not configured (optional)", "  ✓ Git: git 2.50",
		"Your first three minutes:",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("setup output lacks %q:\n%s", want, out.String())
		}
	}
	var patches []string
	for _, r := range host.requests() {
		if strings.HasPrefix(r, "PATCH /api/v2/settings ") {
			patches = append(patches, strings.TrimPrefix(r, "PATCH /api/v2/settings "))
		}
	}
	want := `{"parent_dir":"/tmp","branch_prefix":"dev","jira":{"email":"DEV@example.com","enabled":false,"sync_interval_min":5,"host":"","api_token":"","project_key":""}}`
	if len(patches) != 1 || patches[0] != want {
		t.Errorf("settings writes = %v\nwant [%s]", patches, want)
	}
}

// serverUp is StackBoard answering, not "something on the port answered 2xx": a catch-all dev server
// is not a host, so `start` frees the port instead of reporting it already running.
func TestServerUpIsAStackBoard(t *testing.T) {
	for body, want := range map[string]bool{`{"items":[]}`: true, `<!doctype html><title>dev</title>`: false, `{}`: false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
		c := newCLI([]string{"--url", srv.URL}, nil, &bytes.Buffer{}, &bytes.Buffer{}, func(string) string { return "" })
		if got := c.serverUp(); got != want {
			t.Errorf("status answering %q: serverUp = %v, want %v", body, got, want)
		}
		srv.Close()
	}
}

// Start never kills the user's program on its port — it names it.
func TestPortTakenByTheUsersProgram(t *testing.T) {
	t.Setenv("STACKBOARD_PROCESSES", t.TempDir())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	c := newCLI([]string{"--url", "http://127.0.0.1:" + strconv.Itoa(port)}, nil, &bytes.Buffer{}, &bytes.Buffer{}, func(string) string { return "" })
	held := c.waitPortFree(0, 0) // this test binary is the listener: killing it would end the test
	if len(held) != 1 || held[0] != os.Getpid() {
		t.Fatalf("held = %v, want [%d]", held, os.Getpid())
	}
	if msg := portTaken(port, held); !strings.Contains(msg, "port "+strconv.Itoa(port)+" is in use by pid "+strconv.Itoa(os.Getpid())) {
		t.Errorf("message = %q", msg)
	}
}

// Inside BBot Triage's session the CLI reads and proposes; a verb that changes something is refused
// before it reaches the host (the port here is closed: a read gets as far as failing on it).
func TestTriageGuard(t *testing.T) {
	const refused = "proposes, it does not act"
	env := map[string]string{"STACKBOARD_TRIAGE": "1"}
	for _, args := range [][]string{
		{"task", "inject", "7", "hi"}, {"t", "answer", "7", "2"}, {"task", "answer", "7", "--text", "x"},
		{"task", "status", "7", "in_review"}, {"task", "create", "x"}, {"api", "POST", "/api/v2/tasks/7/start"},
		{"notifications", "read", "11"}, {"restart"},
	} {
		if _, se, code := runGo(t, "http://127.0.0.1:1", args, env); code != 1 || !strings.Contains(se, refused) {
			t.Errorf("stackboard %s must be refused in a triage session, got %d %q", strings.Join(args, " "), code, se)
		}
	}
	for _, args := range [][]string{
		{"task", "show", "7"}, {"task", "answer", "7"}, {"api", "get", "/api/v2/priority"}, {"triage", "list"},
		{"triage", "pass", "task:7", "yours"},
	} {
		if _, se, _ := runGo(t, "http://127.0.0.1:1", args, env); strings.Contains(se, refused) {
			t.Errorf("stackboard %s is a read or a proposal — the guard must let it through", strings.Join(args, " "))
		}
	}
	if _, se, _ := runGo(t, "http://127.0.0.1:1", []string{"task", "inject", "7", "hi"}, nil); strings.Contains(se, refused) {
		t.Error("outside a triage session nothing is guarded")
	}
}
