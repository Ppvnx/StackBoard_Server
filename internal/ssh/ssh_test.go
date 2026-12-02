package ssh

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// fakeSSH puts an `ssh` (and a `pkill`) on PATH that log their argv and answer like a host would:
// $FAKE_SSH_MODE picks the failure, the remote command picks the reply.
func fakeSSH(t *testing.T, mode string) (logFile string) {
	t.Helper()
	dir := t.TempDir()
	logFile = filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
echo "ssh $*" >> "` + logFile + `"
cmd=""; for a; do cmd=$a; done
case "$1" in -N) sleep "${FAKE_TUNNEL_LIFE:-0}"; exit 255;; esac
case "$FAKE_SSH_MODE" in
  unresolvable) echo "ssh: Could not resolve hostname $cmd: nodename nor servname provided, or not known" >&2; exit 255;;
  denied) echo "u@h: Permission denied (publickey,password)." >&2; exit 255;;
esac
case "$cmd" in
  'printf %s "$HOME"') printf %s /home/u;;
  exec*) printf 'Welcome to the box\nTOOL:claude:/u/.local/bin/claude\nTOOL:node:/usr/bin/node\nTOOL:git:/usr/bin/git\nTOOL:bash:/bin/bash\nTOOL:curl:/usr/bin/curl\nTOOL:tar:/bin/tar\nTOOL:jq:\nTOOL:gh:%s\n' "$FAKE_GH";;
  *) echo "unexpected: $cmd" >&2; exit 3;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	pk := "#!/bin/sh\necho \"pkill $*\" >> \"" + logFile + "\"\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "pkill"), []byte(pk), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", t.TempDir()) // the ControlMaster sockets dir, ~/.ssh
	t.Setenv("FAKE_SSH_MODE", mode)
	return logFile
}

func TestPreflightOfAnUnreachableHost(t *testing.T) {
	log := fakeSSH(t, "unresolvable")
	pf := RunPreflight("nowhere-1.invalid")
	if pf.OK || pf.NeedsKey == nil || *pf.NeedsKey || len(pf.Tools) != 0 || pf.Missing != nil {
		t.Fatalf("%+v", pf)
	}
	if !strings.HasPrefix(pf.Error, "ssh nowhere-1.invalid failed: ssh: Could not resolve hostname") {
		t.Fatalf("error %q", pf.Error)
	}
	w := pf.Wire()
	if _, ok := w["missing"]; ok || w["needs_key"] != false || w["home"] != nil {
		t.Fatalf("wire %v", w)
	}
	calls, _ := os.ReadFile(log)
	for _, opt := range []string{"BatchMode=yes", "ControlMaster=auto", "ControlPersist=300", "ConnectTimeout=10"} {
		if !strings.Contains(string(calls), opt) {
			t.Fatalf("ssh ran without %s: %s", opt, calls)
		}
	}
}

func TestPreflightOfAHostThatWantsAPassword(t *testing.T) {
	fakeSSH(t, "denied")
	pf := RunPreflight("nowhere-2.invalid")
	if pf.NeedsKey == nil || !*pf.NeedsKey || !strings.Contains(pf.Error, "key not installed on this host. Run once: ssh-copy-id nowhere-2.invalid") {
		t.Fatalf("%+v", pf)
	}
}

func TestPreflightReadsTheToolsPastABanner(t *testing.T) {
	log := fakeSSH(t, "")
	pf := RunPreflight("box-1")
	if pf.OK || pf.Home != "/home/u" || !reflect.DeepEqual(pf.Missing, []string{"gh"}) || pf.Error != "remote is missing required tool(s): gh" || pf.NeedsKey != nil {
		t.Fatalf("%+v", pf)
	}
	if pf.Tools["claude"] != "/u/.local/bin/claude" || pf.Tools["jq"] != "" {
		t.Fatalf("tools %v", pf.Tools)
	}
	calls, _ := os.ReadFile(log)
	if !strings.Contains(string(calls), `exec "$SHELL" -lc`) {
		t.Fatalf("the probe must run through the login shell: %s", calls)
	}
	t.Setenv("FAKE_GH", "/usr/bin/gh")
	pf = RunPreflight("box-1")
	if !pf.OK || pf.Missing == nil || len(pf.Missing) != 0 || pf.Error != "" {
		t.Fatalf("%+v", pf)
	}
	if b, _ := json.Marshal(pf.Wire()); !strings.Contains(string(b), `"missing":[]`) {
		t.Fatalf("a passing probe still says missing: [] — %s", b)
	}
	if got := InstallTools("box-1"); !got.OK || len(got.Installed) != 0 || got.Notes != "nothing to install" {
		t.Fatalf("%+v", got)
	}
}

func TestInstallKeyNeedsALocalKey(t *testing.T) {
	fakeSSH(t, "")
	if o := InstallKey("box-2", "pw"); o.OK || o.Error != "could not read ~/.ssh public key" {
		t.Fatalf("%+v", o)
	}
	home := os.Getenv("HOME")
	_ = os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	if o := InstallKey("box-2", "pw"); o.Error != "no local public key (~/.ssh/*.pub) — run `ssh-keygen` first" {
		t.Fatalf("%+v", o)
	}
}

func TestInstallKeyFeedsThePasswordThroughAskpass(t *testing.T) {
	log := fakeSSH(t, "denied")
	home := os.Getenv("HOME")
	_ = os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	_ = os.WriteFile(filepath.Join(home, ".ssh", "id_rsa.pub"), []byte("ssh-rsa BBB rsa\n"), 0o644)
	_ = os.WriteFile(filepath.Join(home, ".ssh", "id_ed25519.pub"), []byte("ssh-ed25519 AAA me\n"), 0o644)
	o := InstallKey("box-3", "s3cret")
	if o.OK || !strings.HasSuffix(o.Error, " — wrong password?") {
		t.Fatalf("%+v", o)
	}
	calls, _ := os.ReadFile(log)
	if !strings.Contains(string(calls), "PubkeyAuthentication=no") || !strings.Contains(string(calls), "grep -qxF 'ssh-ed25519 AAA me'") {
		t.Fatalf("calls %s", calls)
	}
	if strings.Contains(string(calls), "s3cret") {
		t.Fatal("the password reached argv")
	}
	if m, _ := filepath.Glob(filepath.Join(os.TempDir(), "sb-askpass-*", "pw")); len(m) > 0 {
		for _, p := range m {
			if b, _ := os.ReadFile(p); string(b) == "s3cret" {
				t.Fatal("the password file outlived the install")
			}
		}
	}
}

func TestTheTunnelRespawnsAndReapsTheRemoteEveryThirdForwardFailure(t *testing.T) {
	log := fakeSSH(t, "")
	tunnelBackoff, tunnelMaxBackoff, tunnelSettle = 10*time.Millisecond, 40*time.Millisecond, time.Hour
	t.Cleanup(func() {
		tunnelMu.Lock()
		tunnelBackoff, tunnelMaxBackoff = time.Hour, time.Hour // a respawn already in flight parks
		for k, tn := range tunnels {
			if tn.retry != nil {
				tn.retry.Stop()
			}
			delete(tunnels, k)
		}
		tunnelMu.Unlock()
	})
	EnsureReverseTunnel("tun-host", 9001)
	EnsureReverseTunnel("tun-host", 9001) // idempotent: still one supervisor
	deadline := time.Now().Add(5 * time.Second)
	for {
		calls, _ := os.ReadFile(log)
		if strings.Count(string(calls), `pkill -f "^sshd(-session)?: $(id -un) *\$"`) >= 1 && strings.Count(string(calls), "ssh -N") >= 4 {
			s := string(calls)
			if !strings.Contains(s, "pkill -f ssh.*-R 9001:localhost:9001 tun-host") || !strings.Contains(s, "ExitOnForwardFailure=yes -R 9001:localhost:9001 tun-host") {
				t.Fatalf("calls %s", s)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no respawn/reap: %s", calls)
		}
		time.Sleep(20 * time.Millisecond)
	}
	tunnelMu.Lock()
	n := len(tunnels)
	tunnelMu.Unlock()
	if n != 1 {
		t.Fatalf("%d supervisors", n)
	}
}

func TestRoutes(t *testing.T) {
	fakeSSH(t, "unresolvable")
	mux := http.NewServeMux()
	Register(mux)
	do := func(method, path, body string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	if code, b := do("GET", "/api/v2/ssh-hosts/nowhere-3.invalid", ""); code != 200 || b["ok"] != false || b["needs_key"] != false || len(b["tools"].(map[string]any)) != 0 {
		t.Fatalf("%d %v", code, b)
	}
	if code, b := do("POST", "/api/v2/ssh-hosts/nowhere-3.invalid/tools", "{}"); code != 200 || b["ok"] != true || len(b["installed"].([]any)) != 0 {
		t.Fatalf("%d %v", code, b)
	}
	if code, _ := do("POST", "/api/v2/ssh-hosts/nowhere-3.invalid/key", "{}"); code != 400 {
		t.Fatalf("no password: %d", code)
	}
	if code, b := do("POST", "/api/v2/ssh-hosts/nowhere-3.invalid/key", `{"password":"nope"}`); code != 200 || b["ok"] != false || b["error"] == "" {
		t.Fatalf("%d %v", code, b)
	}
	if code, _ := do("GET", "/api/v2/ssh-hosts/%20", ""); code != 400 {
		t.Fatalf("blank host: %d", code)
	}
}
