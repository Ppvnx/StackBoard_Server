package server

import (
	"net"
	"os"
)

// HookBaseURL is where a session's hooks and MCP calls reach this host (HOOK_BASE_URL in every spawn
// env): $STACKBOARD_HOOK_URL when set, else the listen address itself — its host when it names one,
// localhost for a wildcard (":8442", "0.0.0.0", "::"). TS read $PORT, which `serve --addr` never sets.
func HookBaseURL(addr string) string {
	if v := os.Getenv("STACKBOARD_HOOK_URL"); v != "" {
		return v
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		port = os.Getenv("PORT")
		if port == "" {
			port = "8442"
		}
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// ApplyHookBase pins HookBaseURL(addr) as this process's STACKBOARD_HOOK_URL, which every spawn's
// launcher env (pty.LauncherEnv) exports as HOOK_BASE_URL.
func ApplyHookBase(addr string) {
	_ = os.Setenv("STACKBOARD_HOOK_URL", HookBaseURL(addr))
}
