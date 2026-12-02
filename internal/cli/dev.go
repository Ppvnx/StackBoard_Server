package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// The dev verbs, mapped onto this repository (docs/port/realtime-cli-packaging.md §11): the Node/Next
// ones become their Go equivalents, and the Flutter ones — the client, its packaging, its release —
// moved to the client repo with flutter_client/. Like the TS CLI they act on the tree you are STANDING
// IN (git's toplevel), not the one the binary lives in.

// devRoot is the checkout around the working directory, else the one this binary runs from.
func (c *cli) devRoot() string {
	if out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output(); err == nil {
		if r := strings.TrimSpace(string(out)); r != "" && isCheckout(r) {
			return r
		}
	}
	return c.root()
}

// movedToClient are the verbs that build, package or drive the Flutter client.
var movedToClient = map[string]bool{"flutter": true, "fl": true, "package": true, "ios-release": true}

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
			c.fail("`gate serve` is not ported — an isolated live host is `stackboard dev testhost` (internal/testhost), not yet built")
		}
		// vet (both platforms) + the unit tests + the conformance suite, which boots its own isolated host.
		steps = [][]string{{"go", "vet", "./..."}, {"go", "test", "./..."}}
		steps = append(steps, append([]string{"bash", filepath.Join("conformance", "run.sh")}, args...))
	case "build":
		if c.runBuild(root, "stackboard build") != 0 {
			c.exitWith(1)
		}
		return
	case "bundle":
		c.fail("`stackboard bundle` is not ported yet — staging dist/host is internal/bundle's (realtime-cli-packaging §10 step 7)")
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

// cmdVersion (hidden from help) is what the desktop client preflights a bundled host with —
// `<exec> version --json` replacing the Node `-e "require(…)"` probe: it proves the binary runs, and says
// which build it is.
func (c *cli) cmdVersion() {
	rev, modified := "", false
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				modified = s.Value == "true"
			}
		}
	}
	if c.jsonOut {
		c.printJSON(obj("name", "stackboard", "revision", rev, "modified", modified,
			"go", runtime.Version(), "os", runtime.GOOS, "arch", runtime.GOARCH))
		return
	}
	if rev == "" {
		rev = "unknown"
	} else if len(rev) > 12 {
		rev = rev[:12]
	}
	if modified {
		rev += "+dirty"
	}
	c.log("stackboard " + rev + " (" + runtime.Version() + ", " + runtime.GOOS + "/" + runtime.GOARCH + ")")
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
