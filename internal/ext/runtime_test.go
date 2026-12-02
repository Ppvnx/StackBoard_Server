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
)

const rtManifest = `{"id":"rt","name":"Runtime","version":"0.1.0","main":"index.mjs","pages":[{"id":"home","label":"Home"}]}`

const rtIndex = `
export function register(host) {
  host.db.exec("CREATE TABLE IF NOT EXISTS ext_rt_hits (n INTEGER)");
  host.page("home", ({ query }) => [{ type: "markdown", body: "# " + (host.config().greeting ?? "hello") + (query.who ? " " + query.who : ""), extra: 1 }]);
  let seen = null;
  host.events.on("extension.changed", (p) => { seen = p.id; });
  host.route("GET", "seen", () => ({ seen }));
  host.route("POST", "hit", () => {
    host.db.prepare("INSERT INTO ext_rt_hits (n) VALUES (?)").run(1);
    return { n: host.db.prepare("SELECT COUNT(*) AS c FROM ext_rt_hits").get().c };
  });
  host.route("POST", "self", () => { host.setConfig({ greeting: "self" }); return host.config(); });
  host.route("POST", "die", () => { setTimeout(() => process.exit(3), 20); return {}; });
  host.route("GET", "typed", () => { throw host.httpError("conflict", "busy"); });
  host.tool({ name: "boom", description: "d", input: { x: { type: "string", required: true, junk: 1 } }, handler: () => { throw new Error("nope"); } });
  host.job({ id: "tick", name: "Tick", schedule: "0 0 1 1 *", run: (log) => log("ticked") });
  console.log("loaded on stdout, which is the protocol");
}
`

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

// The runner end to end: a real node child, the protocol both ways, the db shim, the settings push,
// event forwarding, a job, a crash and its restart, the uninstall.
func TestRunnerEndToEnd(t *testing.T) {
	if err := exec.Command("node", "--disable-warning=ExperimentalWarning", "-e", "require('node:sqlite')").Run(); err != nil {
		t.Skip("needs node with node:sqlite on PATH")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	h, _ := newHost(t, "")
	jobs := &fakeJobs{runs: map[string]func(context.Context, func(string)) error{}, name: map[string]string{}}
	h.d.Jobs = jobs
	ctx := context.Background()
	repo := gitRepo(t, map[string]string{"stackboard-extension.json": rtManifest, "index.mjs": rtIndex})
	w, err := h.Install(ctx, repo)
	if err != nil || w.Error != nil || !w.Enabled {
		t.Fatalf("install: %+v %v", w, err)
	}
	t.Cleanup(h.Close)

	page := func(query map[string]string) string {
		t.Helper()
		bs, err := h.RenderPage(ctx, "rt", "home", query)
		if err != nil || len(bs) != 1 {
			t.Fatalf("page: %v %v", bs, err)
		}
		b, _ := json.Marshal(bs[0])
		return string(b)
	}
	if got := page(map[string]string{"who": "you"}); got != `{"type":"markdown","body":"# hello you"}` {
		t.Errorf("page = %s (an unknown key must be stripped)", got)
	}
	if err := h.SetConfig(ctx, "rt", []byte(`{"greeting":"howdy"}`)); err != nil {
		t.Fatal(err)
	}
	if got := page(nil); !strings.Contains(got, "# howdy") {
		t.Errorf("config is not live: %s", got)
	}
	route := func(method, path string) string {
		t.Helper()
		res, err := h.CallRoute(ctx, "rt", method, path, map[string]string{}, nil)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return string(res)
	}
	route("POST", "hit")
	if got := route("POST", "hit"); got != `{"n":2}` {
		t.Errorf("db = %s", got)
	}
	h.changed("somebody")
	if got := route("GET", "seen"); got != `{"seen":"somebody"}` {
		t.Errorf("event not forwarded in order: %s", got)
	}
	if got := route("POST", "self"); got != `{"greeting":"self"}` {
		t.Errorf("setConfig read back = %s", got)
	}
	if h.settings().Lookup("extensions", "config", "rt", "greeting") != "self" {
		t.Error("host.setConfig was not stored before the route answered")
	}
	if _, err := h.CallRoute(ctx, "rt", "GET", "typed", nil, nil); err == nil || err.Error() != "busy" {
		t.Errorf("typed error = %v", err)
	}
	if _, err := h.CallRoute(ctx, "rt", "GET", "nope", nil, nil); err == nil || err.Error() != "GET rt/routes/nope" {
		t.Errorf("unknown route = %v", err)
	}
	res, err := h.CallTool(ctx, "rt", "boom", nil, nil, nil)
	if err != nil || !res.IsError || res.Content != "nope" {
		t.Errorf("tool = %+v %v", res, err)
	}
	if items, _ := h.Tools(nil); len(items) != 1 || items[0].Input["x"].Required == nil {
		t.Errorf("tools = %+v", items)
	}

	jobs.mu.Lock()
	run, name := jobs.runs["ext:rt:tick"], jobs.name["ext:rt:tick"]
	jobs.mu.Unlock()
	if run == nil || name != "Runtime: Tick" {
		t.Fatalf("job not registered: %q", name)
	}
	var logged []string
	if err := run(ctx, func(s string) { logged = append(logged, s) }); err != nil || len(logged) != 1 || logged[0] != "ticked" {
		t.Errorf("job = %v %v", logged, err)
	}

	// A crash costs the extension alone, says why, and it comes back on its own.
	route("POST", "die")
	deadline := time.Now().Add(10 * time.Second)
	sawError := false
	for time.Now().Before(deadline) {
		w, _ := h.Get("rt")
		sawError = sawError || w.Error != nil
		if sawError && w.Error == nil && h.liveRT("rt") != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !sawError {
		t.Fatal("the crash never showed on the row")
	}
	if got := route("POST", "hit"); got != `{"n":3}` {
		t.Errorf("after the restart: %s", got)
	}
	// A host restart: unload everything, then the boot load brings an installed extension back.
	h.Close()
	h.Load(ctx)
	if got := route("POST", "hit"); got != `{"n":4}` {
		t.Errorf("after the boot load: %s", got)
	}

	if err := h.Remove(ctx, "rt"); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.Get("rt"); ok {
		t.Error("still listed")
	}
	if _, err := os.Stat(w.Dir); !os.IsNotExist(err) {
		t.Errorf("clone still on disk: %v", err)
	}
	jobs.mu.Lock()
	defer jobs.mu.Unlock()
	if jobs.runs["ext:rt:tick"] != nil {
		t.Error("the job outlived the uninstall")
	}
}

// A register that throws installs with its stack on the row; the host keeps running.
func TestBrokenRegister(t *testing.T) {
	if err := exec.Command("node", "--disable-warning=ExperimentalWarning", "-e", "require('node:sqlite')").Run(); err != nil {
		t.Skip("needs node with node:sqlite on PATH")
	}
	h, _ := newHost(t, "")
	repo := gitRepo(t, map[string]string{"stackboard-extension.json": `{"id":"bad","name":"Bad","main":"index.mjs"}`,
		"index.mjs": `export function register() { throw new Error("boom at register"); }`})
	w, err := h.Install(context.Background(), repo)
	if err != nil || w.Error == nil || !strings.Contains(*w.Error, "boom at register") {
		t.Fatalf("install = %+v %v", w, err)
	}
	if h.liveRT("bad") != nil {
		t.Error("a failed register left a process")
	}
	// One that dies before answering says what it printed.
	repo = gitRepo(t, map[string]string{"stackboard-extension.json": `{"id":"dies","name":"Dies","main":"index.mjs"}`,
		"index.mjs": `console.error("last words"); process.exit(7);`})
	w, err = h.Install(context.Background(), repo)
	if err != nil || w.Error == nil || !strings.Contains(*w.Error, "last words") {
		t.Fatalf("install = %+v %v", w, err)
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
