// Package bundle is `stackboard bundle` (scripts/bundle-host.mjs): it stages dist/host — the host a
// machine with no toolchain runs — as the Go binary at bin/StackBoard Server, the Linux builds an ssh
// session runs (remote/), the session files it would otherwise materialise on boot, what puts the
// binary on PATH as `stackboard` (install-cli.sh and the launchers), and bundle.json, the marker and
// the layout. It also answers
// `stackboard version [--json]`, the client's preflight of a staged binary.
//
// An installed bundle is code-signed and never written into: paths sends a bundle's logs and certs
// to ~/.stackboard, and the hooks dir is staged here by the very function the boot materialises it
// with (internal/assets), so a bundle host finds every byte already in place and writes nothing.
package bundle

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/assets"
	"github.com/Ppvnx/StackBoard_Server/internal/procname"
)

const (
	// Name is bundle.json's name, and version --json's.
	Name = "stackboard-host"
	// Entry is the TypeScript CLI's place in a bundle. Kept in bundle.json, and accepted as a leading
	// argument (LegacyArgs), because the launcher an earlier install rendered into /usr/local/bin execs
	// `<nodeBin> <entry> "$@"` — and it outlives the app update that brings this binary.
	Entry = "cli/stackboard.mjs"
)

// Launchers put the bundled binary on PATH as `stackboard`, staged at these bundle-relative paths:
// the macOS template scripts/install-cli.sh renders into /usr/local/bin, and the .cmd the Windows MSI
// installs beside host\.
var Launchers = []string{"packaging/macos/stackboard-launcher", "packaging/windows/stackboard.cmd"}

// Manifest is bundle.json. Every field the TypeScript bundler wrote stays but `node` (there is no
// Node): the client finds a bundle by nodeBin + entry and, once updated, runs `<exec> <verb>`.
// Paths are bundle-relative, forward-slashed: a supervisor joins them onto wherever the bundle landed.
type Manifest struct {
	Name     string `json:"name"`
	Platform string `json:"platform"` // Node's naming: darwin, win32, linux
	Arch     string `json:"arch"`     // Node's naming: arm64, x64
	Commit   string `json:"commit"`
	BuiltAt  string `json:"builtAt"`
	// Source is the checkout it was staged from — what `stackboard rebuild` builds.
	Source  string `json:"source"`
	NodeBin string `json:"nodeBin"`
	Entry   string `json:"entry"`
	Exec    string `json:"exec"`
}

// ExecName is the binary's file name: the host's Activity Monitor name.
func ExecName(goos string) string {
	if goos == "windows" {
		return procname.HostProcessName + ".exe"
	}
	return procname.HostProcessName
}

// NodePlatform and NodeArch name a target the way bundle.json always has (process.platform/arch).
func NodePlatform(goos string) string {
	if goos == "windows" {
		return "win32"
	}
	return goos
}

func NodeArch(goarch string) string {
	if goarch == "amd64" {
		return "x64"
	}
	return goarch
}

// BuildManifest is buildManifest. Pure.
func BuildManifest(goos, goarch, commit, builtAt, source string) Manifest {
	bin := "bin/" + ExecName(goos)
	return Manifest{Name: Name, Platform: NodePlatform(goos), Arch: NodeArch(goarch), Commit: commit,
		BuiltAt: builtAt, Source: source, NodeBin: bin, Entry: Entry, Exec: bin}
}

// JSON is the manifest as written to disk: JSON.stringify(m, null, 2) + "\n".
func (m Manifest) JSON() []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(m)
	return b.Bytes()
}

// LegacyArgs drops a leading <bundle>/cli/stackboard.mjs, so `<binary> <entry> <verb> …` — what an
// installed launcher execs — is `<binary> <verb> …`.
func LegacyArgs(args []string) []string {
	if len(args) > 1 && strings.HasSuffix(strings.ReplaceAll(args[1], `\`, "/"), "/"+Entry) {
		return append(args[:1:1], args[2:]...)
	}
	return args
}

// ── version ──────────────────────────────────────────────────────────────────

// Info is `stackboard version --json`: the preflight a client runs on a staged binary before it
// trusts it with the host (it replaces running Node to see that its native addons load). That the
// binary executes at all — signed, not quarantined, the right OS and arch — is most of the answer.
type Info struct {
	Name     string `json:"name"`
	Commit   string `json:"commit"`
	Modified bool   `json:"modified"`
	Go       string `json:"go"`
	Platform string `json:"platform"`
	Arch     string `json:"arch"`
}

// Self is this binary's Info, from its build stamp ("unknown" commit for a build outside git).
func Self() Info {
	i := Info{Name: Name, Commit: "unknown", Go: runtime.Version(), Platform: NodePlatform(runtime.GOOS), Arch: NodeArch(runtime.GOARCH)}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				i.Commit = s.Value
			case "vcs.modified":
				i.Modified = s.Value == "true"
			}
		}
	}
	return i
}

// VersionMain is `stackboard version [--json]`.
func VersionMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print the build as JSON (the client's preflight)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	i := Self()
	if *asJSON {
		b, _ := json.Marshal(i)
		fmt.Fprintf(stdout, "%s\n", b)
		return 0
	}
	commit := i.Commit
	if len(commit) > 12 {
		commit = commit[:12]
	}
	if i.Modified {
		commit += "+dirty"
	}
	fmt.Fprintf(stdout, "stackboard %s (%s %s-%s)\n", commit, i.Go, i.Platform, i.Arch)
	return 0
}

// ── staging ──────────────────────────────────────────────────────────────────

// Options are a Stage's inputs. Source is the module root to build; Out defaults to <Source>/dist/host;
// GOOS/GOARCH default to this machine's. Binary, when set, is copied instead of building (--no-build).
type Options struct {
	Source, Out, GOOS, GOARCH, Binary string
	Now                               func() time.Time
	Log                               io.Writer
}

func (o *Options) logf(format string, a ...any) {
	if o.Log != nil {
		fmt.Fprintf(o.Log, "[bundle] "+format+"\n", a...)
	}
}

// Stage stages the bundle beside Out and swaps it in only once it is whole and has passed its gate,
// so a failed run never leaves half a host where a good one stood.
func Stage(o Options) (Manifest, error) {
	if o.GOOS == "" {
		o.GOOS = runtime.GOOS
	}
	if o.GOARCH == "" {
		o.GOARCH = runtime.GOARCH
	}
	if o.Out == "" {
		o.Out = filepath.Join(o.Source, "dist", "host")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	native := o.GOOS == runtime.GOOS && o.GOARCH == runtime.GOARCH
	if o.Binary != "" && !native {
		return Manifest{}, fmt.Errorf("--no-build copies this binary (%s/%s); it cannot stage %s/%s", runtime.GOOS, runtime.GOARCH, o.GOOS, o.GOARCH)
	}
	if err := os.MkdirAll(filepath.Dir(o.Out), 0o755); err != nil {
		return Manifest{}, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(o.Out), "."+filepath.Base(o.Out)+".staging-")
	if err != nil {
		return Manifest{}, err
	}
	defer os.RemoveAll(tmp) // gone after the swap; the debris of a failure otherwise
	bin := filepath.Join(tmp, "bin", ExecName(o.GOOS))
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return Manifest{}, err
	}

	if o.Binary != "" {
		o.logf("copying %s (--no-build)", o.Binary)
		if err := copyFile(o.Binary, bin); err != nil {
			return Manifest{}, err
		}
	} else {
		o.logf("go build ./cmd/stackboard (%s/%s)", o.GOOS, o.GOARCH)
		// -trimpath: the binary is shipped, and must not carry this machine's paths.
		cmd := exec.Command("go", "build", "-trimpath", "-o", bin, "./cmd/stackboard")
		cmd.Dir = o.Source
		cmd.Env = append(os.Environ(), "GOOS="+o.GOOS, "GOARCH="+o.GOARCH)
		if out, err := cmd.CombinedOutput(); err != nil {
			return Manifest{}, fmt.Errorf("go build: %v\n%s", err, out)
		}
		// The binary an ssh session on a Linux box runs (internal/remote BinaryFor): a bundle has no
		// toolchain to build one when the session starts.
		for _, arch := range []string{"amd64", "arm64"} {
			o.logf("go build ./cmd/stackboard (linux/%s, for remote sessions)", arch)
			cmd := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", filepath.Join(tmp, "remote", "stackboard-linux-"+arch), "./cmd/stackboard")
			cmd.Dir = o.Source
			cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
			if out, err := cmd.CombinedOutput(); err != nil {
				return Manifest{}, fmt.Errorf("go build linux/%s: %v\n%s", arch, err, out)
			}
		}
	}

	if _, err := assets.Materialize(filepath.Join(tmp, "hooks")); err != nil {
		return Manifest{}, err
	}
	// The asset generator the settings default names as <root>/scripts/… (imagen.sh, split_icons.py),
	// and install-cli.sh, which the app's "Install command-line tool" runs out of the bundle.
	if err := os.CopyFS(filepath.Join(tmp, "scripts"), os.DirFS(filepath.Join(o.Source, "scripts"))); err != nil {
		return Manifest{}, err
	}
	// The CLI launchers: the template install-cli.sh renders, and the one the Windows MSI installs.
	for _, rel := range Launchers {
		dst := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return Manifest{}, err
		}
		if err := copyFile(filepath.Join(o.Source, filepath.FromSlash(rel)), dst); err != nil {
			return Manifest{}, err
		}
	}

	if native {
		if err := Verify(bin); err != nil {
			return Manifest{}, err
		}
		o.logf("the staged binary answers version and its MCP server loads")
	} else {
		o.logf("cross build: the staged binary is not run here")
	}

	m := BuildManifest(o.GOOS, o.GOARCH, gitCommit(o.Source), o.Now().UTC().Format("2006-01-02T15:04:05.000Z"), o.Source)
	if err := os.WriteFile(filepath.Join(tmp, "bundle.json"), m.JSON(), 0o644); err != nil {
		return Manifest{}, err
	}

	if err := os.RemoveAll(o.Out); err != nil {
		return Manifest{}, err
	}
	if err := os.Rename(tmp, o.Out); err != nil {
		return Manifest{}, err
	}
	o.logf("done — %s", o.Out)
	o.logf("  commit %s (%s-%s)", m.Commit, m.Platform, m.Arch)
	o.logf("  start  %s start", filepath.Join(o.Out, filepath.FromSlash(m.Exec)))
	return m, nil
}

// Verify is the stage gate (verifyMcpServers): the staged binary must answer `version --json` as
// this host, and `mcp agent-state` with stdin CLOSED must exit 0 — a session whose MCP server fails
// to load loses every StackBoard tool while the board looks healthy, so refuse to ship it.
func Verify(bin string) error {
	out, err := exec.Command(bin, "version", "--json").Output()
	var i Info
	if err != nil || json.Unmarshal(out, &i) != nil || i.Name != Name {
		return fmt.Errorf("%s does not answer version --json (%v): %s", bin, err, out)
	}
	cmd := exec.Command(bin, "mcp", "agent-state")
	cmd.Stdin = nil // /dev/null: EOF at once
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s mcp agent-state exits %v — every session would lose its StackBoard tools\n%s", bin, err, firstLines(string(out), 4))
	}
	return nil
}

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o755)
}

// gitCommit is the source's HEAD; "unknown" for a tree with no git (the bundle is still valid).
func gitCommit(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

// ModuleRoot is the nearest directory at or above dir holding this module's go.mod: the tree `bundle`
// builds is the one you are standing in.
func ModuleRoot(dir string) (string, error) {
	for d := dir; ; d = filepath.Dir(d) {
		if b, err := os.ReadFile(filepath.Join(d, "go.mod")); err == nil && bytes.HasPrefix(bytes.TrimSpace(b), []byte("module github.com/Ppvnx/StackBoard_Server")) {
			return d, nil
		}
		if filepath.Dir(d) == d {
			return "", errors.New("not inside a StackBoard_Server checkout (no go.mod) — pass --no-build to stage this binary")
		}
	}
}

// Main is `stackboard bundle [--no-build] [--os darwin|windows|linux] [--arch arm64|amd64] [--out dir]`.
func Main(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bundle", flag.ContinueOnError)
	fs.SetOutput(stderr)
	noBuild := fs.Bool("no-build", false, "stage this binary instead of building one")
	goos := fs.String("os", runtime.GOOS, "target OS (darwin, windows, linux)")
	goarch := fs.String("arch", runtime.GOARCH, "target architecture (arm64, amd64)")
	out := fs.String("out", "", "where to stage (default <checkout>/dist/host)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	switch {
	case *goos != "darwin" && *goos != "windows" && *goos != "linux":
		fmt.Fprintf(stderr, "[bundle] unsupported os %q\n", *goos)
		return 2
	case *goarch != "arm64" && *goarch != "amd64":
		fmt.Fprintf(stderr, "[bundle] unsupported arch %q\n", *goarch)
		return 2
	}
	o := Options{Out: *out, GOOS: *goos, GOARCH: *goarch, Log: stdout}
	wd, _ := os.Getwd()
	root, err := ModuleRoot(wd)
	switch {
	case *noBuild:
		if o.Binary, err = os.Executable(); err != nil {
			fmt.Fprintf(stderr, "[bundle] %v\n", err)
			return 1
		}
		if root == "" {
			root = wd
		}
	case err != nil:
		fmt.Fprintf(stderr, "[bundle] %v\n", err)
		return 1
	}
	o.Source = root
	if o.Out == "" {
		o.Out = filepath.Join(root, "dist", "host")
	}
	if _, err := Stage(o); err != nil {
		fmt.Fprintf(stderr, "[bundle] %v\n", err)
		return 1
	}
	return 0
}
