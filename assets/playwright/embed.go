// Package playwrightassets is the @playwright/mcp `--init-page` hook (playwright-shared-login.cjs),
// the WRITE half of the shared agent-browser login. It runs inside the MCP's own Node, so it ships
// unchanged — one of the three deliberate JavaScript exceptions (assets/embed.go); internal/pwlogin
// is the READ half and points every playwright entry at it.
package playwrightassets

import (
	"bytes"
	_ "embed"
	"os"
	"path/filepath"
)

//go:embed playwright-shared-login.cjs
var hook []byte

// Name is the hook's file name.
const Name = "playwright-shared-login.cjs"

// Write lays the hook down as dir/playwright-shared-login.cjs (rewritten only when its bytes differ)
// and answers that path.
func Write(dir string) (string, error) {
	dst := filepath.Join(dir, Name)
	if have, err := os.ReadFile(dst); err == nil && bytes.Equal(have, hook) {
		return dst, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return dst, err
	}
	return dst, os.WriteFile(dst, hook, 0o644)
}
