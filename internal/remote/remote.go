// Package remote stages what a Claude session on an ssh host needs to behave like a local one
// (lib/remote_runtime.ts): the runtime bundle (the hook files and a stackboard binary for the remote's
// OS/arch) synced by content hash, the per-session settings file, dropped files, the one-time bypass
// and folder-trust seeds, the remote resume decision, and the LOCAL Playwright MCP a remote session's
// browser opens through. Runtime() hands it to the PTY host as pty.StartDeps.Remote.
//
// The bundle carries the binary itself (BinaryFor: this one, or one built for the remote's platform),
// so a remote session reaches the host exactly as a local one does — `stackboard hook post` and
// `stackboard mcp agent-state` through the reverse tunnel; the pushed --settings file and the
// --mcp-config are re-pointed at the remote's copy (remoteSettings, pty.RemoteRuntime.Bin).
package remote

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/assets"
	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/ssh"
)

// Deps are what the runtime reads from other subsystems. Every one is optional.
type Deps struct {
	// Bundle overrides the tree shipped to a remote host (hooks/… is taken from it). nil: the
	// embedded runtime.
	Bundle fs.FS
	// Binary is the stackboard binary for a remote's goos/goarch, shipped as BinFile. nil: BinaryFor.
	Binary func(goos, goarch string) (string, error)
	// PlaywrightEnv is lib/playwright_login playwrightSharedLoginEnv — the browser opens HERE, so it
	// shares the local agents' login. nil: none.
	PlaywrightEnv func() map[string]string
}

// files is the bundle for goos/goarch: Bundle's, else every embedded runtime file — plus the binary.
func (d Deps) files(goos, goarch string) ([]file, error) {
	var out []file
	if d.Bundle != nil {
		var err error
		if out, err = bundleFiles(d.Bundle); err != nil {
			return nil, err
		}
	} else {
		for _, f := range assets.Files() {
			out = append(out, file{f.Rel, f.Data, f.Mode})
		}
	}
	binaryFor := d.Binary
	if binaryFor == nil {
		binaryFor = BinaryFor
	}
	bin, err := binaryFor(goos, goarch)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		return nil, fmt.Errorf("remote runtime bundle: %w", err)
	}
	out = append(out, file{BinFile, data, 0o755})
	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
	return out, nil
}

type file struct {
	rel  string
	data []byte
	mode fs.FileMode
}

// bundleFiles reads the bundle: every file under hooks/.
func bundleFiles(b fs.FS) ([]file, error) {
	var out []file
	read := func(rel string) error {
		data, err := fs.ReadFile(b, rel)
		if err != nil {
			return err
		}
		mode := fs.FileMode(0o644)
		if st, err := fs.Stat(b, rel); err == nil && st.Mode().Perm()&0o111 != 0 {
			mode = 0o755
		}
		out = append(out, file{rel, data, mode})
		return nil
	}
	err := fs.WalkDir(b, "hooks", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		return read(p)
	})
	if err != nil {
		return nil, fmt.Errorf("remote runtime bundle: %w", err)
	}
	return out, nil
}

// bundleHash is sha256 over the sorted (rel + NUL + content + NUL), first 16 hex characters.
// ponytail: TS sorted with localeCompare, Go by bytes — a host synced by the other side re-syncs
// once, which is the whole cost.
func bundleHash(files []file) string {
	h := sha256.New()
	for _, f := range files {
		h.Write([]byte(f.rel))
		h.Write([]byte{0})
		h.Write(f.data)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// tarGz is files as a gzipped tarball, rooted where they land.
func tarGz(files []file) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	dirs := map[string]bool{}
	for _, f := range files {
		for d := path.Dir(f.rel); d != "." && !dirs[d]; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	names := make([]string, 0, len(dirs))
	for d := range dirs {
		names = append(names, d)
	}
	sort.Strings(names) // a parent before its children
	for _, d := range names {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d + "/", Mode: 0o755, ModTime: time.Now()}); err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: f.rel, Mode: int64(f.mode), Size: int64(len(f.data)), ModTime: time.Now()}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// sshIn runs command on host with stdin as its input (tar | ssh tar -x, cat > file).
func sshIn(host, command string, stdin []byte, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", append(git.SSHOpts(), host, command)...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if s := strings.TrimSpace(stderr.String()); s != "" {
			return fmt.Errorf("ssh %s failed: %s", host, s)
		}
		return fmt.Errorf("ssh %s failed: %w", host, err)
	}
	return nil
}

// Paths is where a host's runtime pieces live.
type Paths struct {
	RuntimeDir, HooksDir string
	Bin                  string // the stackboard binary there: hooks, statusline and MCP server
}

var (
	mu       sync.Mutex
	synced   = map[string]string{} // host → bundle hash pushed this process
	bypassed = map[string]bool{}   // hosts whose ~/.claude/settings.json is seeded
)

// Sync makes the bundle present and current on host. Cheap on the hot path: skipped when this
// process already pushed that hash, or when the remote's .bundle-hash matches; otherwise one
// `tar | ssh tar -x` over the multiplexed connection.
func (d Deps) Sync(host string) (Paths, error) {
	dir, err := ssh.RuntimeDir(host)
	if err != nil {
		return Paths{}, err
	}
	goos, goarch, err := Platform(host)
	if err != nil {
		return Paths{}, err
	}
	p := Paths{RuntimeDir: dir, HooksDir: dir + "/hooks", Bin: dir + "/" + BinFile}
	files, err := d.files(goos, goarch)
	if err != nil {
		return Paths{}, err
	}
	hash := bundleHash(files)
	mu.Lock()
	done := synced[host] == hash
	mu.Unlock()
	if done {
		return p, nil
	}
	marker := dir + "/.bundle-hash"
	if out, err := git.RunRemote(host, "cat "+git.ShellQuote(marker)+" 2>/dev/null || true", 0); err == nil && strings.TrimSpace(out) == hash {
		mu.Lock()
		synced[host] = hash
		mu.Unlock()
		return p, nil
	}
	tgz, err := tarGz(files)
	if err != nil {
		return Paths{}, err
	}
	q := git.ShellQuote(dir)
	if err := sshIn(host, "mkdir -p "+q+" && tar -C "+q+" -xzf - && printf %s "+git.ShellQuote(hash)+" > "+git.ShellQuote(marker), tgz, 5*time.Minute); err != nil {
		return Paths{}, err
	}
	mu.Lock()
	synced[host] = hash
	mu.Unlock()
	return p, nil
}

// PushSessionSettings writes the session's resolved --settings JSON to the remote and returns its
// path there; it varies with the launcher, so it is written fresh every spawn.
func PushSessionSettings(host, runtimeDir string, content []byte) (string, error) {
	p := runtimeDir + "/session-settings.json"
	return p, sshIn(host, "cat > "+git.ShellQuote(p), content, 30*time.Second)
}

// ── dropped files ────────────────────────────────────────────────────────────

const dropDir = ".stackboard-drops"

// File is one uploaded file headed for a remote session.
type File struct {
	Name string
	Data []byte
}

// nodeBase and nodeExt are node's path.basename / path.extname (a leading-dot name has no ext).
func nodeBase(p string) string {
	p = strings.TrimRight(p, "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func nodeExt(name string) string {
	i := strings.LastIndex(name, ".")
	if i <= 0 {
		return ""
	}
	return name[i:]
}

func uniqueName(taken map[string]bool, name string) string {
	if !taken[name] {
		return name
	}
	ext := nodeExt(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; i < 1000; i++ {
		if c := stem + "-" + strconv.Itoa(i) + ext; !taken[c] {
			return c
		}
	}
	return stem + "-" + strconv.FormatInt(time.Now().UnixMilli(), 10) + ext
}

// PushDroppedFiles lands files dropped onto a REMOTE session's terminal under its worktree's
// .stackboard-drops/ and returns their remote paths, for the client to type into the PTY. Names are
// sanitized and numeric-suffix-deduped against what the remote dir already holds; the dir is kept out
// of the repo's git status through its info/exclude.
func PushDroppedFiles(host, cwd string, files []File) ([]string, error) {
	remoteDir := cwd + "/" + dropDir
	entry := git.ShellQuote(dropDir + "/")
	qc := git.ShellQuote(cwd)
	exclude := strings.Join([]string{
		`f=$(git -C ` + qc + ` rev-parse --git-path info/exclude 2>/dev/null)`,
		`[ -n "$f" ]`,
		`{ case "$f" in /*) ;; *) f=` + qc + `/$f ;; esac; }`,
		`{ grep -qxF ` + entry + ` "$f" 2>/dev/null || { mkdir -p "$(dirname "$f")" && echo ` + entry + ` >> "$f"; }; }`,
	}, " && ")
	taken := map[string]bool{}
	if out, err := git.RunRemote(host, "{ "+exclude+"; } 2>/dev/null; ls -1 "+git.ShellQuote(remoteDir)+" 2>/dev/null || true", 0); err == nil {
		for _, n := range strings.Split(out, "\n") {
			if n = strings.TrimSpace(n); n != "" {
				taken[n] = true
			}
		}
	}
	var staged []file
	var remotePaths []string
	for _, f := range files {
		name := strings.NewReplacer("/", "_", `\`, "_").Replace(nodeBase(f.Name))
		if name == "" {
			name = "dropped"
		}
		name = uniqueName(taken, name)
		taken[name] = true
		staged = append(staged, file{dropDir + "/" + name, f.Data, 0o644})
		remotePaths = append(remotePaths, remoteDir+"/"+name)
	}
	tgz, err := tarGz(staged)
	if err != nil {
		return nil, err
	}
	if err := sshIn(host, "mkdir -p "+qc+" && tar -C "+qc+" -xzf -", tgz, 5*time.Minute); err != nil {
		return nil, err
	}
	return remotePaths, nil
}

// ── one-time seeds and the resume decision ───────────────────────────────────

// seed runs `stackboard remote-seed …` on host — the remote's copy of this binary, which Prepare has
// synced before a session there gets this far.
func seed(host string, args ...string) (string, error) {
	dir, err := ssh.RuntimeDir(host)
	if err != nil {
		return "", err
	}
	cmd := git.ShellQuote(dir+"/"+BinFile) + " remote-seed"
	for _, a := range args {
		cmd += " " + git.ShellQuote(a)
	}
	return git.RunRemote(host, cmd, 20*time.Second)
}

// EnsureBypassAccepted pre-accepts Claude's one-time "Bypass Permissions mode" warning on host (a
// local session gets it in its own --settings file; a fresh remote claude would stall on it, and the
// dialog's default is "No, exit"). Once per host per process; best-effort.
func EnsureBypassAccepted(host string) {
	mu.Lock()
	done := bypassed[host]
	mu.Unlock()
	if done {
		return
	}
	if _, err := seed(host, "bypass"); err != nil {
		log.Printf("[remote-runtime] bypass-warning seed failed on %s: %v", host, err)
		return
	}
	mu.Lock()
	bypassed[host] = true
	mu.Unlock()
}

// EnsureFolderTrust seeds Claude's folder trust for dirs on host (the local writer's semantics), and
// closes the file-changes side panel unless the setting wants it. Best-effort.
func EnsureFolderTrust(host string, dirs []string, diffPanel bool) {
	if len(dirs) == 0 {
		return
	}
	args := []string{"trust"}
	if diffPanel {
		args = append(args, "--diff-panel")
	}
	if _, err := seed(host, append(args, dirs...)...); err != nil {
		log.Printf("[remote-runtime] folder-trust seed failed on %s: %v", host, err)
	}
}

var sbResume = regexp.MustCompile(`SBRESUME:(fresh|resume)`)

// ResolveResume decides whether `claude --resume <title>` can be honored on host, healing the remote
// pool first (pty.ResolveLocalResume, run there) — a local scan sees nothing and would always say
// "fresh". Fail-safe: any ssh or parse
// trouble answers "resume", since a wrong "fresh" is the destructive outcome.
func ResolveResume(host, cwd, title string) string {
	out, err := seed(host, "resume", cwd, title)
	if err != nil {
		log.Printf("[remote-runtime] resume resolve failed on %s: %v", host, err)
		return "resume"
	}
	if m := sbResume.FindStringSubmatch(out); m != nil && m[1] == "fresh" {
		return "fresh"
	}
	return "resume"
}

// Seed is `stackboard remote-seed …`, what a remote host's copy of this binary runs for a session
// starting there, against that host's own home: `bypass` (skipDangerousModePermissionPrompt in
// ~/.claude/settings.json, keys kept), `trust [--diff-panel] <dir>…` (pty.EnsureClaudeFolderTrust) and
// `resume <cwd> <title>` (pty.ResolveLocalResume, printed as SBRESUME:<decision> so a login banner
// cannot pass for it).
func Seed(args []string, stdout, stderr io.Writer) int {
	switch {
	case len(args) == 1 && args[0] == "bypass":
		if err := seedBypass(filepath.Join(paths.Home(), ".claude", "settings.json")); err != nil {
			fmt.Fprintln(stderr, "stackboard remote-seed bypass:", err)
			return 1
		}
	case len(args) > 1 && args[0] == "trust":
		dirs, panel := args[1:], false
		if dirs[0] == "--diff-panel" {
			dirs, panel = dirs[1:], true
		}
		// The local writer leaves a missing file alone (claude has always run there); a fresh host has none.
		if p := filepath.Join(paths.Home(), ".claude.json"); !fileExists(p) {
			_ = os.WriteFile(p, []byte("{}"), 0o600)
		}
		pty.EnsureClaudeFolderTrust(dirs, panel)
	case len(args) == 3 && args[0] == "resume":
		fmt.Fprintf(stdout, "SBRESUME:%s\n", pty.ResolveLocalResume(args[1], args[2]))
	default:
		fmt.Fprintln(stderr, "usage: stackboard remote-seed bypass | trust [--diff-panel] <dir>… | resume <cwd> <title>")
		return 2
	}
	return 0
}

// seedBypass sets skipDangerousModePermissionPrompt in the settings file at p, every other key kept. A
// file that is not a JSON object is left alone.
func seedBypass(p string) error {
	cfg := settings.NewObj()
	if raw, err := os.ReadFile(p); err == nil {
		v, err := settings.Parse(raw)
		o, ok := v.(*settings.Obj)
		if err != nil || !ok {
			return fmt.Errorf("%s is not a JSON object — left alone", p)
		}
		cfg = o
	}
	if cfg.Get("skipDangerousModePermissionPrompt") == true {
		return nil
	}
	cfg.Set("skipDangerousModePermissionPrompt", true)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, settings.Stringify(cfg, "  "), 0o644)
}

// ── the local Playwright MCP ─────────────────────────────────────────────────

// PlaywrightPort is where the local Playwright MCP listens — and the port a remote's localhost
// reverse-tunnels back to.
const PlaywrightPort = 8931

var (
	pwMu   sync.Mutex
	pwProc *exec.Cmd
	pwHost string
)

func playwrightUp() bool {
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(PlaywrightPort), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

var hostnameLine = regexp.MustCompile(`(?m)^hostname\s+(\S+)`)

// sshHostname is the real hostname behind an ssh target (user@box, a config alias, an IP): `ssh -G`
// parses the config offline.
func sshHostname(target string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "ssh", "-G", target).Output(); err == nil {
		if m := hostnameLine.FindSubmatch(out); m != nil {
			return string(m[1])
		}
	}
	if i := strings.Index(target, "@"); i > 0 {
		return target[i+1:]
	}
	return target
}

// EnsureLocalPlaywright runs @playwright/mcp LOCALLY in http mode for a remote session: a stdio entry
// would open its browser on the (display-less) remote, blind to this machine's localhost. The
// browser's localhost is mapped onto the remote host, so the agent's localhost:<port> reaches the app
// running there. Blocks (up to 30 s) until the port answers, so the remote claude's connect does not
// race npx's first-run download.
// ponytail: one shared server (one mapping) for all remote sessions, relaunched when the target host
// changes — per-host ports if concurrent agents on different hosts ever need it.
func (d Deps) EnsureLocalPlaywright(remoteHost string) {
	hostname := sshHostname(remoteHost)
	pwMu.Lock()
	if pwProc != nil && pwHost == hostname && playwrightUp() {
		pwMu.Unlock()
		return
	}
	if pwProc != nil && pwProc.Process != nil {
		_ = pwProc.Process.Kill()
	}
	// A survivor holding the port has an unknown mapping: clear it so the relaunch's mapping wins.
	_ = exec.Command("pkill", "-f", "@playwright/mcp.*--port "+strconv.Itoa(PlaywrightPort)).Run()
	pwHost = hostname
	cfg := filepath.Join(os.TempDir(), "stackboard-playwright-mcp.json")
	body := `{"browser":{"launchOptions":{"args":[` + jsonString("--host-resolver-rules=MAP localhost "+hostname) + `]}}}`
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		log.Printf("[playwright-mcp] config not written: %v", err)
	}
	// --host 127.0.0.1: a bare localhost binds IPv6-only on macOS, which a v4 tunnel hop would miss.
	cmd := exec.Command("npx", "@playwright/mcp@latest", "--port", strconv.Itoa(PlaywrightPort), "--host", "127.0.0.1", "--config", cfg)
	cmd.Env = os.Environ()
	if d.PlaywrightEnv != nil {
		for k, v := range d.PlaywrightEnv() {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	if err := cmd.Start(); err != nil {
		log.Printf("[playwright-mcp] local server did not start: %v", err)
		pwMu.Unlock()
		return
	}
	pwProc = cmd
	go func() {
		err := cmd.Wait()
		log.Printf("[playwright-mcp] local server exited (%v)", err)
		pwMu.Lock()
		if pwProc == cmd {
			pwProc = nil
		}
		pwMu.Unlock()
	}()
	pwMu.Unlock()
	for range 150 {
		if playwrightUp() {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	log.Printf("[playwright-mcp] local server not reachable after 30s — the remote session may need a /mcp reconnect")
}

func jsonString(s string) string { b, _ := json.Marshal(s); return string(b) }

// ── the PTY host's seam ──────────────────────────────────────────────────────

// Runtime is pty.StartDeps.Remote.
func (d Deps) Runtime() *pty.Remote {
	return &pty.Remote{
		Prepare: d.Prepare,
		Resume:  ResolveResume,
		Trust: func(host string, dirs []string, diffPanel bool) {
			// The bypass warning first, then folder trust: neither one-time dialog may block a session.
			EnsureBypassAccepted(host)
			EnsureFolderTrust(host, dirs, diffPanel)
		},
	}
}

// Prepare readies host for a Claude session: a preflight that fails fast with the repair to make
// (a missing claude would otherwise crash-loop as "command not found"), the reverse tunnel, the
// bundle, the local Playwright MCP when the session has a stdio one, and the hooks file pushed.
func (d Deps) Prepare(host, hooksFile string, playwright bool) (pty.RemoteRuntime, error) {
	if pf := ssh.RunPreflight(host); !pf.OK {
		return pty.RemoteRuntime{}, fmt.Errorf("remote host %s not ready: %s. Fix it in Settings → Repo Registry → Test connection.", host, pf.Error)
	}
	ssh.EnsureReverseTunnel(host, 0)
	p, err := d.Sync(host)
	if err != nil {
		return pty.RemoteRuntime{}, err
	}
	rt := pty.RemoteRuntime{HooksDir: p.HooksDir, Bin: p.Bin}
	if playwright {
		d.EnsureLocalPlaywright(host)
		ssh.EnsureReverseTunnel(host, PlaywrightPort)
		rt.PlaywrightURL = "http://localhost:" + strconv.Itoa(PlaywrightPort) + "/mcp"
	}
	if hooksFile != "" {
		content, err := os.ReadFile(hooksFile)
		if err != nil {
			return pty.RemoteRuntime{}, err
		}
		if rt.SettingsPath, err = PushSessionSettings(host, p.RuntimeDir, remoteSettings(content, p.Bin)); err != nil {
			return pty.RemoteRuntime{}, err
		}
	}
	return rt, nil
}

// remoteSettings re-points a session --settings file, resolved for THIS host, at the remote's runtime:
// every exec-form `<local binary> hook …` (the report hook, a Windows host's statusline) runs the
// remote's binary, bin. Anything else — every curl hook — is left as written. Unparseable content is
// pushed as it is.
func remoteSettings(content []byte, bin string) []byte {
	v, err := settings.Parse(content)
	cfg, ok := v.(*settings.Obj)
	if err != nil || !ok {
		return content
	}
	repoint := func(e *settings.Obj) {
		if args, _ := e.Get("args").([]any); len(args) > 0 && args[0] == "hook" {
			e.Set("command", bin)
		}
	}
	if sl, _ := cfg.Get("statusLine").(*settings.Obj); sl != nil {
		repoint(sl)
	}
	if hooks, _ := cfg.Get("hooks").(*settings.Obj); hooks != nil {
		for _, event := range hooks.Keys() {
			groups, _ := hooks.Get(event).([]any)
			for _, g := range groups {
				group, _ := g.(*settings.Obj)
				if group == nil {
					continue
				}
				entries, _ := group.Get("hooks").([]any)
				for _, x := range entries {
					if e, _ := x.(*settings.Obj); e != nil {
						repoint(e)
					}
				}
			}
		}
	}
	return settings.Stringify(cfg, "  ")
}
