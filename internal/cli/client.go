package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"time"
)

// request sends one call to the host. A body is JSON.stringify'd with a JSON content type; inside a
// Manager PTY, the Manager's id rides as x-stackboard-manager (when manager is set), so the server
// can tell a Manager-issued inject/answer from a human one and mark that Manager's turn handled.
func (c *cli) request(ctx context.Context, method, path string, body any, manager bool) (*http.Response, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader([]byte(stringify(body, false)))
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, nil, err
	}
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	if id := c.env("STACKBOARD_MANAGER_ID"); manager && id != "" {
		req.Header.Set("x-stackboard-manager", id)
	}
	// Any other StackBoard session (a task's agent, an aux pane, a chat) says so too, so the host can keep
	// the user's lane (`blocked`) for the user.
	if manager && (c.env("STACKBOARD_RUN_ID") != "" || c.env("STACKBOARD_AUX_ID") != "" || c.env("STACKBOARD_CHAT_ID") != "") {
		req.Header.Set("x-stackboard-session", "1")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return res, b, err
}

// api is a call that must succeed: an unreachable host or a non-2xx answer fails the command with the
// server's own message. 204 is nil.
func (c *cli) api(method, path string, body any) any {
	res, b, err := c.request(ctx(), method, path, body, true)
	if err != nil {
		// Node's fetch reports every network failure as "fetch failed".
		c.fail("cannot reach StackBoard at " + c.base + " — is the server running? Start it with `stackboard start`. (fetch failed)")
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		detail := ""
		// /api/v2 answers {error:{code,message,details}}; the retained transport routes {error:"…"}.
		if j, err := decodeJSON(b); err == nil {
			if e := get(j, "error"); truthy(e) {
				if s, ok := e.(string); ok {
					detail = ": " + s
				} else {
					detail = ": " + jsStr(get(e, "message"))
				}
			}
		}
		c.fail(method + " " + path + " → " + itoa(res.StatusCode) + detail)
	}
	if res.StatusCode == 204 {
		return nil
	}
	v, err := decodeJSON(b)
	if err != nil {
		c.fail(err.Error())
	}
	return v
}

// soft is apiSoft's answer: never a failure, so a verify step in setup cannot abort the wizard.
type soft struct {
	ok     bool
	status int
	data   any
}

// apiSoft is api without the exit: {ok,status,data}, v2's {error:{code,message}} flattened to the
// string every caller prints.
func (c *cli) apiSoft(method, path string, body any) soft {
	res, b, err := c.request(ctx(), method, path, body, false)
	if err != nil {
		return soft{false, 0, obj("error", "fetch failed")}
	}
	data, derr := decodeJSON(b)
	if derr != nil {
		data = nil
	}
	if o, ok := data.(*Obj); ok {
		if e, ok := o.Get("error").(*Obj); ok {
			o = o.Clone()
			o.Set("error", or(e.Get("message"), e.Get("code")))
			data = o
		}
	}
	return soft{res.StatusCode >= 200 && res.StatusCode <= 299, res.StatusCode, data}
}

// serverSettings is GET /api/v2/settings, at most once per invocation (setup reads its own).
func (c *cli) serverSettings() any {
	if c.settingsMemo == nil {
		c.settingsMemo = c.api("GET", "/api/v2/settings", nil)
	}
	return c.settingsMemo
}

// offExtensions are the ids the host reports enabled:false. Never fails: no host (or a slow one, 2 s)
// is an empty set — unknown = on — so `help` still prints everything with the server down.
func (c *cli) offExtensions() map[string]bool {
	if c.offMemo != nil {
		return c.offMemo
	}
	c.offMemo = map[string]bool{}
	cx, cancel := context.WithTimeout(ctx(), 2*time.Second)
	defer cancel()
	res, b, err := c.request(cx, "GET", "/api/v2/extensions", nil, false)
	if err != nil || res.StatusCode < 200 || res.StatusCode > 299 {
		return c.offMemo
	}
	j, _ := decodeJSON(b)
	for _, e := range items(get(j, "items")) {
		if v, ok := get(e, "enabled").(bool); ok && !v {
			c.offMemo[jsStr(get(e, "id"))] = true
		}
	}
	return c.offMemo
}

// serverUp: a plain v2 status read never probes — the cheapest liveness check the host offers. Bounded,
// because a listener that takes the connection and never answers is no host (and hung `start` forever),
// and the body must be the host's: a 2xx from something else on the port is no host either.
func (c *cli) serverUp() bool { return c.statusOK(10 * time.Second) }

func (c *cli) statusOK(timeout time.Duration) bool {
	cx := ctx()
	if timeout > 0 {
		var cancel context.CancelFunc
		cx, cancel = context.WithTimeout(cx, timeout)
		defer cancel()
	}
	res, b, err := c.request(cx, "GET", "/api/v2/status", nil, false)
	if err != nil || res.StatusCode < 200 || res.StatusCode > 299 {
		return false
	}
	j, _ := decodeJSON(b)
	return get(j, "items") != nil
}

func itoa(n int) string { return jsNumberString(float64(n)) }
