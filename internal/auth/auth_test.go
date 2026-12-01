package auth

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The fixture plaintexts behind testdata/tokens.json (testdata/golden.mjs).
const plainA, plainB = "sbt_fixture-token-a", "sbt_fixture-token-b"

func fixture(t *testing.T) (string, *Tokens) {
	t.Helper()
	b, err := os.ReadFile("testdata/tokens.json")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "auth-tokens.json")
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return file, NewTokens(file)
}

// A file the TypeScript host wrote verifies here, and a rewrite from here is byte-identical to the
// TypeScript host's own rewrite of it.
func TestTokensGolden(t *testing.T) {
	file, s := fixture(t)
	if !s.Verify(plainA) || !s.Verify(plainB) || s.Verify("sbt_nope") || s.Verify("") {
		t.Fatal("verify against a TS-written file")
	}
	if got := fmt.Sprint(s.List()); got != "[{aaaa0001 Phone (192.0.2.10) 1700000000000} {bbbb0002 héadless — «test» <&> 1700000000001}]" {
		t.Errorf("list: %s", got)
	}
	if ok, err := s.Revoke("aaaa0001"); !ok || err != nil {
		t.Fatal("revoke", ok, err)
	}
	got, _ := os.ReadFile(file)
	want, _ := os.ReadFile("testdata/tokens.revoked.json")
	if string(got) != string(want) {
		t.Errorf("rewrite differs from the TS writer:\n%s\nwant\n%s", got, want)
	}
	if st, _ := os.Stat(file); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", st.Mode().Perm())
	}
	if s.Verify(plainA) || !s.Verify(plainB) {
		t.Error("a revoked token is locked out at once")
	}
	if ok, _ := s.Revoke("aaaa0001"); ok {
		t.Error("revoking twice")
	}
}

func TestMint(t *testing.T) {
	s := NewTokens(filepath.Join(t.TempDir(), "auth-tokens.json"))
	if len(s.List()) != 0 || s.Verify("sbt_x") {
		t.Fatal("a missing file is no tokens")
	}
	m, err := s.Mint(strings.Repeat("é", 130))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^sbt_[A-Za-z0-9_-]{43}$`).MatchString(m.Token) || !regexp.MustCompile(`^[0-9a-f]{8}$`).MatchString(m.ID) {
		t.Errorf("shape: %+v", m)
	}
	if len16(m.Name) != 120 || !s.Verify(m.Token) {
		t.Errorf("name %d units, verify %v", len16(m.Name), s.Verify(m.Token))
	}
	if m2, _ := s.Mint(""); m2.Name != "unnamed" {
		t.Errorf("empty name: %q", m2.Name)
	}
	if b, _ := json.Marshal(s.List()); strings.Contains(string(b), "hash") || strings.Contains(string(b), m.Token) {
		t.Errorf("list leaks: %s", b)
	}
	// JS slice can cut a surrogate pair; the lone half becomes U+FFFD once it is UTF-8.
	if got := truncate16("a\U0001F600b", 2); got != "a\uFFFD" {
		t.Errorf("truncate16 = %q", got)
	}
}

// The writer may be another process: a rename over the file is seen at once, and garbage fails closed.
func TestTokensReread(t *testing.T) {
	file, s := fixture(t)
	if !s.Verify(plainA) {
		t.Fatal("fixture")
	}
	other := NewTokens(file + ".other")
	m, _ := other.Mint("elsewhere")
	if err := os.Rename(file+".other", file); err != nil {
		t.Fatal(err)
	}
	if s.Verify(plainA) || !s.Verify(m.Token) {
		t.Error("a rename by another writer must be picked up")
	}
	if err := os.WriteFile(file+".x", []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Rename(file+".x", file)
	if s.Verify(m.Token) || len(s.List()) != 0 {
		t.Error("an unparseable file is no tokens")
	}
}

// Every decision of lib/host_auth.mjs's allowRequest and clientAddress over testdata/gate.json.
func TestGateGolden(t *testing.T) {
	_, s := fixture(t)
	b, err := os.ReadFile("testdata/gate.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows [][]any
	if err := json.Unmarshal(b, &rows); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		method, url, peer := row[0].(string), row[1].(string), row[2].(string)
		r := &http.Request{Method: method, RequestURI: url, Header: http.Header{}, RemoteAddr: net.JoinHostPort(peer, "5000")}
		if a, ok := row[3].(string); ok {
			r.Header.Set("Authorization", a)
		}
		if rem, ok := row[4].(string); ok {
			r.Header.Set(RemoteHeader, rem)
		}
		if got := Allow(r, s); got != row[5].(bool) {
			t.Errorf("%v: allow = %v", row, got)
		}
		if got := ClientAddress(r); got != row[6].(string) {
			t.Errorf("%v: client = %q", row, got)
		}
	}
}

func TestOwnAddressIsLocal(t *testing.T) {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() {
			if !IsLocalAddress(n.IP.String()) {
				t.Errorf("this machine's own %s is local", n.IP)
			}
			if v4 := n.IP.To4(); v4 != nil && !IsLocalAddress("::ffff:"+v4.String()) {
				t.Errorf("::ffff:%s is local", v4)
			}
		}
	}
	if IsLocalAddress("192.0.2.10") || IsLocalAddress("") {
		t.Error("TEST-NET and empty are never local")
	}
}

type busRec struct{ names []string }

func (b *busRec) Emit(name string, payload any) {
	if p, _ := json.Marshal(payload); string(p) != "{}" {
		panic("payload must be {}")
	}
	b.names = append(b.names, name)
}

func TestSignIns(t *testing.T) {
	_, tokens := fixture(t)
	bus := &busRec{}
	s := NewSignIns(tokens, bus)
	clock := time.UnixMilli(1_700_000_000_000)
	s.now = func() time.Time { return clock }

	c := s.Create("Test Phone", "192.0.2.10")
	if len(c.ID) != 16 || len(c.Secret) != 32 || c.ExpiresAt != clock.UnixMilli()+300_000 || len(bus.names) != 1 {
		t.Fatalf("created %+v, emits %v", c, bus.names)
	}
	if p := s.Pending(); len(p) != 1 || p[0].Name != "Test Phone" || p[0].Address != "192.0.2.10" {
		t.Errorf("pending %+v", p)
	}
	if s.Poll(c.ID, "wrong") != nil || s.Poll("nope", c.Secret) != nil {
		t.Error("a wrong secret is indistinguishable from no request")
	}
	if p := s.Poll(c.ID, c.Secret); p == nil || p.Status != "pending" || p.Token != "" {
		t.Errorf("poll pending: %+v", p)
	}
	if ok, _ := s.Decide(c.ID, true); !ok {
		t.Fatal("approve")
	}
	if ok, _ := s.Decide(c.ID, true); ok {
		t.Error("only the first answer counts")
	}
	if len(s.Pending()) != 0 {
		t.Error("an answered request is no longer pending")
	}
	p := s.Poll(c.ID, c.Secret)
	if p == nil || p.Status != "approved" || !tokens.Verify(p.Token) {
		t.Fatalf("collect: %+v", p)
	}
	if s.Poll(c.ID, c.Secret) != nil {
		t.Error("the token is handed over exactly once")
	}
	if l := tokens.List(); l[len(l)-1].Name != "Test Phone (192.0.2.10)" {
		t.Errorf("minted name: %+v", l)
	}

	d := s.Create("Stranger", "198.51.100.1")
	_, _ = s.Decide(d.ID, false)
	if p := s.Poll(d.ID, d.Secret); p == nil || p.Status != "denied" || p.Token != "" {
		t.Errorf("deny: %+v", p)
	}

	// One pending request per address; at most five pending, oldest evicted.
	first := s.Create("A", "10.0.0.1")
	again := s.Create("A again", "10.0.0.1")
	if s.Poll(first.ID, first.Secret) != nil || s.Poll(again.ID, again.Secret) == nil {
		t.Error("asking again replaces the earlier request")
	}
	for i := 2; i <= 6; i++ {
		s.Create(fmt.Sprint(i), fmt.Sprintf("10.0.0.%d", i))
	}
	if p := s.Pending(); len(p) != 5 || p[0].Name != "2" {
		t.Errorf("flood: %+v", p)
	}

	// Expiry: swept on the next call, and announced.
	before := len(bus.names)
	clock = clock.Add(5*time.Minute + time.Millisecond)
	if len(s.Pending()) != 0 || len(bus.names) != before+1 {
		t.Errorf("expiry sweep: emits %d → %d", before, len(bus.names))
	}
	for _, n := range bus.names {
		if n != EventRequestsChanged {
			t.Errorf("event %q", n)
		}
	}
}

// The conformance flow of test/api-v2/auth.test.mjs, against the gate and the routes. "Another
// machine" is simulated the way the LAN TLS proxy names one: x-stackboard-remote on a loopback request.
func TestEndToEnd(t *testing.T) {
	_, tokens := fixture(t)
	mux := http.NewServeMux()
	Register(mux, tokens)
	RegisterSignIn(mux, NewSignIns(tokens, nil))
	mux.HandleFunc("GET /api/v2/version", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"seen":"`+r.Header.Get(ClientHeader)+`","remote":"`+r.Header.Get(RemoteHeader)+`"}`)
	})
	srv := httptest.NewServer(Gate(tokens, mux))
	defer srv.Close()

	lan := map[string]string{RemoteHeader: "192.0.2.10"}
	call := func(method, path string, headers map[string]string, body string) (int, map[string]any, http.Header) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(res.Body).Decode(&m)
		return res.StatusCode, m, res.Header
	}
	with := func(h map[string]string, k, v string) map[string]string {
		out := map[string]string{k: v}
		for a, b := range h {
			out[a] = b
		}
		return out
	}

	if code, body, _ := call("GET", "/api/v2/version", map[string]string{ClientHeader: "spoofed"}, ""); code != 200 || body["seen"] != "127.0.0.1" {
		t.Errorf("local: %d %v (the client header is overwritten)", code, body)
	}
	if code, body, _ := call("GET", "/api/v2/version", lan, ""); code != 200 && body["remote"] != nil {
		t.Errorf("unexpected")
	}
	code, body, h := call("GET", "/api/v2/version", lan, "")
	if code != 401 || body["error"].(map[string]any)["code"] != "unauthorized" || h.Get("Www-Authenticate") != "Bearer" || h.Get("Content-Type") != "application/json" {
		t.Errorf("remote without token: %d %v %v", code, body, h)
	}
	if code, _, _ := call("GET", "/api/v2/version", with(lan, "Authorization", "Bearer sbt_nope"), ""); code != 401 {
		t.Error("wrong token")
	}
	if code, body, _ := call("GET", "/api/v2/auth/hello", lan, ""); code != 200 || body["app"] != "stackboard" {
		t.Errorf("hello is public: %d %v", code, body)
	}
	if code, _, _ := call("GET", "/api/v2/auth/requests", lan, ""); code != 401 {
		t.Error("the pending list is not public")
	}

	// approve
	code, created, _ := call("POST", "/api/v2/auth/requests", lan, `{"name":"  Test Phone "}`)
	if code != 200 {
		t.Fatalf("create: %d %v", code, created)
	}
	id, secret := created["id"].(string), created["secret"].(string)
	_, pending, _ := call("GET", "/api/v2/auth/requests", nil, "")
	row := pending["requests"].([]any)[0].(map[string]any)
	if row["name"] != "Test Phone" || row["address"] != "192.0.2.10" {
		t.Errorf("pending row: %v (the address is the device's, not the proxy's loopback)", row)
	}
	if code, _, _ := call("GET", "/api/v2/auth/requests/"+id+"?secret=wrong", lan, ""); code != 404 {
		t.Error("wrong secret")
	}
	if _, b, _ := call("GET", "/api/v2/auth/requests/"+id+"?secret="+secret, lan, ""); fmt.Sprint(b) != "map[status:pending]" {
		t.Errorf("waiting: %v", b)
	}
	if code, _, _ := call("POST", "/api/v2/auth/requests/"+id, nil, `{"decision":"approve"}`); code != 200 {
		t.Error("approve")
	}
	if code, _, _ := call("POST", "/api/v2/auth/requests/"+id, nil, `{"decision":"approve"}`); code != 409 {
		t.Error("second answer")
	}
	_, collected, _ := call("GET", "/api/v2/auth/requests/"+id+"?secret="+secret, lan, "")
	token, _ := collected["token"].(string)
	if collected["status"] != "approved" || !strings.HasPrefix(token, "sbt_") {
		t.Fatalf("collected: %v", collected)
	}
	if code, _, _ := call("GET", "/api/v2/auth/requests/"+id+"?secret="+secret, lan, ""); code != 404 {
		t.Error("collected twice")
	}
	if code, body, _ := call("GET", "/api/v2/version", with(lan, "Authorization", "Bearer "+token), ""); code != 200 || body["remote"] != "192.0.2.10" {
		t.Errorf("approved token works remotely (and the real peer is forwarded): %d %v", code, body)
	}

	// a hand-minted token works until revoked
	_, minted, _ := call("POST", "/api/v2/auth/tokens", nil, `{"name":"headless test"}`)
	mid, mtok := minted["id"].(string), minted["token"].(string)
	_, listed, _ := call("GET", "/api/v2/auth/tokens", nil, "")
	if b, _ := json.Marshal(listed); !strings.Contains(string(b), mid) || strings.Contains(string(b), mtok) || strings.Contains(string(b), "hash") {
		t.Errorf("listed: %s", b)
	}
	if code, _, _ := call("GET", "/api/v2/version", with(lan, "Authorization", "Bearer "+mtok), ""); code != 200 {
		t.Error("minted token")
	}
	if code, _, _ := call("DELETE", "/api/v2/auth/tokens/"+mid, nil, ""); code != 200 {
		t.Error("revoke")
	}
	if code, _, _ := call("GET", "/api/v2/version", with(lan, "Authorization", "Bearer "+mtok), ""); code != 401 {
		t.Error("revoked token still works")
	}
	if code, _, _ := call("DELETE", "/api/v2/auth/tokens/"+mid, nil, ""); code != 404 {
		t.Error("revoke twice")
	}

	// request bodies fail as the TS kit reports them
	for body, want := range map[string]string{
		``:               `[{"message":"Invalid input: expected string, received undefined","path":"name"}]`,
		`{"name":"   "}`: `[{"message":"Too small: expected string to have >=1 characters","path":"name"}]`,
		`{"name":5}`:     `[{"message":"Invalid input: expected string, received number","path":"name"}]`,
		`[]`:             `[{"message":"Invalid input: expected object, received array","path":""}]`,
		`{"name":"` + strings.Repeat("x", 121) + `"}`: `[{"message":"Too big: expected string to have <=120 characters","path":"name"}]`,
	} {
		code, b, _ := call("POST", "/api/v2/auth/tokens", nil, body)
		var buf strings.Builder
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(b["error"].(map[string]any)["details"])
		details := strings.TrimSpace(buf.String())
		if code != 400 || details != want {
			t.Errorf("POST tokens %q: %d %s", body, code, details)
		}
	}
	if code, b, _ := call("POST", "/api/v2/auth/requests/x", nil, `{"decision":"maybe"}`); code != 400 || !strings.Contains(fmt.Sprint(b), "Invalid option") {
		t.Errorf("bad decision: %d %v", code, b)
	}
	if code, _, _ := call("POST", "/api/v2/auth/tokens", nil, `{bad`); code != 400 {
		t.Error("unparseable body")
	}
}

// A terminal WebSocket from another machine is refused with 401 before it upgrades.
func TestDeniedUpgrade(t *testing.T) {
	_, tokens := fixture(t)
	upgraded := false
	srv := httptest.NewServer(Gate(tokens, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { upgraded = true })))
	defer srv.Close()
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /api/runs/1/ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n"+
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n%s: 192.0.2.10\r\n\r\n", RemoteHeader)
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	// scripts/host-gate.mjs's DENIED, byte for byte.
	const tsDenied = `{"error":{"code":"unauthorized","message":"This StackBoard host needs a token for requests from another machine — sign in from the app, or run ` + "`stackboard token mint`" + ` on the host."}}`
	if res.StatusCode != 401 || upgraded || string(body) != tsDenied || res.Header.Get("Www-Authenticate") != "Bearer" {
		t.Errorf("upgrade: %d upgraded=%v %s", res.StatusCode, upgraded, body)
	}
}

// STRANGLER TRAP: the TypeScript host behind the proxy sees every request from loopback, so the
// gate must stamp the real peer — overwriting whatever a client sent — on what is forwarded.
func TestProxyStampsRealPeer(t *testing.T) {
	_, tokens := fixture(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Header.Get(RemoteHeader))
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	front := Gate(tokens, httputil.NewSingleHostReverseProxy(u))

	for _, c := range []struct{ peer, header, auth, want string }{
		{"127.0.0.1:1", "", "", "127.0.0.1"},                                // this machine
		{"127.0.0.1:1", "192.0.2.10", "Bearer " + plainA, "192.0.2.10"},     // via the LAN TLS proxy: passed through
		{"198.51.100.7:1", "127.0.0.1", "Bearer " + plainA, "198.51.100.7"}, // a LAN client claiming loopback
	} {
		req := httptest.NewRequest("GET", "/api/v2/tasks", nil)
		req.RemoteAddr = c.peer
		if c.header != "" {
			req.Header.Set(RemoteHeader, c.header)
		}
		if c.auth != "" {
			req.Header.Set("Authorization", c.auth)
		}
		rec := httptest.NewRecorder()
		front.ServeHTTP(rec, req)
		if rec.Code != 200 || rec.Body.String() != c.want {
			t.Errorf("%+v: upstream saw %d %q", c, rec.Code, rec.Body.String())
		}
	}
}
