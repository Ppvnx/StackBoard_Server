package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
	"github.com/Ppvnx/StackBoard_Server/internal/version"
)

// The server lifecycle — start / stop / restart / rebuild / update / install / logs.
//
// A host is found through the PROCESS LEDGER, never a pgrep: a `host` row (pid = its supervisor, the
// host's identity; worker_pid following every respawn) whose port is this CLI's. The ledger sits beside
// the database, so a test harness's host (its own temp DB, its own port) is never taken for the live
// one — a bare pgrep did exactly that ("dev→prod" detours that killed the suite's host). The PTY
// daemon has a row of its own and is never in a host's pids: stop and restart never touch it, which
// is why task sessions survive both.

// sessionEnvKeys name a StackBoard SESSION; they are stripped from anything the CLI starts on the
// host's behalf, or a host started from inside a session would report to the board AS that run.
var sessionEnvKeys = []string{
	"STACKBOARD_RUN_ID", "STACKBOARD_CHAT_ID", "STACKBOARD_AUX_ID", "STACKBOARD_MANAGER_ID",
	"STACKBOARD_PI_CONFIG", "CLAUDECODE",
}

// basePort is the TCP port of the base URL (default 8442).
func (c *cli) basePort() string {
	u, err := url.Parse(c.base)
	if err != nil || u.Port() == "" {
		return "8442"
	}
	return u.Port()
}

func (c *cli) portNum() int { n, _ := strconv.Atoi(c.basePort()); return n }

// hostRows are the supervisors of THIS host: live ledger rows of kind host on our port.
func (c *cli) hostRows() []ledger.Record {
	var out []ledger.Record
	for _, r := range ledger.Read(paths.Processes()) {
		if r.Kind == "host" && r.Port == c.portNum() {
			out = append(out, r)
		}
	}
	return out
}

func (c *cli) listeners() map[int]bool {
	set := map[int]bool{}
	for _, p := range platform.ListenerPids(runtime.GOOS, c.portNum()) {
		set[p] = true
	}
	return set
}

// holdsPort: the row's supervisor or worker is the one listening.
func holdsPort(r ledger.Record, listeners map[int]bool) bool {
	for _, p := range r.Pids() {
		if listeners[p] {
			return true
		}
	}
	return false
}

// staleSupervisors are our port's supervisors that do not hold the port at THIS instant. One probe
// proves nothing — start reaps only a pid that stays here across the whole recheck window.
func (c *cli) staleSupervisors() []ledger.Record {
	ls := c.listeners()
	var out []ledger.Record
	for _, r := range c.hostRows() {
		if !holdsPort(r, ls) {
			out = append(out, r)
		}
	}
	return out
}

// persistentStale are the stale supervisors that STAYED stale — re-probed every step for the whole
// window, a pid dropping out the moment it takes the port (its recycle landed).
func (c *cli) persistentStale(window, step time.Duration) []ledger.Record {
	stale := c.staleSupervisors()
	for deadline := time.Now().Add(window); len(stale) > 0 && time.Now().Before(deadline); {
		sleep(step)
		again := map[int]bool{}
		for _, r := range c.staleSupervisors() {
			again[r.PID] = true
		}
		stale = filterRows(stale, func(r ledger.Record) bool { return again[r.PID] })
	}
	return stale
}

// devSupervisorRunning: THIS host runs in dev mode (the restart trigger respawns the same supervisor,
// so it cannot switch dev → prod; that takes a stop and a fresh start).
func (c *cli) devSupervisorRunning() bool {
	ls := c.listeners()
	for _, r := range c.hostRows() {
		if r.Mode == "dev" && holdsPort(r, ls) {
			return true
		}
	}
	return false
}

// prodSupervisorRunning: a prod host is up on our port (what update rebuilds before bouncing).
func (c *cli) prodSupervisorRunning() bool {
	for _, r := range c.hostRows() {
		if r.Mode == "prod" {
			return true
		}
	}
	return false
}

func allPids(rows []ledger.Record) []int {
	var out []int
	for _, r := range rows {
		out = append(out, r.Pids()...)
	}
	return out
}

// waitPidsGone waits until every pid has exited, SIGKILLing stragglers after the SIGTERM grace.
// Port-free is NOT process-death: a worker releases its listener at once, but an open SSE stream can
// block its exit forever — and the survivor then runs headless, its poller and dispatch dueling with
// the next host. Returns the pids still alive.
func waitPidsGone(pids []int, grace, kill time.Duration) []int {
	const step = 250 * time.Millisecond
	alive := func() []int {
		var out []int
		for _, p := range pids {
			if ledger.PidAlive(p) {
				out = append(out, p)
			}
		}
		return out
	}
	left := alive()
	escalated := false
	for elapsed := time.Duration(0); len(left) > 0 && elapsed <= grace+kill; elapsed += step {
		if !escalated && elapsed >= grace {
			escalated = true
			for _, p := range left {
				_ = platform.KillPid(p)
			}
		}
		sleep(step)
		left = alive()
	}
	return left
}

// waitPortFree waits until nothing listens on our port, SIGKILLing a straggler of ours after the grace,
// so a following start neither sees a dying worker as "already up" nor collides with it. The user's
// program on the port is never signalled; it is returned, still listening, for start to name.
func (c *cli) waitPortFree(grace, kill time.Duration) (held []int) {
	const step = 250 * time.Millisecond
	escalated := false
	for elapsed := time.Duration(0); elapsed <= grace+kill; elapsed += step {
		held = platform.ListenerPids(runtime.GOOS, c.portNum())
		if len(held) == 0 {
			return nil
		}
		if !escalated && elapsed >= grace {
			escalated = true
			mine := 0
			for _, p := range held {
				if ledger.Ours(p) {
					_ = platform.KillPid(p)
					mine++
				}
			}
			if mine == 0 {
				return held // waiting longer frees nothing
			}
		}
		sleep(step)
	}
	return platform.ListenerPids(runtime.GOOS, c.portNum())
}

// portTaken says port is held by the user's program, naming it when it can: "pid 123 (python3)".
func portTaken(port int, pids []int) string {
	var who []string
	for _, p := range pids {
		name, _ := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(p)).Output()
		w := "pid " + strconv.Itoa(p)
		if n := strings.TrimSpace(string(name)); n != "" {
			w += " (" + filepath.Base(n) + ")"
		}
		who = append(who, w)
	}
	if len(who) == 0 {
		who = []string{"another program"}
	}
	return "port " + itoa(port) + " is in use by " + strings.Join(who, ", ")
}

// signalHost SIGTERMs a host through its supervisor alone while that lives — it forwards and
// escalates itself, and signalling the worker too races its quit flag and reads as a crash to
// respawn. Only an orphaned worker is signalled directly.
func signalHost(r ledger.Record) bool {
	for _, p := range r.Pids() {
		if ledger.PidAlive(p) {
			return terminate(p) == nil
		}
	}
	return false
}

// ── start ─────────────────────────────────────────────────────────────────

func (c *cli) printClientHint() {
	c.log(c.dim("open the desktop client: ") + c.bold("stackboard show"))
}

func (c *cli) cmdStart() {
	root := c.root()
	dev := c.on("dev")
	wantHTTPS := c.on("https") || c.httpsProxyWasUp

	// Reap stale instances first: a wedged shutdown can leave a supervisor that lost the port but never
	// died, its poller and dispatch still firing against the shared DB. But stale must PERSIST before it
	// is believed — a healthy supervisor mid-recycle holds no listener either, and a restart fired into
	// another's recycle window once reaped the live one. Re-probe until each suspect takes the port or
	// stays portless past the longest recycle.
	if stale := c.persistentStale(20*time.Second, 2*time.Second); len(stale) > 0 {
		var ids []string
		for _, r := range stale {
			ids = append(ids, strconv.Itoa(r.PID))
		}
		plural := "s"
		if len(stale) == 1 {
			plural = ""
		}
		c.log(c.dim("reaping " + itoa(len(stale)) + " stale server instance" + plural + " (pid " + strings.Join(ids, ", ") + ") …"))
		for _, r := range stale {
			signalHost(r)
		}
		waitPidsGone(allPids(stale), 6*time.Second, 4*time.Second)
	}

	if c.serverUp() {
		c.log(c.green("StackBoard already running at " + c.base))
		if wantHTTPS {
			c.startHTTPSProxy(root)
		}
		c.printClientHint()
		return
	}

	// Prod serves the binary as built; --dev never builds (it is for iterating on a host you build).
	if !dev && (c.on("build") || needsBuild(root)) {
		c.log(c.dim("building (go build) — first run or sources changed … (also in `stackboard logs`)"))
		if c.runBuild(root, "stackboard start") != 0 {
			c.fail("build failed — fix the errors above, then re-run `stackboard start`")
		}
	}

	mode := "server"
	if dev {
		mode = "dev server"
	}
	c.log(c.dim("starting " + mode + " in " + root + " …"))
	// Nothing answers, but a dying worker can still hold the socket for a beat. Anything else on the port
	// is the user's program: said now, by name — never killed, never 90s of a crash-looping worker.
	if held := c.waitPortFree(6*time.Second, 4*time.Second); len(held) > 0 {
		c.fail(portTaken(c.portNum(), held) + " — quit it, then start StackBoard again")
	}

	exe, err := executable()
	if err != nil {
		c.fail("cannot find this binary: " + err.Error())
	}
	port := c.env("PORT")
	if port == "" {
		port = "8442"
	}
	args := []string{"serve"}
	if dev {
		args = append(args, "--dev")
	}
	args = append(args, "--addr", ":"+port)
	cmd := exec.Command(exe, args...)
	cmd.Dir = root
	cmd.Env = append(withoutEnv(os.Environ(), append([]string{"PORT"}, sessionEnvKeys...)), "PORT="+port)
	detach(cmd)
	if err := cmd.Start(); err != nil {
		c.fail("could not start the server: " + err.Error())
	}
	pid := cmd.Process.Pid
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }() // detached: it outlives this CLI either way

	c.write(c.dim("waiting for " + c.base + " "))
	for i := 0; i < 90; i++ {
		select {
		case <-exited: // the supervisor gave up (a worker that cannot bind or boot): say why now
			c.write("\n")
			if portOpen(c.portNum()) { // taken by a program lsof cannot see (another user's)
				c.fail(portTaken(c.portNum(), nil) + " — quit it, then start StackBoard again")
			}
			c.log(lastLines(latestServerLog(paths.Logs(root)), 20))
			c.fail("the server exited while starting — the log above, or `stackboard logs`")
		default:
		}
		if c.serverUp() {
			c.write("\n")
			c.log(c.green("StackBoard is up at " + c.base + " (pid " + itoa(pid) + ")"))
			if wantHTTPS {
				c.startHTTPSProxy(root)
			}
			c.log(c.dim("logs: ") + c.bold("stackboard logs"))
			c.printClientHint()
			return
		}
		c.write(".")
		sleep(time.Second)
	}
	c.write("\n")
	c.fail("server did not become ready within 90s — check `stackboard logs` (" + paths.Logs(root) + ")")
}

func filterRows(rows []ledger.Record, keep func(ledger.Record) bool) []ledger.Record {
	var out []ledger.Record
	for _, r := range rows {
		if keep(r) {
			out = append(out, r)
		}
	}
	return out
}

// withoutEnv drops every KEY=… in keys from env.
func withoutEnv(env, keys []string) []string {
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !contains(keys, k) {
			out = append(out, kv)
		}
	}
	return out
}

// executable is this binary, symlinks resolved (a /usr/local/bin link names the real one).
func executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe, nil
}

// portOpen: something accepts a TCP connection on 127.0.0.1:port within a second.
func portOpen(port int) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// lanIPv4s are the non-internal IPv4 addresses, RFC-1918 first — what a phone on the same Wi-Fi reaches.
func lanIPv4s() []string {
	var priv, other []string
	addrs, _ := net.InterfaceAddrs()
	privRe := regexp.MustCompile(`^(10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.)`)
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.IsLoopback() || ipn.IP.To4() == nil {
			continue
		}
		ip := ipn.IP.To4().String()
		if privRe.MatchString(ip) {
			priv = append(priv, ip)
		} else {
			other = append(other, ip)
		}
	}
	return append(priv, other...)
}

// printCertURL names the LAN cert-install URL, served over plain HTTP so a phone skips the proxy's
// first-visit TLS warning on the very download that clears it. ponytail: the TS CLI drew a QR code
// when its optional qrcode-terminal dep was installed; this prints the URL, as it did without one.
func (c *cli) printCertURL() {
	ips := lanIPv4s()
	if len(ips) == 0 {
		return
	}
	httpPort := c.env("PORT")
	if httpPort == "" {
		httpPort = "8442"
	}
	c.log(c.dim("scan on your phone to install the LAN cert: http://" + ips[0] + ":" + httpPort + "/api/lan-https/cert"))
}

// startHTTPSProxy starts `stackboard https-proxy` detached, logging to https-standalone.log. It
// provisions a cert on first run before binding, so the port is polled for the real outcome.
func (c *cli) startHTTPSProxy(root string) {
	httpsPort := 8443
	if p, err := strconv.Atoi(c.env("HTTPS_PORT")); err == nil && p > 0 {
		httpsPort = p
	}
	// Our own proxy already there is fine (the new one exits); the user's program is named, not
	// mistaken for the proxy by the port poll below.
	if held := platform.ListenerPids(runtime.GOOS, httpsPort); len(held) > 0 && !slices.ContainsFunc(held, ledger.Ours) {
		c.log(c.yellow(portTaken(httpsPort, held) + " — the HTTPS proxy (phones, other machines, Slack Connect) is off until it is free"))
		return
	}
	logs := paths.Logs(root)
	exe, err := executable()
	if err != nil {
		c.log(c.red("HTTPS proxy did not start: " + err.Error()))
		return
	}
	cmd := exec.Command(exe, "https-proxy")
	cmd.Dir = root
	if os.MkdirAll(logs, 0o755) == nil {
		if f, err := os.OpenFile(filepath.Join(logs, "https-standalone.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			defer f.Close()
			cmd.Stdout, cmd.Stderr = f, f
		}
	}
	detach(cmd)
	if err := cmd.Start(); err == nil {
		_ = cmd.Process.Release()
	}
	for i := 0; i < 15; i++ {
		if portOpen(httpsPort) {
			// There is no page here to open: the proxy is for the app on a phone or another machine.
			c.log(c.green("HTTPS proxy on :"+itoa(httpsPort)) + c.dim(" → "+c.base+"  ·  on a phone or another machine, pick this host in the StackBoard app"))
			c.printCertURL()
			return
		}
		sleep(time.Second)
	}
	c.log(c.red("HTTPS proxy did not come up on :"+itoa(httpsPort)) + c.dim(" — see "+filepath.Join(logs, "https-standalone.log")))
}

// ── stop ──────────────────────────────────────────────────────────────────

func (c *cli) cmdStop() {
	port := c.basePort()
	rows := c.hostRows()
	trees := allPids(rows) // up front: a SIGKILLed supervisor orphans its worker
	killed := 0
	for _, r := range rows {
		if signalHost(r) {
			killed++
		}
	}
	if len(rows) == 0 {
		// No supervisor (started some other way): free the port directly — our listeners only, never a
		// client connected to it, never the user's program.
		for _, p := range platform.ListenerPids(runtime.GOOS, c.portNum()) {
			if ledger.Ours(p) && terminate(p) == nil {
				killed++
				trees = append(trees, p)
			}
		}
	}
	// The standalone TLS proxy (start --https).
	for _, r := range ledger.Read(paths.Processes()) {
		if r.Kind == "https_proxy" && terminate(r.PID) == nil {
			c.httpsProxyWasUp = true
			killed++
			trees = append(trees, r.PID)
		}
	}
	// Not until the signalled processes died AND the port is free.
	if killed > 0 {
		if left := waitPidsGone(trees, 6*time.Second, 4*time.Second); len(left) > 0 {
			var ids []string
			for _, p := range left {
				ids = append(ids, strconv.Itoa(p))
			}
			c.log(c.red("still running after SIGKILL: pid " + strings.Join(ids, ", ")))
		}
		c.waitPortFree(6*time.Second, 4*time.Second)
		plural := "es"
		if killed == 1 {
			plural = ""
		}
		c.log(c.green("stopped StackBoard (" + itoa(killed) + " process" + plural + " signalled)"))
		c.log(c.dim("task sessions in the PTY daemon stay alive and re-attach on next start"))
		return
	}
	c.log(c.dim("nothing to stop — no server found on :" + port))
}

// ── restart / rebuild ─────────────────────────────────────────────────────

func (c *cli) cmdRestart() {
	if c.on("dev") { // stop whatever runs, start fresh in dev mode
		if c.serverUp() {
			c.cmdStop()
		}
		c.cmdStart()
		return
	}
	if !c.serverUp() {
		c.log(c.dim("server not running — starting it"))
		c.cmdStart()
		return
	}
	if c.devSupervisorRunning() {
		c.log(c.dim("switching from dev to prod mode — full restart"))
		c.cmdStop()
		c.cmdStart()
		return
	}
	// The recycled worker execs the binary on disk, so rebuild first when HEAD moved since it was built
	// (--build forces it) — and abort on a failed build, so a working host is not bounced into a broken one.
	root := c.root()
	if c.on("build") || needsBuild(root) {
		if !isCheckout(root) {
			c.fail("no checkout to build in at " + root + " — an installed host is rebuilt from its source with `stackboard rebuild`")
		}
		c.log(c.dim("building (go build) — sources changed since last build … (also in `stackboard logs`)"))
		if c.runBuild(root, "stackboard restart") != 0 {
			c.fail("build failed — fix the errors above; the running server was left untouched")
		}
	} else if isCheckout(root) {
		c.log(c.dim("no rebuild needed — git HEAD unchanged since last build (uncommitted edits don't trigger one; use --build to force)"))
	}
	r := c.api("POST", "/api/v2/host/restart", nil)
	// v2 reports "nothing to ask" as a fact; it is still a failure here, because nothing was bounced.
	if !truthy(get(r, "supervised")) {
		c.fail("no supervisor in the process tree — restart is only available under `stackboard start` (stackboard serve)")
	}
	c.log(c.green("restarting StackBoard — back in a few seconds"))
	c.waitForRecycle()
	if c.on("https") {
		c.startHTTPSProxy(root)
	}
	c.printClientHint()
}

// waitForRecycle returns — and so drops the bounce row bouncing() holds — only once the host has gone
// DOWN and answers AGAIN: the restart only signals the supervisor, the worker drains up to 8 s, and a
// desktop client launched into that gap with no bounce row on disk starts its own bundle, which
// displaces this host. ponytail: "it went down" is the only recycle signal (no boot id), so a gap
// shorter than the 250 ms poll ends the first wait at its 12 s cap.
func (c *cli) waitForRecycle() {
	until := func(want bool, d time.Duration) bool {
		for end := time.Now().Add(d); time.Now().Before(end); sleep(250 * time.Millisecond) {
			if c.statusOK(2*time.Second) == want {
				return true
			}
		}
		return false
	}
	until(false, 12*time.Second)
	if !until(true, 60*time.Second) {
		c.log(c.yellow("the host has not answered again yet — see `stackboard logs`"))
	}
}

// cmdRebuild rebuilds the host this CLI lives in and restarts it — the menu bar's Rebuild host. A
// checkout host is `restart --build`. A BUNDLE has no toolchain, so its rebuild is its source
// checkout's: build there while the host is still up (a failed build leaves it untouched), stage
// dist/host, then stop → rsync over the bundle → start, the stop as late as it can come. Only a host
// that RUNS from dist/host stops before the stage, which wipes the directory it serves from. The PTY
// daemon is never touched, so sessions re-attach.
func (c *cli) cmdRebuild() {
	root := c.root()
	manifest := filepath.Join(root, "bundle.json")
	b, err := os.ReadFile(manifest)
	if err != nil {
		c.flags["build"] = true
		c.cmdRestart()
		return
	}
	var m struct {
		Source *string `json:"source"`
	}
	_ = json.Unmarshal(b, &m)
	source := filepath.Join(root, "..", "..") // ponytail: bundles staged before `source` sat at <checkout>/dist/host
	if m.Source != nil {
		source = *m.Source
	}
	if !isCheckout(source) {
		c.fail("no checkout to rebuild from at " + source + " (bundle.json names no `source`)")
	}
	dist := filepath.Join(source, "dist", "host")
	inPlace := samePath(dist, root)
	c.log(c.dim("rebuilding the host from " + source + " …"))
	if c.runBuild(source, "stackboard rebuild") != 0 {
		c.fail("build failed — fix the errors above; the running host was left untouched")
	}
	if inPlace {
		c.cmdStop()
	}
	c.log(c.dim("staging dist/host …"))
	stage := exec.Command(builtBinary(source), "bundle", "--no-build")
	stage.Dir, stage.Stdout, stage.Stderr = source, c.out, c.errw
	if stage.Run() != nil {
		if inPlace {
			c.fail("staging failed — the host is down until `stackboard bundle` succeeds in " + source)
		}
		c.fail("staging failed — see the output above; the running host was left untouched")
	}
	if !inPlace {
		c.cmdStop()
		c.log(c.dim("installing into " + root + " …"))
		sync := exec.Command("rsync", "-a", "--delete", dist+"/", root+"/")
		sync.Stdout, sync.Stderr = c.out, c.errw
		if sync.Run() != nil {
			c.fail("rsync into " + root + " failed — see the output above")
		}
	}
	c.cmdStart()
}

func samePath(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && ra == rb
}

// ── the build ─────────────────────────────────────────────────────────────

// isCheckout: dir is a source tree of this server (what `go build ./cmd/stackboard` builds in).
func isCheckout(dir string) bool {
	_, err1 := os.Stat(filepath.Join(dir, "go.mod"))
	_, err2 := os.Stat(filepath.Join(dir, "cmd", "stackboard", "main.go"))
	return err1 == nil && err2 == nil
}

// builtBinary is the binary a checkout's build produces and its `start` serves: <root>/stackboard.
func builtBinary(root string) string {
	name := "stackboard"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(root, name)
}

// needsBuild: a checkout whose binary is missing, or older than its git HEAD (or the branch ref HEAD
// names) — a pull or a commit rebuilds; uncommitted edits do not (--build forces one). An installed
// binary — no checkout around it — never builds. Any read error is "not stale".
func needsBuild(root string) bool {
	if !isCheckout(root) {
		return false
	}
	st, err := os.Stat(builtBinary(root))
	if err != nil {
		return true
	}
	refs := []string{filepath.Join(root, ".git", "HEAD")}
	if head, err := os.ReadFile(refs[0]); err == nil {
		if ref, ok := strings.CutPrefix(strings.TrimSpace(string(head)), "ref:"); ok {
			refs = append(refs, filepath.Join(root, ".git", strings.TrimSpace(ref)))
		}
	}
	for _, f := range refs {
		if fi, err := os.Stat(f); err == nil && fi.ModTime().After(st.ModTime()) {
			return true
		}
	}
	return false
}

// logStamp is how every log filename here spells a time: local, YYYYMMDD-HHMMSS.
func logStamp(t time.Time) string { return t.Format("20060102-150405") }

// rotateLogs keeps the keep newest <prefix>-<stamp>.log in dir (the supervisors prune only their own).
func rotateLogs(dir, prefix string, keep int) {
	re := regexp.MustCompile(`^` + regexp.QuoteMeta(prefix) + `-\d{8}-\d{6}\.log$`)
	des, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type ent struct {
		path string
		mod  time.Time
	}
	var all []ent
	for _, d := range des {
		if re.MatchString(d.Name()) {
			if fi, err := d.Info(); err == nil {
				all = append(all, ent{filepath.Join(dir, d.Name()), fi.ModTime()})
			}
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].mod.After(all[j].mod) })
	for i := keep; i < len(all); i++ {
		_ = os.Remove(all[i].path)
	}
}

// runBuild builds the server binary in a checkout, teeing the output to the terminal AND
// logs/build-<stamp>.log (so `stackboard logs` shows a build in progress), and returns its exit code.
// One build per tree at a time — the lock is a ledger row, so a SIGKILLed build leaves no stale lock.
// The new binary is built beside the old one and renamed over it: never written into a running
// Mach-O's inode (the kernel kills a signed process whose pages change); on Windows the running .exe
// is renamed aside first.
func (c *cli) runBuild(root, reason string) int {
	if !isCheckout(root) {
		c.fail("no checkout to build in at " + root + " — an installed host is rebuilt from its source with `stackboard rebuild`")
	}
	for _, r := range ledger.Read(paths.Processes()) {
		if r.Kind == "build" && r.Root == root {
			age := (time.Now().UnixMilli() - r.StartedAt + 500) / 1000
			by := r.Reason
			if by == "" {
				by = "an unknown caller"
			}
			c.fail(fmt.Sprintf("a build is already running in %s — pid %d, started %ds ago by %s. Wait for it to finish; two at once corrupt each other's output.", root, r.PID, age, by))
		}
	}
	lock := ledger.RegisterProcess("build", ledger.Build{Root: root, Reason: reason})
	defer lock.Unregister()

	logs := paths.Logs(root)
	_ = os.MkdirAll(logs, 0o755)
	rotateLogs(logs, "build", 4)
	now := time.Now()
	logPath := filepath.Join(logs, "build-"+logStamp(now)+".log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		lf, _ = os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	}
	defer lf.Close()
	say := func(s string) { c.write(s); _, _ = io.WriteString(lf, s) }
	say("\n=== go build (" + reason + ") " + isoString(now) + " → " + logPath + " ===\n")

	out := builtBinary(root)
	tmp := fmt.Sprintf("%s.build-%d", out, os.Getpid())
	cmd := exec.Command("go", "build", "-o", tmp, "./cmd/stackboard")
	cmd.Dir = root
	cmd.Stdout, cmd.Stderr = io.MultiWriter(c.out, lf), io.MultiWriter(c.errw, lf)
	code := 0
	if err := cmd.Start(); err != nil {
		say("\n=== go build failed to spawn: " + err.Error() + " ===\n")
		return 1
	}
	lock.Update(ledger.Build{Root: root, Reason: reason, WorkerPID: cmd.Process.Pid})
	if err := cmd.Wait(); err != nil {
		code = cmd.ProcessState.ExitCode()
		if code <= 0 {
			code = 1
		}
	}
	if code == 0 {
		if runtime.GOOS == "windows" {
			_ = os.Remove(out + ".old")
			_ = os.Rename(out, out+".old")
		}
		if err := os.Rename(tmp, out); err != nil {
			say("\n=== could not install the build: " + err.Error() + " ===\n")
			code = 1
		}
	}
	_ = os.Remove(tmp)
	say("\n=== go build exited code=" + itoa(code) + " at " + isoString(time.Now()) + " ===\n")
	return code
}

// ── logs ──────────────────────────────────────────────────────────────────

var serverLogRe = regexp.MustCompile(`^(dev|prod|build)-\d{8}-\d{6}\.log$`)

// latestServerLog is the newest dev-/prod-/build- log by mtime — build- included, so `logs` rolls over
// to a build in progress and on to the prod log once the bounced host writes its banner.
func latestServerLog(dir string) string {
	des, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best, bestMod := "", time.Time{}
	for _, d := range des {
		if !serverLogRe.MatchString(d.Name()) {
			continue
		}
		if fi, err := d.Info(); err == nil && (best == "" || fi.ModTime().After(bestMod)) {
			best, bestMod = filepath.Join(dir, d.Name()), fi.ModTime()
		}
	}
	return best
}

// cmdLogs tails the latest server log: follows by default (rolling over to the new log a restart
// opens, so one `stackboard logs` survives any number of bounces); --no-follow prints --tail N and exits.
// ponytail: tail is done in-process (no `tail -F`, which Windows lacks) — a poll every 250 ms.
func (c *cli) cmdLogs() {
	dir := paths.Logs(c.root())
	file := latestServerLog(dir)
	if file == "" {
		c.fail("no server logs yet — start it: stackboard start")
	}
	n := 200
	if t := c.flag("tail"); truthy(t) {
		if v := jsNumber(t); v >= 0 {
			n = int(v)
		}
	}
	if c.on("no-follow") {
		c.log(c.dim(file))
		c.write(lastLines(file, n))
		return
	}
	c.log(c.dim(file + "  (following — rolls over on restart — Ctrl-C to stop)"))
	c.write(lastLines(file, n))
	off := fileSize(file)
	lastCheck := time.Now()
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, quitSignals...)
	defer signal.Stop(quit)
	for {
		select {
		case <-quit:
			return
		case <-time.After(250 * time.Millisecond):
		}
		if size := fileSize(file); size < off { // truncated: start over, as tail -F does
			off = 0
		}
		off = c.copyFrom(file, off)
		if time.Since(lastCheck) >= time.Second {
			lastCheck = time.Now()
			if latest := latestServerLog(dir); latest != "" && latest != file {
				file, off = latest, fileSize(latest)
				c.log(c.dim("\n── restarted — following " + file + " ──"))
			}
		}
	}
}

func fileSize(p string) int64 {
	fi, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// copyFrom writes p's bytes past off to stdout and returns the new offset.
func (c *cli) copyFrom(p string, off int64) int64 {
	f, err := os.Open(p)
	if err != nil {
		return off
	}
	defer f.Close()
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return off
	}
	n, _ := io.Copy(c.out, f)
	return off + n
}

// lastLines is `tail -n n`: the last n lines of p.
func lastLines(p string, n int) string {
	b, err := os.ReadFile(p)
	if err != nil || n == 0 {
		return ""
	}
	s := string(b)
	end := len(s)
	if strings.HasSuffix(s, "\n") {
		end--
	}
	count := 0
	for i := end - 1; i >= 0; i-- {
		if s[i] == '\n' {
			count++
			if count == n {
				return s[i+1:]
			}
		}
	}
	return s
}

// ── update / install ──────────────────────────────────────────────────────

// gitRev is HEAD's sha, "" on any failure — how update tells a pull moved.
func gitRev(root string) string {
	out, err := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// cmdUpdate pulls, rebuilds and restarts, then (macOS/Windows, not --dev, not --no-show) opens the
// desktop client so the upgrade lands in a usable app. tag (`stackboard update v1.0.40`) installs that
// release instead of the latest — how an installed app rolls back; a checkout rolls back with git.
func (c *cli) cmdUpdate(tag string) {
	root := c.root()
	if paths.IsBundle(root) {
		c.updateBundle(root, tag)
		return
	}
	if tag != "" {
		c.fail("a checkout runs its own source — `git checkout " + tag + "`, then `stackboard rebuild`")
	}
	before := gitRev(root)
	c.log(c.dim("pulling latest …"))
	pull := exec.Command("git", "-C", root, "pull", "--ff-only")
	pull.Stdout, pull.Stderr = c.out, c.errw
	if pull.Run() != nil {
		c.fail("git pull failed — resolve local changes / conflicts, then re-run `stackboard update`")
	}
	pulled := before == "" || before != gitRev(root)
	// Up to date is only "nothing to do" if the running build is current too.
	if !pulled && !(c.serverUp() && c.prodSupervisorRunning() && needsBuild(root)) {
		c.log(c.green("already up to date") + c.dim(" — nothing to do"))
		return
	}
	if !c.serverUp() {
		c.log(c.dim("server not running — starting it"))
		c.cmdStart()
	} else {
		if c.prodSupervisorRunning() {
			c.log(c.dim("rebuilding (go build) … (also in `stackboard logs`)"))
			if c.runBuild(root, "stackboard update") != 0 {
				c.fail("build failed — fix the errors above, then re-run `stackboard update`")
			}
		}
		c.cmdRestart()
	}
	c.log(c.green("updated."))
	if !c.on("dev") && !c.on("no-show") && (runtime.GOOS == "darwin" || runtime.GOOS == "windows") {
		c.cmdShow()
	}
}

// updateBundle: an installed bundle has no source to pull. On macOS it re-runs the latest release's
// installer (packaging/macos/install.sh) — quit the app, stop this host, replace the app, reopen it —
// detached, because the app or host that ran this CLI is what it replaces. A tag reaches the installer
// as STACKBOARD_VERSION, which downloads that release's DMG instead of the latest.
func (c *cli) updateBundle(root, tag string) {
	latest := "https://github.com/" + version.Repo + "/releases/latest"
	if runtime.GOOS != "darwin" {
		c.fail("this host came from a release — install the latest one: " + latest)
	}
	cmd := exec.Command("/bin/sh", "-c", "curl -fsSL "+latest+"/download/install.sh | sh")
	cmd.Env = append(os.Environ(), "STACKBOARD_VERSION="+tag) // an env var, never spliced into the shell line
	logs := paths.Logs(root)
	log := filepath.Join(logs, "update.log")
	if os.MkdirAll(logs, 0o755) == nil {
		if f, err := os.Create(log); err == nil {
			defer f.Close()
			cmd.Stdout, cmd.Stderr = f, f
		}
	}
	detach(cmd)
	if err := cmd.Start(); err != nil {
		c.fail("the installer did not start: " + err.Error())
	}
	_ = cmd.Process.Release()
	release := "the latest release"
	if tag != "" {
		release = tag
	}
	c.log(c.green("updating") + c.dim(" — StackBoard quits, installs "+release+" and reopens (log: "+log+")"))
}

// splitterPackages are pip NAMES (PIL ships as pillow) for what scripts/split_icons.py imports.
var splitterPackages = []string{"pillow", "numpy", "scipy"}

// cmdInstall: the Go host has no dependency tree to install — a checkout builds its binary, an
// installed bundle has nothing to do — plus the one host prerequisite, the icon splitter's Python
// deps. The client toolchain half (Xcode, the pinned Flutter SDK) moved to the client repo.
func (c *cli) cmdInstall() {
	root := c.root()
	if isCheckout(root) {
		c.log(c.dim("building the host (go build) …"))
		if c.runBuild(root, "stackboard install") != 0 {
			c.fail("build failed — see the output above")
		}
		c.log(c.green("host built."))
	}
	c.ensurePythonSplitterDeps()
	c.log(c.dim("start the host: ") + c.bold("stackboard start") + c.dim("   ·   open the app: ") + c.bold("stackboard show"))
}
