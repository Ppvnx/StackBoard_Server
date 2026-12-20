package assets

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/hooks"
)

// The scripts sessions exec are the TypeScript host's own (its tree at 45165a2e; pi's extension since
// asks `stackboard hook pr-deny` for the host-down PR deny, and names a /new after the task; the
// statusline leaves agy's context to its hook; pi's powershell tool is its bash). A change here is
// deliberate, never drift.
var upstream = map[string]string{
	"hooks/statusline-command.sh": "371a13b53b81d19cb73498f41d96df048a4cf0284e6bb35bc0484f6c64701fb0",
	"hooks/pi-extension.mjs":      "01536bc933a262e2cb820847a43c3839db0aad0f98aa4e93bdbf2087e4fe5fd1",
}

func TestFilesAreTheTypeScriptRuntimeTree(t *testing.T) {
	got := map[string]File{}
	for _, f := range Files() {
		got[f.Rel] = f
	}
	for rel, sum := range upstream {
		h := sha256.Sum256(got[rel].Data)
		if hex.EncodeToString(h[:]) != sum {
			t.Errorf("%s differs from the TypeScript host's copy", rel)
		}
	}
	// No JavaScript but pi's extension and opencode's plugin, each run inside its harness's own
	// runtime (assets/embed.go).
	for rel := range got {
		if strings.HasSuffix(rel, ".mjs") || strings.HasSuffix(rel, ".js") || strings.HasSuffix(rel, ".cjs") {
			if rel != "hooks/pi-extension.mjs" && rel != "hooks/opencode-plugin.mjs" {
				t.Errorf("%s: the hooks are the binary now", rel)
			}
		}
	}
	for _, fam := range families {
		if !bytes.Equal(got["hooks/"+fam+".json"].Data, hooks.Base(fam)) {
			t.Errorf("%s.json is not the committed family", fam)
		}
	}
	if got["hooks/statusline-command.sh"].Mode != 0o755 || got["hooks/pi-extension.mjs"].Mode != 0o644 || got["hooks/opencode-plugin.mjs"].Mode != 0o644 {
		t.Error("modes")
	}
}

func TestMaterialize(t *testing.T) {
	root := t.TempDir()
	hooksDir := filepath.Join(root, "hooks")
	wrote, err := Materialize(hooksDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(wrote) != len(Files()) {
		t.Fatalf("wrote %d of %d", len(wrote), len(Files()))
	}
	for _, f := range Files() {
		dst := Target(hooksDir, f.Rel)
		b, _ := os.ReadFile(dst)
		if !bytes.Equal(b, f.Data) {
			t.Fatalf("%s is not byte-identical", dst)
		}
	}
	if runtime.GOOS != "windows" {
		if st, _ := os.Stat(filepath.Join(hooksDir, "statusline-command.sh")); st.Mode().Perm() != 0o755 {
			t.Fatalf("mode %v", st.Mode())
		}
	}

	// A tampered script is restored; nothing else is rewritten.
	sl := filepath.Join(hooksDir, "statusline-command.sh")
	_ = os.WriteFile(sl, []byte("echo stale\n"), 0o755)
	if wrote, err := Materialize(hooksDir); err != nil || len(wrote) != 1 || wrote[0] != sl {
		t.Fatalf("restore: %v %v", wrote, err)
	}

	// Current files are only read: a read-only tree (a code-signed bundle) is fine.
	if runtime.GOOS != "windows" {
		for _, d := range []string{hooksDir, filepath.Join(root, "lib")} {
			_ = os.Chmod(d, 0o555)
			defer os.Chmod(d, 0o755)
		}
		if wrote, err := Materialize(hooksDir); err != nil || len(wrote) != 0 {
			t.Fatalf("an up-to-date tree is never written: %v %v", wrote, err)
		}
	}
}

func TestTarget(t *testing.T) {
	d := filepath.Join("x", "myhooks")
	if Target(d, "hooks/a/b.py") != filepath.Join(d, "a", "b.py") {
		t.Fatal(Target(d, "hooks/a/b.py"))
	}
}
