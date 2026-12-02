package lanhttps

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReadPrefersPrivateSAN(t *testing.T) {
	dir := t.TempDir()
	p := Paths{Leaf: filepath.Join(dir, "lan.pem"), RootCA: filepath.Join(dir, "rootCA.pem")}
	if got := p.Read(8443, 8442); got.IP != nil || got.RootCAReady {
		t.Fatalf("no cert yet: %+v", got)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "x"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("203.0.113.5"), net.ParseIP("10.11.12.13")}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(p.Leaf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
	got := p.Read(8443, 8442)
	if *got.IP != "10.11.12.13" || *got.AppURL != "https://10.11.12.13:8443" || *got.CertURL != "http://10.11.12.13:8442/api/lan-https/cert" || !got.RootCAReady {
		t.Fatalf("%+v", got)
	}
	if _, name, _ := p.TrustAnchor(); name != "stackboard-lan.crt" {
		t.Fatal(name)
	}
	_ = os.WriteFile(p.RootCA, []byte("x"), 0o644)
	if _, name, _ := p.TrustAnchor(); name != "mkcert-rootCA.crt" {
		t.Fatal(name)
	}
}
