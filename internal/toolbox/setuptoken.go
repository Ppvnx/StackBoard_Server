package toolbox

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// The multi-step capture of a long-lived OAuth token out of the interactive `claude setup-token`:
// the CLI needs a TTY, so it runs in a PTY; its output is watched for the authorization URL, the code
// the user pastes back is typed into it, and its output is watched for the printed sk-ant-… token.
// Sessions are memory-only and short-lived, never on disk.

const (
	sessionTTL   = 10 * time.Minute
	urlTimeout   = 30 * time.Second
	tokenTimeout = 30 * time.Second
	errorPoll    = 250 * time.Millisecond
)

// JavaScript's \s and \S, spelled out: RE2's are ASCII-only.
const (
	ws    = `\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}`
	nonWS = `[^` + ws + `]`
)

var (
	// CSI, OSC (ending in BEL or ST — Claude Code's hyperlink wrappers use ST), single-char escapes,
	// and \r, so the matches survive the TUI's redraws.
	ansiRe     = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b\[[0-9;?]*[A-Za-z]|\x1b[()][AB012]|\x1b[=>]|\x1b[78]|\r`)
	wrappedURL = regexp.MustCompile(`(https?://` + nonWS + `+)\n([A-Za-z0-9%&=_\-./?#]+)`)
	authURL    = regexp.MustCompile(`(?i)https?://` + nonWS + `*/oauth/authorize` + nonWS + `*`)
	anyURL     = regexp.MustCompile(`(?i)https?://` + nonWS + `+`)
	urlTrail   = regexp.MustCompile(`[)\].,;:!?]+$`)
	// Long-lived OAuth tokens are sk-ant-oat01-… today; any sk-ant-<word>-<base64ish> absorbs a prefix change.
	tokenRe  = regexp.MustCompile(`sk-ant-[a-z0-9]+-[A-Za-z0-9_\-]{20,}`)
	sentinel = regexp.MustCompile(`(?i)Store[` + ws + `]{0,4}this[` + ws + `]{0,4}token|Use[` + ws + `]{0,4}this[` + ws + `]{0,4}token|You[` + ws + `]{0,4}won['’]?t[` + ws + `]{0,4}be|export[` + ws + `]{0,4}CLAUDE_CODE_OAUTH_TOKEN`)
	spaces   = regexp.MustCompile(`[` + ws + `]+`)
	oauthErr = regexp.MustCompile(`(?i)OAuth error[^\n]*|Invalid[^\n]*code[^\n]*`)
	invalid  = regexp.MustCompile(`(?i)OAuth error|Invalid[` + ws + `]+code`)
)

func stripANSI(s string) string { return ansiRe.ReplaceAllString(s, "") }

// unwrapURLs splices a URL hard-wrapped across lines back together (the PTY is 4000 columns wide so
// this rarely fires), looping until nothing changes: a URL may be split many times.
func unwrapURLs(s string) string {
	for {
		next := wrappedURL.ReplaceAllString(s, "$1$2")
		if next == s {
			return s
		}
		s = next
	}
}

// findURL is the authorization URL in cleaned output — the OAuth /authorize one over any other (logo
// links, etc) — minus trailing punctuation; "" until one is printed.
func findURL(c string) string {
	m := authURL.FindString(c)
	if m == "" {
		m = anyURL.FindString(c)
	}
	return urlTrail.ReplaceAllString(m, "")
}

func clean(buf []byte) string { return unwrapURLs(stripANSI(string(buf))) }

// tokenIn extracts the token from cleaned output, or "". Terminal cursor positioning puts newlines and
// spaces inside the printed token, so whitespace in the candidate region is collapsed — after cutting
// at the prose that follows it ("Store this token…"), which is alphanumeric too.
func tokenIn(c string) string {
	at := strings.Index(c, "sk-ant-")
	if at < 0 {
		return ""
	}
	slice := []rune(c[at:])
	if len(slice) > 1024 {
		slice = slice[:1024]
	}
	region := string(slice)
	if loc := sentinel.FindStringIndex(region); loc != nil && loc[0] > 0 {
		region = region[:loc[0]]
	}
	return tokenRe.FindString(spaces.ReplaceAllString(region, ""))
}

// promise is a settle-once result, the shape of the TS session's two promises.
type promise struct {
	done  chan struct{}
	value string
	err   error
}

func newPromise() *promise { return &promise{done: make(chan struct{})} }

// settle resolves (err nil) or rejects; only the first call counts. Callers hold the session lock.
func (p *promise) settle(v string, err error) {
	select {
	case <-p.done:
	default:
		p.value, p.err = v, err
		close(p.done)
	}
}

type session struct {
	mu      sync.Mutex
	cmd     *exec.Cmd
	tty     *os.File
	buf     []byte
	url     string
	done    bool
	expires time.Time
	urlP    *promise
	tokenP  *promise
}

// kill hangs the CLI up (node-pty's default signal); already gone is fine.
func (s *session) kill() {
	if s.cmd.Process != nil {
		_ = signalHangup(s.cmd.Process)
	}
}

// SetupTokens holds the live capture sessions.
type SetupTokens struct {
	// Command is the CLI and its arguments; nil is `claude setup-token`.
	Command []string

	mu       sync.Mutex
	sessions map[string]*session
}

func (t *SetupTokens) get(id string) *session {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sessions[id]
}

func (t *SetupTokens) drop(id string) {
	t.mu.Lock()
	delete(t.sessions, id)
	t.mu.Unlock()
}

// gc drops expired and finished sessions, killing any CLI still attached.
func (t *SetupTokens) gc() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, s := range t.sessions {
		s.mu.Lock()
		if s.done || time.Now().After(s.expires) {
			s.kill()
			delete(t.sessions, id)
		}
		s.mu.Unlock()
	}
}

// Start spawns the CLI and returns once it has printed its authorization URL. It fails — and the
// session is gone — when the CLI exits or stays silent for 30 s.
func (t *SetupTokens) Start() (id, url string, err error) {
	t.gc()
	id = "sut_" + uuid()
	argv := t.Command
	if argv == nil {
		argv = []string{"claude", "setup-token"}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	// BROWSER=echo: present the URL instead of opening a browser server-side.
	cmd.Env = append(os.Environ(), "BROWSER=echo", "TERM=xterm-256color")
	// Wide, so the ~250-char auth URL is not hard-wrapped.
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 4000, Rows: 32})
	if err != nil {
		// node-pty spawns a missing binary and reports its exit with nothing printed; say the same.
		return "", "", errors.New("claude setup-token exited")
	}
	s := &session{cmd: cmd, tty: tty, expires: time.Now().Add(sessionTTL), urlP: newPromise(), tokenP: newPromise()}
	t.mu.Lock()
	if t.sessions == nil {
		t.sessions = map[string]*session{}
	}
	t.sessions[id] = s
	t.mu.Unlock()

	read := make(chan struct{})
	go func() { // output
		defer close(read)
		chunk := make([]byte, 32*1024)
		for {
			n, err := tty.Read(chunk)
			if n > 0 {
				s.mu.Lock()
				s.buf = append(s.buf, chunk[:n]...)
				c := clean(s.buf)
				if s.url == "" {
					if s.url = findURL(c); s.url != "" {
						s.urlP.settle(s.url, nil)
					}
				}
				if tok := tokenIn(c); tok != "" && !s.done {
					s.done = true
					s.tokenP.settle(tok, nil)
					s.kill()
				}
				s.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	go func() { // exit
		_ = cmd.Wait()
		select { // let the last output land; a grandchild holding the PTY open must not wedge us
		case <-read:
		case <-time.After(200 * time.Millisecond):
		}
		_ = tty.Close()
		s.mu.Lock()
		if !s.done {
			// The buffer's tail, so a client can show what went wrong.
			tail := strings.TrimSpace(tailRunes(string(s.buf), 400))
			if tail == "" {
				tail = "claude setup-token exited"
			}
			s.urlP.settle("", errors.New(tail))
			s.tokenP.settle("", errors.New(tail))
		}
		s.done = true
		s.mu.Unlock()
		t.drop(id)
	}()
	timer := time.AfterFunc(urlTimeout, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.url == "" && !s.done {
			s.urlP.settle("", errors.New("timed out waiting for auth URL"))
			s.kill()
		}
	})
	defer timer.Stop()

	<-s.urlP.done
	if s.urlP.err != nil {
		t.drop(id)
		return "", "", s.urlP.err
	}
	return id, s.urlP.value, nil
}

// errTranscript is a submit failure carrying the cleaned transcript (nil once the session is gone).
type errTranscript struct {
	msg        string
	transcript *string
}

func (e *errTranscript) Error() string { return e.msg }

// Submit types the pasted OAuth code into the waiting CLI and returns the captured token. It fails
// with what the CLI actually said ("OAuth error: Invalid code") rather than waiting out the timeout
// for a token that is never coming.
func (t *SetupTokens) Submit(id, code string) (string, error) {
	s := t.get(id)
	if s == nil {
		return "", &errTranscript{msg: "session expired"}
	}
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return "", &errTranscript{msg: "session already finished"}
	}
	// Only whitespace is stripped: the code's format is not ours to assume. Output that arrives
	// AFTER the code is told apart from what was already on screen by the baseline.
	code = spaces.ReplaceAllString(code, "")
	baseline := len(s.buf)
	// Plain input, not a bracketed paste: setup-token does not enable bracketed-paste mode, so the
	// wrapper would reach readline as literal bytes and corrupt the code.
	_, _ = s.tty.Write([]byte(code + "\r"))
	s.mu.Unlock()

	fail := func(msg string) (string, error) {
		return "", &errTranscript{msg: msg, transcript: t.Transcript(id)}
	}
	tick := time.NewTicker(errorPoll)
	defer tick.Stop()
	deadline := time.NewTimer(tokenTimeout)
	defer deadline.Stop()
	for {
		select {
		case <-s.tokenP.done:
			if s.tokenP.err != nil {
				return fail(s.tokenP.err.Error())
			}
			return s.tokenP.value, nil
		case <-tick.C:
			s.mu.Lock()
			fresh := ""
			if len(s.buf) > baseline {
				fresh = stripANSI(string(s.buf[baseline:]))
			}
			s.mu.Unlock()
			if invalid.MatchString(fresh) {
				msg := oauthErr.FindString(fresh)
				if msg == "" {
					msg = "OAuth error from claude setup-token"
				}
				return fail(msg)
			}
		case <-deadline.C:
			return fail("timed out waiting for token")
		}
	}
}

// Transcript is the cleaned output so far (its last 2000 characters), or nil when the session is gone.
func (t *SetupTokens) Transcript(id string) *string {
	s := t.get(id)
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tr := tailRunes(clean(s.buf), 2000)
	return &tr
}

// State is a live session's url, done flag and whole cleaned transcript; ok false when it is gone.
func (t *SetupTokens) State(id string) (url string, done bool, transcript string, ok bool) {
	s := t.get(id)
	if s == nil {
		return "", false, "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.url, s.done, clean(s.buf), true
}

// Cancel kills a capture in flight; a session already gone is a no-op.
func (t *SetupTokens) Cancel(id string) {
	s := t.get(id)
	if s == nil {
		return
	}
	s.mu.Lock()
	s.kill()
	s.done = true
	s.mu.Unlock()
	t.drop(id)
}

// tokenState is setupTokenSchema: one shape for all four actions, every key always present.
type tokenState struct {
	SessionID  *string `json:"session_id"`
	URL        *string `json:"url"`
	Token      *string `json:"token"`
	Done       bool    `json:"done"`
	Transcript *string `json:"transcript"`
}

// handle is POST /api/v2/launchers/setup-token. A failure is nearly always the user's — a stale
// session, a mistyped code, the CLI declining — so it is invalid_request, carrying the transcript.
func (t *SetupTokens) handle(r *http.Request) (any, error) {
	var b struct {
		Action    string `json:"action"`
		SessionID string `json:"session_id"`
		Code      string `json:"code"`
	}
	if err := api.ReadJSON(r, &b); err != nil {
		return nil, err
	}
	sid := &b.SessionID
	switch b.Action {
	case "start":
		id, url, err := t.Start()
		if err != nil {
			return nil, api.Invalid(err.Error(), nil)
		}
		return tokenState{SessionID: &id, URL: &url}, nil
	case "status":
		url, done, transcript, ok := t.State(b.SessionID)
		if !ok {
			return nil, api.NotFound("setup-token session " + jsonString(b.SessionID))
		}
		var u *string
		if url != "" {
			u = &url
		}
		return tokenState{SessionID: sid, URL: u, Done: done, Transcript: &transcript}, nil
	case "cancel":
		t.Cancel(b.SessionID)
		return tokenState{SessionID: sid, Done: true}, nil
	case "submit":
		tok, err := t.Submit(b.SessionID, b.Code)
		if err != nil {
			var e *errTranscript
			errors.As(err, &e)
			return nil, api.Invalid(e.msg, map[string]*string{"transcript": e.transcript})
		}
		return tokenState{SessionID: sid, Token: &tok, Done: true}, nil
	}
	return nil, api.Invalid("request body failed validation", nil) // the contract rejected it already
}

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func tailRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// jsonString is JSON.stringify of a string, for messages.
func jsonString(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}
