package mermaid

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	asset "github.com/Ppvnx/StackBoard_Server/assets/mermaid"
)

// fake is a stand-in sidecar speaking the same one-line protocol.
const fake = `let s = ""; process.stdin.on("data", (d) => (s += d)); process.stdin.on("end", () => {
  const { source } = JSON.parse(s);
  if (source === "bad") process.stdout.write(JSON.stringify({ ok: false, kind: "source", message: "Parse error" }) + "\n");
  else if (source === "boom") { process.stderr.write("/Users/someone/secret"); process.stdout.write(JSON.stringify({ ok: false, kind: "renderer", message: "x" }) + "\n"); }
  else if (source === "die") process.exit(3);
  else process.stdout.write(JSON.stringify({ ok: true, svg: "<svg>" + source + "x".repeat(70000) + "</svg>" }) + "\n");
});`

func TestRenderCacheAndErrors(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node")
	}
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "mermaid-render.mjs"), []byte(fake), 0o644)
	r := &Renderer{Dir: dir}
	ctx := context.Background()
	svg, cached, err := r.Render(ctx, "A")
	if err != nil || cached || len(svg) < 70000 {
		t.Fatal(len(svg), cached, err)
	}
	if again, cached, _ := r.Render(ctx, "A"); !cached || again != svg {
		t.Fatal("a repeat is a cache hit")
	}
	if _, cached, _ := r.Render(ctx, "B"); cached {
		t.Fatal("keyed on the source")
	}
	var se *SourceError
	if _, _, err := r.Render(ctx, "bad"); !errors.As(err, &se) || se.msg != "Parse error" {
		t.Fatal(err)
	}
	for _, src := range []string{"boom", "die"} {
		if _, _, err := r.Render(ctx, src); err == nil || errors.As(err, &se) || bytes.Contains([]byte(err.Error()), []byte("/Users")) {
			t.Fatalf("%s: a renderer fault is generic: %v", src, err)
		}
	}
}

func TestEmbeddedScriptIsTheSidecar(t *testing.T) {
	if !bytes.Contains(asset.Script, []byte(`await import("mermaid")`)) || !bytes.Contains(asset.PackageLock, []byte(`"node_modules/mermaid"`)) {
		t.Fatal("assets/mermaid is not the sidecar")
	}
}
