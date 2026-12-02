package ext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"slices"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

func notFound(msg string) error { return &api.Error{Code: api.CodeNotFound, Message: msg} }
func invalid(msg string) error  { return &api.Error{Code: api.CodeInvalid, Message: msg} }

// activate loads an installed extension's main in a fresh runner (idempotent: a live process stays).
// A register that throws leaves its stack on the record's error; the host keeps running.
func (h *Host) activate(rec *record) {
	h.mu.Lock()
	if rec.rt != nil {
		h.mu.Unlock()
		return
	}
	rec.err = nil
	h.mu.Unlock()
	if rec.m.Main == "" {
		return
	}
	entry := filepath.Join(rec.dir, rec.m.Main)
	if entry != rec.dir && !strings.HasPrefix(entry, rec.dir+string(filepath.Separator)) { // a Go main may be "."
		h.setErr(rec, "main escapes the extension directory")
		return
	}
	rt, err := h.start(rec)
	if err != nil {
		h.setErr(rec, err.Error())
		log.Printf("[ext:%s] failed to load: %v", rec.m.ID, err)
		return
	}
	rt.started = time.Now()
	h.mu.Lock()
	rec.rt, rec.restarting = rt, false
	h.mu.Unlock()
}

func (h *Host) setErr(rec *record, msg string) {
	h.mu.Lock()
	rec.err = &msg
	h.mu.Unlock()
}

// deactivate withdraws everything it registered: the process (its cleanup runs first), its jobs, its
// bus subscription. Registrations live on the runtime, so dropping it drops them all.
func (h *Host) deactivate(rec *record) {
	h.mu.Lock()
	rt := rec.rt
	rec.rt, rec.restarting = nil, false
	h.mu.Unlock()
	if rt == nil {
		return
	}
	rt.stop(true)
	h.dropJobs(rt)
}

func (h *Host) dropJobs(rt *runtime) {
	rt.mu.Lock()
	jobs := rt.jobs
	rt.mu.Unlock()
	if h.d.Jobs != nil {
		for _, key := range jobs {
			h.d.Jobs.Unregister(key)
		}
	}
}

// crashed: a runner exited on its own. Its registrations go, the row says why, and it comes back on
// a doubling backoff while it stays enabled (five tries; a process that lived a minute resets that).
// Its cron rows stay through the restart (a job due meanwhile fails, its schedule and history kept).
func (h *Host) crashed(rt *runtime, tail string) {
	rec := h.get(rt.id)
	h.mu.Lock()
	if rec == nil || rec.rt != rt {
		h.mu.Unlock()
		h.dropJobs(rt)
		return
	}
	rec.rt = nil
	msg := "the extension's process exited"
	if tail != "" {
		msg += ":\n" + tail
	}
	rec.err = &msg
	if time.Since(rt.started) > time.Minute {
		rec.restarts = 0
	}
	rec.restarts++
	tries := rec.restarts
	rec.restarting = tries <= 5
	h.mu.Unlock()
	log.Printf("[ext:%s] %s", rt.id, msg)
	h.changed(rt.id)
	if tries > 5 {
		h.dropJobs(rt)
		return
	}
	time.AfterFunc(time.Second<<(tries-1), func() {
		h.op.Lock()
		defer h.op.Unlock()
		h.mu.RLock()
		still := h.byID[rt.id] == rec && rec.rt == nil && rec.restarting
		h.mu.RUnlock()
		if still && h.Enabled(rt.id) {
			h.activate(rec)
			h.changed(rt.id)
		}
		h.mu.Lock()
		next, failed := rec.rt, rec.restarting
		rec.restarting = false
		h.mu.Unlock()
		if next == nil || failed {
			h.dropJobs(rt)
			return
		}
		next.mu.Lock()
		keep := slices.Clone(next.jobs)
		next.mu.Unlock()
		rt.mu.Lock()
		rt.jobs = slices.DeleteFunc(rt.jobs, func(k string) bool { return slices.Contains(keep, k) })
		rt.mu.Unlock()
		h.dropJobs(rt) // what the old code registered and the new one did not
	})
}

// Load is the boot load (loadExtensions, LAST in the restore path): discover, park once, park on
// setup, activate every enabled error-free extension with a main, then read installed origins.
func (h *Host) Load(ctx context.Context) {
	h.op.Lock()
	defer h.op.Unlock()
	h.discover()
	h.gateOnDefault()
	h.gateOnSetup()
	for _, rec := range h.records() {
		h.mu.RLock()
		broken := rec.err != nil
		h.mu.RUnlock()
		if broken || !h.Enabled(rec.m.ID) {
			continue
		}
		h.activate(rec)
		if rec.m.Main != "" {
			log.Printf("[ext:%s] loaded %s %s", rec.m.ID, rec.m.Name, rec.m.Version)
		}
	}
	h.mu.Lock()
	h.loaded = true
	h.mu.Unlock()
	h.readSourceURLs(ctx)
}

// Close unloads every running extension (host shutdown).
func (h *Host) Close() {
	h.op.Lock()
	defer h.op.Unlock()
	for _, rec := range h.records() {
		h.deactivate(rec)
	}
}

func (h *Host) readSourceURLs(ctx context.Context) {
	for _, rec := range h.records() {
		h.mu.RLock()
		skip := rec.bundled || rec.sourceURL != nil
		h.mu.RUnlock()
		if skip {
			continue
		}
		out, ok := git(ctx, "-C", rec.dir, "remote", "get-url", "origin")
		h.mu.Lock()
		if ok {
			rec.sourceURL = &out
		}
		h.mu.Unlock()
	}
}

// ── the switch, the config form, the setup stamp ────────────────────────

// SetEnabled is the switch. On a pending setup it refuses (409): the extension is off BECAUSE of it.
// Off runs host.onDisable (not awaited) and forgets setup_done, so the step is asked again.
func (h *Host) SetEnabled(ctx context.Context, id string, enabled bool) (Wire, error) {
	h.op.Lock()
	defer h.op.Unlock()
	h.ensureDiscovered()
	rec := h.get(id)
	if rec == nil {
		return Wire{}, notFound("extension " + id)
	}
	s := h.settings()
	if enabled && h.setupPendingIn(s, rec) {
		return Wire{}, &api.Error{Code: api.CodeConflict, Message: id + " has setup to finish first"}
	}
	disabled := slices.DeleteFunc(strList(s.Lookup("extensions", "disabled")), func(d string) bool { return d == id })
	if !enabled {
		disabled = append(disabled, id)
	}
	h.mu.RLock()
	rt := rec.rt
	h.mu.RUnlock()
	undo := false
	if !enabled && rt != nil {
		rt.mu.Lock()
		undo = rt.onDisable
		rt.mu.Unlock()
	}
	patch := map[string]any{"disabled": disabled}
	if h.defaultPending(s, rec) { // a switch IS the user's choice
		patch["defaulted"] = append(strList(s.Lookup("extensions", "defaulted")), id)
	}
	if undo {
		done := objAt(s, "extensions", "setup_done")
		done.Delete(id)
		patch["setup_done"] = done
	}
	if err := h.patchExtensions(patch); err != nil {
		return Wire{}, err
	}
	if undo { // before the unload, never awaited: an uninstall can take a minute, the switch must not
		rt.disable(ctx)
	}
	if enabled {
		h.mu.RLock()
		ok := rec.err == nil || rec.m.Main != ""
		h.mu.RUnlock()
		if ok {
			h.activate(rec)
		}
	} else {
		h.deactivate(rec)
	}
	h.changed(id)
	return h.wire(rec), nil
}

// SetConfig merges patch into the extension's config one level deep (null removes a key). The
// extension's onConfig runs first and may refuse it — nothing is stored then.
func (h *Host) SetConfig(ctx context.Context, id string, patch json.RawMessage) error {
	return h.setConfig(id, patch, true)
}

func (h *Host) setConfig(id string, patch json.RawMessage, hook bool) error {
	v, err := settings.Parse(patch)
	if err != nil {
		return invalid("config is not a JSON object")
	}
	p, ok := v.(*settings.Obj)
	if !ok {
		return invalid("config is not a JSON object")
	}
	s := h.settings()
	prev := h.configOf(s, id)
	next := settings.Clone(prev).(*settings.Obj)
	for _, k := range p.Keys() {
		if val := p.Get(k); val == nil {
			next.Delete(k)
		} else {
			next.Set(k, val)
		}
	}
	if hook {
		if rt := h.runtimeOf(id); rt != nil {
			rt.mu.Lock()
			has := rt.onConfig
			rt.mu.Unlock()
			if has {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				_, err := rt.call(ctx, "call.configWillChange", map[string]any{"next": next, "prev": prev})
				cancel()
				if err != nil {
					return err
				}
			}
		}
	}
	all := objAt(h.settings(), "extensions", "config")
	all.Set(id, next)
	if err := h.patchExtensions(map[string]any{"config": all}); err != nil {
		return err
	}
	h.changed(id)
	return nil
}

// runtimeOf is the record's process whether or not it is enabled (onConfig runs for any loaded one).
func (h *Host) runtimeOf(id string) *runtime {
	rec := h.get(id)
	if rec == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return rec.rt
}

// CompleteSetup stamps the step done at its version, unparks ONLY what the step parked (a Setup
// button is not a second power switch), loads it, and clears its "needs one setup step" fault.
func (h *Host) CompleteSetup(ctx context.Context, id string) (Wire, error) {
	h.op.Lock()
	defer h.op.Unlock()
	h.ensureDiscovered()
	rec := h.get(id)
	if rec == nil {
		return Wire{}, notFound("extension " + id)
	}
	if rec.m.Setup == nil {
		return Wire{}, &api.Error{Code: api.CodeConflict, Message: id + " declares no setup"}
	}
	s := h.settings()
	parked := h.setupPendingIn(s, rec)
	done := objAt(s, "extensions", "setup_done")
	done.Set(id, rec.m.Setup.Version)
	disabled := strList(s.Lookup("extensions", "disabled"))
	if parked {
		disabled = slices.DeleteFunc(disabled, func(d string) bool { return d == id })
	}
	if err := h.patchExtensions(map[string]any{"setup_done": done, "disabled": disabled}); err != nil {
		return Wire{}, err
	}
	h.mu.RLock()
	ok := rec.err == nil || rec.m.Main != ""
	h.mu.RUnlock()
	if parked && ok {
		h.activate(rec)
	}
	if h.d.ClearNotify != nil {
		h.d.ClearNotify("extension_setup", setupTitle(rec.m.Name))
	}
	h.changed(id)
	return h.wire(rec), nil
}

// ── install, update, uninstall ───────────────────────────────────────────

var (
	ownerRepoRE = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)
	gitURLRE    = regexp.MustCompile(`^(https?://|git@|ssh://|git://|file://)[^\s]+$`)
	dirCharRE   = regexp.MustCompile(`[^\w.-]`)
)

// NormalizeURL: owner/repo → GitHub; a git URL, a file:// URL or an existing absolute path pass
// through (git clones them all); anything else is "".
func NormalizeURL(raw string) string {
	s := strings.TrimSpace(raw)
	switch {
	case s == "":
		return ""
	case ownerRepoRE.MatchString(s):
		return "https://github.com/" + s + ".git"
	case gitURLRE.MatchString(s):
		return s
	case strings.HasPrefix(s, "/"):
		if _, err := os.Stat(s); err == nil {
			return s
		}
	}
	return ""
}

// DirName is owner + repo, not just repo: bare names collide across owners.
func DirName(url string) string {
	u := strings.TrimRight(strings.TrimSuffix(url, ".git"), "/")
	parts := strings.FieldsFunc(u, func(r rune) bool { return r == '/' || r == ':' })
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	name := dirCharRE.ReplaceAllString(strings.Join(parts, "-"), "-")
	if name == "" {
		return "extension"
	}
	return name
}

var wsRE = regexp.MustCompile(`\s+`)

// git runs git with argv only (never a shell string); a failure answers the tail of its output.
func git(ctx context.Context, args ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		out := stderr.String()
		if out == "" {
			out = stdout.String()
		}
		if out == "" {
			out = err.Error()
		}
		out = wsRE.ReplaceAllString(strings.TrimSpace(out), " ")
		if len(out) > 500 {
			out = out[len(out)-500:]
		}
		return out, false
	}
	return strings.TrimSpace(stdout.String()), true
}

// npmBin is the npm beside the runner's node, else PATH.
func (h *Host) npmBin() string {
	if node, err := exec.LookPath(h.node()); err == nil {
		beside := filepath.Join(filepath.Dir(node), "npm")
		if _, err := os.Stat(beside); err == nil {
			return beside
		}
	}
	return "npm"
}

// goBin is where a Go extension's binary is built: host-owned, beside the clones, never inside one.
func goBin(id string) string {
	bin := filepath.Join(paths.Extensions(), ".bin", id)
	if goruntime.GOOS == "windows" {
		bin += ".exe"
	}
	return bin
}

// goBuild is `go build -o bin ./<main>` in dir, through the LOGIN shell: a host launched from the .app
// is a launchd child whose PATH has no go.
func goBuild(ctx context.Context, dir, main, bin string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return err
	}
	sh, args := platform.LoginShellRun(goruntime.GOOS, "go build -o "+platform.ShellQuote(bin)+" "+
		platform.ShellQuote("./"+filepath.ToSlash(main)), platform.EnvMap())
	cmd := exec.CommandContext(ctx, sh, args...)
	cmd.Dir = dir
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		if len(msg) > 500 {
			msg = msg[len(msg)-500:]
		}
		return fmt.Errorf("go build: %s (a Go extension is built on install: it needs the Go toolchain, https://go.dev/dl, on the login shell's PATH)", msg)
	}
	return nil
}

// installDeps: `go build` for a Go extension, else `npm install --omit=dev` when it has a package.json.
func (h *Host) installDeps(ctx context.Context, dir string, m *Manifest) error {
	if m.Runtime == "go" {
		return goBuild(ctx, dir, m.Main, goBin(m.ID))
	}
	if _, err := os.Stat(filepath.Join(dir, "package.json")); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.npmBin(), "install", "--omit=dev", "--no-audit", "--no-fund")
	cmd.Dir = dir
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		if len(msg) > 500 {
			msg = msg[len(msg)-500:]
		}
		return fmt.Errorf("npm install: %s", msg)
	}
	return nil
}

// Install clones (or fast-forwards) a repo into the installed root, installs its dependencies (or
// builds it) and loads it. A failure after a FRESH clone removes it, so a retry starts clean.
func (h *Host) Install(ctx context.Context, rawURL string) (Wire, error) {
	h.op.Lock()
	defer h.op.Unlock()
	h.ensureDiscovered()
	url := NormalizeURL(rawURL)
	if url == "" {
		return Wire{}, invalid("expected a git URL, owner/repo, or a local path")
	}
	root := paths.Extensions()
	dest := filepath.Join(root, DirName(url))
	_ = os.MkdirAll(root, 0o755)
	_, statErr := os.Stat(filepath.Join(dest, ".git"))
	existed := statErr == nil
	var out string
	var ok bool
	if existed {
		out, ok = git(ctx, "-C", dest, "pull", "--ff-only")
	} else {
		out, ok = git(ctx, "clone", "--depth", "1", "--", url, dest)
	}
	if !ok {
		return Wire{}, invalid("git: " + out)
	}
	w, err := func() (Wire, error) {
		text, err := os.ReadFile(filepath.Join(dest, manifestFile))
		if err != nil {
			return Wire{}, err
		}
		m, err := ParseManifestJSON(text)
		if err != nil {
			return Wire{}, err
		}
		if taken := h.get(m.ID); taken != nil && taken.dir != dest {
			return Wire{}, fmt.Errorf("id %s is already installed from %s", jsQuote(m.ID), taken.dir)
		}
		if err := h.installDeps(ctx, dest, m); err != nil {
			return Wire{}, err
		}
		return h.reload(ctx, m.ID, dest)
	}()
	if err != nil {
		if !existed {
			_ = os.RemoveAll(dest)
		}
		return Wire{}, invalid(err.Error())
	}
	return w, nil
}

// reload deactivates, re-discovers and re-activates the extension at dir. A reinstall comes up
// enabled: the uninstall dropped it from the list.
func (h *Host) reload(ctx context.Context, id, dir string) (Wire, error) {
	if prior := h.get(id); prior != nil {
		h.deactivate(prior)
		h.mu.Lock()
		delete(h.byID, id)
		h.order = slices.DeleteFunc(h.order, func(x string) bool { return x == id })
		h.mu.Unlock()
	}
	h.discover()
	h.gateOnDefault()
	h.gateOnSetup()
	rec := h.get(id)
	if rec == nil || rec.dir != dir {
		return Wire{}, fmt.Errorf("manifest at %s no longer names %s", dir, id)
	}
	if h.Enabled(id) {
		h.activate(rec)
	}
	h.readSourceURLs(ctx)
	h.changed(id)
	return h.wire(rec), nil
}

// Update is `git pull --ff-only` + deps (or the build) + reload. Bundled extensions update with the host.
func (h *Host) Update(ctx context.Context, id string) (Wire, error) {
	h.op.Lock()
	defer h.op.Unlock()
	h.ensureDiscovered()
	rec := h.get(id)
	if rec == nil {
		return Wire{}, notFound("extension " + id)
	}
	if rec.bundled {
		return Wire{}, &api.Error{Code: api.CodeConflict, Message: "a bundled extension updates with the host"}
	}
	if out, ok := git(ctx, "-C", rec.dir, "pull", "--ff-only"); !ok {
		return Wire{}, invalid("git: " + out)
	}
	m := rec.m
	if text, err := os.ReadFile(filepath.Join(rec.dir, manifestFile)); err == nil {
		if pulled, err := ParseManifestJSON(text); err == nil {
			m = pulled // the pull may have changed its runtime
		}
	}
	if err := h.installDeps(ctx, rec.dir, m); err != nil {
		return Wire{}, invalid(err.Error())
	}
	w, err := h.reload(ctx, id, rec.dir)
	if err != nil {
		return Wire{}, err
	}
	return w, nil
}

// Remove uninstalls: onDisable (not awaited), unload, delete the clone. Config is kept for a
// reinstall; the disabled flag is dropped so a reinstall comes up on.
func (h *Host) Remove(ctx context.Context, id string) error {
	h.op.Lock()
	defer h.op.Unlock()
	h.ensureDiscovered()
	rec := h.get(id)
	if rec == nil {
		return notFound("extension " + id)
	}
	if rec.bundled {
		return &api.Error{Code: api.CodeConflict, Message: "a bundled extension can be disabled, not removed"}
	}
	if rt := h.runtimeOf(id); rt != nil {
		rt.disable(ctx)
	}
	h.deactivate(rec)
	h.mu.Lock()
	delete(h.byID, id)
	h.order = slices.DeleteFunc(h.order, func(x string) bool { return x == id })
	h.mu.Unlock()
	if err := os.RemoveAll(rec.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("[ext:%s] remove %s: %v", id, rec.dir, err)
	}
	_ = os.Remove(goBin(id))
	s := h.settings()
	if disabled := strList(s.Lookup("extensions", "disabled")); slices.Contains(disabled, id) {
		_ = h.patchExtensions(map[string]any{"disabled": slices.DeleteFunc(disabled, func(d string) bool { return d == id })})
	}
	h.changed(id)
	return nil
}
