// Package httpsproxy is `stackboard https-proxy` (scripts/https-proxy.mjs): the LAN TLS front. It
// terminates TLS on HTTPS_PORT (8443) with the LAN cert — mkcert's when it can, else a self-signed
// one — and forwards every request and WebSocket upgrade to the plain-HTTP host on 127.0.0.1, naming
// the real client in x-stackboard-remote: the host sees every proxied request arrive from loopback,
// which its token gate would otherwise read as this machine.
package httpsproxy

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/auth"
)

// Config is the proxy's environment, resolved by the caller.
type Config struct {
	Port    string // the TLS listener: HTTPS_PORT, default 8443
	Target  string // the host it forwards to, host:port (127.0.0.1:TARGET_PORT|PORT|8442)
	CertDir string // lan.pem + lan-key.pem (paths.Certs)
	RootCA  string // mkcert's rootCA.pem (MkcertRootCA)
}

// Run serves until the listener fails, returning the exit code. A cert that cannot be provisioned or
// a port that cannot be bound is non-fatal — the host still runs without LAN HTTPS — so both exit 0.
func Run(cfg Config) int {
	certPath, keyPath := filepath.Join(cfg.CertDir, "lan.pem"), filepath.Join(cfg.CertDir, "lan-key.pem")
	cert, err := ensureCert(certPath, keyPath)
	if err != nil {
		log.Printf("[https] could not provision a TLS cert (%v) — proxy not started; the host still runs.", err)
		return 0
	}
	ln, err := net.Listen("tcp4", "0.0.0.0:"+cfg.Port)
	if err != nil {
		log.Printf("[https] proxy not started: %v — the host still runs.", err)
		return 0
	}
	srv := &http.Server{
		Handler:   Handler(&url.URL{Scheme: "http", Host: cfg.Target}, certPath, cfg.RootCA),
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}},
		// HTTP/1.1 only, as Node's https server: an upgrade (the terminal WebSocket) rides HTTP/1.1.
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
		// A LAN client dropping mid-handshake is routine, never worth a log line.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	log.Printf("[https] TLS proxy: https://0.0.0.0:%s -> http://%s", cfg.Port, cfg.Target)
	err = srv.ServeTLS(ln, "", "")
	log.Printf("[https] proxy stopped: %v", err)
	return 0
}

// Handler serves the trust anchor at /rootCA.pem (and .crt) for a one-tap install on a phone, and
// proxies everything else to target.
func Handler(target *url.URL, certPath, rootCA string) http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host // the headers pass as they came, Host included
			// Overwritten, never passed through: only the peer this proxy saw is believed.
			pr.Out.Header.Set(auth.RemoteHeader, peer(pr.In.RemoteAddr))
		},
		FlushInterval: -1, // stream: SSE must flush, never buffer
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.WriteHeader(http.StatusBadGateway)
		},
		ErrorLog: log.New(io.Discard, "", 0),
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rootCA.pem" || r.URL.Path == "/rootCA.crt" {
			serveCA(w, certPath, rootCA)
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

// serveCA answers mkcert's root CA when present, else the self-signed leaf the proxy serves —
// trusting the leaf is enough for a single-host cert, so the install works in either mode.
func serveCA(w http.ResponseWriter, certPath, rootCA string) {
	file, name := rootCA, "mkcert-rootCA.crt"
	if _, err := os.Stat(rootCA); err != nil {
		file, name = certPath, "stackboard-lan.crt"
	}
	b, err := os.ReadFile(file)
	if err != nil {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "cert not found")
		return
	}
	w.Header().Set("Content-Type", "application/x-x509-ca-cert")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	_, _ = w.Write(b)
}

// peer is a socket address's IP, as Node's socket.remoteAddress names it.
func peer(remoteAddr string) string {
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return remoteAddr
}

// ensureCert provisions the LAN cert on first use, so --https works with no manual setup: mkcert's
// (its CA can be trusted by a browser and installed on a phone) when mkcert is installed, else a
// self-signed one (browsers warn once, then work). It covers localhost plus every non-loopback IPv4,
// so it is valid on 127.0.0.1 and on whatever LAN address a phone reaches.
func ensureCert(certPath, keyPath string) (tls.Certificate, error) {
	if exists(certPath) && exists(keyPath) {
		return tls.LoadX509KeyPair(certPath, keyPath)
	}
	if err := os.MkdirAll(filepath.Dir(certPath), 0o777); err != nil {
		return tls.Certificate{}, err
	}
	hosts := certHosts()
	if err := exec.Command("mkcert", append([]string{"-cert-file", certPath, "-key-file", keyPath}, hosts...)...).Run(); err == nil {
		log.Printf("[https] provisioned a trusted mkcert cert (%s)", strings.Join(hosts, ", "))
	} else if err := selfSigned(certPath, keyPath, hosts); err != nil {
		return tls.Certificate{}, err
	} else {
		log.Printf("[https] provisioned a self-signed cert (%s) — browsers warn once, then work", strings.Join(hosts, ", "))
	}
	return tls.LoadX509KeyPair(certPath, keyPath)
}

func certHosts() []string {
	hosts := []string{"localhost", "127.0.0.1"}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
			hosts = append(hosts, n.IP.String())
		}
	}
	return hosts
}

// selfSigned writes what the TS proxy's openssl fallback made: RSA 2048, 825 days (the longest a
// phone accepts), CN "StackBoard LAN", the hosts as SANs.
func selfSigned(certPath, keyPath string, hosts []string) error {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "StackBoard LAN"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(825 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	pk, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk}), 0o600); err != nil {
		return err
	}
	return os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// MkcertRootCA is where mkcert keeps its root CA on goos (lib/platform/mkcert.mjs) — mkcert's own
// getCAROOT, a published switch: CAROOT, else %LocalAppData%\mkcert on Windows, ~/Library/Application
// Support/mkcert on macOS (XDG_DATA_HOME deliberately ignored there, as TS does), else
// $XDG_DATA_HOME/mkcert or ~/.local/share/mkcert. MKCERT_ROOT, StackBoard's full-path override, beats
// everything. Pure: getenv and home are passed in, so every branch is testable anywhere.
func MkcertRootCA(goos string, getenv func(string) string, home string) string {
	if v := getenv("MKCERT_ROOT"); v != "" {
		return v
	}
	if goos == "windows" {
		dir := getenv("CAROOT")
		if dir == "" {
			local := getenv("LOCALAPPDATA")
			if local == "" {
				local = winJoin(home, "AppData", "Local")
			}
			dir = winJoin(local, "mkcert")
		}
		return winJoin(dir, "rootCA.pem")
	}
	dir := getenv("CAROOT")
	switch {
	case dir != "":
	case goos == "darwin":
		dir = path.Join(home, "Library", "Application Support", "mkcert")
	default:
		data := getenv("XDG_DATA_HOME")
		if data == "" {
			data = path.Join(home, ".local", "share")
		}
		dir = path.Join(data, "mkcert")
	}
	return path.Join(dir, "rootCA.pem")
}

// winJoin is path.win32.join for plain segments: backslashes, one between each.
func winJoin(parts ...string) string {
	out := ""
	for _, p := range parts {
		p = strings.ReplaceAll(p, "/", `\`)
		if out == "" {
			out = p
			continue
		}
		out = strings.TrimRight(out, `\`) + `\` + strings.TrimLeft(p, `\`)
	}
	return out
}

// TargetFrom is the host the proxy forwards to: TARGET_PORT, else PORT, else 8442, on loopback.
func TargetFrom(getenv func(string) string) string {
	port := getenv("TARGET_PORT")
	if port == "" {
		port = getenv("PORT")
	}
	if port == "" {
		port = "8442"
	}
	return fmt.Sprintf("127.0.0.1:%s", port)
}
