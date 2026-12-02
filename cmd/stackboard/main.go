// Command stackboard is the StackBoard host: the server, and (as they are ported) the CLI, the hooks,
// the MCP server and the PTY daemon, as subcommands of one binary.
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"

	"github.com/Ppvnx/StackBoard_Server/internal/daemon"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/server"
	"github.com/Ppvnx/StackBoard_Server/internal/supervisor"
)

func main() {
	cmd := "serve"
	if len(os.Args) > 1 && os.Args[1] != "" && os.Args[1][0] != '-' {
		cmd = os.Args[1]
		os.Args = append(os.Args[:1], os.Args[2:]...)
	}
	switch cmd {
	case "serve":
		os.Exit(serve())
	case "pty-daemon":
		os.Exit(daemon.RunServer())
	default:
		fmt.Fprintf(os.Stderr, "stackboard: unknown command %q\nusage: stackboard serve [--addr :8442] [--upstream URL] | stackboard pty-daemon\n", cmd)
		os.Exit(2)
	}
}

// serve supervises: this process re-executes itself as the worker that serves the handler, and
// recycles it on POST /api/restart (see internal/supervisor).
func serve() int {
	addr := flag.String("addr", envOr("STACKBOARD_ADDR", ":8442"), "listen address")
	upstream := flag.String("upstream", os.Getenv("STACKBOARD_UPSTREAM"),
		"the TypeScript host every route not yet ported is forwarded to (empty: unported routes 404)")
	flag.Parse()
	_, port, err := net.SplitHostPort(*addr)
	if err != nil {
		log.Printf("--addr %q: %v", *addr, err)
		return 2
	}
	cfg := supervisor.Config{Addr: *addr, Mode: "prod", Root: paths.Root()}
	return supervisor.Main(cfg, func() (http.Handler, error) {
		log.Printf("stackboard serving on %s (upstream %q)", *addr, *upstream)
		return server.New(server.Config{Upstream: *upstream, Port: port})
	})
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
