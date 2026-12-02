// Command stackboard is StackBoard in one binary: the CLI (internal/cli — every verb `stackboard help`
// lists), and the host's own processes as hidden subcommands that help never shows: serve (the
// supervisor and its worker), pty-daemon, https-proxy, hook and mcp.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"syscall"

	"github.com/Ppvnx/StackBoard_Server/internal/bundle"
	"github.com/Ppvnx/StackBoard_Server/internal/cli"
	"github.com/Ppvnx/StackBoard_Server/internal/colab"
	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
	"github.com/Ppvnx/StackBoard_Server/internal/hooks"
	"github.com/Ppvnx/StackBoard_Server/internal/httpsproxy"
	"github.com/Ppvnx/StackBoard_Server/internal/ledger"
	"github.com/Ppvnx/StackBoard_Server/internal/mcp"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/remote"
	"github.com/Ppvnx/StackBoard_Server/internal/server"
	"github.com/Ppvnx/StackBoard_Server/internal/supervisor"
)

func main() {
	os.Args = bundle.LegacyArgs(os.Args) // an installed launcher still execs <binary> <bundle>/cli/stackboard.mjs <verb>
	cmd := ""
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "serve":
		// os.Args is left whole: the supervisor re-executes it, `serve` included, as its worker.
		os.Exit(serve(os.Args[2:]))
	case "https-proxy":
		os.Exit(httpsProxy())
	case "pty-daemon":
		os.Exit(daemon.RunServer())
	case "hook":
		os.Exit(hooks.RunCLI(os.Args[2:], hookStdin(), os.Stdout, os.Stderr, os.Getenv, prActions))
	case "mcp":
		os.Exit(runMCP(os.Args[2:]))
	case "remote-seed": // what a remote host's copy of this binary runs for a session there
		os.Exit(remote.Seed(os.Args[2:], os.Stdout, os.Stderr))
	default:
		os.Exit(cli.Main(os.Args[1:]))
	}
}

// httpsProxy is the LAN TLS proxy `stackboard start --https` runs. Its ledger row is how `stackboard
// stop` finds it (and a bounce knows to bring it back) without a process-table scan.
func httpsProxy() int {
	port := envOr("HTTPS_PORT", "8443")
	n, _ := strconv.Atoi(port)
	row := ledger.RegisterProcess("https_proxy", struct {
		Port int `json:"port"`
	}{n})
	defer row.Unregister()
	// `stackboard stop` SIGTERMs it: take the row down on the way out, not on the next ledger read.
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-quit
		row.Unregister()
		os.Exit(0)
	}()
	return httpsproxy.Run(httpsproxy.Config{
		Port:    port,
		Target:  httpsproxy.TargetFrom(os.Getenv),
		CertDir: paths.Certs(paths.Root()),
		RootCA:  httpsproxy.MkcertRootCA(runtime.GOOS, os.Getenv, paths.Home()),
	})
}

// serve supervises: this process re-executes itself as the worker that serves the handler, and
// recycles it on POST /api/restart (see internal/supervisor).
func serve(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", envOr("STACKBOARD_ADDR", ":8442"), "listen address")
	upstream := fs.String("upstream", os.Getenv("STACKBOARD_UPSTREAM"),
		"the TypeScript host every route not yet ported is forwarded to (empty: unported routes 404)")
	dev := fs.Bool("dev", false, "run in dev mode: the ledger's host row and the log file say dev, not prod")
	_ = fs.Parse(args)
	mode := "prod"
	if *dev {
		mode = "dev"
	}
	_, port, err := net.SplitHostPort(*addr)
	if err != nil {
		log.Printf("--addr %q: %v", *addr, err)
		return 2
	}
	if os.Getenv("PORT") == "" { // the Gmail redirect URI and the Meet script's origin read it, as in TS
		_ = os.Setenv("PORT", port)
	}
	cfg := supervisor.Config{Addr: *addr, Mode: mode, Root: paths.Root()}
	return supervisor.Main(cfg, func() (http.Handler, error) {
		log.Printf("stackboard serving on %s (upstream %q)", *addr, *upstream)
		return server.New(server.Config{Upstream: *upstream, Port: port, Addr: *addr})
	})
}

// prActions is the PR classifier `stackboard hook post` denies a PR write with while the host is down
// (github-outbound's prclassify: BashAction, Attach, HostDownDenyReason).
var prActions = server.PRActions()

// hookStdin is the hook payload — none when a terminal is attached (someone ran it by hand).
func hookStdin() io.Reader {
	if st, err := os.Stdin.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
		return nil
	}
	return os.Stdin
}

// runMCP is `stackboard mcp agent-state`: the per-session stdio MCP server a spawned agent's
// --mcp-config names. stdout carries JSON-RPC only; logs go to stderr. stdin EOF is a clean exit 0.
func runMCP(args []string) int {
	if len(args) == 1 && args[0] == "colab" { // the Colab extension's stdio bridge
		if err := colab.RunBridge(context.Background(), os.Stdin, os.Stdout, os.Getenv("COLAB_CREDENTIALS")); err != nil {
			fmt.Fprintf(os.Stderr, "stackboard mcp colab: %v\n", err)
			return 1
		}
		return 0
	}
	remote := len(args) == 2 && args[1] == "--remote"
	if len(args) < 1 || args[0] != "agent-state" || (len(args) == 2 && !remote) || len(args) > 2 {
		fmt.Fprintln(os.Stderr, "usage: stackboard mcp agent-state [--remote] | stackboard mcp colab")
		return 2
	}
	cfg := mcp.ConfigFromEnv()
	cfg.Remote = remote
	if err := mcp.Run(context.Background(), cfg); err != nil {
		fmt.Fprintf(os.Stderr, "stackboard mcp: %v\n", err)
		return 1
	}
	return 0
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
