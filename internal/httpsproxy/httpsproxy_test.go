package httpsproxy

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// The cases of the TS host's platform/mkcert test, every branch asserted on whatever OS runs this.
func TestMkcertRootCA(t *testing.T) {
	for _, c := range []struct {
		goos string
		env  map[string]string
		home string
		want string
	}{
		{"darwin", nil, "/Users/jane", "/Users/jane/Library/Application Support/mkcert/rootCA.pem"},
		{"darwin", map[string]string{"XDG_DATA_HOME": "/somewhere/else"}, "/Users/jane", "/Users/jane/Library/Application Support/mkcert/rootCA.pem"},
		{"windows", map[string]string{"LOCALAPPDATA": `C:\Users\robin\AppData\Local`}, `C:\Users\robin`, `C:\Users\robin\AppData\Local\mkcert\rootCA.pem`},
		{"windows", nil, `C:\Users\robin`, `C:\Users\robin\AppData\Local\mkcert\rootCA.pem`},
		{"linux", nil, "/home/robin", "/home/robin/.local/share/mkcert/rootCA.pem"},
		{"linux", map[string]string{"XDG_DATA_HOME": "/home/robin/.data"}, "/home/robin", "/home/robin/.data/mkcert/rootCA.pem"},
		{"darwin", map[string]string{"CAROOT": "/opt/ca"}, "/Users/jane", "/opt/ca/rootCA.pem"},
		{"darwin", map[string]string{"MKCERT_ROOT": "/custom/rootCA.pem", "CAROOT": "/ignored"}, "/h", "/custom/rootCA.pem"},
		{"windows", map[string]string{"MKCERT_ROOT": "/custom/rootCA.pem", "CAROOT": "/ignored"}, "/h", "/custom/rootCA.pem"},
		{"linux", map[string]string{"MKCERT_ROOT": "/custom/rootCA.pem", "CAROOT": "/ignored"}, "/h", "/custom/rootCA.pem"},
	} {
		if got := MkcertRootCA(c.goos, env(c.env), c.home); got != c.want {
			t.Errorf("%s %v: got %q, want %q", c.goos, c.env, got, c.want)
		}
	}
	if got := TargetFrom(env(map[string]string{"PORT": "9000"})); got != "127.0.0.1:9000" {
		t.Errorf("PORT fallback = %q", got)
	}
	if got := TargetFrom(env(map[string]string{"PORT": "9000", "TARGET_PORT": "9100"})); got != "127.0.0.1:9100" {
		t.Errorf("TARGET_PORT wins = %q", got)
	}
}

// With no mkcert on PATH, a self-signed cert for localhost + loopback lands in the cert dir and is
// reused on the next start.
func TestEnsureCertSelfSigned(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := filepath.Join(t.TempDir(), "certs")
	certPath, keyPath := filepath.Join(dir, "lan.pem"), filepath.Join(dir, "lan-key.pem")
	if _, err := ensureCert(certPath, keyPath); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(certPath)
	block, _ := pem.Decode(b)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if cert.Subject.CommonName != "StackBoard LAN" || cert.VerifyHostname("127.0.0.1") != nil || cert.VerifyHostname("localhost") != nil {
		t.Fatalf("cert = %v %v %v", cert.Subject, cert.IPAddresses, cert.DNSNames)
	}
	if st, _ := os.Stat(keyPath); st.Mode().Perm() != 0o600 {
		t.Fatalf("key mode = %v", st.Mode())
	}
	before, _ := os.ReadFile(certPath)
	if _, err := ensureCert(certPath, keyPath); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(certPath); string(after) != string(before) {
		t.Fatal("an existing cert was replaced")
	}
}

func TestHandler(t *testing.T) {
	var seen http.Header
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		if r.Header.Get("Upgrade") == "websocket" {
			// Speak first, in the same write as the handshake — the bytes the TS proxy once dropped.
			conn, buf, _ := w.(http.Hijacker).Hijack()
			_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\nhello")
			_ = buf.Flush()
			line, _ := buf.ReadString('\n')
			_, _ = conn.Write([]byte("echo:" + line))
			_ = conn.Close()
			return
		}
		_, _ = io.WriteString(w, "ok "+r.Method+" "+r.URL.RequestURI())
	}))
	defer backend.Close()
	dir := t.TempDir()
	leaf := filepath.Join(dir, "lan.pem")
	if err := os.WriteFile(leaf, []byte("LEAF"), 0o644); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(backend.URL)
	front := httptest.NewServer(Handler(u, leaf, filepath.Join(dir, "no-rootCA.pem")))
	defer front.Close()

	req, _ := http.NewRequest("GET", front.URL+"/api/v2/version?x=1", nil)
	req.Header.Set("X-Stackboard-Remote", "127.0.0.1") // a spoof: overwritten with the real peer
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != "ok GET /api/v2/version?x=1" || seen.Get("X-Stackboard-Remote") != "127.0.0.1" || len(seen.Values("X-Stackboard-Remote")) != 1 {
		t.Fatalf("proxied = %q, remote = %v", body, seen.Values("X-Stackboard-Remote"))
	}

	res, err = http.Get(front.URL + "/rootCA.crt?dl=1")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != "LEAF" || res.Header.Get("Content-Type") != "application/x-x509-ca-cert" ||
		res.Header.Get("Content-Disposition") != `attachment; filename="stackboard-lan.crt"` {
		t.Fatalf("no mkcert CA: the leaf is served: %q %v", body, res.Header)
	}

	conn, err := net.Dial("tcp", strings.TrimPrefix(front.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, "GET /api/runs/1/ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("upgrade = %v %v", resp, err)
	}
	first := make([]byte, 5)
	if _, err := io.ReadFull(br, first); err != nil || string(first) != "hello" {
		t.Fatalf("the server's first frame = %q %v", first, err)
	}
	_, _ = io.WriteString(conn, "ping\n")
	rest, _ := io.ReadAll(br)
	if string(rest) != "echo:ping\n" {
		t.Fatalf("both directions = %q", rest)
	}
}

// Run end to end: TLS on a free port in front of a backend, the cert self-provisioned.
func TestRun(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no mkcert
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "remote="+r.Header.Get("X-Stackboard-Remote"))
	}))
	defer backend.Close()
	ln, _ := net.Listen("tcp4", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	go Run(Config{Port: strconv.Itoa(port), Target: strings.TrimPrefix(backend.URL, "http://"), CertDir: t.TempDir(), RootCA: "/nonexistent"})

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	deadline := time.Now().Add(10 * time.Second)
	for {
		res, err := client.Get("https://127.0.0.1:" + strconv.Itoa(port) + "/x")
		if err == nil {
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if string(b) != "remote=127.0.0.1" || res.ProtoMajor != 1 {
				t.Fatalf("got %q over %s", b, res.Proto)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
