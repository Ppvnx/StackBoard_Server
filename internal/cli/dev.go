package cli

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The dev verbs, mapped onto this repository (docs/port/realtime-cli-packaging.md §11): the Node/Next
// ones become their Go equivalents, and the Flutter ones — the client, its packaging, its release —
// moved to the client repo with flutter_client/, whose cli/stackboard they are handed to when a
// client checkout is found (clientCheckout). Like the TS CLI they act on the tree you are STANDING IN
// (git's toplevel), not the one the binary lives in.

// gitToplevel is the git checkout around the working directory ("" outside one).
func gitToplevel() string {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// devRoot is the checkout around the working directory, else the one this binary runs from.
func (c *cli) devRoot() string {
	if r := gitToplevel(); r != "" && isCheckout(r) {
		return r
	}
	return c.root()
}

// movedToClient are the verbs that build, package or drive the Flutter client.
var movedToClient = map[string]bool{"flutter": true, "fl": true, "package": true, "ios-release": true}

// isClientCheckout: dir is a checkout of the client repo (Ppvnx/StackBoard_Client).
func isClientCheckout(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "flutter_client", "pubspec.yaml"))
	return dir != "" && err == nil
}

// clientCheckout is where the client's verbs run: $STACKBOARD_CLIENT, else the checkout you are
// standing in, else one beside this server's root — the first that is a client checkout, "" for none.
func (c *cli) clientCheckout() string {
	parent := filepath.Dir(c.root())
	for _, d := range []string{c.env("STACKBOARD_CLIENT"), gitToplevel(), filepath.Join(parent, "StackBoard_Client"), filepath.Join(parent, "StackBoard")} {
		if isClientCheckout(d) {
			return d
		}
	}
	return ""
}

// clientCLI is the client checkout's own dev tool, as the argv the client verbs are appended to. The
// ONE place that names it: an executable sh that runs the client's Dart CLI on its pinned SDK.
func clientCLI(client string) []string {
	return []string{filepath.Join(client, "cli", "stackboard")}
}

// handToClient runs clientCLI with this argv — stdio inherited (the real stdin, so `show --dev`'s
// `flutter run` keeps its terminal), its exit code passed through. Ctrl-C reaches the whole foreground
// group, so this process HANDLES SIGINT (never signal.Ignore, which survives exec into the child) and
// waits for the client to finish with it.
func (c *cli) handToClient(client string) {
	tool := clientCLI(client)
	cmd := exec.Command(tool[0], append(tool[1:], c.argv...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, c.out, c.errw
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)
	if err := cmd.Run(); err != nil {
		if cmd.ProcessState == nil {
			c.fail("could not run the client's CLI (" + strings.Join(tool, " ") + "): " + err.Error())
		}
		c.exitWith(exitCodeOf(cmd, err))
	}
}

func (c *cli) cmdDev(name string, args []string) {
	if movedToClient[name] {
		c.fail("`stackboard " + name + "` moved to the client repo with flutter_client/ — run it there")
	}
	root := c.devRoot()
	if !isCheckout(root) {
		c.fail(name + ": no server checkout here (" + root + ") — run it from inside one")
	}
	// A suite run in place inside a card worktree SIGTERMed the agent session that started it (nine
	// sessions died that way; root cause unknown), so there the gate runs on a mirror outside the
	// worktrees root — and `test` takes that road too rather than hand anyone the foot-gun.
	if rel, err := filepath.Rel(paths.Worktrees(), root); (name == "test" || name == "gate") && err == nil && !strings.HasPrefix(rel, "..") {
		if name == "test" {
			c.log(c.dim("worktree → running the mirrored gate instead (a bare suite here kills the session)"))
			name, args = "gate", nil
		}
		mirror := filepath.Join(os.TempDir(), "stackboard-gate-"+filepath.Base(root))
		sync := exec.Command("rsync", "-a", "--delete", "--exclude", ".git", root+"/", mirror+"/")
		sync.Stdout, sync.Stderr = c.out, c.errw
		if err := sync.Run(); err != nil {
			c.fail("could not mirror " + root + " to " + mirror + ": " + err.Error())
		}
		root = mirror
	}
	var steps [][]string
	switch name {
	case "test":
		pkgs := args
		if len(pkgs) == 0 {
			pkgs = []string{"./..."}
		}
		steps = [][]string{append([]string{"go", "test"}, pkgs...)}
	case "typecheck":
		steps = [][]string{{"go", "vet", "./..."}}
	case "gate":
		if len(args) > 0 && args[0] == "serve" {
			c.fail("`gate serve` is not ported — an isolated, seeded host is `go run ./conformance/cmd/testhost`")
		}
		// vet (both platforms; the conformance-tagged suite too) + the unit tests + the conformance
		// suite (conformance/run.sh: its Go packages, each booting its own isolated host, then the JS
		// files not yet ported).
		steps = [][]string{{"go", "vet", "-tags", "conformance", "./..."}, {"go", "test", "./..."}}
		steps = append(steps, append([]string{"bash", filepath.Join("conformance", "run.sh")}, args...))
	case "build":
		if c.runBuild(root, "stackboard build") != 0 {
			c.exitWith(1)
		}
		return
	}
	c.log(c.dim(name + " · " + root))
	for i, argv := range steps {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = root, os.Stdin, os.Stdout, os.Stderr
		if name == "gate" && i == 0 { // and the Windows build of the same tree
			win := exec.Command("go", "vet", "./...")
			win.Dir, win.Stdout, win.Stderr = root, os.Stdout, os.Stderr
			win.Env = append(os.Environ(), "GOOS=windows")
			if err := win.Run(); err != nil {
				c.exitWith(exitCodeOf(win, err))
			}
		}
		if err := cmd.Run(); err != nil {
			c.exitWith(exitCodeOf(cmd, err))
		}
	}
}

func exitCodeOf(cmd *exec.Cmd, err error) int {
	if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() > 0 {
		return cmd.ProcessState.ExitCode()
	}
	return 1
}

// ensurePythonSplitterDeps resolves the icon splitter's imports (scripts/split_icons.py, the settings'
// split_command) through the SAME resolver the host's settings default uses, so "installed" here means
// what the host checks later. Best-effort: a failure prints the command and moves on.
func (c *cli) ensurePythonSplitterDeps() {
	py := strings.Fields(settings.ResolvePython3())
	if len(py) == 0 {
		return
	}
	canImport := func() bool {
		return exec.Command(py[0], append(py[1:], "-c", "import PIL, numpy, scipy")...).Run() == nil
	}
	if canImport() {
		return
	}
	// --user outside a virtualenv (a system site-packages is usually read-only), plain inside one.
	inVenv := exec.Command(py[0], append(py[1:], "-c", "import sys; sys.exit(0 if sys.prefix != sys.base_prefix else 1)")...).Run() == nil
	pip := []string{"-m", "pip", "install"}
	if !inVenv {
		pip = append(pip, "--user")
	}
	pip = append(pip, splitterPackages...)
	c.log(c.dim("installing the icon splitter's Python deps (" + strings.Join(splitterPackages, ", ") + ") …"))
	cmd := exec.Command(py[0], append(py[1:], pip...)...)
	cmd.Stdout, cmd.Stderr = c.out, c.errw
	_ = cmd.Run()
	if canImport() {
		c.log(c.green("icon splitter dependencies installed."))
		return
	}
	c.log(c.yellow("⚠ could not install the icon splitter's Python deps") + c.dim(" — run: "+strings.Join(py, " ")+" "+strings.Join(pip, " ")))
}
