package ext

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

type fakeJobs struct {
	mu   sync.Mutex
	runs map[string]func(ctx context.Context, log func(string)) error
	name map[string]string
}

func (f *fakeJobs) Register(key, name, _ string, run func(ctx context.Context, log func(string)) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs[key], f.name[key] = run, name
}
func (f *fakeJobs) Unregister(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.runs, key)
}

func gitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
}

// needsGo skips a test that builds an extension when there is no toolchain (or git) to build it with.
func needsGo(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"go", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("needs " + tool)
		}
	}
}

// goRepo is a git repo holding a Go extension: manifest, a go.mod pointing the SDK at this checkout's
// extension/ module, and main.go.
func goRepo(t *testing.T, manifest, main string) string {
	t.Helper()
	sdk, err := filepath.Abs("../../extension")
	if err != nil {
		t.Fatal(err)
	}
	return gitRepo(t, map[string]string{
		"stackboard-extension.json": manifest,
		"go.mod": "module example.com/x\n\ngo 1.22\n\nrequire github.com/Ppvnx/StackBoard_Server/extension v0.0.0\n\n" +
			"replace github.com/Ppvnx/StackBoard_Server/extension => " + sdk + "\n",
		"main.go": main,
	})
}

// A register that fails installs with its error on the row; one that dies before answering says
// what it printed. The host keeps running either way.
func TestBrokenRegister(t *testing.T) {
	needsGo(t)
	h, _ := newHost(t, "")
	t.Cleanup(h.Close)
	repo := goRepo(t, `{"id":"bad","name":"Bad","runtime":"go"}`, `package main

import (
	"errors"

	"github.com/Ppvnx/StackBoard_Server/extension"
)

func main() { extension.Run(func(*extension.Host) error { return errors.New("boom at register") }) }
`)
	w, err := h.Install(context.Background(), repo)
	if err != nil || w.Error == nil || !strings.Contains(*w.Error, "boom at register") {
		t.Fatalf("install = %+v %v", w, err)
	}
	if h.liveRT("bad") != nil {
		t.Error("a failed register left a process")
	}
	repo = goRepo(t, `{"id":"dies","name":"Dies","runtime":"go"}`, `package main

import (
	"fmt"
	"os"
)

func main() { fmt.Fprintln(os.Stderr, "last words"); os.Exit(7) }
`)
	w, err = h.Install(context.Background(), repo)
	if err != nil || w.Error == nil || !strings.Contains(*w.Error, "last words") {
		t.Fatalf("install = %+v %v", w, err)
	}
}

// The host runs no Node: an extension with a JavaScript main is refused at install (the clone goes)
// and, installed before, at load — its row says why. A manifest with no code at all still installs.
func TestJavaScriptExtensionsAreRefused(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	h, _ := newHost(t, "")
	t.Cleanup(h.Close)
	ctx := context.Background()
	const refusal = "extensions are Go now — see docs/extensions.md"
	js := gitRepo(t, map[string]string{"stackboard-extension.json": `{"id":"js","name":"JS","main":"index.mjs"}`,
		"index.mjs": "export function register() {}"})
	if _, err := h.Install(ctx, js); err == nil || !strings.HasPrefix(err.Error(), refusal) {
		t.Fatalf("install = %v", err)
	}
	if dirs := installedDirs(); len(dirs) != 0 {
		t.Fatalf("the refused clone stayed: %v", dirs)
	}
	if w, err := h.Install(ctx, gitRepo(t, map[string]string{"stackboard-extension.json": `{"id":"bare","name":"Bare"}`})); err != nil || w.Error != nil {
		t.Fatalf("a manifest alone = %+v %v", w, err)
	}
	// One cloned while the host still ran JavaScript.
	if out, err := exec.Command("git", "clone", "-q", js, filepath.Join(paths.Extensions(), "js")).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	h.Close()
	h.Load(ctx)
	if w, ok := h.Get("js"); !ok || w.Error == nil || !strings.HasPrefix(*w.Error, refusal) {
		t.Fatalf("load = %+v", w)
	}
}

// host.notify's fix.key reaches the hub tagged with the extension that sent it, so two extensions'
// keys never share an item (seams.Notify joins them as "<ext>:<key>").
func TestNotifyCarriesFixKeyAndExtension(t *testing.T) {
	h, sent := newHost(t, "")
	h.notified(&runtime{id: "stackadapt"}, "notify", json.RawMessage(
		`{"type":"session_crashed","title":"AWS SSO is signed out","once":"AWS SSO is signed out",`+
			`"fix":{"title":"Sign in to StackAdapt Portal","link":"/api/v2/sso/idp","key":"okta"}}`))
	if len(*sent) != 1 {
		t.Fatalf("notified %d", len(*sent))
	}
	n := (*sent)[0]
	if n.Ext != "stackadapt" || n.Fix == nil || n.Fix.Key != "okta" || n.Fix.Title != "Sign in to StackAdapt Portal" {
		t.Fatalf("%+v %+v", n, n.Fix)
	}
}

// A Go extension end to end: built from the SDK on install (this checkout's extension/ module, by a
// replace), then the runner's protocol from a binary — a page, routes, setConfig and onConfig, a
// check, a job, a tool, notify, a missing binary rebuilt at start, onDisable on the switch, the
// uninstall.
func TestGoExtension(t *testing.T) {
	needsGo(t)
	main, err := os.ReadFile("testdata/goext/main.go")
	if err != nil {
		t.Fatal(err)
	}
	h, _ := newHost(t, "")
	notes := make(chan Notification, 10)
	h.d.Notify = func(n Notification) { notes <- n }
	jobs := &fakeJobs{runs: map[string]func(context.Context, func(string)) error{}, name: map[string]string{}}
	h.d.Jobs = jobs
	ctx := context.Background()
	repo := goRepo(t, `{"id":"goext","name":"Go","runtime":"go","pages":[{"id":"home","label":"Home"}]}`, string(main))
	w, err := h.Install(ctx, repo)
	if err != nil || w.Error != nil || !w.Enabled {
		t.Fatalf("install: %+v %v", w, err)
	}
	t.Cleanup(h.Close)
	bin := goBin("goext")
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("no binary: %v", err)
	}

	page := func() string {
		t.Helper()
		bs, err := h.RenderPage(ctx, "goext", "home", nil)
		if err != nil || len(bs) != 1 {
			t.Fatalf("page: %v %v", bs, err)
		}
		b, _ := json.Marshal(bs[0])
		return string(b)
	}
	if got := page(); got != `{"type":"markdown","body":"# hello"}` {
		t.Errorf("page = %s", got)
	}
	route := func(method, path string) (string, error) {
		res, err := h.CallRoute(ctx, "goext", method, path, map[string]string{}, nil)
		return string(res), err
	}
	if got, err := route("POST", "self"); err != nil || got != `{"greeting":"self"}` {
		t.Errorf("self = %s %v", got, err)
	}
	if h.settings().Lookup("extensions", "config", "goext", "greeting") != "self" {
		t.Error("SetConfig was not stored before the route answered")
	}
	if err := h.SetConfig(ctx, "goext", []byte(`{"greeting":"refuse"}`)); err == nil || err.Error() != "no" {
		t.Errorf("onConfig did not refuse: %v", err)
	}
	if _, err := route("GET", "typed"); err == nil || err.Error() != "busy" {
		t.Errorf("typed = %v", err)
	}
	if _, err := route("POST", "notify"); err != nil {
		t.Fatal(err)
	}
	select { // processed in order: before the route's reply
	case n := <-notes:
		if n.Title != "hi from go" || n.Once != "hi" || n.Type != "action_items" || n.Ext != "goext" {
			t.Errorf("notify = %+v", n)
		}
	default:
		t.Error("the notification did not land before the reply")
	}
	var checked bool
	for _, c := range h.Checks() {
		if c.ID == "goext:ok" {
			checked = true
			if r := c.Run(ctx); !r.OK || r.Detail != "fine" {
				t.Errorf("check = %+v", r)
			}
		}
	}
	if !checked {
		t.Error("the check is not registered")
	}
	jobs.mu.Lock()
	run := jobs.runs["ext:goext:tick"]
	jobs.mu.Unlock()
	if run == nil {
		t.Fatal("job not registered")
	}
	var logged []string
	if err := run(ctx, func(s string) { logged = append(logged, s) }); err != nil || len(logged) != 1 || logged[0] != "ticked" {
		t.Errorf("job = %v %v", logged, err)
	}
	if res, err := h.CallTool(ctx, "goext", "boom", nil, nil, nil); err != nil || !res.IsError || res.Content != "nope" {
		t.Errorf("tool = %+v %v", res, err)
	}
	if items, _ := h.Tools(nil); len(items) != 1 || items[0].Input["x"].Required == nil {
		t.Errorf("tools = %+v", items)
	}
	if _, err := route("GET", "nope"); err == nil || err.Error() != "GET goext/routes/nope" {
		t.Errorf("unknown route = %v", err)
	}
	h.changed("somebody")
	if got, err := route("GET", "seen"); err != nil || got != `{"seen":"somebody"}` {
		t.Errorf("event not forwarded in order: %s %v", got, err)
	}

	// A crash costs the extension alone, says why, and it comes back on its own.
	if _, err := route("POST", "die"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	sawError := false
	for time.Now().Before(deadline) {
		w, _ := h.Get("goext")
		sawError = sawError || w.Error != nil
		if sawError && w.Error == nil && h.liveRT("goext") != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !sawError || h.liveRT("goext") == nil {
		t.Fatal("the crash never showed on the row, or it never came back")
	}
	if got := page(); got != `{"type":"markdown","body":"# self"}` {
		t.Errorf("after the restart: %s", got)
	}

	// A missing binary is built when the extension starts.
	h.Close()
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	h.Load(ctx)
	if got := page(); got != `{"type":"markdown","body":"# self"}` {
		t.Errorf("after the rebuild: %s", got)
	}

	// Off: onDisable runs (not awaited), the process lives until it returns.
	if _, err := h.SetEnabled(ctx, "goext", false); err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-notes:
		if n.Title != "disabled" {
			t.Errorf("onDisable = %+v", n)
		}
	case <-time.After(10 * time.Second):
		t.Error("onDisable never ran")
	}
	if err := h.Remove(ctx, "goext"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bin); !os.IsNotExist(err) {
		t.Errorf("the binary outlived the uninstall: %v", err)
	}
}
