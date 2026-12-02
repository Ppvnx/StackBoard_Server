package meetassets

import (
	"os"
	"path/filepath"
	"testing"
)

// TestOneScript is scripts/check-meet-script.sh: the bookmarklet's script and the extension's
// content script are ONE script.
func TestOneScript(t *testing.T) {
	b, err := extension.ReadFile("chrome-extension/content.js")
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != Script {
		t.Fatal("chrome-extension/content.js differs from meet-content.js — edit meet-content.js and copy it")
	}
}

func TestWriteExtension(t *testing.T) {
	dir := t.TempDir()
	out, err := WriteExtension(dir)
	if err != nil {
		t.Fatal(err)
	}
	if out != filepath.Join(dir, "chrome-extension") {
		t.Fatalf("path %q", out)
	}
	for _, f := range []string{"manifest.json", "background.js", "content.js", "README.md"} {
		if _, err := os.Stat(filepath.Join(out, f)); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := os.ReadFile(filepath.Join(out, "content.js"))
	if string(got) != Script {
		t.Fatal("content.js not the script")
	}
	if _, err := WriteExtension(dir); err != nil { // idempotent
		t.Fatal(err)
	}
}
