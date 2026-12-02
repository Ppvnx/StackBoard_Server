// Package ssobrowser is lib/sso_browser.mjs: Chrome driven over RAW CDP — never Playwright, whose
// browser download would triple the host bundle — on a dedicated profile beside the database. A
// caller's headful sign-in (Colab's and Grafana's Connect) and the headless reads that ride the
// session it left (the Colab balance) both go through EvaluateAfterSignIn. RunHeadless is the
// profile-less one-shot (internal/mermaid renders in it).
//
// Six CDP methods: Target.getTargets, Target.attachToTarget {flatten}, Runtime.evaluate
// {returnByValue, awaitPromise}, Network.getCookies, Browser.close — over one websocket whose pending
// calls all fail the moment it closes, so a Chrome that dies under a run fails the run instead of
// hanging it. approveInBrowser (the device-grant clicker) is not ported: no Go caller (the SSO keeper
// moved into an installed extension that carries its own copy).
package ssobrowser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// ChromePaths is where this machine may keep Chrome, in order; the first that exists wins.
var ChromePaths = []string{
	"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
	"/Applications/Chromium.app/Contents/MacOS/Chromium",
	"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
	"/usr/bin/google-chrome",
	"/usr/bin/chromium",
}

// FindChrome is the first of paths that exists, or "".
func FindChrome(paths []string) string {
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// ── the profile lock ─────────────────────────────────────────────────────

type holder struct {
	host string
	pid  int
}

// lockHolder reads SingletonLock (a symlink to `<hostname>-<pid>`); nil when there is no lock.
func lockHolder(dir string) *holder {
	target, err := os.Readlink(filepath.Join(dir, "SingletonLock"))
	if err != nil {
		return nil
	}
	cut := strings.LastIndex(target, "-")
	h := &holder{}
	if cut >= 0 {
		h.host = target[:cut]
	}
	if pid, err := strconv.Atoi(target[cut+1:]); err == nil && pid > 0 {
		h.pid = pid
	}
	return h
}

func removeLock(dir string) {
	for _, n := range []string{"SingletonLock", "SingletonCookie", "SingletonSocket"} {
		_ = os.Remove(filepath.Join(dir, n)) // a lock we cannot remove is one Chrome will arbitrate
	}
}

// ClearStaleProfileLock clears Chrome's profile lock when the process that took it is GONE (or on
// another machine): a killed Chrome leaves it, and the next launch then hands its URL to nobody and
// exits without ever opening its debugging port. alive treats EPERM as alive — deleting a live
// instance's lock is the mistake to avoid.
func ClearStaleProfileLock(dir string, alive func(pid int) bool) bool {
	h := lockHolder(dir)
	if h == nil {
		return false
	}
	self, _ := os.Hostname()
	if h.host == self && h.pid != 0 && alive(h.pid) {
		return false
	}
	removeLock(dir)
	return true
}

const ownerFile = ".stackboard-chrome.json"

// Owner is which Chrome WE last put on a profile, written at spawn.
type Owner struct {
	PID       int   `json:"pid"`
	Headful   bool  `json:"headful"`
	StartedAt int64 `json:"startedAt,omitempty"` // ms; 0 = an older host wrote it (never "abandoned")
}

func readOwner(dir string) *Owner {
	b, err := os.ReadFile(filepath.Join(dir, ownerFile))
	if err != nil {
		return nil
	}
	var o Owner
	if json.Unmarshal(b, &o) != nil {
		return nil
	}
	return &o
}

// HeadfulAbandoned is how long a headful sign-in window is somebody's business.
const HeadfulAbandoned = 10 * time.Minute

// Claim is reclaimProfile's verdict: none | cleared | killed | busy. Headful is nil when the holder
// is a Chrome we never recorded.
type Claim struct {
	Action  string
	PID     int
	Headful *bool
}

// ReclaimOpts are reclaimProfile's seams (tests stub them).
type ReclaimOpts struct {
	Alive func(pid int) bool
	Kill  func(pid int) error
	Now   time.Time
}

// ReclaimProfile gets a profile launchable, or says why not: a dead holder → cleared; OUR own
// headless Chrome, or our headful one past HeadfulAbandoned → killed; anything else alive → busy.
func ReclaimProfile(dir string, o ReclaimOpts) Claim {
	if o.Alive == nil {
		o.Alive = pidAlive
	}
	if o.Kill == nil {
		o.Kill = killPid
	}
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	if ClearStaleProfileLock(dir, o.Alive) {
		return Claim{Action: "cleared"}
	}
	h := lockHolder(dir)
	if h == nil {
		return Claim{Action: "none"}
	}
	owner := readOwner(dir)
	if owner != nil && owner.PID == h.pid {
		abandoned := owner.Headful && owner.StartedAt != 0 && o.Now.UnixMilli()-owner.StartedAt >= HeadfulAbandoned.Milliseconds()
		headful := owner.Headful
		if !owner.Headful || abandoned {
			_ = o.Kill(h.pid)
			removeLock(dir)
			return Claim{Action: "killed", PID: h.pid, Headful: &headful}
		}
		return Claim{Action: "busy", PID: h.pid, Headful: &headful}
	}
	return Claim{Action: "busy", PID: h.pid}
}

// ── the CDP client ───────────────────────────────────────────────────────

type cdp struct {
	ws      *websocket.Conn
	mu      sync.Mutex
	next    int
	pending map[int]chan reply
	dead    chan struct{}
	why     string
	timeout time.Duration // per call; 0 = callTimeout
}

type reply struct {
	result json.RawMessage
	err    error
}

const callTimeout = 15 * time.Second

func dial(ctx context.Context, url string) (*cdp, error) {
	ws, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(256 << 20)
	c := &cdp{ws: ws, pending: map[int]chan reply{}, dead: make(chan struct{})}
	go c.read()
	return c, nil
}

func (c *cdp) read() {
	for {
		_, b, err := c.ws.Read(context.Background())
		if err != nil {
			c.fail("the browser went away (debugger socket closed)")
			return
		}
		var msg struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(b, &msg) != nil || msg.ID == 0 {
			continue
		}
		c.mu.Lock()
		ch := c.pending[msg.ID]
		delete(c.pending, msg.ID)
		c.mu.Unlock()
		if ch == nil {
			continue
		}
		if msg.Error != nil {
			ch <- reply{err: errors.New(msg.Error.Message)}
		} else {
			ch <- reply{result: msg.Result}
		}
	}
}

// fail rejects every pending call: the socket is gone.
func (c *cdp) fail(why string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.dead:
		return
	default:
	}
	c.why = why
	close(c.dead)
	for id, ch := range c.pending {
		delete(c.pending, id)
		ch <- reply{err: errors.New(why)}
	}
}

func (c *cdp) alive() bool {
	select {
	case <-c.dead:
		return false
	default:
		return true
	}
}

func (c *cdp) send(method string, params any, sessionID string, out any) error {
	if params == nil {
		params = map[string]any{}
	}
	c.mu.Lock()
	if !c.alive() {
		c.mu.Unlock()
		return errors.New("the browser went away (debugger socket closed)")
	}
	c.next++
	id := c.next
	ch := make(chan reply, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	msg := map[string]any{"id": id, "method": method, "params": params}
	if sessionID != "" {
		msg["sessionId"] = sessionID
	}
	b, _ := json.Marshal(msg)
	timeout := c.timeout
	if timeout == 0 {
		timeout = callTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := c.ws.Write(ctx, websocket.MessageText, b); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if out != nil {
			return json.Unmarshal(r.result, out)
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("%s did not answer within %ds", method, int(timeout/time.Second))
	}
}

func (c *cdp) close() { _ = c.ws.CloseNow() }

// waitForCdp polls Chrome's HTTP endpoint until the debugger is up.
func waitForCdp(port int, deadline time.Time) (string, error) {
	for time.Now().Before(deadline) {
		res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", port))
		if err == nil {
			var v struct {
				URL string `json:"webSocketDebuggerUrl"`
			}
			ok := res.StatusCode == http.StatusOK && json.NewDecoder(res.Body).Decode(&v) == nil
			res.Body.Close()
			if ok {
				return v.URL, nil
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return "", errors.New("Chrome's debugger never came up (is a window already open on the approval profile?)")
}

// ── the sign-in ──────────────────────────────────────────────────────────

// Options are evaluateAfterSignIn's: open URL on ProfileDir and evaluate Expression in the tab every
// two seconds until it answers something other than null. CookiesFor names a URL whose cookies the
// tab holds, handed back on success. Headless rides the session an earlier headful run left.
type Options struct {
	URL, ProfileDir, Expression, CookiesFor string
	Headless                                bool
	Timeout                                 time.Duration // 0 = 10 minutes
	Chrome                                  string        // "" = FindChrome(ChromePaths)
}

// Result is the sign-in's outcome; Detail says why when OK is false.
type Result struct {
	OK      bool
	Value   any
	Cookies []map[string]any
	Detail  string
}

// EvaluateAfterSignIn is evaluateAfterSignIn: no clicking — a human signs in and the expression
// waits for the page to be theirs; a navigation mid-evaluate is a page turning, the window closing
// is the user giving up. Chrome is always torn down: Browser.close, its exit awaited (it writes its
// cookie store AFTER answering), then the whole process group killed.
func EvaluateAfterSignIn(o Options) Result {
	chrome := o.Chrome
	if chrome == "" {
		chrome = FindChrome(ChromePaths)
	}
	if chrome == "" {
		return Result{Detail: "no Chrome/Chromium found"}
	}
	if o.Timeout == 0 {
		o.Timeout = 10 * time.Minute
	}
	_ = os.MkdirAll(o.ProfileDir, 0o755)
	if c := ReclaimProfile(o.ProfileDir, ReclaimOpts{}); c.Action == "busy" {
		return Result{Detail: fmt.Sprintf("a sign-in window is already open (pid %d) — finish it, or quit that Chrome with ⌘Q", c.PID)}
	}
	port := 9400 + rand.IntN(400)
	args := []string{fmt.Sprintf("--remote-debugging-port=%d", port), "--user-data-dir=" + o.ProfileDir, "--no-first-run",
		"--no-default-browser-check", "--remote-allow-origins=*"}
	if o.Headless {
		args = append(args, "--headless=new")
	}
	cmd := exec.Command(chrome, append(args, o.URL)...)
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return Result{Detail: err.Error()}
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	if b, err := json.Marshal(Owner{PID: cmd.Process.Pid, Headful: !o.Headless, StartedAt: time.Now().UnixMilli()}); err == nil {
		_ = os.WriteFile(filepath.Join(o.ProfileDir, ownerFile), b, 0o644) // best effort: else the next launch says busy
	}
	deadline := time.Now().Add(o.Timeout)
	var c *cdp
	defer func() { shutdown(c, cmd, exited) }()
	cdpDeadline := deadline
	if d := time.Now().Add(20 * time.Second); d.Before(cdpDeadline) {
		cdpDeadline = d
	}
	wsURL, err := waitForCdp(port, cdpDeadline)
	if err != nil {
		return Result{Detail: err.Error()}
	}
	if c, err = dial(context.Background(), wsURL); err != nil {
		return Result{Detail: err.Error()}
	}
	closed := Result{Detail: "the sign-in window was closed"}
	var targetID, sessionID string
	for time.Now().Before(deadline) {
		if !c.alive() {
			return closed
		}
		var targets struct {
			TargetInfos []struct {
				TargetID string `json:"targetId"`
				Type     string `json:"type"`
				URL      string `json:"url"`
			} `json:"targetInfos"`
		}
		if err := c.send("Target.getTargets", nil, "", &targets); err != nil {
			return Result{Detail: err.Error()}
		}
		page := ""
		for _, t := range targets.TargetInfos {
			if t.Type == "page" && !strings.HasPrefix(t.URL, "devtools:") {
				page = t.TargetID
				break
			}
		}
		if page == "" {
			return closed
		}
		if v, ok := evaluate(c, page, &targetID, &sessionID, o.Expression); ok {
			r := Result{OK: true, Value: v, Cookies: []map[string]any{}, Detail: "signed in"}
			if o.CookiesFor != "" {
				var got struct {
					Cookies []map[string]any `json:"cookies"`
				}
				if err := c.send("Network.getCookies", map[string]any{"urls": []string{o.CookiesFor}}, sessionID, &got); err != nil {
					return Result{Detail: err.Error()}
				}
				if got.Cookies != nil {
					r.Cookies = got.Cookies
				}
			}
			return r
		}
		time.Sleep(2 * time.Second)
	}
	return Result{Detail: fmt.Sprintf("no sign-in within %d minutes", int((o.Timeout+30*time.Second)/time.Minute))}
}

// shutdown tears a Chrome down: Browser.close, its exit awaited (it writes its cookie store AFTER
// answering), then the whole process group killed. c may be nil (never dialled).
func shutdown(c *cdp, cmd *exec.Cmd, exited <-chan struct{}) {
	if c != nil && c.alive() {
		done := make(chan struct{})
		go func() { _ = c.send("Browser.close", nil, "", nil); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
	select {
	case <-exited:
	case <-time.After(8 * time.Second):
	}
	killGroup(cmd.Process.Pid)
	if c != nil {
		c.close()
	}
}

// evaluate runs the expression in the page (attaching when the page changed); ok is false for a
// null answer and for a page turning mid-evaluate.
func evaluate(c *cdp, page string, targetID, sessionID *string, expr string) (any, bool) {
	if *targetID != page {
		var att struct {
			SessionID string `json:"sessionId"`
		}
		if c.send("Target.attachToTarget", map[string]any{"targetId": page, "flatten": true}, "", &att) != nil {
			return nil, false
		}
		*targetID, *sessionID = page, att.SessionID
	}
	var res struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
	}
	if c.send("Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true}, *sessionID, &res) != nil {
		return nil, false
	}
	return res.Result.Value, res.Result.Value != nil
}

// ── the headless one-shot ────────────────────────────────────────────────

// RunHeadless evaluates scripts, in order, in the about:blank page of a fresh headless Chrome on a
// throwaway profile, and returns the last one's value as JSON. A script that throws is an error.
// ctx ending kills the browser (failing the call in flight); Chrome is always torn down and its
// profile removed.
func RunHeadless(ctx context.Context, chrome string, scripts ...string) (json.RawMessage, error) {
	profile, err := os.MkdirTemp("", "stackboard-headless-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(profile) // runs last: after Chrome has exited
	cmd := exec.Command(chrome, "--headless=new", "--remote-debugging-port=0", "--user-data-dir="+profile,
		"--no-first-run", "--no-default-browser-check", "--remote-allow-origins=*", "about:blank")
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	var c *cdp
	defer func() { shutdown(c, cmd, exited) }()
	defer context.AfterFunc(ctx, func() { killGroup(cmd.Process.Pid) })()

	// --remote-debugging-port=0: Chrome names the port it took (and the browser's path) in the profile.
	var wsURL string
	for wsURL == "" {
		if b, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort")); err == nil {
			if l := strings.Split(strings.TrimSpace(string(b)), "\n"); len(l) == 2 {
				wsURL = "ws://127.0.0.1:" + l[0] + l[1]
				break
			}
		}
		select {
		case <-exited:
			return nil, errors.New("Chrome exited before its debugger came up")
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if c, err = dial(ctx, wsURL); err != nil {
		return nil, err
	}
	if d, ok := ctx.Deadline(); ok {
		c.timeout = time.Until(d) + time.Second // ctx's own end kills Chrome first
	}
	var targets struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfos"`
	}
	if err := c.send("Target.getTargets", nil, "", &targets); err != nil {
		return nil, err
	}
	page := ""
	for _, t := range targets.TargetInfos {
		if t.Type == "page" {
			page = t.TargetID
			break
		}
	}
	if page == "" {
		return nil, errors.New("headless Chrome opened no page")
	}
	var att struct {
		SessionID string `json:"sessionId"`
	}
	if err := c.send("Target.attachToTarget", map[string]any{"targetId": page, "flatten": true}, "", &att); err != nil {
		return nil, err
	}
	var last json.RawMessage
	for _, js := range scripts {
		var res struct {
			Result struct {
				Value json.RawMessage `json:"value"`
			} `json:"result"`
			ExceptionDetails *struct {
				Text      string `json:"text"`
				Exception struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if err := c.send("Runtime.evaluate", map[string]any{"expression": js, "returnByValue": true, "awaitPromise": true}, att.SessionID, &res); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		if e := res.ExceptionDetails; e != nil {
			if e.Exception.Description != "" {
				return nil, errors.New(e.Exception.Description)
			}
			return nil, errors.New(e.Text)
		}
		last = res.Result.Value
	}
	return last, nil
}
