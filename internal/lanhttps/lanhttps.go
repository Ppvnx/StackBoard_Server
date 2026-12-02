// Package lanhttps is lib/lanHttps.ts: what a phone needs to trust the LAN cert and open the app —
// GET /api/v2/lan-https (URLs only, no pre-rendered QR) and the trust-anchor download at
// /api/lan-https/cert, served over plain HTTP so the phone dodges the proxy's first-visit TLS warning.
package lanhttps

import (
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/httpsproxy"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// Info is lanHttpsSchema.
type Info struct {
	IP          *string `json:"ip"`
	Port        int     `json:"port"`
	AppURL      *string `json:"app_url"`
	CertURL     *string `json:"cert_url"`
	RootCAReady bool    `json:"root_ca_ready"`
}

// Paths are the two files the answer reads: the leaf the proxy serves and mkcert's root CA.
type Paths struct{ Leaf, RootCA string }

// Default resolves them as the HTTPS proxy does (paths.Certs, httpsproxy.MkcertRootCA).
func Default() Paths {
	return Paths{
		Leaf:   filepath.Join(paths.Certs(paths.Root()), "lan.pem"),
		RootCA: httpsproxy.MkcertRootCA(runtime.GOOS, os.Getenv, paths.Home()),
	}
}

// TrustAnchor is the cert a device should trust: mkcert's root CA when present, else the self-signed
// leaf. ok=false when neither exists.
func (p Paths) TrustAnchor() (path, filename string, ok bool) {
	if exists(p.RootCA) {
		return p.RootCA, "mkcert-rootCA.crt", true
	}
	if exists(p.Leaf) {
		return p.Leaf, "stackboard-lan.crt", true
	}
	return "", "", false
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

var private = regexp.MustCompile(`^(10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.)`)

// leafIP is the IP the leaf cert was minted for (its SAN), preferring an RFC-1918 address; "" = none.
func leafIP(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return ""
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return ""
	}
	var ips []string
	for _, ip := range c.IPAddresses {
		if s := ip.String(); s != "127.0.0.1" && s != "::1" {
			ips = append(ips, s)
		}
	}
	for _, s := range ips {
		if private.MatchString(s) {
			return s
		}
	}
	if len(ips) > 0 {
		return ips[0]
	}
	return ""
}

// Read is lanHttpsInfo. httpsPort is the TLS proxy's port, httpPort this host's.
func (p Paths) Read(httpsPort, httpPort int) Info {
	_, _, ready := p.TrustAnchor()
	info := Info{Port: httpsPort, RootCAReady: ready}
	if ip := leafIP(p.Leaf); ip != "" {
		app := "https://" + ip + ":" + strconv.Itoa(httpsPort)
		cert := "http://" + ip + ":" + strconv.Itoa(httpPort) + "/api/lan-https/cert"
		info.IP, info.AppURL, info.CertURL = &ip, &app, &cert
	}
	return info
}

func envPort(key string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return n
	}
	return def
}

// Register mounts both routes. httpPort is this host's port (TS: $PORT, default 8442); the TLS port is
// $HTTPS_PORT, default 8443.
func Register(mux *http.ServeMux, p Paths, httpPort string) {
	mux.HandleFunc("GET /api/v2/lan-https", api.Handle(func(*http.Request) (any, error) {
		port, err := strconv.Atoi(httpPort)
		if err != nil {
			port = envPort("PORT", 8442)
		}
		return p.Read(envPort("HTTPS_PORT", 8443), port), nil
	}))
	mux.HandleFunc("GET /api/lan-https/cert", func(w http.ResponseWriter, r *http.Request) {
		path, name, ok := p.TrustAnchor()
		if !ok {
			text(w, "No LAN certificate found — start the HTTPS proxy (see PUSH_SETUP.md).")
			return
		}
		b, err := os.ReadFile(path)
		if err != nil {
			text(w, "Certificate file could not be read.")
			return
		}
		w.Header().Set("Content-Type", "application/x-x509-ca-cert")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		_, _ = w.Write(b)
	})
}

func text(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(msg))
}
