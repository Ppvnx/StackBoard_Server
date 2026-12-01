// Package server assembles the host's HTTP handler.
//
// The port from TypeScript is a strangler: a route registered on the mux is served by Go; any other
// request — a path nobody ported, or a method a ported path does not have yet — is forwarded to the
// TypeScript host (Config.Upstream). Cutover is the day the conformance suite passes with no upstream.
package server

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

type Config struct {
	// Upstream is the TypeScript host's base URL. Empty: nothing is forwarded and unported routes 404.
	Upstream string
}

// New returns the host's handler. Ported routes are registered in routes().
func New(cfg Config) (http.Handler, error) {
	mux := http.NewServeMux()
	routes(mux)

	var fwd http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.WriteError(w, api.NotFound(r.URL.Path))
	})
	if cfg.Upstream != "" {
		u, err := url.Parse(cfg.Upstream)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("upstream %q is not an absolute URL", cfg.Upstream)
		}
		p := httputil.NewSingleHostReverseProxy(u)
		p.FlushInterval = -1 // SSE (/api/events/stream, GET /api/v2/events) must stream, never buffer
		fwd = p              // WebSocket upgrades (the terminals) pass through ReverseProxy as-is
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// ponytail: loopback-only until the token gate (host_auth) is ported. The TypeScript gate trusts
		// loopback, and every request forwarded from here reaches it FROM loopback — so passing a remote
		// request through would let it skip the token. Port the gate, then let it decide here instead.
		if !isLoopback(r.RemoteAddr) {
			api.WriteError(w, api.Unauthorized("this host accepts only local requests until its token gate is ported"))
			return
		}
		if _, pattern := mux.Handler(r); pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		fwd.ServeHTTP(w, r)
	}), nil
}

// routes registers every route served by Go. A subsystem's port adds its registrations here.
func routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2/healthz", api.Handle(func(*http.Request) (any, error) {
		return map[string]any{"ok": true, "server": "go"}, nil
	}))
}

func isLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
