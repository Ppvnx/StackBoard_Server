package auth

import (
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// RemoteHeader is set by the LAN TLS proxy on what it forwards: the client's own address, since every
// proxied request arrives from loopback. Believed ONLY from a loopback peer. The gate also stamps it
// on every request it admits — so the TypeScript host behind the strangler proxy, which sees every
// forwarded request arrive from loopback, still learns the real peer.
const RemoteHeader = "X-Stackboard-Remote"

// ClientHeader is stamped on every admitted request, overwriting anything the client sent, so a
// handler can read who is asking.
const ClientHeader = "X-Stackboard-Client"

// denied is the exact body scripts/host-gate.mjs answers.
const denied = `{"error":{"code":"unauthorized","message":"This StackBoard host needs a token for requests from another machine — sign in from the app, or run ` + "`stackboard token mint`" + ` on the host."}}`

// public is what a device with no token may reach: find the host, ask to be let in, collect the
// answer (that GET checks the request's own secret), and the LAN certificate. Anchored and
// segment-exact, matched against the RAW request path, so `..`, `//` or an encoded slash can never
// widen a rule.
var public = []struct {
	method string
	re     *regexp.Regexp
}{
	{"GET", regexp.MustCompile(`^/api/v2/auth/hello$`)},
	{"POST", regexp.MustCompile(`^/api/v2/auth/requests$`)},
	{"GET", regexp.MustCompile(`^/api/v2/auth/requests/[A-Za-z0-9_-]+$`)},
	{"GET", regexp.MustCompile(`^/api/lan-https/cert$`)},
}

var loopbackRe = regexp.MustCompile(`^(::ffff:)?127\.`)

func isLoopback(addr string) bool { return addr == "::1" || loopbackRe.MatchString(addr) }

// own is this machine's interface addresses, re-read every 10 s (DHCP moves them). A request to the
// machine's LAN IP from the machine itself arrives FROM that IP, and is the owner.
var own struct {
	sync.Mutex
	at  time.Time
	set map[string]bool
}

func ownAddresses() map[string]bool {
	own.Lock()
	defer own.Unlock()
	if time.Since(own.at) > 10*time.Second {
		set := map[string]bool{}
		if addrs, err := net.InterfaceAddrs(); err == nil {
			for _, a := range addrs {
				if n, ok := a.(*net.IPNet); ok {
					set[n.IP.String()] = true
				}
			}
		}
		own.at, own.set = time.Now(), set
	}
	return own.set
}

// IsLocalAddress reports whether addr is this machine: loopback or one of its own addresses.
func IsLocalAddress(addr string) bool {
	if addr == "" {
		return false
	}
	return isLoopback(addr) || ownAddresses()[strings.TrimPrefix(addr, "::ffff:")]
}

// peer is the TCP peer's address without the port.
func peer(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ClientAddress is the address a request really came from: the socket, or RemoteHeader when (and
// only when) the socket is loopback. x-forwarded-for is spoofable and never read.
func ClientAddress(r *http.Request) string {
	p := peer(r)
	if fwd := r.Header.Get(RemoteHeader); fwd != "" && isLoopback(p) {
		return fwd
	}
	return p
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(h[len("Bearer "):])
}

// rawPath is the request target up to "?", exactly as the client sent it — never a decoded or
// cleaned path.
func rawPath(r *http.Request) string {
	uri := r.RequestURI
	if uri == "" {
		uri = r.URL.RequestURI()
	}
	p, _, _ := strings.Cut(uri, "?")
	return p
}

// Allow is the gate's whole decision.
func Allow(r *http.Request, tokens *Tokens) bool {
	if IsLocalAddress(ClientAddress(r)) {
		return true
	}
	method := r.Method
	if method == http.MethodHead {
		method = http.MethodGet
	}
	path := rawPath(r)
	for _, p := range public {
		if p.method == method && p.re.MatchString(path) {
			return true
		}
	}
	return tokens.Verify(bearer(r))
}

// Gate wraps the host's TOP-LEVEL handler — before the mux, before the strangler proxy, before any
// WebSocket upgrade (an upgrade is an ordinary request here) — so there is no boot window and no
// route can be registered around it. A denied request (upgrade or not) gets 401 with
// `www-authenticate: Bearer` and the v2 error body. An admitted one has ClientHeader and RemoteHeader
// overwritten with the resolved client address.
func Gate(tokens *Tokens, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !Allow(r, tokens) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Www-Authenticate", "Bearer")
			if r.Header.Get("Upgrade") != "" {
				w.Header().Set("Connection", "close") // as host-gate.mjs: the socket never upgrades
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, denied)
			return
		}
		client := ClientAddress(r)
		r.Header.Set(ClientHeader, client)
		r.Header.Set(RemoteHeader, client)
		next.ServeHTTP(w, r)
	})
}
