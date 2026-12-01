// Command stackboard is the StackBoard host: the server, and (as they are ported) the CLI, the hooks,
// the MCP server and the PTY daemon, as subcommands of one binary.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"

	"github.com/Ppvnx/StackBoard_Server/internal/server"
)

func main() {
	cmd := "serve"
	if len(os.Args) > 1 && os.Args[1][0] != '-' {
		cmd = os.Args[1]
		os.Args = append(os.Args[:1], os.Args[2:]...)
	}
	switch cmd {
	case "serve":
		serve()
	default:
		fmt.Fprintf(os.Stderr, "stackboard: unknown command %q\nusage: stackboard serve [--addr :8442] [--upstream URL]\n", cmd)
		os.Exit(2)
	}
}

func serve() {
	addr := flag.String("addr", envOr("STACKBOARD_ADDR", ":8442"), "listen address")
	upstream := flag.String("upstream", os.Getenv("STACKBOARD_UPSTREAM"),
		"the TypeScript host every route not yet ported is forwarded to (empty: unported routes 404)")
	flag.Parse()

	h, err := server.New(server.Config{Upstream: *upstream})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("stackboard serving on %s (upstream %q)", *addr, *upstream)
	log.Fatal(http.ListenAndServe(*addr, h))
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
