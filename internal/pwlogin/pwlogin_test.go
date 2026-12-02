package pwlogin

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

// Pins test/playwright-shared-login.test.mjs's seed half (the write-back half is the .cjs, run by
// the MCP's Node — that file's own test stays JS).

func TestStateFileBesideTheDB(t *testing.T) {
	t.Setenv("STACKBOARD_PLAYWRIGHT_STATE", "")
	t.Setenv("STACKBOARD_DB", "/x/db.sqlite")
	if got := StateFile(); got != filepath.Join("/x", "playwright-storage-state.json") {
		t.Fatal(got)
	}
	t.Setenv("STACKBOARD_PLAYWRIGHT_STATE", "/elsewhere.json")
	if got := StateFile(); got != "/elsewhere.json" {
		t.Fatal(got)
	}
}

func TestInjectsAndSeeds(t *testing.T) {
	f := filepath.Join(t.TempDir(), "nested", "fresh.json")
	got := EnvFor(nil, nil, "/root/hook.cjs", f)
	want := map[string]string{"PLAYWRIGHT_MCP_ISOLATED": "1", "PLAYWRIGHT_MCP_STORAGE_STATE": f, "PLAYWRIGHT_MCP_INIT_PAGE": "/root/hook.cjs"}
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	b, _ := os.ReadFile(f)
	if string(b) != "{\"cookies\":[],\"origins\":[]}\n" {
		t.Fatalf("seed %q", b)
	}
	if st, _ := os.Stat(f); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
}

func TestLeavesASteeringUserAlone(t *testing.T) {
	f := filepath.Join(t.TempDir(), "s.json")
	for _, args := range [][]string{{"--user-data-dir", "/p"}, {"--user-data-dir=/p"}, {"--cdp-endpoint", "http://x"},
		{"--extension"}, {"--isolated"}, {"--storage-state", "s.json"}, {"--config", "c.json"}, {"--init-page", "mine.js"}} {
		if EnvFor(args, nil, "/h", f) != nil {
			t.Fatal(args)
		}
	}
	if EnvFor(nil, map[string]string{"PLAYWRIGHT_MCP_USER_DATA_DIR": "/p"}, "/h", f) != nil {
		t.Fatal("env steering")
	}
	if EnvFor([]string{"--headless", "--browser", "chrome", "--configure-nothing"}, map[string]string{"FOO": "1"}, "/h", f) == nil {
		t.Fatal("ordinary args are not steering")
	}
}

func TestEnvLaysTheHookDown(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("STACKBOARD_DB", filepath.Join(dir, "db.sqlite"))
	t.Setenv("STACKBOARD_PLAYWRIGHT_STATE", "")
	env := Env(nil, nil)
	hook := env["PLAYWRIGHT_MCP_INIT_PAGE"]
	if hook != filepath.Join(dir, "playwright-shared-login.cjs") {
		t.Fatal(hook)
	}
	if b, err := os.ReadFile(hook); err != nil || len(b) == 0 {
		t.Fatal("hook not written", err)
	}
}
