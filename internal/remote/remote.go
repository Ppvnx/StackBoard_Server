// Package remote stages what a Claude session on an ssh host needs to behave like a local one
// (lib/remote_runtime.ts): the runtime bundle (the hook scripts and the dependency-free MCP server)
// synced by content hash, the per-session settings file, dropped files, the one-time bypass and
// folder-trust seeds, the remote resume decision, and the LOCAL Playwright MCP a remote session's
// browser opens through. Runtime() hands it to the PTY host as pty.StartDeps.Remote.
//
// The bundle is the JavaScript runtime (porting spec agent-driver, "Option A"): the local binary
// cannot run on the remote's OS/arch, so a remote session reaches the host through hooks/post-hook.mjs
// and mcp-servers/agent-state/server.standalone.mjs under the remote's own Node >= 18, both embedded
// in this binary (internal/assets). The pushed --settings file is re-pointed at them (remoteSettings).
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
	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
	"github.com/Ppvnx/StackBoard_Server/internal/ssh"
)

// Bundle paths, as they land under the runtime dir. post-hook.mjs imports ../lib/pr_actions.mjs,
// which resolves exactly there once both sit under it.
const (
	PrActionsFile = "lib/pr_actions.mjs"
	McpServerFile = "mcp-servers/agent-state/server.standalone.mjs"
)

// Deps are what the runtime reads from other subsystems. Every one is optional.
type Deps struct {
	// Bundle overrides the tree shipped to a remote host (hooks/…, lib/pr_actions.mjs and
	// mcp-servers/agent-state/server.standalone.mjs are taken from it). nil: the embedded runtime.
	Bundle fs.FS
	// PlaywrightEnv is lib/playwright_login playwrightSharedLoginEnv — the browser opens HERE, so it
	// shares the local agents' login. nil: none.
	PlaywrightEnv func() map[string]string
}

// files is the bundle: Bundle's, else every embedded runtime file.
func (d Deps) files() ([]file, error) {
	if d.Bundle != nil {
		return bundleFiles(d.Bundle)
	}
	var out []file
	for _, f := range assets.Files() {
		out = append(out, file{f.Rel, f.Data, f.Mode})
	}
	return out, nil
}

type file struct {
	rel  string
	data []byte
	mode fs.FileMode
}

// bundleFiles reads the bundle: every file under hooks/ plus the two named ones.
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
	for _, rel := range []string{PrActionsFile, McpServerFile} {
		if err := read(rel); err != nil {
			return nil, fmt.Errorf("remote runtime bundle: %w", err)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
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
	RuntimeDir, HooksDir, McpServerPath string
	// NodePath is a Node ≥ 18 for the MCP server, or "" when none was found (the bare `node` can be
	// v12 in the wild, which cannot even parse the server — and every stackboard tool dies there).
	NodePath string
}

var (
	mu       sync.Mutex
	synced   = map[string]string{} // host → bundle hash pushed this process
	nodeOf   = map[string]string{} // host → resolved Node ≥ 18 ("" = none); the answer is stable
	bypassed = map[string]bool{}   // hosts whose ~/.claude/settings.json is seeded
)

// nodeProbe gathers nvm installs, the login PATH's node and /usr/local/bin, keeping the highest
// major ≥ 18.
var nodeProbe = strings.Join([]string{
	`best=""; bestmaj=0;`,
	`for n in "$HOME"/.nvm/versions/node/*/bin/node "$(command -v node 2>/dev/null)" /usr/local/bin/node; do`,
	`  [ -x "$n" ] || continue;`,
	`  v=$("$n" -v 2>/dev/null) || continue;`,
	`  v=${v#v}; maj=${v%%.*};`,
	`  case "$maj" in ""|*[!0-9]*) continue;; esac;`,
	`  if [ "$maj" -ge 18 ] && [ "$maj" -gt "$bestmaj" ]; then bestmaj="$maj"; best="$n"; fi;`,
	`done;`,
	`printf "SBNODE:%s\n" "$best"`,
}, " ")

var sbNode = regexp.MustCompile(`SBNODE:(\S+)`)

func resolveNode(host string) string {
	mu.Lock()
	v, ok := nodeOf[host]
	mu.Unlock()
	if ok {
		return v
	}
	out, err := ssh.RunRemoteLogin(host, nodeProbe, 20*time.Second)
	if err != nil {
		log.Printf("[remote-runtime] node probe failed on %s: %v", host, err)
	}
	if m := sbNode.FindStringSubmatch(out); m != nil {
		v = m[1]
	}
	if v == "" {
		log.Printf("[remote-runtime] no Node >=18 found on %s — the stackboard MCP server needs global fetch, so ALL its tools (mark_*, finalize_prd, finish_review_round, pastebin, slack, jira) will be unavailable there. Install a modern node (e.g. nvm install --lts).", host)
	}
	mu.Lock()
	nodeOf[host] = v
	mu.Unlock()
	return v
}

// Sync makes the bundle present and current on host. Cheap on the hot path: skipped when this
// process already pushed that hash, or when the remote's .bundle-hash matches; otherwise one
// `tar | ssh tar -x` over the multiplexed connection.
func (d Deps) Sync(host string) (Paths, error) {
	dir, err := ssh.RuntimeDir(host)
	if err != nil {
		return Paths{}, err
	}
	p := Paths{RuntimeDir: dir, HooksDir: dir + "/hooks", McpServerPath: dir + "/" + McpServerFile, NodePath: resolveNode(host)}
	files, err := d.files()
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

func nodeE(host, script string, args ...string) (string, error) {
	cmd := "node -e " + git.ShellQuote(script)
	for _, a := range args {
		cmd += " " + git.ShellQuote(a)
	}
	return ssh.RunRemoteLogin(host, cmd, 20*time.Second)
}

// bypassScript sets skipDangerousModePermissionPrompt in the remote ~/.claude/settings.json, keys kept.
const bypassScript = "const fs=require('fs'),os=require('os'),path=require('path');" +
	"const p=path.join(os.homedir(),'.claude','settings.json');" +
	"let c={};try{c=JSON.parse(fs.readFileSync(p,'utf8'))}catch{}" +
	"if(c.skipDangerousModePermissionPrompt!==true){" +
	"c.skipDangerousModePermissionPrompt=true;" +
	"fs.mkdirSync(path.dirname(p),{recursive:true});" +
	"fs.writeFileSync(p,JSON.stringify(c,null,2));}"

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
	// Login shell so `node` resolves on the user's PATH (a non-login shell silently missed it).
	if _, err := nodeE(host, bypassScript); err != nil {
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
	b, _ := json.Marshal(dirs)
	panel := "c.diffSidebarOpen=false;"
	if diffPanel {
		panel = ""
	}
	script := "const fs=require('fs'),os=require('os'),path=require('path');" +
		"const p=path.join(os.homedir(),'.claude.json');" +
		"let c={};try{c=JSON.parse(fs.readFileSync(p,'utf8'))}catch{}" +
		"c.projects=c.projects||{};" +
		"for(const d of " + string(b) + "){c.projects[d]=c.projects[d]||{};c.projects[d].hasTrustDialogAccepted=true;}" +
		panel +
		"fs.writeFileSync(p,JSON.stringify(c,null,2));"
	if _, err := nodeE(host, script); err != nil {
		log.Printf("[remote-runtime] folder-trust seed failed on %s: %v", host, err)
	}
}

// resumeScript mirrors pty.ResolveLocalResume on the remote's own pool: 0 holders of the title →
// fresh; 1 → resume; >1 → keep the newest, archive the rest to <title>-cleared-<stamp>, resume. Keep
// the two in sync. It prints SBRESUME:<d> on its own line so a login banner cannot pass for it.
const resumeScript = "const fs=require('fs'),os=require('os'),path=require('path');" +
	"const cwd=process.argv[1],title=process.argv[2];" +
	"const dir=path.join(os.homedir(),'.claude','projects',cwd.replace(/[/.]/g,'-'));" +
	"function lt(t){let r=null;for(const ln of t.split('\\n')){if(ln.indexOf('\"customTitle\"')<0)continue;try{const o=JSON.parse(ln);if(o&&o.type==='custom-title'&&typeof o.customTitle==='string')r=o.customTitle}catch{}}return r}" +
	"function cur(p){const W=262144;let fd;try{fd=fs.openSync(p,'r')}catch{return null}let s=0,t=null;try{s=fs.fstatSync(fd).size;const st=Math.max(0,s-W),len=s-st,b=Buffer.allocUnsafe(len);let o=0;while(o<len){const n=fs.readSync(fd,b,o,len-o,st+o);if(n<=0)break;o+=n}t=lt(b.subarray(0,o).toString('utf8'))}catch{return null}finally{fs.closeSync(fd)}if(t===null&&s>W){try{t=lt(fs.readFileSync(p,'utf8'))}catch{}}return t}" +
	"let es;try{es=fs.readdirSync(dir)}catch{console.log('SBRESUME:fresh');process.exit(0)}" +
	"const hs=[];for(const n of es){if(!n.endsWith('.jsonl'))continue;const p=path.join(dir,n);let m;try{m=fs.statSync(p).mtimeMs}catch{continue}if(cur(p)!==title)continue;hs.push({p,u:n.slice(0,-6),m})}" +
	"if(hs.length===0){console.log('SBRESUME:fresh');process.exit(0)}" +
	"if(hs.length===1){console.log('SBRESUME:resume');process.exit(0)}" +
	"hs.sort((a,b)=>b.m-a.m);" +
	"const d=new Date(),P=n=>String(n).padStart(2,'0');" +
	"const stamp=`${d.getFullYear()}${P(d.getMonth()+1)}${P(d.getDate())}:${P(d.getHours())}${P(d.getMinutes())}${P(d.getSeconds())}`;" +
	"for(const h of hs.slice(1)){try{fs.appendFileSync(h.p,JSON.stringify({type:'custom-title',customTitle:`${title}-cleared-${stamp}`,sessionId:h.u})+'\\n')}catch{}}" +
	"console.log('SBRESUME:resume');"

var sbResume = regexp.MustCompile(`SBRESUME:(fresh|resume)`)

// ResolveResume decides whether `claude --resume <title>` can be honored on host, healing the remote
// pool first — a local scan sees nothing and would always say "fresh". Fail-safe: any ssh or parse
// trouble answers "resume", since a wrong "fresh" is the destructive outcome.
func ResolveResume(host, cwd, title string) string {
	out, err := nodeE(host, resumeScript, cwd, title)
	if err != nil {
		log.Printf("[remote-runtime] resume resolve failed on %s: %v", host, err)
		return "resume"
	}
	if m := sbResume.FindStringSubmatch(out); m != nil && m[1] == "fresh" {
		return "fresh"
	}
	return "resume"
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
	node := p.NodePath
	if node == "" {
		node = "node" // none >= 18 found: the box's own, and the probe has logged what that costs
	}
	rt := pty.RemoteRuntime{HooksDir: p.HooksDir, McpServerPath: p.McpServerPath, NodePath: node}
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
		if rt.SettingsPath, err = PushSessionSettings(host, p.RuntimeDir, remoteSettings(content, p.HooksDir, node)); err != nil {
			return pty.RemoteRuntime{}, err
		}
	}
	return rt, nil
}

// remoteSettings re-points a session --settings file, resolved for THIS host, at the remote's runtime:
// the exec-form report hook `<local binary> hook post <url> [--retry-refused]` runs as
// `<node> <hooks dir>/post-hook.mjs <url> [--retry-refused]` there (the same transport, failing closed
// the same way — the local binary does not exist on the remote), and an exec-form statusline (a
// Windows host's) names the remote's copy. Anything else — every curl hook — is left as written.
// Unparseable content is pushed as it is.
func remoteSettings(content []byte, hooksDir, node string) []byte {
	v, err := settings.Parse(content)
	cfg, ok := v.(*settings.Obj)
	if err != nil || !ok {
		return content
	}
	repoint := func(e *settings.Obj) {
		args, _ := e.Get("args").([]any)
		a := make([]string, len(args))
		for i, x := range args {
			a[i], _ = x.(string)
		}
		switch {
		case len(a) >= 3 && a[0] == "hook" && a[1] == "post":
			out := []any{hooksDir + "/post-hook.mjs"}
			for _, x := range a[2:] {
				out = append(out, x)
			}
			e.Set("command", node).Set("args", out)
		case len(a) == 1 && path.Base(filepath.ToSlash(a[0])) == "statusline-command.mjs":
			e.Set("command", node).Set("args", []any{hooksDir + "/statusline-command.mjs"})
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
