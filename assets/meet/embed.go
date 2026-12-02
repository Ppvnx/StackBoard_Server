// Package meetassets is the Google Meet caption script the host ships: meet-content.js (what
// GET /api/v2/meet/script serves to the bookmarklet loader, with __HOST__ filled in) and the MV3
// extension directory a Chrome that allows unpacked extensions loads. chrome-extension/content.js
// is the SAME script, byte for byte (TestOneScript). JavaScript because Chrome runs it — one of the
// three deliberate exceptions (assets/embed.go).
package meetassets

import (
	"bytes"
	"embed"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed meet-content.js
var Script string

//go:embed chrome-extension
var extension embed.FS

// WriteExtension lays the extension directory out under dir/chrome-extension (rewriting only a file
// whose bytes differ) and answers that path — what the Meetings screen tells the user to load
// unpacked. The embedded copy is the source: a host binary carries no checkout to point at.
func WriteExtension(dir string) (string, error) {
	out := filepath.Join(dir, "chrome-extension")
	err := fs.WalkDir(extension, "chrome-extension", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := extension.ReadFile(p)
		if err != nil {
			return err
		}
		dst := filepath.Join(dir, filepath.FromSlash(p))
		if have, err := os.ReadFile(dst); err == nil && bytes.Equal(have, b) {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dst, b, 0o644)
	})
	return out, err
}
