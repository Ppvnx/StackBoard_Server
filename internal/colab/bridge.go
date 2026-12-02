package colab

// The protocol to Google's hosted Colab MCP (lib/colab_mcp.mjs), shared by the stdio bridge every
// session runs (`stackboard mcp colab`) and the probe. Why a bridge and not an http row: the server
// wants a Bearer access token that lives an hour, and a session lives for days — the bridge
// refreshes it from the credential's refresh token itself, the same for every harness.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// MCPURL is the hosted Colab MCP; TokenURL Google's token endpoint (variables for tests).
var (
	MCPURL   = "https://colaboratory.googleapis.com/mcp"
	TokenURL = "https://oauth2.googleapis.com/token"
)

var (
	authMu sync.Mutex
	cached *struct {
		key, token string
		until      time.Time
	}
)

// nodeCode is the errno name Node puts on a failed read (`e.code`), for the message a human acts on.
func nodeCode(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "ENOENT"
	case errors.Is(err, fs.ErrPermission):
		return "EACCES"
	}
	return err.Error()
}

// Auth is colabAuth: a live access token from the ADC `authorized_user` file at credPath, cached until
// two minutes before it expires and keyed by the file's CONTENT (a Connect that replaced the refresh
// token is a different file). Errors say what a human can act on.
func Auth(ctx context.Context, credPath string) (string, error) {
	raw, err := os.ReadFile(credPath)
	if err != nil {
		return "", fmt.Errorf("Colab is not connected — no credential at %s (%s)", credPath, nodeCode(err))
	}
	authMu.Lock()
	if c := cached; c != nil && c.key == string(raw) && time.Now().Before(c.until) {
		authMu.Unlock()
		return c.token, nil
	}
	authMu.Unlock()
	var c struct {
		Type         string `json:"type"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return "", err
	}
	if c.Type != "authorized_user" {
		return "", fmt.Errorf("%s is a %s credential — the Colab MCP needs a user sign-in", credPath, c.Type)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {c.ClientID}, "client_secret": {c.ClientSecret},
		"refresh_token": {c.RefreshToken}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, TokenURL, strings.NewReader(form.Encode()))
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var t struct {
		AccessToken string  `json:"access_token"`
		ExpiresIn   float64 `json:"expires_in"`
		Scope       string  `json:"scope"`
		Error       string  `json:"error"`
		Description string  `json:"error_description"`
	}
	_ = json.NewDecoder(res.Body).Decode(&t)
	if t.AccessToken == "" {
		why := t.Description
		if why == "" {
			why = t.Error
		}
		if why == "" {
			why = fmt.Sprintf("HTTP %d", res.StatusCode)
		}
		return "", errors.New("Google refused the Colab sign-in: " + why)
	}
	if !strings.Contains(t.Scope, "auth/colaboratory") {
		return "", errors.New("the Colab sign-in was granted without the Colab permission")
	}
	authMu.Lock()
	cached = &struct {
		key, token string
		until      time.Time
	}{string(raw), t.AccessToken, time.Now().Add(time.Duration((t.ExpiresIn - 120) * float64(time.Second)))}
	authMu.Unlock()
	return t.AccessToken, nil
}

// Post sends one JSON-RPC message with no client timeout (execute_code holds a call open up to
// 600 s). JSON answers only: the server is stateless and never streams.
func Post(ctx context.Context, message []byte, token string) (status int, text string, err error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, MCPURL, bytes.NewReader(message))
	req.Header.Set("authorization", "Bearer "+token)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "application/json, text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return res.StatusCode, string(b), err
}

// rpcError is a JSON-RPC error line, keys in the order the TS bridge writes them.
type rpcError struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func errorLine(id json.RawMessage, msg string) string {
	e := rpcError{JSONRPC: "2.0", ID: id}
	e.Error.Code, e.Error.Message = -32603, msg
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(e)
	return strings.TrimSuffix(b.String(), "\n")
}

// Reply is colabReply: what goes back to the session for one REQUEST — the server's JSON-RPC answer
// as one line, or a JSON-RPC error carrying the HTTP failure. Never silence: that hangs the tool call.
func Reply(id json.RawMessage, status int, text string) string {
	var body map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &body) == nil {
		if _, ok := body["id"]; ok {
			var b bytes.Buffer
			if json.Compact(&b, []byte(text)) == nil {
				return b.String()
			}
		}
	}
	return errorLine(id, fmt.Sprintf("Colab MCP answered HTTP %d: %s", status, sliceUTF16(text, 500)))
}

// RunBridge is `stackboard mcp colab` (mcp-servers/colab/server.mjs): stdio ⇄ the hosted Colab MCP.
// Each stdin line is one JSON-RPC message, POSTed with a fresh token; requests run concurrently and
// each gets exactly one line back carrying its id; notifications get nothing; unparseable lines are
// dropped. Returns once stdin ends and every request in flight has been answered.
func RunBridge(ctx context.Context, in io.Reader, out io.Writer, credPath string) error {
	var wmu sync.Mutex
	write := func(line string) {
		wmu.Lock()
		defer wmu.Unlock()
		_, _ = io.WriteString(out, line+"\n")
	}
	var wg sync.WaitGroup
	r := bufio.NewReader(in)
	for {
		line, err := r.ReadString('\n')
		if t := strings.TrimSpace(line); t != "" {
			var msg map[string]json.RawMessage
			if json.Unmarshal([]byte(t), &msg) == nil {
				id, hasID := msg["id"]
				var method string
				isRequest := hasID && json.Unmarshal(msg["method"], &method) == nil
				wg.Add(1)
				go func(body string) {
					defer wg.Done()
					tok, err := Auth(ctx, credPath)
					if err == nil {
						var status int
						var text string
						if status, text, err = Post(ctx, []byte(body), tok); err == nil {
							if isRequest {
								write(Reply(id, status, text))
							}
							return
						}
					}
					if isRequest {
						write(errorLine(id, err.Error()))
					}
				}(t)
			}
		}
		if err != nil {
			break
		}
	}
	wg.Wait()
	return nil
}
