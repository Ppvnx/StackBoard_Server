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

// The scripts sessions exec are the TypeScript host's own, unchanged (its tree at 45165a2e; the MCP
// server re-synced at 210894a5, mark_blocked withdrawn). A change here is a deliberate re-sync, never an
// edit.
var upstream = map[string]string{
	"hooks/statusline-command.sh":                   "453579fb35fdb17016522f11f03e8d20b0a7d0fbb597dab80c1e2a0869f178e0",
	"hooks/statusline-command.mjs":                  "da4925a8efaffc6555dcc8c272db9e7959beb516b74c1e4cb3c5f8f3ad0c801d",
	"hooks/agy-hook.mjs":                            "1355c75e39ebda399372c9ce79272bfb12863182857a04f1bd52e4daf191700a",
	"hooks/pi-extension.mjs":                        "0a08b4eb7017c61296ca49794283f9e799aae8134a1465d2475002774d959e62",
	"mcp-servers/agent-state/server.standalone.mjs": "0344e9f1db682672649a61979c2c691e06b254f26f645d3e47a3b6a3869a4653",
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
	for _, rel := range []string{"hooks/post-hook.mjs", "lib/pr_actions.mjs"} {
		if len(got[rel].Data) == 0 {
			t.Errorf("%s missing", rel)
		}
	}
	for _, fam := range families {
		if !bytes.Equal(got["hooks/"+fam+".json"].Data, hooks.Base(fam)) {
			t.Errorf("%s.json is not the committed family", fam)
		}
	}
	if got["hooks/statusline-command.sh"].Mode != 0o755 || got["hooks/pi-extension.mjs"].Mode != 0o644 {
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
	if len(wrote) != len(Files())-1 { // all but the remote-only MCP server
		t.Fatalf("wrote %d of %d", len(wrote), len(Files()))
	}
	for _, f := range Files() {
		dst := Target(hooksDir, f.Rel)
		b, err := os.ReadFile(dst)
		if strings.HasPrefix(f.Rel, RemoteOnly) {
			if err == nil {
				t.Fatalf("%s is remote-only", f.Rel)
			}
			continue
		}
		if !bytes.Equal(b, f.Data) {
			t.Fatalf("%s is not byte-identical", dst)
		}
	}
	// The scripts' ../lib import resolves.
	if _, err := os.Stat(filepath.Join(hooksDir, "..", "lib", "pr_actions.mjs")); err != nil {
		t.Fatal(err)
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
	if Target(d, "hooks/a/b.py") != filepath.Join(d, "a", "b.py") || Target(d, "lib/pr_actions.mjs") != filepath.Join("x", "lib", "pr_actions.mjs") {
		t.Fatal(Target(d, "hooks/a/b.py"), Target(d, "lib/pr_actions.mjs"))
	}
}
