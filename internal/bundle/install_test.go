package bundle

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// The way onto PATH a bundle carries: the launcher template, scripts/install-cli.sh that renders it,
// the .cmd the Windows MSI installs, and packaging/macos/install.sh, the one-line app install. The
// board's agents (BBot, a task's own session) drive it THROUGH `stackboard`, so a packaged machine without it
// loses an autonomous path with no error a human ever sees. The render runs for real against a fake
// bundle in a temp dir — no network, no build, nothing installed on this machine.

func repoFile(t *testing.T, rel string) string {
	t.Helper()
	wd, _ := os.Getwd()
	root, err := ModuleRoot(wd)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// code is the lines that run: comments and blanks are prose, the shebang is kept.
func code(text string) string {
	var out []string
	for i, l := range strings.Split(text, "\n") {
		if t := strings.TrimSpace(l); t != "" && (!strings.HasPrefix(t, "#") || (i == 0 && strings.HasPrefix(l, "#!"))) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// shq is install-cli.sh's quote(), mirrored: '…' makes any path one shell word.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func TestLauncherTemplate(t *testing.T) {
	tpl := repoFile(t, Launchers[0])
	// One exec of the bundled binary, never an interpreter from PATH: the installed launcher runs where
	// nothing a developer installed is found.
	if got := code(tpl); got != `#!/bin/sh`+"\nexec '@EXEC@' \"$@\"" {
		t.Fatalf("the launcher is one exec — anything more is logic to keep in sync with the CLI:\n%s", got)
	}
	// A placeholder in one file and not the other ships a launcher with a literal @TOKEN@ in it.
	set := func(ms [][]string) []string {
		seen := map[string]bool{}
		for _, m := range ms {
			seen[m[len(m)-1]] = true
		}
		var out []string
		for k := range seen {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	declared := set(regexp.MustCompile(`@[A-Z_]+@`).FindAllStringSubmatch(tpl, -1))
	substituted := set(regexp.MustCompile(`s\|(@[A-Z_]+@)\|`).FindAllStringSubmatch(repoFile(t, "scripts/install-cli.sh"), -1))
	if len(declared) == 0 || strings.Join(declared, ",") != strings.Join(substituted, ",") {
		t.Fatalf("template declares %v, install-cli.sh substitutes %v", declared, substituted)
	}
}

func TestWindowsLauncher(t *testing.T) {
	// The bundle's own binary, from beside the launcher (the MSI puts host\ there), argv passed on.
	want := `"%~dp0host\bin\` + ExecName("windows") + `" %*`
	if !strings.Contains(repoFile(t, Launchers[1]), want) {
		t.Fatalf("stackboard.cmd must run %s", want)
	}
}

// fakeBundle is a bundle in every respect install-cli.sh reads: the real manifest format, a script
// standing in for the binary (body is what it runs — the post-install probe runs it), the template.
func fakeBundle(t *testing.T, root, body string) {
	t.Helper()
	m := BuildManifest("darwin", "arm64", "c", "t", "/src")
	for rel, b := range map[string]string{
		"bundle.json":            string(m.JSON()),
		m.Exec:                   "#!/bin/sh\n" + body + "\n",
		"scripts/install-cli.sh": repoFile(t, "scripts/install-cli.sh"),
		Launchers[0]:             repoFile(t, Launchers[0]),
	} {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(b), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInstallCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a POSIX shell script")
	}
	// Every character that means something to sed's replacement (& \), its delimiter (|) or the
	// launcher's shell (' " $ `), in one volume name nobody would look at twice.
	hostile := `Work & Home \ q"uote 'apos' A|B $V ` + "`tick`"
	tmp := t.TempDir()
	bundle := filepath.Join(tmp, hostile, "host")
	fakeBundle(t, bundle, `echo "argv: $*"`)
	dest := filepath.Join(tmp, "bin")
	_ = os.Mkdir(dest, 0o755)
	installer := filepath.Join(bundle, "scripts", "install-cli.sh")
	out, err := exec.Command("sh", installer, bundle, dest).CombinedOutput()
	if err != nil || !strings.HasPrefix(string(out), "installed ") {
		t.Fatalf("%v: %s", err, out)
	}
	launcher := filepath.Join(dest, "stackboard")
	st, _ := os.Stat(launcher)
	b, _ := os.ReadFile(launcher)
	exe := bundle + "/" + BuildManifest("darwin", "arm64", "", "", "").Exec
	// Absolute, because /usr/local/bin has nothing around it; quoted, because three escaping layers meet.
	if st.Mode().Perm() != 0o755 || code(string(b)) != "#!/bin/sh\nexec "+shq(exe)+` "$@"` {
		t.Fatalf("%v\n%s", st.Mode(), b)
	}
	if got, err := exec.Command(launcher, "task", "list", "--json").Output(); err != nil || strings.TrimSpace(string(got)) != "argv: task list --json" {
		t.Fatalf("%v %q", err, got)
	}
	if out, err := exec.Command("sh", installer, tmp, dest).CombinedOutput(); err == nil || !strings.Contains(string(out), "not a host bundle") {
		t.Fatalf("a directory that is not a bundle: %v %s", err, out)
	}

	// A launcher that fails its own probe is removed again: the app reads the file's mere EXISTENCE as
	// "installed", so a broken one left behind would suppress its offer for good.
	bad := filepath.Join(tmp, "bad")
	fakeBundle(t, bad, "exit 1")
	dest2 := filepath.Join(tmp, "bin2")
	_ = os.Mkdir(dest2, 0o755)
	if out, err := exec.Command("sh", filepath.Join(bad, "scripts", "install-cli.sh"), bad, dest2).CombinedOutput(); err == nil || !strings.Contains(string(out), "did not run") {
		t.Fatalf("%v %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dest2, "stackboard")); err == nil {
		t.Fatal("the broken launcher was left behind")
	}
}

// The README's `sudo install` one-liner is the alternative for someone who will not run a script: it
// has to install the same file, in the same mode, to the same directory.
func TestReadmeOneLinerAgreesWithInstaller(t *testing.T) {
	readme, installer := repoFile(t, "README.md"), repoFile(t, "scripts/install-cli.sh")
	line := regexp.MustCompile(`(?m)^\s*sudo install .*stackboard-launcher.*$`).FindString(readme)
	if !strings.Contains(line, "-m 755") || !regexp.MustCompile(`/usr/local/bin/stackboard\b`).MatchString(line) {
		t.Fatalf("README.md's one-liner %q", line)
	}
	if !strings.Contains(installer, "install -m 755") || !strings.Contains(installer, "STACKBOARD_CLI_DEST:-/usr/local/bin") || !strings.Contains(readme, "scripts/install-cli.sh") {
		t.Fatal("install-cli.sh and the README disagree")
	}
}

// install.sh is a release asset of THIS repo — public, so an anonymous curl reads it — and an update
// stops the old host through the binary its bundle.json names.
func TestInstallScript(t *testing.T) {
	s := repoFile(t, "packaging/macos/install.sh")
	repo := regexp.MustCompile(`STACKBOARD_REPO:-([^}]+)}`).FindStringSubmatch(s)
	if repo == nil || repo[1] != "Ppvnx/StackBoard_Server" ||
		!strings.Contains(s, "curl -fsSL https://github.com/"+repo[1]+"/releases/latest/download/install.sh | sh") {
		t.Fatalf("install.sh must download from, and name, this repo's releases: %v", repo)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if out, err := exec.Command("sh", "-n", "-c", s).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v %s", err, out)
	}
	line := regexp.MustCompile(`(?m)^EXEC=\$\(sed .*$`).FindString(s)
	host := t.TempDir()
	m := BuildManifest("darwin", "arm64", "c", "t", "/src")
	_ = os.WriteFile(filepath.Join(host, "bundle.json"), m.JSON(), 0o644)
	got, err := exec.Command("sh", "-c", `HOST="$1"; `+line+`; printf %s "$EXEC"`, "sh", host).Output()
	if line == "" || err != nil || string(got) != m.Exec {
		t.Fatalf("the update path reads exec %q from bundle.json (%v), want %q", got, err, m.Exec)
	}
}

// An update stops this Mac's host; the relaunched app starts one only when its window shows THIS
// Mac's host, and the one selection every window shares may be another Mac's — so the installer
// starts a host it stopped again, from the new bundle, before the app opens (2026-12-16: twice the
// host stayed down after an update). The whole script runs in a sandbox HOME; every command that
// would reach the network, a disk image, the running app or the real host is a stub on PATH.
func TestInstallScriptRestartsTheHostItStopped(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("install.sh runs on an Apple Silicon Mac only")
	}
	script := repoFile(t, "packaging/macos/install.sh")
	// Never /Applications: the sandbox's ~/Applications holds the app being updated.
	script = strings.NewReplacer("=/Applications", `="$HOME/Applications`+`"`, " /Applications", ` "$HOME/Applications"`).Replace(script)
	if strings.Contains(code(script), "=/Applications") {
		t.Fatal("the sandboxed script still names /Applications")
	}
	m := BuildManifest("darwin", "arm64", "c", "t", "/src")
	for _, up := range []bool{true, false} {
		home := t.TempDir()
		log := filepath.Join(home, "calls.log")
		app := func(dir, who string) {
			host := filepath.Join(dir, "StackBoard.app", "Contents", "Resources", "host")
			_ = os.MkdirAll(filepath.Dir(filepath.Join(host, m.Exec)), 0o755)
			_ = os.WriteFile(filepath.Join(host, "bundle.json"), m.JSON(), 0o644)
			_ = os.WriteFile(filepath.Join(host, m.Exec), []byte("#!/bin/sh\necho \""+who+" $*\" >> \""+log+"\"\n"), 0o755)
		}
		app(filepath.Join(home, "Applications"), "old")
		app(filepath.Join(home, "dmg"), "new")
		stubs := filepath.Join(home, "stubs")
		_ = os.MkdirAll(stubs, 0o755)
		probe := "7" // curl: couldn't connect
		if up {
			probe = "0"
		}
		for name, body := range map[string]string{
			"curl":         `case "$*" in *localhost:8442*) exit ` + probe + ` ;; esac`,
			"hdiutil":      `[ "$1" = attach ] || exit 0; while [ "$1" != -mountpoint ]; do shift; done; mkdir -p "$2"; cp -R "` + filepath.Join(home, "dmg", "StackBoard.app") + `" "$2/"`,
			"osascript":    `:`,
			"xcode-select": `:`,
			"gh":           `:`, "jq": `:`, "claude": `:`,
			"open": `echo "open $*" >> "` + log + `"`,
		} {
			_ = os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755)
		}
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+stubs+":/usr/bin:/bin")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("up=%v: install.sh: %v\n%s", up, err, out)
		}
		b, _ := os.ReadFile(log)
		want := "old stop\nopen " + filepath.Join(home, "Applications", "StackBoard.app") + "\n"
		if up {
			want = "old stop\nnew start --https\nopen " + filepath.Join(home, "Applications", "StackBoard.app") + "\n"
		}
		if string(b) != want {
			t.Errorf("host up before the update = %v: calls\n%s\nwant\n%s", up, b, want)
		}
	}
}
