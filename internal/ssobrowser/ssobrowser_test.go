package ssobrowser

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Pins test/sso-browser.test.mjs's lock and run rules.

func lockPresent(dir string) bool {
	st, err := os.Lstat(filepath.Join(dir, "SingletonLock"))
	return err == nil && st.Mode()&os.ModeSymlink != 0
}

func lock(t *testing.T, target string) string {
	if runtime.GOOS == "windows" {
		t.Skip("Chrome's profile lock is a symlink on POSIX only")
	}
	dir := t.TempDir()
	if err := os.Symlink(target, filepath.Join(dir, "SingletonLock")); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestStaleLocks(t *testing.T) {
	host, _ := os.Hostname()
	dir := lock(t, host+"-999999")
	_ = os.WriteFile(filepath.Join(dir, "SingletonCookie"), []byte("x"), 0o644)
	if !ClearStaleProfileLock(dir, func(int) bool { return false }) || lockPresent(dir) {
		t.Fatal("a dead holder's lock stays")
	}
	if _, err := os.Stat(filepath.Join(dir, "SingletonCookie")); err == nil {
		t.Fatal("the whole set goes")
	}
	dir = lock(t, fmt.Sprintf("%s-%d", host, os.Getpid()))
	if ClearStaleProfileLock(dir, func(int) bool { return true }) || !lockPresent(dir) {
		t.Fatal("a live instance's lock was evicted")
	}
	dir = lock(t, fmt.Sprintf("some-other-box-%d", os.Getpid()))
	if !ClearStaleProfileLock(dir, func(int) bool { return true }) {
		t.Fatal("another machine's lock is stale")
	}
	if ClearStaleProfileLock(t.TempDir(), pidAlive) {
		t.Fatal("no lock is not an error")
	}
}

func TestReclaimProfile(t *testing.T) {
	host, _ := os.Hostname()
	mk := func(o *Owner) string {
		dir := lock(t, host+"-4242")
		if o != nil {
			b := fmt.Sprintf(`{"pid":%d,"headful":%v`, o.PID, o.Headful)
			if o.StartedAt != 0 {
				b += fmt.Sprintf(`,"startedAt":%d`, o.StartedAt)
			}
			_ = os.WriteFile(filepath.Join(dir, ownerFile), []byte(b+"}"), 0o644)
		}
		return dir
	}
	var killed []int
	opts := ReclaimOpts{Alive: func(int) bool { return true }, Kill: func(p int) error { killed = append(killed, p); return nil }}
	f, tr := false, true
	is := func(c Claim, action string, pid int, headful *bool) bool {
		return c.Action == action && c.PID == pid && ((c.Headful == nil) == (headful == nil)) && (headful == nil || *c.Headful == *headful)
	}

	dir := mk(&Owner{PID: 4242})
	if c := ReclaimProfile(dir, opts); !is(c, "killed", 4242, &f) || len(killed) != 1 || lockPresent(dir) {
		t.Fatalf("own headless orphan: %+v", c)
	}
	now := time.UnixMilli(1_800_000_000_000)
	o := opts
	o.Now = now
	dir = mk(&Owner{PID: 4242, Headful: true, StartedAt: now.UnixMilli() - 60_000})
	if c := ReclaimProfile(dir, o); !is(c, "busy", 4242, &tr) || !lockPresent(dir) {
		t.Fatalf("a sign-in window is someone's: %+v", c)
	}
	dir = mk(&Owner{PID: 4242, Headful: true, StartedAt: now.UnixMilli() - HeadfulAbandoned.Milliseconds()})
	if c := ReclaimProfile(dir, o); !is(c, "killed", 4242, &tr) || len(killed) != 2 {
		t.Fatalf("abandoned headful: %+v", c)
	}
	dir = mk(&Owner{PID: 4242, Headful: true})
	if c := ReclaimProfile(dir, o); c.Action != "busy" {
		t.Fatalf("unknown age is never abandoned: %+v", c)
	}
	dir = mk(nil)
	if c := ReclaimProfile(dir, opts); !is(c, "busy", 4242, nil) {
		t.Fatalf("not ours to judge: %+v", c)
	}
	dir = mk(&Owner{PID: 4242})
	dead := opts
	dead.Alive = func(int) bool { return false }
	if c := ReclaimProfile(dir, dead); c.Action != "cleared" || len(killed) != 2 {
		t.Fatalf("a dead pid is just stale: %+v", c)
	}
}

func TestNoChrome(t *testing.T) {
	old := ChromePaths
	ChromePaths = []string{filepath.Join(t.TempDir(), "no-chrome")}
	defer func() { ChromePaths = old }()
	r := EvaluateAfterSignIn(Options{URL: "about:blank", ProfileDir: t.TempDir(), Expression: "1"})
	if r.OK || r.Detail != "no Chrome/Chromium found" {
		t.Fatal(r)
	}
}

// A real headless Chrome when this machine has one: the read lands, the cookies asked for come back,
// and a Chrome killed mid-run fails the run promptly instead of hanging it.
func TestHeadlessRun(t *testing.T) {
	chrome := FindChrome(ChromePaths)
	if chrome == "" || testing.Short() {
		t.Skip("no Chrome here")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "s1", Path: "/"})
		_, _ = w.Write([]byte(`<title>ready</title><p>You currently have 1,234.5 compute units</p>`))
	}))
	defer srv.Close()
	r := EvaluateAfterSignIn(Options{URL: srv.URL, ProfileDir: t.TempDir(), Headless: true, Timeout: 30 * time.Second,
		CookiesFor: srv.URL, Expression: `document.title === "ready" ? document.body.innerText : null`})
	if !r.OK || !strings.Contains(fmt.Sprint(r.Value), "1,234.5") || len(r.Cookies) != 1 || r.Cookies[0]["name"] != "sid" {
		t.Fatalf("%+v", r)
	}

	profile := t.TempDir()
	t0 := time.Now()
	go func() {
		time.Sleep(4 * time.Second)
		_ = exec.Command("pkill", "-9", "-f", "user-data-dir="+profile).Run()
	}()
	r = EvaluateAfterSignIn(Options{URL: "about:blank", ProfileDir: profile, Headless: true, Timeout: time.Minute, Expression: "null"})
	if r.OK || time.Since(t0) > 30*time.Second {
		t.Fatalf("%+v after %v", r, time.Since(t0))
	}
}
