//go:build conformance

package apiv2

// The host's token gate and the sign-in requests that hand a device its token. "Another machine" is
// simulated the way the LAN TLS proxy names one: `x-stackboard-remote` on a loopback request — the one
// place the gate believes a header over the socket.

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

// authLAN is TEST-NET-1: never this machine.
var authLAN = []string{"x-stackboard-remote", "192.0.2.10"}

func authBearer(token string) []string {
	return append(append([]string{}, authLAN...), "authorization", "Bearer "+token)
}

// authUpgradeStatus is the status line the gate answers a WebSocket upgrade with.
func authUpgradeStatus(t *testing.T, path string, hdr ...string) int {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(H.BaseURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	req := Request(t, "GET", path, nil, append(hdr, "connection", "Upgrade", "upgrade", "websocket",
		"sec-websocket-version", "13", "sec-websocket-key", "dGhlIHNhbXBsZSBub25jZQ==")...)
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode
}

func TestAuth(t *testing.T) {
	t.Run("lets this machine in with no token", func(t *testing.T) {
		Status(t, Do(t, "GET", "/api/v2/version", nil), 200)
	})

	t.Run("refuses another machine without a token, in the v2 error shape", func(t *testing.T) {
		r := Do(t, "GET", "/api/v2/version", nil, authLAN...)
		Status(t, r, 401)
		Eq(t, r.JSON.Get("error", "code"), "unauthorized")
	})

	t.Run("refuses a wrong token", func(t *testing.T) {
		Status(t, Do(t, "GET", "/api/v2/version", nil, authBearer("sbt_nope")...), 401)
	})

	t.Run("refuses a terminal WebSocket from another machine before it upgrades", func(t *testing.T) {
		Eq(t, authUpgradeStatus(t, "/api/runs/1/ws", authLAN...), 401)
	})

	t.Run("keeps the front door open: hello", func(t *testing.T) {
		r := Do(t, "GET", "/api/v2/auth/hello", nil, authLAN...)
		Status(t, r, 200)
		Eq(t, r.JSON.Get("app"), "stackboard")
		Eq(t, r.JSON.Get("name").Type(), "string")
	})

	t.Run("does not open the pending list to another machine", func(t *testing.T) {
		Status(t, Do(t, "GET", "/api/v2/auth/requests", nil, authLAN...), 401)
	})

	t.Run("approve: the device collects a token once, and it works", func(t *testing.T) {
		created := Do(t, "POST", "/api/v2/auth/requests", J{"name": "Test Phone"}, authLAN...)
		Status(t, created, 200)
		id, secret := created.JSON.Get("id").Str(), created.JSON.Get("secret").Str()

		pending := Do(t, "GET", "/api/v2/auth/requests", nil)
		Status(t, pending, 200)
		row := pending.JSON.Get("requests").ByID(id)
		True(t, !row.Null(), "the request is listed for every client")
		Eq(t, row.Get("name"), "Test Phone")
		Eq(t, row.Get("address"), "192.0.2.10", "the address is the device's, not the proxy's loopback")

		wrong := Do(t, "GET", fmt.Sprintf("/api/v2/auth/requests/%s?secret=wrong", id), nil, authLAN...)
		Eq(t, wrong.Status, 404, "a wrong secret is indistinguishable from no request")

		waiting := Do(t, "GET", fmt.Sprintf("/api/v2/auth/requests/%s?secret=%s", id, secret), nil, authLAN...)
		Eq(t, waiting.JSON, J{"status": "pending"})

		approved := Do(t, "POST", fmt.Sprintf("/api/v2/auth/requests/%s", id), J{"decision": "approve"})
		Status(t, approved, 200)
		again := Do(t, "POST", fmt.Sprintf("/api/v2/auth/requests/%s", id), J{"decision": "approve"})
		Eq(t, again.Status, 409, "only the first answer counts")

		collected := Do(t, "GET", fmt.Sprintf("/api/v2/auth/requests/%s?secret=%s", id, secret), nil, authLAN...)
		Eq(t, collected.JSON.Get("status"), "approved")
		Match(t, collected.JSON.Get("token").Str(), `^sbt_`)
		twice := Do(t, "GET", fmt.Sprintf("/api/v2/auth/requests/%s?secret=%s", id, secret), nil, authLAN...)
		Eq(t, twice.Status, 404, "the token is handed over exactly once")

		Status(t, Do(t, "GET", "/api/v2/version", nil, authBearer(collected.JSON.Get("token").Str())...), 200)
	})

	t.Run("deny: the device hears no, and gets nothing", func(t *testing.T) {
		body := Do(t, "POST", "/api/v2/auth/requests", J{"name": "Stranger"}, authLAN...).JSON
		id := body.Get("id").Str()
		Status(t, Do(t, "POST", fmt.Sprintf("/api/v2/auth/requests/%s", id), J{"decision": "deny"}), 200)
		poll := Do(t, "GET", fmt.Sprintf("/api/v2/auth/requests/%s?secret=%s", id, body.Get("secret").Str()), nil, authLAN...)
		Eq(t, poll.JSON, J{"status": "denied"})
	})

	t.Run("a token minted by hand works until it is revoked", func(t *testing.T) {
		minted := Do(t, "POST", "/api/v2/auth/tokens", J{"name": "headless test"})
		Status(t, minted, 200)
		id, token := minted.JSON.Get("id"), minted.JSON.Get("token").Str()

		listed := Do(t, "GET", "/api/v2/auth/tokens", nil)
		True(t, listed.JSON.Get("tokens").Some(func(x V) bool {
			return x.Get("id").Is(id) && !x.Has("token") && !x.Has("hash")
		}), "listed, value never")

		Eq(t, Do(t, "GET", "/api/v2/version", nil, authBearer(token)...).Status, 200)
		Eq(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/auth/tokens/%v", id.Raw()), nil).Status, 200)
		Eq(t, Do(t, "GET", "/api/v2/version", nil, authBearer(token)...).Status, 401)
		Eq(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/auth/tokens/%v", id.Raw()), nil).Status, 404)
	})
}
