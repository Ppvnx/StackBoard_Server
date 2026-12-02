//go:build !windows

package conformance

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	_ "modernc.org/sqlite"
)

// J is a JSON object literal: a request body, or an expected value for Eq.
type J = map[string]any

// A is a JSON array literal.
type A = []any

// Res is one HTTP answer, whatever its status.
type Res struct {
	Status int
	Header http.Header
	Text   string
	JSON   V // null when the body is not JSON
}

var httpClient = &http.Client{Timeout: 60 * time.Second}

// Request builds a request against H: body nil (none), string/[]byte (raw) or anything else (JSON,
// with content-type application/json); hdr is header name/value pairs.
func Request(t testing.TB, method, path string, body any, hdr ...string) *http.Request {
	t.Helper()
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		r = strings.NewReader(b)
	case []byte:
		r = bytes.NewReader(b)
	default:
		buf, err := json.Marshal(b)
		if err != nil {
			t.Fatalf("marshal %s %s body: %v", method, path, err)
		}
		r = bytes.NewReader(buf)
	}
	url := path
	if !strings.HasPrefix(path, "http") {
		url = H.BaseURL + path
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	return req
}

// Do sends one request and returns the answer, any status (fetch + res.text()).
func Do(t testing.TB, method, path string, body any, hdr ...string) Res {
	t.Helper()
	res, err := httpClient.Do(Request(t, method, path, body, hdr...))
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return Res{Status: res.StatusCode, Header: res.Header, Text: string(b), JSON: Parse(b)}
}

// API is helpers/host.mjs's api(): the JSON body of a 2xx, failing t (with the body) on anything else.
func API(t testing.TB, method, path string, body any, hdr ...string) V {
	t.Helper()
	r := Do(t, method, path, body, hdr...)
	if r.Status < 200 || r.Status > 299 {
		t.Fatalf("%s %s → %d: %.300s", method, path, r.Status, r.Text)
	}
	return r.JSON
}

// Get is API(t, "GET", path, nil).
func Get(t testing.TB, path string) V { t.Helper(); return API(t, "GET", path, nil) }

// ── V: a decoded JSON value, read the way JS reads one ───────────────────

// V wraps a decoded JSON value (map[string]any, []any, float64, string, bool or nil). Reading a
// missing key or index yields a null V, never a panic — like JS's optional chaining.
type V struct{ v any }

// Parse decodes JSON into a V (null on invalid JSON).
func Parse(b []byte) V {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return V{}
	}
	return V{v}
}

// Of wraps a Go value, normalised through JSON (so a struct or int reads like the wire's).
func Of(x any) V {
	b, _ := json.Marshal(x)
	return Parse(b)
}

// Get walks string keys and int indexes: v.Get("items", 0, "id").
func (v V) Get(path ...any) V {
	cur := v.v
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := cur.(map[string]any)
			cur = m[k]
		case int:
			a, _ := cur.([]any)
			if k < 0 || k >= len(a) {
				return V{}
			}
			cur = a[k]
		}
	}
	return V{cur}
}

func (v V) Raw() any { return v.v }

// MarshalJSON writes the wrapped value, so a V can sit inside a request body or a J.
func (v V) MarshalJSON() ([]byte, error) { return json.Marshal(v.v) }

// Is: v equals x by JSON value (x a V, a J literal, an int …).
func (v V) Is(x any) bool { return reflect.DeepEqual(v.v, norm(x)) }

// Has: the object has the key (even when its value is null) — JS `key in obj`.
func (v V) Has(key string) bool { m, ok := v.v.(map[string]any); _, has := m[key]; return ok && has }
func (v V) Null() bool          { return v.v == nil }
func (v V) Str() string         { s, _ := v.v.(string); return s }
func (v V) Num() float64        { n, _ := v.v.(float64); return n }
func (v V) Int() int64          { return int64(v.Num()) }
func (v V) Bool() bool          { b, _ := v.v.(bool); return b }

// Type is JS typeof for JSON: "string" "number" "boolean" "object" (null too) or "array".
func (v V) Type() string {
	switch v.v.(type) {
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	case []any:
		return "array"
	}
	return "object"
}

// Len is an array's length, an object's key count, a string's length (0 otherwise).
func (v V) Len() int {
	switch x := v.v.(type) {
	case []any:
		return len(x)
	case map[string]any:
		return len(x)
	case string:
		return len(x)
	}
	return 0
}

// Arr is an array's elements (nil when not an array).
func (v V) Arr() []V {
	a, _ := v.v.([]any)
	out := make([]V, len(a))
	for i, x := range a {
		out[i] = V{x}
	}
	return out
}

// Keys is an object's keys, sorted.
func (v V) Keys() []string {
	m, _ := v.v.(map[string]any)
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Find is the first element matching pred (a null V when none does).
func (v V) Find(pred func(V) bool) V {
	for _, x := range v.Arr() {
		if pred(x) {
			return x
		}
	}
	return V{}
}

// Some: any element matches pred.
func (v V) Some(pred func(V) bool) bool { return !v.Find(pred).Null() }

// Filter is every element matching pred.
func (v V) Filter(pred func(V) bool) []V {
	var out []V
	for _, x := range v.Arr() {
		if pred(x) {
			out = append(out, x)
		}
	}
	return out
}

// ByID is the element whose "id" equals id: v.ByID(task.Get("id")) or v.ByID(42).
func (v V) ByID(id any) V {
	return v.Find(func(x V) bool { return x.Get("id").Is(id) })
}

// Strs is an array of strings as []string.
func (v V) Strs() []string {
	var out []string
	for _, x := range v.Arr() {
		out = append(out, x.Str())
	}
	return out
}

// String is the value as JSON, for messages.
func (v V) String() string { b, _ := json.Marshal(v.v); return string(b) }

// EventFrom subscribes to an SSE stream (path: "/api/events/stream", "/api/v2/events" …), runs
// trigger once the stream's `ping` frame says the subscription is attached — so a write made then
// cannot be missed, and no sleep is needed — and returns the data of the first `event` frame match
// accepts (nil match = any). It fails t when the stream ends or timeout passes first.
func EventFrom(t testing.TB, path, event string, match func(V) bool, trigger func(), timeout time.Duration) V {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req := Request(t, "GET", path, nil, "accept", "text/event-stream").WithContext(ctx)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("GET %s → %d", path, res.StatusCode)
	}
	br := bufio.NewReader(res.Body)
	fired := false
	var frame strings.Builder
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("the event stream %s ended before a matching %q frame arrived (%v)", path, event, err)
		}
		if line != "\n" {
			frame.WriteString(line)
			continue
		}
		raw := frame.String()
		frame.Reset()
		kind, data := sseField(raw, "event"), sseField(raw, "data")
		if kind == "ping" && !fired {
			fired = true
			if trigger != nil {
				trigger()
			}
			continue
		}
		if kind != event || data == "" {
			continue
		}
		if v := Parse([]byte(data)); match == nil || match(v) {
			return v
		}
	}
}

// Frame is one SSE frame: its `event:` name and its parsed `data:`.
type Frame struct {
	Type string
	Data V
}

// Stream is a recording SSE subscriber: every frame, in order, until t ends.
type Stream struct {
	mu     sync.Mutex
	frames []Frame
}

// Subscribe opens an SSE stream on H (path "/api/v2/events", …), asserting it answers 200 with
// text/event-stream, and records its frames in the background (a comment such as `: heartbeat` is
// not a frame).
func Subscribe(t testing.TB, path string) *Stream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	res, err := http.DefaultClient.Do(Request(t, "GET", path, nil, "accept", "text/event-stream").WithContext(ctx))
	if err != nil {
		cancel()
		t.Fatalf("GET %s: %v", path, err)
	}
	t.Cleanup(func() { cancel(); res.Body.Close() })
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("content-type"), "text/event-stream") {
		t.Fatalf("GET %s → %d %s", path, res.StatusCode, res.Header.Get("content-type"))
	}
	s := &Stream{}
	go func() {
		br := bufio.NewReader(res.Body)
		var frame strings.Builder
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if line != "\n" {
				frame.WriteString(line)
				continue
			}
			raw := frame.String()
			frame.Reset()
			if kind, data := sseField(raw, "event"), sseField(raw, "data"); kind != "" && data != "" {
				s.mu.Lock()
				s.frames = append(s.frames, Frame{kind, Parse([]byte(data))})
				s.mu.Unlock()
			}
		}
	}()
	return s
}

// Frames is a snapshot of every frame so far.
func (s *Stream) Frames() []Frame {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Frame(nil), s.frames...)
}

// WaitFor is the first frame pred accepts, waiting up to 30 s for it.
func (s *Stream) WaitFor(t testing.TB, what string, pred func(Frame) bool) Frame {
	t.Helper()
	var hit Frame
	Until(t, what, 30*time.Second, func() bool {
		for _, f := range s.Frames() {
			if pred(f) {
				hit = f
				return true
			}
		}
		return false
	})
	return hit
}

// Socket is a recording WebSocket client (a terminal's transport): every JSON frame, in order.
type Socket struct {
	conn   *websocket.Conn
	mu     sync.Mutex
	frames []V
	done   chan struct{}
}

// Dial opens a WebSocket on H (path "/api/runs/7/ws"), or at a full ws:// or wss:// URL — a wss one
// skips the certificate check: the LAN proxy's cert is the run's own. Closed when t ends.
func Dial(t testing.TB, path string) *Socket {
	t.Helper()
	url := path
	if !strings.Contains(path, "://") {
		url = "ws" + strings.TrimPrefix(H.BaseURL, "http") + path
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}})
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	conn.SetReadLimit(-1)
	s := &Socket{conn: conn, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		for {
			_, b, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			s.mu.Lock()
			s.frames = append(s.frames, Parse(b))
			s.mu.Unlock()
		}
	}()
	t.Cleanup(s.Close)
	return s
}

// Send writes one JSON frame.
func (s *Socket) Send(t testing.TB, frame any) {
	t.Helper()
	b, _ := json.Marshal(frame)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.conn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("websocket send: %v", err)
	}
}

// Frames is a snapshot of every frame so far.
func (s *Socket) Frames() []V {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]V(nil), s.frames...)
}

// WaitFor waits up to 30 s for pred to hold over the frames so far, and returns them.
func (s *Socket) WaitFor(t testing.TB, what string, pred func([]V) bool) []V {
	t.Helper()
	var frames []V
	Until(t, what, 30*time.Second, func() bool { frames = s.Frames(); return pred(frames) })
	return frames
}

// Close closes the socket and waits for its reader to stop (idempotent).
func (s *Socket) Close() {
	_ = s.conn.Close(websocket.StatusNormalClosure, "")
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
	}
}

func sseField(frame, name string) string {
	for _, l := range strings.Split(frame, "\n") {
		if v, ok := strings.CutPrefix(l, name+": "); ok {
			return v
		}
	}
	return ""
}

// ── assertions (node:assert/strict's, failing the test where they stand) ─

func msg(m []any, def string) string {
	if len(m) == 0 {
		return def
	}
	if f, ok := m[0].(string); ok && len(m) > 1 {
		return fmt.Sprintf(f, m[1:]...)
	}
	return fmt.Sprint(m...)
}

func norm(x any) any {
	if v, ok := x.(V); ok {
		return v.v
	}
	return Of(x).v
}

// Eq is assert.deepEqual over JSON: got and want are compared as their JSON values, so an int and a
// float64, or a V and a J literal, compare by value.
func Eq(t testing.TB, got, want any, m ...any) {
	t.Helper()
	g, w := norm(got), norm(want)
	if !reflect.DeepEqual(g, w) {
		gb, _ := json.Marshal(g)
		wb, _ := json.Marshal(w)
		t.Fatalf("%s\n got: %s\nwant: %s", msg(m, "not equal"), gb, wb)
	}
}

// Ne is assert.notDeepEqual over JSON.
func Ne(t testing.TB, got, notWant any, m ...any) {
	t.Helper()
	if reflect.DeepEqual(norm(got), norm(notWant)) {
		b, _ := json.Marshal(norm(got))
		t.Fatalf("%s\n got: %s (expected anything else)", msg(m, "equal"), b)
	}
}

// True is assert.ok.
func True(t testing.TB, ok bool, m ...any) {
	t.Helper()
	if !ok {
		t.Fatal(msg(m, "expected true"))
	}
}

// Match is assert.match.
func Match(t testing.TB, s, pattern string, m ...any) {
	t.Helper()
	if !regexp.MustCompile(pattern).MatchString(s) {
		t.Fatalf("%s\n%q does not match /%s/", msg(m, "no match"), s, pattern)
	}
}

// NoMatch is assert.doesNotMatch.
func NoMatch(t testing.TB, s, pattern string, m ...any) {
	t.Helper()
	if regexp.MustCompile(pattern).MatchString(s) {
		t.Fatalf("%s\n%q matches /%s/", msg(m, "unexpected match"), s, pattern)
	}
}

// Status asserts an answer's status, printing its body when it differs.
func Status(t testing.TB, r Res, want int, m ...any) {
	t.Helper()
	if r.Status != want {
		t.Fatalf("%s: status %d, want %d: %.500s", msg(m, "status"), r.Status, want, r.Text)
	}
}

// Until polls fn until it is true: a bounded wait, never a bare sleep. It fails t at the deadline.
func Until(t testing.TB, what string, timeout time.Duration, fn func() bool) {
	t.Helper()
	for deadline := time.Now().Add(timeout); !fn(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
	}
}

// ── the host's SQLite, for the rows no HTTP route writes ─────────────────

// DB opens the host's database (closed when t ends). Prefer Exec / Query for one statement.
func DB(t testing.TB) *sql.DB {
	t.Helper()
	db, err := openDB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func openDB() (*sql.DB, error) {
	return sql.Open("sqlite", H.DBPath+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
}

// Exec runs one statement against the host's DB and returns the new row id (lastInsertRowid).
func Exec(t testing.TB, query string, args ...any) int64 {
	t.Helper()
	id, err := dbExec(query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return id
}

func dbExec(query string, args ...any) (int64, error) {
	db, err := openDB()
	if err != nil {
		return 0, err
	}
	defer db.Close()
	r, err := db.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}

// Query runs one query and returns its rows as objects (column → value), like better-sqlite3's .all().
func Query(t testing.TB, query string, args ...any) V {
	t.Helper()
	rows, err := dbQuery(query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return rows
}

func dbQuery(query string, args ...any) (V, error) {
	db, err := openDB()
	if err != nil {
		return V{}, err
	}
	defer db.Close()
	rows, err := db.Query(query, args...)
	if err != nil {
		return V{}, err
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	out := []any{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return V{}, err
		}
		row := map[string]any{}
		for i, c := range cols {
			switch x := vals[i].(type) {
			case []byte:
				row[c] = string(x)
			case int64:
				row[c] = float64(x)
			default:
				row[c] = x
			}
		}
		out = append(out, row)
	}
	return V{out}, rows.Err()
}

// Row is the first row of Query (a null V when there is none) — better-sqlite3's .get().
func Row(t testing.TB, query string, args ...any) V {
	t.Helper()
	return Query(t, query, args...).Get(0)
}
