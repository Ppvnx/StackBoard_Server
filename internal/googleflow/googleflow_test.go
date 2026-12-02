package googleflow

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// fakeGflow pins STACKBOARD_GFLOW to a shell script standing in for gflow-cli: it echoes its argv
// into a log and answers each verb the way gflow does (JSON lines + one human line).
func fakeGflow(t *testing.T, body string) string {
	if runtime.GOOS == "windows" {
		t.Skip("a shell-script gflow")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "gflow")
	script := "#!/bin/sh\necho \"$@\" >> " + filepath.Join(dir, "argv") + "\n" + body
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STACKBOARD_GFLOW", bin)
	return dir
}

func service(t *testing.T, doc string) *Service {
	path := filepath.Join(t.TempDir(), "settings.json")
	_ = os.WriteFile(path, []byte(doc), 0o600)
	st, err := settings.Open(path, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return &Service{Settings: st.Get}
}

func TestPinnedMissingBinaryInstallsNothing(t *testing.T) {
	t.Setenv("STACKBOARD_GFLOW", filepath.Join(t.TempDir(), "no-gflow"))
	s := service(t, `{}`)
	if o := s.Login(context.Background()); o.OK || o.Detail != "gflow-cli is not installed" {
		t.Fatal(o)
	}
	if r := s.Generate(context.Background(), ImageRequest{Prompt: "x", Cwd: "/tmp"}); r.OK || !strings.Contains(r.Detail, "not installed") {
		t.Fatal(r)
	}
	if c := s.Probe(context.Background()); c.OK || c.Detail != "gflow-cli not installed" {
		t.Fatal(c)
	}
}

func TestLoginReadsTheHumanLine(t *testing.T) {
	fakeGflow(t, `echo '{"level":"info"}'; echo "  Signed in as someone@example.com  "; echo '{"done":true}'`)
	if o := service(t, `{}`).Login(context.Background()); !o.OK || o.Detail != "Signed in as someone@example.com" {
		t.Fatal(o)
	}
}

func TestGenerate(t *testing.T) {
	dir := fakeGflow(t, `echo '{"status":"ok","images":[{"local_path":"/out/a.jpg","dimensions":{"width":1024,"height":768}}]}'`)
	s := service(t, `{}`)
	r := s.Generate(context.Background(), ImageRequest{Prompt: "-a red apple", Cwd: "/work", Path: ptr(" pics/a.png ")})
	if !r.OK || *r.Path != "/out/a.jpg" || r.Detail != "1024×768" {
		t.Fatal(r)
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	if got := strings.TrimSpace(string(argv)); got != "image t2i --aspect 1:1 --out-file /work/pics/a.png --json -- -a red apple" {
		t.Fatal(got)
	}
}

func TestGenerateFailure(t *testing.T) {
	fakeGflow(t, `echo '{"status":"fail","error":{"title":"Quota","detail":"daily limit"}}'; exit 1`)
	if r := service(t, `{}`).Generate(context.Background(), ImageRequest{Prompt: "x", Cwd: "/w"}); r.OK || r.Detail != "Quota: daily limit" || r.Path != nil {
		t.Fatal(r)
	}
}

func TestCreditsAndProbe(t *testing.T) {
	fakeGflow(t, `echo '{"status":"ok","email":"someone@example.com","credits":1040}'`)
	s := service(t, `{}`)
	if c := s.Credits(context.Background()); c == nil || c.Credits != 1040 {
		t.Fatal(c)
	}
	if p := s.Probe(context.Background()); !p.OK || p.Detail != "signed in as someone@example.com" {
		t.Fatal(p)
	}
	if c := service(t, `{"extensions":{"disabled":["google-flow"]}}`).Credits(context.Background()); c != nil {
		t.Fatal("off reads nothing")
	}
}

func ptr(s string) *string { return &s }
