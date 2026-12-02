package bundle

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/assets"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

// scripts/bundle-host.mjs buildManifest({node:"22.22.0", platform:"darwin", arch:"arm64", commit,
// builtAt, source}) — written by the TypeScript module itself, run read-only.
const tsManifest = `{
  "name": "stackboard-host",
  "node": "22.22.0",
  "platform": "darwin",
  "arch": "arm64",
  "commit": "0123456789abcdef0123456789abcdef01234567",
  "builtAt": "2026-08-26T12:00:00.000Z",
  "source": "/src/StackBoard",
  "nodeBin": "bin/StackBoard Server",
  "entry": "cli/stackboard.mjs"
}
`

func TestManifestKeepsTheTypeScriptFields(t *testing.T) {
	got := BuildManifest("darwin", "arm64", "0123456789abcdef0123456789abcdef01234567", "2026-08-26T12:00:00.000Z", "/src/StackBoard").JSON()
	// The same document, in the same order and format, but for `node` (no Node ships) and with exec.
	want := strings.Replace(tsManifest, "  \"node\": \"22.22.0\",\n", "", 1)
	want = strings.Replace(want, `"entry": "cli/stackboard.mjs"`, `"entry": "cli/stackboard.mjs",`+"\n"+`  "exec": "bin/StackBoard Server"`, 1)
	if string(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	var back Manifest
	if err := json.Unmarshal(got, &back); err != nil || !bytes.Equal(back.JSON(), got) {
		t.Fatal("round-trips through JSON exactly as written")
	}
	for _, p := range []string{back.Exec, back.NodeBin, back.Entry} {
		if filepath.IsAbs(p) || strings.HasPrefix(p, "/") {
			t.Fatalf("%s must be bundle-relative", p)
		}
	}
	w := BuildManifest("windows", "amd64", "c", "t", `C:\src`)
	if w.Platform != "win32" || w.Arch != "x64" || w.Exec != "bin/StackBoard Server.exe" || w.NodeBin != w.Exec {
		t.Fatalf("%+v", w)
	}
}

func TestLegacyArgs(t *testing.T) {
	for _, c := range []struct{ in, want []string }{
		{[]string{"bin", "/Apps/X.app/Contents/Resources/host/cli/stackboard.mjs", "stop"}, []string{"bin", "stop"}},
		{[]string{"bin", `C:\host\cli\stackboard.mjs`, "start", "--https"}, []string{"bin", "start", "--https"}},
		{[]string{"bin", "serve", "--addr", ":1"}, []string{"bin", "serve", "--addr", ":1"}},
		{[]string{"bin"}, []string{"bin"}},
		{[]string{"bin", "stackboard.mjs"}, []string{"bin", "stackboard.mjs"}},
	} {
		if got := LegacyArgs(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q → %q", c.in, got)
		}
	}
}

func TestVersionJSON(t *testing.T) {
	var out, errb bytes.Buffer
	if VersionMain([]string{"--json"}, &out, &errb) != 0 {
		t.Fatal(errb.String())
	}
	var i Info
	if err := json.Unmarshal(out.Bytes(), &i); err != nil || i.Name != Name || i.Go != runtime.Version() || i.Commit == "" {
		t.Fatalf("%s %v", out.Bytes(), err)
	}
}

// A real stage: go build, the hooks, the gate, the manifest, the swap — then a cross build for
// Windows and a --no-build restage over it.
func TestStage(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	wd, _ := os.Getwd()
	src, err := ModuleRoot(wd)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "dist", "host")
	now := func() time.Time { return time.Date(2026, 12, 2, 1, 2, 3, 4e6, time.UTC) }
	m, err := Stage(Options{Source: src, Out: out, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if m.BuiltAt != "2026-12-02T01:02:03.004Z" || m.Source != src || m.Exec != "bin/"+ExecName(runtime.GOOS) {
		t.Fatalf("%+v", m)
	}
	disk, _ := os.ReadFile(filepath.Join(out, "bundle.json"))
	if !bytes.Equal(disk, m.JSON()) || !paths.IsBundle(out) {
		t.Fatalf("bundle.json %s", disk)
	}
	if st, err := os.Stat(filepath.Join(out, filepath.FromSlash(m.Exec))); err != nil || (runtime.GOOS != "windows" && st.Mode().Perm()&0o100 == 0) {
		t.Fatalf("binary %v", err)
	}
	// What the bundle host's boot materialises is already there, byte for byte: it writes nothing.
	if wrote, err := assets.Materialize(filepath.Join(out, "hooks")); err != nil || len(wrote) != 0 {
		t.Fatalf("a bundle host would write %v (%v)", wrote, err)
	}
	// The host and nothing else: the binary (and the Linux ones ssh sessions run), its manifest, the
	// local runtime files, the asset generator the settings default names and what puts the CLI on
	// PATH — not the remote-only MCP server, not a build tree.
	want := append([]string{"bin/" + ExecName(runtime.GOOS), "bundle.json", "remote/stackboard-linux-amd64", "remote/stackboard-linux-arm64",
		"scripts/imagen.sh", "scripts/install-cli.sh", "scripts/split_icons.py"}, Launchers...)
	for _, f := range assets.Files() {
		if !strings.HasPrefix(f.Rel, assets.RemoteOnly) {
			want = append(want, f.Rel)
		}
	}
	var staged []string
	_ = filepath.WalkDir(out, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(out, p)
			staged = append(staged, filepath.ToSlash(rel))
		}
		return err
	})
	sort.Strings(want)
	if !reflect.DeepEqual(staged, want) {
		t.Fatalf("staged %q\nwant %q", staged, want)
	}
	entries, _ := os.ReadDir(filepath.Dir(out))
	if len(entries) != 1 {
		t.Fatalf("staging debris beside the bundle: %v", entries)
	}

	// --no-build restages a copy of a binary over the existing bundle, and gates it the same way.
	bin := filepath.Join(t.TempDir(), "sb")
	if err := copyFile(filepath.Join(out, filepath.FromSlash(m.Exec)), bin); err != nil {
		t.Fatal(err)
	}
	if _, err := Stage(Options{Source: src, Out: out, Binary: bin}); err != nil {
		t.Fatal(err)
	}

	// Cross: Windows, from here. Not run, but named as the client and stackboard.cmd expect.
	win := filepath.Join(t.TempDir(), "host")
	w, err := Stage(Options{Source: src, Out: win, GOOS: "windows", GOARCH: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(win, "bin", "StackBoard Server.exe")); err != nil || w.Platform != "win32" {
		t.Fatalf("%+v %v", w, err)
	}
	if _, err := Stage(Options{Source: src, Out: win, GOOS: "windows", GOARCH: "amd64", Binary: bin}); err == nil {
		t.Fatal("--no-build cannot stage another platform")
	}
}

func TestVerifyRefusesABrokenBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a shell script stands in for the binary")
	}
	bin := filepath.Join(t.TempDir(), "sb")
	_ = os.WriteFile(bin, []byte("#!/bin/sh\ncase \"$1\" in version) echo '{\"name\":\"stackboard-host\"}';; *) echo 'boom' >&2; exit 3;; esac\n"), 0o755)
	if err := Verify(bin); err == nil || !strings.Contains(err.Error(), "every session would lose its StackBoard tools") {
		t.Fatalf("%v", err)
	}
	_ = os.WriteFile(bin, []byte("#!/bin/sh\necho nope\n"), 0o755)
	if err := Verify(bin); err == nil || !strings.Contains(err.Error(), "version --json") {
		t.Fatalf("%v", err)
	}
}
