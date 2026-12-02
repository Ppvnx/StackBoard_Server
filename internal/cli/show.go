package cli

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// Where the desktop client is installed, and how it is opened — lib/platform/client_app.mjs. The
// platform is an ARGUMENT ("darwin" | "win32" | …, Node's names), so both branches test anywhere.

// ClientPaths are the bases the candidates hang off; an empty one drops its candidates.
type ClientPaths struct{ RepoRoot, Home, LocalAppData string }

// clientAppCandidates is every place the client might be, most-preferred first: installs before build
// outputs (a signed install is what the user has been running), dist/ before the raw Flutter output.
// There is no Linux branch: the client ships macOS, Windows, iOS and Android.
func clientAppCandidates(platform string, p ClientPaths) []string {
	sep := "/"
	if platform == "win32" {
		sep = `\`
	}
	join := func(parts ...string) string { return strings.Join(parts, sep) }
	var out []string
	add := func(base string, rest ...string) {
		if base != "" {
			out = append(out, join(append([]string{base}, rest...)...))
		}
	}
	switch platform {
	case "darwin":
		out = append(out, "/Applications/StackBoard.app")
		add(p.Home, "Applications", "StackBoard.app")
		add(p.RepoRoot, "dist", "StackBoard.app")
		add(p.RepoRoot, "flutter_client", "build", "macos", "Build", "Products", "Release", "StackBoard.app")
	case "win32":
		// The .msi installs per-user under LocalAppData — not a Program Files path.
		add(p.LocalAppData, "StackBoard", "StackBoard.exe")
		add(p.RepoRoot, "flutter_client", "build", "windows", "x64", "runner", "Release", "StackBoard.exe")
	}
	return out
}

// clientLaunchArgv opens appPath: `open -a` on macOS, which ACTIVATES a running instance instead of
// starting a second (adopt, don't race); the runner spawned directly on Windows.
func clientLaunchArgv(platform, appPath string) []string {
	if platform == "darwin" {
		return []string{"open", "-a", appPath}
	}
	return []string{appPath}
}

// clientBuildHint is the command that produces a client, for the error path ("" = none here): the
// app's one-line install from this repo's releases (packaging/macos/install.sh) on macOS.
func clientBuildHint(platform string) string {
	switch platform {
	case "darwin":
		return "curl -fsSL https://github.com/Ppvnx/StackBoard_Server/releases/latest/download/install.sh | sh"
	case "win32":
		return "flutter build windows --release  (then packaging/windows/StackBoard.wxs)"
	}
	return ""
}

// nodePlatform is runtime.GOOS spelled as Node's process.platform.
func nodePlatform(goos string) string {
	if goos == "windows" {
		return "win32"
	}
	return goos
}

// cmdShow opens the installed desktop client. The client keeps its own host list and ADOPTS whatever
// answers on loopback before it would start a bundled host, so nothing is passed to it about which
// server to talk to. Building it from source (--dev, --debug, --simulator) is the client repo's job now:
// with a client checkout around, main hands `show` to it before this runs.
func (c *cli) cmdShow() {
	for _, f := range []string{"dev", "debug", "simulator"} {
		if c.on(f) {
			c.fail("`show --" + f + "` builds the client from source — that moved to the client repo; this opens the installed app")
		}
	}
	platform := nodePlatform(runtime.GOOS)
	home := c.env("HOME")
	if home == "" {
		home = c.env("USERPROFILE")
	}
	candidates := clientAppCandidates(platform, ClientPaths{RepoRoot: c.root(), Home: home, LocalAppData: c.env("LOCALAPPDATA")})
	app := ""
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			app = p
			break
		}
	}
	if app == "" {
		hint := clientBuildHint(platform)
		if hint == "" {
			c.fail("no desktop client for " + platform + " — the port ships macOS and Windows")
		}
		var looked []string
		for _, p := range candidates {
			looked = append(looked, "  "+c.dim("looked in")+" "+p)
		}
		c.fail("no client found — get one with `" + hint + "`\n" + strings.Join(looked, "\n"))
	}
	argv := clientLaunchArgv(platform, app)
	cmd := exec.Command(argv[0], argv[1:]...)
	detach(cmd)
	if err := cmd.Start(); err == nil {
		_ = cmd.Process.Release()
	}
	c.log("opening " + app)
	// The client shows its own connection state, so an absent host is a resting state there.
	if !c.serverUp() {
		c.log(c.dim("no server on " + c.base + " — `stackboard start`, or let the app start its bundled host"))
	}
}
